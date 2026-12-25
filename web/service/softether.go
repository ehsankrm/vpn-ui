package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

func (s *SoftEtherService) RestartServices() error {
	if !softetherInstalled() {
		return fmt.Errorf("softether vpnserver is not installed")
	}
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
		radiusSecret, _ = ss.GetRadiusSecret()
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
	for _, ib := range inbounds {
		st, err := s.parseSettings(ib)
		if err != nil {
			recordErr(fmt.Errorf("inbound %d settings invalid: %w", ib.Id, err))
			continue
		}
		hub := st.effectiveHub(ib.Id)
		if !ib.Enable {
			_ = exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "HubDelete", hub).Run()
			if ib.Port > 0 {
				_ = exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "ListenerDelete", strconv.Itoa(ib.Port)).Run()
			}
			continue
		}
		recordErr(runVpncmdChecked(vpncmd, true, "localhost", "/SERVER", "/CMD", "HubCreate", hub, "/PASSWORD:"))
		if ib.Port > 0 {
			recordErr(runVpncmdChecked(vpncmd, true, "localhost", "/SERVER", "/CMD", "ListenerCreate", strconv.Itoa(ib.Port)))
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
				recordErr(runVpncmdChecked(vpncmd, true, "localhost", "/SERVER", "/CMD", "BridgeCreate", hub, "/DEVICE:"+tapDev, "/TAP:yes"))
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
		desired := map[string]bool{}
		for _, cl := range st.Clients {
			id := strings.TrimSpace(cl.ID)
			if id == "" {
				continue
			}
			if !cl.Enable {
				_ = exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserDelete", id).Run()
				continue
			}
			desired[id] = true
			recordErr(runVpncmdChecked(vpncmd, true, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserCreate", id, "/GROUP:none", "/REALNAME:none", "/NOTE:vpn-ui"))
			if st.authMode() == "radius" {
				recordErr(runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserRadiusSet", id, "/ALIAS:none"))
			} else if cl.Password != "" {
				recordErr(runVpncmdScript(vpncmd, "/HUB:"+hub, "UserPasswordSet "+id+" /PASSWORD:"+cl.Password+"\n"))
			}
		}
		// Remove stale vpn-ui users deleted from the inbound.
		if listOut, err := exec.Command(vpncmd, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserList").CombinedOutput(); err == nil {
			for _, ln := range strings.Split(string(listOut), "\n") {
				if strings.Contains(ln, "User Name") {
					parts := strings.SplitN(ln, "|", 2)
					if len(parts) == 2 {
						u := strings.TrimSpace(parts[1])
						if u != "" && !desired[u] {
							recordErr(runVpncmdChecked(vpncmd, false, "localhost", "/SERVER", "/HUB:"+hub, "/CMD", "UserDelete", u))
						}
					}
				}
			}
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
	if vpncmd := softetherBin("vpncmd"); vpncmd != "" {
		out, err := exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "ServerInfoGet").CombinedOutput()
		if err != nil {
			return false, "vpncmd ServerInfoGet failed: " + sanitizeSecretLog(strings.TrimSpace(string(out)))
		}
		if inbounds, ierr := (&SoftEtherService{}).GetSoftEtherInbounds(); ierr == nil {
			var hubList, listenerList string
			for _, ib := range inbounds {
				if !ib.Enable {
					continue
				}
				if hubList == "" {
					ho, herr := exec.Command(vpncmd, "localhost", "/SERVER", "/CMD", "HubList").CombinedOutput()
					if herr != nil {
						return false, "vpncmd HubList failed: " + sanitizeSecretLog(strings.TrimSpace(string(ho)))
					}
					hubList = string(ho)
				}
				st, serr := (&SoftEtherService{}).parseSettings(ib)
				if serr != nil {
					return false, fmt.Sprintf("softether inbound %d settings invalid: %v", ib.Id, serr)
				}
				hub := st.effectiveHub(ib.Id)
				if !strings.Contains(hubList, hub) {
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
					if !strings.Contains(listenerList, strconv.Itoa(ib.Port)) {
						return false, fmt.Sprintf("softether listener port %d missing for inbound %d", ib.Port, ib.Id)
					}
				}
			}
		}
	}
	return true, "softether vpnserver healthy"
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

	// Install build/runtime prerequisites if package manager is available.
	if pm := detectPackageManager(); pm != nil && !softetherInstalled() {
		for _, pkg := range []string{"libssl3", "zlib1g"} {
			_, _ = pm.installPackage(pkg)
		}
	}

	// If not yet installed (or update/reinstall requested) and online, try distro/official release tarball with SHA-256 verification.
	if !softetherInstalled() || mode == "update" || mode == "reinstall" {
		if pm := detectPackageManager(); pm != nil && !softetherInstalled() {
			if _, err := pm.installPackage("softether-vpnserver"); err == nil && softetherInstalled() {
				emit(ProvisionStep{Name: "softether package", OK: true, Msg: "installed via " + pm.name})
				if backupDir != "" {
					_ = os.RemoveAll(backupDir)
				}
				return nil
			}
		}
		stageDir, err := os.MkdirTemp("", "vpnui-softether-stage-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stageDir)
		tarURL := softetherDownloadURL(arch)
		tarName := "SoftEtherVPN-" + softetherAvailableVer + ".tar.xz"
		tarPath := filepath.Join(stageDir, tarName)
		if err := downloadAndVerifySHA256(tarURL, tarPath, softetherPinnedSHA256(arch)); err != nil {
			if backupDir != "" {
				restoreSoftEtherBackup(backupDir)
				_ = os.RemoveAll(backupDir)
			}
			emit(ProvisionStep{Name: "softether download", OK: false, Msg: sanitizeSecretLog(err.Error())})
			return err
		}
		extractDir := filepath.Join(stageDir, "src")
		if err := extractSoftEtherTarball(tarPath, extractDir); err != nil {
			if backupDir != "" {
				restoreSoftEtherBackup(backupDir)
				_ = os.RemoveAll(backupDir)
			}
			emit(ProvisionStep{Name: "softether extract", OK: false, Msg: sanitizeSecretLog(err.Error())})
			return err
		}
		if err := buildAndStageSoftEtherFromSource(extractDir, softetherInstallDir, emit); err != nil {
			if backupDir != "" {
				restoreSoftEtherBackup(backupDir)
				_ = os.RemoveAll(backupDir)
			}
			emit(ProvisionStep{Name: "softether build", OK: false, Msg: sanitizeSecretLog(err.Error())})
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
	// Official SoftEtherVPN/SoftEtherVPN releases use a tag without "v" prefix
	// and publish a single architecture-independent source archive (.tar.xz).
	if arch != "amd64" && arch != "arm64" {
		return ""
	}
	return "https://github.com/SoftEtherVPN/SoftEtherVPN/releases/download/" + softetherAvailableVer + "/SoftEtherVPN-" + softetherAvailableVer + ".tar.xz"
}

// softetherPinnedChecksums holds verified SHA-256 checksums for official
// SoftEther releases (verified from GitHub Releases API digest field).
// Source archive SoftEtherVPN-5.2.5192.tar.xz is architecture-independent.
// Unpinned architectures/versions fail closed.
var softetherPinnedChecksums = map[string]string{
	"amd64": "2f0c529afbc6d2327a5be43d7a0efdbdb913f90c8eaa05d813bec8f0191523a0",
	"arm64": "2f0c529afbc6d2327a5be43d7a0efdbdb913f90c8eaa05d813bec8f0191523a0",
}

func softetherPinnedSHA256(arch string) string {
	return strings.TrimSpace(softetherPinnedChecksums[arch])
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func downloadAndVerifySHA256(url, dest, expectedSHA256 string) error {
	expected := strings.TrimSpace(expectedSHA256)
	if expected == "" {
		return fmt.Errorf("softether download requires a pinned SHA-256 checksum")
	}
	if !isValidSHA256Hex(expected) {
		return fmt.Errorf("softether pinned SHA-256 checksum is invalid")
	}
	if strings.TrimSpace(url) == "" || strings.TrimSpace(dest) == "" {
		return fmt.Errorf("softether download requires non-empty url and dest")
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
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".softether-dl-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, expected) {
		return fmt.Errorf("sha256 mismatch: got %s want %s", got, expected)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}

func tarArchiveFlags(tarPath string) (listFlag, extractFlag string, err error) {
	lower := strings.ToLower(tarPath)
	switch {
	case strings.HasSuffix(lower, ".tar.xz") || strings.HasSuffix(lower, ".txz"):
		return "-tJf", "-xJf", nil
	case strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz"):
		return "-tzf", "-xzf", nil
	default:
		return "", "", fmt.Errorf("unsupported softether archive format: %s", filepath.Base(tarPath))
	}
}

func validateTarEntries(entries []string) error {
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, "/") || strings.HasPrefix(entry, `\`) {
			return fmt.Errorf("unsafe archive entry (absolute path): %s", entry)
		}
		clean := filepath.Clean(entry)
		if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || strings.Contains(entry, "../") {
			return fmt.Errorf("unsafe archive entry (path traversal): %s", entry)
		}
	}
	return nil
}

func extractSoftEtherTarball(tarPath, destDir string) error {
	listFlag, extractFlag, err := tarArchiveFlags(tarPath)
	if err != nil {
		return err
	}
	listOut, err := exec.Command("tar", listFlag, tarPath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("tar list failed: %v: %s", err, strings.TrimSpace(string(listOut)))
	}
	if err := validateTarEntries(strings.Split(string(listOut), "\n")); err != nil {
		return err
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	out, err := exec.Command("tar", extractFlag, tarPath, "-C", destDir, "--strip-components=1", "--no-same-owner").CombinedOutput()
	if err != nil {
		return fmt.Errorf("tar extract failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func buildAndStageSoftEtherFromSource(srcDir, installDir string, emit func(ProvisionStep)) error {
	if !commandExists("cmake") || !commandExists("make") {
		return fmt.Errorf("SoftEther %s is published as a source archive (.tar.xz); cmake and make are required to build vpnserver/vpncmd (fail-closed, existing install preserved)", softetherAvailableVer)
	}
	buildDir := filepath.Join(srcDir, "build")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return err
	}
	emit(ProvisionStep{Name: "softether build", OK: true, Msg: "configuring SoftEther " + softetherAvailableVer + " with cmake"})
	if out, err := exec.Command("cmake", "-S", srcDir, "-B", buildDir, "-DCMAKE_BUILD_TYPE=Release").CombinedOutput(); err != nil {
		return fmt.Errorf("softether cmake failed: %v: %s", err, sanitizeSecretLog(strings.TrimSpace(string(out))))
	}
	if out, err := exec.Command("cmake", "--build", buildDir, "--target", "vpnserver", "vpncmd", "-j").CombinedOutput(); err != nil {
		return fmt.Errorf("softether build failed: %v: %s", err, sanitizeSecretLog(strings.TrimSpace(string(out))))
	}
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		return err
	}
	for _, artifact := range []struct {
		rel  string
		name string
		mode os.FileMode
	}{
		{filepath.Join("src", "vpnserver", "vpnserver"), "vpnserver", 0o755},
		{filepath.Join("src", "vpncmd", "vpncmd"), "vpncmd", 0o755},
		{filepath.Join("src", "vpnserver", "hamcore.se2"), "hamcore.se2", 0o644},
	} {
		srcPath := filepath.Join(buildDir, artifact.rel)
		data, err := os.ReadFile(srcPath)
		if err != nil {
			return fmt.Errorf("softether built artifact missing (%s): %w", artifact.name, err)
		}
		tmp, err := os.CreateTemp(installDir, "."+artifact.name+".tmp-*")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
			return err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if err := os.Chmod(tmpName, artifact.mode); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
		if err := os.Rename(tmpName, filepath.Join(installDir, artifact.name)); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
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
ExecStart=%s start
ExecStop=%s stop
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
`, bin, bin)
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
