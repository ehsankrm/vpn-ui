package database

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openTestSubResellerDB(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "subreseller_test.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	err = gdb.AutoMigrate(
		&model.User{},
		&model.ClientGroup{},
		&model.GroupTier{},
		&model.OwnerWallet{},
		&model.WalletCreditBatch{},
		&model.WalletLedger{},
		&model.WalletTopupRequest{},
		&model.WalletAccountHold{},
		&model.ResellerAuditEvent{},
		&model.PanelTrash{},
		&model.PanelClientEvent{},
		&model.TrustedDevice{},
	)
	if err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return gdb, dbPath
}

func TestSubResellerNonEscalationAndDepthLimits(t *testing.T) {
	gdb, _ := openTestSubResellerDB(t)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	// Parent 10 disabled initially -> cannot create sub-reseller.
	_, err := CreateSubReseller(gdb, CreateSubResellerInput{
		ParentUserID: 10, ChildUserID: 11, AllowedGroupIDs: []int{1}, ActorUserID: 10, Now: now,
	})
	if !errors.Is(err, ErrSubResellerDisabled) {
		t.Fatalf("expected ErrSubResellerDisabled, got %v", err)
	}

	// Super Admin configures parent 10 policy.
	if _, err := ConfigureResellerPolicy(gdb, ResellerPolicyInput{
		OwnerUserID:        10,
		CanCreateResellers: true,
		MaxSubResellers:    1,
		MaxResellerDepth:   1,
		MaxDownloadKbps:    50000,
		MaxUploadKbps:      25000,
		AllowedGroupIDs:    []int{1, 2},
		ActorUserID:        1,
		Now:                now,
	}); err != nil {
		t.Fatalf("configure policy: %v", err)
	}

	// Group escalation rejected (group 3 not in parent [1, 2]).
	_, err = CreateSubReseller(gdb, CreateSubResellerInput{
		ParentUserID: 10, ChildUserID: 11, AllowedGroupIDs: []int{1, 3}, MaxDownloadKbps: 20000, MaxUploadKbps: 10000, ActorUserID: 10, Now: now,
	})
	if !errors.Is(err, ErrSubResellerGroupEscalate) {
		t.Fatalf("expected ErrSubResellerGroupEscalate, got %v", err)
	}

	// Speed escalation rejected (100000 > parent 50000).
	_, err = CreateSubReseller(gdb, CreateSubResellerInput{
		ParentUserID: 10, ChildUserID: 11, AllowedGroupIDs: []int{1}, MaxDownloadKbps: 100000, MaxUploadKbps: 10000, ActorUserID: 10, Now: now,
	})
	if !errors.Is(err, ErrSubResellerSpeedEscalate) {
		t.Fatalf("expected ErrSubResellerSpeedEscalate, got %v", err)
	}

	// Valid child 11 created.
	child, err := CreateSubReseller(gdb, CreateSubResellerInput{
		ParentUserID: 10, ChildUserID: 11, AllowedGroupIDs: []int{1}, MaxDownloadKbps: 25000, MaxUploadKbps: 12000, MaxClients: 10, ActorUserID: 10, Now: now,
	})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	if child.ParentUserID != 10 || child.ResellerDepth != 1 || child.CanCreateResellers {
		t.Fatalf("unexpected child wallet state: %+v", child)
	}

	// MaxSubResellers=1 enforced.
	_, err = CreateSubReseller(gdb, CreateSubResellerInput{
		ParentUserID: 10, ChildUserID: 12, AllowedGroupIDs: []int{1}, MaxDownloadKbps: 10000, MaxUploadKbps: 10000, ActorUserID: 10, Now: now,
	})
	if !errors.Is(err, ErrSubResellerLimitReached) {
		t.Fatalf("expected ErrSubResellerLimitReached, got %v", err)
	}
}

func TestSubResellerAtomicTransferZeroMoneyPrinting(t *testing.T) {
	gdb, _ := openTestSubResellerDB(t)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	_, _ = ConfigureResellerPolicy(gdb, ResellerPolicyInput{
		OwnerUserID: 20, CanCreateResellers: true, MaxSubResellers: 5, MaxResellerDepth: 2, ActorUserID: 1, Now: now,
	})
	_, _ = CreateSubReseller(gdb, CreateSubResellerInput{
		ParentUserID: 20, ChildUserID: 21, ActorUserID: 20, Now: now,
	})
	_, _, _ = TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 20, Amount: 500000, DurationDays: 30, Mode: "active", IdempotencyKey: "t-p20", Now: now,
	})

	// Expiry escalation rejected (child 45d > parent 30d).
	err := TransferWalletCredit(gdb, TransferWalletCreditInput{
		ParentUserID: 20, ChildUserID: 21, Amount: 100000, DurationDays: 45, ActorUserID: 20, IdempotencyKey: "tr-exp", Now: now,
	})
	if !errors.Is(err, ErrSubResellerExpiryEscalate) {
		t.Fatalf("expected ErrSubResellerExpiryEscalate, got %v", err)
	}

	// Cross-branch transfer denied (actor 99 != parent 20).
	err = TransferWalletCredit(gdb, TransferWalletCreditInput{
		ParentUserID: 99, ChildUserID: 21, Amount: 100000, DurationDays: 10, ActorUserID: 99, IdempotencyKey: "tr-cross", Now: now,
	})
	if !errors.Is(err, ErrSubResellerAccessDenied) {
		t.Fatalf("expected ErrSubResellerAccessDenied, got %v", err)
	}

	// Valid atomic transfer of 200,000 for 20 days.
	if err := TransferWalletCredit(gdb, TransferWalletCreditInput{
		ParentUserID: 20, ChildUserID: 21, Amount: 200000, DurationDays: 20, ActorUserID: 20, IdempotencyKey: "tr-ok", Now: now,
	}); err != nil {
		t.Fatalf("valid transfer: %v", err)
	}

	var p, c model.OwnerWallet
	_ = gdb.Where("owner_user_id = ?", 20).First(&p).Error
	_ = gdb.Where("owner_user_id = ?", 21).First(&c).Error
	if p.AvailableBalance != 300000 || c.AvailableBalance != 200000 || p.AvailableBalance+c.AvailableBalance != 500000 {
		t.Fatalf("money conservation violated: parent=%d child=%d sum=%d", p.AvailableBalance, c.AvailableBalance, p.AvailableBalance+c.AvailableBalance)
	}

	// Insufficient funds rejected (fail-closed).
	err = TransferWalletCredit(gdb, TransferWalletCreditInput{
		ParentUserID: 20, ChildUserID: 21, Amount: 400000, DurationDays: 10, ActorUserID: 20, IdempotencyKey: "tr-over", Now: now,
	})
	if !errors.Is(err, ErrInsufficientWalletFunds) {
		t.Fatalf("expected ErrInsufficientWalletFunds, got %v", err)
	}
}

func TestSubResellerTrashRestoreAndAudit(t *testing.T) {
	gdb, _ := openTestSubResellerDB(t)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	_ = gdb.Create(&model.User{Id: 31, Username: "sub31", Password: "x", Enable: true, IsReseller: true}).Error
	_, _ = ConfigureResellerPolicy(gdb, ResellerPolicyInput{
		OwnerUserID: 30, CanCreateResellers: true, MaxSubResellers: 5, MaxResellerDepth: 2, ActorUserID: 1, Now: now,
	})
	_, _ = CreateSubReseller(gdb, CreateSubResellerInput{
		ParentUserID: 30, ChildUserID: 31, AllowedGroupIDs: []int{1}, MaxDownloadKbps: 10000, ActorUserID: 30, Now: now,
	})
	_, _, _ = TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 30, Amount: 300000, DurationDays: 30, Mode: "active", IdempotencyKey: "t-p30", Now: now,
	})
	_ = TransferWalletCredit(gdb, TransferWalletCreditInput{
		ParentUserID: 30, ChildUserID: 31, Amount: 100000, DurationDays: 15, ActorUserID: 30, IdempotencyKey: "tr-30-31", Now: now,
	})

	// Trash child 31 with free balance refund to parent 30.
	trash, err := TrashSubReseller(gdb, TrashSubResellerInput{
		ParentUserID: 30, ChildUserID: 31, ActorUserID: 30, RefundFreeBalanceToParent: true, IdempotencyKey: "trash-31", Now: now,
	})
	if err != nil {
		t.Fatalf("trash sub-reseller: %v", err)
	}
	if trash.Kind != model.TrashKindSubReseller || trash.OwnerID != 30 {
		t.Fatalf("unexpected trash row: %+v", trash)
	}

	var p, c model.OwnerWallet
	_ = gdb.Where("owner_user_id = ?", 30).First(&p).Error
	_ = gdb.Where("owner_user_id = ?", 31).First(&c).Error
	if p.AvailableBalance != 300000 || c.AvailableBalance != 0 {
		t.Fatalf("expected parent refunded to 300000, child 0; got parent=%d child=%d", p.AvailableBalance, c.AvailableBalance)
	}

	// Cross-branch reseller 99 CANNOT restore parent 30's trashed sub-reseller.
	if _, err := RestoreSubResellerFromTrash(gdb, trash.Id, 99, false, now); !errors.Is(err, ErrSubResellerAccessDenied) {
		t.Fatalf("expected ErrSubResellerAccessDenied on cross-branch restore, got %v", err)
	}

	// Parent 30 restores cleanly.
	restored, err := RestoreSubResellerFromTrash(gdb, trash.Id, 30, false, now)
	if err != nil || restored.ParentUserID != 30 {
		t.Fatalf("restore failed: %v %+v", err, restored)
	}

	var u model.User
	_ = gdb.First(&u, 31).Error
	if !u.Enable {
		t.Fatalf("expected restored sub-reseller user to be re-enabled")
	}

	var auditCount int64
	_ = gdb.Model(&model.ResellerAuditEvent{}).Where("target_user_id = ?", 31).Count(&auditCount).Error
	if auditCount < 4 { // created, transfer, trashed, restored
		t.Fatalf("expected at least 4 audit events, got %d", auditCount)
	}
}

func TestSubResellerFullBackupRestorePreservesAllTables(t *testing.T) {
	gdb, srcPath := openTestSubResellerDB(t)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	tier := model.GroupTier{Name: "Gold", BadgeKey: "gold", PricePerGiB: 20000, Enabled: true}
	_ = CreateGroupTier(gdb, &tier)
	_, _ = ConfigureResellerPolicy(gdb, ResellerPolicyInput{
		OwnerUserID: 50, CanCreateResellers: true, MaxSubResellers: 3, MaxResellerDepth: 2, ActorUserID: 1, Now: now,
	})
	_, _ = CreateSubReseller(gdb, CreateSubResellerInput{
		ParentUserID: 50, ChildUserID: 51, ActorUserID: 50, Now: now,
	})
	_, _, _ = TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 50, Amount: 100000, DurationDays: 30, Mode: "active", IdempotencyKey: "bk-topup", Now: now,
	})
	_ = gdb.Create(&model.WalletTopupRequest{OwnerUserID: 51, Amount: 50000, State: model.WalletTopupStatePending}).Error
	_ = gdb.Create(&model.WalletAccountHold{AccountID: 5101, OwnerUserID: 51, HoldPricePerGiB: 20000, TierPricesJSON: "{}", AllocatedBytes: model.BytesPerGiB, HeldAmount: 20000, State: model.WalletHoldStateActive}).Error
	_ = gdb.Create(&model.TrustedDevice{ID: "hash51", UserID: 51, Browser: "Pixel 9 Chrome", FirstSeen: now.Unix(), TrustedAt: now.Unix(), LastActive: now.Unix()}).Error
	_ = gdb.Create(&model.PanelClientEvent{AccountID: 1, OwnerID: 51, Owner: "sub51", Email: "c@x", Kind: "created", At: now.Unix()}).Error
	_ = gdb.Create(&model.PanelTrash{OwnerID: 50, Kind: model.TrashKindSubReseller, Name: "snap", DeletedAt: now.Unix(), Payload: "{}"}).Error

	sqlDB, _ := gdb.DB()
	_ = sqlDB.Close()

	dstPath := filepath.Join(t.TempDir(), "restored.db")
	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatalf("open src db: %v", err)
	}
	defer src.Close()
	dst, err := os.Create(dstPath)
	if err != nil {
		t.Fatalf("create dst db: %v", err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatalf("copy db: %v", err)
	}
	_ = dst.Close()

	restored, err := gorm.Open(sqlite.Open(dstPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}

	checks := []struct {
		name  string
		model any
		want  int64
	}{
		{"group_tiers", &model.GroupTier{}, 1},
		{"owner_wallets", &model.OwnerWallet{}, 2},
		{"wallet_credit_batches", &model.WalletCreditBatch{}, 1},
		{"wallet_ledgers", &model.WalletLedger{}, 1},
		{"wallet_topup_requests", &model.WalletTopupRequest{}, 1},
		{"wallet_account_holds", &model.WalletAccountHold{}, 1},
		{"reseller_audit_events", &model.ResellerAuditEvent{}, 2},
		{"panel_trash", &model.PanelTrash{}, 1},
		{"panel_client_events", &model.PanelClientEvent{}, 1},
		{"trusted_devices", &model.TrustedDevice{}, 1},
	}
	for _, ch := range checks {
		var cnt int64
		if err := restored.Model(ch.model).Count(&cnt).Error; err != nil || cnt < ch.want {
			t.Fatalf("backup/restore check %s failed: got=%d want>=%d err=%v", ch.name, cnt, ch.want, err)
		}
	}
	var restoredChild model.OwnerWallet
	if err := restored.Where("owner_user_id = ?", 51).First(&restoredChild).Error; err != nil || restoredChild.ParentUserID != 50 {
		t.Fatalf("restored tree parent_user_id mismatch: %+v err=%v", restoredChild, err)
	}
}

func TestWalletAssignRemoveReassignRegression(t *testing.T) {
	gdb := openTestWalletDB(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	gold := model.GroupTier{Name: "Gold", BadgeKey: "gold", PricePerGiB: 20000, Enabled: true}
	_ = CreateGroupTier(gdb, &gold)
	g1 := model.ClientGroup{Name: "G1", TierID: &gold.ID}
	_ = gdb.Create(&g1).Error
	_, _, _ = TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 60, Amount: 500000, DurationDays: 30, Mode: "active", IdempotencyKey: "t-60", Now: now,
	})

	// Run 3 full assign -> remove cycles using monotonic wallet_hold_release ledger count!
	for cycle := 0; cycle < 3; cycle++ {
		var holdGen int64
		if err := gdb.Model(&model.WalletLedger{}).
			Where("account_id = ? AND event_type = ?", 6001, model.WalletLedgerHoldRelease).
			Count(&holdGen).Error; err != nil {
			t.Fatalf("cycle %d count holdGen: %v", cycle, err)
		}
		if holdGen != int64(cycle) {
			t.Fatalf("cycle %d expected holdGen=%d, got %d", cycle, cycle, holdGen)
		}
		key := "wallet-group-assign:6001:g" + string(rune('0'+holdGen))
		h, err := HoldOrUpdateAccountGroupsTx(gdb, 6001, 60, []int{g1.ID}, 5*model.BytesPerGiB, 60, key, "assign", now.Add(time.Duration(cycle*2)*time.Minute))
		if err != nil || h == nil || h.HeldAmount != 100000 || h.State != model.WalletHoldStateActive {
			t.Fatalf("cycle %d assign failed: %v %+v", cycle, err, h)
		}
		relKey := "wallet-group-remove:6001:g" + string(rune('0'+holdGen))
		if _, err := ReleaseOrShrinkAccountGroupsTx(gdb, 6001, nil, 60, relKey, "remove", now.Add(time.Duration(cycle*2+1)*time.Minute)); err != nil {
			t.Fatalf("cycle %d remove failed: %v", cycle, err)
		}
	}
}
