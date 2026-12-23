package database

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func TestConcurrentQuotaClientCreateCannotExceedMaxClients(t *testing.T) {
	db := quotaAutoRenewTestDB(t)

	owner := model.User{Username: "max-clients-owner", Enable: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{
		OwnerUserID: owner.Id, Name: "single-client", GroupID: 77,
		State: model.QuotaStateActive, MaxClients: 1,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{
		LotKey: "max-clients-funding", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 20, AvailableBytes: 20, State: model.QuotaLotAvailable,
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}

	emails := []string{"concurrent-a@example.test", "concurrent-b@example.test"}
	for _, email := range emails {
		account := model.Account{Email: email, OwnerAdminID: owner.Id, Enable: true}
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}

	start := make(chan struct{})
	results := make(chan error, len(emails))
	var wg sync.WaitGroup
	for i, email := range emails {
		wg.Add(1)
		go func(index int, clientEmail string) {
			defer wg.Done()
			<-start
			unlock := LockQuotaMutation()
			defer unlock()
			results <- db.Transaction(func(tx *gorm.DB) error {
				return EnforceQuotaClientCreateForGroupTx(
					tx, owner.Id, 77,
					[]model.Client{{Email: clientEmail, TotalGB: 10}},
					fmt.Sprintf("concurrent-create-%d", index),
				)
			})
		}(i, email)
	}
	close(start)
	wg.Wait()
	close(results)

	successes, maxClientRejections := 0, 0
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrQuotaMaxClientsReached):
			maxClientRejections++
		default:
			t.Fatalf("unexpected concurrent create result: %v", err)
		}
	}
	if successes != 1 || maxClientRejections != 1 {
		t.Fatalf("expected one successful create and one MaxClients rejection, got success=%d rejected=%d", successes, maxClientRejections)
	}

	var allocations int64
	if err := db.Model(&model.QuotaAllocation{}).Where("quota_id = ? AND state = ?", quota.Id, model.QuotaAllocationActive).Count(&allocations).Error; err != nil {
		t.Fatal(err)
	}
	if allocations != 1 {
		t.Fatalf("MaxClients=1 must leave exactly one active allocation, got %d", allocations)
	}
	var finalLot model.QuotaCreditLot
	if err := db.First(&finalLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if finalLot.AvailableBytes != 10 {
		t.Fatalf("rejected create must not consume credit: available=%d, want=10", finalLot.AvailableBytes)
	}
	var ledgerRows int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("quota_id = ? AND entry_type = ?", quota.Id, "client_allocate").Count(&ledgerRows).Error; err != nil {
		t.Fatal(err)
	}
	if ledgerRows != 1 {
		t.Fatalf("expected exactly one allocation ledger row, got %d", ledgerRows)
	}
}
