package database

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

type gormDBType = gorm.DB

func TestWalletMaxTierHoldSettleRefundAndRemainderCarry(t *testing.T) {
	gdb := openTestWalletDB(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	gold := model.GroupTier{Name: "Gold", BadgeKey: "gold", PricePerGiB: 20000, Enabled: true}
	silver := model.GroupTier{Name: "Silver", BadgeKey: "silver", PricePerGiB: 8000, Enabled: true}
	bronze := model.GroupTier{Name: "Bronze", BadgeKey: "bronze", PricePerGiB: 5000, Enabled: true}
	for _, tier := range []*model.GroupTier{&gold, &silver, &bronze} {
		if err := CreateGroupTier(gdb, tier); err != nil {
			t.Fatalf("create tier: %v", err)
		}
	}

	gGold := model.ClientGroup{Name: "DE-Gold", TierID: &gold.ID}
	gSilver := model.ClientGroup{Name: "NL-Silver", TierID: &silver.ID}
	gBronze := model.ClientGroup{Name: "FR-Bronze", TierID: &bronze.ID}
	for _, g := range []*model.ClientGroup{&gGold, &gSilver, &gBronze} {
		if err := gdb.Create(g).Error; err != nil {
			t.Fatalf("create group: %v", err)
		}
	}

	// Top up 1,000,000 IRT active for 30 days.
	if _, _, err := TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID:    10,
		Amount:         1000000,
		DurationDays:   30,
		Mode:           "active",
		ActorUserID:    1,
		IdempotencyKey: "topup-1",
		Now:            now,
	}); err != nil {
		t.Fatalf("topup: %v", err)
	}

	// Create 30 GiB account on Gold + Silver + Bronze -> Max-Tier Hold = 30 * 20,000 = 600,000.
	hold, _, err := HoldForAccount(gdb, HoldForAccountInput{
		AccountID:      101,
		OwnerUserID:    10,
		GroupIDs:       []int{gGold.ID, gSilver.ID, gBronze.ID},
		AllocatedBytes: 30 * model.BytesPerGiB,
		ActorUserID:    10,
		IdempotencyKey: "hold-101",
		Now:            now,
	})
	if err != nil {
		t.Fatalf("hold: %v", err)
	}
	if hold.HeldAmount != 600000 {
		t.Fatalf("expected hold 600000, got %d", hold.HeldAmount)
	}

	// Mutate Bronze & Gold prices AFTER hold -> existing account MUST use snapshot!
	if _, err := UpdateGroupTier(gdb, gold.ID, map[string]any{"price_per_gib": 50000}); err != nil {
		t.Fatalf("update gold price: %v", err)
	}
	if _, err := UpdateGroupTier(gdb, bronze.ID, map[string]any{"price_per_gib": 12000}); err != nil {
		t.Fatalf("update bronze price: %v", err)
	}

	// Consume 1 GiB on Bronze -> Settle 5,000 (snapshot!), Refund 15,000 immediately.
	out, err := SettleUsage(gdb, SettleUsageInput{
		AccountID:      101,
		GroupID:        gBronze.ID,
		TierID:         bronze.ID,
		ConsumedBytes:  model.BytesPerGiB,
		IdempotencyKey: "settle-101-1",
		Now:            now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if out.SettledAmount != 5000 || out.RefundedAmount != 15000 {
		t.Fatalf("expected settled=5000 refunded=15000, got settled=%d refunded=%d", out.SettledAmount, out.RefundedAmount)
	}

	var w model.OwnerWallet
	if err := gdb.Where("owner_user_id = ?", 10).First(&w).Error; err != nil {
		t.Fatalf("load wallet: %v", err)
	}
	if w.AvailableBalance != 415000 || w.HeldBalance != 580000 || w.TotalSpent != 5000 || w.TotalHoldRefunded != 15000 {
		t.Fatalf("unexpected wallet balances: %+v", w)
	}

	// Remainder carry proof: 1000 ticks of 1 MiB must equal 1 tick of 1000 MiB EXACTLY.
	const oneMiB int64 = 1024 * 1024
	var rem int64
	var sum int64
	for i := 0; i < 1000; i++ {
		var amt int64
		amt, rem = calcProRatedBig(oneMiB, 12345, rem)
		sum += amt
	}
	single, singleRem := calcProRatedBig(1000*oneMiB, 12345, 0)
	if sum != single || rem != singleRem {
		t.Fatalf("remainder carry mismatch: 1000x1MiB=(%d,%d) vs 1x1000MiB=(%d,%d)", sum, rem, single, singleRem)
	}

	// 1024 ticks of 1 MiB == 1 GiB == exact price with 0 remainder.
	sum, rem = 0, 0
	for i := 0; i < 1024; i++ {
		var amt int64
		amt, rem = calcProRatedBig(oneMiB, 7777, rem)
		sum += amt
	}
	if sum != 7777 || rem != 0 {
		t.Fatalf("1024x1MiB expected (7777,0), got (%d,%d)", sum, rem)
	}
}

func TestWalletUpdateGroupsAndReleaseHold(t *testing.T) {
	gdb := openTestWalletDB(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	gold := model.GroupTier{Name: "Gold", BadgeKey: "gold", PricePerGiB: 20000, Enabled: true}
	bronze := model.GroupTier{Name: "Bronze", BadgeKey: "bronze", PricePerGiB: 5000, Enabled: true}
	_ = CreateGroupTier(gdb, &gold)
	_ = CreateGroupTier(gdb, &bronze)
	gGold := model.ClientGroup{Name: "Gold-1", TierID: &gold.ID}
	gBronze := model.ClientGroup{Name: "Bronze-1", TierID: &bronze.ID}
	_ = gdb.Create(&gGold).Error
	_ = gdb.Create(&gBronze).Error

	_, _, _ = TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 20, Amount: 500000, DurationDays: 30, Mode: "active", IdempotencyKey: "t-20", Now: now,
	})

	// Hold 10 GiB on Bronze = 50,000.
	if _, _, err := HoldForAccount(gdb, HoldForAccountInput{
		AccountID: 201, OwnerUserID: 20, GroupIDs: []int{gBronze.ID}, AllocatedBytes: 10 * model.BytesPerGiB, IdempotencyKey: "h-201", Now: now,
	}); err != nil {
		t.Fatalf("hold bronze: %v", err)
	}

	// Add Gold -> extra hold = 10 * (20,000 - 5,000) = 150,000 (total held = 200,000).
	h, err := UpdateAccountHoldGroups(gdb, 201, []int{gBronze.ID, gGold.ID}, 20, "ug-1", "add gold", now)
	if err != nil {
		t.Fatalf("add gold: %v", err)
	}
	if h.HeldAmount != 200000 {
		t.Fatalf("expected held 200000 after adding gold, got %d", h.HeldAmount)
	}

	// Remove Gold -> release 150,000 (total held back to 50,000).
	h, err = UpdateAccountHoldGroups(gdb, 201, []int{gBronze.ID}, 20, "ug-2", "remove gold", now)
	if err != nil {
		t.Fatalf("remove gold: %v", err)
	}
	if h.HeldAmount != 50000 {
		t.Fatalf("expected held 50000 after removing gold, got %d", h.HeldAmount)
	}

	// Release remaining hold completely.
	h, err = ReleaseAccountHold(gdb, 201, 20, "rel-201", "delete account", now)
	if err != nil {
		t.Fatalf("release hold: %v", err)
	}
	if h.HeldAmount != 0 || h.State != model.WalletHoldStateReleased {
		t.Fatalf("expected released hold 0, got %+v", h)
	}
	var w model.OwnerWallet
	_ = gdb.Where("owner_user_id = ?", 20).First(&w).Error
	if w.AvailableBalance != 500000 || w.HeldBalance != 0 {
		t.Fatalf("expected full balance restored (500000/0), got %d/%d", w.AvailableBalance, w.HeldBalance)
	}
}

func TestWalletQueuedBatchAutoRenewalAndExpiryFIFO(t *testing.T) {
	gdb := openTestWalletDB(t)
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// Active batch: 100,000 for 10 days.
	_, _, err := TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 30, Amount: 100000, DurationDays: 10, Mode: "active", IdempotencyKey: "b-act", Now: t0,
	})
	if err != nil {
		t.Fatalf("active batch: %v", err)
	}

	// Queued batch: 250,000 for 30 days. expires_at MUST be nil while queued!
	qb, _, err := TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 30, Amount: 250000, DurationDays: 30, Mode: "queued", IdempotencyKey: "b-que", Now: t0.Add(24 * time.Hour),
	})
	if err != nil {
		t.Fatalf("queued batch: %v", err)
	}
	if qb.State != model.WalletBatchStateQueued || qb.ExpiresAt != nil {
		t.Fatalf("queued batch must have nil expires_at and queued state, got %+v", qb)
	}

	// Available balance must NOT include queued batch yet.
	dash, err := GetWalletDashboard(gdb, 30, t0.Add(2*24*time.Hour))
	if err != nil {
		t.Fatalf("dashboard: %v", err)
	}
	if dash.Wallet.AvailableBalance != 100000 || dash.QueuedAmountTotal != 250000 || dash.QueuedBatchCount != 1 {
		t.Fatalf("unexpected queued separation: avail=%d queued=%d cnt=%d", dash.Wallet.AvailableBalance, dash.QueuedAmountTotal, dash.QueuedBatchCount)
	}

	// Jump past active batch expiry (day 11): queued batch MUST auto-activate with expires_at = t11 + 30d!
	t11 := t0.Add(11 * 24 * time.Hour)
	var activated []model.WalletCreditBatch
	if err := gdb.Transaction(func(tx *gormDBType) error {
		var err error
		activated, err = ExpireAndAutoActivateBatchesTx(tx, 30, t11)
		return err
	}); err != nil {
		t.Fatalf("auto-activate: %v", err)
	}
	if len(activated) != 1 || activated[0].ID != qb.ID {
		t.Fatalf("expected queued batch #%d to auto-activate, got %+v", qb.ID, activated)
	}
	wantExp := t11.Add(30 * 24 * time.Hour)
	if activated[0].ExpiresAt == nil || !activated[0].ExpiresAt.Equal(wantExp) {
		t.Fatalf("expected expires_at=%v (from activation time), got %v", wantExp, activated[0].ExpiresAt)
	}

	// Calling again is idempotent (no duplicate activation).
	if err := gdb.Transaction(func(tx *gormDBType) error {
		act2, err := ExpireAndAutoActivateBatchesTx(tx, 30, t11.Add(time.Minute))
		if err != nil {
			return err
		}
		if len(act2) != 0 {
			return fmt.Errorf("expected 0 activations on repeat call, got %d", len(act2))
		}
		return nil
	}); err != nil {
		t.Fatalf("repeat auto-activate: %v", err)
	}

	// Cancel test on a new queued batch.
	qb2, _, _ := TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 30, Amount: 50000, DurationDays: 15, Mode: "queued", IdempotencyKey: "b-que-2", Now: t11,
	})
	cancelled, err := CancelQueuedBatch(gdb, qb2.ID, 1, "cancel-qb2", "changed mind", t11)
	if err != nil || cancelled.State != model.WalletBatchStateCancelled {
		t.Fatalf("cancel queued batch failed: %v %+v", err, cancelled)
	}
}

func TestWalletLimitsSpendCapsAndOwnerIsolationCSV(t *testing.T) {
	gdb := openTestWalletDB(t)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	tier := model.GroupTier{Name: "Eco", BadgeKey: "eco", PricePerGiB: 10000, Enabled: true, MaxClients: 1}
	_ = CreateGroupTier(gdb, &tier)
	g := model.ClientGroup{Name: "Eco-1", TierID: &tier.ID}
	_ = gdb.Create(&g).Error

	_, _, _ = TopupWalletBatch(gdb, TopupWalletBatchInput{
		OwnerUserID: 40, Amount: 100000, DurationDays: 30, Mode: "active", IdempotencyKey: "t-40", Now: now,
	})
	_, _ = UpdateOwnerWalletLimits(gdb, 40, 2, 15000, 50000)

	// 2 GiB = 20,000 > daily spend cap 15,000 -> Fail-Closed!
	_, _, err := HoldForAccount(gdb, HoldForAccountInput{
		AccountID: 401, OwnerUserID: 40, GroupIDs: []int{g.ID}, AllocatedBytes: 2 * model.BytesPerGiB, IdempotencyKey: "h-401", Now: now,
	})
	if !errors.Is(err, ErrWalletDailySpendCapHit) {
		t.Fatalf("expected ErrWalletDailySpendCapHit, got %v", err)
	}

	// 1 GiB = 10,000 <= 15,000 -> succeeds.
	if _, _, err := HoldForAccount(gdb, HoldForAccountInput{
		AccountID: 402, OwnerUserID: 40, GroupIDs: []int{g.ID}, AllocatedBytes: model.BytesPerGiB, IdempotencyKey: "h-402", Now: now,
	}); err != nil {
		t.Fatalf("expected 1 GiB hold success, got %v", err)
	}

	// Second client on tier with MaxClients=1 -> Fail-Closed!
	_, _, err = HoldForAccount(gdb, HoldForAccountInput{
		AccountID: 403, OwnerUserID: 40, GroupIDs: []int{g.ID}, AllocatedBytes: model.BytesPerGiB, IdempotencyKey: "h-403", Now: now,
	})
	if !errors.Is(err, ErrTierMaxClientsReached) {
		t.Fatalf("expected ErrTierMaxClientsReached, got %v", err)
	}

	// Owner isolation: owner 99 must see 0 rows of owner 40's ledger.
	rows99, total99, err := QueryWalletLedger(gdb, WalletLedgerFilter{OwnerUserID: 99, Page: 1, PageSize: 20})
	if err != nil || total99 != 0 || len(rows99) != 0 {
		t.Fatalf("owner isolation violated: total=%d rows=%d err=%v", total99, len(rows99), err)
	}

	rows40, _, err := QueryWalletLedger(gdb, WalletLedgerFilter{OwnerUserID: 40, Page: 1, PageSize: 20})
	if err != nil || len(rows40) == 0 {
		t.Fatalf("expected ledger rows for owner 40, got %d err=%v", len(rows40), err)
	}
	csvBytes, err := ExportWalletLedgerCSV(rows40)
	if err != nil {
		t.Fatalf("csv export: %v", err)
	}
	if !bytes.HasPrefix(csvBytes, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("CSV export missing UTF-8 BOM")
	}
}
