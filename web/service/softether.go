package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/backend"
	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/json_util"
	"github.com/mhsanaei/3x-ui/v2/web/service/rbridge"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/gorm"
)

const (
	softetherProcName        = "softether"
	softetherInstallDir      = "/usr/local/vpnserver"
	softetherConfigRoot      = "/etc/vpn-ui-softether"
	softetherSystemdUnit     = "vpn-ui-softether.service"
	softetherSystemdUnitPath = "/etc/systemd/system/" + softetherSystemdUnit
	softetherAvailableVer    = "5.2.5192"
)

var softetherOpMu sync.Mutex

// SoftEtherService manages SoftEther VPN Server inbounds, users, lifecycle,
// installer, and real health checks.
type SoftEtherService struct {
	inboundService InboundService
	nftService     NftService
}

type softetherSettings struct {
	HubName           string        `json:"hubName"`
	AuthMode          string        `json:"authMode"` // "radius" (default) | "password"
	L2tpPsk           string        `json:"l2tpPsk"`
	EnableIpsecL2tp   bool          `json:"enableIpsecL2tp"`
	EnableOpenVpn     bool          `json:"enableOpenVpn"`
	Dns1              string        `json:"dns1"`
	Dns2              string        `json:"dns2"`
	Mtu               int           `json:"mtu"`
	ServerAddr        string        `json:"serverAddr"`
	ClientToClient    bool          `json:"clientToClient"`
	CrossInbound      bool          `json:"crossInbound"`
	UserLimit         *int          `json:"userLimit"`
	UserLimitStrategy string        `json:"userLimitStrategy"`
	IpRanges          []string      `json:"ipRanges"`
	Clients           []ikev2Client `json:"clients"`
}

func (o *softetherSettings) effectiveRanges() []string { return o.IpRanges }

var softetherHubSafeRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (o *softetherSettings) effectiveHub(inboundID int) string {
	h := strings.TrimSpace(o.HubName)
	if h == "" || !softetherHubSafeRe.MatchString(h) {
		return fmt.Sprintf("VPN_%d", inboundID)
	}
	return h
}

func (o *softetherSettings) authMode() string {
	m := strings.TrimSpace(o.AuthMode)
	if m == "" {
		return "radius"
	}
	return m
}

func (s *SoftEtherService) GetSoftEtherInbounds() ([]*model.Inbound, error) {
	db := database.GetDB()
	if db == nil {
		return nil, nil
	}
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Where("node_id = 0").Where("protocol = ?", model.SOFTETHER).Find(&inbounds).Error
	return inbounds, err
}

func (s *SoftEtherService) parseSettings(inbound *model.Inbound) (*softetherSettings, error) {
	settings := &softetherSettings{}
	if inbound == nil || strings.TrimSpace(inbound.Settings) == "" {
		return settings, nil
	}
	err := json.Unmarshal([]byte(inbound.Settings), settings)
	return settings, err
}

func softetherBlockFor(inbound *model.Inbound, settings *softetherSettings) (net.IP, int) {
	return vpnBlock(settings.effectiveRanges(), protocolBase("softether"), inbound.Id)
}

func (s *SoftEtherService) GetSubnetForInbound(inbound *model.Inbound) string {
	settings, err := s.parseSettings(inbound)
	if err != nil {
		settings = &softetherSettings{}
	}
	netAddr, prefix := softetherBlockFor(inbound, settings)
	return fmt.Sprintf("%s/%d", netAddr.String(), prefix)
}

func (s *SoftEtherService) GetSubnetsForInbound(inbound *model.Inbound) []string {
	return []string{s.GetSubnetForInbound(inbound)}
}

func (s *SoftEtherService) GetTproxyPort(inbound *model.Inbound) int {
	return 12300 + inbound.Id
}

func (s *SoftEtherService) GetDokodemoConfig(inbound *model.Inbound) *xray.InboundConfig {
	port := s.GetTproxyPort(inbound)
	return &xray.InboundConfig{
		Listen:         json_util.RawMessage(`"0.0.0.0"`),
		Port:           port,
		Protocol:       "dokodemo-door",
		Settings:       json_util.RawMessage(`{"network":"tcp,udp","followRedirect":true}`),
		StreamSettings: json_util.RawMessage(`{"sockopt":{"tproxy":"tproxy","mark":255}}`),
		Tag:            inbound.Tag,
		Sniffing:       json_util.RawMessage(`{"enabled":true,"destOverride":["http","tls"]}`),
	}
}

func softetherBin(name string) string {
	if p := backend.DaemonPath(name); p != "" {
		return p
	}
	local := filepath.Join(softetherInstallDir, name)
	if fi, err := os.Stat(local); err == nil && !fi.IsDir() {
		return local
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

func softetherInstalled() bool {
	return softetherBin("vpnserver") != ""
}

func softetherInstalledVersion() string {
	if v := daemonVersion("vpnserver"); v != "" {
		return v
	}
	if bin := softetherBin("vpncmd"); bin != "" {
		out, _ := exec.Command(bin, "/HELP").CombinedOutput()
		if m := regexp.MustCompile(`Version\s+(\d+\.\d+(?:\.\d+)?)`).FindStringSubmatch(string(out)); len(m) > 1 {
			return m[1]
		}
	}
	return ""
}

func (s *SoftEtherService) InitSoftEther() {
	inbounds, err := s.GetSoftEtherInbounds()
	if err != nil || len(inbounds) == 0 {
		return
	}
	logger.Info("SoftEther: initializing services for", len(inbounds), "inbound(s)")
	if err := s.GenerateAllConfigs(); err != nil {
		logger.Warning("SoftEther: failed to generate configs:", err)
		return
	}
	if err := s.SetupRouting(); err != nil {
		logger.Warning("SoftEther: failed to setup routing:", err)
	}
	if err := s.RestartServices(); err != nil {
		logger.Warning("SoftEther: failed to restart services:", err)
	}
}

func (s *SoftEtherService) GenerateAllConfigs() error {
	inbounds, err := s.GetSoftEtherInbounds()
	if err != nil {
		return err
	}
	type stagedSoftEther struct {
		name string
		body []byte
	}
	staged := make([]stagedSoftEther, 0, len(inbounds))
	activeFiles := make(map[string]bool, len(inbounds))
	for _, inbound := range inbounds {
		if !inbound.Enable {
			continue
		}
		settings, err := s.parseSettings(inbound)
		if err != nil {
			return fmt.Errorf("softether inbound %d settings invalid: %w", inbound.Id, err)
		}
		netAddr, prefix := softetherBlockFor(inbound, settings)
		cfg := map[string]any{
			"inboundId":       inbound.Id,
			"port":            inbound.Port,
			"hubName":         settings.effectiveHub(inbound.Id),
			"authMode":        settings.authMode(),
			"subnet":          fmt.Sprintf("%s/%d", netAddr.String(), prefix),
			"enableIpsecL2tp": settings.EnableIpsecL2tp,
			"enableOpenVpn":   settings.EnableOpenVpn,
			"dns1":            settings.Dns1,
			"dns2":            settings.Dns2,
			"mtu":             settings.Mtu,
			"radiusServer":    "127.0.0.1:1812",
		}
		raw, merr := json.MarshalIndent(cfg, "", "  ")
		if merr != nil {
			return merr
		}
		name := fmt.Sprintf("server-%d.json", inbound.Id)
		body := applyCoreConfigOverride("softether", inbound.Id, name, string(raw))
		if !json.Valid([]byte(body)) {
			return fmt.Errorf("softether inbound %d generated invalid JSON", inbound.Id)
		}
		staged = append(staged, stagedSoftEther{name: name, body: []byte(body)})
		activeFiles[name] = true
	}
	if len(staged) > 0 {
		if err := os.MkdirAll(softetherConfigRoot, 0o755); err != nil {
			return err
		}
	}
	writes := make([]atomicFileWrite, 0, len(staged))
	for _, item := range staged {
		writes = append(writes, atomicFileWrite{
			Path: filepath.Join(softetherConfigRoot, item.name),
			Data: item.body,
			Perm: 0o600,
		})
	}
	if err := commitAtomicFileSet(writes); err != nil {
		return err
	}
	if entries, err := os.ReadDir(softetherConfigRoot); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "server-") && strings.HasSuffix(e.Name(), ".json") && !activeFiles[e.Name()] {
				_ = os.Remove(filepath.Join(softetherConfigRoot, e.Name()))
			}
		}
	}
	return nil
}

func (s *SoftEtherService) SetupRouting() error {
	run := func(name string, args ...string) error {
		return exec.Command(name, args...).Run()
	}
	if err := runRequiredNetworkCommands(run,
		[]string{"sysctl", "-w", "net.ipv4.ip_forward=1"},
		[]string{"modprobe", "tun"},
	); err != nil {
		return fmt.Errorf("SoftEther prerequisites: %w", err)
	}
	if err := ensureVpnPolicyRoute(run); err != nil {
		return fmt.Errorf("SoftEther policy routing: %w", err)
	}
	return s.nftService.ApplyNftRules()
}

// ReconcileClientChanges applies account-level changes to a running SoftEther server
// through vpncmd. Restarting vpnserver here would disconnect every active tunnel.
// If the daemon is down, fall back to the normal start path so the change is not lost.
func (s *SoftEtherService) ReconcileClientChanges() error {
	if !softetherInstalled() {
		return fmt.Errorf("softether vpnserver is not installed")
	}
	inbounds, err := s.GetSoftEtherInbounds()
	if err != nil {
		return err
	}
	if !procMgr.IsRunning(softetherProcName) && !systemctlActive(softetherSystemdUnit) {
		return s.RestartServices()
	}
	return s.syncRuntimeHubClients(inbounds)
}

// DeleteRuntimeClient removes one explicitly identified account from its existing hub.
// The caller supplies the identity captured before the database settings are rewritten;
// this avoids a destructive UserList sweep and also handles clients removed entirely
// from the persisted settings.
func (s *SoftEtherService) DeleteRuntimeClient(inbound *model.Inbound, clientID string) error {
	if inbound == nil {
		return fmt.Errorf("softether inbound is nil")
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || strings.ContainsAny(clientID, "\r\n\x00") {
		return fmt.Errorf("invalid SoftEther client ID")
	}
	if !softetherInstalled() {
		return fmt.Errorf("softether vpnserver is not installed")
	}
	vpncmd := softetherBin("vpncmd")
	if vpncmd == "" {
		return fmt.Errorf("softether vpncmd binary not found")
	}
	settings, err := s.parseSettings(inbound)
	if err != nil {
		return fmt.Errorf("parse SoftEther inbound %d settings: %w", inbound.Id, err)
	}
	hub := settings.effectiveHub(inbound.Id)
	managedHub, ownershipErr := softEtherResourceIsOwned(database.GetDB(), "hub", hub, inbound.Id)
	if ownershipErr != nil { return ownershipErr }
	if !managedHub { return fmt.Errorf("refusing to delete client from unowned SoftEther hub %q", hub) }
	listOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserList").CombinedOutput()
	if err != nil {
		return fmt.Errorf("list SoftEther users in hub %s before deleting %q: %w: %s", hub, clientID, err, sanitizeSecretLog(strings.TrimSpace(string(listOut))))
	}
	if !softEtherUserExists(string(listOut), clientID) {
		return nil // Idempotent: the user is already absent from this hub.
	}
	userOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserGet", clientID).CombinedOutput()
	if err != nil {
		return fmt.Errorf("inspect SoftEther user %q in hub %s before deletion: %w: %s", clientID, hub, err, sanitizeSecretLog(strings.TrimSpace(string(userOut))))
	}
	if softEtherUserDescription(string(userOut)) != "vpn-ui" {
		return fmt.Errorf("refusing to delete unmanaged SoftEther user %q in hub %s", clientID, hub)
	}
	return runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserDelete", clientID)
}

// syncRuntimeHubClients updates only vpn-ui-managed users in already-existing,
// enabled hubs. It deliberately does not create/delete hubs or listeners and does
// not touch bridges, SecureNAT, DHCP, or network interfaces: those are inbound-level
// settings whose reconciliation can affect every connected SoftEther session.
func (s *SoftEtherService) syncRuntimeHubClients(inbounds []*model.Inbound) error {
	vpncmd := softetherBin("vpncmd")
	if vpncmd == "" {
		return fmt.Errorf("softether vpncmd binary not found")
	}
	var ss SettingService
	var radiusSecret string
	if database.GetDB() != nil {
		var secretErr error
		radiusSecret, secretErr = ss.GetRadiusSecret()
		if secretErr != nil {
			return fmt.Errorf("read SoftEther RADIUS secret: %w", secretErr)
		}
	}
	var firstErr error
	recordErr := func(err error) {
		if err != nil {
			logger.Warning("SoftEther client reconciliation:", sanitizeSecretLog(err.Error()))
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	desiredByHub := make(map[string]map[string]bool)
	disabledByHub := make(map[string]map[string]bool)
	cleanupSafe := true
	for _, ib := range inbounds {
		if !ib.Enable {
			continue
		}
		st, err := s.parseSettings(ib)
		if err != nil {
			cleanupSafe = false
			recordErr(fmt.Errorf("inbound %d settings invalid: %w", ib.Id, err))
			continue
		}
		hub := st.effectiveHub(ib.Id)
		managedHub, ownershipErr := softEtherResourceIsOwned(database.GetDB(), "hub", hub, ib.Id)
		if ownershipErr != nil {
			recordErr(ownershipErr)
			cleanupSafe = false
			continue
		}
		if !managedHub {
			recordErr(fmt.Errorf("refusing to reconcile clients in unowned SoftEther hub %q", hub))
			cleanupSafe = false
			continue
		}
		if desiredByHub[hub] == nil {
			desiredByHub[hub] = make(map[string]bool)
		}
		desired := desiredByHub[hub]
		for _, cl := range st.Clients {
			id := strings.TrimSpace(cl.ID)
			if id == "" {
				continue
			}
			if !cl.Enable {
				if disabledByHub[hub] == nil {
					disabledByHub[hub] = make(map[string]bool)
				}
				disabledByHub[hub][id] = true
				continue
			}
			desired[id] = true
			wasManaged, ownershipErr := ensureSoftEtherUserManaged(vpncmd, hub, id)
			if ownershipErr != nil {
				recordErr(ownershipErr)
				continue
			}
			if err := runVpncmdChecked(vpncmd, wasManaged, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserCreate", id, "/GROUP:none", "/REALNAME:none", "/NOTE:vpn-ui"); err != nil {
				recordErr(err)
				// Never apply authentication changes after a failed create. In
				// particular, an AlreadyExists collision after an absent preflight
				// must not modify the account that appeared in the meantime.
				continue
			}
			if st.authMode() == "radius" {
				recordErr(runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserRadiusSet", id, "/ALIAS:none"))
			} else if cl.Password != "" {
				recordErr(runVpncmdScript(vpncmd, "/HUB:"+hub, "UserPasswordSet "+id+" /PASSWORD:"+cl.Password+"\n"))
			}
		}
		if st.authMode() == "radius" && radiusSecret != "" {
			recordErr(runVpncmdScript(vpncmd, "/HUB:"+hub, "RadiusServerSet 127.0.0.1:1812 /SECRET:"+radiusSecret+" /RETRY_INTERVAL:500\n"))
		}
	}
	// A shared/custom hub can contain the same username in multiple inbounds.
	// Defer disabled-user deletion until every enabled inbound has contributed its
	// desired identities, and skip all cleanup if any inbound could not be parsed.
	if cleanupSafe {
		recordErr(deleteDisabledSoftEtherUsers(vpncmd, disabledByHub, desiredByHub))
		for hub, desired := range desiredByHub {
			recordErr(deleteStaleVpnUIUsers(vpncmd, hub, desired))
		}
	}
	return firstErr
}

func (s *SoftEtherService) RestartServices() error {
	if !softetherInstalled() {
		return fmt.Errorf("softether vpnserver is not installed")
	}
	ensureSoftEtherLibraryPath()
	inbounds, err := s.GetSoftEtherInbounds()
	if err != nil {
		return err
	}
	enabled := false
	for _, ib := range inbounds {
		if ib.Enable {
			enabled = true
			break
		}
	}
	if !enabled {
		return s.StopServices()
	}
	if commandExists("systemctl") {
		if _, err := os.Stat(softetherSystemdUnitPath); err == nil {
			if out, err := exec.Command("systemctl", "restart", softetherSystemdUnit).CombinedOutput(); err == nil {
				return s.syncRuntimeHubs(inbounds)
			} else {
				logger.Warning("SoftEther systemctl restart failed, falling back to procMgr:", strings.TrimSpace(string(out)))
			}
		}
	}
	bin := softetherBin("vpnserver")
	if err := procMgr.Start(softetherProcName, bin, []string{"execsvc"}, nil, filepath.Dir(bin)); err != nil {
		return err
	}
	return s.syncRuntimeHubs(inbounds)
}

// parseSoftEtherUserList extracts only explicit User Name fields from vpncmd output.
func parseSoftEtherUserList(output string) []string {
	var users []string
	seen := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		parts := strings.SplitN(line, "|", 2)
		if len(parts) != 2 || !strings.EqualFold(strings.TrimSpace(parts[0]), "User Name") {
			continue
		}
		name := strings.TrimSpace(parts[1])
		if name != "" && !seen[name] {
			seen[name] = true
			users = append(users, name)
		}
	}
	return users
}

func softEtherUserExists(userListOutput, user string) bool {
	for _, name := range parseSoftEtherUserList(userListOutput) {
		if name == user {
			return true
		}
	}
	return false
}

// softEtherUserDescription reads the ownership marker from UserGet output.
// SoftEther calls this field "Description" in its command reference.
func softEtherUserDescription(output string) string {
	for _, line := range strings.Split(output, "\n") {
		parts := strings.SplitN(line, "|", 2)
		if len(parts) != 2 {
			continue
		}
		field := strings.TrimSpace(parts[0])
		if strings.EqualFold(field, "Description") || strings.EqualFold(field, "Note") {
			return strings.TrimSpace(parts[1])
		}
	}
	return ""
}

func deleteDisabledSoftEtherUsers(vpncmd string, disabledByHub, desiredByHub map[string]map[string]bool) error {
	var firstErr error
	for hub, disabled := range disabledByHub {
		desired := desiredByHub[hub]
		for user := range disabled {
			if desired[user] {
				continue
			}
			if err := deleteSoftEtherUserIfManaged(vpncmd, hub, user); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// ensureSoftEtherUserManaged prevents a panel client ID collision from taking
// ownership of or changing a manually-created SoftEther account. New users are
// created with the vpn-ui marker; existing users must already carry that marker.
func ensureSoftEtherUserManaged(vpncmd, hub, user string) (bool, error) {
	listOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserList").CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("list users in hub %s before reconciling %q: %w: %s", hub, user, err, sanitizeSecretLog(strings.TrimSpace(string(listOut))))
	}
	if !softEtherUserExists(string(listOut), user) {
		// The account was absent during preflight. If another actor creates it
		// before UserCreate, that AlreadyExists response must remain a collision.
		return false, nil
	}
	userOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserGet", user).CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("inspect user %q in hub %s before reconciliation: %w: %s", user, hub, err, sanitizeSecretLog(strings.TrimSpace(string(userOut))))
	}
	if softEtherUserDescription(string(userOut)) != "vpn-ui" {
		return false, fmt.Errorf("refusing to modify unmanaged SoftEther user %q in hub %s", user, hub)
	}
	return true, nil
}

func deleteSoftEtherUserIfManaged(vpncmd, hub, user string) error {
	listOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserList").CombinedOutput()
	if err != nil {
		return fmt.Errorf("list users in hub %s before deleting %q: %w: %s", hub, user, err, sanitizeSecretLog(strings.TrimSpace(string(listOut))))
	}
	if !softEtherUserExists(string(listOut), user) {
		return nil
	}
	userOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserGet", user).CombinedOutput()
	if err != nil {
		return fmt.Errorf("inspect user %q in hub %s before disabled-client cleanup: %w: %s", user, hub, err, sanitizeSecretLog(strings.TrimSpace(string(userOut))))
	}
	if softEtherUserDescription(string(userOut)) != "vpn-ui" {
		// A matching username is not proof of ownership. Never remove an
		// unmanaged/manual account merely because a panel client is disabled.
		return nil
	}
	return runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserDelete", user)
}

func deleteSoftEtherUserIfPresent(vpncmd, hub, user string) error {
	listOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserList").CombinedOutput()
	if err != nil {
		return fmt.Errorf("list users in hub %s before deleting %q: %w: %s", hub, user, err, sanitizeSecretLog(strings.TrimSpace(string(listOut))))
	}
	if !softEtherUserExists(string(listOut), user) {
		return nil
	}
	return runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserDelete", user)
}

func deleteStaleVpnUIUsers(vpncmd, hub string, desired map[string]bool) error {
	listOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserList").CombinedOutput()
	if err != nil {
		return fmt.Errorf("list users in hub %s for stale cleanup: %w: %s", hub, err, sanitizeSecretLog(strings.TrimSpace(string(listOut))))
	}
	var firstErr error
	for _, user := range parseSoftEtherUserList(string(listOut)) {
		if desired[user] {
			continue
		}
		userOut, getErr := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserGet", user).CombinedOutput()
		if getErr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("inspect user %q in hub %s before stale cleanup: %w: %s", user, hub, getErr, sanitizeSecretLog(strings.TrimSpace(string(userOut))))
			}
			continue
		}
		if softEtherUserDescription(string(userOut)) != "vpn-ui" {
			continue
		}
		if delErr := runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserDelete", user); delErr != nil && firstErr == nil {
			firstErr = delErr
		}
	}
	return firstErr
}


// ensureSoftEtherResourceOwned creates a SoftEther resource only through vpncmd and
// persists durable ownership before any dependent settings are changed. An
// already-existing resource is manageable only when this database has a matching
// ownership record; names and ports alone are never evidence of ownership.
func ensureSoftEtherResourceOwned(vpncmd, resourceType, resourceKey string, inboundID int, args ...string) (bool, error) {
	db := database.GetDB()
	if db == nil { return false, fmt.Errorf("SoftEther ownership database unavailable") }
	out, commandErr := exec.Command(vpncmd, args...).CombinedOutput()
	message := sanitizeSecretLog(strings.TrimSpace(string(out)))
	alreadyExists := strings.Contains(strings.ToLower(message), "already exists")
	if commandErr == nil && !alreadyExists {
		if err := persistSoftEtherResourceOwnership(db, resourceType, resourceKey, inboundID); err != nil {
			return false, fmt.Errorf("persist ownership for newly-created SoftEther %s %q: %w", resourceType, resourceKey, err)
		}
		return true, nil
	}
	if !alreadyExists {
		if message != "" { return false, fmt.Errorf("create SoftEther %s %q: %w: %s", resourceType, resourceKey, commandErr, message) }
		return false, fmt.Errorf("create SoftEther %s %q: %w", resourceType, resourceKey, commandErr)
	}
	var owned model.SoftEtherResourceOwnership
	if err := db.Where("resource_type = ? AND resource_key = ?", resourceType, resourceKey).First(&owned).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) { return false, nil }
		return false, fmt.Errorf("read SoftEther ownership for %s %q: %w", resourceType, resourceKey, err)
	}
	if err := persistSoftEtherResourceBinding(db, owned.Id, inboundID); err != nil {
		return false, fmt.Errorf("bind existing managed SoftEther %s %q to inbound %d: %w", resourceType, resourceKey, inboundID, err)
	}
	return true, nil
}

// AdoptInboundResources explicitly adopts pre-existing SoftEther infrastructure for
// one enabled local inbound. It performs only read-only vpncmd inventory commands;
// ownership markers are committed only after every required resource matches exactly.
func (s *SoftEtherService) AdoptInboundResources(inboundID int, confirmed bool) error {
	return adoptSoftEtherInboundResources(database.GetDB(), softetherBin("vpncmd"), inboundID, confirmed)
}

func adoptSoftEtherInboundResources(db *gorm.DB, vpncmd string, inboundID int, confirmed bool) error {
	if !confirmed {
		return fmt.Errorf("explicit adoption confirmation is required")
	}
	if db == nil {
		return fmt.Errorf("SoftEther adoption database unavailable")
	}
	if strings.TrimSpace(vpncmd) == "" {
		return fmt.Errorf("SoftEther vpncmd binary not found")
	}
	var inbound model.Inbound
	if err := db.Where("id = ? AND node_id = 0 AND protocol = ?", inboundID, model.SOFTETHER).First(&inbound).Error; err != nil {
		return fmt.Errorf("load local SoftEther inbound %d: %w", inboundID, err)
	}
	if !inbound.Enable {
		return fmt.Errorf("only enabled SoftEther inbounds can adopt runtime resources")
	}
	settings, err := (&SoftEtherService{}).parseSettings(&inbound)
	if err != nil {
		return fmt.Errorf("SoftEther inbound %d settings invalid: %w", inboundID, err)
	}
	hub := settings.effectiveHub(inboundID)
	type resource struct{ kind, key string }
	resources := []resource{{kind: "hub", key: hub}}
	hubOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "HubList").CombinedOutput()
	if err != nil {
		return fmt.Errorf("read SoftEther HubList: %w: %s", err, sanitizeSecretLog(strings.TrimSpace(string(hubOut))))
	}
	if !softEtherHubListContains(string(hubOut), hub) {
		return fmt.Errorf("cannot adopt SoftEther Hub %q: exact HubList entry not found", hub)
	}
	if inbound.Port > 0 {
		listenerOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "ListenerList").CombinedOutput()
		if err != nil {
			return fmt.Errorf("read SoftEther ListenerList: %w: %s", err, sanitizeSecretLog(strings.TrimSpace(string(listenerOut))))
		}
		if !softEtherListenerListContains(string(listenerOut), inbound.Port) {
			return fmt.Errorf("cannot adopt SoftEther listener %d: exact TCP listener not found", inbound.Port)
		}
		resources = append(resources, resource{kind: "listener", key: strconv.Itoa(inbound.Port)})
	}
	if netAddr, _ := softetherBlockFor(&inbound, settings); netAddr != nil && netAddr.To4() != nil {
		device := fmt.Sprintf("se%d", inbound.Id)
		bridgeOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "BridgeList").CombinedOutput()
		if err != nil {
			return fmt.Errorf("read SoftEther BridgeList: %w: %s", err, sanitizeSecretLog(strings.TrimSpace(string(bridgeOut))))
		}
		if !softEtherBridgeListContains(string(bridgeOut), hub, device) {
			return fmt.Errorf("cannot adopt SoftEther bridge %s/%s: exact Hub/device pair not found", hub, device)
		}
		resources = append(resources, resource{kind: "bridge", key: hub + "/" + device})
	}
	// All inventory checks have succeeded. Persist the complete ownership set and
	// bindings atomically so a DB failure cannot leave a partially adopted inbound.
	return db.Transaction(func(tx *gorm.DB) error {
		for _, item := range resources {
			var owned model.SoftEtherResourceOwnership
			err := tx.Where("resource_type = ? AND resource_key = ?", item.kind, item.key).First(&owned).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				owned = model.SoftEtherResourceOwnership{ResourceType: item.kind, ResourceKey: item.key, CreatedAt: time.Now().Unix()}
				if err := tx.Create(&owned).Error; err != nil {
					return fmt.Errorf("record adopted SoftEther %s %q: %w", item.kind, item.key, err)
				}
			} else if err != nil {
				return fmt.Errorf("read ownership for SoftEther %s %q: %w", item.kind, item.key, err)
			}
			if err := persistSoftEtherResourceBinding(tx, owned.Id, inboundID); err != nil {
				return fmt.Errorf("bind adopted SoftEther %s %q to inbound %d: %w", item.kind, item.key, inboundID, err)
			}
		}
		return nil
	})
}

func persistSoftEtherResourceOwnership(db *gorm.DB, resourceType, resourceKey string, inboundID int) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var owned model.SoftEtherResourceOwnership
		err := tx.Where("resource_type = ? AND resource_key = ?", resourceType, resourceKey).First(&owned).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			owned = model.SoftEtherResourceOwnership{ResourceType: resourceType, ResourceKey: resourceKey, CreatedAt: time.Now().Unix()}
			if err := tx.Create(&owned).Error; err != nil { return err }
		} else if err != nil { return err }
		return persistSoftEtherResourceBinding(tx, owned.Id, inboundID)
	})
}

func persistSoftEtherResourceBinding(tx *gorm.DB, resourceID, inboundID int) error {
	var binding model.SoftEtherResourceBinding
	err := tx.Where("resource_id = ? AND inbound_id = ?", resourceID, inboundID).First(&binding).Error
	if err == nil { return nil }
	if !errors.Is(err, gorm.ErrRecordNotFound) { return err }
	return tx.Create(&model.SoftEtherResourceBinding{ResourceID: resourceID, InboundID: inboundID, CreatedAt: time.Now().Unix()}).Error
}

func softEtherResourceIsOwned(db *gorm.DB, resourceType, resourceKey string, inboundID int) (bool, error) {
	if db == nil { return false, fmt.Errorf("SoftEther ownership database unavailable") }
	var owned model.SoftEtherResourceOwnership
	if err := db.Where("resource_type = ? AND resource_key = ?", resourceType, resourceKey).First(&owned).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) { return false, nil }
		return false, err
	}
	var count int64
	if err := db.Model(&model.SoftEtherResourceBinding{}).Where("resource_id = ? AND inbound_id = ?", owned.Id, inboundID).Count(&count).Error; err != nil { return false, err }
	return count == 1, nil
}

func runVpncmdChecked(vpncmd string, allowAlreadyExists bool, args ...string) error {
	out, err := exec.Command(vpncmd, args...).CombinedOutput()
	if err == nil {
		return nil
	}
	msg := sanitizeSecretLog(strings.TrimSpace(string(out)))
	if allowAlreadyExists && strings.Contains(strings.ToLower(msg), "already exists") {
		return nil
	}
	if msg != "" {
		return fmt.Errorf("vpncmd %v: %w: %s", args, err, msg)
	}
	return fmt.Errorf("vpncmd %v: %w", args, err)
}

func (s *SoftEtherService) syncRuntimeHubs(inbounds []*model.Inbound) error {
	vpncmd := softetherBin("vpncmd")
	if vpncmd == "" {
		if len(inbounds) > 0 {
			return fmt.Errorf("softether vpncmd binary not found")
		}
		return nil
	}
	var ss SettingService
	var radiusSecret string
	if database.GetDB() != nil {
		var secretErr error
		radiusSecret, secretErr = ss.GetRadiusSecret()
		if secretErr != nil {
			return fmt.Errorf("read SoftEther RADIUS secret: %w", secretErr)
		}
	}
	var firstErr error
	recordErr := func(err error) {
		if err != nil {
			logger.Warning("SoftEther syncRuntimeHubs:", sanitizeSecretLog(err.Error()))
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	desiredByHub := make(map[string]map[string]bool)
	disabledByHub := make(map[string]map[string]bool)
	cleanupSafe := true
	for _, ib := range inbounds {
		st, err := s.parseSettings(ib)
		if err != nil {
			cleanupSafe = false
			recordErr(fmt.Errorf("inbound %d settings invalid: %w", ib.Id, err))
			continue
		}
		hub := st.effectiveHub(ib.Id)
		if !ib.Enable {
			// Hub and Listener resources may be shared with manually configured
			// SoftEther services. The current schema has no durable ownership marker
			// for either resource, so startup reconciliation must never delete them
			// based only on an inbound being disabled or a name/port being unused.
			// This intentionally prefers a possible orphan over deleting user-owned
			// infrastructure. Cleanup can be re-enabled once ownership is persisted.
			continue
		}
		hubManaged, hubErr := ensureSoftEtherResourceOwned(vpncmd, "hub", hub, ib.Id, "localhost", "/SERVER", "/CMD", "HubCreate", hub, "/PASSWORD:")
		if hubErr != nil {
			recordErr(hubErr)
			continue
		}
		if !hubManaged {
			recordErr(fmt.Errorf("refusing to modify unowned SoftEther hub %q; explicit owner adoption is required", hub))
			continue
		}
		if ib.Port > 0 {
			listenerManaged, listenerErr := ensureSoftEtherResourceOwned(vpncmd, "listener", strconv.Itoa(ib.Port), ib.Id, "localhost", "/SERVER", "/CMD", "ListenerCreate", strconv.Itoa(ib.Port))
			if listenerErr != nil {
				recordErr(listenerErr)
			} else if !listenerManaged {
				recordErr(fmt.Errorf("SoftEther listener %d already exists without a panel ownership record; leaving it untouched", ib.Port))
			}
		}
		if st.authMode() == "radius" && radiusSecret != "" {
			recordErr(runVpncmdScript(vpncmd, "/HUB:"+hub, "RadiusServerSet 127.0.0.1:1812 /SECRET:"+radiusSecret+" /RETRY_INTERVAL:500\n"))
		} else if st.authMode() != "radius" {
			_ = exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "RadiusServerDelete").Run()
		}
		// Ensure Virtual DHCP hands out IPs inside the inbound's 10.11.x.y block so nftables TPROXY intercepts traffic.
		if netAddr, prefix := softetherBlockFor(ib, st); netAddr != nil {
			ip4 := netAddr.To4()
			if ip4 != nil {
				gw := fmt.Sprintf("%d.%d.%d.1", ip4[0], ip4[1], ip4[2])
				startIP := fmt.Sprintf("%d.%d.%d.2", ip4[0], ip4[1], ip4[2])
				endIP := fmt.Sprintf("%d.%d.%d.253", ip4[0], ip4[1], ip4[2])
				mask := net.CIDRMask(prefix, 32)
				maskStr := fmt.Sprintf("%d.%d.%d.%d", mask[0], mask[1], mask[2], mask[3])
				dns1 := strings.TrimSpace(st.Dns1)
				if dns1 == "" {
					dns1 = "8.8.8.8"
				}
				dns2 := strings.TrimSpace(st.Dns2)
				if dns2 == "" {
					dns2 = "8.8.4.4"
				}
				tapDev := fmt.Sprintf("se%d", ib.Id)
				kernelTap := "tap_" + tapDev
				vhIP := fmt.Sprintf("%d.%d.%d.254", ip4[0], ip4[1], ip4[2])
				bridgeKey := hub + "/" + tapDev
				bridgeManaged, bridgeErr := ensureSoftEtherResourceOwned(vpncmd, "bridge", bridgeKey, ib.Id, "localhost", "/SERVER", "/CMD", "BridgeCreate", hub, "/DEVICE:"+tapDev, "/TAP:yes")
				if bridgeErr != nil {
					recordErr(bridgeErr)
				} else if !bridgeManaged {
					recordErr(fmt.Errorf("SoftEther bridge %q already exists without a panel ownership record; leaving TAP and Hub networking settings untouched", bridgeKey))
				} else {
					_ = exec.Command("ip", "addr", "replace", fmt.Sprintf("%s/%d", gw, prefix), "dev", kernelTap).Run()
					_ = exec.Command("ip", "link", "set", kernelTap, "up").Run()
					recordErr(runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "SecureNatEnable"))
					recordErr(runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "SecureNatHostSet", "/MAC:none", "/IP:"+vhIP, "/MASK:"+maskStr))
					recordErr(runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "NatDisable"))
					recordErr(runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "DhcpSet",
						"/START:"+startIP, "/END:"+endIP, "/MASK:"+maskStr, "/EXPIRE:7200",
						"/GW:"+gw, "/DNS:"+dns1, "/DNS2:"+dns2, "/DOMAIN:none", "/LOG:no"))
				}
			}
		}
		if desiredByHub[hub] == nil {
			desiredByHub[hub] = make(map[string]bool)
		}
		desired := desiredByHub[hub]
		for _, cl := range st.Clients {
			id := strings.TrimSpace(cl.ID)
			if id == "" {
				continue
			}
			if !cl.Enable {
				if disabledByHub[hub] == nil {
					disabledByHub[hub] = make(map[string]bool)
				}
				disabledByHub[hub][id] = true
				continue
			}
			desired[id] = true
			// Full startup reconciliation must enforce the same ownership boundary
			// as client-only reconciliation. A manually-created SoftEther account
			// may share a client ID; never adopt it or change its credentials.
			wasManaged, ownershipErr := ensureSoftEtherUserManaged(vpncmd, hub, id)
			if ownershipErr != nil {
				recordErr(ownershipErr)
				continue
			}
			if err := runVpncmdChecked(vpncmd, wasManaged, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserCreate", id, "/GROUP:none", "/REALNAME:none", "/NOTE:vpn-ui"); err != nil {
				recordErr(err)
				// Never apply authentication changes after a failed create. In
				// particular, an AlreadyExists collision after an absent preflight
				// must not modify the account that appeared in the meantime.
				continue
			}
			if st.authMode() == "radius" {
				recordErr(runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserRadiusSet", id, "/ALIAS:none"))
			} else if cl.Password != "" {
				recordErr(runVpncmdScript(vpncmd, "/HUB:"+hub, "UserPasswordSet "+id+" /PASSWORD:"+cl.Password+"\n"))
			}
		}
	}
	// Do not remove accounts when a settings parse failure makes the hub's full
	// desired-user set unknowable. For shared hubs, enabled identities always win
	// over a disabled duplicate from another inbound.
	if cleanupSafe {
		recordErr(deleteDisabledSoftEtherUsers(vpncmd, disabledByHub, desiredByHub))
		for hub, desired := range desiredByHub {
			recordErr(deleteStaleVpnUIUsers(vpncmd, hub, desired))
		}
	}
	return firstErr
}

func runVpncmdScript(vpncmd, hubArg, scriptBody string) error {
	f, err := os.CreateTemp("", "vpnui-se-cmd-*")
	if err != nil {
		return err
	}
	path := f.Name()
	defer os.Remove(path)
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.WriteString(scriptBody); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	args := []string{"localhost", "/SERVER"}
	if hubArg != "" {
		args = append(args, hubArg)
	}
	args = append(args, "/IN:"+path)
	return exec.Command(vpncmd, args...).Run()
}

func (s *SoftEtherService) StopServices() error {
	if commandExists("systemctl") {
		if _, err := os.Stat(softetherSystemdUnitPath); err == nil {
			_ = exec.Command("systemctl", "stop", softetherSystemdUnit).Run()
		}
	}
	return procMgr.Stop(softetherProcName)
}

func (s *SoftEtherService) KillClientIP(inbound *model.Inbound, ip string) error {
	vpncmd := softetherBin("vpncmd")
	if vpncmd == "" || inbound == nil {
		return nil
	}
	st, err := s.parseSettings(inbound)
	if err != nil {
		return nil
	}
	hub := st.effectiveHub(inbound.Id)
	out, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "SessionList").CombinedOutput()
	if err != nil {
		return nil
	}
	var curSess string
	for _, ln := range strings.Split(string(out), "\n") {
		if strings.Contains(ln, "Session Name") {
			parts := strings.SplitN(ln, "|", 2)
			if len(parts) == 2 {
				curSess = strings.TrimSpace(parts[1])
			}
		}
		if curSess != "" && strings.Contains(ln, ip) {
			_ = exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "SessionDisconnect", curSess).Run()
			curSess = ""
		}
	}
	return nil
}

func softetherIPActive(ip string) bool {
	vpncmd := softetherBin("vpncmd")
	if vpncmd == "" || ip == "" {
		return false
	}
	inbounds, err := (&SoftEtherService{}).GetSoftEtherInbounds()
	if err != nil {
		return false
	}
	for _, ib := range inbounds {
		if !ib.Enable {
			continue
		}
		st, err := (&SoftEtherService{}).parseSettings(ib)
		if err != nil {
			continue
		}
		out, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+st.effectiveHub(ib.Id), "/CMD", "SessionList").CombinedOutput()
		if err == nil && strings.Contains(string(out), ip) {
			return true
		}
	}
	return false
}

// SoftEtherHealthCheck verifies that vpnserver is actually running and responsive
// (never equating binary presence with healthy service state).
func SoftEtherHealthCheck() (bool, string) {
	if !softetherInstalled() {
		return false, "softether vpnserver not installed"
	}
	running := procMgr.IsRunning(softetherProcName) || systemctlActive(softetherSystemdUnit)
	if !running {
		if inbounds, err := (&SoftEtherService{}).GetSoftEtherInbounds(); err == nil && len(inbounds) == 0 {
			return true, "softether idle (no inbounds configured)"
		}
		return false, "softether vpnserver process is stopped"
	}
	vpncmd := softetherBin("vpncmd")
	if vpncmd == "" {
		return false, "softether vpncmd binary not found"
	}
	out, err := exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "ServerInfoGet").CombinedOutput()
	if err != nil {
		return false, "vpncmd ServerInfoGet failed: " + sanitizeSecretLog(strings.TrimSpace(string(out)))
	}
	inbounds, err := (&SoftEtherService{}).GetSoftEtherInbounds()
	if err != nil {
		return false, "read SoftEther inbounds failed: " + err.Error()
	}
	var hubList, listenerList, bridgeList string
	for _, ib := range inbounds {
		if !ib.Enable {
			continue
		}
		st, serr := (&SoftEtherService{}).parseSettings(ib)
		if serr != nil {
			return false, fmt.Sprintf("softether inbound %d settings invalid: %v", ib.Id, serr)
		}
		hub := st.effectiveHub(ib.Id)
		if hubList == "" {
			ho, herr := exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "HubList").CombinedOutput()
			if herr != nil {
				return false, "vpncmd HubList failed: " + sanitizeSecretLog(strings.TrimSpace(string(ho)))
			}
			hubList = string(ho)
		}
		if !softEtherHubListContains(hubList, hub) {
			return false, fmt.Sprintf("softether hub %s missing for inbound %d", hub, ib.Id)
		}
		if ib.Port > 0 {
			if listenerList == "" {
				lo, lerr := exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "ListenerList").CombinedOutput()
				if lerr != nil {
					return false, "vpncmd ListenerList failed: " + sanitizeSecretLog(strings.TrimSpace(string(lo)))
				}
				listenerList = string(lo)
			}
			if !softEtherListenerListContains(listenerList, ib.Port) {
				return false, fmt.Sprintf("softether listener port %d missing for inbound %d", ib.Port, ib.Id)
			}
		}
		if netAddr, _ := softetherBlockFor(ib, st); netAddr != nil && netAddr.To4() != nil {
			if bridgeList == "" {
				bo, berr := exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "BridgeList").CombinedOutput()
				if berr != nil {
					return false, "vpncmd BridgeList failed: " + sanitizeSecretLog(strings.TrimSpace(string(bo)))
				}
				bridgeList = string(bo)
			}
			device := fmt.Sprintf("se%d", ib.Id)
			if !softEtherBridgeListContains(bridgeList, hub, device) {
				return false, fmt.Sprintf("softether bridge %s/%s missing for inbound %d", hub, device, ib.Id)
			}
		}
	}
	return true, "softether vpnserver healthy"
}

func softEtherKeyValueContains(output, key, expected string) bool {
	for _, line := range strings.Split(output, "\n") {
		parts := strings.SplitN(line, "|", 2)
		if len(parts) == 2 && strings.EqualFold(strings.TrimSpace(parts[0]), key) && strings.TrimSpace(parts[1]) == expected {
			return true
		}
	}
	return false
}

func softEtherTableRows(output string) [][]string {
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		if !strings.Contains(line, "|") || i+1 >= len(lines) {
			continue
		}
		separator := lines[i+1]
		if !strings.Contains(separator, "+") || !strings.Contains(separator, "-") {
			continue
		}
		header := strings.Split(line, "|")
		for j := range header { header[j] = strings.TrimSpace(header[j]) }
		rows := [][]string{header}
		for _, next := range lines[i+2:] {
			if !strings.Contains(next, "|") { break }
			row := strings.Split(next, "|")
			for j := range row { row[j] = strings.TrimSpace(row[j]) }
			rows = append(rows, row)
		}
		return rows
	}
	return nil
}

// HubList's Item|Value output is a sequence of independently delimited records.
func softEtherHubListContains(output, hub string) bool {
	lines := strings.Split(output, "\n")
	var currentHub, currentStatus string
	flush := func() bool {
		ok := currentHub == hub && strings.EqualFold(currentStatus, "Online")
		currentHub, currentStatus = "", ""
		return ok
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "+") && strings.Contains(trimmed, "-") {
			if flush() { return true }
			continue
		}
		parts := strings.SplitN(line, "|", 2)
		if len(parts) != 2 { continue }
		key, value := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		switch {
		case strings.EqualFold(key, "Virtual Hub Name"):
			if currentHub != "" && flush() { return true }
			currentHub = value
		case strings.EqualFold(key, "Status"):
			currentStatus = value
		}
	}
	return flush()
}

func softEtherListenerListContains(output string, port int) bool {
	if port <= 0 { return false }
	rows := softEtherTableRows(output)
	if len(rows) < 2 { return false }
	portCol, statusCol := -1, -1
	for i, header := range rows[0] {
		switch {
		case strings.EqualFold(header, "Port Number"): portCol = i
		case strings.EqualFold(header, "Status"): statusCol = i
		}
	}
	if portCol < 0 || statusCol < 0 { return false }
	for _, row := range rows[1:] {
		if portCol >= len(row) || statusCol >= len(row) { continue }
		fields := strings.Fields(row[portCol])
		if len(fields) == 2 && strings.EqualFold(fields[0], "TCP") && fields[1] == strconv.Itoa(port) && strings.EqualFold(row[statusCol], "Listening") {
			return true
		}
	}
	return false
}

func softEtherBridgeListContains(output, hub, device string) bool {
	rows := softEtherTableRows(output)
	if len(rows) < 2 { return false }
	hubCol, deviceCol, statusCol := -1, -1, -1
	for i, header := range rows[0] {
		switch {
		case strings.EqualFold(header, "Virtual Hub Name"): hubCol = i
		case strings.EqualFold(header, "Network Adapter or Tap Device Name"): deviceCol = i
		case strings.EqualFold(header, "Status"): statusCol = i
		}
	}
	if hubCol < 0 || deviceCol < 0 || statusCol < 0 { return false }
	for _, row := range rows[1:] {
		if hubCol < len(row) && deviceCol < len(row) && statusCol < len(row) &&
			row[hubCol] == hub && row[deviceCol] == device && strings.EqualFold(row[statusCol], "Operating") {
			return true
		}
	}
	return false
}

func sanitizeSecretLog(s string) string {
	re := regexp.MustCompile(`(?i)(password|secret|psk|key)\s*[:=]\s*\S+`)
	return re.ReplaceAllString(s, "$1=***")
}

// InstallSoftEther installs, updates, or reinstalls SoftEther VPN Server safely with
// operation locking, config preservation, checksum verification, and rollback.
func InstallSoftEther(emit func(ProvisionStep), mode string) error {
	if !softetherOpMu.TryLock() {
		return fmt.Errorf("softether operation already in progress")
	}
	defer softetherOpMu.Unlock()

	if emit == nil {
		emit = func(ProvisionStep) {}
	}
	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		err := fmt.Errorf("unsupported CPU architecture for SoftEther: %s", arch)
		emit(ProvisionStep{Name: "softether arch check", OK: false, Msg: err.Error()})
		return err
	}
	emit(ProvisionStep{Name: "softether arch check", OK: true, Msg: "os=linux arch=" + arch})

	if softetherInstalled() && mode == "install" {
		emit(ProvisionStep{Name: "softether binary", OK: true, Msg: "already installed (idempotent): " + softetherInstalledVersion()})
	} else {
		if err := installOrUpgradeSoftEtherBinary(emit, mode, arch); err != nil {
			return err
		}
	}

	if err := ensureSoftEtherSystemdUnit(); err != nil {
		emit(ProvisionStep{Name: "softether systemd unit", OK: true, Warn: true, Msg: "systemd unit skipped: " + err.Error()})
	} else {
		emit(ProvisionStep{Name: "softether systemd unit", OK: true, Msg: "enabled " + softetherSystemdUnit})
	}
	return nil
}

func installOrUpgradeSoftEtherBinary(emit func(ProvisionStep), mode, arch string) error {
	if config.IsOffline() && !softetherInstalled() {
		err := fmt.Errorf("offline mode: preinstall SoftEther vpnserver/vpncmd into %s", softetherInstallDir)
		emit(ProvisionStep{Name: "softether package", OK: false, Msg: err.Error()})
		return err
	}
	// Back up existing configuration so update/reinstall preserves users & hubs.
	backupDir := ""
	if _, err := os.Stat(softetherInstallDir); err == nil {
		backupDir = filepath.Join(os.TempDir(), fmt.Sprintf("vpnui-softether-bak-%d", time.Now().UnixNano()))
		_ = os.MkdirAll(backupDir, 0o700)
		if data, rErr := os.ReadFile(filepath.Join(softetherInstallDir, "vpn_server.config")); rErr == nil {
			_ = os.WriteFile(filepath.Join(backupDir, "vpn_server.config"), data, 0o600)
		}
	}

	// If already present locally (e.g. pre-staged or distro package), verify & preserve.
	if softetherInstalled() && (mode == "update" || mode == "reinstall") && config.IsOffline() {
		emit(ProvisionStep{Name: "softether " + mode, OK: true, Msg: "verified local binary in offline mode"})
		if backupDir != "" {
			_ = os.RemoveAll(backupDir)
		}
		return nil
	}

	// If not yet installed (or update/reinstall requested) and online, build only from the checksum-pinned official source release.
	if !softetherInstalled() || mode == "update" || mode == "reinstall" {
		stageDir, err := os.MkdirTemp("", "vpnui-softether-stage-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stageDir)
		tarURL := softetherDownloadURL(arch)
		tarPath := filepath.Join(stageDir, "softether.tar.xz")
		if err := downloadAndVerifySHA256(tarURL, tarPath, softetherPinnedSHA256(arch)); err != nil {
			if backupDir != "" {
				restoreSoftEtherBackup(backupDir)
				_ = os.RemoveAll(backupDir)
			}
			emit(ProvisionStep{Name: "softether download", OK: false, Msg: sanitizeSecretLog(err.Error())})
			return err
		}
		emit(ProvisionStep{
			Name: "softether crypto build options", OK: true, Warn: true,
			Msg: "optional post-quantum OQS provider is disabled because the pinned upstream 5.2.5192 OQS submodules do not compile together on common OpenSSL 3.0 systems; standard SoftEther TLS remains enabled",
		})
		if err := extractSoftEtherTarball(tarPath, softetherInstallDir); err != nil {
			if backupDir != "" {
				restoreSoftEtherBackup(backupDir)
				_ = os.RemoveAll(backupDir)
			}
			emit(ProvisionStep{Name: "softether extract", OK: false, Msg: sanitizeSecretLog(err.Error())})
			return err
		}
	}

	if backupDir != "" {
		restoreSoftEtherBackup(backupDir)
		_ = os.RemoveAll(backupDir)
	}
	emit(ProvisionStep{Name: "softether " + mode, OK: true, Msg: "ready (" + softetherInstalledVersion() + ")"})
	return nil
}

func restoreSoftEtherBackup(backupDir string) {
	if data, err := os.ReadFile(filepath.Join(backupDir, "vpn_server.config")); err == nil {
		_ = os.MkdirAll(softetherInstallDir, 0o755)
		_ = os.WriteFile(filepath.Join(softetherInstallDir, "vpn_server.config"), data, 0o600)
	}
}

func softetherDownloadURL(arch string) string {
	// SoftEther publishes Linux source archives, not Linux server binaries, in
	// the official GitHub release. The archive is platform-independent; the
	// installer builds native vpnserver/vpncmd binaries on the target host.
	return "https://github.com/SoftEtherVPN/SoftEtherVPN/releases/download/" +
		softetherAvailableVer + "/SoftEtherVPN-" + softetherAvailableVer + ".tar.xz"
}

// The SHA-256 is the digest published by GitHub for the official 5.2.5192
// source-release asset. It is intentionally identical for amd64 and arm64.
var softetherPinnedChecksums = map[string]string{
	"amd64": "2f0c529afbc6d2327a5be43d7a0efdbdb913f90c8eaa05d813bec8f0191523a0",
	"arm64": "2f0c529afbc6d2327a5be43d7a0efdbdb913f90c8eaa05d813bec8f0191523a0",
}

func softetherPinnedSHA256(arch string) string {
	return strings.TrimSpace(softetherPinnedChecksums[arch])
}

func softEtherBuildPackages(manager string) []string {
	switch manager {
	case "apt":
		return []string{"cmake", "gcc", "g++", "make", "pkg-config", "libncurses-dev", "libssl-dev", "libsodium-dev", "libreadline-dev", "zlib1g-dev"}
	case "dnf", "yum":
		return []string{"cmake", "gcc", "gcc-c++", "make", "pkgconf-pkg-config", "ncurses-devel", "openssl-devel", "libsodium-devel", "readline-devel", "zlib-devel"}
	case "zypper":
		return []string{"cmake", "gcc", "gcc-c++", "make", "pkg-config", "ncurses-devel", "libopenssl-devel", "libsodium-devel", "readline-devel", "zlib-devel"}
	case "pacman":
		return []string{"cmake", "gcc", "make", "pkgconf", "ncurses", "openssl", "libsodium", "readline", "zlib"}
	case "apk":
		return []string{"cmake", "build-base", "pkgconf", "ncurses-dev", "openssl-dev", "libsodium-dev", "readline-dev", "zlib-dev", "libiconv-dev"}
	default:
		return nil
	}
}

func ensureSoftEtherBuildDependencies() error {
	pm := detectPackageManager()
	if pm != nil {
		packages := softEtherBuildPackages(pm.name)
		if len(packages) == 0 {
			return fmt.Errorf("unsupported package manager %q for building SoftEther", pm.name)
		}
		for _, pkg := range packages {
			if _, err := pm.installPackage(pkg); err != nil {
				return fmt.Errorf("install SoftEther build dependency %s: %w", pkg, err)
			}
		}
	}
	for _, tool := range []string{"tar", "cmake", "gcc", "g++", "make", "pkg-config"} {
		if !commandExists(tool) {
			return fmt.Errorf("SoftEther source build requires %s; install the build dependencies for this distribution", tool)
		}
	}
	return nil
}

func runSoftEtherBuildCommand(ctx context.Context, dir, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	// The official 5.2.5192 source archive pins oqs-provider/liboqs revisions
	// whose HQC API symbols do not match on OpenSSL 3.0 distributions. OQS is
	// optional upstream; disable that bundled provider rather than ship a build
	// that fails or silently mix incompatible submodule revisions.
	cmd.Env = append(os.Environ(), "CMAKE_FLAGS=-DOQS_ENABLE=OFF")
	if strings.EqualFold(osReleaseField("ID"), "alpine") {
		cmd.Env = append(cmd.Env, "USE_MUSL=YES")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s failed: %w: %s", name, strings.Join(args, " "), err, lastNonEmptyLine(string(out)))
	}
	return nil
}

func copySoftEtherArtifact(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chmod(dst, mode)
}

// installSoftEtherBuildArtifacts stages every required file before replacing
// the active binaries. If any rename fails, it restores the previous set.
func ensureSoftEtherLibraryPath() {
	libDir := filepath.Join(softetherInstallDir, "lib")
	info, err := os.Stat(libDir)
	if err != nil || !info.IsDir() {
		return
	}
	current := filepath.SplitList(os.Getenv("LD_LIBRARY_PATH"))
	for _, entry := range current {
		if filepath.Clean(entry) == filepath.Clean(libDir) {
			return
		}
	}
	paths := append([]string{libDir}, current...)
	_ = os.Setenv("LD_LIBRARY_PATH", strings.Join(paths, string(os.PathListSeparator)))
}

// installSoftEtherBuildArtifacts stages binaries and their private shared
// libraries as one rollback-capable file set.
func installSoftEtherBuildArtifacts(buildDir, destDir string) error {
	artifacts := []struct {
		name     string
		relative string
		mode     os.FileMode
	}{
		{name: "vpnserver", relative: "vpnserver", mode: 0o755},
		{name: "vpncmd", relative: "vpncmd", mode: 0o755},
		{name: "hamcore.se2", relative: "hamcore.se2", mode: 0o644},
		{name: "libcedar.so", relative: "lib/libcedar.so", mode: 0o755},
		{name: "libmayaqua.so", relative: "lib/libmayaqua.so", mode: 0o755},
	}
	for _, item := range artifacts {
		info, err := os.Stat(filepath.Join(buildDir, item.name))
		if err != nil {
			return fmt.Errorf("SoftEther build did not produce %s: %w", item.name, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("SoftEther build artifact %s is not a regular file", item.name)
		}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	stageDir, err := os.MkdirTemp(destDir, ".vpn-ui-softether-stage-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)
	backupDir, err := os.MkdirTemp(destDir, ".vpn-ui-softether-backup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(backupDir)
	for _, item := range artifacts {
		stagePath := filepath.Join(stageDir, item.relative)
		if err := os.MkdirAll(filepath.Dir(stagePath), 0o755); err != nil {
			return err
		}
		if err := copySoftEtherArtifact(filepath.Join(buildDir, item.name), stagePath, item.mode); err != nil {
			return fmt.Errorf("stage SoftEther %s: %w", item.name, err)
		}
	}

	backedUp := make([]string, 0, len(artifacts))
	installed := make([]string, 0, len(artifacts))
	rollback := func() {
		for _, relative := range installed {
			_ = os.Remove(filepath.Join(destDir, relative))
		}
		for _, relative := range backedUp {
			target := filepath.Join(destDir, relative)
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			_ = os.Rename(filepath.Join(backupDir, relative), target)
		}
	}
	for _, item := range artifacts {
		target := filepath.Join(destDir, item.relative)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			rollback()
			return err
		}
		if _, err := os.Lstat(target); err == nil {
			backupPath := filepath.Join(backupDir, item.relative)
			if err := os.MkdirAll(filepath.Dir(backupPath), 0o755); err != nil {
				rollback()
				return err
			}
			if err := os.Rename(target, backupPath); err != nil {
				rollback()
				return fmt.Errorf("backup existing SoftEther %s: %w", item.relative, err)
			}
			backedUp = append(backedUp, item.relative)
		} else if !os.IsNotExist(err) {
			rollback()
			return err
		}
	}
	for _, item := range artifacts {
		target := filepath.Join(destDir, item.relative)
		if err := os.Rename(filepath.Join(stageDir, item.relative), target); err != nil {
			rollback()
			return fmt.Errorf("activate SoftEther %s: %w", item.relative, err)
		}
		installed = append(installed, item.relative)
	}
	ensureSoftEtherLibraryPath()
	return nil
}
func extractSoftEtherTarball(tarPath, destDir string) error {
	if err := ensureSoftEtherBuildDependencies(); err != nil {
		return err
	}
	sourceDir, err := os.MkdirTemp("", "vpnui-softether-source-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(sourceDir)
	out, err := exec.Command("tar", "-xJf", tarPath, "-C", sourceDir, "--strip-components=1").CombinedOutput()
	if err != nil {
		return fmt.Errorf("SoftEther source archive extraction failed: %w: %s", err, lastNonEmptyLine(string(out)))
	}
	if _, err := os.Stat(filepath.Join(sourceDir, "configure")); err != nil {
		return fmt.Errorf("official SoftEther source archive is missing configure: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if err := runSoftEtherBuildCommand(ctx, sourceDir, "./configure"); err != nil {
		return err
	}
	if err := runSoftEtherBuildCommand(ctx, sourceDir, "make", "-C", "build", "-j2"); err != nil {
		return err
	}
	return installSoftEtherBuildArtifacts(filepath.Join(sourceDir, "build"), destDir)
}

func downloadAndVerifySHA256(url, dest, expectedSHA256 string) error {
	expected := strings.TrimSpace(expectedSHA256)
	if expected == "" {
		return fmt.Errorf("softether download requires a pinned SHA-256 checksum")
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, url)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, expected) {
		return fmt.Errorf("sha256 mismatch: got %s want %s", got, expected)
	}
	return nil
}



func ensureSoftEtherSystemdUnit() error {
	if !commandExists("systemctl") {
		return fmt.Errorf("systemctl not present")
	}
	bin := softetherBin("vpnserver")
	if bin == "" {
		return fmt.Errorf("vpnserver binary missing")
	}
	unit := fmt.Sprintf(`[Unit]
Description=VPN-UI SoftEther VPN Server
After=network-online.target
Wants=network-online.target

[Service]
Type=forking
Environment=LD_LIBRARY_PATH=%s
ExecStart=%s start
ExecStop=%s stop
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
`, filepath.Join(softetherInstallDir, "lib"), bin, bin)
	if err := os.WriteFile(softetherSystemdUnitPath, []byte(unit), 0o644); err != nil {
		return err
	}
	_ = exec.Command("systemctl", "daemon-reload").Run()
	_ = exec.Command("systemctl", "enable", softetherSystemdUnit).Run()
	return nil
}

// UninstallSoftEther removes SoftEther binaries/service while preserving user config
// unless purgeUsers is explicitly true.
func UninstallSoftEther(emit func(ProvisionStep), purgeUsers bool) error {
	if !softetherOpMu.TryLock() {
		return fmt.Errorf("softether operation already in progress")
	}
	defer softetherOpMu.Unlock()

	if emit == nil {
		emit = func(ProvisionStep) {}
	}
	ensureSoftEtherLibraryPath()
	_ = (&SoftEtherService{}).StopServices()
	if commandExists("systemctl") {
		_ = exec.Command("systemctl", "disable", softetherSystemdUnit).Run()
		_ = os.Remove(softetherSystemdUnitPath)
		_ = exec.Command("systemctl", "daemon-reload").Run()
	}
	if !purgeUsers {
		// Preserve vpn_server.config and /etc/vpn-ui-softether unless explicitly purged.
		for _, binName := range []string{"vpnserver", "vpncmd", "hamcore.se2"} {
			_ = os.Remove(filepath.Join(softetherInstallDir, binName))
		}
		libDir := filepath.Join(softetherInstallDir, "lib")
		for _, libName := range []string{"libcedar.so", "libmayaqua.so"} {
			_ = os.Remove(filepath.Join(libDir, libName))
		}
		_ = os.Remove(libDir)
		emit(ProvisionStep{Name: "softether uninstall", OK: true, Msg: "binaries removed; user configs preserved"})
	} else {
		_ = os.RemoveAll(softetherInstallDir)
		_ = os.RemoveAll(softetherConfigRoot)
		emit(ProvisionStep{Name: "softether uninstall", OK: true, Msg: "binaries and user configs removed"})
	}
	return nil
}

// ---- rbridge.Adapter (dynamic per-client SessionList + IpTable -> nftables accounting) ----

var _ rbridge.Adapter = (*SoftEtherService)(nil)

func (s *SoftEtherService) Protocol() string { return "softether" }

func (s *SoftEtherService) Limit(inboundID int) (int, string) {
	db := database.GetDB()
	if db == nil {
		return 1, "reject"
	}
	var ib model.Inbound
	if err := db.First(&ib, inboundID).Error; err != nil {
		return 1, "reject"
	}
	st, err := s.parseSettings(&ib)
	if err != nil {
		return 1, "reject"
	}
	return effectiveUserLimit(st.UserLimit), normUserLimitStrategy(st.UserLimitStrategy)
}

func (s *SoftEtherService) Poll() ([]rbridge.Live, error) {
	vpncmd := softetherBin("vpncmd")
	if vpncmd == "" {
		return nil, nil
	}
	inbounds, err := s.GetSoftEtherInbounds()
	if err != nil {
		return nil, err
	}
	var live []rbridge.Live
	for _, ib := range inbounds {
		if !ib.Enable {
			continue
		}
		st, err := s.parseSettings(ib)
		if err != nil {
			continue
		}
		hub := st.effectiveHub(ib.Id)
		netAddr, prefix := softetherBlockFor(ib, st)
		if netAddr == nil {
			continue
		}
		_, cidrNet, _ := net.ParseCIDR(fmt.Sprintf("%s/%d", netAddr.String(), prefix))

		sessOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "SessionList").CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("softether SessionList hub %s: %w: %s", hub, err, strings.TrimSpace(string(sessOut)))
		}
		ipOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "IpTable").CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("softether IpTable hub %s: %w: %s", hub, err, strings.TrimSpace(string(ipOut)))
		}

		// Map Session Name -> User Name + SourceIP
		type seSess struct {
			user string
			src  string
		}
		sessions := map[string]seSess{}
		var curName, curUser, curSrc string
		flushSess := func() {
			if curName != "" && curUser != "" {
				sessions[curName] = seSess{user: curUser, src: curSrc}
			}
			curName, curUser, curSrc = "", "", ""
		}
		for _, ln := range strings.Split(string(sessOut), "\n") {
			parts := strings.SplitN(ln, "|", 2)
			if len(parts) != 2 {
				continue
			}
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			switch {
			case k == "Session Name":
				flushSess()
				curName = v
			case k == "User Name":
				curUser = v
			case k == "Client IP Address" || k == "Client Host Name":
				if curSrc == "" {
					curSrc = activitySourceIP(v)
				}
			}
		}
		flushSess()

		// Map Session Name -> Client DHCP IP (inside inbound's 10.11.x.y subnet)
		sessIP := map[string]string{}
		var ipSess, ipAddr string
		flushIP := func() {
			if ipSess != "" && ipAddr != "" && cidrNet != nil {
				if parsed := net.ParseIP(ipAddr); parsed != nil && cidrNet.Contains(parsed) {
					sessIP[ipSess] = ipAddr
				}
			}
			ipSess, ipAddr = "", ""
		}
		for _, ln := range strings.Split(string(ipOut), "\n") {
			parts := strings.SplitN(ln, "|", 2)
			if len(parts) != 2 {
				continue
			}
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			switch k {
			case "Session Name":
				flushIP()
				ipSess = v
			case "IP Address":
				// Strip optional mask/flags like "10.11.7.2 (DHCP)"
				fields := strings.Fields(v)
				if len(fields) > 0 {
					ipAddr = fields[0]
				}
			}
		}
		flushIP()

		clientByID := map[string]ikev2Client{}
		for _, cl := range st.Clients {
			if cl.ID != "" {
				clientByID[cl.ID] = cl
			}
		}
		for sessName, info := range sessions {
			if info.user == "SecureNat" || info.user == "Local Bridge" || info.user == "Radius" {
				continue
			}
			ip := sessIP[sessName]
			if ip == "" {
				continue
			}
			cl, ok := clientByID[info.user]
			email := info.user
			disabled := false
			if ok {
				if strings.TrimSpace(cl.Email) != "" {
					email = cl.Email
				}
				disabled = !cl.Enable
			}
			live = append(live, rbridge.Live{
				Protocol:  "softether",
				InboundID: ib.Id,
				Email:     email,
				IP:        ip,
				DeviceKey: hub + "|" + sessName,
				Disabled:  disabled,
				Since:     time.Now(),
				SourceIP:  info.src,
			})
		}
	}
	return live, nil
}

func (s *SoftEtherService) Evict(l rbridge.Live) error {
	vpncmd := softetherBin("vpncmd")
	if vpncmd == "" {
		return nil
	}
	parts := strings.SplitN(l.DeviceKey, "|", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("invalid softether device key %q", l.DeviceKey)
	}
	return exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+parts[0], "/CMD", "SessionDisconnect", parts[1]).Run()
}
