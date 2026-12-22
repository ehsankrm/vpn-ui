package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestCoreCatalogIncludesIpsecAndSoftEther(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "core_catalog.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	if got := protocolCoreName("ipsec"); got != "ipsec" {
		t.Fatalf("protocolCoreName(ipsec) = %q, want ipsec", got)
	}
	if got := protocolCoreName("softether"); got != "softether" {
		t.Fatalf("protocolCoreName(softether) = %q, want softether", got)
	}
	if !isVpnProtocol(model.IPSEC) || !isVpnProtocol(model.SOFTETHER) {
		t.Fatalf("expected IPSEC and SOFTETHER to be registered in isVpnProtocol")
	}
	if protocolBase("ipsec") != 10 || protocolBase("softether") != 11 {
		t.Fatalf("unexpected protocolBase: ipsec=%d softether=%d", protocolBase("ipsec"), protocolBase("softether"))
	}

	var cs CoreService
	cat := cs.CoreCatalog()
	seen := map[string]bool{}
	for _, c := range cat {
		seen[c.Name] = true
	}
	if !seen["ipsec"] || !seen["softether"] {
		t.Fatalf("expected ipsec and softether in CoreCatalog, got %v", seen)
	}

	if ok, _ := SoftEtherHealthCheck(); ok {
		t.Fatalf("SoftEtherHealthCheck must not report healthy when softether is not installed/running")
	}
}

func TestSoftEtherLogSanitization(t *testing.T) {
	raw := "UserPasswordSet alice /PASSWORD:supersecret123 secret=topsecret psk=mypsk"
	clean := sanitizeSecretLog(raw)
	if strings.Contains(clean, "supersecret123") || strings.Contains(clean, "topsecret") || strings.Contains(clean, "mypsk") {
		t.Fatalf("sanitizeSecretLog leaked secret: %q", clean)
	}
}

func TestIkev2DualNativeAndStrongSwanConfigAndProfiles(t *testing.T) {
	svc := &Ikev2Service{}
	cert, key, ca, err := svc.GenerateSelfSignedCert("vpn.example.com")
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert: %v", err)
	}

	inb := &model.Inbound{
		Id:       42,
		Protocol: model.IKEV2,
		Remark:   "Dual IKEv2",
		Enable:   true,
	}
	st := &ikev2Settings{
		ServerAddr:  "vpn.example.com",
		AuthMode:    "eap-mschapv2",
		Dns1:        "1.1.1.1",
		Dns2:        "8.8.8.8",
		Certificate: cert,
		Key:         key,
		CaCert:      ca,
		Clients: []ikev2Client{
			{ID: "alice", Password: "pw1", Email: "alice@example.com", Enable: true},
		},
	}

	conf := svc.buildConnConf(inb, st)
	for _, want := range []string{
		"mobike = yes",
		"encap = yes",
		"send_certreq = no",
		"send_cert = always",
		"aes256gcm16-prfsha256-modp2048",
		"aes256gcm16-modp2048",
		"default",
		"eap-radius",
	} {
		if !strings.Contains(conf, want) {
			t.Fatalf("buildConnConf missing %q:\n%s", want, conf)
		}
	}

	rawSt, _ := json.Marshal(st)
	inb.Settings = string(rawSt)

	mc, mcName, err := svc.BuildIkev2MobileConfig(inb, "alice@example.com")
	if err != nil {
		t.Fatalf("BuildIkev2MobileConfig: %v", err)
	}
	if !strings.HasSuffix(mcName, ".mobileconfig") {
		t.Fatalf("unexpected mobileconfig name: %s", mcName)
	}
	mcStr := string(mc)
	for _, want := range []string{
		"<string>IKEv2</string>",
		"<string>com.apple.security.root</string>",
		"<string>vpn.example.com</string>",
		"<string>alice</string>",
	} {
		if !strings.Contains(mcStr, want) {
			t.Fatalf("mobileconfig missing %q", want)
		}
	}

	ss, ssName, err := svc.BuildIkev2StrongSwanProfile(inb, "alice@example.com")
	if err != nil {
		t.Fatalf("BuildIkev2StrongSwanProfile: %v", err)
	}
	if !strings.HasSuffix(ssName, ".sswan") {
		t.Fatalf("unexpected sswan name: %s", ssName)
	}
	if !strings.Contains(string(ss), `"ikev2-eap"`) || !strings.Contains(string(ss), `"vpn.example.com"`) {
		t.Fatalf("unexpected sswan profile: %s", string(ss))
	}
}

func TestIpsecAndSoftEtherDokodemoAndRadiusNAS(t *testing.T) {
	ipsecSvc := &IpsecService{}
	seSvc := &SoftEtherService{}

	ipsecInb := &model.Inbound{Id: 101, Protocol: model.IPSEC, Tag: "inbound-101", Enable: true}
	seInb := &model.Inbound{Id: 102, Protocol: model.SOFTETHER, Tag: "inbound-102", Enable: true}

	if cfg := ipsecSvc.GetDokodemoConfig(ipsecInb); cfg == nil || cfg.Protocol != "dokodemo-door" || cfg.Port != 12401 {
		t.Fatalf("unexpected ipsec dokodemo config: %+v", cfg)
	}
	if cfg := seSvc.GetDokodemoConfig(seInb); cfg == nil || cfg.Protocol != "dokodemo-door" || cfg.Port != 12402 {
		t.Fatalf("unexpected softether dokodemo config: %+v", cfg)
	}

	if p, id, err := parseNASIdentifier("ipsec"); err != nil || p != "ipsec" || id != 0 {
		t.Fatalf("parseNASIdentifier(ipsec) = (%q, %d, %v)", p, id, err)
	}
	if p, id, err := parseNASIdentifier("softether"); err != nil || p != "softether" || id != 0 {
		t.Fatalf("parseNASIdentifier(softether) = (%q, %d, %v)", p, id, err)
	}
}

func TestCharonNeededAndSharedRadiusForIpsecAndIkev2(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "shared_charon.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()

	ipsecSettings, _ := json.Marshal(ipsecSettings{
		AuthMode: "eap-mschapv2",
		IpRanges: []string{"10.10.2.2-10.10.2.254"},
		Clients:  []ikev2Client{{ID: "ipsec_alice", Password: "pw1", Email: "ipsec_alice@test", Enable: true}},
	})
	ipsecInb := &model.Inbound{Id: 501, Protocol: model.IPSEC, Tag: "ipsec-501", Enable: true, Settings: string(ipsecSettings)}
	if err := db.Create(ipsecInb).Error; err != nil {
		t.Fatalf("create ipsec inbound: %v", err)
	}

	needed, err := charonNeeded()
	if err != nil {
		t.Fatalf("charonNeeded() error: %v", err)
	}
	if !needed {
		t.Fatalf("charonNeeded() = false for ipsec-only inbound, want true")
	}

	rs := &RadiusService{}
	ib, err := rs.findClientInbound("ikev2", "ipsec_alice")
	if err != nil {
		t.Fatalf("findClientInbound(ikev2, ipsec_alice) failed: %v", err)
	}
	if ib.Id != 501 || ib.Protocol != model.IPSEC {
		t.Fatalf("got inbound (%d, %s), want (501, ipsec)", ib.Id, ib.Protocol)
	}

	ip, denied := rs.getClientIP("ikev2", 0, "ipsec_alice", "", 0)
	if denied || ip == nil || !strings.HasPrefix(ip.String(), "10.10.2.") {
		t.Fatalf("getClientIP = (%v, denied=%v), want 10.10.2.x and denied=false", ip, denied)
	}
}


func TestCharonNeededFailsClosedOnMalformedGREInboundSettings(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "charon_gre_settings_error.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	if err := database.GetDB().Create(&model.Inbound{
		Id: 710, Protocol: model.GRE, Tag: "gre-710", Enable: true, Settings: "{invalid-json",
	}).Error; err != nil {
		t.Fatalf("create malformed GRE inbound: %v", err)
	}
	if needed, err := charonNeeded(); err == nil {
		t.Fatalf("charonNeeded() = (%v, nil), want malformed GRE settings error", needed)
	}
}

func TestCharonNeededKeepsGRERequirementWhenPSKIsMissing(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "charon_gre_missing_psk.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	if err := database.GetDB().Create(&model.Inbound{
		Id: 711, Protocol: model.GRE, Tag: "gre-711", Enable: true,
		Settings: `{"ipsecEnable":true,"ipsecPsk":""}`,
	}).Error; err != nil {
		t.Fatalf("create GRE inbound: %v", err)
	}
	needed, err := charonNeeded()
	if err != nil {
		t.Fatalf("charonNeeded(): %v", err)
	}
	if !needed {
		t.Fatal("charonNeeded() = false with GRE IPsec enabled but PSK missing; shared charon must remain required")
	}
}

func TestMobileConfigXMLValidityAndContainment(t *testing.T) {
	svc := &Ikev2Service{}
	cert, key, ca, err := svc.GenerateSelfSignedCert("vpn.example.com")
	if err != nil {
		t.Fatalf("GenerateSelfSignedCert: %v", err)
	}
	st, _ := json.Marshal(ikev2Settings{
		ServerAddr:  "vpn.example.com",
		AuthMode:    "eap-mschapv2",
		Certificate: cert,
		Key:         key,
		CaCert:      ca,
		Clients:     []ikev2Client{{ID: "user&1", Password: "p<w>", Email: "u1@test", Enable: true}},
	})
	inb := &model.Inbound{Id: 77, Protocol: model.IKEV2, Remark: "Test & Co <IKEv2>", Enable: true, Settings: string(st)}
	mc, _, err := svc.BuildIkev2MobileConfig(inb, "u1@test")
	if err != nil {
		t.Fatalf("BuildIkev2MobileConfig: %v", err)
	}
	var doc any
	if err := xml.Unmarshal(mc, &doc); err != nil {
		t.Fatalf("mobileconfig is invalid XML: %v\n%s", err, string(mc))
	}

	_, space, _ := net.ParseCIDR(vpnAddrSpace)
	for _, cidr := range []string{"10.10.2.0/24", "10.11.2.0/24"} {
		ip, _, _ := net.ParseCIDR(cidr)
		if !space.Contains(ip) {
			t.Fatalf("%s not contained in vpnAddrSpace %s", cidr, vpnAddrSpace)
		}
	}
}

func TestSharedCharonLifecycleAndAmbiguity(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "charon_lifecycle.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()

	ipsecSt, _ := json.Marshal(ipsecSettings{
		AuthMode: "eap-mschapv2",
		IpRanges: []string{"10.10.3.2-10.10.3.254"},
		Clients:  []ikev2Client{{ID: "shared_user", Password: "pw1", Email: "u_ipsec@test", Enable: true}},
	})
	ikev2St, _ := json.Marshal(ikev2Settings{
		AuthMode: "eap-mschapv2",
		IpRanges: []string{"10.6.3.2-10.6.3.254"},
		Clients:  []ikev2Client{{ID: "shared_user", Password: "pw2", Email: "u_ikev2@test", Enable: true}},
	})
	db.Create(&model.Inbound{Id: 601, Protocol: model.IPSEC, Tag: "ipsec-601", Enable: true, Settings: string(ipsecSt)})
	db.Create(&model.Inbound{Id: 602, Protocol: model.IKEV2, Tag: "ikev2-602", Enable: true, Settings: string(ikev2St)})

	rs := &RadiusService{}
	// Duplicate username across ipsec + ikev2 must fail closed.
	if _, _, err := rs.resolveIkev2AuthInboundAndIdentity(db, 0, "shared_user"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous error for duplicate username across ipsec & ikev2, got %v", err)
	}

	// Disable ikev2 inbound -> charonNeeded() must stay true for ipsec, and resolver must pick ipsec!
	db.Model(&model.Inbound{}).Where("id = ?", 602).Update("enable", false)
	needed, err := charonNeeded()
	if err != nil {
		t.Fatalf("charonNeeded() error after disabling IKEv2: %v", err)
	}
	if !needed {
		t.Fatalf("charonNeeded() must remain true when ikev2 is disabled and ipsec is enabled")
	}
	ib, ident, err := rs.resolveIkev2AuthInboundAndIdentity(db, 0, "shared_user")
	if err != nil || ib.Protocol != model.IPSEC || ident != "u_ipsec@test" {
		t.Fatalf("resolveIkev2AuthInboundAndIdentity = (%v, %q, %v), want ipsec u_ipsec@test", ib.Protocol, ident, err)
	}

	// Disable ipsec inbound -> charonNeeded() becomes false.
	db.Model(&model.Inbound{}).Where("id = ?", 601).Update("enable", false)
	needed, err = charonNeeded()
	if err != nil {
		t.Fatalf("charonNeeded() error after disabling IPsec: %v", err)
	}
	if needed {
		t.Fatalf("charonNeeded() must be false when both ikev2 and ipsec are disabled")
	}
}

func TestSoftEtherLocalBridgeTapAndUserSync(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "se_sync.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "vpncmd.log")
	vpncmdPath := filepath.Join(tmp, "vpncmd")
	script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\nif echo \"$*\" | grep -q UserList; then echo 'User Name | stale_user'; fi\nif echo \"$*\" | grep -q UserGet; then echo 'Description | vpn-ui'; fi\nexit 0\n"
	if err := os.WriteFile(vpncmdPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock vpncmd: %v", err)
	}
	t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))
	var settingService SettingService
	if err := settingService.SetRadiusSecret("test-radius-secret"); err != nil {
		t.Fatalf("set test RADIUS secret: %v", err)
	}

	seSt, _ := json.Marshal(softetherSettings{
		HubName:  "VPN_77",
		AuthMode: "radius",
		IpRanges: []string{"10.11.7.2-10.11.7.254"},
		Clients:  []ikev2Client{{ID: "se_alice", Password: "pw", Email: "se_alice@test", Enable: true}},
	})
	svc := &SoftEtherService{}
	if err := svc.syncRuntimeHubs([]*model.Inbound{{Id: 77, Protocol: model.SOFTETHER, Port: 5555, Enable: true, Settings: string(seSt)}}); err != nil {
		t.Fatalf("syncRuntimeHubs: %v", err)
	}

	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read vpncmd log: %v", err)
	}
	out := string(raw)
	for _, want := range []string{
		"BridgeCreate VPN_77 /DEVICE:se77 /TAP:yes",
		"SecureNatHostSet /MAC:none /IP:10.11.7.254",
		"NatDisable",
		"DhcpSet /START:10.11.7.2 /END:10.11.7.253",
		"UserCreate se_alice",
		"UserDelete stale_user",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("vpncmd log missing %q:\n%s", want, out)
		}
	}
}

func TestSoftEtherRbridgeAdapterTwoConcurrentClients(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "se_rbridge.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()

	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "vpncmd_rbridge.log")
	vpncmdPath := filepath.Join(tmp, "vpncmd")
	script := `#!/bin/sh
echo "$*" >> ` + logFile + `
if [ -f ` + filepath.Join(tmp, "fail_vpncmd") + ` ]; then
  echo "vpncmd connection refused" >&2
  exit 2
fi
if echo "$*" | grep -q SessionList; then
  printf "Session Name |SID-SECURENAT-1\nUser Name |SecureNat\nClient IP Address |127.0.0.1\nSession Name |SID-ALICE-1\nUser Name |se_alice\nClient IP Address |198.51.100.10\nSession Name |SID-BOB-2\nUser Name |se_bob\nClient IP Address |198.51.100.11\n"
elif echo "$*" | grep -q IpTable; then
  printf "Session Name |SID-SECURENAT-1\nIP Address |10.11.7.1 (Static)\nSession Name |SID-ALICE-1\nIP Address |10.11.7.2 (DHCP)\nSession Name |SID-BOB-2\nIP Address |10.11.7.3 (DHCP)\n"
fi
exit 0
`
	if err := os.WriteFile(vpncmdPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock vpncmd: %v", err)
	}
	t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))

	// Unsafe hub name must be sanitized to VPN_707.
	unsafe := &softetherSettings{HubName: "bad /CMD:evil"}
	if got := unsafe.effectiveHub(707); got != "VPN_707" {
		t.Fatalf("effectiveHub(unsafe) = %q, want VPN_707", got)
	}

	seSt, _ := json.Marshal(softetherSettings{
		HubName:  "VPN_707",
		AuthMode: "radius",
		IpRanges: []string{"10.11.7.2-10.11.7.254"},
		Clients: []ikev2Client{
			{ID: "se_alice", Password: "p1", Email: "alice@se.test", Enable: true},
			{ID: "se_bob", Password: "p2", Email: "bob@se.test", Enable: true},
		},
	})
	if err := db.Create(&model.Inbound{Id: 707, Protocol: model.SOFTETHER, Tag: "se-707", Enable: true, Settings: string(seSt)}).Error; err != nil {
		t.Fatalf("create softether inbound: %v", err)
	}

	svc := &SoftEtherService{}
	live, err := svc.Poll()
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(live) != 2 {
		t.Fatalf("expected 2 concurrent live sessions (SecureNat ignored), got %d: %+v", len(live), live)
	}
	byEmail := map[string]string{}
	for _, l := range live {
		byEmail[l.Email] = l.IP
	}
	if byEmail["alice@se.test"] != "10.11.7.2" || byEmail["bob@se.test"] != "10.11.7.3" {
		t.Fatalf("unexpected IP mapping: %+v", byEmail)
	}

	// Evict only Bob.
	for _, l := range live {
		if l.Email == "bob@se.test" {
			if err := svc.Evict(l); err != nil {
				t.Fatalf("Evict(bob): %v", err)
			}
		}
	}
	raw, _ := os.ReadFile(logFile)
	if !strings.Contains(string(raw), "/HUB:VPN_707 /CMD SessionDisconnect SID-BOB-2") {
		t.Fatalf("expected SessionDisconnect for SID-BOB-2, got:\n%s", string(raw))
	}

	// When vpncmd fails, Poll must return an error so Sweeper skips the tick instead of retiring active sessions.
	if err := os.WriteFile(filepath.Join(tmp, "fail_vpncmd"), []byte("1"), 0o644); err != nil {
		t.Fatalf("write fail_vpncmd: %v", err)
	}
	if _, err := svc.Poll(); err == nil {
		t.Fatalf("expected Poll() error when vpncmd fails")
	}
}

func TestIpsecRejectsUnsafeConfigAndSoftEtherRejectsEmptySHA256(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "ipsec_guard.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()

	badSt, _ := json.Marshal(ipsecSettings{
		ServerAddr: "bad\nserver",
		Psk:        "psk123",
	})
	if err := db.Create(&model.Inbound{
		Id:       801,
		Protocol: model.IPSEC,
		Tag:      "ipsec-801",
		Enable:   true,
		Settings: string(badSt),
	}).Error; err != nil {
		t.Fatalf("create bad ipsec inbound: %v", err)
	}

	svc := &IpsecService{}
	if err := svc.GenerateAllConfigs(); err == nil {
		t.Fatalf("expected IpsecService.GenerateAllConfigs to reject newline in ServerAddr")
	}

	if err := downloadAndVerifySHA256("http://127.0.0.1:0/unused.tar.gz", filepath.Join(t.TempDir(), "out.tar.gz"), ""); err == nil {
		t.Fatalf("expected downloadAndVerifySHA256 to reject empty expectedSHA256")
	}
}

func TestCommitAtomicFileSetRollbackOnThirdFileFailure(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "f1.conf")
	f2 := filepath.Join(dir, "f2.conf")
	f3 := filepath.Join(dir, "f3.conf")

	if err := os.WriteFile(f1, []byte("old-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("old-2"), 0o600); err != nil {
		t.Fatal(err)
	}

	origRename := atomicRenameFn
	t.Cleanup(func() { atomicRenameFn = origRename })
	calls := 0
	atomicRenameFn = func(oldpath, newpath string) error {
		calls++
		if calls == 3 {
			return os.ErrPermission
		}
		return os.Rename(oldpath, newpath)
	}

	err := commitAtomicFileSet([]atomicFileWrite{
		{Path: f1, Data: []byte("new-1"), Perm: 0o600},
		{Path: f2, Data: []byte("new-2"), Perm: 0o600},
		{Path: f3, Data: []byte("new-3"), Perm: 0o600},
	})
	if err == nil {
		t.Fatalf("expected commitAtomicFileSet to fail on 3rd file rename")
	}

	b1, _ := os.ReadFile(f1)
	b2, _ := os.ReadFile(f2)
	if string(b1) != "old-1" || string(b2) != "old-2" {
		t.Fatalf("expected rollback to old-1/old-2, got %q / %q", string(b1), string(b2))
	}
	if _, statErr := os.Stat(f3); !os.IsNotExist(statErr) {
		t.Fatalf("expected f3 not to exist after rollback, got %v", statErr)
	}
	for _, p := range []string{f1 + ".tmp", f2 + ".tmp", f3 + ".tmp"} {
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Fatalf("expected tmp file %s to be cleaned up", p)
		}
	}
}

func TestIpsecEapRequiresCertAndRestrictsPathAndEscapesPsk(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "ipsec_eap.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()

	// 1. EAP without cert/key must fail.
	noCertSt, _ := json.Marshal(ipsecSettings{ServerAddr: "vpn.test", AuthMode: "eap-mschapv2"})
	_ = db.Create(&model.Inbound{Id: 901, Protocol: model.IPSEC, Tag: "ipsec-901", Enable: true, Settings: string(noCertSt)}).Error
	svc := &IpsecService{}
	if err := svc.GenerateAllConfigs(); err == nil {
		t.Fatalf("expected EAP without cert/key to fail")
	}

	// 2. Arbitrary path outside allowed cert dirs must fail.
	badPathSt, _ := json.Marshal(ipsecSettings{
		ServerAddr: "vpn.test", AuthMode: "eap-mschapv2", TlsUseFile: true,
		CertificateFile: "/etc/shadow", KeyFile: "/etc/passwd",
	})
	_ = db.Model(&model.Inbound{}).Where("id = ?", 901).Update("settings", string(badPathSt)).Error
	if err := svc.GenerateAllConfigs(); err == nil {
		t.Fatalf("expected arbitrary CertificateFile /etc/shadow to be rejected")
	}

	// 3. PSK escaping in buildConnConf.
	conf := svc.buildConnConf(&model.Inbound{Id: 902}, &ipsecSettings{
		ServerAddr: "vpn.test", AuthMode: "psk", Psk: `my"secret\key`,
	})
	if !strings.Contains(conf, `secret = "my\"secret\\key"`) {
		t.Fatalf("expected escaped quoted PSK, got:\n%s", conf)
	}
}

func TestConfigCountIndependentOfLimitIP(t *testing.T) {
	five := 5
	zero := 0
	sixtyFive := 65
	if err := validateClientLimits([]model.Client{{
		Email: "cfg@test", LimitIP: 1, WgConfigCount: &five, AwgConfigCount: &five, GreConfigCount: &five,
	}}); err != nil {
		t.Fatalf("expected limitIp=1 with ConfigCount=5 to be allowed, got: %v", err)
	}
	if err := validateClientLimits([]model.Client{{Email: "cfg0@test", WgConfigCount: &zero}}); err == nil {
		t.Fatalf("expected ConfigCount=0 to be rejected")
	}
	if err := validateClientLimits([]model.Client{{Email: "cfg65@test", GreConfigCount: &sixtyFive}}); err == nil {
		t.Fatalf("expected ConfigCount=65 to be rejected")
	}
	if effectiveProtocolConfigCount(nil) != 1 {
		t.Fatalf("expected blank ConfigCount to default to 1")
	}
}

func TestRenameAccountUpdatesQuotaAllocationAndAllowsRefund(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "rename_alloc.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()
	_ = db.AutoMigrate(&model.Quota{}, &model.QuotaCreditLot{}, &model.QuotaAllocation{}, &model.QuotaLedgerEntry{})

	const giB = int64(1) << 30
	_ = db.Create(&model.User{Id: 10, Username: "r-owner", IsReseller: true}).Error
	_ = db.Create(&model.Quota{Id: 1, OwnerUserID: 10, Name: "RQ", GroupID: 1, State: model.QuotaStateActive}).Error
	_ = db.Create(&model.QuotaCreditLot{LotKey: "rl1", QuotaID: 1, OwnerUserID: 10, GrantedBytes: 10 * giB, AvailableBytes: 10 * giB, State: model.QuotaLotAvailable}).Error
	_ = db.Create(&model.Inbound{Id: 1, UserId: 10, Tag: "vless-1", Port: 20001, Protocol: model.VLESS, Enable: true, Settings: `{"clients":[{"id":"u1","email":"old@test","enable":true,"totalGB":4294967296}]}`}).Error
	_ = db.Create(&model.Account{Id: 1, Email: "old@test", OwnerAdminID: 10, Enable: true}).Error
	_ = database.EnforceQuotaClientCreateTx(db, 10, 1, []model.Client{{Email: "old@test", TotalGB: 4 * giB, Enable: true}}, "r-create")

	if _, err := (&AccountService{}).RenameAccount("old@test", "new@test"); err != nil {
		t.Fatalf("RenameAccount failed: %v", err)
	}
	var alloc model.QuotaAllocation
	if err := db.Where("account_id = ?", 1).First(&alloc).Error; err != nil {
		t.Fatal(err)
	}
	if alloc.AccountEmail != "new@test" {
		t.Fatalf("expected QuotaAllocation.AccountEmail=new@test, got %q", alloc.AccountEmail)
	}
	refunded, err := database.RefundQuotaClientByEmailTx(db, 1, "new@test", "client_deleted", "r-del")
	if err != nil || refunded != 4*giB {
		t.Fatalf("expected 4 GiB refund after rename, got %d err=%v", refunded, err)
	}
}

func TestDownloadAndVerifySHA256MatchesValidAndRejectsMismatchAndEmpty(t *testing.T) {
	payload := []byte("softether-archive-bytes")
	sum := sha256.Sum256(payload)
	validHex := hex.EncodeToString(sum[:])

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	// 1. Empty SHA-256 must fail immediately without making any HTTP request.
	dest1 := filepath.Join(t.TempDir(), "empty.tar.gz")
	if err := downloadAndVerifySHA256(srv.URL, dest1, ""); err == nil {
		t.Fatalf("expected empty SHA-256 to fail")
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP hits when SHA-256 is empty, got %d", hits)
	}

	// 2. Valid SHA-256 succeeds and writes exact file to dest.
	dest2 := filepath.Join(t.TempDir(), "valid.tar.gz")
	if err := downloadAndVerifySHA256(srv.URL, dest2, validHex); err != nil {
		t.Fatalf("expected valid SHA-256 to succeed, got %v", err)
	}
	gotBytes, err := os.ReadFile(dest2)
	if err != nil || string(gotBytes) != string(payload) {
		t.Fatalf("unexpected downloaded bytes: %q err=%v", string(gotBytes), err)
	}

	// 3. Mismatched SHA-256 fails.
	dest3 := filepath.Join(t.TempDir(), "bad.tar.gz")
	if err := downloadAndVerifySHA256(srv.URL, dest3, strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
}

func TestSoftEtherSyncPropagatesVpncmdError(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "se_err.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	tmp := t.TempDir()
	vpncmdPath := filepath.Join(tmp, "vpncmd")
	if err := os.WriteFile(vpncmdPath, []byte("#!/bin/sh\necho 'HubCreate failed' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))

	seSt, _ := json.Marshal(softetherSettings{HubName: "VPN_ERR", AuthMode: "radius"})
	svc := &SoftEtherService{}
	if err := svc.syncRuntimeHubs([]*model.Inbound{{Id: 99, Protocol: model.SOFTETHER, Port: 5599, Enable: true, Settings: string(seSt)}}); err == nil {
		t.Fatalf("expected syncRuntimeHubs to return error when vpncmd fails")
	}
}

func TestCharonNeededFailsClosedWhenVpnOutboundSettingsAreUnreadable(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "charon_outbound_setting_error.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	var settings SettingService
	if err := settings.setString(vpnOutboundsSettingKey, "{invalid"); err != nil {
		t.Fatalf("write malformed vpn outbound setting: %v", err)
	}
	if needed, err := charonNeeded(); err == nil {
		t.Fatalf("charonNeeded() = (%v, nil), want decode error for malformed vpn outbound settings", needed)
	}

	for _, raw := range []string{
		`[{"kind":"l2tp","enable":true,"settings":[]}]`,
		`[{"kind":"gre","enable":true,"settings":[]}]`,
	} {
		if err := settings.setString(vpnOutboundsSettingKey, raw); err != nil {
			t.Fatalf("write malformed nested vpn outbound settings: %v", err)
		}
		if needed, err := charonNeeded(); err == nil {
			t.Fatalf("charonNeeded() = (%v, nil), want nested outbound settings decode error for %s", needed, raw)
		}
	}
	if err := settings.setString(vpnOutboundsSettingKey, ""); err != nil {
		t.Fatalf("clear vpn outbound setting: %v", err)
	}
	if err := database.GetDB().Migrator().DropTable(&model.Setting{}); err != nil {
		t.Fatalf("drop settings table: %v", err)
	}
	if needed, err := charonNeeded(); err == nil {
		t.Fatalf("charonNeeded() = (%v, nil), want database error when vpn outbound settings are unreadable", needed)
	}
	if _, err := buildCharonConf(); err == nil {
		t.Fatal("buildCharonConf() must return the RADIUS setting read error")
	}
}


// A malformed enabled inbound can hide a custom HubName that aliases a generated
// hub scheduled for retirement. Runtime cleanup must fail closed rather than delete
// a hub/listener based on an incomplete view of the configured inbounds.
func TestSoftEtherInvalidInboundSettingsPreventDestructiveCleanup(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "se_cleanup.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "vpncmd.log")
	vpncmdPath := filepath.Join(tmp, "vpncmd")
	script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\nexit 0\n"
	if err := os.WriteFile(vpncmdPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock vpncmd: %v", err)
	}
	t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))
	var settingService SettingService
	if err := settingService.SetRadiusSecret("test-radius-secret"); err != nil {
		t.Fatalf("set test RADIUS secret: %v", err)
	}

	disabledSettings, _ := json.Marshal(softetherSettings{})
	inbounds := []*model.Inbound{
		{Id: 77, Protocol: model.SOFTETHER, Port: 5555, Enable: false, Settings: string(disabledSettings)},
		// If this inbound were readable, its custom HubName could be VPN_77.
		{Id: 78, Protocol: model.SOFTETHER, Port: 5556, Enable: true, Settings: "{invalid-json"},
	}
	if err := (&SoftEtherService{}).syncRuntimeHubs(inbounds); err == nil {
		t.Fatal("expected invalid enabled inbound settings to fail reconciliation")
	}
	if raw, err := os.ReadFile(logFile); err == nil {
		out := string(raw)
		if strings.Contains(out, "HubDelete") || strings.Contains(out, "ListenerDelete") {
			t.Fatalf("destructive cleanup ran with an incomplete inbound view:\n%s", out)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("read vpncmd log: %v", err)
	}
}


// Full startup reconciliation must not adopt a manually-created account whose name
// collides with a panel client ID, nor change its authentication configuration.
func TestSoftEtherFullSyncDoesNotModifyUnmanagedUser(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "se_unmanaged.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "vpncmd.log")
	vpncmdPath := filepath.Join(tmp, "vpncmd")
	script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\ncase \"$*\" in *UserList*) echo 'User Name |shared_manual';; *UserGet*) echo 'Description |manually-created';; esac\nexit 0\n"
	if err := os.WriteFile(vpncmdPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock vpncmd: %v", err)
	}
	t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))
	var settingService SettingService
	if err := settingService.SetRadiusSecret("test-radius-secret"); err != nil {
		t.Fatalf("set RADIUS secret: %v", err)
	}
	settings, _ := json.Marshal(softetherSettings{
		HubName: "VPN_MANUAL_COLLISION", AuthMode: "radius",
		Clients: []ikev2Client{{ID: "shared_manual", Email: "manual@test", Enable: true}},
	})
	if err := (&SoftEtherService{}).syncRuntimeHubs([]*model.Inbound{{
		Id: 991, Protocol: model.SOFTETHER, Port: 5991, Enable: true, Settings: string(settings),
	}}); err == nil {
		t.Fatal("expected full sync to report an unmanaged client ID collision")
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read vpncmd log: %v", err)
	}
	out := string(raw)
	for _, forbidden := range []string{"UserCreate shared_manual", "UserRadiusSet shared_manual", "UserPasswordSet shared_manual", "UserDelete shared_manual"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("full sync modified unmanaged user via %q:\n%s", forbidden, out)
		}
	}
	if !strings.Contains(out, "UserGet shared_manual") {
		t.Fatalf("full sync did not verify ownership before modifying the colliding account:\n%s", out)
	}
}

 
// Disabled inbounds do not prove ownership of their Hub or Listener. Until
// durable ownership metadata exists, full sync must preserve both resources.
func TestSoftEtherDisabledInboundPreservesUnownedHubAndListener(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "se_disabled_cleanup.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "vpncmd.log")
	vpncmdPath := filepath.Join(tmp, "vpncmd")
	script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\nexit 0\n"
	if err := os.WriteFile(vpncmdPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock vpncmd: %v", err)
	}
	t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))
	settings, err := json.Marshal(softetherSettings{})
	if err != nil {
		t.Fatal(err)
	}
	inbound := &model.Inbound{Id: 177, Protocol: model.SOFTETHER, Port: 5177, Enable: false, Settings: string(settings)}
	if err := (&SoftEtherService{}).syncRuntimeHubs([]*model.Inbound{inbound}); err != nil {
		t.Fatalf("syncRuntimeHubs: %v", err)
	}
	if raw, err := os.ReadFile(logFile); err == nil {
		out := string(raw)
		if strings.Contains(out, "HubDelete") || strings.Contains(out, "ListenerDelete") {
			t.Fatalf("disabled inbound caused deletion without ownership proof:\\n%s", out)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("read vpncmd log: %v", err)
	}
}

 
// If a manual account appears after the UserList preflight, UserCreate's
// AlreadyExists response is a collision, not proof that the account is managed.
func TestSoftEtherFullSyncRejectsUserCreatedAfterOwnershipPreflight(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "se_preflight_race.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "vpncmd.log")
	vpncmdPath := filepath.Join(tmp, "vpncmd")
	script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\ncase \"$*\" in *UserList*) exit 0;; *UserCreate*) echo 'User already exists' >&2; exit 1;; esac\nexit 0\n"
	if err := os.WriteFile(vpncmdPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock vpncmd: %v", err)
	}
	t.Setenv("PATH", tmp+":"+os.Getenv("PATH"))
	var settingService SettingService
	if err := settingService.SetRadiusSecret("test-radius-secret"); err != nil {
		t.Fatalf("set RADIUS secret: %v", err)
	}
	settings, _ := json.Marshal(softetherSettings{
		HubName: "VPN_PREFLIGHT_RACE", AuthMode: "radius",
		Clients: []ikev2Client{{ID: "appeared_after_check", Email: "race@test", Enable: true}},
	})
	err := (&SoftEtherService{}).syncRuntimeHubs([]*model.Inbound{{
		Id: 992, Protocol: model.SOFTETHER, Port: 5992, Enable: true, Settings: string(settings),
	}})
	if err == nil {
		t.Fatal("expected UserCreate AlreadyExists after an absent preflight to be reported as a collision")
	}
	raw, readErr := os.ReadFile(logFile)
	if readErr != nil {
		t.Fatalf("read vpncmd log: %v", readErr)
	}
	out := string(raw)
	if strings.Contains(out, "UserRadiusSet appeared_after_check") || strings.Contains(out, "UserPasswordSet appeared_after_check") {
		t.Fatalf("full sync changed credentials after an ownership preflight race:\\n%s", out)
	}
}
