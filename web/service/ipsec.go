package service

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/backend"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/json_util"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

const (
	ipsecInboundConfPrefix = "ipsec-"
	ipsecConfigRoot        = "/etc/vpn-ui-ipsec"
)

// IpsecService manages sellable IPsec VPN inbounds (XAuth/PSK + IKEv2-IPsec) on the
// shared strongSwan charon daemon alongside IKEv2 and L2TP/IPsec.
type IpsecService struct {
	inboundService InboundService
	nftService     NftService
}

type ipsecSettings struct {
	Dns1              string        `json:"dns1"`
	Dns2              string        `json:"dns2"`
	Mtu               int           `json:"mtu"`
	AuthMode          string        `json:"authMode"` // "eap-mschapv2" (default) | "psk-xauth" | "psk"
	Psk               string        `json:"psk"`
	ServerAddr        string        `json:"serverAddr"`
	TlsUseFile        bool          `json:"tlsUseFile"`
	CertificateFile   string        `json:"certificateFile"`
	KeyFile           string        `json:"keyFile"`
	Certificate       string        `json:"certificate"`
	Key               string        `json:"key"`
	CaCert            string        `json:"caCert"`
	ClientToClient    bool          `json:"clientToClient"`
	CrossInbound      bool          `json:"crossInbound"`
	UserLimit         *int          `json:"userLimit"`
	UserLimitStrategy string        `json:"userLimitStrategy"`
	IpRanges          []string      `json:"ipRanges"`
	Clients           []ikev2Client `json:"clients"`
}

func (o *ipsecSettings) effectiveRanges() []string { return o.IpRanges }

func (o *ipsecSettings) authMode() string {
	m := strings.TrimSpace(o.AuthMode)
	if m == "" {
		return "eap-mschapv2"
	}
	return m
}

func (s *IpsecService) GetIpsecInbounds() ([]*model.Inbound, error) {
	db := database.GetDB()
	if db == nil {
		return nil, nil
	}
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Where("node_id = 0").Where("protocol = ?", model.IPSEC).Find(&inbounds).Error
	return inbounds, err
}

func (s *IpsecService) parseSettings(inbound *model.Inbound) (*ipsecSettings, error) {
	settings := &ipsecSettings{}
	if inbound == nil || strings.TrimSpace(inbound.Settings) == "" {
		return settings, nil
	}
	err := json.Unmarshal([]byte(inbound.Settings), settings)
	return settings, err
}

func ipsecBlockFor(inbound *model.Inbound, settings *ipsecSettings) (net.IP, int) {
	return vpnBlock(settings.effectiveRanges(), protocolBase("ipsec"), inbound.Id)
}

func (s *IpsecService) GetSubnetForInbound(inbound *model.Inbound) string {
	settings, err := s.parseSettings(inbound)
	if err != nil {
		settings = &ipsecSettings{}
	}
	netAddr, prefix := ipsecBlockFor(inbound, settings)
	return fmt.Sprintf("%s/%d", netAddr.String(), prefix)
}

func (s *IpsecService) GetSubnetsForInbound(inbound *model.Inbound) []string {
	return []string{s.GetSubnetForInbound(inbound)}
}

func (s *IpsecService) GetTproxyPort(inbound *model.Inbound) int {
	return 12300 + inbound.Id
}

func (s *IpsecService) GetDokodemoConfig(inbound *model.Inbound) *xray.InboundConfig {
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

func (s *IpsecService) InitIpsec() {
	inbounds, err := s.GetIpsecInbounds()
	if err != nil || len(inbounds) == 0 {
		return
	}
	logger.Info("IPsec: initializing services for", len(inbounds), "inbound(s)")
	if err := s.GenerateAllConfigs(); err != nil {
		logger.Warning("IPsec: failed to generate configs:", err)
		return
	}
	if err := s.SetupRouting(); err != nil {
		logger.Warning("IPsec: failed to setup routing:", err)
	}
	if err := s.RestartServices(); err != nil {
		logger.Warning("IPsec: failed to restart services:", err)
	}
}

type atomicFileWrite struct {
	Path string
	Data []byte
	Perm os.FileMode
}

var atomicRenameFn = os.Rename

func commitAtomicFileSet(writes []atomicFileWrite) error {
	if len(writes) == 0 {
		return nil
	}
	type backup struct {
		path    string
		existed bool
		data    []byte
		perm    os.FileMode
	}
	backups := make([]backup, len(writes))
	tmps := make([]string, 0, len(writes))
	cleanupTmps := func() {
		for _, p := range tmps {
			_ = os.Remove(p)
		}
	}

	// Phase 1: Stage all temporary files before touching any live config.
	for i, w := range writes {
		if info, err := os.Stat(w.Path); err == nil {
			prev, rerr := os.ReadFile(w.Path)
			if rerr != nil {
				cleanupTmps()
				return rerr
			}
			backups[i] = backup{path: w.Path, existed: true, data: prev, perm: info.Mode().Perm()}
		} else if !os.IsNotExist(err) {
			cleanupTmps()
			return err
		} else {
			backups[i] = backup{path: w.Path, existed: false, perm: w.Perm}
		}

		tmp := w.Path + ".tmp"
		if err := os.WriteFile(tmp, w.Data, w.Perm); err != nil {
			cleanupTmps()
			return err
		}
		tmps = append(tmps, tmp)
	}

	// Phase 2: Replace live files; on any failure roll back all already-replaced files.
	for i, w := range writes {
		tmp := w.Path + ".tmp"
		if err := atomicRenameFn(tmp, w.Path); err != nil {
			cleanupTmps()
			for j := i - 1; j >= 0; j-- {
				b := backups[j]
				if b.existed {
					rbTmp := b.path + ".rollback.tmp"
					if werr := os.WriteFile(rbTmp, b.data, b.perm); werr == nil {
						if rerr := os.Rename(rbTmp, b.path); rerr != nil {
							_ = os.Remove(rbTmp)
							_ = os.WriteFile(b.path, b.data, b.perm)
						}
					} else {
						_ = os.WriteFile(b.path, b.data, b.perm)
					}
				} else {
					_ = os.Remove(b.path)
				}
			}
			return err
		}
	}
	return nil
}

func (s *IpsecService) GenerateAllConfigs() error {
	inbounds, err := s.GetIpsecInbounds()
	if err != nil {
		return err
	}
	type stagedIpsec struct {
		base    string
		conf    string
		certPEM []byte
		keyPEM  []byte
	}
	staged := make([]stagedIpsec, 0, len(inbounds))
	activeFiles := make(map[string]bool, len(inbounds))
	for _, inbound := range inbounds {
		if !inbound.Enable {
			continue
		}
		settings, err := s.parseSettings(inbound)
		if err != nil {
			return fmt.Errorf("ipsec inbound %d settings invalid: %w", inbound.Id, err)
		}
		if strings.ContainsAny(settings.ServerAddr, "\r\n\"\\") || strings.ContainsAny(settings.Psk, "\r\n\"\\") {
			return fmt.Errorf("ipsec inbound %d contains invalid characters in serverAddr or psk", inbound.Id)
		}
		base := fmt.Sprintf("ipsec-%d", inbound.Id)
		var certPEM, keyPEM []byte
		if settings.authMode() == "eap-mschapv2" {
			certPEM, keyPEM = []byte(strings.TrimSpace(settings.Certificate)), []byte(strings.TrimSpace(settings.Key))
			if settings.TlsUseFile && strings.TrimSpace(settings.CertificateFile) != "" && strings.TrimSpace(settings.KeyFile) != "" {
				certPath, err1 := validateIpsecCertPath(settings.CertificateFile)
				if err1 != nil {
					return fmt.Errorf("ipsec inbound %d certificate file: %w", inbound.Id, err1)
				}
				keyPath, err2 := validateIpsecCertPath(settings.KeyFile)
				if err2 != nil {
					return fmt.Errorf("ipsec inbound %d key file: %w", inbound.Id, err2)
				}
				var rerr error
				certPEM, rerr = os.ReadFile(certPath)
				if rerr != nil {
					return fmt.Errorf("ipsec inbound %d certificate file: %w", inbound.Id, rerr)
				}
				keyPEM, rerr = os.ReadFile(keyPath)
				if rerr != nil {
					return fmt.Errorf("ipsec inbound %d key file: %w", inbound.Id, rerr)
				}
			}
			if len(strings.TrimSpace(string(certPEM))) == 0 || len(strings.TrimSpace(string(keyPEM))) == 0 {
				return fmt.Errorf("ipsec inbound %d eap-mschapv2 requires a valid certificate and private key", inbound.Id)
			}
			if ca := strings.TrimSpace(settings.CaCert); ca != "" {
				certPEM = append(append(certPEM, '\n'), ca...)
			}
		}
		conf := applyCoreConfigOverride("ipsec", inbound.Id, base+".conf", s.buildConnConf(inbound, settings))
		if strings.TrimSpace(conf) == "" {
			return fmt.Errorf("ipsec inbound %d generated empty config", inbound.Id)
		}
		staged = append(staged, stagedIpsec{base: base, conf: conf, certPEM: certPEM, keyPEM: keyPEM})
		activeFiles[base+".conf"] = true
	}

	if len(staged) > 0 {
		for _, dir := range []struct {
			path string
			perm os.FileMode
		}{
			{ipsecConfigRoot, 0o755},
			{swanctlConfDir, 0o755},
			{swanctlX509, 0o755},
			{swanctlPrivate, 0o700},
		} {
			if err := os.MkdirAll(dir.path, dir.perm); err != nil {
				return err
			}
		}
	}

	var writes []atomicFileWrite
	for _, item := range staged {
		if len(item.certPEM) > 0 {
			writes = append(writes,
				atomicFileWrite{
					Path: filepath.Join(swanctlX509, item.base+"-server.pem"),
					Data: item.certPEM,
					Perm: 0o644,
				},
				atomicFileWrite{
					Path: filepath.Join(swanctlPrivate, item.base+"-server.key"),
					Data: item.keyPEM,
					Perm: 0o600,
				},
			)
		}
		writes = append(writes, atomicFileWrite{
			Path: filepath.Join(swanctlConfDir, item.base+".conf"),
			Data: []byte(item.conf),
			Perm: 0o600,
		})
	}
	if err := commitAtomicFileSet(writes); err != nil {
		return err
	}
	if entries, err := os.ReadDir(swanctlConfDir); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ipsecInboundConfPrefix) && strings.HasSuffix(e.Name(), ".conf") && !activeFiles[e.Name()] {
				_ = os.Remove(filepath.Join(swanctlConfDir, e.Name()))
			}
		}
	}
	return nil
}

func (s *IpsecService) buildConnConf(inbound *model.Inbound, settings *ipsecSettings) string {
	base := fmt.Sprintf("ipsec-%d", inbound.Id)
	id := strings.TrimSpace(settings.ServerAddr)
	if id == "" {
		id = (&Ikev2Service{}).getServerIP()
	}
	if id == "" {
		id = "vpn-ui"
	}

	var b strings.Builder
	b.WriteString("# Auto-generated by vpn-ui IPsec service — do not edit\n")
	b.WriteString("connections {\n")
	b.WriteString(fmt.Sprintf("    %s {\n", base))
	switch settings.authMode() {
	case "psk-xauth":
		b.WriteString("        version = 1\n")
		b.WriteString("        aggressive = no\n")
	default:
		b.WriteString("        version = 2\n")
	}
	b.WriteString("        unique = never\n")
	b.WriteString("        mobike = yes\n")
	b.WriteString("        encap = yes\n")
	b.WriteString("        fragmentation = yes\n")
	b.WriteString("        dpd_delay = 300s\n")
	b.WriteString("        rekey_time = 4h\n")
	if settings.authMode() == "psk" {
		b.WriteString(fmt.Sprintf("        pools = %s\n", ikev2PoolName(base)))
	} else {
		b.WriteString("        pools = radius\n")
	}
	b.WriteString("        proposals = aes256gcm16-prfsha256-modp2048,aes256gcm16-prfsha256-ecp256,aes256-sha256-modp2048,aes128-sha256-modp2048,aes256-sha1-modp1024,default\n")

	switch settings.authMode() {
	case "psk":
		b.WriteString("        local {\n            auth = psk\n        }\n")
		b.WriteString("        remote {\n            auth = psk\n        }\n")
	case "psk-xauth":
		b.WriteString("        local {\n            auth = psk\n        }\n")
		b.WriteString("        remote {\n            auth = psk\n        }\n")
		b.WriteString("        remote-2 {\n            auth = xauth-radius\n        }\n")
	default:
		b.WriteString("        send_cert = always\n")
		b.WriteString("        send_certreq = no\n")
		b.WriteString("        local {\n")
		b.WriteString("            auth = pubkey\n")
		b.WriteString(fmt.Sprintf("            certs = %s-server.pem\n", base))
		b.WriteString(fmt.Sprintf("            id = %s\n", id))
		b.WriteString("        }\n")
		b.WriteString("        remote {\n            auth = eap-radius\n            eap_id = %any\n        }\n")
	}

	b.WriteString("        children {\n")
	b.WriteString("            net {\n")
	b.WriteString("                local_ts = 0.0.0.0/0\n")
	b.WriteString("                esp_proposals = aes256gcm16-modp2048,aes256gcm16-ecp256,aes256gcm16,aes256-sha256-modp2048,aes256-sha256,aes128-sha256,aes256-sha1,default\n")
	b.WriteString("                rekey_time = 1h\n")
	b.WriteString("            }\n")
	b.WriteString("        }\n")
	b.WriteString("    }\n")
	b.WriteString("}\n")

	if settings.authMode() == "psk" {
		if blockNet, prefix := ipsecBlockFor(inbound, settings); blockNet != nil {
			b.WriteString("pools {\n")
			b.WriteString(fmt.Sprintf("    %s {\n", ikev2PoolName(base)))
			b.WriteString(fmt.Sprintf("        addrs = %s/%d\n", blockNet.String(), prefix))
			if settings.Dns1 != "" || settings.Dns2 != "" {
				dns := strings.Trim(strings.Join([]string{strings.TrimSpace(settings.Dns1), strings.TrimSpace(settings.Dns2)}, ", "), ", ")
				if dns != "" {
					b.WriteString(fmt.Sprintf("        dns = %s\n", dns))
				}
			}
			b.WriteString("    }\n")
			b.WriteString("}\n")
		}
	}
	if (settings.authMode() == "psk" || settings.authMode() == "psk-xauth") && strings.TrimSpace(settings.Psk) != "" {
		escaped := strings.ReplaceAll(strings.TrimSpace(settings.Psk), `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		b.WriteString("secrets {\n")
		b.WriteString(fmt.Sprintf("    ike-%s {\n        secret = \"%s\"\n    }\n", base, escaped))
		b.WriteString("}\n")
	}
	return b.String()
}

func validateIpsecCertPath(raw string) (string, error) {
	clean := filepath.Clean(strings.TrimSpace(raw))
	if !filepath.IsAbs(clean) || strings.Contains(clean, "..") {
		return "", fmt.Errorf("certificate path must be absolute")
	}
	for _, prefix := range []string{"/etc/ssl/", "/etc/letsencrypt/", "/etc/xray/", "/etc/vpn-ui/", "/etc/swanctl/", "/root/cert/"} {
		if strings.HasPrefix(clean, prefix) {
			return clean, nil
		}
	}
	return "", fmt.Errorf("certificate path %q is outside allowed certificate directories", clean)
}

func (s *IpsecService) SetupRouting() error {
	run := func(name string, args ...string) error {
		return exec.Command(name, args...).Run()
	}
	if err := runRequiredNetworkCommands(run,
		[]string{"sysctl", "-w", "net.ipv4.ip_forward=1"},
		[]string{"modprobe", "esp4"},
		[]string{"modprobe", "xfrm_user"},
	); err != nil {
		return fmt.Errorf("IPsec prerequisites: %w", err)
	}
	if err := ensureVpnPolicyRoute(run); err != nil {
		return fmt.Errorf("IPsec policy routing: %w", err)
	}
	return s.nftService.ApplyNftRules()
}

func (s *IpsecService) RestartServices() error {
	migrateFromSystemd()
	if backend.HasStrongswanBundle() || daemonInstalled("charon") {
		return syncCharon()
	}
	_, err := restartIpsecService()
	return err
}

func (s *IpsecService) StopServices() error {
	if backend.HasStrongswanBundle() || daemonInstalled("charon") {
		return procMgr.Stop(ikev2ProcName)
	}
	return stopIpsecService()
}

func (s *IpsecService) KillClientIP(inbound *model.Inbound, ip string) error {
	return killIkev2ByIP(swanctlBin(), ip)
}

func ipsecIPActive(ip string) bool {
	return ikev2IPActive(ip)
}

// IpsecHealthCheck probes actual daemon operational readiness (not just binary presence).
func IpsecHealthCheck() (bool, string) {
	if backend.HasStrongswanBundle() || daemonInstalled("charon") {
		if !procMgr.IsRunning(ikev2ProcName) {
			needed, err := charonNeeded()
			if err != nil {
				return false, "could not determine shared charon requirements: " + err.Error()
			}
			if !needed {
				return true, "charon idle (no enabled IPsec/IKEv2/L2TP inbounds)"
			}
			return false, "charon process is not running"
		}
		out, err := exec.Command(swanctlBin(), "--stats").CombinedOutput()
		if err != nil {
			return false, "swanctl --stats failed: " + strings.TrimSpace(string(out))
		}
		if _, statErr := os.Stat(viciSocket); statErr != nil {
			return false, "vici control socket missing at " + viciSocket
		}
		return true, "charon + vici healthy"
	}
	if !ipsecAvailable() {
		return false, "strongSwan/libreswan not installed"
	}
	if systemctlActive("ipsec") || bundledPlutoRunning() {
		out, err := exec.Command(ipsecCmd(), "status").CombinedOutput()
		if err != nil {
			return false, "ipsec status failed: " + strings.TrimSpace(string(out))
		}
		return true, "ipsec daemon healthy"
	}
	return false, "ipsec daemon is stopped"
}

func ipsecAvailableVersion() string {
	if v := daemonVersion("charon"); v != "" {
		return v
	}
	return "5.9.14"
}

func ipsecInboundCount() int {
	inbounds, err := (&IpsecService{}).GetIpsecInbounds()
	if err != nil {
		return 0
	}
	return len(inbounds)
}

func ipsecConfigTargets(inbound *model.Inbound) []string {
	if inbound == nil {
		return nil
	}
	return []string{fmt.Sprintf("ipsec-%d.conf", inbound.Id)}
}

func ipsecParsePort(port int) string {
	if port <= 0 {
		return "500/4500"
	}
	return strconv.Itoa(port)
}
