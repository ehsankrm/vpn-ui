package controller

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestSoftEtherClientIDForEmail(t *testing.T) {
	inbound := &model.Inbound{Id: 12, Settings: `{"clients":[{"id":"vpn-user-1","email":" User@Example.com "}]}`}
	got, err := softEtherClientIDForEmail(inbound, "user@example.com")
	if err != nil {
		t.Fatalf("softEtherClientIDForEmail: %v", err)
	}
	if got != "vpn-user-1" {
		t.Fatalf("got %q, want vpn-user-1", got)
	}
}

func TestSoftEtherClientIDForEmailRejectsMissingIdentity(t *testing.T) {
	inbound := &model.Inbound{Id: 12, Settings: `{"clients":[{"id":"","email":"user@example.com"}]}`}
	if _, err := softEtherClientIDForEmail(inbound, "user@example.com"); err == nil {
		t.Fatal("expected missing runtime identity to fail")
	}
}

func TestSoftEtherClientIDForEmailRejectsAmbiguousIdentity(t *testing.T) {
	inbound := &model.Inbound{Id: 12, Settings: `{"clients":[{"id":"vpn-user-1","email":"user@example.com"},{"id":"vpn-user-2","email":"USER@example.com"}]}`}
	if _, err := softEtherClientIDForEmail(inbound, "user@example.com"); err == nil {
		t.Fatal("expected multiple runtime identities for one email to fail closed")
	}
}

func TestSoftEtherClientIDForEmailAllowsRepeatedSameIdentity(t *testing.T) {
	inbound := &model.Inbound{Id: 12, Settings: `{"clients":[{"id":"vpn-user-1","email":"user@example.com"},{"id":"vpn-user-1","email":" USER@example.com "}]}`}
	got, err := softEtherClientIDForEmail(inbound, "user@example.com")
	if err != nil {
		t.Fatalf("softEtherClientIDForEmail: %v", err)
	}
	if got != "vpn-user-1" {
		t.Fatalf("got %q, want vpn-user-1", got)
	}
}
