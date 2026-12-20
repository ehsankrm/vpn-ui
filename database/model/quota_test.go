package model

import (
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestQuotaModelsMigrateAndEnforceUniqueKeys(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:quota-models-test?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(
		&CollectorSource{}, &CollectorGeneration{}, &CollectorBatch{},
		&CollectorJournal{}, &CollectorCheckpoint{}, &CollectorReconciliation{}, &Quota{},
		&QuotaCreditLot{}, &QuotaAllocation{}, &QuotaOperation{},
		&QuotaLedgerEntry{}, &QuotaPendingUsage{},
	); err != nil {
		t.Fatalf("migrate quota models: %v", err)
	}

	source := CollectorSource{SourceKey: "xray:node-1", SourceType: "xray"}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	generation := CollectorGeneration{SourceID: source.Id, GenerationKey: "process-1"}
	if err := db.Create(&generation).Error; err != nil {
		t.Fatal(err)
	}
	event := CollectorJournal{SourceID: source.Id, GenerationID: generation.Id, EventKey: "event-1", StreamKey: "client-a", Sequence: 1, Direction: "download", Bytes: 10}
	if err := db.Create(&event).Error; err != nil {
		t.Fatal(err)
	}
	duplicateEvent := event
	duplicateEvent.Id = 0
	duplicateEvent.Sequence = 2
	if err := db.Create(&duplicateEvent).Error; err == nil {
		t.Fatal("duplicate source event identity was accepted")
	}
	duplicateSequence := event
	duplicateSequence.Id = 0
	duplicateSequence.EventKey = "event-2"
	if err := db.Create(&duplicateSequence).Error; err == nil {
		t.Fatal("duplicate source sequence within a stream was accepted")
	}

	quota := Quota{OwnerUserID: 7, Name: "silver"}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := QuotaAllocation{QuotaID: quota.Id, AccountID: 42, AssignedBytes: 100}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	duplicateAllocation := allocation
	duplicateAllocation.Id = 0
	if err := db.Create(&duplicateAllocation).Error; err == nil {
		t.Fatal("duplicate (quota, account) allocation was accepted")
	}

	entry := QuotaLedgerEntry{IdempotencyKey: "usage:event-1:effect-0", QuotaID: quota.Id, OwnerUserID: 7, EntryType: "usage", DeltaBytes: -10}
	if err := db.Create(&entry).Error; err != nil {
		t.Fatal(err)
	}
	duplicateEntry := entry
	duplicateEntry.Id = 0
	if err := db.Create(&duplicateEntry).Error; err == nil {
		t.Fatal("duplicate financial idempotency key was accepted")
	}
	if err := db.Model(&entry).Update("delta_bytes", -20).Error; err == nil {
		t.Fatal("ledger update was accepted")
	}
}

func TestCollectorGenerationIdentityIsScopedAndUnique(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:collector-generation-identity-test?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&CollectorSource{}, &CollectorGeneration{}); err != nil {
		t.Fatal(err)
	}

	var sources []CollectorSource
	for _, key := range []string{"node-a", "node-b"} {
		source := CollectorSource{SourceKey: key, SourceType: "nftables"}
		if err := db.Create(&source).Error; err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	first := CollectorGeneration{SourceID: sources[0].Id, GenerationKey: "boot-a:gen-1", KernelBootID: "boot-a", RulesetIdentity: "rules-a"}
	if err := db.Create(&first).Error; err != nil {
		t.Fatal(err)
	}
	duplicate := first
	duplicate.Id = 0
	if err := db.Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate generation key for one source was accepted")
	}
	otherSource := CollectorGeneration{SourceID: sources[1].Id, GenerationKey: first.GenerationKey, KernelBootID: "boot-a", RulesetIdentity: "rules-a"}
	if err := db.Create(&otherSource).Error; err != nil {
		t.Fatalf("generation key should be scoped to its source: %v", err)
	}
}

func TestCollectorCheckpointIsUniquePerSourceGenerationAndStream(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:collector-checkpoint-identity-test?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&CollectorCheckpoint{}); err != nil {
		t.Fatal(err)
	}

	first := CollectorCheckpoint{SourceID: 1, GenerationID: 7, StreamKey: "client-a", LastSequence: 10}
	if err := db.Create(&first).Error; err != nil {
		t.Fatal(err)
	}
	duplicate := first
	duplicate.Id = 0
	duplicate.LastSequence = 11
	if err := db.Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate checkpoint identity was accepted")
	}
	otherStream := first
	otherStream.Id = 0
	otherStream.StreamKey = "client-b"
	if err := db.Create(&otherStream).Error; err != nil {
		t.Fatalf("independent stream checkpoint was rejected: %v", err)
	}
}
