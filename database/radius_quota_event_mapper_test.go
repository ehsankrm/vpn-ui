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
	if err != nil { t.Fatal(err) }
	sqlDB, err := db.DB()
	if err != nil { t.Fatal(err) }
	t.Cleanup(func(){ _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.Account{}, &model.Quota{}, &model.QuotaGroupScope{},
		&model.QuotaAllocation{}, &model.QuotaCreditLot{}, &model.CollectorBatch{}, &model.CollectorJournal{}, &model.CollectorCheckpoint{}, &model.QuotaLedgerEntry{}); err != nil { t.Fatal(err) }
	return db
}

func TestRadiusQuotaEventMapperSplitsUsageAcrossOldestQuotasAndLots(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(10000, 0)
	account := model.Account{Email:"mapper@example.com"}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }

	older := model.Quota{OwnerUserID:10, Name:"user-defined-A", GroupID:7, State:model.QuotaStateActive, CreatedAt:100}
	newer := model.Quota{OwnerUserID:11, Name:"user-defined-B", GroupID:7, State:model.QuotaStateActive, CreatedAt:200}
	for _, q := range []*model.Quota{&older,&newer} { if err := db.Create(q).Error; err != nil { t.Fatal(err) } }
	oldAllocation := model.QuotaAllocation{QuotaID:older.Id, AccountID:account.Id, GroupID:7, AssignedBytes:100, State:model.QuotaAllocationActive}
	newAllocation := model.QuotaAllocation{QuotaID:newer.Id, AccountID:account.Id, GroupID:7, AssignedBytes:100, State:model.QuotaAllocationActive}
	for _, a := range []*model.QuotaAllocation{&oldAllocation,&newAllocation} { if err := db.Create(a).Error; err != nil { t.Fatal(err) } }

	lots := []model.QuotaCreditLot{
		{LotKey:"old-lot-1", QuotaID:older.Id, OwnerUserID:10, AvailableBytes:60, State:model.QuotaLotAvailable, CreatedAt:10},
		{LotKey:"old-lot-2", QuotaID:older.Id, OwnerUserID:10, AvailableBytes:40, State:model.QuotaLotAvailable, CreatedAt:20},
		{LotKey:"new-lot", QuotaID:newer.Id, OwnerUserID:11, AvailableBytes:100, State:model.QuotaLotAvailable, CreatedAt:30},
	}
	for i := range lots { if err := db.Create(&lots[i]).Error; err != nil { t.Fatal(err) } }

	journal := model.CollectorJournal{SourceID:3, GenerationID:4, EventKey:"evt-1", StreamKey:"up", Sequence:1,
		ClientIdentity:account.Email, GroupID:7, Direction:"up", Bytes:150, ObservedAt:now.Unix(), PayloadHash:"hash"}
	batch := model.CollectorBatch{BatchKey:"batch-1", SourceID:3, GenerationID:4, StreamKey:"up",
		FirstSequence:1, LastSequence:1, EventCount:1, CreatedAt:now.Unix(), AppliedAt:now.Unix()}
	checkpoint := model.CollectorCheckpoint{SourceID:3, GenerationID:4, StreamKey:"up", LastSequence:1, SnapshotJSON:"{}", UpdatedAt:now.Unix()}
	mapper := RadiusQuotaEventMapper{DB:db, Now:func() time.Time{return now}}
	got, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey:"radius-test"}, CollectorSourceBatch{
		Batch:batch, Checkpoint:checkpoint, Events:[]model.CollectorJournal{journal},
	})
	if err != nil { t.Fatal(err) }
	if len(got.Events) != 1 || len(got.Events[0].Effects) != 3 { t.Fatalf("expected one event and three split effects, got %+v", got.Events) }
	wantLots := []int{lots[0].Id,lots[1].Id,lots[2].Id}
	wantQuotas := []int{older.Id,older.Id,newer.Id}
	wantBytes := []int64{60,40,50}
	var total int64
	seenKeys := map[string]bool{}
	for i, effect := range got.Events[0].Effects {
		if effect.CreditLotID != wantLots[i] || effect.QuotaID != wantQuotas[i] || effect.DeltaBytes != -wantBytes[i] ||
			effect.AllocationID == 0 || effect.AccountID != account.Id || effect.OwnerUserID == 0 || effect.EntryType != "usage" {
			t.Fatalf("effect %d does not follow oldest quota/lot order: %+v", i, effect)
		}
		if effect.IdempotencyKey == "" || seenKeys[effect.IdempotencyKey] { t.Fatalf("missing or duplicate idempotency key: %+v", effect) }
		seenKeys[effect.IdempotencyKey] = true
		total += -effect.DeltaBytes
	}
	if total != journal.Bytes { t.Fatalf("mapped bytes=%d want %d", total, journal.Bytes) }
	if got.Events[0].Journal.EventKey != journal.EventKey { t.Fatal("mapper changed source journal") }
	if err := CommitQuotaBatch(db, got); err != nil { t.Fatalf("atomic mapper batch commit failed: %v", err) }
	var refreshedAllocations []model.QuotaAllocation
	if err := db.Order("id asc").Find(&refreshedAllocations).Error; err != nil { t.Fatal(err) }
	if len(refreshedAllocations) != 2 || refreshedAllocations[0].ConsumedBytes != 100 || refreshedAllocations[1].ConsumedBytes != 50 {
		t.Fatalf("allocation balances not atomically projected: %+v", refreshedAllocations)
	}
	var refreshedLots []model.QuotaCreditLot
	if err := db.Order("id asc").Find(&refreshedLots).Error; err != nil { t.Fatal(err) }
	if len(refreshedLots) != 3 || refreshedLots[0].AvailableBytes != 0 || refreshedLots[1].AvailableBytes != 0 ||
		refreshedLots[2].AvailableBytes != 50 || refreshedLots[0].ConsumedBytes != 60 ||
		refreshedLots[1].ConsumedBytes != 40 || refreshedLots[2].ConsumedBytes != 50 {
		t.Fatalf("credit lot balances not atomically projected: %+v", refreshedLots)
	}
	var ledgerCount int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil { t.Fatal(err) }
	if ledgerCount != 3 { t.Fatalf("ledger rows=%d want 3", ledgerCount) }
	if err := CommitQuotaBatch(db, got); err != nil { t.Fatalf("idempotent batch replay failed: %v", err) }
	var replayLedgerCount int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&replayLedgerCount).Error; err != nil { t.Fatal(err) }
	if replayLedgerCount != 3 { t.Fatalf("replay duplicated ledger rows: %d", replayLedgerCount) }
}

func TestRadiusQuotaEventMapperRejectsInsufficientSameGroupCredit(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(11000, 0)
	account := model.Account{Email:"short@example.com"}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID:10, Name:"limited", GroupID:7, State:model.QuotaStateActive, CreatedAt:1}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{QuotaID:quota.Id, AccountID:account.Id, GroupID:7, AssignedBytes:20, State:model.QuotaAllocationActive}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{LotKey:"limited-lot", QuotaID:quota.Id, OwnerUserID:10, AvailableBytes:20, State:model.QuotaLotAvailable}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
	journal := model.CollectorJournal{SourceID:3, GenerationID:4, EventKey:"evt-short", StreamKey:"up", Sequence:1,
		ClientIdentity:account.Email, GroupID:7, Direction:"up", Bytes:21, ObservedAt:now.Unix(), PayloadHash:"hash"}
	_, err := (&RadiusQuotaEventMapper{DB:db, Now:func() time.Time{return now}}).MapBatch(context.Background(),
		CollectorSourceDescriptor{}, CollectorSourceBatch{Events:[]model.CollectorJournal{journal}})
	if err == nil { t.Fatal("mapper accepted usage exceeding same-group credit") }
}
