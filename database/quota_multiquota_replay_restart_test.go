package database

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestMultiQuotaCollectorEffectsRemainIsolatedAcrossRestartReplay(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "multi-quota-restart-replay.db")
	db := quotaTestDB(t, dbPath)

	makeQuota := func(name string, amount int64) (model.QuotaAllocation, model.QuotaCreditLot) {
		t.Helper()
		quota := model.Quota{OwnerUserID: 7, Name: name, GroupID: 8, State: model.QuotaStateActive}
		if err := db.Create(&quota).Error; err != nil {
			t.Fatal(err)
		}
		allocation := model.QuotaAllocation{
			QuotaID: quota.Id, AccountID: 11, GroupID: 8,
			AssignedBytes: amount, State: model.QuotaAllocationActive,
		}
		if err := db.Create(&allocation).Error; err != nil {
			t.Fatal(err)
		}
		lot := model.QuotaCreditLot{
			LotKey: name + "-restart-lot", QuotaID: quota.Id, OwnerUserID: 7,
			GrantedBytes: amount, AvailableBytes: amount, State: model.QuotaLotAvailable,
		}
		if err := db.Create(&lot).Error; err != nil {
			t.Fatal(err)
		}
		return allocation, lot
	}

	silverAllocation, silverLot := makeQuota("silver-restart", 100)
	bronzeAllocation, bronzeLot := makeQuota("bronze-restart", 200)
	input := quotaTestInput("multi-quota-restart-effects")
	input.Events = input.Events[:1]
	input.Batch.EventCount, input.Batch.LastSequence = 1, 1
	input.Checkpoint.LastSequence = 1
	input.Events[0].Journal.GroupID = 8
	input.Events[0].Journal.Bytes = 300
	input.Events[0].Ledger = model.QuotaLedgerEntry{}
	input.Events[0].Effects = []model.QuotaLedgerEntry{
		{
			IdempotencyKey: "multi-quota-restart-effects:silver", OwnerUserID: 7,
			QuotaID: silverAllocation.QuotaID, AllocationID: silverAllocation.Id,
			CreditLotID: silverLot.Id, AccountID: 11, EntryType: "usage", DeltaBytes: -100,
		},
		{
			IdempotencyKey: "multi-quota-restart-effects:bronze", OwnerUserID: 7,
			QuotaID: bronzeAllocation.QuotaID, AllocationID: bronzeAllocation.Id,
			CreditLotID: bronzeLot.Id, AccountID: 11, EntryType: "usage", DeltaBytes: -200,
		},
	}
	if err := CommitQuotaBatch(db, input); err != nil {
		t.Fatalf("initial multi-quota commit failed: %v", err)
	}
	closeQuotaTestDB(t, db)

	reopened := quotaTestDB(t, dbPath)
	defer closeQuotaTestDB(t, reopened)
	if err := CommitQuotaBatch(reopened, input); err != nil {
		t.Fatalf("multi-quota replay after restart failed: %v", err)
	}

	for _, tc := range []struct {
		name string
		allocationID int
		lotID int
		wantConsumed int64
	}{
		{name: "silver", allocationID: silverAllocation.Id, lotID: silverLot.Id, wantConsumed: 100},
		{name: "bronze", allocationID: bronzeAllocation.Id, lotID: bronzeLot.Id, wantConsumed: 200},
	} {
		var allocation model.QuotaAllocation
		var lot model.QuotaCreditLot
		if err := reopened.First(&allocation, tc.allocationID).Error; err != nil {
			t.Fatal(err)
		}
		if err := reopened.First(&lot, tc.lotID).Error; err != nil {
			t.Fatal(err)
		}
		if allocation.ConsumedBytes != tc.wantConsumed || lot.ConsumedBytes != tc.wantConsumed || lot.AvailableBytes != 0 {
			t.Fatalf("%s projection changed or crossed quotas after replay: allocation=%+v lot=%+v", tc.name, allocation, lot)
		}
	}
	var ledgerCount int64
	if err := reopened.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil {
		t.Fatal(err)
	}
	if ledgerCount != 2 {
		t.Fatalf("ledger rows after replay=%d want exactly 2", ledgerCount)
	}
}
