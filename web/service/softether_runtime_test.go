package service

import (
	"reflect"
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
