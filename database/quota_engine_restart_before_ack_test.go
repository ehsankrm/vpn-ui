package database

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestCollectorEngineReplaysCommittedBatchAfterDatabaseRestartBeforeAck(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "engine-restart-before-ack.db")
	firstDB := quotaTestDB(t, dbPath)
	descriptor := CollectorSourceDescriptor{
		SourceKey: "restart-engine-source", SourceType: "test", NodeID: 2,
		InstanceKey: "instance-restart", GenerationKey: "generation-restart",
		ProcessIdentity: "process-restart", StreamKey: "client-a",
	}
	if err := firstDB.Create(&model.CollectorSource{
		SourceKey: descriptor.SourceKey, SourceType: descriptor.SourceType,
		NodeID: descriptor.NodeID, InstanceKey: descriptor.InstanceKey,
		State: model.CollectorSourceActive,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := firstDB.Create(&model.CollectorGeneration{
		SourceID: 1, GenerationKey: descriptor.GenerationKey,
		ProcessIdentity: descriptor.ProcessIdentity, State: model.CollectorGenerationOpen,
	}).Error; err != nil {
		t.Fatal(err)
	}

	firstAdapter := &testCollectorAdapter{
		descriptor: descriptor, envelope: testSourceBatch("engine-restart-ack-lost"),
		ackErr: errors.New("simulated source acknowledgement loss"),
	}
	firstEngine := &CollectorEngine{DB: firstDB, Adapter: firstAdapter, Mapper: testCollectorMapper{}}
	if err := firstEngine.IngestOnce(context.Background()); !errors.Is(err, ErrCollectorAckPending) {
		t.Fatalf("first ingest error=%v want ErrCollectorAckPending", err)
	}
	assertQuotaCounts(t, firstDB, 1, 2, 1, 2)
	closeQuotaTestDB(t, firstDB)

	// A new database handle and adapter instance model a process restart. The
	// source redelivers the same unacknowledged batch; the engine must verify
	// the durable commit before acknowledging, without mapping/debiting again.
	reopened := quotaTestDB(t, dbPath)
	defer closeQuotaTestDB(t, reopened)
	restartedAdapter := &testCollectorAdapter{
		descriptor: descriptor, envelope: testSourceBatch("engine-restart-ack-lost"),
	}
	restartedEngine := &CollectorEngine{DB: reopened, Adapter: restartedAdapter, Mapper: testCollectorMapper{}}
	if err := restartedEngine.IngestOnce(context.Background()); err != nil {
		t.Fatalf("restart replay failed: %v", err)
	}
	if restartedAdapter.ackCalls != 1 {
		t.Fatalf("restart ACK calls=%d want 1", restartedAdapter.ackCalls)
	}
	assertQuotaCounts(t, reopened, 1, 2, 1, 2)

	var debitTotal int64
	if err := reopened.Model(&model.QuotaLedgerEntry{}).
		Select("COALESCE(SUM(delta_bytes), 0)").Scan(&debitTotal).Error; err != nil {
		t.Fatal(err)
	}
	if debitTotal != -300 {
		t.Fatalf("restart replay changed debit total: got %d want -300", debitTotal)
	}
	var checkpoint model.CollectorCheckpoint
	if err := reopened.Where("source_id = ? AND generation_id = ? AND stream_key = ?", 1, 1, "client-a").First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.LastSequence != 2 {
		t.Fatalf("checkpoint sequence=%d want 2", checkpoint.LastSequence)
	}
}
