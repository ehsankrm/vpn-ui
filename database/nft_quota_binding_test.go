package database

import (
	"errors"
	"path/filepath"
	"testing"\n\t"time"\n\n\t"gorm.io/gorm"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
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
