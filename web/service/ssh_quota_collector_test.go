package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type sshQuotaTestMapper struct{}

func (sshQuotaTestMapper) MapBatch(_ context.Context, _ database.CollectorSourceDescriptor, source database.CollectorSourceBatch) (database.QuotaBatchCommit, error) {
	commit := database.QuotaBatchCommit{Batch: source.Batch, Checkpoint: source.Checkpoint}
	for _, event := range source.Events {
		commit.Events = append(commit.Events, database.QuotaBatchEvent{
			Journal: event,
			Ledger: model.QuotaLedgerEntry{
				IdempotencyKey: "ssh-test:" + event.EventKey,
				OwnerUserID: 1, QuotaID: 1, AccountID: 1,
				EntryType: "usage", DeltaBytes: -event.Bytes,
			},
		})
	}
	return commit, nil
}

func openSSHQuotaTestDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(path+"?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=10000"), &gorm.Config{})
	if err != nil { t.Fatal(err) }
	models := []any{
		&model.CollectorSource{}, &model.CollectorGeneration{}, &model.CollectorBatch{},
		&model.CollectorJournal{}, &model.CollectorCheckpoint{}, &model.QuotaLedgerEntry{},
		&model.SSHCollectorPendingBatch{},
	}
	for _, item := range models {
		if err := gdb.AutoMigrate(item); err != nil { t.Fatalf("migrate %T: %v", item, err) }
	}
	return gdb
}

func sshQuotaTestEngine(gdb *gorm.DB, adapter database.CollectorAdapter) *database.CollectorEngine {
	return &database.CollectorEngine{DB: gdb, Adapter: adapter, Mapper: sshQuotaTestMapper{}}
}

func assertSSHQuotaCounts(t *testing.T, gdb *gorm.DB, batches, events, ledgers, checkpoints int64) {
	t.Helper()
	for _, item := range []struct{name string; model any; want int64}{
		{"batches", &model.CollectorBatch{}, batches},
		{"events", &model.CollectorJournal{}, events},
		{"ledgers", &model.QuotaLedgerEntry{}, ledgers},
		{"checkpoints", &model.CollectorCheckpoint{}, checkpoints},
	} {
		var got int64
		if err := gdb.Model(item.model).Count(&got).Error; err != nil { t.Fatal(err) }
		if got != item.want { t.Fatalf("%s=%d want %d", item.name, got, item.want) }
	}
}

func TestSSHQuotaCollectorStagesSourceFactsAndAcknowledgesAfterCommit(t *testing.T) {
	gdb := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh.db"))
	manager := newSshManager()
	acct := manager.acctFor(17, "alice@example.test")
	acct.up.Add(1200)
	acct.down.Add(3400)
	adapter := newSSHQuotaCollectorAdapter(gdb, manager, "boot-stage-test")
	// The legacy projection and quota adapter must observe the same bytes independently.
	legacy := manager.collect()
	if len(legacy) != 1 || legacy[0].Up != 1200 || legacy[0].Down != 3400 {
		t.Fatalf("legacy projection lost SSH bytes: %+v", legacy)
	}
	engine := sshQuotaTestEngine(gdb, adapter)

	if err := engine.IngestOnce(context.Background()); err != nil { t.Fatal(err) }
	assertSSHQuotaCounts(t, gdb, 1, 2, 2, 1)

	var rows []model.CollectorJournal
	if err := gdb.Order("sequence asc").Find(&rows).Error; err != nil { t.Fatal(err) }
	if len(rows) != 2 { t.Fatalf("journal rows=%d want 2", len(rows)) }
	if rows[0].Direction != "up" || rows[0].Bytes != 1200 || rows[1].Direction != "down" || rows[1].Bytes != 3400 {
		t.Fatalf("unexpected source facts: %+v", rows)
	}
	for _, row := range rows {
		if row.ClientIdentity != "alice@example.test" || row.GroupID != 17 || row.PayloadHash == "" || row.PayloadJSON == "" {
			t.Fatalf("incomplete SSH source event: %+v", row)
		}
	}
	var pendingCount int64
	if err := gdb.Model(&model.SSHCollectorPendingBatch{}).Count(&pendingCount).Error; err != nil { t.Fatal(err) }
	if pendingCount != 0 { t.Fatalf("acknowledged source spool rows=%d want 0", pendingCount) }

	if err := engine.IngestOnce(context.Background()); !errors.Is(err, ErrSSHCollectorNoTraffic) {
		t.Fatalf("empty poll error=%v want ErrSSHCollectorNoTraffic", err)
	}
	assertSSHQuotaCounts(t, gdb, 1, 2, 2, 1)
}

func TestSSHQuotaCollectorReplaysCommittedBatchAfterAckFailureAndRestart(t *testing.T) {
	gdb := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh-replay.db"))
	firstManager := newSshManager()
	acct := firstManager.acctFor(23, "bob@example.test")
	acct.up.Add(900)
	acct.down.Add(700)
	first := newSSHQuotaCollectorAdapter(gdb, firstManager, "boot-before-restart")
	first.ackFailure = errors.New("simulated ACK transport failure")
	if err := sshQuotaTestEngine(gdb, first).IngestOnce(context.Background()); !errors.Is(err, database.ErrCollectorAckPending) {
		t.Fatalf("first ingest error=%v want ACK pending", err)
	}
	assertSSHQuotaCounts(t, gdb, 1, 2, 2, 1)
	var pendingBeforeRestart int64
	if err := gdb.Model(&model.SSHCollectorPendingBatch{}).Count(&pendingBeforeRestart).Error; err != nil { t.Fatal(err) }
	if pendingBeforeRestart != 1 { t.Fatalf("pending source spool rows=%d want 1 after ACK failure", pendingBeforeRestart) }

	// Simulate a fresh process: its live counters are empty, but the old generation's
	// immutable source batch remains in SQLite and Descriptor must select that generation.
	restartedManager := newSshManager()
	restarted := newSSHQuotaCollectorAdapter(gdb, restartedManager, "boot-after-restart")
	if err := sshQuotaTestEngine(gdb, restarted).IngestOnce(context.Background()); err != nil { t.Fatal(err) }
	assertSSHQuotaCounts(t, gdb, 1, 2, 2, 1)
	var pendingCount int64
	if err := gdb.Model(&model.SSHCollectorPendingBatch{}).Count(&pendingCount).Error; err != nil { t.Fatal(err) }
	if pendingCount != 0 { t.Fatalf("replayed source spool rows=%d want 0", pendingCount) }
}

func TestSSHQuotaCollectorCrashHelper(t *testing.T) {
	path := os.Getenv("SSH_QUOTA_CRASH_DB")
	if path == "" { return }
	gdb := openSSHQuotaTestDB(t, path)
	manager := newSshManager()
	acct := manager.acctFor(31, "crash@example.test")
	acct.up.Add(111)
	acct.down.Add(222)
	adapter := newSSHQuotaCollectorAdapter(gdb, manager, "boot-crash-child")
	adapter.afterStage = func() { os.Exit(77) }
	_ = sshQuotaTestEngine(gdb, adapter).IngestOnce(context.Background())
	t.Fatal("crash injection did not terminate the child")
}

func TestSSHQuotaCollectorProcessCrashRecoveryFromDurableSourceSpool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ssh-crash.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSSHQuotaCollectorCrashHelper$")
	cmd.Env = append(os.Environ(), "SSH_QUOTA_CRASH_DB="+path)
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 77 {
		t.Fatalf("child did not exit at the durable source-staging boundary: %v", err)
	}

	// A new connection and a new SSH manager recover the staged source batch. The
	// engine commits Journal/Ledger/Checkpoint and only then ACKs the durable spool.
	reopened := openSSHQuotaTestDB(t, path)
	var staged model.SSHCollectorPendingBatch
	if err := reopened.First(&staged).Error; err != nil { t.Fatalf("durable source batch missing after crash: %v", err) }
	restarted := newSSHQuotaCollectorAdapter(reopened, newSshManager(), "boot-crash-parent")
	if err := sshQuotaTestEngine(reopened, restarted).IngestOnce(context.Background()); err != nil { t.Fatal(err) }
	// ACK is idempotent even if the original successful delete is retried.
	if err := restarted.Acknowledge(context.Background(), staged.AckToken); err != nil { t.Fatalf("duplicate ACK failed: %v", err) }
	assertSSHQuotaCounts(t, reopened, 1, 2, 2, 1)

	var batch model.CollectorBatch
	if err := reopened.First(&batch).Error; err != nil { t.Fatal(err) }
	var checkpoint model.CollectorCheckpoint
	if err := reopened.First(&checkpoint).Error; err != nil { t.Fatal(err) }
	if checkpoint.LastSequence != batch.LastSequence || checkpoint.SnapshotJSON == "" {
		t.Fatalf("recovered checkpoint does not match batch: batch=%+v checkpoint=%+v", batch, checkpoint)
	}
	var journals []model.CollectorJournal
	if err := reopened.Order("sequence asc").Find(&journals).Error; err != nil { t.Fatal(err) }
	for _, event := range journals {
		if event.BatchID != batch.Id || event.State != model.CollectorEventApplied { t.Fatalf("recovered event not linked/applied: %+v", event) }
		var ledger model.QuotaLedgerEntry
		if err := reopened.Where("source_event_id = ?", event.Id).First(&ledger).Error; err != nil { t.Fatal(err) }
		if ledger.DeltaBytes != -event.Bytes { t.Fatalf("ledger delta mismatch: event=%+v ledger=%+v", event, ledger) }
	}
	var pendingCount int64
	if err := reopened.Model(&model.SSHCollectorPendingBatch{}).Count(&pendingCount).Error; err != nil { t.Fatal(err) }
	if pendingCount != 0 { t.Fatalf("crash-recovered source spool rows=%d want 0", pendingCount) }
	var integrity string
	if err := reopened.Raw("PRAGMA integrity_check").Scan(&integrity).Error; err != nil { t.Fatal(err) }
	if integrity != "ok" { t.Fatalf("integrity_check=%q", integrity) }
}

func TestSSHQuotaCollectorConcurrentCounterReaders(t *testing.T) {
	manager := newSshManager()
	manager.quotaTracking.Store(true)
	acct := manager.acctFor(41, "race@example.test")
	const workers, iterations = 8, 1000
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				acct.up.Add(1)
				acct.down.Add(2)
			}
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ { manager.collect() }
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_ = manager.snapshotQuotaCounters()
		}
	}()
	wg.Wait()
	if got := acct.up.Load(); got != workers*iterations { t.Fatalf("upload total=%d", got) }
	if got := acct.down.Load(); got != workers*iterations*2 { t.Fatalf("download total=%d", got) }
}

func TestSSHQuotaCollectorBatchSequencesContinueAfterAcknowledgement(t *testing.T) {
	gdb := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh-sequence.db"))
	manager := newSshManager()
	acct := manager.acctFor(51, "sequence@example.test")
	adapter := newSSHQuotaCollectorAdapter(gdb, manager, "boot-sequence")
	engine := sshQuotaTestEngine(gdb, adapter)
	acct.up.Add(10)
	if err := engine.IngestOnce(context.Background()); err != nil { t.Fatal(err) }
	acct.down.Add(20)
	if err := engine.IngestOnce(context.Background()); err != nil { t.Fatal(err) }
	var rows []model.CollectorJournal
	if err := gdb.Order("sequence asc").Find(&rows).Error; err != nil { t.Fatal(err) }
	if len(rows) != 2 || rows[0].Sequence != 1 || rows[1].Sequence != 2 {
		t.Fatalf("SSH sequence did not advance monotonically: %+v", rows)
	}
	var batches int64
	if err := gdb.Model(&model.CollectorBatch{}).Count(&batches).Error; err != nil { t.Fatal(err) }
	if batches != 2 { t.Fatalf("batches=%d want 2", batches) }
}


func TestSSHQuotaCollectorKeepsSameAccountSeparatedByInbound(t *testing.T) {
	gdb := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh-inbounds.db"))
	manager := newSshManager()
	first := manager.acctFor(61, "shared@example.test")
	second := manager.acctFor(62, "shared@example.test")
	first.up.Add(100)
	second.down.Add(200)
	adapter := newSSHQuotaCollectorAdapter(gdb, manager, "boot-inbounds")
	if err := sshQuotaTestEngine(gdb, adapter).IngestOnce(context.Background()); err != nil { t.Fatal(err) }
	var rows []model.CollectorJournal
	if err := gdb.Order("sequence asc").Find(&rows).Error; err != nil { t.Fatal(err) }
	if len(rows) != 2 || rows[0].GroupID != 61 || rows[1].GroupID != 62 ||
		rows[0].ClientIdentity != rows[1].ClientIdentity {
		t.Fatalf("same account was not split by source inbound: %+v", rows)
	}
}
