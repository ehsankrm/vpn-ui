package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestQuotaLedgerEntriesRejectUpdateAndDelete(t *testing.T) {
	if err := InitDB(t.TempDir() + "/quota_ledger_immutable.db"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	db := GetDB()

	entry := &model.QuotaLedgerEntry{
		IdempotencyKey: "immutable-ledger-entry", OwnerUserID: 9201, QuotaID: 9202,
		EntryType: "usage_debit", DeltaBytes: -4096, CreatedAt: 123,
	}
	if err := db.Create(entry).Error; err != nil {
		t.Fatal(err)
	}

	updateErr := db.Model(&model.QuotaLedgerEntry{}).
		Where("id = ?", entry.Id).
		Update("delta_bytes", int64(-1)).Error
	if updateErr == nil {
		t.Fatal("ledger update unexpectedly succeeded; entries must be append-only")
	}

	deleteErr := db.Delete(&model.QuotaLedgerEntry{}, entry.Id).Error
	if deleteErr == nil {
		t.Fatal("ledger delete unexpectedly succeeded; entries must be append-only")
	}

	var persisted model.QuotaLedgerEntry
	if err := db.First(&persisted, entry.Id).Error; err != nil {
		t.Fatalf("immutable ledger row disappeared: %v", err)
	}
	if persisted.IdempotencyKey != entry.IdempotencyKey || persisted.DeltaBytes != -4096 || persisted.EntryType != "usage_debit" {
		t.Fatalf("ledger facts changed after rejected mutation: %+v", persisted)
	}
}
