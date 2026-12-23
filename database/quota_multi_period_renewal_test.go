package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// This exercises multiple consecutive renewals against the same allocation,
// including source-lot consumption, the immutable renewal ledger, and the
// configured renewal ceiling. It intentionally verifies every period boundary.
func TestQuotaAllocationAutoRenewAcrossMultipleConsecutivePeriods(t *testing.T) {
	db := quotaAutoRenewTestDB(t)

	owner := model.User{Username: "multi-period-owner", Enable: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{OwnerUserID: owner.Id, Name: "multi-period", State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	account := model.Account{Email: "multi-period@example.test", Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}

	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		AssignedBytes: 100, ConsumedBytes: 100, PackageQuotaBytes: 100,
		RenewalDuration: 60000, ExpiresAt: 900, State: model.QuotaAllocationExhausted,
		AutoRenewEnabled: true, AutoRenewLimit: 3,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}

	spent := model.QuotaCreditLot{
		LotKey: "multi-period-spent", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 100, ConsumedBytes: 100, State: model.QuotaLotExhausted,
	}
	if err := db.Create(&spent).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaAllocationSource{
		AllocationID: allocation.Id, CreditLotID: spent.Id,
		AssignedBytes: 100, ConsumedBytes: 100,
	}).Error; err != nil {
		t.Fatal(err)
	}

	periodLots := make([]model.QuotaCreditLot, 3)
	for i := range periodLots {
		periodLots[i] = model.QuotaCreditLot{
			LotKey: "multi-period-" + string(rune('1'+i)),
			QuotaID: quota.Id, OwnerUserID: owner.Id,
			GrantedBytes: 100, AvailableBytes: 100, State: model.QuotaLotAvailable,
		}
		if err := db.Create(&periodLots[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	for period := 0; period < 3; period++ {
		now := int64(1000000 + period*1000000)
		renewed, err := RenewDueQuotaAllocations(db, now)
		if err != nil {
			t.Fatalf("period %d renewal failed: %v", period+1, err)
		}
		if len(renewed) != 1 || renewed[0] != allocation.Id {
			t.Fatalf("period %d: expected exactly allocation %d to renew, got %v", period+1, allocation.Id, renewed)
		}

		var got model.QuotaAllocation
		if err := db.First(&got, allocation.Id).Error; err != nil {
			t.Fatal(err)
		}
		wantAssigned := int64((period + 2) * 100)
		if got.AssignedBytes != wantAssigned || got.ConsumedBytes != int64((period+1)*100) ||
			got.AutoRenewCount != period+1 || got.State != model.QuotaAllocationActive {
			t.Fatalf("period %d: unexpected allocation after renewal: %+v", period+1, got)
		}
		if got.AutoRenewEnabled != (period < 2) {
			t.Fatalf("period %d: auto-renew enabled=%v, want %v", period+1, got.AutoRenewEnabled, period < 2)
		}

		// A second scan before any new consumption must not renew the same period twice.
		again, err := RenewDueQuotaAllocations(db, now+1)
		if err != nil {
			t.Fatalf("period %d idempotent rescan failed: %v", period+1, err)
		}
		if len(again) != 0 {
			t.Fatalf("period %d: duplicate renewal on rescan: %v", period+1, again)
		}

		// Simulate full consumption of the newly funded source lot before the
		// next period. Keep the allocation, source slice and lot projections aligned.
		var source model.QuotaAllocationSource
		if err := db.Where("allocation_id = ? AND credit_lot_id = ?", allocation.Id, periodLots[period].Id).
			First(&source).Error; err != nil {
			t.Fatalf("period %d source slice missing: %v", period+1, err)
		}
		if err := db.Model(&model.QuotaAllocationSource{}).Where("id = ?", source.Id).
			Update("consumed_bytes", 100).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.QuotaCreditLot{}).Where("id = ?", periodLots[period].Id).
			Updates(map[string]any{"available_bytes": 0, "consumed_bytes": 100, "state": model.QuotaLotExhausted}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.QuotaAllocation{}).Where("id = ?", allocation.Id).
			Updates(map[string]any{"consumed_bytes": got.ConsumedBytes + 100, "state": model.QuotaAllocationExhausted}).Error; err != nil {
			t.Fatal(err)
		}
	}

	var final model.QuotaAllocation
	if err := db.First(&final, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if final.AssignedBytes != 400 || final.ConsumedBytes != 400 || final.AutoRenewCount != 3 ||
		final.AutoRenewEnabled || final.State != model.QuotaAllocationExhausted {
		t.Fatalf("unexpected final allocation after renewal ceiling: %+v", final)
	}

	var renewalCount int64
	if err := db.Model(&model.QuotaLedgerEntry{}).
		Where("allocation_id = ? AND entry_type = ?", allocation.Id, "quota_allocation_auto_renew").
		Count(&renewalCount).Error; err != nil {
		t.Fatal(err)
	}
	if renewalCount != 3 {
		t.Fatalf("expected exactly 3 immutable renewal ledger rows, got %d", renewalCount)
	}
	var operationCount int64
	if err := db.Model(&model.QuotaOperation{}).
		Where("operation_type = ? AND state = ?", "quota_allocation_auto_renew", model.QuotaOperationCompleted).
		Count(&operationCount).Error; err != nil {
		t.Fatal(err)
	}
	if operationCount != 3 {
		t.Fatalf("expected exactly 3 completed renewal operations, got %d", operationCount)
	}

	var sourceTotals struct {
		Assigned int64
		Consumed int64
	}
	if err := db.Model(&model.QuotaAllocationSource{}).
		Select("COALESCE(SUM(assigned_bytes - returned_bytes), 0) AS assigned, COALESCE(SUM(consumed_bytes), 0) AS consumed").
		Where("allocation_id = ?", allocation.Id).Scan(&sourceTotals).Error; err != nil {
		t.Fatal(err)
	}
	if sourceTotals.Assigned != final.AssignedBytes || sourceTotals.Consumed != final.ConsumedBytes {
		t.Fatalf("source provenance does not reconcile: sources=%+v allocation=%+v", sourceTotals, final)
	}

	lastScan, err := RenewDueQuotaAllocations(db, 5000000)
	if err != nil {
		t.Fatal(err)
	}
	if len(lastScan) != 0 {
		t.Fatalf("renewal ceiling must prevent a fourth renewal, got %v", lastScan)
	}
}
