package database

import (
	"fmt"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestQuotaDashboardLedgerSummaryCrossesKeysetBatchBoundaries(t *testing.T) {
	if err := InitDB(t.TempDir() + "/quota_dashboard_batches.db"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	db := GetDB()

	owner := &model.User{Id: 9101, Username: "dashboard-batch-owner", IsSuperAdmin: true, IsPanelOwner: true}
	if err := db.Create(owner).Error; err != nil {
		t.Fatal(err)
	}
	quota := &model.Quota{Id: 9102, OwnerUserID: owner.Id, Name: "batch-boundary", State: model.QuotaStateActive, CreatedAt: 1}
	if err := db.Create(quota).Error; err != nil {
		t.Fatal(err)
	}
	lot := &model.QuotaCreditLot{
		Id: 9103, LotKey: "dashboard-batch-lot", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 100000, AvailableBytes: 89000, State: model.QuotaLotAvailable, CreatedAt: 1,
	}
	if err := db.Create(lot).Error; err != nil {
		t.Fatal(err)
	}

	entries := make([]model.QuotaLedgerEntry, 0, 1101)
	entries = append(entries, model.QuotaLedgerEntry{
		IdempotencyKey: "dashboard-batch-grant", OwnerUserID: owner.Id, QuotaID: quota.Id,
		CreditLotID: lot.Id, EntryType: "lot_grant", DeltaBytes: 100000, CreatedAt: 1,
	})
	for i := 0; i < 1100; i++ {
		entries = append(entries, model.QuotaLedgerEntry{
			IdempotencyKey: fmt.Sprintf("dashboard-batch-usage-%04d", i),
			OwnerUserID: owner.Id, QuotaID: quota.Id, CreditLotID: lot.Id,
			EntryType: "usage_debit", DeltaBytes: -10, CreatedAt: int64(i + 2),
		})
	}
	if err := db.CreateInBatches(&entries, 250).Error; err != nil {
		t.Fatal(err)
	}

	const historyLimit = 7
	dashboard, err := GetQuotaDashboard(db, owner, 0, true, historyLimit)
	if err != nil {
		t.Fatal(err)
	}
	if len(dashboard.Quotas) != 1 {
		t.Fatalf("quota rows=%d, want 1", len(dashboard.Quotas))
	}
	row := dashboard.Quotas[0]
	if row.History.TotalEntries != 1101 {
		t.Fatalf("ledger total entries=%d, want 1101", row.History.TotalEntries)
	}
	if row.ConsumedBytes != 11000 {
		t.Fatalf("consumed bytes=%d, want 11000", row.ConsumedBytes)
	}
	if row.TotalBalanceBytes != 89000 {
		t.Fatalf("total balance=%d, want 89000", row.TotalBalanceBytes)
	}
	if !row.AccountingBalanced || row.InvariantDeltaBytes != 0 {
		t.Fatalf("accounting invariant failed: balanced=%v delta=%d", row.AccountingBalanced, row.InvariantDeltaBytes)
	}
	if len(row.RecentEntries) != historyLimit {
		t.Fatalf("recent entries=%d, want bounded history limit %d", len(row.RecentEntries), historyLimit)
	}
}
