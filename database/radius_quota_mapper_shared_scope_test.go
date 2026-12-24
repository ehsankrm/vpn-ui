package database

import (
	"context"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestRadiusQuotaEventMapperUsesExplicitSharedQuotaGroupScope(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(24000, 0)
	account := model.Account{Email: "shared-group-mapper@example.test"}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }

	quota := model.Quota{OwnerUserID: 61, Name: "shared-two-groups", GroupID: 0, State: model.QuotaStateActive, CreatedAt: 10}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	for _, groupID := range []int{8, 9} {
		if err := db.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: groupID}).Error; err != nil { t.Fatal(err) }
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, GroupID: 8,
		AssignedBytes: 500, State: model.QuotaAllocationActive}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{LotKey: "shared-group-mapper-lot", QuotaID: quota.Id, OwnerUserID: 61,
		GrantedBytes: 500, AvailableBytes: 500, State: model.QuotaLotAvailable, CreatedAt: 10}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }

	journal := model.CollectorJournal{SourceID: 7, GenerationID: 3, EventKey: "shared-group-event",
		StreamKey: "shared-group-stream", Sequence: 1, ClientIdentity: account.Email,
		GroupID: 9, Direction: "up", Bytes: 125, ObservedAt: now.Unix(), PayloadHash: "shared-group-hash"}
	batch := model.CollectorBatch{BatchKey: "shared-group-mapper-batch", SourceID: 7, GenerationID: 3,
		StreamKey: journal.StreamKey, FirstSequence: 1, LastSequence: 1, EventCount: 1, CreatedAt: now.Unix()}
	checkpoint := model.CollectorCheckpoint{SourceID: 7, GenerationID: 3, StreamKey: journal.StreamKey,
		LastSequence: 1, SnapshotJSON: "{}", UpdatedAt: now.Unix()}

	mapper := RadiusQuotaEventMapper{DB: db, Now: func() time.Time { return now }}
	commit, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey: "radius-shared-group"},
		CollectorSourceBatch{Batch: batch, Checkpoint: checkpoint, Events: []model.CollectorJournal{journal}})
	if err != nil { t.Fatalf("mapper rejected explicitly scoped group: %v", err) }
	if len(commit.Events) != 1 || len(commit.Events[0].Effects) != 1 {
		t.Fatalf("unexpected mapped effects: %+v", commit.Events)
	}
	effect := commit.Events[0].Effects[0]
	if effect.QuotaID != quota.Id || effect.AllocationID != allocation.Id ||
		effect.CreditLotID != lot.Id || effect.OwnerUserID != quota.OwnerUserID ||
		effect.AccountID != account.Id || effect.DeltaBytes != -125 {
		t.Fatalf("mapper did not preserve shared quota ownership/provenance: %+v", effect)
	}
	if err := CommitQuotaBatch(db, commit); err != nil { t.Fatalf("commit scoped-group usage: %v", err) }

	var gotAllocation model.QuotaAllocation
	var gotLot model.QuotaCreditLot
	if err := db.First(&gotAllocation, allocation.Id).Error; err != nil { t.Fatal(err) }
	if err := db.First(&gotLot, lot.Id).Error; err != nil { t.Fatal(err) }
	if gotAllocation.ConsumedBytes != 125 || gotLot.AvailableBytes != 375 || gotLot.ConsumedBytes != 125 {
		t.Fatalf("shared-group debit projection mismatch: allocation=%+v lot=%+v", gotAllocation, gotLot)
	}

	// The same quota must not authorize a group absent from its explicit scope.
	outside := journal
	outside.EventKey = "outside-scope-event"
	outside.GroupID = 10
	if _, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{},
		CollectorSourceBatch{Batch: batch, Checkpoint: checkpoint, Events: []model.CollectorJournal{outside}}); err == nil {
		t.Fatal("mapper accepted a group not present in the quota's explicit scope")
	}
}
