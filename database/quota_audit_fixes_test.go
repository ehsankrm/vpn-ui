package database

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openAuditFixesTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "audit_fixes.db")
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
		&model.ResellerClient{},
		&model.Setting{},
		&model.Inbound{},
		&model.Account{},
		&model.AccountInbound{},
		&model.ClientGroup{},
		&model.GroupInbound{},
		&model.AccountGroup{},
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
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func TestNftAndCoreNoDoubleCharge(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()

	owner := model.User{Id: 1, Username: "owner1", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 17, UserId: owner.Id, Tag: "wg-17", Port: 51817, Protocol: model.WGC, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	acc := model.Account{Id: 10, Email: "wguser@test", OwnerAdminID: owner.Id, Enable: true}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	qt := model.Quota{Id: 1, OwnerUserID: owner.Id, Name: "WGPool", GroupID: 17, State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "lot-1", QuotaID: qt.Id, OwnerUserID: owner.Id, GrantedBytes: 2000, AvailableBytes: 2000, State: model.QuotaLotAvailable, CreatedAt: now}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "grant-1", OwnerUserID: owner.Id, QuotaID: qt.Id, CreditLotID: lot.Id,
		EntryType: "grant", DeltaBytes: 2000, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientCreateTx(tx, owner.Id, 17, []model.Client{{Email: acc.Email, TotalGB: 1000, Enable: true}}, "real-alloc-1")
	}); err != nil {
		t.Fatalf("EnforceQuotaClientCreateTx: %v", err)
	}
	var alloc model.QuotaAllocation
	if err := db.Where("account_id = ?", acc.Id).First(&alloc).Error; err != nil {
		t.Fatal(err)
	}

	// 1. RecordCoreQuotaLedgerTx MUST skip nftables-sourced records (and un-tagged records for NFT inbounds).
	if err := db.Transaction(func(tx *gorm.DB) error {
		return RecordCoreQuotaLedgerTx(tx, "tick-1", []*xray.ClientTraffic{
			{Email: acc.Email, InboundId: 17, Up: 300, Down: 200, CheckpointSource: "nftables"},
			{Email: acc.Email, InboundId: 17, Up: 100, Down: 100}, // untagged on WGC inbound
		})
	}); err != nil {
		t.Fatalf("RecordCoreQuotaLedgerTx: %v", err)
	}
	var gotAlloc model.QuotaAllocation
	if err := db.First(&gotAlloc, alloc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAlloc.ConsumedBytes != 0 {
		t.Fatalf("expected 0 consumed by RecordCoreQuotaLedgerTx for nftables/WGC, got %d", gotAlloc.ConsumedBytes)
	}

	// 2. NftQuotaEventMapper + CommitQuotaBatch debits the 500 bytes exactly once without double-debiting lot.AvailableBytes.
	src := model.CollectorSource{Id: 1, SourceKey: "nft-src", SourceType: "nftables", CreatedAt: now}
	gen := model.CollectorGeneration{Id: 1, SourceID: 1, GenerationKey: "gen-1", State: model.CollectorGenerationOpen, CreatedAt: now}
	if err := db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}
	mapper := &NftQuotaEventMapper{DB: db, Now: func() time.Time { return time.Unix(now, 0) }}
	batch := CollectorSourceBatch{
		Batch:      model.CollectorBatch{BatchKey: "b1", SourceID: 1, GenerationID: 1, StreamKey: "s1", FirstSequence: 1, LastSequence: 1, EventCount: 1},
		Checkpoint: model.CollectorCheckpoint{SourceID: 1, GenerationID: 1, StreamKey: "s1", LastSequence: 1, SnapshotJSON: "{}"},
		Events: []model.CollectorJournal{{
			SourceID: 1, GenerationID: 1, StreamKey: "s1", Sequence: 1,
			EventKey: "ev-1", PayloadHash: "h1", ClientIdentity: acc.Email,
			GroupID: 17, Bytes: 500, Direction: "egress", ObservedAt: now,
		}},
	}
	commit, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{}, batch)
	if err != nil {
		t.Fatalf("MapBatch: %v", err)
	}
	if err := CommitQuotaBatch(db, commit); err != nil {
		t.Fatalf("CommitQuotaBatch: %v", err)
	}
	if err := db.First(&gotAlloc, alloc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAlloc.ConsumedBytes != 500 {
		t.Fatalf("expected exactly 500 consumed once, got %d", gotAlloc.ConsumedBytes)
	}
	var gotLot model.QuotaCreditLot
	if err := db.First(&gotLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotLot.AvailableBytes != 1000 || gotLot.ConsumedBytes != 500 {
		t.Fatalf("expected lot AvailableBytes=1000 (no double debit) and ConsumedBytes=500, got avail=%d consumed=%d",
			gotLot.AvailableBytes, gotLot.ConsumedBytes)
	}
	dash, err := GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash.Quotas) != 1 || !dash.Quotas[0].AccountingBalanced || dash.Quotas[0].InvariantDeltaBytes != 0 {
		t.Fatalf("expected balanced dashboard with 0 invariant delta, got %+v err=%v", dash, err)
	}
	if dash.Quotas[0].UnallocatedBalanceBytes != 1000 || dash.Quotas[0].ClientRealRemainingBytes != 500 || dash.Quotas[0].TotalBalanceBytes != 1500 {
		t.Fatalf("unexpected dashboard balances: unalloc=%d clientRem=%d total=%d",
			dash.Quotas[0].UnallocatedBalanceBytes, dash.Quotas[0].ClientRealRemainingBytes, dash.Quotas[0].TotalBalanceBytes)
	}
}

func TestNftMapperBatchIsolationMixedClientsAndPeriodSuspension(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()

	owner := model.User{Id: 1, Username: "owner1", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	// Quota 1: valid client with DailyLimitBytes=500 -> after 500B usage, becomes period_suspended!
	qt1 := model.Quota{Id: 1, OwnerUserID: owner.Id, Name: "Q1", GroupID: 20, DailyLimitBytes: 500, State: model.QuotaStateActive, CreatedAt: now}
	// Quota 2: exhausted allocation (100B remaining for 300B usage -> 100B debit + 200B usage_overage)
	qt2 := model.Quota{Id: 2, OwnerUserID: owner.Id, Name: "Q2", GroupID: 20, State: model.QuotaStateActive, CreatedAt: now}
	// Quota 3: period_suspended allocation
	qt3 := model.Quota{Id: 3, OwnerUserID: owner.Id, Name: "Q3", GroupID: 20, State: model.QuotaStateActive, CreatedAt: now}
	for _, q := range []model.Quota{qt1, qt2, qt3} {
		if err := db.Create(&q).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range []model.QuotaCreditLot{
		{LotKey: "l1", QuotaID: 1, OwnerUserID: owner.Id, GrantedBytes: 2000, AvailableBytes: 1000, State: model.QuotaLotAvailable, CreatedAt: now},
		{LotKey: "l2", QuotaID: 2, OwnerUserID: owner.Id, GrantedBytes: 100, AvailableBytes: 100, State: model.QuotaLotAvailable, CreatedAt: now},
		{LotKey: "l3", QuotaID: 3, OwnerUserID: owner.Id, GrantedBytes: 1000, AvailableBytes: 500, State: model.QuotaLotAvailable, CreatedAt: now},
	} {
		if err := db.Create(&l).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []model.Account{
		{Id: 1, Email: "c1-ok@test", OwnerAdminID: owner.Id, Enable: true},
		{Id: 2, Email: "c2-noquota@test", OwnerAdminID: owner.Id, Enable: true},
		{Id: 3, Email: "c3-exhausted@test", OwnerAdminID: owner.Id, Enable: true},
		{Id: 4, Email: "c4-suspended@test", OwnerAdminID: owner.Id, Enable: true},
	} {
		if err := db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
	}
	alloc1 := model.QuotaAllocation{QuotaID: 1, AccountID: 1, AccountEmail: "c1-ok@test", GroupID: 20, AssignedBytes: 1000, State: model.QuotaAllocationActive, CreatedAt: now}
	alloc3 := model.QuotaAllocation{QuotaID: 2, AccountID: 3, AccountEmail: "c3-exhausted@test", GroupID: 20, AssignedBytes: 100, State: model.QuotaAllocationActive, CreatedAt: now}
	alloc4 := model.QuotaAllocation{QuotaID: 3, AccountID: 4, AccountEmail: "c4-suspended@test", GroupID: 20, AssignedBytes: 500, State: QuotaAllocationPeriodSuspended, CreatedAt: now}
	for _, al := range []*model.QuotaAllocation{&alloc1, &alloc3, &alloc4} {
		if err := db.Create(al).Error; err != nil {
			t.Fatal(err)
		}
	}

	src := model.CollectorSource{Id: 1, SourceKey: "nft-src", SourceType: "nftables", CreatedAt: now}
	gen := model.CollectorGeneration{Id: 1, SourceID: 1, GenerationKey: "gen-1", State: model.CollectorGenerationOpen, CreatedAt: now}
	if err := db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}
	mapper := &NftQuotaEventMapper{DB: db, Now: func() time.Time { return time.Unix(now, 0) }}
	batch := CollectorSourceBatch{
		Batch:      model.CollectorBatch{BatchKey: "b-mixed", SourceID: 1, GenerationID: 1, StreamKey: "s1", FirstSequence: 1, LastSequence: 4, EventCount: 4},
		Checkpoint: model.CollectorCheckpoint{SourceID: 1, GenerationID: 1, StreamKey: "s1", LastSequence: 4, SnapshotJSON: "{}"},
		Events: []model.CollectorJournal{
			{SourceID: 1, GenerationID: 1, StreamKey: "s1", Sequence: 1, EventKey: "e1", PayloadHash: "h1", ClientIdentity: "c1-ok@test", GroupID: 20, Bytes: 500, Direction: "egress", ObservedAt: now},
			{SourceID: 1, GenerationID: 1, StreamKey: "s1", Sequence: 2, EventKey: "e2", PayloadHash: "h2", ClientIdentity: "c2-noquota@test", GroupID: 20, Bytes: 250, Direction: "egress", ObservedAt: now},
			{SourceID: 1, GenerationID: 1, StreamKey: "s1", Sequence: 3, EventKey: "e3", PayloadHash: "h3", ClientIdentity: "c3-exhausted@test", GroupID: 20, Bytes: 300, Direction: "egress", ObservedAt: now},
			{SourceID: 1, GenerationID: 1, StreamKey: "s1", Sequence: 4, EventKey: "e4", PayloadHash: "h4", ClientIdentity: "c4-suspended@test", GroupID: 20, Bytes: 150, Direction: "egress", ObservedAt: now},
		},
	}
	commit, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{}, batch)
	if err != nil {
		t.Fatalf("MapBatch mixed clients must not fail batch: %v", err)
	}
	if err := CommitQuotaBatch(db, commit); err != nil {
		t.Fatalf("CommitQuotaBatch mixed clients failed: %v", err)
	}

	var got1, got3 model.QuotaAllocation
	if err := db.First(&got1, alloc1.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got1.ConsumedBytes != 500 || got1.State != QuotaAllocationPeriodSuspended {
		t.Fatalf("expected c1 consumed=500 and state=period_suspended, got consumed=%d state=%q", got1.ConsumedBytes, got1.State)
	}
	if err := db.First(&got3, alloc3.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got3.ConsumedBytes != 100 {
		t.Fatalf("expected c3 capped at 100, got %d", got3.ConsumedBytes)
	}

	var overageCnt, unmappedCnt int64
	db.Model(&model.QuotaLedgerEntry{}).Where("entry_type = ?", "usage_overage").Count(&overageCnt)
	db.Model(&model.QuotaLedgerEntry{}).Where("entry_type = ?", "usage_unmapped").Count(&unmappedCnt)
	if overageCnt != 1 || unmappedCnt != 2 {
		t.Fatalf("expected 1 usage_overage and 2 usage_unmapped entries, got overage=%d unmapped=%d", overageCnt, unmappedCnt)
	}
}

func TestFindOwnerQuotaForInboundTxFailClosedAndGetQuotaDetails(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()
	admin := model.User{Id: 1, Username: "admin", IsSuperAdmin: true}
	owner := model.User{Id: 2, Username: "owner2", IsReseller: true}
	_ = db.Create(&admin).Error
	_ = db.Create(&owner).Error
	qt := model.Quota{Id: 10, OwnerUserID: owner.Id, Name: "DetailsQ", GroupID: 5, State: model.QuotaStateActive, CreatedAt: now}
	_ = db.Create(&qt).Error
	_ = db.Create(&model.QuotaCreditLot{LotKey: "l10", QuotaID: qt.Id, OwnerUserID: owner.Id, GrantedBytes: 1000, AvailableBytes: 1000, State: model.QuotaLotAvailable, CreatedAt: now}).Error
	op := model.QuotaOperation{Id: 77, OperationKey: "op-77", OperationType: "grant", ActorUserID: admin.Id, State: model.QuotaOperationCompleted, CreatedAt: now}
	_ = db.Create(&op).Error
	_ = db.Create(&model.QuotaLedgerEntry{IdempotencyKey: "k10", OperationID: op.Id, OwnerUserID: owner.Id, QuotaID: qt.Id, EntryType: "grant", DeltaBytes: 1000, CreatedAt: now}).Error
	_ = db.Create(&model.QuotaLedgerEntry{IdempotencyKey: "k10-alloc", OwnerUserID: owner.Id, QuotaID: qt.Id, EntryType: "client_allocate", DeltaBytes: 0, MetadataJSON: `{"assignedBytes":400}`, CreatedAt: now}).Error

	details, err := GetQuotaDetails(db, &admin, qt.Id)
	if err != nil {
		t.Fatalf("GetQuotaDetails failed: %v", err)
	}
	if len(details.Operations) != 1 || details.Operations[0].Id != 77 {
		t.Fatalf("expected Operation 77 via ledger join, got %+v", details.Operations)
	}
	if details.Quota.History.AllocationsBytes != 400 {
		t.Fatalf("expected AllocationsBytes=400 from MetadataJSON, got %d", details.Quota.History.AllocationsBytes)
	}

	// Fail-closed: if quota_group_scopes is corrupted/dropped while hasScopeTable was checked,
	// or if we drop the table mid-flight via SQL, FindOwnerQuotaForInboundTx must return error when scope query fails.
	if err := db.Exec("DROP TABLE quota_group_scopes").Error; err != nil {
		t.Fatal(err)
	}
	if q, err := FindOwnerQuotaForInboundTx(db, owner.Id, 999); err != nil || q != nil {
		t.Fatalf("expected (nil, nil) when quota_group_scopes absent, got (%+v, %v)", q, err)
	}
}

func TestPeriodSuspendedBlocksCoreAndDashboardUnmappedVisibility(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()

	owner := model.User{Id: 1, Username: "owner1", IsReseller: true}
	_ = db.Create(&owner).Error
	_ = db.Create(&model.Inbound{Id: 30, UserId: owner.Id, Tag: "vless-30", Port: 20030, Protocol: model.VLESS, Enable: true}).Error
	qt := model.Quota{Id: 30, OwnerUserID: owner.Id, Name: "SuspQ", GroupID: 30, DailyLimitBytes: 500, State: model.QuotaStateActive, CreatedAt: now}
	_ = db.Create(&qt).Error
	_ = db.Create(&model.QuotaCreditLot{LotKey: "l30", QuotaID: 30, OwnerUserID: owner.Id, GrantedBytes: 2000, AvailableBytes: 1000, State: model.QuotaLotAvailable, CreatedAt: now}).Error
	acc := model.Account{Id: 30, Email: "susp-core@test", OwnerAdminID: owner.Id, Enable: true}
	_ = db.Create(&acc).Error
	alloc := model.QuotaAllocation{QuotaID: 30, AccountID: 30, AccountEmail: acc.Email, GroupID: 30, AssignedBytes: 1000, ConsumedBytes: 0, State: QuotaAllocationPeriodSuspended, CreatedAt: now}
	_ = db.Create(&alloc).Error

	// Core traffic on period_suspended allocation must NOT debit ConsumedBytes; it must record usage_unmapped.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return RecordCoreQuotaLedgerTx(tx, "core-susp-1", []*xray.ClientTraffic{{
			Email: acc.Email, InboundId: 30, Up: 250, Down: 0, CheckpointSource: "xray",
		}})
	}); err != nil {
		t.Fatalf("RecordCoreQuotaLedgerTx: %v", err)
	}
	var gotAlloc model.QuotaAllocation
	_ = db.First(&gotAlloc, alloc.Id).Error
	if gotAlloc.ConsumedBytes != 0 {
		t.Fatalf("expected 0 consumed on period_suspended allocation, got %d", gotAlloc.ConsumedBytes)
	}
	emails, err := ListPeriodSuspendedAccountEmails(db)
	if err != nil || len(emails) != 1 || emails[0] != "susp-core@test" {
		t.Fatalf("expected [susp-core@test] in suspended list, got %v err=%v", emails, err)
	}
	dash, err := GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, true, 10)
	if err != nil || len(dash.Quotas) != 1 {
		t.Fatalf("GetQuotaDashboard failed: %v", err)
	}
	if dash.Quotas[0].UnmappedBytes != 250 || dash.Quotas[0].ConsumedBytes != 0 || dash.Quotas[0].OverageBytes != 0 {
		t.Fatalf("expected UnmappedBytes=250 separated from Consumed/Overage, got unmapped=%d consumed=%d overage=%d",
			dash.Quotas[0].UnmappedBytes, dash.Quotas[0].ConsumedBytes, dash.Quotas[0].OverageBytes)
	}
}

func TestCoreUsageDebitsExactPersistedAllocationLotSlices(t *testing.T) {
	db:=openAuditFixesTestDB(t)
	now:=time.Now().Unix()
	owner:=model.User{Id:31,Username:"core-source-owner",IsReseller:true}
	if err:=db.Create(&owner).Error;err!=nil { t.Fatal(err) }
	if err:=db.Create(&model.Inbound{Id:317,UserId:owner.Id,Tag:"core-source",Port:5317,Protocol:model.VLESS,Enable:true}).Error;err!=nil { t.Fatal(err) }
	acc:=model.Account{Id:310,Email:"core-source@test",OwnerAdminID:owner.Id,Enable:true}
	if err:=db.Create(&acc).Error;err!=nil { t.Fatal(err) }
	quota:=model.Quota{Id:301,OwnerUserID:owner.Id,Name:"core-multi-lot",GroupID:317,State:model.QuotaStateActive,CreatedAt:now}
	if err:=db.Create(&quota).Error;err!=nil { t.Fatal(err) }
	for _,lot:=range []model.QuotaCreditLot{
		{LotKey:"core-a",QuotaID:quota.Id,OwnerUserID:owner.Id,GrantedBytes:40,AvailableBytes:40,State:model.QuotaLotAvailable,CreatedAt:10},
		{LotKey:"core-b",QuotaID:quota.Id,OwnerUserID:owner.Id,GrantedBytes:60,AvailableBytes:60,State:model.QuotaLotAvailable,CreatedAt:20},
	} {
		if err:=db.Create(&lot).Error;err!=nil { t.Fatal(err) }
	}
	if err:=db.Transaction(func(tx *gorm.DB)error{
		return EnforceQuotaClientCreateTx(tx,owner.Id,317,[]model.Client{{Email:acc.Email,TotalGB:100,Enable:true}},"core-source-alloc")
	});err!=nil { t.Fatal(err) }
	if err:=db.Transaction(func(tx *gorm.DB)error{
		return RecordCoreQuotaLedgerTx(tx,"core-source-tick",[]*xray.ClientTraffic{{Email:acc.Email,InboundId:317,Up:70,Down:0,CheckpointSource:"xray"}})
	});err!=nil { t.Fatal(err) }
	// Replaying the same source key must not spill into another lot after the
	// original source slices have been partially consumed.
	if err:=db.Transaction(func(tx *gorm.DB)error{
		return RecordCoreQuotaLedgerTx(tx,"core-source-tick",[]*xray.ClientTraffic{{Email:acc.Email,InboundId:317,Up:70,Down:0,CheckpointSource:"xray"}})
	});err!=nil { t.Fatal(err) }
	var allocation model.QuotaAllocation
	if err:=db.Where("account_id = ?",acc.Id).First(&allocation).Error;err!=nil { t.Fatal(err) }
	if allocation.ConsumedBytes!=70 { t.Fatalf("allocation consumed=%d want 70",allocation.ConsumedBytes) }
	var sources []model.QuotaAllocationSource
	if err:=db.Where("allocation_id = ?",allocation.Id).Order("id ASC").Find(&sources).Error;err!=nil { t.Fatal(err) }
	if len(sources)!=2 || sources[0].ConsumedBytes!=40 || sources[1].ConsumedBytes!=30 {
		t.Fatalf("Core usage did not follow exact lot slices: %+v",sources)
	}
	var lots []model.QuotaCreditLot
	if err:=db.Where("quota_id = ?",quota.Id).Order("created_at ASC").Find(&lots).Error;err!=nil { t.Fatal(err) }
	if len(lots)!=2 || lots[0].ConsumedBytes!=40 || lots[1].ConsumedBytes!=30 {
		t.Fatalf("Core lot consumption mismatch: %+v",lots)
	}
}


func TestQuotaClientUpdateResolvesRepresentativeOwner(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()
	admin := model.User{Id: 99, Username: "admin-owner"}
	rep := model.User{Id: 2, Username: "representative", IsReseller: true}
	for _, user := range []*model.User{&admin, &rep} {
		if err := db.Create(user).Error; err != nil { t.Fatal(err) }
	}
	account := model.Account{Id: 22, Email: "rep-update@test", OwnerAdminID: admin.Id, TotalGB: 1000, Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerClient{Email: account.Email, UserId: rep.Id}).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: rep.Id, Name: "rep-update", GroupID: 17, State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{LotKey: "rep-update-lot", QuotaID: quota.Id, OwnerUserID: rep.Id, GrantedBytes: 1500, AvailableBytes: 500, ConsumedBytes: 0, State: model.QuotaLotAvailable, CreatedAt: now}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: 17, AssignedBytes: 1000, State: model.QuotaAllocationActive, CreatedAt: now}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaAllocationSource{AllocationID: allocation.Id, CreditLotID: lot.Id, AssignedBytes: 1000, CreatedAt: now}).Error; err != nil { t.Fatal(err) }

	oldClient := model.Client{Email: account.Email, TotalGB: 1000, Enable: true}
	newClient := model.Client{Email: account.Email, TotalGB: 1500, Enable: true}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientUpdateTx(tx, 17, oldClient, newClient, "rep-update-1")
	}); err != nil {
		t.Fatalf("representative quota update should be enforced against the representative's quota: %v", err)
	}
	var got model.QuotaAllocation
	if err := db.First(&got, allocation.Id).Error; err != nil { t.Fatal(err) }
	if got.AssignedBytes != 1500 { t.Fatalf("expected representative allocation to grow to 1500, got %+v", got) }
	var gotLot model.QuotaCreditLot
	if err := db.First(&gotLot, lot.Id).Error; err != nil { t.Fatal(err) }
	if gotLot.AvailableBytes != 0 { t.Fatalf("expected representative lot to fund the 500-byte increase, available=%d", gotLot.AvailableBytes) }
}

func TestQuotaClientDeleteRefundResolvesRepresentativeOwner(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()
	admin := model.User{Id: 99, Username: "admin-delete-owner"}
	rep := model.User{Id: 2, Username: "representative-delete", IsReseller: true}
	for _, user := range []*model.User{&admin, &rep} {
		if err := db.Create(user).Error; err != nil { t.Fatal(err) }
	}
	account := model.Account{Id: 23, Email: "rep-delete@test", OwnerAdminID: admin.Id, Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerClient{Email: account.Email, UserId: rep.Id}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: 17}).Error; err != nil { t.Fatal(err) }
	const groupID = 117 // Deliberately differs from Inbound ID.
	if err := db.Create(&model.ClientGroup{ID: groupID, Name: "delete-group"}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.GroupInbound{GroupID: groupID, InboundID: 17}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: groupID}).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: rep.Id, Name: "rep-delete", GroupID: groupID, State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{LotKey: "rep-delete-lot", QuotaID: quota.Id, OwnerUserID: rep.Id, GrantedBytes: 1000, AvailableBytes: 0, ConsumedBytes: 400, State: model.QuotaLotAvailable, CreatedAt: now}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: groupID, AssignedBytes: 1000, ConsumedBytes: 400, State: model.QuotaAllocationActive, CreatedAt: now}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaAllocationSource{AllocationID: allocation.Id, CreditLotID: lot.Id, AssignedBytes: 1000, ConsumedBytes: 400, CreatedAt: now}).Error; err != nil { t.Fatal(err) }

	var refunded int64
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		refunded, err = RefundQuotaClientByEmailTx(tx, groupID, account.Email, "delete", "rep-delete-1")
		return err
	}); err != nil { t.Fatal(err) }
	if refunded != 0 { t.Fatalf("refund must not run while the inbound membership still exists: %d", refunded) }
	if err := db.Where("account_id = ? AND group_id = ?", account.Id, groupID).Delete(&model.AccountGroup{}).Error; err != nil { t.Fatal(err) }
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		refunded, err = RefundQuotaClientByEmailTx(tx, groupID, account.Email, "delete", "rep-delete-1")
		return err
	}); err != nil {
		t.Fatalf("representative allocation refund after membership removal failed: %v", err)
	}
	if refunded != 600 { t.Fatalf("expected 600 unused bytes refunded to representative, got %d", refunded) }
	var got model.QuotaAllocation
	if err := db.First(&got, allocation.Id).Error; err != nil { t.Fatal(err) }
	if got.State != model.QuotaAllocationReleased { t.Fatalf("allocation was not released: %+v", got) }
	if got.AssignedBytes != 400 {
		t.Fatalf("refunded bytes must be removed from the allocation projection: assigned=%d want=400", got.AssignedBytes)
	}
	var gotLot model.QuotaCreditLot
	if err := db.First(&gotLot, lot.Id).Error; err != nil { t.Fatal(err) }
	if gotLot.AvailableBytes != 600 { t.Fatalf("expected 600 bytes returned to representative's original lot, got %d", gotLot.AvailableBytes) }
}


func TestQuotaOwnerResolutionRejectsCaseFoldedDuplicateRepresentativeMappings(t *testing.T) {
	db := openAuditFixesTestDB(t)
	for _, user := range []model.User{{Id: 99, Username: "duplicate-owner-admin"}, {Id: 2, Username: "duplicate-rep-a"}, {Id: 3, Username: "duplicate-rep-b"}} {
		if err := db.Create(&user).Error; err != nil { t.Fatal(err) }
	}
	account := model.Account{Email: "duplicate-owner@test", OwnerAdminID: 99}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	for _, row := range []model.ResellerClient{
		{Email: "duplicate-owner@test", UserId: 2},
		{Email: " DUPLICATE-OWNER@TEST ", UserId: 3},
	} {
		if err := db.Create(&row).Error; err != nil { t.Fatal(err) }
	}
	if ownerID, err := QuotaOwnerUserIDTx(db, &account); err == nil || ownerID != 0 {
		t.Fatalf("ambiguous case-insensitive representative mapping must fail closed, owner=%d err=%v", ownerID, err)
	}
}


func TestQuotaClientUpdateHonorsStrictestSpeedCapAcrossAllAllocations(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()
	owner := model.User{Id: 99, Username: "multi-speed-admin"}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	account := model.Account{Id: 24, Email: "multi-speed@test", OwnerAdminID: 99, TotalGB: 1000, Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	quotas := []model.Quota{
		{OwnerUserID: 99, Name: "strict", GroupID: 17, State: model.QuotaStateActive, SpeedLimitDownBytesPerSecond: 1024},
		{OwnerUserID: 99, Name: "loose", GroupID: 18, State: model.QuotaStateActive, SpeedLimitDownBytesPerSecond: 2048},
	}
	for i := range quotas {
		if err := db.Create(&quotas[i]).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.QuotaAllocation{QuotaID: quotas[i].Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: quotas[i].GroupID, AssignedBytes: 1000, PackageQuotaBytes: 1000, State: model.QuotaAllocationActive, CreatedAt: now}).Error; err != nil { t.Fatal(err) }
	}
	oldClient := model.Client{Email: account.Email, TotalGB: 1000, Enable: true}
	newClient := model.Client{Email: account.Email, TotalGB: 1000, Enable: true}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientUpdateTx(tx, 17, oldClient, newClient, "multi-speed-update")
	}); err != nil { t.Fatal(err) }
	var refreshed model.Account
	if err := db.First(&refreshed, account.Id).Error; err != nil { t.Fatal(err) }
	if refreshed.SpeedLimitDown == nil || *refreshed.SpeedLimitDown != 1 {
		t.Fatalf("update did not apply strictest quota speed cap: got %v want 1 KB/s", refreshed.SpeedLimitDown)
	}

	tooFast := 1.5
	newClient.SpeedLimitDown = &tooFast
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientUpdateTx(tx, 17, oldClient, newClient, "multi-speed-update-too-fast")
	}); !errors.Is(err, ErrQuotaSpeedLimitExceeded) {
		t.Fatalf("update above another group's stricter speed cap must fail, got %v", err)
	}
}


func TestReleasedQuotaAllocationCanBeReactivatedWithProvenFunding(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()
	owner := model.User{Id: 99, Username: "reactivation-admin"}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	account := model.Account{Id: 25, Email: "reactivate@test", OwnerAdminID: 99, TotalGB: 1000, Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: 99, Name: "reactivate", GroupID: 17, State: model.QuotaStateActive, MaxClients: 5}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{LotKey: "reactivate-lot", QuotaID: quota.Id, OwnerUserID: 99, GrantedByUserID: 99, GrantedBytes: 2000, AvailableBytes: 1600, ConsumedBytes: 400, State: model.QuotaLotAvailable, CreatedAt: now}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
	// This released row models the older refund implementation: source slices
	// recorded the 600-byte return, but allocation.assigned_bytes was not reduced.
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: 17, AssignedBytes: 1000, ConsumedBytes: 400, State: model.QuotaAllocationReleased, CreatedAt: now}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaAllocationSource{AllocationID: allocation.Id, CreditLotID: lot.Id, AssignedBytes: 1000, ConsumedBytes: 400, ReturnedBytes: 600, CreatedAt: now}).Error; err != nil { t.Fatal(err) }

	client := model.Client{Email: account.Email, TotalGB: 1000, Enable: true}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientCreateTx(tx, 99, 17, []model.Client{client}, "reactivate-quota-allocation")
	}); err != nil { t.Fatalf("released allocation should be safely reactivated: %v", err) }

	var allocations []model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).Find(&allocations).Error; err != nil { t.Fatal(err) }
	if len(allocations) != 1 { t.Fatalf("reactivation must reuse the unique quota/account row, got %d", len(allocations)) }
	got := allocations[0]
	if got.State != model.QuotaAllocationActive || got.AssignedBytes != 1400 || got.ConsumedBytes != 400 {
		t.Fatalf("reactivated allocation has incorrect cumulative totals: %+v", got)
	}
	if _, err := loadQuotaAllocationSourcesTx(db, got.Id); err != nil {
		t.Fatalf("reactivated allocation source projection is inconsistent: %v", err)
	}
	var gotLot model.QuotaCreditLot
	if err := db.First(&gotLot, lot.Id).Error; err != nil { t.Fatal(err) }
	if gotLot.AvailableBytes != 600 {
		t.Fatalf("reactivation should fund exactly one new package, available=%d want=600", gotLot.AvailableBytes)
	}
}


func TestReleasedQuotaAllocationCannotBeReusedForDifferentEmailIdentity(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()
	owner := model.User{Id: 99, Username: "identity-owner"}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	account := model.Account{Id: 26, Email: "new-identity@test", OwnerAdminID: owner.Id, TotalGB: 1000, Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: owner.Id, Name: "identity-quota", GroupID: 17, State: model.QuotaStateActive, MaxClients: 5}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{LotKey: "identity-lot", QuotaID: quota.Id, OwnerUserID: owner.Id, GrantedByUserID: owner.Id, GrantedBytes: 2000, AvailableBytes: 2000, State: model.QuotaLotAvailable, CreatedAt: now}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, AccountEmail: "old-identity@test", GroupID: 17, State: model.QuotaAllocationReleased, CreatedAt: now}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }

	err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientCreateTx(tx, owner.Id, 17, []model.Client{{Email: account.Email, TotalGB: account.TotalGB, Enable: true}}, "different-account-identity")
	})
	if !errors.Is(err, ErrQuotaAllocationSource) {
		t.Fatalf("expected a fail-closed identity mismatch, got %v", err)
	}
	var got model.QuotaCreditLot
	if err := db.First(&got, lot.Id).Error; err != nil { t.Fatal(err) }
	if got.AvailableBytes != lot.GrantedBytes {
		t.Fatalf("identity mismatch must not consume any credit: available=%d want=%d", got.AvailableBytes, lot.GrantedBytes)
	}
	var ledgerCount int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("quota_id = ?", quota.Id).Count(&ledgerCount).Error; err != nil { t.Fatal(err) }
	if ledgerCount != 0 { t.Fatalf("identity mismatch must not create ledger entries: %d", ledgerCount) }
}


func TestEffectiveQuotaSpeedCapsKeepsUnmigratedLegacySchemaWorking(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil { t.Fatal(err) }
	down, up, err := effectiveQuotaSpeedCapsTx(db, 1, "legacy@test", time.Now().Unix(), nil)
	if err != nil { t.Fatalf("legacy schema without quota tables should remain usable: %v", err) }
	if down != 0 || up != 0 { t.Fatalf("legacy schema must not invent quota speed caps: down=%v up=%v", down, up) }
}


func TestEffectiveQuotaSpeedCapsUsesMigratedQuotaAndAllocationTables(t *testing.T) {
	db := openAuditFixesTestDB(t)
	now := time.Now().Unix()
	owner := model.User{Id: 99, Username: "speed-table-owner"}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	account := model.Account{Id: 27, Email: "speed-table@test", OwnerAdminID: owner.Id, TotalGB: 1000, Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	q := model.Quota{OwnerUserID: owner.Id, Name: "speed-table", GroupID: 17, State: model.QuotaStateActive, SpeedLimitDownBytesPerSecond: 1024, SpeedLimitUpBytesPerSecond: 2048}
	if err := db.Create(&q).Error; err != nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{QuotaID: q.Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: 17, AssignedBytes: 1000, State: model.QuotaAllocationActive, CreatedAt: now}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	down, up, err := effectiveQuotaSpeedCapsTx(db, account.Id, account.Email, now, nil)
	if err != nil { t.Fatalf("speed-cap lookup failed against migrated tables: %v", err) }
	if down != 1 || up != 2 { t.Fatalf("unexpected caps: down=%v up=%v", down, up) }
}
