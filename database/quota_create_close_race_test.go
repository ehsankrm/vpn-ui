package database

import (
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func TestConcurrentQuotaClientCreateAndCloseRemainConsistent(t *testing.T) {
	db := quotaAutoRenewTestDB(t)
	owner := model.User{Username: "create-close-owner", Enable: true}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }

	const groupID = 77
	quota := model.Quota{OwnerUserID: owner.Id, Name: "create-close", GroupID: groupID, State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	account := model.Account{Email: "create-close@example.test", Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }

	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: groupID, AssignedBytes: 100, ConsumedBytes: 20,
		PackageQuotaBytes: 100, State: model.QuotaAllocationActive,
	}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{
		LotKey: "create-close-lot", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 100, AvailableBytes: 0, ConsumedBytes: 20, State: model.QuotaLotAvailable,
	}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaAllocationSource{
		AllocationID: allocation.Id, CreditLotID: lot.Id,
		AssignedBytes: 100, ConsumedBytes: 20,
	}).Error; err != nil { t.Fatal(err) }

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		<-start
		unlock := LockQuotaMutation()
		defer unlock()
		errs <- db.Transaction(func(tx *gorm.DB) error {
			refunded, err := RefundQuotaClientAllocationTx(tx, quota.Id, account.Email, "concurrent-close", "close-op")
			if err == nil && refunded != 80 {
				t.Errorf("expected exactly 80 unused bytes refunded, got %d", refunded)
			}
			return err
		})
	}()

	go func() {
		defer wg.Done()
		<-start
		unlock := LockQuotaMutation()
		defer unlock()
		returned := db.Transaction(func(tx *gorm.DB) error {
			client := model.Client{Email: account.Email, TotalGB: 50}
			return EnforceQuotaClientCreateForGroupTx(tx, owner.Id, groupID, []model.Client{client}, "create-op")
		})
		errs <- returned
	}()

	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil { t.Fatalf("concurrent quota mutation failed: %v", err) }
	}

	var got model.QuotaAllocation
	if err := db.First(&got, allocation.Id).Error; err != nil { t.Fatal(err) }
	var gotLot model.QuotaCreditLot
	if err := db.First(&gotLot, lot.Id).Error; err != nil { t.Fatal(err) }

	var sources []model.QuotaAllocationSource
	if err := db.Where("allocation_id = ?", allocation.Id).Find(&sources).Error; err != nil { t.Fatal(err) }
	var netAssigned, consumed int64
	for _, source := range sources {
		netAssigned += source.AssignedBytes - source.ReturnedBytes
		consumed += source.ConsumedBytes
	}
	if netAssigned != got.AssignedBytes || consumed != got.ConsumedBytes {
		t.Fatalf("allocation/source mismatch: net assigned=%d allocation assigned=%d source consumed=%d allocation consumed=%d",
			netAssigned, got.AssignedBytes, consumed, got.ConsumedBytes)
	}
	if got.ConsumedBytes != 20 || got.ReservedBytes != 0 {
		t.Fatalf("unexpected consumption or reservation after race: %+v", got)
	}

	switch got.State {
	case model.QuotaAllocationReleased:
		if got.AssignedBytes != 20 || gotLot.AvailableBytes != 80 {
			t.Fatalf("close-after-create state mismatch: allocation=%+v lot=%+v", got, gotLot)
		}
	case model.QuotaAllocationActive:
		if got.AssignedBytes != 70 || gotLot.AvailableBytes != 30 {
			t.Fatalf("create-after-close state mismatch: allocation=%+v lot=%+v", got, gotLot)
		}
	default:
		t.Fatalf("unexpected final allocation state %q", got.State)
	}

	var refundRows, allocateRows int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("allocation_id = ? AND entry_type = ?", allocation.Id, "client_delete_refund").Count(&refundRows).Error; err != nil { t.Fatal(err) }
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("allocation_id = ? AND entry_type = ?", allocation.Id, "client_allocate").Count(&allocateRows).Error; err != nil { t.Fatal(err) }
	if refundRows != 1 || allocateRows < 0 || allocateRows > 1 {
		t.Fatalf("unexpected mutation ledger counts: refunds=%d allocations=%d", refundRows, allocateRows)
	}
}
