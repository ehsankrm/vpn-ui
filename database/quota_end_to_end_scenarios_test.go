package database

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openQuotaScenarioDB(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "quota_e2e_scenarios.db")
	db, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=10000"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(
		&model.User{},
		&model.ResellerProfile{},
		&model.Quota{},
		&model.QuotaGroupScope{},
		&model.QuotaCreditLot{},
		&model.QuotaAllocation{},
		&model.QuotaAllocationSource{},
		&model.QuotaOperation{},
		&model.QuotaLedgerEntry{},
		&model.CollectorSource{},
		&model.CollectorGeneration{},
		&model.CollectorBatch{},
		&model.CollectorJournal{},
		&model.CollectorCheckpoint{},
		&model.QuotaPendingUsage{},
		&model.CollectorReconciliation{},
		&model.CollectorReconciliationDecision{},
		&model.TelegramManager{},
		&model.QuotaRenewalNotice{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db, dbPath
}

func TestQuotaEndToEndFinancialAndRecoveryScenarios(t *testing.T) {
	db, dbPath := openQuotaScenarioDB(t)
	now := time.Now().Unix()

	// Seed Main Admin + 2 Resellers.
	admin := model.User{Id: 1, Username: "mainadmin", IsSuperAdmin: true, IsPanelOwner: true}
	resellerA := model.User{Id: 2, Username: "reseller-a", IsReseller: true}
	resellerB := model.User{Id: 3, Username: "reseller-b", IsReseller: true}
	for _, u := range []model.User{admin, resellerA, resellerB} {
		if err := db.Create(&u).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.ResellerProfile{UserId: resellerA.Id}).Error; err != nil {
		t.Fatal(err)
	}

	// Scenario 1: Create quotas & transfer credit from Admin to Reseller A.
	qAdmin := model.Quota{
		Id: 10, OwnerUserID: admin.Id, Name: "Admin Master Pool", GroupID: 1,
		MaxClients: 100, DailyLimitBytes: 10000, MonthlyLimitBytes: 100000, YearlyLimitBytes: 1000000,
		SpeedLimitUpBytesPerSecond: 1024, SpeedLimitDownBytesPerSecond: 2048,
		State: model.QuotaStateActive, CreatedBy: admin.Id, CreatedAt: now, UpdatedAt: now,
	}
	qAdmin2 := model.Quota{
		Id: 11, OwnerUserID: admin.Id, Name: "Admin Master Pool G2", GroupID: 2,
		MaxClients: 100, State: model.QuotaStateActive, CreatedBy: admin.Id, CreatedAt: now, UpdatedAt: now,
	}
	qResA1 := model.Quota{
		Id: 20, OwnerUserID: resellerA.Id, Name: "Reseller A Group1", GroupID: 1,
		MaxClients: 10, DailyLimitBytes: 5000, MonthlyLimitBytes: 50000, YearlyLimitBytes: 500000,
		SpeedLimitUpBytesPerSecond: 512, SpeedLimitDownBytesPerSecond: 1024,
		State: model.QuotaStateActive, CreatedBy: admin.Id, CreatedAt: now, UpdatedAt: now,
	}
	qResA2 := model.Quota{
		Id: 21, OwnerUserID: resellerA.Id, Name: "Reseller A Group2", GroupID: 2,
		MaxClients: 10, State: model.QuotaStateActive, CreatedBy: admin.Id, CreatedAt: now, UpdatedAt: now,
	}
	for _, q := range []model.Quota{qAdmin, qAdmin2, qResA1, qResA2} {
		if err := db.Create(&q).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, sc := range []model.QuotaGroupScope{
		{QuotaID: qAdmin.Id, GroupID: 1, CreatedAt: now},
		{QuotaID: qAdmin.Id, GroupID: 3, CreatedAt: now},
		{QuotaID: qResA1.Id, GroupID: 1, CreatedAt: now},
		{QuotaID: qResA1.Id, GroupID: 3, CreatedAt: now},
		{QuotaID: qAdmin2.Id, GroupID: 2, CreatedAt: now},
		{QuotaID: qResA2.Id, GroupID: 2, CreatedAt: now},
	} {
		if err := db.Create(&sc).Error; err != nil {
			t.Fatal(err)
		}
	}

	adminLot := model.QuotaCreditLot{
		Id: 100, LotKey: "lot-admin-1", QuotaID: qAdmin.Id, OwnerUserID: admin.Id, GrantedByUserID: admin.Id,
		GrantedBytes: 10000, AvailableBytes: 10000, ExpiresAt: now + 86400, State: model.QuotaLotAvailable, CreatedAt: now,
	}
	adminLot2 := model.QuotaCreditLot{
		Id: 101, LotKey: "lot-admin-2", QuotaID: qAdmin2.Id, OwnerUserID: admin.Id, GrantedByUserID: admin.Id,
		GrantedBytes: 5000, AvailableBytes: 5000, ExpiresAt: now + 86400, State: model.QuotaLotAvailable, CreatedAt: now,
	}
	for _, l := range []model.QuotaCreditLot{adminLot, adminLot2} {
		if err := db.Create(&l).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, le := range []model.QuotaLedgerEntry{
		{IdempotencyKey: "grant-admin-1", OwnerUserID: admin.Id, QuotaID: qAdmin.Id, CreditLotID: adminLot.Id, EntryType: "lot_grant", DeltaBytes: 10000, CreatedAt: now},
		{IdempotencyKey: "grant-admin-2", OwnerUserID: admin.Id, QuotaID: qAdmin2.Id, CreditLotID: adminLot2.Id, EntryType: "lot_grant", DeltaBytes: 5000, CreatedAt: now},
	} {
		if err := db.Create(&le).Error; err != nil {
			t.Fatal(err)
		}
	}

	res1, err := TransferQuotaCredit(db, QuotaCreditTransferRequest{
		OperationKey: "xfer-admin-to-resa-1", ActorUserID: admin.Id,
		SourceQuotaID: qAdmin.Id, DestinationQuotaID: qResA1.Id, SourceCreditLotID: adminLot.Id,
		AmountBytes: 4000, CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("TransferQuotaCredit to qResA1: %v", err)
	}
	if _, err := TransferQuotaCredit(db, QuotaCreditTransferRequest{
		OperationKey: "xfer-admin-to-resa-2", ActorUserID: admin.Id,
		SourceQuotaID: qAdmin2.Id, DestinationQuotaID: qResA2.Id, SourceCreditLotID: adminLot2.Id,
		AmountBytes: 2000, CreatedAt: now,
	}); err != nil {
		t.Fatalf("TransferQuotaCredit to qResA2: %v", err)
	}

	// Scenario 2: Assign multiple quotas to one client (alloc1 on qResA1, alloc2 on qResA2).
	// Allocate 1500 from Reseller A Group1 lot (4000 -> 2500 available) to client 501.
	if err := db.Model(&model.QuotaCreditLot{}).Where("id = ?", res1.DestinationLotID).
		Update("available_bytes", gorm.Expr("available_bytes - ?", 1500)).Error; err != nil {
		t.Fatal(err)
	}
	alloc1 := model.QuotaAllocation{
		Id: 201, QuotaID: qResA1.Id, AccountID: 501, AccountEmail: "client501@example.test", GroupID: 1,
		AssignedBytes: 1500, Priority: 1, State: model.QuotaAllocationActive,
		AutoRenewEnabled: true, AutoRenewLimit: 5, AutoRenewCount: 1, ExpiresAt: now + 3600, CreatedAt: now, UpdatedAt: now,
	}
	alloc2 := model.QuotaAllocation{
		Id: 202, QuotaID: qResA2.Id, AccountID: 501, AccountEmail: "client501@example.test", GroupID: 2,
		AssignedBytes: 800, Priority: 2, State: model.QuotaAllocationActive,
		ExpiresAt: now + 3600, CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Model(&model.QuotaCreditLot{}).Where("quota_id = ?", qResA2.Id).
		Update("available_bytes", gorm.Expr("available_bytes - ?", 800)).Error; err != nil {
		t.Fatal(err)
	}
	for _, a := range []model.QuotaAllocation{alloc1, alloc2} {
		if err := db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.QuotaLedgerEntry{
			IdempotencyKey: fmt.Sprintf("alloc-assign-%d", a.Id), OwnerUserID: resellerA.Id,
			QuotaID: a.QuotaID, AllocationID: a.Id, AccountID: a.AccountID,
			EntryType: "allocation_assign", DeltaBytes: 0, MetadataJSON: fmt.Sprintf(`{"assignedBytes":%d}`, a.AssignedBytes),
			CreatedAt: now,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	// Scenario 3 & 10: Concurrent consumption across different groups & multiple collectors.
	src1 := model.CollectorSource{Id: 301, SourceKey: "src-g1", SourceType: "nftables", State: model.CollectorSourceActive}
	src2 := model.CollectorSource{Id: 302, SourceKey: "src-g2", SourceType: "nftables", State: model.CollectorSourceActive}
	gen1 := model.CollectorGeneration{Id: 401, SourceID: src1.Id, GenerationKey: "gen-g1", State: model.CollectorGenerationOpen}
	gen2 := model.CollectorGeneration{Id: 402, SourceID: src2.Id, GenerationKey: "gen-g2", State: model.CollectorGenerationOpen}
	for _, m := range []any{&src1, &src2, &gen1, &gen2} {
		if err := db.Create(m).Error; err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- CommitQuotaBatch(db, QuotaBatchCommit{
			Batch: model.CollectorBatch{
				SourceID: src1.Id, GenerationID: gen1.Id, StreamKey: "s1", FirstSequence: 1, LastSequence: 1, EventCount: 1,
				BatchKey: "batch-g1-1",
			},
			Checkpoint: model.CollectorCheckpoint{SourceID: src1.Id, GenerationID: gen1.Id, StreamKey: "s1", LastSequence: 1, SnapshotJSON: `{"up":500}`},
			Events: []QuotaBatchEvent{{
				Journal: model.CollectorJournal{
					SourceID: src1.Id, GenerationID: gen1.Id, EventKey: "evt-g1-1", StreamKey: "s1", Sequence: 1,
					ClientIdentity: "client501@example.test", GroupID: 1, Direction: "up", Bytes: 500, PayloadHash: "hash-g1-1", ObservedAt: now,
				},
				Ledger: model.QuotaLedgerEntry{
					IdempotencyKey: "debit-g1-1", OwnerUserID: resellerA.Id, QuotaID: qResA1.Id,
					AllocationID: alloc1.Id, AccountID: 501, EntryType: "usage_debit", DeltaBytes: -500, CreatedAt: now,
				},
			}},
		})
	}()
	go func() {
		defer wg.Done()
		errs <- CommitQuotaBatch(db, QuotaBatchCommit{
			Batch: model.CollectorBatch{
				SourceID: src2.Id, GenerationID: gen2.Id, StreamKey: "s2", FirstSequence: 1, LastSequence: 1, EventCount: 1,
				BatchKey: "batch-g2-1",
			},
			Checkpoint: model.CollectorCheckpoint{SourceID: src2.Id, GenerationID: gen2.Id, StreamKey: "s2", LastSequence: 1, SnapshotJSON: `{"down":300}`},
			Events: []QuotaBatchEvent{{
				Journal: model.CollectorJournal{
					SourceID: src2.Id, GenerationID: gen2.Id, EventKey: "evt-g2-1", StreamKey: "s2", Sequence: 1,
					ClientIdentity: "client501@example.test", GroupID: 2, Direction: "down", Bytes: 300, PayloadHash: "hash-g2-1", ObservedAt: now,
				},
				Ledger: model.QuotaLedgerEntry{
					IdempotencyKey: "debit-g2-1", OwnerUserID: resellerA.Id, QuotaID: qResA2.Id,
					AllocationID: alloc2.Id, AccountID: 501, EntryType: "usage_debit", DeltaBytes: -300, CreatedAt: now,
				},
			}},
		})
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent CommitQuotaBatch failed: %v", err)
		}
	}

	// Scenario 7, 8, 9: Abrupt crash replay / Reconnect idempotency (same BatchKey must NOT double count).
	if err := CommitQuotaBatch(db, QuotaBatchCommit{
		Batch: model.CollectorBatch{
			SourceID: src1.Id, GenerationID: gen1.Id, StreamKey: "s1", FirstSequence: 1, LastSequence: 1, EventCount: 1,
			BatchKey: "batch-g1-1",
		},
		Checkpoint: model.CollectorCheckpoint{SourceID: src1.Id, GenerationID: gen1.Id, StreamKey: "s1", LastSequence: 1, SnapshotJSON: `{"up":500}`},
		Events: []QuotaBatchEvent{{
			Journal: model.CollectorJournal{
				SourceID: src1.Id, GenerationID: gen1.Id, EventKey: "evt-g1-1", StreamKey: "s1", Sequence: 1,
				ClientIdentity: "client501@example.test", GroupID: 1, Direction: "up", Bytes: 500, PayloadHash: "hash-g1-1", ObservedAt: now,
			},
			Ledger: model.QuotaLedgerEntry{
				IdempotencyKey: "debit-g1-1", OwnerUserID: resellerA.Id, QuotaID: qResA1.Id,
				AllocationID: alloc1.Id, AccountID: 501, EntryType: "usage_debit", DeltaBytes: -500, CreatedAt: now,
			},
		}},
	}); err != nil {
		t.Fatalf("idempotent replay failed: %v", err)
	}

	// Scenario 4: Reduce allocation 1 by 400 bytes (1500 -> 1100; remaining 1000 -> 600; 400 returned to lot).
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", alloc1.Id).
			Update("assigned_bytes", gorm.Expr("assigned_bytes - ?", 400)).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.QuotaCreditLot{}).Where("id = ?", res1.DestinationLotID).
			Update("available_bytes", gorm.Expr("available_bytes + ?", 400)).Error; err != nil {
			return err
		}
		return tx.Create(&model.QuotaLedgerEntry{
			IdempotencyKey: "reduce-alloc1", OwnerUserID: resellerA.Id, QuotaID: qResA1.Id,
			AllocationID: alloc1.Id, AccountID: 501, EntryType: "allocation_reduce", DeltaBytes: 0,
			MetadataJSON: `{"reducedBytes":400}`, CreatedAt: now,
		}).Error
	}); err != nil {
		t.Fatal(err)
	}

	// Scenario 5: Release/delete allocation 2 and return unused 500 bytes (800 - 300 consumed) to lot.
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", alloc2.Id).
			Updates(map[string]any{"state": model.QuotaAllocationReleased, "assigned_bytes": 300}).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.QuotaCreditLot{}).Where("quota_id = ?", qResA2.Id).
			Update("available_bytes", gorm.Expr("available_bytes + ?", 500)).Error; err != nil {
			return err
		}
		return tx.Create(&model.QuotaLedgerEntry{
			IdempotencyKey: "release-alloc2", OwnerUserID: resellerA.Id, QuotaID: qResA2.Id,
			AllocationID: alloc2.Id, AccountID: 501, EntryType: "allocation_release_delete", DeltaBytes: 0,
			MetadataJSON: `{"returnedBytes":500}`, CreatedAt: now,
		}).Error
	}); err != nil {
		t.Fatal(err)
	}

	// Scenario 6: Renew period (RenewQuotaCredit) preserving prior ledger accounting.
	if _, err := RenewQuotaCredit(db, QuotaCreditTransferRequest{
		OperationKey: "renew-admin-to-resa-1", ActorUserID: admin.Id,
		SourceQuotaID: qAdmin.Id, DestinationQuotaID: qResA1.Id, SourceCreditLotID: adminLot.Id,
		AmountBytes: 1000, CreatedAt: now,
	}); err != nil {
		t.Fatalf("RenewQuotaCredit failed: %v", err)
	}

	// Scenario 11: Reopen DB (simulating restart / restore) and verify AutoMigrate idempotency.
	dbReopened, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=5000"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := dbReopened.DB(); err == nil {
		defer sqlDB.Close()
	}
	if err := dbReopened.AutoMigrate(&model.Quota{}, &model.QuotaCreditLot{}, &model.QuotaAllocation{}, &model.QuotaAllocationSource{}, &model.QuotaLedgerEntry{}); err != nil {
		t.Fatalf("re-automigrate after restore/restart failed: %v", err)
	}

	// Scenario 12: Reconcile Ledger, Database, Checkpoint, and Financial Quota Dashboard.
	dash, err := GetQuotaDashboard(dbReopened, &admin, 0, true, 50)
	if err != nil {
		t.Fatalf("GetQuotaDashboard failed: %v", err)
	}
	if len(dash.Quotas) != 4 || len(dash.Owners) != 2 {
		t.Fatalf("expected 4 quotas and 2 owners, got quotas=%d owners=%d", len(dash.Quotas), len(dash.Owners))
	}
	for _, row := range dash.Quotas {
		if !row.AccountingBalanced || row.InvariantDeltaBytes != 0 {
			t.Fatalf("accounting invariant broken for quota %d (%s): total=%d unalloc=%d clientRem=%d reserved=%d delta=%d",
				row.QuotaID, row.Name, row.TotalBalanceBytes, row.UnallocatedBalanceBytes, row.ClientRealRemainingBytes, row.ReservedBytes, row.InvariantDeltaBytes)
		}
	}

	// Verify exact balances for Reseller A Group1 (Quota 20):
	// Received 4000 (transfer) + 1000 (renew) = 5000; consumed = 500; totalBalance = 4500.
	// Client 501 assigned = 1100, consumed = 500 -> clientRemaining = 600.
	// Unallocated lot available = 4000 - 1500 + 400 + 1000 = 3900.
	// 3900 + 600 == 4500!
	var q20 QuotaDashboardRow
	for _, r := range dash.Quotas {
		if r.QuotaID == qResA1.Id {
			q20 = r
			break
		}
	}
	if q20.TotalBalanceBytes != 4500 || q20.UnallocatedBalanceBytes != 3900 || q20.ClientRealRemainingBytes != 600 || q20.ConsumedBytes != 500 {
		t.Fatalf("unexpected Quota 20 financial state: %+v", q20)
	}
	if len(q20.AllowedGroupIDs) != 2 || q20.AllowedGroupIDs[0] != 1 || q20.AllowedGroupIDs[1] != 3 {
		t.Fatalf("unexpected Quota 20 allowedGroupIds: %v", q20.AllowedGroupIDs)
	}
	if !q20.AutoRenewEnabled || q20.AutoRenewCount != 1 || q20.AutoRenewLimit != 5 {
		t.Fatalf("unexpected Quota 20 auto-renew state: %+v", q20)
	}

	// Verify Reseller A cannot see Admin's quotas.
	resDash, err := GetQuotaDashboard(dbReopened, &resellerA, 0, true, 20)
	if err != nil {
		t.Fatalf("reseller GetQuotaDashboard failed: %v", err)
	}
	if len(resDash.Quotas) != 2 || len(resDash.Owners) != 0 {
		t.Fatalf("expected 2 reseller quotas and no owners summary, got quotas=%d owners=%d", len(resDash.Quotas), len(resDash.Owners))
	}
	if _, err := GetQuotaDashboard(dbReopened, &resellerA, admin.Id, false, 10); !errors.Is(err, ErrQuotaDashboardAccessDenied) {
		t.Fatalf("expected ErrQuotaDashboardAccessDenied for cross-owner query, got %v", err)
	}
}


func TestGetQuotaDetailsPropagatesAllocationQueryErrors(t *testing.T) {
	db, _ := openQuotaScenarioDB(t)
	now := time.Now().Unix()
	owner := model.User{Id: 9001, Username: "details-owner", IsSuperAdmin: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{Id: 9002, OwnerUserID: owner.Id, Name: "details", State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}

	queryCount := 0
	injectedErr := errors.New("injected allocation query failure")
	if err := db.Callback().Query().Before("gorm:query").Register("test:fail_second_quota_allocation_query", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "quota_allocations" {
			queryCount++
			if queryCount == 2 {
				tx.AddError(injectedErr)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}

	_, err := GetQuotaDetails(db, &owner, quota.Id)
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected allocation query failure to propagate, got %v", err)
	}
}
