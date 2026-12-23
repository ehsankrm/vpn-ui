package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestQuotaLedgerIdempotencyKeyRejectsDuplicateFinancialEffect(t *testing.T) {
	if err := InitDB(t.TempDir() + "/quota_ledger_idempotency.db"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	db := GetDB()

	first := &model.QuotaLedgerEntry{
		IdempotencyKey: "same-financial-effect", OwnerUserID: 9301, QuotaID: 9302,
		EntryType: "usage_debit", DeltaBytes: -700, CreatedAt: 100,
	}
	if err := db.Create(first).Error; err != nil {
		t.Fatal(err)
	}
	duplicate := &model.QuotaLedgerEntry{
		IdempotencyKey: "same-financial-effect", OwnerUserID: 9301, QuotaID: 9302,
		EntryType: "usage_debit", DeltaBytes: -700, CreatedAt: 101,
	}
	if err := db.Create(duplicate).Error; err == nil {
		t.Fatal("duplicate idempotency key unexpectedly created a second ledger effect")
	}

	var count int64
	if err := db.Model(&model.QuotaLedgerEntry{}).
		Where("idempotency_key = ?", first.IdempotencyKey).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("ledger rows for idempotency key=%d, want exactly 1", count)
	}
	var persisted model.QuotaLedgerEntry
	if err := db.Where("idempotency_key = ?", first.IdempotencyKey).First(&persisted).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.DeltaBytes != -700 || persisted.CreatedAt != 100 {
		t.Fatalf("original ledger effect changed: %+v", persisted)
	}
}
