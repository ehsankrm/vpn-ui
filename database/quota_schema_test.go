package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestQuotaLedgerDatabaseGuards(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := gdb.AutoMigrate(&model.QuotaLedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	if err := installQuotaLedgerGuards(gdb); err != nil {
		t.Fatal(err)
	}
	entry := model.QuotaLedgerEntry{
		IdempotencyKey: "test:immutable:0",
		OwnerUserID:    1,
		QuotaID:        1,
		EntryType:      "grant",
		DeltaBytes:     1024,
	}
	if err := gdb.Create(&entry).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Exec("UPDATE quota_ledger_entries SET delta_bytes = ? WHERE id = ?", 2048, entry.Id).Error; err == nil {
		t.Fatal("raw SQL update bypassed the ledger immutability trigger")
	}
	if err := gdb.Exec("DELETE FROM quota_ledger_entries WHERE id = ?", entry.Id).Error; err == nil {
		t.Fatal("raw SQL delete bypassed the ledger immutability trigger")
	}
}
