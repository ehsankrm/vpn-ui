package database

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestMultiQuotaEffectsRollbackAtomicallyWhenOneAllocationIsInsufficient(t *testing.T) {
	db := quotaTestDB(t, filepath.Join(t.TempDir(), "multi-quota-overdraw.db"))
	type fundedQuota struct {
		allocation model.QuotaAllocation
		lot model.QuotaCreditLot
	}
	makeQuota := func(name string, amount int64) fundedQuota {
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
			LotKey: name + "-overdraw-lot", QuotaID: quota.Id, OwnerUserID: 7,
			GrantedBytes: amount, AvailableBytes: amount, State: model.QuotaLotAvailable,
		}
		if err := db.Create(&lot).Error; err != nil {
			t.Fatal(err)
		}
		return fundedQuota{allocation: allocation, lot: lot}
	}

	first := makeQuota("silver-overdraw", 100)
	second := makeQuota("bronze-overdraw", 100)
	input := quotaTestInput("multi-quota-overdraw-atomic")
	input.Events = input.Events[:1]
	input.Batch.EventCount, input.Batch.LastSequence = 1, 1
	input.Checkpoint.LastSequence = 1
	input.Events[0].Journal.GroupID = 8
	input.Events[0].Journal.Bytes = 300
	input.Events[0].Ledger = model.QuotaLedgerEntry{}
	input.Events[0].Effects = []model.QuotaLedgerEntry{
		{IdempotencyKey: "multi-quota-overdraw:silver", OwnerUserID: 7,
			QuotaID: first.allocation.QuotaID, AllocationID: first.allocation.Id,
			CreditLotID: first.lot.Id, AccountID: 11, EntryType: "usage", DeltaBytes: -100},
		{IdempotencyKey: "multi-quota-overdraw:bronze", OwnerUserID: 7,
			QuotaID: second.allocation.QuotaID, AllocationID: second.allocation.Id,
			CreditLotID: second.lot.Id, AccountID: 11, EntryType: "usage", DeltaBytes: -200},
	}

	if err := CommitQuotaBatch(db, input); err == nil {
		t.Fatal("overdrawn multi-quota batch unexpectedly committed")
	}
	assertQuotaCounts(t, db, 0, 0, 0, 0)

	for _, funded := range []fundedQuota{first, second} {
		var allocation model.QuotaAllocation
		var lot model.QuotaCreditLot
		if err := db.First(&allocation, funded.allocation.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(&lot, funded.lot.Id).Error; err != nil {
			t.Fatal(err)
		}
		if allocation.ConsumedBytes != 0 || lot.ConsumedBytes != 0 ||
			lot.AvailableBytes != funded.lot.GrantedBytes {
			t.Fatalf("failed multi-quota transaction leaked partial debit: allocation=%+v lot=%+v", allocation, lot)
		}
	}
	var checkpointCount int64
	if err := db.Model(&model.CollectorCheckpoint{}).Count(&checkpointCount).Error; err != nil {
		t.Fatal(err)
	}
	if checkpointCount != 0 {
		t.Fatalf("checkpoint rows after rejected multi-quota batch=%d want 0", checkpointCount)
	}
}
