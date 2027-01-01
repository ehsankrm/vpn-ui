package database

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openTestWalletDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "wallet_test.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	err = gdb.AutoMigrate(
		&model.User{},
		&model.ClientGroup{},
		&model.Account{},
		&model.AccountGroup{},
		&model.GroupTier{},
		&model.OwnerWallet{},
		&model.WalletCreditBatch{},
		&model.WalletLedger{},
		&model.WalletTopupRequest{},
		&model.WalletAccountHold{},
	)
	if err != nil {
		t.Fatalf("automigrate wallet models: %v", err)
	}
	return gdb
}

func TestWalletModelsAutoMigrateAndGroupTierRelation(t *testing.T) {
	gdb := openTestWalletDB(t)

	// Re-running AutoMigrate must be idempotent.
	if err := gdb.AutoMigrate(
		&model.ClientGroup{},
		&model.GroupTier{},
		&model.OwnerWallet{},
		&model.WalletCreditBatch{},
		&model.WalletLedger{},
		&model.WalletTopupRequest{},
		&model.WalletAccountHold{},
	); err != nil {
		t.Fatalf("second automigrate failed: %v", err)
	}

	silver := model.GroupTier{
		Name:            "Silver",
		BadgeKey:        "silver",
		ColorHex:        "#94a3b8",
		SortOrder:       2,
		Enabled:         true,
		PricePerGiB:     8000,
		Currency:        "IRT",
		MaxDownloadKbps: 50000,
		MaxUploadKbps:   25000,
		MaxClients:      100,
	}
	if err := gdb.Create(&silver).Error; err != nil {
		t.Fatalf("create tier: %v", err)
	}

	// Multiple groups can point to the same tier (N:1).
	g1 := model.ClientGroup{Name: "WireGuard-DE", TierID: &silver.ID}
	g2 := model.ClientGroup{Name: "OpenVPN-NL", TierID: &silver.ID}
	g3 := model.ClientGroup{Name: "Legacy-Unassigned"} // nil TierID stays on legacy path
	for _, g := range []*model.ClientGroup{&g1, &g2, &g3} {
		if err := gdb.Create(g).Error; err != nil {
			t.Fatalf("create group %s: %v", g.Name, err)
		}
	}

	var count int64
	if err := gdb.Model(&model.ClientGroup{}).Where("tier_id = ?", silver.ID).Count(&count).Error; err != nil {
		t.Fatalf("count groups in tier: %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 groups linked to silver tier, got %d", count)
	}

	// Unique idempotency key constraint on WalletLedger must reject duplicates.
	l1 := model.WalletLedger{
		IdempotencyKey: "idem-001",
		OwnerUserID:    10,
		EventType:      model.WalletLedgerTopup,
		Amount:         100000,
		BalanceAfter:   100000,
	}
	if err := gdb.Create(&l1).Error; err != nil {
		t.Fatalf("create ledger 1: %v", err)
	}
	l2 := l1
	l2.ID = 0
	if err := gdb.Create(&l2).Error; err == nil {
		t.Fatalf("expected unique constraint error for duplicate idempotency_key")
	}

	// Unique owner_user_id constraint on OwnerWallet must reject duplicates.
	w1 := model.OwnerWallet{OwnerUserID: 10, AvailableBalance: 100000, Currency: "IRT"}
	if err := gdb.Create(&w1).Error; err != nil {
		t.Fatalf("create wallet 1: %v", err)
	}
	w2 := model.OwnerWallet{OwnerUserID: 10, AvailableBalance: 50000, Currency: "IRT"}
	if err := gdb.Create(&w2).Error; err == nil {
		t.Fatalf("expected unique constraint error for duplicate owner_user_id")
	}
}
