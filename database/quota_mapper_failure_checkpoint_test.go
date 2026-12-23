package database

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestCollectorMapperFailureDoesNotAdvanceCheckpointOrAcknowledge(t *testing.T) {
	db := quotaTestDB(t, filepath.Join(t.TempDir(), "mapper-failure-checkpoint.db"))
	descriptor := CollectorSourceDescriptor{
		SourceKey: "mapper-failure-source", SourceType: "test", NodeID: 3,
		InstanceKey: "instance-mapper", GenerationKey: "generation-mapper",
		ProcessIdentity: "process-mapper", StreamKey: "client-a",
	}
	if err := db.Create(&model.CollectorSource{
		SourceKey: descriptor.SourceKey, SourceType: descriptor.SourceType,
		NodeID: descriptor.NodeID, InstanceKey: descriptor.InstanceKey,
		State: model.CollectorSourceActive,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.CollectorGeneration{
		SourceID: 1, GenerationKey: descriptor.GenerationKey,
		ProcessIdentity: descriptor.ProcessIdentity, State: model.CollectorGenerationOpen,
	}).Error; err != nil {
		t.Fatal(err)
	}
	adapter := &testCollectorAdapter{
		descriptor: descriptor, envelope: testSourceBatch("mapper-failure-retry"),
	}
	engine := &CollectorEngine{DB: db, Adapter: adapter, Mapper: testCollectorMapper{mutate: true}}

	if err := engine.IngestOnce(context.Background()); !errors.Is(err, ErrCollectorAdapterContract) {
		t.Fatalf("mapper failure error=%v want ErrCollectorAdapterContract", err)
	}
	if adapter.ackCalls != 0 {
		t.Fatalf("source ACK calls after mapper failure=%d want 0", adapter.ackCalls)
	}
	assertQuotaCounts(t, db, 0, 0, 0, 0)
	var checkpointCount int64
	if err := db.Model(&model.CollectorCheckpoint{}).Count(&checkpointCount).Error; err != nil {
		t.Fatal(err)
	}
	if checkpointCount != 0 {
		t.Fatalf("checkpoint rows after rejected mapping=%d want 0", checkpointCount)
	}

	// Correct the mapper and retry the still-unacknowledged source batch.
	engine.Mapper = testCollectorMapper{}
	if err := engine.IngestOnce(context.Background()); err != nil {
		t.Fatalf("retry after mapper correction failed: %v", err)
	}
	if adapter.ackCalls != 1 {
		t.Fatalf("source ACK calls after successful retry=%d want 1", adapter.ackCalls)
	}
	assertQuotaCounts(t, db, 1, 2, 1, 2)
	var checkpoint model.CollectorCheckpoint
	if err := db.Where("source_id = ? AND generation_id = ? AND stream_key = ?", 1, 1, "client-a").First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.LastSequence != 2 {
		t.Fatalf("checkpoint sequence after successful retry=%d want 2", checkpoint.LastSequence)
	}
}
