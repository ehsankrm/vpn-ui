package database

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestNftQuotaEventMapperUsesExactGroupAndNftablesLedgerIdentity(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(22000, 0)
	account := model.Account{Email: "nft-mapper@example.test"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{OwnerUserID: 41, Name: "named-group-quota", GroupID: 17, State: model.QuotaStateActive, CreatedAt: 10}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, GroupID: 17, AssignedBytes: 500, State: model.QuotaAllocationActive}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "nft-mapper-lot", QuotaID: quota.Id, OwnerUserID: 41,
		GrantedBytes: 500, AvailableBytes: 500, State: model.QuotaLotAvailable, CreatedAt: 10}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	journal := model.CollectorJournal{SourceID: 8, GenerationID: 9, EventKey: "nft-event-1",
		StreamKey: "nft:cumulative", Sequence: 1, ClientIdentity: account.Email, GroupID: 17,
		Direction: "up", Bytes: 125, ObservedAt: now.Unix(), PayloadHash: "nft-payload-hash"}
	batch := model.CollectorBatch{BatchKey: "nft-batch-1", SourceID: 8, GenerationID: 9,
		StreamKey: "nft:cumulative", FirstSequence: 1, LastSequence: 1, EventCount: 1, CreatedAt: now.Unix()}
	checkpoint := model.CollectorCheckpoint{SourceID: 8, GenerationID: 9, StreamKey: "nft:cumulative",
		LastSequence: 1, SnapshotJSON: `{"version":1,"clients":[]}`, UpdatedAt: now.Unix()}
	mapper := NftQuotaEventMapper{DB: db, Now: func() time.Time { return now }}
	commit, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey: "nft:local"},
		CollectorSourceBatch{Batch: batch, Checkpoint: checkpoint, Events: []model.CollectorJournal{journal}})
	if err != nil {
		t.Fatal(err)
	}
	if len(commit.Events) != 1 || len(commit.Events[0].Effects) != 1 {
		t.Fatalf("unexpected mapped events: %+v", commit.Events)
	}
	effect := commit.Events[0].Effects[0]
	if effect.QuotaID != quota.Id || effect.AllocationID != allocation.Id || effect.CreditLotID != lot.Id ||
		effect.AccountID != account.Id || effect.DeltaBytes != -125 || effect.EntryType != "usage" {
		t.Fatalf("wrong exact-group debit: %+v", effect)
	}
	if effect.IdempotencyKey != "nftables:8:9:nft-event-1:0" {
		t.Fatalf("wrong idempotency key: %s", effect.IdempotencyKey)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(effect.MetadataJSON), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["source"] != "nftables" || metadata["groupId"] != float64(17) {
		t.Fatalf("wrong ledger metadata: %+v", metadata)
	}
	if err := CommitQuotaBatch(db, commit); err != nil {
		t.Fatal(err)
	}
	var updated model.QuotaCreditLot
	if err := db.First(&updated, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if updated.AvailableBytes != 375 || updated.ConsumedBytes != 125 {
		t.Fatalf("wrong projected lot: %+v", updated)
	}
}
