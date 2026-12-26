package database

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func TestWalletEndToEndMultiTierHoldSettleRefundRelease(t *testing.T) {
	gdb := openTestWalletDB(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	gold := model.GroupTier{Name: "Gold", BadgeKey: "gold", PricePerGiB: 20000, Enabled: true, MaxDownloadKbps: 100000, MaxUploadKbps: 50000}
	silver := model.GroupTier{Name: "Silver", BadgeKey: "silver", PricePerGiB: 8000, Enabled: true, MaxDownloadKbps: 50000, MaxUploadKbps: 25000}
	bronze := model.GroupTier{Name: "Bronze", BadgeKey: "bronze", PricePerGiB: 5000, Enabled: true, MaxDownloadKbps: 20000, MaxUploadKbps: 10000}
	for _, tier := range []*model.GroupTier{&gold, &silver, &bronze} {
		if err := CreateGroupTier(gdb, tier); err != nil {
			t.Fatalf("create tier: %v", err)
		}
	}

	gGold := model.ClientGroup{Name: "DE-Gold", TierID: &gold.ID}
	gSilver := model.ClientGroup{Name: "NL-Silver", TierID: &silver.ID}
	gBronze := model.ClientGroup{Name: "FR-Bronze", TierID: &bronze.ID}
	gLegacy := model.ClientGroup{Name: "Legacy-Untiered"}
	for _, g := range []*model.ClientGroup{&gGold, &gSilver, &gBronze, &gLegacy} {
		if err := gdb.Create(g).Error; err != nil {
			t.Fatalf("create group: %v", err)
		}
	}

	// Owner 77 has 600,000 active + 400,000 queued Auto-Renewal batch.
	if _, _, err := TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 77, Amount: 600000, DurationDays: 30, Mode: "active", IdempotencyKey: "e2e-act", Now: now,
	}); err != nil {
		t.Fatalf("topup active: %v", err)
	}
	if _, _, err := TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 77, Amount: 400000, DurationDays: 30, Mode: "queued", IdempotencyKey: "e2e-que", Now: now,
	}); err != nil {
		t.Fatalf("topup queued: %v", err)
	}

	// 1. Legacy owner without wallet on tiered group -> strict no-op (100% backward compatible).
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		h, err := HoldOrUpdateAccountGroupsTx(tx, 900, 888, []int{gGold.ID}, 10*model.BytesPerGiB, 888, "e2e-legacy-owner", "legacy", now)
		if err != nil {
			return err
		}
		if h != nil {
			t.Fatalf("expected nil hold for owner without wallet, got %+v", h)
		}
		return nil
	}); err != nil {
		t.Fatalf("legacy owner tx: %v", err)
	}

	// 2. Owner 77 on untiered group -> strict no-op.
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		h, err := HoldOrUpdateAccountGroupsTx(tx, 901, 77, []int{gLegacy.ID}, 10*model.BytesPerGiB, 77, "e2e-untiered", "untiered", now)
		if err != nil {
			return err
		}
		if h != nil {
			t.Fatalf("expected nil hold for untiered group, got %+v", h)
		}
		return nil
	}); err != nil {
		t.Fatalf("untiered group tx: %v", err)
	}

	// 3. Create 30 GiB multi-tier client (Gold + Silver + Bronze) -> Max-Tier Hold = 600,000.
	// Active batch drains to 0, queued batch (400,000) stays ready or activates on next cycle.
	var createdHold *model.WalletAccountHold
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		var err error
		createdHold, err = HoldOrUpdateAccountGroupsTx(tx, 7701, 77, []int{gGold.ID, gSilver.ID, gBronze.ID}, 30*model.BytesPerGiB, 77, "e2e-create-7701", "create", now)
		return err
	}); err != nil {
		t.Fatalf("e2e hold: %v", err)
	}
	if createdHold.HeldAmount != 600000 {
		t.Fatalf("expected hold 600000, got %d", createdHold.HeldAmount)
	}
	if createdHold.MaxDownloadKbps != 20000 || createdHold.MaxUploadKbps != 10000 {
		t.Fatalf("expected effective speed limit 20000/10000, got %d/%d", createdHold.MaxDownloadKbps, createdHold.MaxUploadKbps)
	}

	// 4. Consume 1 GiB on Bronze -> Settle 5,000, instant Refund 15,000!
	var settled *SettleUsageOutput
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		var err error
		settled, err = SettleUsageByGroupTx(tx, 7701, gBronze.ID, model.BytesPerGiB, "e2e-use-1", "bronze traffic", now.Add(time.Minute))
		return err
	}); err != nil {
		t.Fatalf("e2e settle: %v", err)
	}
	if settled.SettledAmount != 5000 || settled.RefundedAmount != 15000 {
		t.Fatalf("expected settle=5000 refund=15000, got %+v", settled)
	}

	// 5. Delete client / remove all groups -> release remaining 580,000 Hold!
	var released *model.WalletAccountHold
	if err := gdb.Transaction(func(tx *gorm.DB) error {
		var err error
		released, err = ReleaseOrShrinkAccountGroupsTx(tx, 7701, nil, 77, "e2e-del-7701", "client deleted", now.Add(2*time.Minute))
		return err
	}); err != nil {
		t.Fatalf("e2e release: %v", err)
	}
	if released.HeldAmount != 0 || released.State != model.WalletHoldStateReleased {
		t.Fatalf("expected released hold 0, got %+v", released)
	}

	var w model.OwnerWallet
	if err := gdb.Where("owner_user_id = ?", 77).First(&w).Error; err != nil {
		t.Fatalf("load wallet: %v", err)
	}
	// Started with 600,000 active - 5,000 spent = 595,000 available, 0 held!
	if w.AvailableBalance != 595000 || w.HeldBalance != 0 || w.TotalSpent != 5000 || w.TotalHoldRefunded != 15000 {
		t.Fatalf("unexpected final wallet state: %+v", w)
	}
}
