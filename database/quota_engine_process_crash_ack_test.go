package database

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

type crashAtCollectorAckAdapter struct {
	*testCollectorAdapter
}

func (a *crashAtCollectorAckAdapter) Acknowledge(context.Context, string) error {
	// Exit without running defers or closing SQLite, matching abrupt process loss
	// after the engine has committed but before the source ACK can complete.
	os.Exit(78)
	return nil
}

func TestCollectorEngineCrashAtAckHelper(t *testing.T) {
	dbPath := os.Getenv("QUOTA_ENGINE_CRASH_DB")
	if dbPath == "" {
		return
	}
	db := quotaTestDB(t, dbPath)
	descriptor := CollectorSourceDescriptor{
		SourceKey: "engine-process-crash-source", SourceType: "test", NodeID: 4,
		InstanceKey: "instance-engine-crash", GenerationKey: "generation-engine-crash",
		ProcessIdentity: "process-engine-crash", StreamKey: "client-a",
	}
	if err := db.Create(&model.CollectorSource{
		SourceKey: descriptor.SourceKey, SourceType: descriptor.SourceType, NodeID: descriptor.NodeID,
		InstanceKey: descriptor.InstanceKey, State: model.CollectorSourceActive,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.CollectorGeneration{
		SourceID: 1, GenerationKey: descriptor.GenerationKey,
		ProcessIdentity: descriptor.ProcessIdentity, State: model.CollectorGenerationOpen,
	}).Error; err != nil {
		t.Fatal(err)
	}
	adapter := &crashAtCollectorAckAdapter{testCollectorAdapter: &testCollectorAdapter{
		descriptor: descriptor, envelope: testSourceBatch("engine-process-crash-after-commit"),
	}}
	engine := &CollectorEngine{DB: db, Adapter: adapter, Mapper: testCollectorMapper{}}
	_ = engine.IngestOnce(context.Background())
	t.Fatal("expected abrupt exit inside source acknowledgement")
}

func TestCollectorEngineProcessCrashAfterCommitBeforeAck(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "engine-process-crash.db")
	initial := quotaTestDB(t, dbPath)
	closeQuotaTestDB(t, initial)

	cmd := exec.Command(os.Args[0], "-test.run=^TestCollectorEngineCrashAtAckHelper$")
	cmd.Env = append(os.Environ(), "QUOTA_ENGINE_CRASH_DB="+dbPath)
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 78 {
		t.Fatalf("child did not crash at the ACK boundary: %v", err)
	}

	// The child exited abruptly with an open database handle. Reopen only after
	// process termination to exercise SQLite recovery of the committed batch.
	reopened := quotaTestDB(t, dbPath)
	defer closeQuotaTestDB(t, reopened)
	assertQuotaCounts(t, reopened, 1, 2, 1, 2)

	var debitTotal int64
	if err := reopened.Model(&model.QuotaLedgerEntry{}).
		Select("COALESCE(SUM(delta_bytes), 0)").Scan(&debitTotal).Error; err != nil {
		t.Fatal(err)
	}
	if debitTotal != -300 {
		t.Fatalf("durable debit after process crash=%d want -300", debitTotal)
	}

	descriptor := CollectorSourceDescriptor{
		SourceKey: "engine-process-crash-source", SourceType: "test", NodeID: 4,
		InstanceKey: "instance-engine-crash", GenerationKey: "generation-engine-crash",
		ProcessIdentity: "process-engine-crash", StreamKey: "client-a",
	}
	retryAdapter := &testCollectorAdapter{
		descriptor: descriptor, envelope: testSourceBatch("engine-process-crash-after-commit"),
	}
	retryEngine := &CollectorEngine{DB: reopened, Adapter: retryAdapter, Mapper: testCollectorMapper{}}
	if err := retryEngine.IngestOnce(context.Background()); err != nil {
		t.Fatalf("restart replay after process crash failed: %v", err)
	}
	if retryAdapter.ackCalls != 1 {
		t.Fatalf("source ACK calls after restart=%d want 1", retryAdapter.ackCalls)
	}
	assertQuotaCounts(t, reopened, 1, 2, 1, 2)
	if err := reopened.Model(&model.QuotaLedgerEntry{}).
		Select("COALESCE(SUM(delta_bytes), 0)").Scan(&debitTotal).Error; err != nil {
		t.Fatal(err)
	}
	if debitTotal != -300 {
		t.Fatalf("restart replay duplicated debit: got %d want -300", debitTotal)
	}
}
