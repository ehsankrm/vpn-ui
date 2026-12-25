package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func captureStageGRun(t *testing.T, args ...string) (string, error) {
	t.Helper()
	old := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	runErr := run(args)
	_ = writer.Close()
	os.Stdout = old
	output, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(output), runErr
}

func TestStageGRunnerDryRunApplyRollbackAgainstStagingSQLite(t *testing.T) {
	root := filepath.Join(t.TempDir(), "staging")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "vpn-ui-staging.db")
	backupPath := filepath.Join(root, "vpn-ui-before-stage-g.db")
	// An existing empty file prevents InitDB's legacy-path migration from
	// adopting any unrelated runner database into this isolated fixture.
	if err := os.WriteFile(dbPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(dbPath); err != nil {
		t.Fatalf("initialize the real panel staging schema: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()
	// InitDB prepares the panel's base schema. Stage G runs only after the
	// quota schema migration has completed, so apply those quota models here.
	if err := db.AutoMigrate(
		&model.Quota{},
		&model.QuotaGroupScope{},
		&model.QuotaCreditLot{},
		&model.QuotaAllocation{},
		&model.QuotaAllocationSource{},
		&model.QuotaOperation{},
		&model.QuotaLedgerEntry{},
	); err != nil {
		t.Fatalf("apply staging quota schema: %v", err)
	}
	var owner model.User
	if err := db.Where("is_super_admin = ?", true).First(&owner).Error; err != nil {
		t.Fatalf("find seeded staging panel owner: %v", err)
	}
	rep := model.User{Username: "stage-reseller", Password: "hash", Enable: true, IsReseller: true}
	if err := db.Create(&rep).Error; err != nil {
		t.Fatal(err)
	}
	inbound := model.Inbound{UserId: rep.Id, Tag: "stage-group", Remark: "Stage G fixture", Port: 12000, Protocol: model.VLESS, Enable: true, Settings: `{"clients":[]}`, StreamSettings: "{}"}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	const canonicalGroupID = 9001
	if err := db.Create(&model.ClientGroup{ID: canonicalGroupID, Name: "stage-canonical-group"}).Error; err != nil {
		t.Fatal(err)
	}
	const changedGroupID = 9002
	if err := db.Create(&model.ClientGroup{ID: changedGroupID, Name: "changed-canonical-group"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.GroupInbound{GroupID: canonicalGroupID, InboundID: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	account := model.Account{OwnerAdminID: rep.Id, OwnerConfirmed: true, Email: "stage-client@example.invalid", UUID: "stage-uuid", TotalGB: 10 << 30, Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: canonicalGroupID}).Error; err != nil { t.Fatal(err) }
	const allowance = int64(20 << 30)
	const charged = int64(10 << 30)
	const consumed = int64(1 << 30)
	profile := model.ResellerProfile{UserId: rep.Id, CreatedBy: owner.Id, AllowanceBytes: allowance, SpentBytes: charged}
	if err := db.Create(&profile).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerClient{Email: account.Email, InboundId: inbound.Id, UserId: rep.Id, ChargedBytes: charged, AllTimeBase: 0}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: account.Email, AllTime: consumed}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Checkpoint(); err != nil {
		t.Fatalf("checkpoint staging WAL before backup: %v", err)
	}
	if err := database.CloseDB(); err != nil {
		t.Fatalf("close staging panel database before backup: %v", err)
	}
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	opKey := "stage-g-cli-integration"
	baseArgs := []string{"--environment", "staging", "--db", dbPath, "--operation-key", opKey, "--actor-user-id", strconv.Itoa(owner.Id)}
	dryArgs := append([]string{"--mode", "dry-run"}, baseArgs...)
	dryOutput, err := captureStageGRun(t, dryArgs...)
	if err != nil {
		t.Fatalf("DryRun failed: %v; output=%s", err, dryOutput)
	}
	var dry struct {
		PlanSHA256 string `json:"planSha256"`
		Result struct {
			MigratedQuotas int `json:"migratedQuotas"`
			MigratedLots int `json:"migratedLots"`
			MigratedAllocations int `json:"migratedAllocations"`
			Skipped []json.RawMessage `json:"skipped"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(dryOutput), &dry); err != nil {
		t.Fatalf("decode DryRun output: %v; output=%s", err, dryOutput)
	}
	if dry.PlanSHA256 == "" || dry.Result.MigratedQuotas != 1 || dry.Result.MigratedLots != 1 || dry.Result.MigratedAllocations != 1 || len(dry.Result.Skipped) != 0 {
		t.Fatalf("unexpected DryRun plan: %+v", dry)
	}
	// DryRun must not mutate any quota or legacy source table.
	checkDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var quotaCount int64
	if err := checkDB.Model(&model.Quota{}).Count(&quotaCount).Error; err != nil || quotaCount != 0 {
		t.Fatalf("DryRun created %d quota rows, err=%v", quotaCount, err)
	}
	checkSQL, _ := checkDB.DB()
	_ = checkSQL.Close()

	writeArgs := []string{
		"--environment", "staging", "--db", dbPath, "--operation-key", opKey, "--actor-user-id", strconv.Itoa(owner.Id),
		"--confirm-db-path", dbPath, "--backup", backupPath, "--confirm", writeConfirmation,
	}
	// A group reassignment after DryRun must invalidate the approved plan.
	// Both group records existed before DryRun, so only group_inbounds changes.
	groupDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	groupSQL, err := groupDB.DB()
	if err != nil {
		t.Fatal(err)
	}
	initialFingerprint, err := sourceFingerprint(groupDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := groupDB.Model(&model.GroupInbound{}).Where("inbound_id = ?", inbound.Id).Update("group_id", changedGroupID).Error; err != nil {
		t.Fatal(err)
	}
	changedFingerprint, err := sourceFingerprint(groupDB)
	if err != nil {
		t.Fatal(err)
	}
	if changedFingerprint == initialFingerprint {
		t.Fatal("source fingerprint did not change after group_inbounds reassignment")
	}
	staleApplyArgs := append([]string{"--mode", "apply", "--plan-sha256", dry.PlanSHA256}, writeArgs...)
	if output, err := captureStageGRun(t, staleApplyArgs...); err == nil || !strings.Contains(err.Error(), "plan changed") {
		t.Fatalf("Apply must reject a group mapping changed after DryRun; err=%v output=%s", err, output)
	}
	if err := groupDB.Model(&model.GroupInbound{}).Where("inbound_id = ?", inbound.Id).Update("group_id", canonicalGroupID).Error; err != nil {
		t.Fatal(err)
	}
	restoredFingerprint, err := sourceFingerprint(groupDB)
	if err != nil {
		t.Fatal(err)
	}
	if restoredFingerprint != initialFingerprint {
		t.Fatal("restoring the original group_inbounds mapping did not restore the source fingerprint")
	}
	if err := groupSQL.Close(); err != nil {
		t.Fatal(err)
	}
	applyArgs := append([]string{"--mode", "apply", "--plan-sha256", dry.PlanSHA256}, writeArgs...)
	if output, err := captureStageGRun(t, applyArgs...); err != nil {
		t.Fatalf("Apply failed: %v; output=%s", err, output)
	}
	verify, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var quota model.Quota
	if err := verify.Where("owner_user_id = ? AND name = ?", rep.Id, "legacy-reseller-2").First(&quota).Error; err != nil {
		t.Fatalf("applied quota missing: %v", err)
	}
	if quota.GroupID != canonicalGroupID {
		t.Fatalf("Stage G quota GroupID=%d; want canonical group ID %d (never the inbound ID %d)", quota.GroupID, canonicalGroupID, inbound.Id)
	}
	var scope model.QuotaGroupScope
	if err := verify.Where("quota_id = ? AND group_id = ?", quota.Id, canonicalGroupID).First(&scope).Error; err != nil {
		t.Fatalf("canonical quota group scope missing: %v", err)
	}
	var lot model.QuotaCreditLot
	if err := verify.Where("quota_id = ?", quota.Id).First(&lot).Error; err != nil {
		t.Fatal(err)
	}
	if lot.GrantedBytes != allowance || lot.AvailableBytes != allowance-charged || lot.ConsumedBytes != consumed {
		t.Fatalf("migrated lot mismatch: %+v", lot)
	}
	var allocation model.QuotaAllocation
	if err := verify.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).First(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	if allocation.AssignedBytes != charged || allocation.ConsumedBytes != consumed || allocation.GroupID != canonicalGroupID {
		t.Fatalf("migrated allocation must use canonical group ID %d: %+v", canonicalGroupID, allocation)
	}
	var ledgerCount int64
	if err := verify.Model(&model.QuotaLedgerEntry{}).Where("quota_id = ?", quota.Id).Count(&ledgerCount).Error; err != nil || ledgerCount < 3 {
		t.Fatalf("expected grant, usage and allocation ledger evidence; count=%d err=%v", ledgerCount, err)
	}
	verifySQL, _ := verify.DB()
	_ = verifySQL.Close()

	rollbackArgs := append([]string{"--mode", "rollback"}, writeArgs...)
	if output, err := captureStageGRun(t, rollbackArgs...); err != nil {
		t.Fatalf("Rollback failed: %v; output=%s", err, output)
	}
	finalDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var rolledBackQuota model.Quota
	if err := finalDB.Where("id = ?", quota.Id).First(&rolledBackQuota).Error; err != nil {
		t.Fatalf("rollback must retain the quota as an audit record: %v", err)
	}
	if rolledBackQuota.State != model.QuotaStateClosed {
		t.Fatalf("rollback quota state = %q, want closed", rolledBackQuota.State)
	}
	var rolledBackLot model.QuotaCreditLot
	if err := finalDB.Where("id = ?", lot.Id).First(&rolledBackLot).Error; err != nil {
		t.Fatalf("rollback must retain the credit lot as an audit record: %v", err)
	}
	if rolledBackLot.State != model.QuotaLotRevoked || rolledBackLot.AvailableBytes != 0 || rolledBackLot.ReservedBytes != 0 || rolledBackLot.RevokedBytes != allowance-consumed {
		t.Fatalf("rollback lot state/balances mismatch: %+v", rolledBackLot)
	}
	var remainingAllocations int64
	if err := finalDB.Model(&model.QuotaAllocation{}).Where("quota_id = ?", quota.Id).Count(&remainingAllocations).Error; err != nil || remainingAllocations != 0 {
		t.Fatalf("rollback left %d active allocations, err=%v", remainingAllocations, err)
	}
	var ledgerCountAfterRollback int64
	if err := finalDB.Model(&model.QuotaLedgerEntry{}).Where("quota_id = ?", quota.Id).Count(&ledgerCountAfterRollback).Error; err != nil || ledgerCountAfterRollback < 5 {
		t.Fatalf("rollback should preserve original ledger entries and append reversals; count=%d err=%v", ledgerCountAfterRollback, err)
	}
	var operation model.QuotaOperation
	if err := finalDB.Where("operation_key = ?", opKey).First(&operation).Error; err != nil || operation.State != model.QuotaOperationFailed {
		t.Fatalf("rollback operation state = %q, err=%v; want failed", operation.State, err)
	}
	var preservedProfile model.ResellerProfile
	if err := finalDB.Where("user_id = ?", rep.Id).First(&preservedProfile).Error; err != nil {
		t.Fatalf("rollback removed legacy reseller profile: %v", err)
	}
	if preservedProfile.AllowanceBytes != allowance || preservedProfile.SpentBytes != charged {
		t.Fatalf("rollback changed legacy reseller balance: %+v", preservedProfile)
	}
	var preservedClient model.ResellerClient
	if err := finalDB.Where("email = ?", account.Email).First(&preservedClient).Error; err != nil {
		t.Fatalf("rollback removed legacy reseller client: %v", err)
	}
	if preservedClient.ChargedBytes != charged {
		t.Fatalf("rollback changed legacy client charge: %+v", preservedClient)
	}
	finalSQL, _ := finalDB.DB()
	_ = finalSQL.Close()
}


func TestStageGRunnerUpgradesV113Database(t *testing.T) {
	sourcePath := strings.TrimSpace(os.Getenv("VPNUI_STAGEG_V113_DB"))
	if sourcePath == "" {
		t.Skip("set VPNUI_STAGEG_V113_DB to a database initialized and seeded by the pinned v1.1.3 source")
	}
	root := filepath.Join(t.TempDir(), "staging-v113")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "vpn-ui-v113-upgraded.db")
	backupPath := filepath.Join(root, "vpn-ui-v113-before-stage-g.db")
	raw, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read v1.1.3 database fixture: %v", err)
	}
	if err := os.WriteFile(dbPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	// Open the database with the current release code. InitDB must upgrade the
	// actual v1.1.3 schema in place before Stage G can inspect legacy balances.
	if err := database.InitDB(dbPath); err != nil {
		t.Fatalf("upgrade v1.1.3 database with current schema migrations: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()
	if err := db.AutoMigrate(
		&model.Quota{},
		&model.QuotaGroupScope{},
		&model.QuotaCreditLot{},
		&model.QuotaAllocation{},
		&model.QuotaAllocationSource{},
		&model.QuotaOperation{},
		&model.QuotaLedgerEntry{},
	); err != nil {
		t.Fatalf("apply quota schema after v1.1.3 upgrade: %v", err)
	}
	requiredQuotaTables := []string{"quota", "quota_group_scopes", "quota_credit_lots", "quota_allocations", "quota_allocation_sources", "quota_operations", "quota_ledger_entries"}
	for _, table := range requiredQuotaTables {
		if !db.Migrator().HasTable(table) {
			var actualTables []string
			_ = db.Raw("SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name").Scan(&actualTables).Error
			stmt := &gorm.Statement{DB: db}
			_ = stmt.Parse(&model.Quota{})
			t.Fatalf("current GORM migration did not create required table %q; model Quota resolves to %q; actual tables=%v", table, stmt.Schema.Table, actualTables)
		}
	}

	var owner model.User
	if err := db.Where("is_super_admin = ? AND is_panel_owner = ?", true, true).First(&owner).Error; err != nil {
		t.Fatalf("v1.1.3 panel owner missing after upgrade: %v", err)
	}
	var reseller model.User
	if err := db.Where("username = ?", "v113-stage-reseller").First(&reseller).Error; err != nil {
		t.Fatalf("v1.1.3 reseller missing after upgrade: %v", err)
	}
	var inbound model.Inbound
	if err := db.Where("tag = ?", "v113-stage-inbound").First(&inbound).Error; err != nil {
		t.Fatalf("v1.1.3 inbound missing after upgrade: %v", err)
	}
	var account model.Account
	if err := db.Where("email = ?", "v113-stage-client@example.invalid").First(&account).Error; err != nil {
		t.Fatalf("v1.1.3 account missing after upgrade: %v", err)
	}
	var profile model.ResellerProfile
	if err := db.Where("user_id = ?", reseller.Id).First(&profile).Error; err != nil {
		t.Fatalf("v1.1.3 reseller profile missing after upgrade: %v", err)
	}
	var mapping model.GroupInbound
	if err := db.Where("inbound_id = ? AND group_id = ?", inbound.Id, 9001).First(&mapping).Error; err != nil {
		t.Fatalf("v1.1.3 canonical group mapping missing after upgrade: %v", err)
	}
	if profile.AllowanceBytes != 20<<30 || profile.SpentBytes != 10<<30 {
		t.Fatalf("current schema upgrade changed legacy reseller balance: %+v", profile)
	}
	if err := database.Checkpoint(); err != nil {
		t.Fatalf("checkpoint upgraded v1.1.3 database: %v", err)
	}
	if err := database.CloseDB(); err != nil {
		t.Fatalf("close upgraded v1.1.3 database before CLI: %v", err)
	}
	// Reopen independently to prove the schema is on disk, not only in a live
	// GORM connection or a pending WAL transaction.
	persistedDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("reopen upgraded v1.1.3 database: %v", err)
	}
	for _, table := range requiredQuotaTables {
		if !persistedDB.Migrator().HasTable(table) {
			t.Fatalf("upgraded v1.1.3 database lost required table %q after close", table)
		}
	}
	persistedSQL, _ := persistedDB.DB()
	_ = persistedSQL.Close()
	raw, err = os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	opKey := "stage-g-v113-upgrade-integration"
	baseArgs := []string{"--environment", "staging", "--db", dbPath, "--operation-key", opKey, "--actor-user-id", strconv.Itoa(owner.Id)}
	dryOutput, err := captureStageGRun(t, append([]string{"--mode", "dry-run"}, baseArgs...)...)
	if err != nil {
		t.Fatalf("v1.1.3 DryRun failed: %v; output=%s", err, dryOutput)
	}
	var dry struct {
		PlanSHA256 string `json:"planSha256"`
		Result struct {
			MigratedQuotas int `json:"migratedQuotas"`
			MigratedLots int `json:"migratedLots"`
			MigratedAllocations int `json:"migratedAllocations"`
			Skipped []json.RawMessage `json:"skipped"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(dryOutput), &dry); err != nil {
		t.Fatalf("decode v1.1.3 DryRun: %v; output=%s", err, dryOutput)
	}
	if dry.PlanSHA256 == "" || dry.Result.MigratedQuotas != 1 || dry.Result.MigratedLots != 1 || dry.Result.MigratedAllocations != 1 || len(dry.Result.Skipped) != 0 {
		t.Fatalf("unexpected v1.1.3 DryRun plan: %+v", dry)
	}
	writeArgs := []string{
		"--environment", "staging", "--db", dbPath, "--operation-key", opKey, "--actor-user-id", strconv.Itoa(owner.Id),
		"--confirm-db-path", dbPath, "--backup", backupPath, "--confirm", writeConfirmation,
	}
	if output, err := captureStageGRun(t, append([]string{"--mode", "apply", "--plan-sha256", dry.PlanSHA256}, writeArgs...)...); err != nil {
		t.Fatalf("v1.1.3 Apply failed: %v; output=%s", err, output)
	}

	verify, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var quota model.Quota
	quotaName := "legacy-reseller-" + strconv.Itoa(reseller.Id)
	if err := verify.Where("owner_user_id = ? AND name = ?", reseller.Id, quotaName).First(&quota).Error; err != nil {
		t.Fatalf("v1.1.3 migrated quota %q missing: %v", quotaName, err)
	}
	if quota.GroupID != 9001 {
		t.Fatalf("v1.1.3 migrated quota GroupID=%d, want canonical group 9001 (inbound=%d)", quota.GroupID, inbound.Id)
	}
	var scope model.QuotaGroupScope
	if err := verify.Where("quota_id = ? AND group_id = ?", quota.Id, 9001).First(&scope).Error; err != nil {
		t.Fatalf("v1.1.3 canonical quota scope missing: %v", err)
	}
	var allocation model.QuotaAllocation
	if err := verify.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).First(&allocation).Error; err != nil {
		t.Fatalf("v1.1.3 migrated allocation missing: %v", err)
	}
	if allocation.GroupID != 9001 {
		t.Fatalf("v1.1.3 allocation GroupID=%d, want canonical group 9001", allocation.GroupID)
	}
	verifySQL, _ := verify.DB()
	_ = verifySQL.Close()

	if output, err := captureStageGRun(t, append([]string{"--mode", "rollback"}, writeArgs...)...); err != nil {
		t.Fatalf("v1.1.3 Rollback failed: %v; output=%s", err, output)
	}
	finalDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var rolledBack model.Quota
	if err := finalDB.First(&rolledBack, quota.Id).Error; err != nil || rolledBack.State != model.QuotaStateClosed {
		t.Fatalf("v1.1.3 rollback quota state=%q err=%v; want closed", rolledBack.State, err)
	}
	var rolledBackLot model.QuotaCreditLot
	if err := finalDB.Where("quota_id = ?", quota.Id).First(&rolledBackLot).Error; err != nil {
		t.Fatal(err)
	}
	if rolledBackLot.State != model.QuotaLotRevoked || rolledBackLot.AvailableBytes != 0 || rolledBackLot.ReservedBytes != 0 {
		t.Fatalf("v1.1.3 rollback lot mismatch: %+v", rolledBackLot)
	}
	var remaining int64
	if err := finalDB.Model(&model.QuotaAllocation{}).Where("quota_id = ?", quota.Id).Count(&remaining).Error; err != nil || remaining != 0 {
		t.Fatalf("v1.1.3 rollback left %d allocations, err=%v", remaining, err)
	}
	var preserved model.ResellerProfile
	if err := finalDB.Where("user_id = ?", reseller.Id).First(&preserved).Error; err != nil {
		t.Fatalf("v1.1.3 rollback removed legacy reseller profile: %v", err)
	}
	if preserved.AllowanceBytes != 20<<30 || preserved.SpentBytes != 10<<30 {
		t.Fatalf("v1.1.3 rollback changed legacy balance: %+v", preserved)
	}
	var preservedClient model.ResellerClient
	if err := finalDB.Where("email = ?", account.Email).First(&preservedClient).Error; err != nil {
		t.Fatalf("v1.1.3 rollback removed legacy reseller client: %v", err)
	}
	if preservedClient.ChargedBytes != 10<<30 {
		t.Fatalf("v1.1.3 rollback changed legacy client charge: %+v", preservedClient)
	}
	var preservedTraffic xray.ClientTraffic
	if err := finalDB.Where("email = ?", account.Email).First(&preservedTraffic).Error; err != nil {
		t.Fatalf("v1.1.3 rollback removed legacy client traffic: %v", err)
	}
	if preservedTraffic.AllTime != 1<<30 {
		t.Fatalf("v1.1.3 rollback changed legacy traffic: %+v", preservedTraffic)
	}
	finalSQL, _ := finalDB.DB()
	_ = finalSQL.Close()
}
