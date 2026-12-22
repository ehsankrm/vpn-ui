package database

import (
	"testing"
	"errors"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func quotaAutoRenewTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := quotaAllocationSourceTestDB(t)
	if err := db.AutoMigrate(&model.User{}, &model.Account{}, &model.TelegramManager{}, &model.QuotaOperation{}, &model.QuotaRenewalNotice{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestQuotaAllocationAutoRenewOnVolumeExhaustionIsAtomicAndLimited(t *testing.T) {
	db := quotaAutoRenewTestDB(t)
	owner := model.User{Username: "quota-owner", Enable: true}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: owner.Id, Name: "silver", State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	account := model.Account{Email: "client@example.test", Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: "client@example.test",
		AssignedBytes: 100, ConsumedBytes: 100, PackageQuotaBytes: 100,
		RenewalDuration: 60000, State: model.QuotaAllocationExhausted,
		AutoRenewEnabled: true, AutoRenewLimit: 1,
	}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	oldLot := model.QuotaCreditLot{LotKey: "spent", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 100, ConsumedBytes: 100, State: model.QuotaLotExhausted}
	newLot := model.QuotaCreditLot{LotKey: "renewal", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 100, AvailableBytes: 100, State: model.QuotaLotAvailable}
	for _, lot := range []*model.QuotaCreditLot{&oldLot, &newLot} {
		if err := db.Create(lot).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.QuotaAllocationSource{AllocationID: allocation.Id, CreditLotID: oldLot.Id,
		AssignedBytes: 100, ConsumedBytes: 100}).Error; err != nil { t.Fatal(err) }

	renewed, err := RenewDueQuotaAllocations(db, 1000000)
	if err != nil { t.Fatal(err) }
	if len(renewed) != 1 || renewed[0] != allocation.Id { t.Fatalf("unexpected renewed IDs: %v", renewed) }
	var got model.QuotaAllocation
	if err := db.First(&got, allocation.Id).Error; err != nil { t.Fatal(err) }
	if got.AssignedBytes != 200 || got.ConsumedBytes != 100 || got.AutoRenewCount != 1 ||
		got.AutoRenewEnabled || got.ExpiresAt != 1060 || !got.LastRenewalAutomatic {
		t.Fatalf("unexpected allocation after renewal: %+v", got)
	}
	var lot model.QuotaCreditLot
	if err := db.First(&lot, newLot.Id).Error; err != nil { t.Fatal(err) }
	if lot.AvailableBytes != 0 { t.Fatalf("new lot should be debited, available=%d", lot.AvailableBytes) }
	var renewals int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("allocation_id = ? AND entry_type = ?", allocation.Id, "quota_allocation_auto_renew").Count(&renewals).Error; err != nil { t.Fatal(err) }
	if renewals != 1 { t.Fatalf("expected one renewal ledger row, got %d", renewals) }
	again, err := RenewDueQuotaAllocations(db, 1000001)
	if err != nil { t.Fatal(err) }
	if len(again) != 0 { t.Fatalf("limit=1 must disable further renewals, got %v", again) }
}

func TestQuotaAllocationAutoRenewExpiryRefundsUnusedBeforeFundingNextPeriod(t *testing.T) {
	db := quotaAutoRenewTestDB(t)
	owner := model.User{Username: "expiry-owner", Enable: true}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: owner.Id, Name: "bronze", State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	account := model.Account{Email: "expiry@example.test", Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: "expiry@example.test",
		AssignedBytes: 100, ConsumedBytes: 30, PackageQuotaBytes: 100,
		RenewalDuration: 60000, ExpiresAt: 999, State: model.QuotaAllocationActive,
		AutoRenewEnabled: true,
	}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	oldLot := model.QuotaCreditLot{LotKey: "old-period", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 100, ConsumedBytes: 30, State: model.QuotaLotAvailable}
	newLot := model.QuotaCreditLot{LotKey: "new-period", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 100, AvailableBytes: 100, State: model.QuotaLotAvailable}
	for _, lot := range []*model.QuotaCreditLot{&oldLot, &newLot} {
		if err := db.Create(lot).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.QuotaAllocationSource{AllocationID: allocation.Id, CreditLotID: oldLot.Id,
		AssignedBytes: 100, ConsumedBytes: 30}).Error; err != nil { t.Fatal(err) }

	renewed, err := RenewDueQuotaAllocations(db, 1000000)
	if err != nil { t.Fatal(err) }
	if len(renewed) != 1 { t.Fatalf("expected one expiry renewal, got %v", renewed) }
	var got model.QuotaAllocation
	if err := db.First(&got, allocation.Id).Error; err != nil { t.Fatal(err) }
	if got.AssignedBytes != 130 || got.ConsumedBytes != 30 || got.ExpiresAt != 1060 {
		t.Fatalf("unused prior bytes were not refunded before next package: %+v", got)
	}
	var prior model.QuotaCreditLot
	if err := db.First(&prior, oldLot.Id).Error; err != nil { t.Fatal(err) }
	if prior.AvailableBytes != 0 { t.Fatalf("returned credit should be re-used from its original lot for the new package, available=%d", prior.AvailableBytes) }
	var nextPeriod model.QuotaCreditLot
	if err := db.First(&nextPeriod, newLot.Id).Error; err != nil { t.Fatal(err) }
	if nextPeriod.AvailableBytes != 70 { t.Fatalf("expected 70 bytes to remain in the next lot after reusing the original refund, got %d", nextPeriod.AvailableBytes) }
	var sources []model.QuotaAllocationSource
	if err := db.Where("allocation_id = ?", allocation.Id).Order("id ASC").Find(&sources).Error; err != nil { t.Fatal(err) }
	var netAssigned, consumed int64
	for _, source := range sources { netAssigned += source.AssignedBytes-source.ReturnedBytes; consumed += source.ConsumedBytes }
	if netAssigned != got.AssignedBytes || consumed != got.ConsumedBytes {
		t.Fatalf("source provenance no longer reconciles: assigned=%d/%d consumed=%d/%d", netAssigned, got.AssignedBytes, consumed, got.ConsumedBytes)
	}
}


func TestQuotaAllocationAutoRenewDoesNotBypassQuotaPeriodLimit(t *testing.T) {
	db := quotaAutoRenewTestDB(t)
	owner := model.User{Username: "period-owner", Enable: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{OwnerUserID: owner.Id, Name: "period-gated", State: model.QuotaStateActive, DailyLimitBytes: 100}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	account := model.Account{Email: "period-gated@example.test", Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		AssignedBytes: 100, ConsumedBytes: 100, PackageQuotaBytes: 100,
		RenewalDuration: 60000, State: model.QuotaAllocationExhausted, AutoRenewEnabled: true,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	oldLot := model.QuotaCreditLot{LotKey: "period-spent", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 100, ConsumedBytes: 100, State: model.QuotaLotExhausted}
	newLot := model.QuotaCreditLot{LotKey: "period-next", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 100, AvailableBytes: 100, State: model.QuotaLotAvailable}
	for _, lot := range []*model.QuotaCreditLot{&oldLot, &newLot} {
		if err := db.Create(lot).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.QuotaAllocationSource{AllocationID: allocation.Id, CreditLotID: oldLot.Id,
		AssignedBytes: 100, ConsumedBytes: 100}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "period-gate-usage", OwnerUserID: owner.Id, QuotaID: quota.Id,
		AllocationID: allocation.Id, AccountID: account.Id, EntryType: "usage", DeltaBytes: -100, CreatedAt: 1000,
	}).Error; err != nil {
		t.Fatal(err)
	}

	renewed, err := RenewDueQuotaAllocations(db, 1000000)
	if err != nil {
		t.Fatal(err)
	}
	if len(renewed) != 0 {
		t.Fatalf("daily quota limit must block auto-renew, got %v", renewed)
	}
	var got model.QuotaAllocation
	if err := db.First(&got, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.State != model.QuotaAllocationExhausted || got.AssignedBytes != 100 || got.AutoRenewCount != 0 {
		t.Fatalf("period limit was bypassed: %+v", got)
	}

	if err := db.Model(&model.Quota{}).Where("id = ?", quota.Id).Update("daily_limit_bytes", 200).Error; err != nil {
		t.Fatal(err)
	}
	renewed, err = RenewDueQuotaAllocations(db, 1000000)
	if err != nil {
		t.Fatal(err)
	}
	if len(renewed) != 1 || renewed[0] != allocation.Id {
		t.Fatalf("raising the period limit should allow the due renewal, got %v", renewed)
	}
}

func TestConfigureQuotaAllocationAutoRenewIsOwnerScopedAndValidatesPlan(t *testing.T) {
	db := quotaAutoRenewTestDB(t)
	owner := model.User{Username: "policy-owner", Enable: true}
	other := model.User{Username: "other-owner", Enable: true}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&other).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: owner.Id, Name: "policy", State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: 31, AssignedBytes: 100,
		PackageQuotaBytes: 100, State: model.QuotaAllocationExhausted}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }

	limit, volume, duration := 3, int64(200), int64(86400000)
	if err := ConfigureQuotaAllocationAutoRenew(db, &other, quota.Id, allocation.Id,
		true, &limit, &volume, &duration, false, true); !errors.Is(err, ErrQuotaDashboardAccessDenied) {
		t.Fatalf("non-owner must not configure another quota: %v", err)
	}
	if err := ConfigureQuotaAllocationAutoRenew(db, &owner, quota.Id, allocation.Id,
		true, &limit, &volume, &duration, false, true); err != nil { t.Fatal(err) }
	var got model.QuotaAllocation
	if err := db.First(&got, allocation.Id).Error; err != nil { t.Fatal(err) }
	if !got.AutoRenewEnabled || got.AutoRenewLimit != 3 || got.AutoRenewCount != 0 ||
		got.AutoRenewQuotaBytes == nil || *got.AutoRenewQuotaBytes != volume ||
		got.AutoRenewDuration == nil || *got.AutoRenewDuration != duration {
		t.Fatalf("auto-renew package was not persisted: %+v", got)
	}
	if err := ConfigureQuotaAllocationAutoRenew(db, &owner, quota.Id, allocation.Id,
		true, nil, nil, nil, true, false); err != nil { t.Fatal(err) }
	if err := db.First(&got, allocation.Id).Error; err != nil { t.Fatal(err) }
	if got.AutoRenewQuotaBytes != nil || got.AutoRenewDuration != nil || !got.AutoRenewEnabled {
		t.Fatalf("clearing overrides should inherit the current package: %+v", got)
	}
}

func TestQuotaAllocationTimeOnlyRenewalDoesNotImmediatelyRetriggerOnVolume(t *testing.T) {
	db := quotaAutoRenewTestDB(t)
	owner := model.User{Username: "time-only-owner", Enable: true}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: owner.Id, Name: "time-only", State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	account := model.Account{Email: "time-only@example.test", Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	duration := int64(60000)
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: "time-only@example.test",
		AssignedBytes: 50, ConsumedBytes: 50, PackageQuotaBytes: 0,
		RenewalDuration: duration, ExpiresAt: 999, State: model.QuotaAllocationActive,
		AutoRenewEnabled: true,
	}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{LotKey: "time-only-spent", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 50, ConsumedBytes: 50, State: model.QuotaLotExhausted}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaAllocationSource{AllocationID: allocation.Id, CreditLotID: lot.Id,
		AssignedBytes: 50, ConsumedBytes: 50}).Error; err != nil { t.Fatal(err) }

	renewed, err := RenewDueQuotaAllocations(db, 1000000)
	if err != nil || len(renewed) != 1 { t.Fatalf("expected one time-only renewal, ids=%v err=%v", renewed, err) }
	again, err := RenewDueQuotaAllocations(db, 1000001)
	if err != nil || len(again) != 0 { t.Fatalf("time-only package must not immediately retrigger on exhausted historical bytes, ids=%v err=%v", again, err) }
	var got model.QuotaAllocation
	if err := db.First(&got, allocation.Id).Error; err != nil { t.Fatal(err) }
	if got.PackageQuotaBytes != 0 || got.ExpiresAt != 1060 || got.AutoRenewCount != 1 {
		t.Fatalf("unexpected time-only package state: %+v", got)
	}
}
