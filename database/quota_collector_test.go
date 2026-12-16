package database

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func quotaTestDB(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil { t.Fatal(err) }
	sqlDB, err := gdb.DB()
	if err != nil { t.Fatal(err) }
	sqlDB.SetMaxOpenConns(8)
	if err := gdb.AutoMigrate(&model.CollectorBatch{}, &model.CollectorJournal{}, &model.CollectorCheckpoint{}, &model.QuotaLedgerEntry{}); err != nil { t.Fatal(err) }
	return gdb
}

func quotaTestInput(batchKey string) QuotaBatchCommit {
	return QuotaBatchCommit{
		Batch: model.CollectorBatch{BatchKey: batchKey, SourceID: 1, GenerationID: 1, StreamKey: "client-a", FirstSequence: 1, LastSequence: 2, EventCount: 2, AppliedAt: time.Now().Unix()},
		Checkpoint: model.CollectorCheckpoint{SourceID: 1, GenerationID: 1, StreamKey: "client-a", LastSequence: 2, SnapshotJSON: "{}", UpdatedAt: time.Now().Unix()},
		Events: []QuotaBatchEvent{
			{Journal: model.CollectorJournal{SourceID: 1, GenerationID: 1, EventKey: batchKey+":1", StreamKey: "client-a", Sequence: 1, Direction: "download", Bytes: 100, PayloadHash: "hash-1"}, Ledger: model.QuotaLedgerEntry{IdempotencyKey: batchKey+":effect:1", OwnerUserID: 7, QuotaID: 9, EntryType: "usage", DeltaBytes: -100}},
			{Journal: model.CollectorJournal{SourceID: 1, GenerationID: 1, EventKey: batchKey+":2", StreamKey: "client-a", Sequence: 2, Direction: "download", Bytes: 200, PayloadHash: "hash-2"}, Ledger: model.QuotaLedgerEntry{IdempotencyKey: batchKey+":effect:2", OwnerUserID: 7, QuotaID: 9, EntryType: "usage", DeltaBytes: -200}},
		},
	}
}

func TestCommitQuotaBatchAtomicRollback(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "atomic.db")+"?_busy_timeout=10000&_journal_mode=WAL")
	err := commitQuotaBatch(gdb, quotaTestInput("rollback"), func() error { return errors.New("injected pre-commit failure") })
	if err == nil { t.Fatal("expected injected failure") }
	assertQuotaCounts(t, gdb, 0, 0, 0, 0)
}

func TestCommitQuotaBatchDatabaseErrorRollback(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "db-error.db")+"?_busy_timeout=10000&_journal_mode=WAL")
	seed := model.QuotaLedgerEntry{IdempotencyKey:"collision:effect:1", OwnerUserID:7, QuotaID:9, EntryType:"usage", DeltaBytes:-1}
	if err := gdb.Create(&seed).Error; err != nil { t.Fatal(err) }
	input := quotaTestInput("collision")
	input.Events[0].Ledger.IdempotencyKey = seed.IdempotencyKey
	if err := CommitQuotaBatch(gdb, input); err == nil { t.Fatal("expected unique-key database error") }
	assertQuotaCounts(t, gdb, 0, 0, 0, 1)
}

func assertQuotaCounts(t *testing.T, gdb *gorm.DB, batches, journals, checkpoints, ledger int64) {
	t.Helper()
	for table, want := range map[string]int64{"collector_batches":batches, "collector_journals":journals, "collector_checkpoints":checkpoints, "quota_ledger_entries":ledger} {
		var got int64
		if err := gdb.Table(table).Count(&got).Error; err != nil { t.Fatal(err) }
		if got != want { t.Fatalf("%s count=%d want=%d", table, got, want) }
	}
}

func TestCommitQuotaBatchRetryIsIdempotent(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "retry.db")+"?_busy_timeout=10000&_journal_mode=WAL")
	input := quotaTestInput("retry")
	if err := CommitQuotaBatch(gdb, input); err != nil { t.Fatal(err) }
	if err := CommitQuotaBatch(gdb, input); err != nil { t.Fatalf("identical retry failed: %v", err) }
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
	input.Events[0].Journal.PayloadHash = "different"
	if err := CommitQuotaBatch(gdb, input); err == nil { t.Fatal("changed retry payload was accepted") }
}

func TestCommitQuotaBatchConcurrentWorkers(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "workers.db")+"?_busy_timeout=10000&_journal_mode=WAL")
	input := quotaTestInput("concurrent")
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			for attempt := 0; attempt < 10; attempt++ {
				err = CommitQuotaBatch(gdb, input)
				if err == nil { return }
				time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs { t.Errorf("worker failed after retries: %v", err) }
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
}

func TestQuotaBatchCrashHelper(t *testing.T) {
	dbPath := os.Getenv("QUOTA_CRASH_DB")
	stage := os.Getenv("QUOTA_CRASH_STAGE")
	if dbPath == "" || stage == "" { return }
	gdb := quotaTestDB(t, dbPath+"?_busy_timeout=10000&_journal_mode=WAL")
	input := quotaTestInput("crash-"+stage)
	_ = commitQuotaBatchWithHook(gdb, input, func(current string) error {
		if current == stage { os.Exit(77) }
		return nil
	})
	t.Fatal("crash injection did not terminate process")
}

func TestCommitQuotaBatchProcessCrashRecovery(t *testing.T) {
	stages := []string{"batch_created", "journal_created", "ledger_created", "journal_applied", "checkpoint_updated", "batch_applied", "before_commit"}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "crash.db")
			gdb := quotaTestDB(t, dbPath+"?_busy_timeout=10000&_journal_mode=WAL")
			cmd := exec.Command(os.Args[0], "-test.run=^TestQuotaBatchCrashHelper$")
			cmd.Env = append(os.Environ(), "QUOTA_CRASH_DB="+dbPath, "QUOTA_CRASH_STAGE="+stage)
			err := cmd.Run()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 77 {
				t.Fatalf("child did not stop at %s: %v", stage, err)
			}
			assertQuotaCounts(t, gdb, 0, 0, 0, 0)
			input := quotaTestInput("crash-"+stage)
			if err := CommitQuotaBatch(gdb, input); err != nil { t.Fatalf("recovery retry failed: %v", err) }
			assertQuotaCounts(t, gdb, 1, 2, 1, 2)
		})
	}
}
