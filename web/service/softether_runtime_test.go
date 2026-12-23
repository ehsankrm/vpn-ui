package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestParseSoftEtherUserList(t *testing.T) {
	output := `User Name | alice
Real Name | Alice
User Name | bob
User Name | alice
`
	want := []string{"alice", "bob"}
	if got := parseSoftEtherUserList(output); !reflect.DeepEqual(got, want) {
		t.Fatalf("parseSoftEtherUserList() = %#v, want %#v", got, want)
	}
}

func TestSoftEtherUserExists(t *testing.T) {
	list := "User Name | managed-user\nUser Name | manual-user\n"
	if !softEtherUserExists(list, "managed-user") {
		t.Fatal("expected managed-user to be present")
	}
	if softEtherUserExists(list, "missing-user") {
		t.Fatal("missing-user must not be reported as present")
	}
}

func TestSoftEtherUserDescription(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want string
	}{
		{name: "vpn-ui marker", out: "User Name | alice\nDescription | vpn-ui\n", want: "vpn-ui"},
		{name: "manual account", out: "User Name | bob\nDescription | manually-managed\n", want: "manually-managed"},
		{name: "missing marker", out: "User Name | carol\nAuth Type | Password\n", want: ""},
		{name: "case insensitive field", out: "description | vpn-ui\n", want: "vpn-ui"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := softEtherUserDescription(tt.out); got != tt.want {
				t.Fatalf("softEtherUserDescription() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDeleteDisabledSoftEtherUsersPreservesSharedAndUnmanagedUsers(t *testing.T) {
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "vpncmd.log")
	vpncmd := filepath.Join(tmp, "vpncmd")
	script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\n" +
		"if echo \"$*\" | grep -q UserList; then printf 'User Name | shared_user\\nUser Name | disabled_only\\nUser Name | manual_user\\n'; fi\n" +
		"if echo \"$*\" | grep -q UserGet; then case \"$*\" in *disabled_only*) printf 'Description | vpn-ui\\n';; *manual_user*) printf 'Description | manually-managed\\n';; esac; fi\n" +
		"exit 0\n"
	if err := os.WriteFile(vpncmd, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock vpncmd: %v", err)
	}

	disabled := map[string]map[string]bool{
		"VPN_SHARED": {"shared_user": true, "disabled_only": true, "manual_user": true},
	}
	desired := map[string]map[string]bool{
		"VPN_SHARED": {"shared_user": true},
	}
	if err := deleteDisabledSoftEtherUsers(vpncmd, disabled, desired); err != nil {
		t.Fatalf("deleteDisabledSoftEtherUsers: %v", err)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read vpncmd log: %v", err)
	}
	out := string(raw)
	if strings.Contains(out, "UserDelete shared_user") {
		t.Fatalf("shared user still enabled by another inbound was deleted:\\n%s", out)
	}
	if !strings.Contains(out, "UserDelete disabled_only") {
		t.Fatalf("managed disabled user was not deleted:\\n%s", out)
	}
	if strings.Contains(out, "UserDelete manual_user") {
		t.Fatalf("unmanaged/manual user was deleted:\\n%s", out)
	}
}


func TestEnsureSoftEtherUserManaged(t *testing.T) {
	for _, tc := range []struct {
		name     string
		userList string
		userGet  string
		wantErr     bool
		wantManaged bool
	}{
		{name: "missing user may be created", userList: "", wantErr: false},
		{name: "managed user may be updated", userList: "User Name | alice\n", userGet: "Note | vpn-ui\n", wantErr: false, wantManaged: true},
		{name: "manual user is protected", userList: "User Name | alice\n", userGet: "Note | manual\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			vpncmd := filepath.Join(tmp, "vpncmd")
			logFile := filepath.Join(tmp, "calls.log")
			script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\n" +
				"case \"$*\" in *UserList*) printf '" + tc.userList + "';; *UserGet*) printf '" + tc.userGet + "';; esac\nexit 0\n"
			if err := os.WriteFile(vpncmd, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			managed, err := ensureSoftEtherUserManaged(vpncmd, "VPN_TEST", "alice")
			if (err != nil) != tc.wantErr {
				t.Fatalf("ensureSoftEtherUserManaged error=%v wantErr=%v", err, tc.wantErr)
			}
			if managed != tc.wantManaged {
				t.Fatalf("ensureSoftEtherUserManaged managed=%v wantManaged=%v", managed, tc.wantManaged)
			}
		})
	}
}

func TestSoftEtherInfrastructureOwnershipIsDurableAndFailClosed(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "ownership.db")); err != nil {
		t.Fatalf("init ownership db: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	tmp := t.TempDir()
	vpncmd := filepath.Join(tmp, "vpncmd")
	createScript := "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(vpncmd, []byte(createScript), 0o755); err != nil {
		t.Fatal(err)
	}
	managed, err := ensureSoftEtherResourceOwned(vpncmd, "hub", "PANEL_HUB", 10, "localhost", "/SERVER", "/CMD", "HubCreate", "PANEL_HUB", "/PASSWORD:")
	if err != nil || !managed {
		t.Fatalf("newly-created hub ownership managed=%v err=%v", managed, err)
	}
	var ownership model.SoftEtherResourceOwnership
	if err := database.GetDB().Where("resource_type = ? AND resource_key = ?", "hub", "PANEL_HUB").First(&ownership).Error; err != nil {
		t.Fatalf("durable hub ownership missing: %v", err)
	}
	var bindings int64
	if err := database.GetDB().Model(&model.SoftEtherResourceBinding{}).Where("resource_id = ?", ownership.Id).Count(&bindings).Error; err != nil || bindings != 1 {
		t.Fatalf("first inbound binding count=%d err=%v", bindings, err)
	}

	// An existing resource without a DB ownership marker is not auto-adopted.
	manualScript := "#!/bin/sh\nprintf 'The specified hub already exists.\\n'\nexit 1\n"
	if err := os.WriteFile(vpncmd, []byte(manualScript), 0o755); err != nil {
		t.Fatal(err)
	}
	managed, err = ensureSoftEtherResourceOwned(vpncmd, "hub", "MANUAL_HUB", 11, "localhost", "/SERVER", "/CMD", "HubCreate", "MANUAL_HUB", "/PASSWORD:")
	if err != nil || managed {
		t.Fatalf("unowned existing hub must remain unmanaged; managed=%v err=%v", managed, err)
	}

	// A second inbound may intentionally share a panel-owned hub; the binding is
	// persisted independently instead of assuming one inbound owns the resource.
	managed, err = ensureSoftEtherResourceOwned(vpncmd, "hub", "PANEL_HUB", 12, "localhost", "/SERVER", "/CMD", "HubCreate", "PANEL_HUB", "/PASSWORD:")
	if err != nil || !managed {
		t.Fatalf("shared managed hub was not recognized; managed=%v err=%v", managed, err)
	}
	if err := database.GetDB().Model(&model.SoftEtherResourceBinding{}).Where("resource_id = ?", ownership.Id).Count(&bindings).Error; err != nil || bindings != 2 {
		t.Fatalf("shared hub binding count=%d err=%v, want 2", bindings, err)
	}
	if ok, err := softEtherResourceIsOwned(database.GetDB(), "hub", "PANEL_HUB", 12); err != nil || !ok {
		t.Fatalf("second inbound ownership check=%v err=%v", ok, err)
	}
	if ok, err := softEtherResourceIsOwned(database.GetDB(), "hub", "PANEL_HUB", 99); err != nil || ok {
		t.Fatalf("unbound inbound unexpectedly owns shared hub: %v err=%v", ok, err)
	}
}



func TestAdoptSoftEtherInboundResourcesRequiresConfirmationAndExactInventory(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "adoption.db")); err != nil { t.Fatalf("init adoption db: %v", err) }
	t.Cleanup(func() { _ = database.CloseDB() })
	inbound := model.Inbound{Tag: "legacy-softether-adoption", Remark: "Legacy SoftEther", Port: 5555, Protocol: model.SOFTETHER, Enable: true, NodeID: 0, Settings: "{\"hubName\":\"LEGACY_HUB\",\"ipRanges\":[\"10.11.0.0/16\"]}"}
	if err := database.GetDB().Create(&inbound).Error; err != nil { t.Fatal(err) }
	vpncmd := filepath.Join(t.TempDir(), "vpncmd")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in\n *HubList*) printf 'Item | Value\\n----------------+----------------\\nVirtual Hub Name | LEGACY_HUB\\nStatus | Online\\n' ;;\n *ListenerList*) printf 'Port Number | Status\\n------------+----------\\nTCP 5555 | Listening\\n' ;;\n *BridgeList*) printf 'Number|Virtual Hub Name|Network Adapter or Tap Device Name|Status\\n------+----------------+----------------------------------+--------\\n1|LEGACY_HUB|se%d|Operating\\n' ;;\n *) exit 2 ;;\nesac\nexit 0\n", inbound.Id)
	if err := os.WriteFile(vpncmd, []byte(script), 0o755); err != nil { t.Fatal(err) }
	if err := adoptSoftEtherInboundResources(database.GetDB(), vpncmd, inbound.Id, false); err == nil { t.Fatal("adoption without explicit confirmation must be rejected") }
	if err := adoptSoftEtherInboundResources(database.GetDB(), vpncmd, inbound.Id, true); err != nil { t.Fatalf("explicit exact adoption failed: %v", err) }
	for _, item := range []struct{ kind, key string }{{"hub", "LEGACY_HUB"}, {"listener", "5555"}, {"bridge", fmt.Sprintf("LEGACY_HUB/se%d", inbound.Id)}} {
		ok, err := softEtherResourceIsOwned(database.GetDB(), item.kind, item.key, inbound.Id)
		if err != nil || !ok { t.Fatalf("adopted %s %q ownership=%v err=%v", item.kind, item.key, ok, err) }
	}
	other := inbound; other.Id = 0; other.Tag = "legacy-softether-mismatch"; other.Remark = "Mismatched"; other.Port = 5556
	if err := database.GetDB().Create(&other).Error; err != nil { t.Fatal(err) }
	if err := adoptSoftEtherInboundResources(database.GetDB(), vpncmd, other.Id, true); err == nil { t.Fatal("mismatched listener inventory must be rejected") }
	var count int64
	if err := database.GetDB().Model(&model.SoftEtherResourceBinding{}).Where("inbound_id = ?", other.Id).Count(&count).Error; err != nil || count != 0 { t.Fatalf("failed adoption left %d bindings, err=%v", count, err) }
}

func TestSoftEtherHealthListParsersRequireExactResources(t *testing.T) {
	hubs := "Item | Value\n------------------+-------------------\nVirtual Hub Name | FIRST\nStatus | Online\n------------------+-------------------\nVirtual Hub Name | BRIDGE\nStatus | Offline\n"
	if !softEtherHubListContains(hubs, "FIRST") || softEtherHubListContains(hubs, "BRIDGE") || softEtherHubListContains(hubs, "IDG") || softEtherHubListContains(hubs, "BRIDGE-extra") {
		t.Fatal("HubList parser must match the exact hub and its own Online status")
	}
	onlineHub := "Item | Value\n------------------+-------------------\nVirtual Hub Name | BRIDGE\nStatus | Online\n"
	if !softEtherHubListContains(onlineHub, "BRIDGE") {
		t.Fatal("Online hub must be healthy")
	}
	listeners := "Port Number | Status\n-----------+---------\nTCP 443 | Listening\nTCP 5555 | Stopped\n"
	if !softEtherListenerListContains(listeners, 443) || softEtherListenerListContains(listeners, 5555) || softEtherListenerListContains(listeners, 15555) || softEtherListenerListContains(listeners, 55) {
		t.Fatal("ListenerList parser must require exact TCP port and Listening status")
	}
	bridges := "Number|Virtual Hub Name|Network Adapter or Tap Device Name|Status\n------+----------------+----------------------------------+---------\n1|BRIDGE|se12|Operating\n"
	if !softEtherBridgeListContains(bridges, "BRIDGE", "se12") ||
		softEtherBridgeListContains(bridges, "BRIDGE-OTHER", "se12") ||
		softEtherBridgeListContains(bridges, "BRIDGE", "se1") {
		t.Fatal("BridgeList parser must match exact Hub/device pair and Operating status")
	}
	offlineBridge := "Number|Virtual Hub Name|Network Adapter or Tap Device Name|Status\n------+----------------+----------------------------------+---------\n1|BRIDGE|se12|Offline\n"
	if softEtherBridgeListContains(offlineBridge, "BRIDGE", "se12") {
		t.Fatal("non-Operating bridge must not be healthy")
	}
}


func TestStageSoftEtherBuildArtifactsForRealRuntime(t *testing.T) {
	buildDir := strings.TrimSpace(os.Getenv("VPNUI_SOFTETHER_BUILD_DIR"))
	installDir := strings.TrimSpace(os.Getenv("VPNUI_SOFTETHER_INSTALL_DIR"))
	if buildDir == "" || installDir == "" { t.Skip("set VPNUI_SOFTETHER_BUILD_DIR and VPNUI_SOFTETHER_INSTALL_DIR to stage a real source build") }
	if err := installSoftEtherBuildArtifacts(buildDir, installDir); err != nil { t.Fatalf("stage SoftEther runtime artifacts: %v", err) }
	for _, path := range []string{filepath.Join(installDir, "vpnserver"), filepath.Join(installDir, "vpncmd"), filepath.Join(installDir, "hamcore.se2"), filepath.Join(installDir, "lib", "libcedar.so"), filepath.Join(installDir, "lib", "libmayaqua.so")} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Size() == 0 { t.Fatalf("staged runtime artifact %s invalid: info=%v err=%v", path, info, err) }
	}
}
// TestAdoptSoftEtherInboundResourcesAgainstRealServer exercises the inventory
// parser and adoption transaction against an actual pinned SoftEther server.
// The dedicated source-build workflow sets VPNUI_SOFTETHER_REAL_VPNCMD and
// starts an isolated server; ordinary unit-test runs skip this integration test.
func TestAdoptSoftEtherInboundResourcesAgainstRealServer(t *testing.T) {
	vpncmd := strings.TrimSpace(os.Getenv("VPNUI_SOFTETHER_REAL_VPNCMD"))
	if vpncmd == "" {
		t.Skip("set VPNUI_SOFTETHER_REAL_VPNCMD to run against a real SoftEther server")
	}
	runVPNCmd := func(args ...string) (string, error) {
		t.Helper()
		out, err := exec.Command(vpncmd, args...).CombinedOutput()
		return string(out), err
	}
	if out, err := runVPNCmd("localhost", "/SERVER", "/CMD", "ServerInfoGet"); err != nil {
		t.Fatalf("connect to real SoftEther server: %v: %s", err, strings.TrimSpace(out))
	}

	const hubName = "VPNUI_ADOPTION_INTEGRATION"
	const listenerPort = 16666
	if out, err := runVPNCmd("localhost", "/SERVER", "/CMD", "HubCreate", hubName, "/PASSWORD:temporary-integration-password"); err != nil {
		t.Fatalf("create integration virtual hub: %v: %s", err, strings.TrimSpace(out))
	}
	hubCreated := true
	listenerCreated := false
	bridgeCreated := false
	bridgeDevice := ""
	t.Cleanup(func() {
		if bridgeCreated {
			if out, err := runVPNCmd("localhost", "/SERVER", "/CMD", "BridgeDelete", hubName, "/DEVICE:"+bridgeDevice); err != nil {
				t.Logf("cleanup integration bridge: %v: %s", err, strings.TrimSpace(out))
			}
		}
		if listenerCreated {
			if out, err := runVPNCmd("localhost", "/SERVER", "/CMD", "ListenerDelete", fmt.Sprint(listenerPort)); err != nil {
				t.Logf("cleanup integration listener: %v: %s", err, strings.TrimSpace(out))
			}
		}
		if hubCreated {
			if out, err := runVPNCmd("localhost", "/SERVER", "/CMD", "HubDelete", hubName); err != nil {
				t.Logf("cleanup integration hub: %v: %s", err, strings.TrimSpace(out))
			}
		}
	})
	if out, err := runVPNCmd("localhost", "/SERVER", "/CMD", "ListenerCreate", fmt.Sprint(listenerPort)); err != nil {
		t.Fatalf("create integration listener: %v: %s", err, strings.TrimSpace(out))
	}
	listenerCreated = true

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "softether-adoption.db")
	if err := os.WriteFile(dbPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(dbPath); err != nil {
		t.Fatalf("initialize isolated adoption DB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	inbound := model.Inbound{
		Tag: "real-softether-adoption",
		Remark: "Real SoftEther adoption integration",
		Port: listenerPort,
		Protocol: model.SOFTETHER,
		Enable: true,
		NodeID: 0,
		Settings: fmt.Sprintf(`{"hubName":%q}`, hubName),
	}
	if err := database.GetDB().Create(&inbound).Error; err != nil {
		t.Fatalf("create local SoftEther inbound: %v", err)
	}
	settings, err := (&SoftEtherService{}).parseSettings(&inbound)
	if err != nil {
		t.Fatal(err)
	}
	netAddr, _ := softetherBlockFor(&inbound, settings)
	if netAddr == nil || netAddr.To4() == nil {
		t.Fatalf("real SoftEther integration fixture requires the expected IPv4 bridge subnet, got %v", netAddr)
	}
	bridgeDevice = fmt.Sprintf("se%d", inbound.Id)
	if out, err := runVPNCmd("localhost", "/SERVER", "/CMD", "BridgeCreate", hubName, "/DEVICE:"+bridgeDevice, "/TAP:yes"); err != nil {
		t.Fatalf("create integration TAP bridge: %v: %s", err, strings.TrimSpace(out))
	}
	bridgeCreated = true
	if err := adoptSoftEtherInboundResources(database.GetDB(), vpncmd, inbound.Id, true); err != nil {
		t.Fatalf("adopt real hub/listener inventory: %v", err)
	}
	for _, item := range []struct{ kind, key string }{{"hub", hubName}, {"listener", fmt.Sprint(listenerPort)}} {
		ok, err := softEtherResourceIsOwned(database.GetDB(), item.kind, item.key, inbound.Id)
		if err != nil || !ok {
			t.Fatalf("real adopted %s %q ownership=%v err=%v", item.kind, item.key, ok, err)
		}
	}

	mismatch := inbound
	mismatch.Id = 0
	mismatch.Tag = "real-softether-adoption-mismatch"
	mismatch.Remark = "Mismatched real listener"
	mismatch.Port = listenerPort + 1
	if err := database.GetDB().Create(&mismatch).Error; err != nil {
		t.Fatal(err)
	}
	if err := adoptSoftEtherInboundResources(database.GetDB(), vpncmd, mismatch.Id, true); err == nil {
		t.Fatal("real server must reject adoption when the exact listener is absent")
	}
	var bindings int64
	if err := database.GetDB().Model(&model.SoftEtherResourceBinding{}).Where("inbound_id = ?", mismatch.Id).Count(&bindings).Error; err != nil || bindings != 0 {
		t.Fatalf("failed real adoption left %d ownership bindings, err=%v", bindings, err)
	}
}
