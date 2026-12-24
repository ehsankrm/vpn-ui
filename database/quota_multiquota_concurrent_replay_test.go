package database

import (
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestConcurrentWorkersReplayMultiQuotaBatchWithoutDuplicateDebit(t *testing.T) {
	db := quotaTestDB(t, filepath.Join(t.TempDir(), "multi-quota-workers.db"))
	makeQuota := func(name string, amount int64) (model.QuotaAllocation, model.QuotaCreditLot) {
		t.Helper()
		quota := model.Quota{OwnerUserID: 71, Name: name, GroupID: 8, State: model.QuotaStateActive}
		if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
		allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: 19, GroupID: 8,
			AssignedBytes: amount, State: model.QuotaAllocationActive}
		if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
		lot := model.QuotaCreditLot{LotKey: name + "-concurrent-lot", QuotaID: quota.Id,
			OwnerUserID: 71, GrantedBytes: amount, AvailableBytes: amount, State: model.QuotaLotAvailable}
		if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
		return allocation, lot
	}
	first, firstLot := makeQuota("concurrent-silver", 100)
	second, secondLot := makeQuota("concurrent-bronze", 200)

	input := quotaTestInput("multi-quota-concurrent-replay")
	input.Events = input.Events[:1]
	input.Batch.EventCount, input.Batch.LastSequence = 1, 1
	input.Checkpoint.LastSequence = 1
	input.Events[0].Journal.GroupID = 8
	input.Events[0].Journal.Bytes = 300
	input.Events[0].Ledger = model.QuotaLedgerEntry{}
	input.Events[0].Effects = []model.QuotaLedgerEntry{
		{IdempotencyKey: "multi-quota-concurrent:silver", OwnerUserID: 71, QuotaID: first.QuotaID,
			AllocationID: first.Id, CreditLotID: firstLot.Id, AccountID: 19, EntryType: "usage", DeltaBytes: -100},
		{IdempotencyKey: "multi-quota-concurrent:bronze", OwnerUserID: 71, QuotaID: second.QuotaID,
			AllocationID: second.Id, CreditLotID: secondLot.Id, AccountID: 19, EntryType: "usage", DeltaBytes: -200},
	}

	const workers = 8
	var wg sync.WaitGroup
	var successes atomic.Int32
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			for attempt := 0; attempt < 30; attempt++ {
				err = CommitQuotaBatch(db, input)
				if err == nil { successes.Add(1); return }
				time.Sleep(time.Duration(attempt+1) * 5 * time.Millisecond)
			}
			errs <- fmt.Errorf("worker exhausted retries: %w", err)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs { t.Error(err) }
	if successes.Load() != workers {
		t.Fatalf("successful replay workers=%d want %d", successes.Load(), workers)
	}
	assertQuotaCounts(t, db, 1, 1, 1, 2)

	for _, want := range []struct{ allocationID, lotID int; consumed, available int64 }{
		{first.Id, firstLot.Id, 100, 0}, {second.Id, secondLot.Id, 200, 0},
	} {
		var allocation model.QuotaAllocation
		var lot model.QuotaCreditLot
		if err := db.First(&allocation, want.allocationID).Error; err != nil { t.Fatal(err) }
		if err := db.First(&lot, want.lotID).Error; err != nil { t.Fatal(err) }
		if allocation.ConsumedBytes != want.consumed || lot.ConsumedBytes != want.consumed || lot.AvailableBytes != want.available {
			t.Fatalf("concurrent replay duplicated/omitted debit: allocation=%+v lot=%+v", allocation, lot)
		}
	}
	var total int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Select("COALESCE(SUM(delta_bytes),0)").Scan(&total).Error; err != nil { t.Fatal(err) }
	if total != -300 { t.Fatalf("ledger total=%d want -300", total) }
}
