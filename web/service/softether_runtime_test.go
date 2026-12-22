package service

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
