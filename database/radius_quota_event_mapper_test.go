package database

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func radiusQuotaMapperTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "radius-quota-mapper.db")+sqliteDSNParams), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.Account{}, &model.Quota{}, &model.QuotaGroupScope{},
		&model.QuotaAllocation{}, &model.QuotaAllocationSource{}, &model.QuotaCreditLot{}, &model.CollectorBatch{}, &model.CollectorJournal{}, &model.CollectorCheckpoint{}, &model.QuotaLedgerEntry{}, &model.CollectorSource{}, &model.CollectorGeneration{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestRadiusQuotaEventMapperSplitsUsageAcrossOldestQuotasAndLots(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(10000, 0)
	account := model.Account{Email: "mapper@example.com"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}

	older := model.Quota{OwnerUserID: 10, Name: "user-defined-A", GroupID: 7, State: model.QuotaStateActive, CreatedAt: 100}
	newer := model.Quota{OwnerUserID: 11, Name: "user-defined-B", GroupID: 7, State: model.QuotaStateActive, CreatedAt: 200}
	for _, q := range []*model.Quota{&older, &newer} {
		if err := db.Create(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	oldAllocation := model.QuotaAllocation{QuotaID: older.Id, AccountID: account.Id, GroupID: 7, AssignedBytes: 100, State: model.QuotaAllocationActive}
	newAllocation := model.QuotaAllocation{QuotaID: newer.Id, AccountID: account.Id, GroupID: 7, AssignedBytes: 100, State: model.QuotaAllocationActive}
	for _, a := range []*model.QuotaAllocation{&oldAllocation, &newAllocation} {
		if err := db.Create(a).Error; err != nil {
			t.Fatal(err)
		}
	}

	lots := []model.QuotaCreditLot{
		{LotKey: "old-lot-1", QuotaID: older.Id, OwnerUserID: 10, AvailableBytes: 60, State: model.QuotaLotAvailable, CreatedAt: 10},
		{LotKey: "old-lot-2", QuotaID: older.Id, OwnerUserID: 10, AvailableBytes: 40, State: model.QuotaLotAvailable, CreatedAt: 20},
		{LotKey: "new-lot", QuotaID: newer.Id, OwnerUserID: 11, AvailableBytes: 100, State: model.QuotaLotAvailable, CreatedAt: 30},
	}
	for i := range lots {
		if err := db.Create(&lots[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	journal := model.CollectorJournal{SourceID: 3, GenerationID: 4, EventKey: "evt-1", StreamKey: "up", Sequence: 1,
		ClientIdentity: account.Email, GroupID: 7, Direction: "up", Bytes: 150, ObservedAt: now.Unix(), PayloadHash: "hash"}
	batch := model.CollectorBatch{BatchKey: "batch-1", SourceID: 3, GenerationID: 4, StreamKey: "up",
		FirstSequence: 1, LastSequence: 1, EventCount: 1, CreatedAt: now.Unix(), AppliedAt: now.Unix()}
	checkpoint := model.CollectorCheckpoint{SourceID: 3, GenerationID: 4, StreamKey: "up", LastSequence: 1, SnapshotJSON: "{}", UpdatedAt: now.Unix()}
	mapper := RadiusQuotaEventMapper{DB: db, Now: func() time.Time { return now }}
	got, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey: "radius-test"}, CollectorSourceBatch{
		Batch: batch, Checkpoint: checkpoint, Events: []model.CollectorJournal{journal},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Events) != 1 || len(got.Events[0].Effects) != 3 {
		t.Fatalf("expected one event and three split effects, got %+v", got.Events)
	}
	wantLots := []int{lots[0].Id, lots[1].Id, lots[2].Id}
	wantQuotas := []int{older.Id, older.Id, newer.Id}
	wantBytes := []int64{60, 40, 50}
	var total int64
	seenKeys := map[string]bool{}
	for i, effect := range got.Events[0].Effects {
		if effect.CreditLotID != wantLots[i] || effect.QuotaID != wantQuotas[i] || effect.DeltaBytes != -wantBytes[i] ||
			effect.AllocationID == 0 || effect.AccountID != account.Id || effect.OwnerUserID == 0 || effect.EntryType != "usage" {
			t.Fatalf("effect %d does not follow oldest quota/lot order: %+v", i, effect)
		}
		if effect.IdempotencyKey == "" || seenKeys[effect.IdempotencyKey] {
			t.Fatalf("missing or duplicate idempotency key: %+v", effect)
		}
		seenKeys[effect.IdempotencyKey] = true
		total += -effect.DeltaBytes
	}
	if total != journal.Bytes {
		t.Fatalf("mapped bytes=%d want %d", total, journal.Bytes)
	}
	if got.Events[0].Journal.EventKey != journal.EventKey {
		t.Fatal("mapper changed source journal")
	}
	if err := CommitQuotaBatch(db, got); err != nil {
		t.Fatalf("atomic mapper batch commit failed: %v", err)
	}
	var refreshedAllocations []model.QuotaAllocation
	if err := db.Order("id asc").Find(&refreshedAllocations).Error; err != nil {
		t.Fatal(err)
	}
	if len(refreshedAllocations) != 2 || refreshedAllocations[0].ConsumedBytes != 100 || refreshedAllocations[1].ConsumedBytes != 50 {
		t.Fatalf("allocation balances not atomically projected: %+v", refreshedAllocations)
	}
	var refreshedLots []model.QuotaCreditLot
	if err := db.Order("id asc").Find(&refreshedLots).Error; err != nil {
		t.Fatal(err)
	}
	if len(refreshedLots) != 3 || refreshedLots[0].AvailableBytes != 0 || refreshedLots[1].AvailableBytes != 0 ||
		refreshedLots[2].AvailableBytes != 50 || refreshedLots[0].ConsumedBytes != 60 ||
		refreshedLots[1].ConsumedBytes != 40 || refreshedLots[2].ConsumedBytes != 50 {
		t.Fatalf("credit lot balances not atomically projected: %+v", refreshedLots)
	}
	var ledgerCount int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil {
		t.Fatal(err)
	}
	if ledgerCount != 3 {
		t.Fatalf("ledger rows=%d want 3", ledgerCount)
	}
	if err := CommitQuotaBatch(db, got); err != nil {
		t.Fatalf("idempotent batch replay failed: %v", err)
	}
	var replayLedgerCount int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&replayLedgerCount).Error; err != nil {
		t.Fatal(err)
	}
	if replayLedgerCount != 3 {
		t.Fatalf("replay duplicated ledger rows: %d", replayLedgerCount)
	}
}

func TestRadiusQuotaEventMapperRejectsInsufficientSameGroupCredit(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(11000, 0)
	account := model.Account{Email: "short@example.com"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{OwnerUserID: 10, Name: "limited", GroupID: 7, State: model.QuotaStateActive, CreatedAt: 1}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, GroupID: 7, AssignedBytes: 20, State: model.QuotaAllocationActive}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "limited-lot", QuotaID: quota.Id, OwnerUserID: 10, AvailableBytes: 20, State: model.QuotaLotAvailable}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	journal := model.CollectorJournal{SourceID: 3, GenerationID: 4, EventKey: "evt-short", StreamKey: "up", Sequence: 1,
		ClientIdentity: account.Email, GroupID: 7, Direction: "up", Bytes: 21, ObservedAt: now.Unix(), PayloadHash: "hash"}
	_, err := (&RadiusQuotaEventMapper{DB: db, Now: func() time.Time { return now }}).MapBatch(context.Background(),
		CollectorSourceDescriptor{}, CollectorSourceBatch{Events: []model.CollectorJournal{journal}})
	if err == nil {
		t.Fatal("mapper accepted usage exceeding same-group credit")
	}
}

func TestRadiusQuotaEventMapperThroughCollectorEngine(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	account := model.Account{Email: "engine-mapper@example.com"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{OwnerUserID: 31, Name: "engine-group-quota", GroupID: 7, State: model.QuotaStateActive, CreatedAt: 10}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, GroupID: 7, AssignedBytes: 300, State: model.QuotaAllocationActive}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "engine-mapper-lot", QuotaID: quota.Id, OwnerUserID: 31,
		GrantedBytes: 300, AvailableBytes: 300, State: model.QuotaLotAvailable, CreatedAt: 10}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}

	adapter := &testCollectorAdapter{
		descriptor: CollectorSourceDescriptor{SourceKey: "radius-engine-source", SourceType: "radius",
			NodeID: 1, InstanceKey: "radius-instance", GenerationKey: "radius-generation",
			ProcessIdentity: "radius-process-1", StreamKey: "account-stream"},
		envelope: testSourceBatch("radius-engine-batch"),
	}
	for i := range adapter.envelope.Events {
		adapter.envelope.Events[i].ClientIdentity = account.Email
		adapter.envelope.Events[i].GroupID = 7
	}
	if err := db.Create(&model.CollectorSource{SourceKey: adapter.descriptor.SourceKey, SourceType: adapter.descriptor.SourceType,
		NodeID: adapter.descriptor.NodeID, InstanceKey: adapter.descriptor.InstanceKey, State: model.CollectorSourceActive}).Error; err != nil {
		t.Fatal(err)
	}
	var source model.CollectorSource
	if err := db.Where("source_key = ?", adapter.descriptor.SourceKey).First(&source).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.CollectorGeneration{SourceID: source.Id, GenerationKey: adapter.descriptor.GenerationKey,
		ProcessIdentity: adapter.descriptor.ProcessIdentity, State: model.CollectorGenerationOpen}).Error; err != nil {
		t.Fatal(err)
	}

	mapper := &RadiusQuotaEventMapper{DB: db, Now: func() time.Time { return time.Unix(20000, 0) }}
	engine := CollectorEngine{DB: db, Adapter: adapter, Mapper: mapper}
	if err := engine.IngestOnce(context.Background()); err != nil {
		t.Fatalf("engine ingest failed: %v", err)
	}
	if adapter.ackCalls != 1 {
		t.Fatalf("ack calls=%d want 1", adapter.ackCalls)
	}

	var gotAllocation model.QuotaAllocation
	var gotLot model.QuotaCreditLot
	if err := db.First(&gotAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&gotLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAllocation.ConsumedBytes != 300 || gotLot.AvailableBytes != 0 || gotLot.ConsumedBytes != 300 {
		t.Fatalf("engine did not apply exact quota projection: allocation=%+v lot=%+v", gotAllocation, gotLot)
	}
	var journals, ledgers int64
	if err := db.Model(&model.CollectorJournal{}).Count(&journals).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&ledgers).Error; err != nil {
		t.Fatal(err)
	}
	if journals != 2 || ledgers != 2 {
		t.Fatalf("journal=%d ledger=%d want 2 each", journals, ledgers)
	}
	if err := engine.IngestOnce(context.Background()); err != nil {
		t.Fatalf("idempotent engine replay failed: %v", err)
	}
	if adapter.ackCalls != 2 {
		t.Fatalf("replay ack calls=%d want 2", adapter.ackCalls)
	}
	var replayLedgers int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&replayLedgers).Error; err != nil {
		t.Fatal(err)
	}
	if replayLedgers != 2 {
		t.Fatalf("replay duplicated ledger effects: %d", replayLedgers)
	}
}

func TestRadiusQuotaEventMapperDebitsPersistedMultiLotAllocationSources(t *testing.T) {
	db:=radiusQuotaMapperTestDB(t)
	now:=time.Unix(23000,0)
	account:=model.Account{Email:"multi-lot-radius@example.test"}
	if err:=db.Create(&account).Error;err!=nil { t.Fatal(err) }
	quota:=model.Quota{OwnerUserID:51,Name:"radius-multi-lot",GroupID:18,State:model.QuotaStateActive,CreatedAt:10}
	if err:=db.Create(&quota).Error;err!=nil { t.Fatal(err) }
	allocation:=model.QuotaAllocation{QuotaID:quota.Id,AccountID:account.Id,AccountEmail:account.Email,GroupID:18,AssignedBytes:100,State:model.QuotaAllocationActive}
	if err:=db.Create(&allocation).Error;err!=nil { t.Fatal(err) }
	lots:=[]model.QuotaCreditLot{
		{LotKey:"radius-source-a",QuotaID:quota.Id,OwnerUserID:51,GrantedBytes:40,AvailableBytes:0,State:model.QuotaLotAvailable,CreatedAt:10},
		{LotKey:"radius-source-b",QuotaID:quota.Id,OwnerUserID:51,GrantedBytes:60,AvailableBytes:0,State:model.QuotaLotAvailable,CreatedAt:20},
	}
	for i:=range lots { if err:=db.Create(&lots[i]).Error;err!=nil { t.Fatal(err) } }
	for _,slice:=range []model.QuotaAllocationSource{
		{AllocationID:allocation.Id,CreditLotID:lots[0].Id,AssignedBytes:40},
		{AllocationID:allocation.Id,CreditLotID:lots[1].Id,AssignedBytes:60},
	} { if err:=db.Create(&slice).Error;err!=nil { t.Fatal(err) } }
	if err:=db.Create(&model.QuotaLedgerEntry{IdempotencyKey:"radius-multi-lot-allocation",OwnerUserID:51,QuotaID:quota.Id,
		AllocationID:allocation.Id,AccountID:account.Id,EntryType:"client_allocate",DeltaBytes:0,CreatedAt:now.Unix()}).Error;err!=nil { t.Fatal(err) }
	batch:=model.CollectorBatch{BatchKey:"radius-multi-lot-batch",SourceID:18,GenerationID:1,StreamKey:"radius-multi-lot",
		FirstSequence:1,LastSequence:1,EventCount:1,CreatedAt:now.Unix()}
	checkpoint:=model.CollectorCheckpoint{SourceID:18,GenerationID:1,StreamKey:"radius-multi-lot",LastSequence:1,
		SnapshotJSON:`{"version":1,"clients":[]}`,UpdatedAt:now.Unix()}
	journal:=model.CollectorJournal{SourceID:18,GenerationID:1,EventKey:"radius-multi-lot-event",StreamKey:"radius-multi-lot",
		Sequence:1,ClientIdentity:account.Email,GroupID:18,Direction:"up",Bytes:70,ObservedAt:now.Unix(),PayloadHash:"radius-multi-lot-hash"}
	mapper:=RadiusQuotaEventMapper{DB:db,Now:func()time.Time{return now}}
	commit,err:=mapper.MapBatch(context.Background(),CollectorSourceDescriptor{SourceKey:"radius:multi-lot"},
		CollectorSourceBatch{Batch:batch,Checkpoint:checkpoint,Events:[]model.CollectorJournal{journal}})
	if err!=nil { t.Fatal(err) }
	if len(commit.Events)!=1 || len(commit.Events[0].Effects)!=2 { t.Fatalf("expected two source-lot effects: %+v",commit.Events) }
	if commit.Events[0].Effects[0].CreditLotID!=lots[0].Id || commit.Events[0].Effects[0].DeltaBytes!=-40 ||
		commit.Events[0].Effects[1].CreditLotID!=lots[1].Id || commit.Events[0].Effects[1].DeltaBytes!=-30 {
		t.Fatalf("RADIUS debit did not follow original funding slices: %+v",commit.Events[0].Effects)
	}
	if err:=CommitQuotaBatch(db,commit);err!=nil { t.Fatal(err) }
	var gotAlloc model.QuotaAllocation
	if err:=db.First(&gotAlloc,allocation.Id).Error;err!=nil { t.Fatal(err) }
	if gotAlloc.ConsumedBytes!=70 { t.Fatalf("allocation consumed=%d want 70",gotAlloc.ConsumedBytes) }
	var sources []model.QuotaAllocationSource
	if err:=db.Where("allocation_id = ?",allocation.Id).Order("id ASC").Find(&sources).Error;err!=nil { t.Fatal(err) }
	if len(sources)!=2 || sources[0].ConsumedBytes!=40 || sources[1].ConsumedBytes!=30 {
		t.Fatalf("RADIUS source slices were not updated: %+v",sources)
	}
}
