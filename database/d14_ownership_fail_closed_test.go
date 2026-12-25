package database

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func d14TestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "d14.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
		t.Fatalf("pragma fk: %v", err)
	}
	if err := db.AutoMigrate(
		&model.User{},
		&model.Inbound{},
		&model.ClientGroup{},
		&model.GroupInbound{},
		&model.Account{},
		&model.AccountGroup{},
		&model.AccountInbound{},
		&model.ResellerProfile{},
		&model.ResellerClient{},
		&model.InboundAccess{},
		&xray.ClientTraffic{},
		&model.Quota{},
		&model.QuotaGroupScope{},
		&model.QuotaCreditLot{},
		&model.QuotaAllocation{},
		&model.QuotaAllocationSource{},
		&model.QuotaLedgerEntry{},
		&model.QuotaOperation{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func assertD14SQLiteIntegrity(t *testing.T, db *gorm.DB) {
	t.Helper()
	var ic string
	if err := db.Raw("PRAGMA integrity_check").Scan(&ic).Error; err != nil {
		t.Fatalf("integrity_check: %v", err)
	}
	if ic != "ok" {
		t.Fatalf("unexpected integrity_check: %s", ic)
	}
	var fks []map[string]any
	if err := db.Raw("PRAGMA foreign_key_check").Scan(&fks).Error; err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	}
	if len(fks) != 0 {
		t.Fatalf("foreign key violations: %v", fks)
	}
}

func seedD14UsersAndGroup(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Create(&model.User{Id: 1, Username: "panel_owner", Password: "x", Enable: true, IsPanelOwner: true, IsSuperAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.User{Id: 6, Username: "admin_6", Password: "x", Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 10, UserId: 1, Tag: "inb-10", Protocol: model.VLESS, Port: 443, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientGroup{ID: 20, Name: "grp-20"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.GroupInbound{GroupID: 20, InboundID: 10}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.InboundAccess{UserId: 6, InboundId: 10}).Error; err != nil {
		t.Fatal(err)
	}
}

func seedD14Account(t *testing.T, db *gorm.DB, id int, email string, ownerAdminID int, ownerConfirmed bool, inferredOwnerID int, totalBytes int64) model.Account {
	t.Helper()
	acc := model.Account{
		Id: id, Email: email, Enable: true, TotalGB: totalBytes,
		OwnerAdminID: ownerAdminID, OwnerConfirmed: ownerConfirmed,
	}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	if inferredOwnerID > 0 {
		if err := db.Exec("UPDATE accounts SET inferred_owner_id = ? WHERE id = ?", inferredOwnerID, id).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.First(&acc, id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: id, GroupID: 20}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: 10, Enable: true, Email: email, Up: 100, Down: 200, Total: totalBytes}).Error; err != nil {
		t.Fatal(err)
	}
	return acc
}

func TestD14ScenarioA_InferredOwnerNotMigratedAndReportedSkipped(t *testing.T) {
	db := d14TestDB(t)
	seedD14UsersAndGroup(t, db)
	acc := seedD14Account(t, db, 101, "a-inferred6@example.test", 0, false, 6, 10000)

	res, err := MigrateLegacyQuotasToStageG(db, StageGMigrationOptions{OperationKey: "d14-a", ActorUserID: 1, NowUnix: 1700000100})
	if err != nil {
		t.Fatalf("Stage G: %v", err)
	}
	if res.MigratedQuotas != 0 || res.MigratedLots != 0 || res.MigratedAllocations != 0 {
		t.Fatalf("expected zero migrations for unconfirmed inferred owner, got %+v", res)
	}
	foundSkip := false
	for _, sk := range res.Skipped {
		if sk.Entity == "account" && sk.ID == acc.Id && strings.Contains(sk.Reason, "inferred_owner_id=6") {
			foundSkip = true
		}
	}
	if !foundSkip {
		t.Fatalf("expected skipped entry for account %d, got %+v", acc.Id, res.Skipped)
	}
	if ownerID, err := QuotaOwnerUserIDTx(db, &acc); err != nil || ownerID != 0 {
		t.Fatalf("expected owner=0 err=nil, got owner=%d err=%v", ownerID, err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return RecordCoreQuotaLedgerTx(tx, "d14-a-src", []*xray.ClientTraffic{{InboundId: 10, Email: acc.Email, Up: 400, Down: 600}})
	}); err != nil {
		t.Fatalf("consumption: %v", err)
	}
	if refunded, err := RefundQuotaClientByEmailForGroupTx(db, 20, acc.Email, "d14-a-del", "d14-a-ref"); err != nil || refunded != 0 {
		t.Fatalf("expected 0/nil refund with no allocation, got %d/%v", refunded, err)
	}
	var ledgerCount int64
	db.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount)
	if ledgerCount != 0 {
		t.Fatalf("expected zero ledger entries, got %d", ledgerCount)
	}
	assertD14SQLiteIntegrity(t, db)
}

func TestD14ScenarioA2_LegacyActiveAllocationWithUnconfirmedOwnerFailsClosed(t *testing.T) {
	db := d14TestDB(t)
	seedD14UsersAndGroup(t, db)
	acc := seedD14Account(t, db, 102, "a2-legacy@example.test", 0, false, 6, 10000)
	if err := db.Create(&model.Quota{Id: 1, OwnerUserID: 6, Name: "legacy-q", GroupID: 20, State: model.QuotaStateActive, CreatedBy: 1, CreatedAt: 1700000000, UpdatedAt: 1700000000}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaAllocation{Id: 1, QuotaID: 1, AccountID: acc.Id, AccountEmail: acc.Email, GroupID: 20, AssignedBytes: 10000, ConsumedBytes: 300, State: model.QuotaAllocationActive}).Error; err != nil {
		t.Fatal(err)
	}
	up := float64(999999)
	if err := EnforceQuotaClientUpdateTx(db, 10, model.Client{Email: acc.Email, Enable: true, TotalGB: 10000}, model.Client{Email: acc.Email, Enable: true, TotalGB: 20000, SpeedLimitUp: &up}, "d14-a2-upd"); err == nil {
		t.Fatal("expected EnforceQuotaClientUpdateTx to fail closed for unconfirmed owner with active allocation")
	}
	if _, err := RefundQuotaClientByEmailForGroupTx(db, 20, acc.Email, "d14-a2-del", "d14-a2-ref"); err == nil {
		t.Fatal("expected RefundQuotaClientByEmailForGroupTx to fail closed for unconfirmed owner with active allocation")
	}
	assertD14SQLiteIntegrity(t, db)
}

func TestD14ScenarioB_MissingOwnerStaysFailClosed(t *testing.T) {
	db := d14TestDB(t)
	seedD14UsersAndGroup(t, db)
	acc := seedD14Account(t, db, 124, "b-inferred0@example.test", 0, false, 0, 10000)

	res, err := MigrateLegacyQuotasToStageG(db, StageGMigrationOptions{OperationKey: "d14-b", ActorUserID: 1, NowUnix: 1700000100})
	if err != nil {
		t.Fatalf("Stage G: %v", err)
	}
	if res.MigratedQuotas != 0 || res.MigratedLots != 0 || res.MigratedAllocations != 0 {
		t.Fatalf("expected zero migrations, got %+v", res)
	}
	foundSkip := false
	for _, sk := range res.Skipped {
		if sk.Entity == "account" && sk.ID == acc.Id && strings.Contains(sk.Reason, "missing explicit account ownership") {
			foundSkip = true
		}
	}
	if !foundSkip {
		t.Fatalf("expected skipped entry for account %d, got %+v", acc.Id, res.Skipped)
	}
	assertD14SQLiteIntegrity(t, db)
}

func TestD14ScenarioCEG_ConfirmedOwnerFullLifecycleAndRollback(t *testing.T) {
	// Scenarios C, E, and G2 (rollback refused after consumption + refund)
	db := d14TestDB(t)
	seedD14UsersAndGroup(t, db)
	acc := seedD14Account(t, db, 103, "c-confirmed6@example.test", 6, true, 0, 10000)

	res, err := MigrateLegacyQuotasToStageG(db, StageGMigrationOptions{OperationKey: "d14-c", ActorUserID: 1, NowUnix: 1700000100})
	if err != nil {
		t.Fatalf("Stage G: %v", err)
	}
	if res.MigratedQuotas != 1 || res.MigratedLots != 1 || res.MigratedAllocations != 1 {
		t.Fatalf("expected 1/1/1 migrated, got %+v", res)
	}
	ownerID, err := QuotaOwnerUserIDTx(db, &acc)
	if err != nil || ownerID != 6 {
		t.Fatalf("expected owner=6, got %d err=%v", ownerID, err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return RecordCoreQuotaLedgerTx(tx, "d14-c-src", []*xray.ClientTraffic{{InboundId: 10, Email: acc.Email, Up: 400, Down: 600}})
	}); err != nil {
		t.Fatalf("consumption: %v", err)
	}
	if err := db.Where("account_id = ? AND group_id = ?", acc.Id, 20).Delete(&model.AccountGroup{}).Error; err != nil {
		t.Fatal(err)
	}
	refunded, err := RefundQuotaClientByEmailForGroupTx(db, 20, acc.Email, "d14-c-del", "d14-c-ref")
	if err != nil || refunded != 8700 {
		t.Fatalf("expected 8700 refunded via group path, got %d err=%v", refunded, err)
	}
	var lot model.QuotaCreditLot
	if err := db.First(&lot, res.CreatedLotIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != 8700 || lot.ConsumedBytes != 1300 {
		t.Fatalf("unexpected lot projection: %+v", lot)
	}
	var alloc model.QuotaAllocation
	if err := db.First(&alloc, res.CreatedAllocIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	if alloc.State != model.QuotaAllocationReleased || alloc.AssignedBytes != 1300 || alloc.ConsumedBytes != 1300 {
		t.Fatalf("unexpected allocation after refund: %+v", alloc)
	}
	var u6 model.User
	if err := db.First(&u6, 6).Error; err != nil {
		t.Fatal(err)
	}
	ledgerResp, err := ListQuotaLedgerEntries(db, &u6, res.CreatedQuotaIDs[0], "all", 50, 0)
	if err != nil || len(ledgerResp.Rows) != 7 {
		t.Fatalf("expected 7 ledger rows for user 6, got err=%v count=%d", err, len(ledgerResp.Rows))
	}
	for _, row := range ledgerResp.Rows {
		if row.OwnerUserID != 6 {
			t.Fatalf("mismatched ledger owner: %+v", row)
		}
	}
	// Scenario G2: rollback MUST refuse after post-migration consumption/refund
	if err := RollbackStageGMigration(db, "d14-c"); err == nil || !strings.Contains(err.Error(), "post-migration ledger entries") {
		t.Fatalf("expected rollback refusal after consumption/refund, got %v", err)
	}
	assertD14SQLiteIntegrity(t, db)

	// Scenario G1: clean rollback immediately after Stage G balances ledger to zero
	dbClean := d14TestDB(t)
	seedD14UsersAndGroup(t, dbClean)
	seedD14Account(t, dbClean, 401, "g-confirmed6@example.test", 6, true, 0, 10000)
	resClean, err := MigrateLegacyQuotasToStageG(dbClean, StageGMigrationOptions{OperationKey: "d14-g1", ActorUserID: 1, NowUnix: 1700000100})
	if err != nil {
		t.Fatal(err)
	}
	if err := RollbackStageGMigration(dbClean, "d14-g1"); err != nil {
		t.Fatalf("clean rollback: %v", err)
	}
	var allocCount, srcCount int64
	dbClean.Model(&model.QuotaAllocation{}).Count(&allocCount)
	dbClean.Model(&model.QuotaAllocationSource{}).Count(&srcCount)
	if allocCount != 0 || srcCount != 0 {
		t.Fatalf("expected alloc/source deleted on rollback, got alloc=%d src=%d", allocCount, srcCount)
	}
	var qt model.Quota
	if err := dbClean.First(&qt, resClean.CreatedQuotaIDs[0]).Error; err != nil || qt.State != model.QuotaStateClosed {
		t.Fatalf("expected closed quota after rollback, got %+v err=%v", qt, err)
	}
	var cleanLot model.QuotaCreditLot
	if err := dbClean.First(&cleanLot, resClean.CreatedLotIDs[0]).Error; err != nil || cleanLot.State != model.QuotaLotRevoked || cleanLot.AvailableBytes != 0 || cleanLot.RevokedBytes != 9700 {
		t.Fatalf("unexpected lot after rollback: %+v err=%v", cleanLot, err)
	}
	var op model.QuotaOperation
	if err := dbClean.Where("operation_key = ?", "d14-g1").First(&op).Error; err != nil || op.State != model.QuotaOperationFailed {
		t.Fatalf("expected operation state=failed after rollback, got %+v err=%v", op, err)
	}
	var netDelta int64
	if err := dbClean.Raw(fmt.Sprintf("SELECT COALESCE(SUM(delta_bytes), 0) FROM quota_ledger_entries WHERE quota_id = %d", qt.Id)).Scan(&netDelta).Error; err != nil || netDelta != 0 {
		t.Fatalf("expected balanced net ledger delta=0 after rollback, got %d err=%v", netDelta, err)
	}
	assertD14SQLiteIntegrity(t, dbClean)
}
