package database

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func nftBindingTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := quotaTestDB(t, filepath.Join(t.TempDir(), "nft-binding.db"))
	if err := db.AutoMigrate(&model.NftQuotaBinding{}, &model.NftQuotaBindingSession{}); err != nil { t.Fatal(err) }
	return db
}

func TestNftQuotaBindingSessionLifecycle(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(100, 0)
	input := NftQuotaBindingInput{GenerationKey:"gen-a", Protocol:"wireguard", MatchIP:"10.10.0.2",
		ClientIdentity:"account:42", GroupID:7, UpCounterName:"q_up", DownCounterName:"q_down", SessionKey:"session-a"}
	binding, attach, err := AttachNftQuotaBindingSession(db, input, now)
	if err != nil || !attach || binding.Id == 0 { t.Fatalf("first attach: binding=%+v attach=%v err=%v", binding, attach, err) }

	_, attach, err = AttachNftQuotaBindingSession(db, input, now.Add(time.Second))
	if err != nil || attach { t.Fatalf("idempotent attach: attach=%v err=%v", attach, err) }

	second := input
	second.SessionKey = "session-b"
	_, attach, err = AttachNftQuotaBindingSession(db, second, now.Add(2*time.Second))
	if err != nil || attach { t.Fatalf("second session should reuse rule: attach=%v err=%v", attach, err) }

	detach, err := ReleaseNftQuotaBindingSession(db, input.SessionKey, now.Add(3*time.Second))
	if err != nil || detach { t.Fatalf("first release must retain rule: detach=%v err=%v", detach, err) }
	detach, err = ReleaseNftQuotaBindingSession(db, second.SessionKey, now.Add(4*time.Second))
	if err != nil || !detach { t.Fatalf("last release must detach rule: detach=%v err=%v", detach, err) }
	detach, err = ReleaseNftQuotaBindingSession(db, second.SessionKey, now.Add(5*time.Second))
	if err != nil || detach { t.Fatalf("duplicate release must be idempotent: detach=%v err=%v", detach, err) }

	reconnect := input
	reconnect.SessionKey = "session-c"
	_, attach, err = AttachNftQuotaBindingSession(db, reconnect, now.Add(6*time.Second))
	if err != nil || !attach { t.Fatalf("reconnect must reactivate retained binding: attach=%v err=%v", attach, err) }

	other := reconnect
	other.ClientIdentity, other.SessionKey = "account:99", "session-other"
	_, _, err = AttachNftQuotaBindingSession(db, other, now.Add(7*time.Second))
	if !errors.Is(err, ErrNftQuotaBindingConflict) { t.Fatalf("cross-client IP reuse must be rejected, got %v", err) }
}

func TestNftQuotaBindingRejectsIncompleteIdentity(t *testing.T) {
	db := nftBindingTestDB(t)
	_, _, err := AttachNftQuotaBindingSession(db, NftQuotaBindingInput{SessionKey:"session"}, time.Now())
	if !errors.Is(err, ErrNftQuotaBindingInput) { t.Fatalf("expected invalid input, got %v", err) }
}


func TestNftQuotaBindingCanonicalizesIPv4PrefixAndProtocol(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(200, 0)
	first := NftQuotaBindingInput{
		GenerationKey: "gen-a", Protocol: " WireGuard ", MatchIP: "10.10.0.2/24",
		ClientIdentity: "account:42", GroupID: 7, UpCounterName: "q_up",
		DownCounterName: "q_down", SessionKey: "canonical-a",
	}
	binding, attach, err := AttachNftQuotaBindingSession(db, first, now)
	if err != nil || !attach { t.Fatalf("first canonical attach: attach=%v err=%v", attach, err) }
	if binding.MatchIP != "10.10.0.0/24" || binding.Protocol != "wireguard" {
		t.Fatalf("binding was not canonicalized: protocol=%q ip=%q", binding.Protocol, binding.MatchIP)
	}
	second := first
	second.MatchIP = "10.10.0.0/24"
	second.Protocol = "wireguard"
	second.SessionKey = "canonical-b"
	other, attach, err := AttachNftQuotaBindingSession(db, second, now.Add(time.Second))
	if err != nil || attach { t.Fatalf("equivalent prefix should reuse binding: attach=%v err=%v", attach, err) }
	if other.Id != binding.Id { t.Fatalf("equivalent prefix created another binding: %d != %d", other.Id, binding.Id) }
}

func TestNftQuotaBindingRejectsUnsafeOrNonIPv4Input(t *testing.T) {
	db := nftBindingTestDB(t)
	base := NftQuotaBindingInput{
		GenerationKey: "gen-a", Protocol: "wireguard", MatchIP: "10.10.0.2",
		ClientIdentity: "account:42", GroupID: 7, UpCounterName: "q_up",
		DownCounterName: "q_down", SessionKey: "safe-input",
	}
	cases := []struct { name string; mutate func(*NftQuotaBindingInput) }{
		{"ipv6", func(in *NftQuotaBindingInput) { in.MatchIP = "2001:db8::1" }},
		{"malformed-prefix", func(in *NftQuotaBindingInput) { in.MatchIP = "10.10.0.1/not-a-prefix" }},
		{"unsafe-counter", func(in *NftQuotaBindingInput) { in.UpCounterName = "q_up; flush ruleset" }},
		{"unsafe-protocol", func(in *NftQuotaBindingInput) { in.Protocol = "wireguard/in" }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			in.SessionKey = base.SessionKey + string(rune('a'+i))
			tc.mutate(&in)
			if _, _, err := AttachNftQuotaBindingSession(db, in, time.Now()); !errors.Is(err, ErrNftQuotaBindingInput) {
				t.Fatalf("expected invalid binding input, got %v", err)
			}
		})
	}
}
