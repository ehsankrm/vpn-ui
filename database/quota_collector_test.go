package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func quotaTestDB(t *testing.T, dbPath string) *gorm.DB {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(dbPath+sqliteDSNParams), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(8)
	if err := gdb.AutoMigrate(&model.CollectorSource{}, &model.CollectorGeneration{},
		&model.CollectorBatch{}, &model.CollectorJournal{}, &model.CollectorCheckpoint{},
		&model.CollectorReconciliation{}, &model.CollectorReconciliationDecision{}, &model.QuotaLedgerEntry{}, &model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaAllocation{}, &model.QuotaAllocationSource{}, &model.QuotaCreditLot{}, &model.RadiusRetirementIntent{}, &model.RadiusAllocationFoldSample{}, &model.NftQuotaBinding{}, &model.NftQuotaBindingSession{}); err != nil {
		t.Fatal(err)
	}
	return gdb
}

func closeQuotaTestDB(t *testing.T, gdb *gorm.DB) {
	t.Helper()
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
}

func quotaTestInput(batchKey string) QuotaBatchCommit {
	now := time.Now().Unix()
	return QuotaBatchCommit{
		Batch: model.CollectorBatch{BatchKey: batchKey, SourceID: 1, GenerationID: 1, StreamKey: "client-a",
			FirstSequence: 1, LastSequence: 2, EventCount: 2, CreatedAt: now, AppliedAt: now},
		Checkpoint: model.CollectorCheckpoint{SourceID: 1, GenerationID: 1, StreamKey: "client-a",
			LastSequence: 2, SnapshotJSON: "{\"counter\":300}", UpdatedAt: now},
		Events: []QuotaBatchEvent{
			{Journal: model.CollectorJournal{SourceID: 1, GenerationID: 1, EventKey: batchKey + ":1", StreamKey: "client-a",
				Sequence: 1, Direction: "download", Bytes: 100, PayloadHash: "hash-1", PayloadJSON: "{\"bytes\":100}"},
				Ledger: model.QuotaLedgerEntry{IdempotencyKey: batchKey + ":effect:1", OwnerUserID: 7, QuotaID: 9,
					AccountID: 11, EntryType: "usage", DeltaBytes: -100, MetadataJSON: "{\"sequence\":1}", CreatedAt: now}},
			{Journal: model.CollectorJournal{SourceID: 1, GenerationID: 1, EventKey: batchKey + ":2", StreamKey: "client-a",
				Sequence: 2, Direction: "download", Bytes: 200, PayloadHash: "hash-2", PayloadJSON: "{\"bytes\":200}"},
				Ledger: model.QuotaLedgerEntry{IdempotencyKey: batchKey + ":effect:2", OwnerUserID: 7, QuotaID: 9,
					AccountID: 11, EntryType: "usage", DeltaBytes: -200, MetadataJSON: "{\"sequence\":2}", CreatedAt: now}},
		},
	}
}

func assertQuotaCounts(t *testing.T, gdb *gorm.DB, batches, journals, checkpoints, ledger int64) {
	t.Helper()
	for table, want := range map[string]int64{"collector_batches": batches, "collector_journals": journals,
		"collector_checkpoints": checkpoints, "quota_ledger_entries": ledger} {
		var got int64
		if err := gdb.Table(table).Count(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s count=%d want=%d", table, got, want)
		}
	}
}

func TestQuotaSQLiteProductionPragmas(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "pragmas.db"))
	var journalMode string
	var synchronous, busyTimeout int
	if err := gdb.Raw("PRAGMA journal_mode").Scan(&journalMode).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Raw("PRAGMA synchronous").Scan(&synchronous).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Raw("PRAGMA busy_timeout").Scan(&busyTimeout).Error; err != nil {
		t.Fatal(err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode=%q want wal", journalMode)
	}
	if synchronous != 1 {
		t.Fatalf("synchronous=%d want NORMAL(1)", synchronous)
	}
	if busyTimeout != 10000 {
		t.Fatalf("busy_timeout=%d want 10000", busyTimeout)
	}
}

func TestQuotaBatchCheckpointHashAdditiveMigration(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "old-schema.db")+sqliteDSNParams), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := gdb.Exec(`CREATE TABLE collector_batches (id integer primary key autoincrement, batch_key text not null, source_id integer not null, generation_id integer not null, stream_key text not null default '', first_sequence integer not null default 0, last_sequence integer not null default 0, event_count integer not null default 0, state text not null default 'pending', created_at integer not null default 0, applied_at integer not null default 0)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.AutoMigrate(&model.CollectorBatch{}); err != nil {
		t.Fatal(err)
	}
	if !gdb.Migrator().HasColumn(&model.CollectorBatch{}, "CheckpointHash") {
		t.Fatal("AutoMigrate did not add checkpoint_hash")
	}
	if !gdb.Migrator().HasColumn(&model.CollectorBatch{}, "EffectsHash") {
		t.Fatal("AutoMigrate did not add effects_hash")
	}
}
func TestCommitQuotaBatchAtomicRollback(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "atomic.db"))
	err := commitQuotaBatch(gdb, quotaTestInput("rollback"), func() error { return errors.New("injected pre-commit failure") })
	if err == nil {
		t.Fatal("expected injected failure")
	}
	assertQuotaCounts(t, gdb, 0, 0, 0, 0)
}

func TestCommitQuotaBatchDatabaseErrorRollback(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "db-error.db"))
	seed := model.QuotaLedgerEntry{IdempotencyKey: "collision:effect:1", OwnerUserID: 7, QuotaID: 9, EntryType: "usage", DeltaBytes: -1}
	if err := gdb.Create(&seed).Error; err != nil {
		t.Fatal(err)
	}
	input := quotaTestInput("collision")
	input.Events[0].Ledger.IdempotencyKey = seed.IdempotencyKey
	if err := CommitQuotaBatch(gdb, input); err == nil {
		t.Fatal("expected unique-key database error")
	}
	assertQuotaCounts(t, gdb, 0, 0, 0, 1)
}

func TestCommitQuotaBatchRetryChecksEntirePayload(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "retry.db"))
	input := quotaTestInput("retry")
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatal(err)
	}
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatalf("identical retry failed: %v", err)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)

	cases := []struct {
		name   string
		mutate func(*QuotaBatchCommit)
	}{
		{"journal_payload_hash", func(v *QuotaBatchCommit) { v.Events[0].Journal.PayloadHash = "changed" }},
		{"journal_identity", func(v *QuotaBatchCommit) { v.Events[0].Journal.ClientIdentity = "different-client" }},
		{"ledger_amount", func(v *QuotaBatchCommit) { v.Events[0].Ledger.DeltaBytes = -101 }},
		{"ledger_owner", func(v *QuotaBatchCommit) { v.Events[0].Ledger.OwnerUserID++ }},
		{"ledger_quota", func(v *QuotaBatchCommit) { v.Events[0].Ledger.QuotaID++ }},
		{"ledger_metadata", func(v *QuotaBatchCommit) { v.Events[0].Ledger.MetadataJSON = "different" }},
		{"batch_range", func(v *QuotaBatchCommit) { v.Batch.LastSequence++ }},
		{"checkpoint_snapshot", func(v *QuotaBatchCommit) { v.Checkpoint.SnapshotJSON = `{"counter":999}` }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed := input
			changed.Events = append([]QuotaBatchEvent(nil), input.Events...)
			tc.mutate(&changed)
			if err := CommitQuotaBatch(gdb, changed); err == nil {
				t.Fatal("changed retry payload was accepted")
			}
		})
	}
}

func TestVerifyCommittedCollectorEffectsDetectsFinancialFieldTampering(t *testing.T) {
	columns := []struct {
		name, column string
		text         bool
	}{
		{"operation", "operation_id", false}, {"owner", "owner_user_id", false}, {"quota", "quota_id", false},
		{"credit_lot", "credit_lot_id", false}, {"related_credit_lot", "related_credit_lot_id", false},
		{"allocation", "allocation_id", false}, {"account", "account_id", false}, {"entry_type", "entry_type", true},
		{"amount", "delta_bytes", false}, {"metadata", "metadata_json", true}, {"created_at", "created_at", false},
	}
	for _, tc := range columns {
		t.Run(tc.name, func(t *testing.T) {
			gdb := quotaTestDB(t, filepath.Join(t.TempDir(), tc.name+".db"))
			batchKey := "fingerprint-" + tc.name
			if err := CommitQuotaBatch(gdb, quotaTestInput(batchKey)); err != nil {
				t.Fatal(err)
			}
			var batch model.CollectorBatch
			if err := gdb.Where("batch_key = ?", batchKey).First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			var journals []model.CollectorJournal
			if err := gdb.Where("batch_id = ?", batch.Id).Order("sequence asc").Find(&journals).Error; err != nil {
				t.Fatal(err)
			}
			if len(journals) != 2 {
				t.Fatalf("journals=%d want 2", len(journals))
			}
			var mutation string
			if tc.text {
				mutation = tc.column + " = " + tc.column + " || 'x'"
			} else {
				mutation = tc.column + " = " + tc.column + " + 1"
			}
			if err := gdb.Exec("UPDATE quota_ledger_entries SET "+mutation+" WHERE source_event_id = ?", journals[0].Id).Error; err != nil {
				t.Fatal(err)
			}
			if err := verifyCommittedCollectorEffects(gdb, batch.Id, journals); err == nil {
				t.Fatal("tampered ledger payload passed fingerprint verification")
			}
		})
	}
}

func TestVerifyCommittedCollectorEffectsDetectsMissingAndExtraLedgerRows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *gorm.DB, model.CollectorJournal)
	}{
		{
			name: "missing_ledger_row",
			mutate: func(t *testing.T, db *gorm.DB, journal model.CollectorJournal) {
				if err := db.Exec("DELETE FROM quota_ledger_entries WHERE source_event_id = ?", journal.Id).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "extra_ledger_row",
			mutate: func(t *testing.T, db *gorm.DB, journal model.CollectorJournal) {
				extra := model.QuotaLedgerEntry{
					IdempotencyKey: "extra-financial-effect", SourceEventID: journal.Id,
					OwnerUserID: 7, QuotaID: 9, AccountID: 11,
					EntryType: "usage-adjustment", DeltaBytes: 0,
					MetadataJSON: "{\"unexpected\":true}", CreatedAt: time.Now().Unix(),
				}
				if err := db.Create(&extra).Error; err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := quotaTestDB(t, filepath.Join(t.TempDir(), tc.name+".db"))
			batchKey := "fingerprint-row-integrity-" + tc.name
			if err := CommitQuotaBatch(db, quotaTestInput(batchKey)); err != nil {
				t.Fatal(err)
			}
			var batch model.CollectorBatch
			if err := db.Where("batch_key = ?", batchKey).First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			var journals []model.CollectorJournal
			if err := db.Where("batch_id = ?", batch.Id).Order("sequence asc").Find(&journals).Error; err != nil {
				t.Fatal(err)
			}
			if len(journals) != 2 {
				t.Fatalf("journals=%d want 2", len(journals))
			}
			tc.mutate(t, db, journals[0])
			if err := verifyCommittedCollectorEffects(db, batch.Id, journals); err == nil {
				t.Fatal("modified ledger row set passed financial effects verification")
			}
		})
	}
}

func TestCommitQuotaBatchRetryWithORMGeneratedTimestamps(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "generated-time.db"))
	input := quotaTestInput("generated-time")
	input.Batch.CreatedAt, input.Batch.AppliedAt, input.Checkpoint.UpdatedAt = 0, 0, 0
	for i := range input.Events {
		input.Events[i].Ledger.CreatedAt = 0
	}
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatal(err)
	}
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatalf("retry with omitted audit timestamps failed: %v", err)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
}
func TestCommitQuotaBatchConcurrentIdenticalWorkers(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "workers.db"))
	input := quotaTestInput("concurrent-identical")
	const workers = 8
	var wg sync.WaitGroup
	var successes atomic.Int32
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			for attempt := 0; attempt < 20; attempt++ {
				err = CommitQuotaBatch(gdb, input)
				if err == nil {
					successes.Add(1)
					return
				}
				time.Sleep(time.Duration(attempt+1) * 5 * time.Millisecond)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("worker failed after retry: %v", err)
	}
	if successes.Load() != workers {
		t.Fatalf("successful workers=%d want %d", successes.Load(), workers)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
}

func TestCommitQuotaBatchConcurrentConflictingBatchKey(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "batch-key-race.db"))
	a, b := quotaTestInput("same-batch-key"), quotaTestInput("same-batch-key")
	b.Events[0].Journal.PayloadHash = "other-payload"
	start := make(chan struct{})
	var wg sync.WaitGroup
	var successes atomic.Int32
	for _, input := range []QuotaBatchCommit{a, b} {
		wg.Add(1)
		go func(v QuotaBatchCommit) {
			defer wg.Done()
			<-start
			if CommitQuotaBatch(gdb, v) == nil {
				successes.Add(1)
			}
		}(input)
	}
	close(start)
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatalf("accepted conflicting batch requests=%d want exactly 1", successes.Load())
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
}

func TestCommitQuotaBatchRejectsEventAndIdempotencyKeyReuse(t *testing.T) {
	t.Run("event_key", func(t *testing.T) {
		gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "event-key.db"))
		first := quotaTestInput("event-first")
		if err := CommitQuotaBatch(gdb, first); err != nil {
			t.Fatal(err)
		}
		second := quotaTestInput("event-second")
		second.Batch.StreamKey = "another-stream"
		second.Checkpoint.StreamKey = "another-stream"
		for i := range second.Events {
			second.Events[i].Journal.StreamKey = "another-stream"
			second.Events[i].Journal.EventKey = first.Events[i].Journal.EventKey
		}
		if err := CommitQuotaBatch(gdb, second); err == nil {
			t.Fatal("reused event key was accepted")
		}
		assertQuotaCounts(t, gdb, 1, 2, 1, 2)
	})
	t.Run("idempotency_key", func(t *testing.T) {
		gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "idempotency-key.db"))
		first := quotaTestInput("idem-first")
		if err := CommitQuotaBatch(gdb, first); err != nil {
			t.Fatal(err)
		}
		second := quotaTestInput("idem-second")
		second.Batch.StreamKey = "another-stream"
		second.Checkpoint.StreamKey = "another-stream"
		for i := range second.Events {
			second.Events[i].Journal.StreamKey = "another-stream"
			second.Events[i].Ledger.IdempotencyKey = first.Events[i].Ledger.IdempotencyKey
		}
		if err := CommitQuotaBatch(gdb, second); err == nil {
			t.Fatal("reused idempotency key was accepted")
		}
		assertQuotaCounts(t, gdb, 1, 2, 1, 2)
	})
}

func runTwoCompetingBatches(t *testing.T, gdb *gorm.DB, a, b QuotaBatchCommit) int32 {
	t.Helper()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var successes atomic.Int32
	for _, input := range []QuotaBatchCommit{a, b} {
		wg.Add(1)
		go func(v QuotaBatchCommit) {
			defer wg.Done()
			<-start
			if CommitQuotaBatch(gdb, v) == nil {
				successes.Add(1)
			}
		}(input)
	}
	close(start)
	wg.Wait()
	return successes.Load()
}

func TestCommitQuotaBatchConcurrentEventKeyCollision(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "event-key-race.db"))
	a, b := quotaTestInput("event-race-a"), quotaTestInput("event-race-b")
	b.Batch.StreamKey, b.Checkpoint.StreamKey = "stream-b", "stream-b"
	for i := range a.Events {
		a.Events[i].Journal.StreamKey = "stream-a"
		b.Events[i].Journal.StreamKey = "stream-b"
		b.Events[i].Journal.EventKey = a.Events[i].Journal.EventKey
	}
	if n := runTwoCompetingBatches(t, gdb, a, b); n != 1 {
		t.Fatalf("accepted competing duplicate EventKey requests=%d want 1", n)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
}

func TestCommitQuotaBatchConcurrentIdempotencyKeyCollision(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "idempotency-key-race.db"))
	a, b := quotaTestInput("idem-race-a"), quotaTestInput("idem-race-b")
	b.Batch.StreamKey, b.Checkpoint.StreamKey = "stream-b", "stream-b"
	for i := range a.Events {
		a.Events[i].Journal.StreamKey = "stream-a"
		b.Events[i].Journal.StreamKey = "stream-b"
		b.Events[i].Ledger.IdempotencyKey = a.Events[i].Ledger.IdempotencyKey
	}
	if n := runTwoCompetingBatches(t, gdb, a, b); n != 1 {
		t.Fatalf("accepted competing duplicate IdempotencyKey requests=%d want 1", n)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
}
func TestCommitQuotaBatchConcurrentSequenceOverlap(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "sequence-race.db"))
	a, b := quotaTestInput("sequence-a"), quotaTestInput("sequence-b")
	for _, v := range []*QuotaBatchCommit{&a, &b} {
		v.Batch.FirstSequence, v.Batch.LastSequence = 3, 4
		v.Checkpoint.LastSequence = 4
		for i := range v.Events {
			v.Events[i].Journal.Sequence += 2
		}
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var successes atomic.Int32
	for _, input := range []QuotaBatchCommit{a, b} {
		wg.Add(1)
		go func(v QuotaBatchCommit) {
			defer wg.Done()
			<-start
			if CommitQuotaBatch(gdb, v) == nil {
				successes.Add(1)
			}
		}(input)
	}
	close(start)
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatalf("accepted overlapping sequence batches=%d want exactly 1", successes.Load())
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
}

type testCollectorAdapter struct {
	descriptor CollectorSourceDescriptor
	envelope   CollectorSourceBatch
	ackErr     error
	ackCalls   int
	mismatch   bool
}

func (a *testCollectorAdapter) Descriptor() CollectorSourceDescriptor { return a.descriptor }
func (a *testCollectorAdapter) FetchBatch(_ context.Context, cursor CollectorCursor) (CollectorSourceBatch, error) {
	v := a.envelope
	v.Batch.SourceID, v.Batch.GenerationID, v.Batch.StreamKey = cursor.SourceID, cursor.GenerationID, cursor.StreamKey
	if a.mismatch {
		v.Batch.SourceID++
	}
	v.Checkpoint.SourceID, v.Checkpoint.GenerationID, v.Checkpoint.StreamKey = cursor.SourceID, cursor.GenerationID, cursor.StreamKey
	for i := range v.Events {
		v.Events[i].SourceID, v.Events[i].GenerationID, v.Events[i].StreamKey = cursor.SourceID, cursor.GenerationID, cursor.StreamKey
	}
	return v, nil
}
func (a *testCollectorAdapter) Acknowledge(_ context.Context, token string) error {
	a.ackCalls++
	if token == "" {
		return errors.New("missing token")
	}
	return a.ackErr
}

type testCollectorMapper struct{ mutate bool }

func (m testCollectorMapper) MapBatch(_ context.Context, _ CollectorSourceDescriptor, source CollectorSourceBatch) (QuotaBatchCommit, error) {
	commit := QuotaBatchCommit{Batch: source.Batch, Checkpoint: source.Checkpoint}
	for i, journal := range source.Events {
		if m.mutate && i == 0 {
			journal.PayloadHash = "mapper-tampered"
		}
		commit.Events = append(commit.Events, QuotaBatchEvent{Journal: journal, Ledger: model.QuotaLedgerEntry{
			IdempotencyKey: fmt.Sprintf("%s:effect:%d", source.Batch.BatchKey, i+1), OwnerUserID: 7, QuotaID: 9, AccountID: 11,
			EntryType: "usage", DeltaBytes: -journal.Bytes, MetadataJSON: fmt.Sprintf(`{"sequence":%d}`, i+1), CreatedAt: source.Batch.CreatedAt,
		}})
	}
	return commit, nil
}

func testSourceBatch(batchKey string) CollectorSourceBatch {
	input := quotaTestInput(batchKey)
	source := CollectorSourceBatch{Batch: input.Batch, Checkpoint: input.Checkpoint, AckToken: "opaque-ack"}
	for _, event := range input.Events {
		source.Events = append(source.Events, event.Journal)
	}
	return source
}

func TestCollectorEngineCommitsBeforeAckAndReplaysAfterAckFailure(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "adapter.db"))
	adapter := &testCollectorAdapter{descriptor: CollectorSourceDescriptor{SourceKey: "test-source", SourceType: "test", NodeID: 2,
		InstanceKey: "instance-1", GenerationKey: "generation-1", ProcessIdentity: "pid-1", StreamKey: "client-a"},
		envelope: testSourceBatch("adapter-batch"), ackErr: errors.New("source temporarily unavailable")}
	if err := gdb.Create(&model.CollectorSource{SourceKey: "test-source", SourceType: "test", NodeID: 2, InstanceKey: "instance-1", State: model.CollectorSourceActive}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&model.CollectorGeneration{SourceID: 1, GenerationKey: "generation-1", ProcessIdentity: "pid-1", State: model.CollectorGenerationOpen}).Error; err != nil {
		t.Fatal(err)
	}
	engine := CollectorEngine{DB: gdb, Adapter: adapter, Mapper: testCollectorMapper{}}
	if err := engine.IngestOnce(context.Background()); !errors.Is(err, ErrCollectorAckPending) {
		t.Fatalf("first ingest error=%v want ack pending", err)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
	adapter.ackErr = nil
	if err := engine.IngestOnce(context.Background()); err != nil {
		t.Fatalf("replayed ingest failed: %v", err)
	}
	if adapter.ackCalls != 2 {
		t.Fatalf("ack calls=%d want 2", adapter.ackCalls)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
}

func TestCollectorEngineRecordsLegacyBatchReconciliationAndRefusesAck(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "legacy-reconciliation.db"))
	adapter := &testCollectorAdapter{
		descriptor: CollectorSourceDescriptor{SourceKey: "legacy-source", SourceType: "test", NodeID: 2,
			InstanceKey: "instance-1", GenerationKey: "legacy-generation", ProcessIdentity: "pid-legacy", StreamKey: "client-a"},
		envelope: testSourceBatch("legacy-batch"), ackErr: errors.New("simulate lost ACK"),
	}
	if err := gdb.Create(&model.CollectorSource{SourceKey: "legacy-source", SourceType: "test", NodeID: 2, InstanceKey: "instance-1", State: model.CollectorSourceActive}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&model.CollectorGeneration{SourceID: 1, GenerationKey: "legacy-generation", ProcessIdentity: "pid-legacy", State: model.CollectorGenerationOpen}).Error; err != nil {
		t.Fatal(err)
	}
	engine := CollectorEngine{DB: gdb, Adapter: adapter, Mapper: testCollectorMapper{}}
	if err := engine.IngestOnce(context.Background()); !errors.Is(err, ErrCollectorAckPending) {
		t.Fatalf("initial ingest error=%v want ACK pending", err)
	}
	var batch model.CollectorBatch
	if err := gdb.Where("batch_key = ?", "legacy-batch").First(&batch).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Model(&model.CollectorBatch{}).Where("id = ?", batch.Id).Update("effects_hash", "").Error; err != nil {
		t.Fatal(err)
	}
	adapter.ackErr = nil
	beforeAckCalls := adapter.ackCalls
	for attempt := 0; attempt < 2; attempt++ {
		err := engine.IngestOnce(context.Background())
		if !errors.Is(err, ErrCollectorLegacyEffectsHash) {
			t.Fatalf("replay attempt %d error=%v want legacy effects hash error", attempt+1, err)
		}
	}
	if adapter.ackCalls != beforeAckCalls {
		t.Fatalf("source ACK attempted for legacy batch: before=%d after=%d", beforeAckCalls, adapter.ackCalls)
	}
	var reconciliations []model.CollectorReconciliation
	if err := gdb.Where("reconciliation_key = ?", fmt.Sprintf("legacy-effects-hash:batch:%d", batch.Id)).Find(&reconciliations).Error; err != nil {
		t.Fatal(err)
	}
	if len(reconciliations) != 1 {
		t.Fatalf("reconciliation records=%d want exactly 1", len(reconciliations))
	}
	record := reconciliations[0]
	if record.State != "open" || record.SourceID != batch.SourceID || record.GenerationID != batch.GenerationID ||
		record.StreamKey != batch.StreamKey || record.ExpectedFromSequence != batch.FirstSequence ||
		record.ExpectedToSequence != batch.LastSequence {
		t.Fatalf("reconciliation record does not preserve batch identity/range: %+v", record)
	}
	if !strings.Contains(record.DetailsJSON, "\"financialMutation\":false") {
		t.Fatalf("reconciliation details imply financial mutation or omit no-mutation marker: %s", record.DetailsJSON)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
}

func TestCollectorEngineRefusesAckWhenCommittedLedgerIsCorrupt(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
		args []any
	}{
		{name: "missing_effect", sql: "DELETE FROM quota_ledger_entries WHERE source_event_id = ?", args: []any{1}},
		{name: "wrong_amount", sql: "UPDATE quota_ledger_entries SET delta_bytes = ? WHERE source_event_id = ?", args: []any{-99, 1}},
		{name: "journal_not_applied", sql: "UPDATE collector_journals SET state = ? WHERE id = ?", args: []any{model.CollectorEventPending, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "corrupt-replay.db"))
			adapter := &testCollectorAdapter{
				descriptor: CollectorSourceDescriptor{SourceKey: "replay-source", SourceType: "test", NodeID: 2,
					InstanceKey: "instance-1", GenerationKey: "replay-generation", ProcessIdentity: "pid-replay", StreamKey: "client-a"},
				envelope: testSourceBatch("corrupt-replay"), ackErr: errors.New("simulate lost ACK"),
			}
			if err := gdb.Create(&model.CollectorSource{SourceKey: "replay-source", SourceType: "test", NodeID: 2, InstanceKey: "instance-1", State: model.CollectorSourceActive}).Error; err != nil {
				t.Fatal(err)
			}
			if err := gdb.Create(&model.CollectorGeneration{SourceID: 1, GenerationKey: "replay-generation", ProcessIdentity: "pid-replay", State: model.CollectorGenerationOpen}).Error; err != nil {
				t.Fatal(err)
			}
			engine := CollectorEngine{DB: gdb, Adapter: adapter, Mapper: testCollectorMapper{}}
			if err := engine.IngestOnce(context.Background()); !errors.Is(err, ErrCollectorAckPending) {
				t.Fatalf("first ingest error=%v", err)
			}
			if err := gdb.Exec(tc.sql, tc.args...).Error; err != nil {
				t.Fatal(err)
			}
			adapter.ackErr = nil
			before := adapter.ackCalls
			if err := engine.IngestOnce(context.Background()); err == nil {
				t.Fatal("corrupt committed ledger was accepted")
			}
			if adapter.ackCalls != before {
				t.Fatalf("source ACK attempted despite corrupt ledger: before=%d after=%d", before, adapter.ackCalls)
			}
		})
	}
}

func TestCollectorEngineRejectsMismatchedAdapterIdentity(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "adapter-mismatch.db"))
	adapter := &testCollectorAdapter{descriptor: CollectorSourceDescriptor{SourceKey: "source-a", SourceType: "test", GenerationKey: "gen-a", ProcessIdentity: "pid-a", StreamKey: "stream-a"},
		envelope: testSourceBatch("bad-adapter"), mismatch: true}
	if err := gdb.Create(&model.CollectorSource{SourceKey: "source-a", SourceType: "test", State: model.CollectorSourceActive}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&model.CollectorGeneration{SourceID: 1, GenerationKey: "gen-a", ProcessIdentity: "pid-a", State: model.CollectorGenerationOpen}).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&CollectorEngine{DB: gdb, Adapter: adapter, Mapper: testCollectorMapper{}}).IngestOnce(context.Background()); !errors.Is(err, ErrCollectorAdapterContract) {
		t.Fatalf("error=%v want adapter contract violation", err)
	}
	assertQuotaCounts(t, gdb, 0, 0, 0, 0)
}

func TestCollectorEngineRejectsMapperChangingSourceFacts(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "mapper-tamper.db"))
	adapter := &testCollectorAdapter{descriptor: CollectorSourceDescriptor{SourceKey: "source-b", SourceType: "test", GenerationKey: "gen-b", ProcessIdentity: "pid-b", StreamKey: "client-a"},
		envelope: testSourceBatch("mapper-tamper")}
	if err := gdb.Create(&model.CollectorSource{SourceKey: "source-b", SourceType: "test", State: model.CollectorSourceActive}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&model.CollectorGeneration{SourceID: 1, GenerationKey: "gen-b", ProcessIdentity: "pid-b", State: model.CollectorGenerationOpen}).Error; err != nil {
		t.Fatal(err)
	}
	engine := CollectorEngine{DB: gdb, Adapter: adapter, Mapper: testCollectorMapper{mutate: true}}
	if err := engine.IngestOnce(context.Background()); !errors.Is(err, ErrCollectorAdapterContract) {
		t.Fatalf("error=%v want mapper contract violation", err)
	}
	assertQuotaCounts(t, gdb, 0, 0, 0, 0)
}
func TestQuotaBatchCrashHelper(t *testing.T) {
	dbPath, stage := os.Getenv("QUOTA_CRASH_DB"), os.Getenv("QUOTA_CRASH_STAGE")
	if dbPath == "" || stage == "" {
		return
	}
	gdb := quotaTestDB(t, dbPath)
	_ = commitQuotaBatchWithHook(gdb, quotaTestInput("crash-"+stage), func(current string) error {
		if current == stage {
			os.Exit(77)
		}
		return nil
	})
	t.Fatal("crash injection did not terminate process")
}

func assertQuotaGraph(t *testing.T, gdb *gorm.DB) {
	t.Helper()
	var batch model.CollectorBatch
	if err := gdb.Where("batch_key = ?", "crash-retry").First(&batch).Error; err != nil {
		t.Fatal(err)
	}
	if batch.State != model.CollectorBatchApplied || batch.EventCount != 2 || batch.FirstSequence != 1 || batch.LastSequence != 2 {
		t.Fatalf("invalid recovered batch: %+v", batch)
	}
	var journals []model.CollectorJournal
	if err := gdb.Where("batch_id = ?", batch.Id).Order("sequence").Find(&journals).Error; err != nil {
		t.Fatal(err)
	}
	if len(journals) != 2 {
		t.Fatalf("journals=%d want 2", len(journals))
	}
	var totalLedger int64
	for i, journal := range journals {
		if journal.State != model.CollectorEventApplied || journal.BatchID != batch.Id ||
			journal.SourceID != batch.SourceID || journal.GenerationID != batch.GenerationID ||
			journal.StreamKey != batch.StreamKey || journal.Sequence != int64(i+1) {
			t.Fatalf("journal %d inconsistent with batch: %+v", i, journal)
		}
		var ledger model.QuotaLedgerEntry
		if err := gdb.Where("source_event_id = ?", journal.Id).First(&ledger).Error; err != nil {
			t.Fatal(err)
		}
		if ledger.DeltaBytes != -journal.Bytes || ledger.IdempotencyKey != fmt.Sprintf("crash-retry:effect:%d", i+1) {
			t.Fatalf("ledger does not match journal %d: %+v", i, ledger)
		}
		totalLedger++
	}
	if totalLedger != 2 {
		t.Fatalf("ledger count=%d want 2", totalLedger)
	}
	var checkpoint model.CollectorCheckpoint
	if err := gdb.Where("source_id = ? AND generation_id = ? AND stream_key = ?",
		batch.SourceID, batch.GenerationID, batch.StreamKey).First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.LastSequence != batch.LastSequence || checkpoint.SnapshotJSON != "{\"counter\":300}" {
		t.Fatalf("checkpoint inconsistent with batch: %+v", checkpoint)
	}
	var integrity string
	if err := gdb.Raw("PRAGMA integrity_check").Scan(&integrity).Error; err != nil {
		t.Fatal(err)
	}
	if integrity != "ok" {
		t.Fatalf("integrity_check=%q", integrity)
	}
}

func TestCommitQuotaBatchProcessCrashRecovery(t *testing.T) {
	stages := []string{"batch_created", "journal_created", "ledger_created", "journal_applied",
		"checkpoint_updated", "batch_applied", "before_commit"}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "crash.db")
			initial := quotaTestDB(t, dbPath)
			closeQuotaTestDB(t, initial)
			cmd := exec.Command(os.Args[0], "-test.run=^TestQuotaBatchCrashHelper$")
			cmd.Env = append(os.Environ(), "QUOTA_CRASH_DB="+dbPath, "QUOTA_CRASH_STAGE="+stage)
			err := cmd.Run()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 77 {
				t.Fatalf("child did not stop at %s: %v", stage, err)
			}
			// Re-open only after the crashed process is gone; this exercises SQLite WAL recovery.
			reopened := quotaTestDB(t, dbPath)
			assertQuotaCounts(t, reopened, 0, 0, 0, 0)
			retry := quotaTestInput("crash-retry")
			if err := CommitQuotaBatch(reopened, retry); err != nil {
				t.Fatalf("post-restart retry failed: %v", err)
			}
			assertQuotaCounts(t, reopened, 1, 2, 1, 2)
			assertQuotaGraph(t, reopened)
		})
	}
}

func seedRadiusQuotaUsageProjection(t *testing.T, gdb *gorm.DB, allocationBytes, lotBytes int64) (model.QuotaAllocation, model.QuotaCreditLot) {
	t.Helper()
	quota := model.Quota{OwnerUserID: 7, Name: "radius-projection", GroupID: 8, State: "active"}
	if err := gdb.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: 11, GroupID: 8,
		AssignedBytes: allocationBytes, State: "active"}
	if err := gdb.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "radius-projection-lot", QuotaID: quota.Id, OwnerUserID: 7,
		GrantedBytes: lotBytes, AvailableBytes: lotBytes, State: "available"}
	if err := gdb.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	return allocation, lot
}

func radiusProjectionBatch(batchKey string, allocation model.QuotaAllocation, lot model.QuotaCreditLot) QuotaBatchCommit {
	input := quotaTestInput(batchKey)
	for i := range input.Events {
		input.Events[i].Journal.GroupID = 8
		input.Events[i].Journal.Direction = []string{"upload", "download"}[i]
		input.Events[i].Ledger.QuotaID = allocation.QuotaID
		input.Events[i].Ledger.AllocationID = allocation.Id
		input.Events[i].Ledger.CreditLotID = lot.Id
	}
	return input
}

func TestCommitQuotaBatchAppliesRadiusQuotaProjectionsAtomicallyAndIdempotently(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-projection.db"))
	allocation, lot := seedRadiusQuotaUsageProjection(t, gdb, 1000, 1000)
	input := radiusProjectionBatch("radius-projection-success", allocation, lot)
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatal(err)
	}
	var gotAllocation model.QuotaAllocation
	var gotLot model.QuotaCreditLot
	if err := gdb.First(&gotAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.First(&gotLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAllocation.ConsumedBytes != 300 || gotLot.AvailableBytes != 700 || gotLot.ConsumedBytes != 300 {
		t.Fatalf("unexpected projections: allocation=%+v lot=%+v", gotAllocation, gotLot)
	}
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if err := gdb.First(&gotAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.First(&gotLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAllocation.ConsumedBytes != 300 || gotLot.AvailableBytes != 700 || gotLot.ConsumedBytes != 300 {
		t.Fatalf("retry double-applied projections: allocation=%+v lot=%+v", gotAllocation, gotLot)
	}
}

func TestCommitQuotaBatchMarksExactlyDepletedRadiusBalancesExhausted(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-projection-exhausted.db"))
	allocation, lot := seedRadiusQuotaUsageProjection(t, gdb, 300, 300)
	input := radiusProjectionBatch("radius-projection-exhausted", allocation, lot)
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatal(err)
	}
	var gotAllocation model.QuotaAllocation
	var gotLot model.QuotaCreditLot
	if err := gdb.First(&gotAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.First(&gotLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAllocation.ConsumedBytes != 300 || gotAllocation.State != model.QuotaAllocationExhausted {
		t.Fatalf("allocation not exhausted at zero remaining: %+v", gotAllocation)
	}
	if gotLot.AvailableBytes != 0 || gotLot.ConsumedBytes != 300 || gotLot.State != model.QuotaLotExhausted {
		t.Fatalf("credit lot not exhausted at zero balance: %+v", gotLot)
	}
}

func TestCommitQuotaBatchRejectsOverflowingRadiusUsageAggregate(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-projection-overflow.db"))
	allocation, lot := seedRadiusQuotaUsageProjection(t, gdb, int64(^uint64(0)>>1), int64(^uint64(0)>>1))
	input := radiusProjectionBatch("radius-projection-overflow", allocation, lot)
	input.Events[0].Journal.Bytes = int64(^uint64(0) >> 1)
	input.Events[0].Ledger.DeltaBytes = -input.Events[0].Journal.Bytes
	input.Events[1].Journal.Bytes = 1
	input.Events[1].Ledger.DeltaBytes = -1
	if err := CommitQuotaBatch(gdb, input); !errors.Is(err, ErrRadiusQuotaUsageProjection) {
		t.Fatalf("error=%v want ErrRadiusQuotaUsageProjection", err)
	}
	assertQuotaCounts(t, gdb, 0, 0, 0, 0)
	var gotAllocation model.QuotaAllocation
	var gotLot model.QuotaCreditLot
	if err := gdb.First(&gotAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.First(&gotLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAllocation.ConsumedBytes != 0 || gotLot.AvailableBytes != int64(^uint64(0)>>1) || gotLot.ConsumedBytes != 0 {
		t.Fatalf("overflowing transaction changed projections: allocation=%+v lot=%+v", gotAllocation, gotLot)
	}
}

func TestCommitQuotaBatchRejectsInsufficientRadiusProjectionWithoutPartialCommit(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-projection-insufficient.db"))
	allocation, lot := seedRadiusQuotaUsageProjection(t, gdb, 1000, 250)
	input := radiusProjectionBatch("radius-projection-insufficient", allocation, lot)
	if err := CommitQuotaBatch(gdb, input); !errors.Is(err, ErrRadiusQuotaUsageProjection) {
		t.Fatalf("error=%v want ErrRadiusQuotaUsageProjection", err)
	}
	assertQuotaCounts(t, gdb, 0, 0, 0, 0)
	var gotAllocation model.QuotaAllocation
	var gotLot model.QuotaCreditLot
	if err := gdb.First(&gotAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.First(&gotLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAllocation.ConsumedBytes != 0 || gotLot.AvailableBytes != 250 || gotLot.ConsumedBytes != 0 {
		t.Fatalf("failed transaction changed projections: allocation=%+v lot=%+v", gotAllocation, gotLot)
	}
}

func TestCommitQuotaBatchRejectsPerEventRadiusAllocationMismatch(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-projection-account-mismatch.db"))
	allocation, lot := seedRadiusQuotaUsageProjection(t, gdb, 1000, 1000)
	input := radiusProjectionBatch("radius-projection-account-mismatch", allocation, lot)
	input.Events[1].Ledger.AccountID = allocation.AccountID + 1
	if err := CommitQuotaBatch(gdb, input); !errors.Is(err, ErrRadiusQuotaUsageProjection) {
		t.Fatalf("error=%v want ErrRadiusQuotaUsageProjection", err)
	}
	assertQuotaCounts(t, gdb, 0, 0, 0, 0)
}

func TestCommitQuotaBatchRejectsRadiusProjectionGroupMismatch(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-projection-group.db"))
	allocation, lot := seedRadiusQuotaUsageProjection(t, gdb, 1000, 1000)
	input := radiusProjectionBatch("radius-projection-group", allocation, lot)
	input.Events[1].Journal.GroupID = 9
	if err := CommitQuotaBatch(gdb, input); !errors.Is(err, ErrRadiusQuotaUsageProjection) {
		t.Fatalf("error=%v want ErrRadiusQuotaUsageProjection", err)
	}
	assertQuotaCounts(t, gdb, 0, 0, 0, 0)
}

func TestCommitQuotaBatchAppliesSharedQuotaAcrossExplicitGroupScopes(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-projection-multi-group.db"))
	quota := model.Quota{OwnerUserID: 7, Name: "shared-groups", GroupID: 0, State: model.QuotaStateActive}
	if err := gdb.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{8, 9} {
		if err := gdb.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: groupID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: 11, GroupID: 8, AssignedBytes: 1000, State: model.QuotaAllocationActive}
	if err := gdb.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "shared-groups-lot", QuotaID: quota.Id, OwnerUserID: 7, GrantedBytes: 1000, AvailableBytes: 1000, State: model.QuotaLotAvailable}
	if err := gdb.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	input := radiusProjectionBatch("radius-projection-multi-group", allocation, lot)
	for i := range input.Events {
		input.Events[i].Journal.GroupID = 9
	}
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatalf("valid scoped group traffic rejected: %v", err)
	}
	var gotAllocation model.QuotaAllocation
	var gotLot model.QuotaCreditLot
	if err := gdb.First(&gotAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.First(&gotLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAllocation.ConsumedBytes != 300 || gotLot.AvailableBytes != 700 || gotLot.ConsumedBytes != 300 {
		t.Fatalf("shared quota debit projections incorrect: allocation=%+v lot=%+v", gotAllocation, gotLot)
	}
}

func TestCommitQuotaBatchRejectsGroupOutsideExplicitQuotaScope(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-projection-multi-group-reject.db"))
	quota := model.Quota{OwnerUserID: 7, Name: "scoped-only", GroupID: 0, State: model.QuotaStateActive}
	if err := gdb.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: 8}).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: 11, GroupID: 0, AssignedBytes: 1000, State: model.QuotaAllocationActive}
	if err := gdb.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "scoped-only-lot", QuotaID: quota.Id, OwnerUserID: 7, GrantedBytes: 1000, AvailableBytes: 1000, State: model.QuotaLotAvailable}
	if err := gdb.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	input := radiusProjectionBatch("radius-projection-multi-group-reject", allocation, lot)
	for i := range input.Events {
		input.Events[i].Journal.GroupID = 9
	}
	if err := CommitQuotaBatch(gdb, input); !errors.Is(err, ErrRadiusQuotaUsageProjection) {
		t.Fatalf("error=%v want ErrRadiusQuotaUsageProjection", err)
	}
	assertQuotaCounts(t, gdb, 0, 0, 0, 0)
}

func TestCommitQuotaBatchSplitsOneSourceEventAcrossMultipleQuotaEffects(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-multi-effect.db"))
	makeQuota := func(name string, amount int64) (model.QuotaAllocation, model.QuotaCreditLot) {
		t.Helper()
		quota := model.Quota{OwnerUserID: 7, Name: name, GroupID: 8, State: model.QuotaStateActive}
		if err := gdb.Create(&quota).Error; err != nil {
			t.Fatal(err)
		}
		allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: 11, GroupID: 8, AssignedBytes: amount, State: model.QuotaAllocationActive}
		if err := gdb.Create(&allocation).Error; err != nil {
			t.Fatal(err)
		}
		lot := model.QuotaCreditLot{LotKey: name + "-lot", QuotaID: quota.Id, OwnerUserID: 7, GrantedBytes: amount, AvailableBytes: amount, State: model.QuotaLotAvailable}
		if err := gdb.Create(&lot).Error; err != nil {
			t.Fatal(err)
		}
		return allocation, lot
	}
	firstAllocation, firstLot := makeQuota("split-oldest", 100)
	secondAllocation, secondLot := makeQuota("split-next", 200)

	input := quotaTestInput("radius-multi-effect")
	input.Events = input.Events[:1]
	input.Batch.EventCount, input.Batch.LastSequence = 1, 1
	input.Checkpoint.LastSequence = 1
	input.Events[0].Journal.GroupID = 8
	input.Events[0].Journal.Bytes = 300
	input.Events[0].Ledger = model.QuotaLedgerEntry{}
	input.Events[0].Effects = []model.QuotaLedgerEntry{
		{IdempotencyKey: "radius-multi-effect:part:1", OwnerUserID: 7, QuotaID: firstAllocation.QuotaID,
			AllocationID: firstAllocation.Id, CreditLotID: firstLot.Id, AccountID: 11, EntryType: "usage", DeltaBytes: -100},
		{IdempotencyKey: "radius-multi-effect:part:2", OwnerUserID: 7, QuotaID: secondAllocation.QuotaID,
			AllocationID: secondAllocation.Id, CreditLotID: secondLot.Id, AccountID: 11, EntryType: "usage", DeltaBytes: -200},
	}
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatalf("multi-effect commit failed: %v", err)
	}
	var ledgers []model.QuotaLedgerEntry
	if err := gdb.Where("source_event_id = ?", 1).Order("id asc").Find(&ledgers).Error; err != nil {
		t.Fatal(err)
	}
	if len(ledgers) != 2 || ledgers[0].DeltaBytes != -100 || ledgers[1].DeltaBytes != -200 {
		t.Fatalf("source event financial effects=%+v", ledgers)
	}
	for _, pair := range []struct {
		allocation model.QuotaAllocation
		lot        model.QuotaCreditLot
		want       int64
	}{
		{firstAllocation, firstLot, 100}, {secondAllocation, secondLot, 200},
	} {
		var allocation model.QuotaAllocation
		var lot model.QuotaCreditLot
		if err := gdb.First(&allocation, pair.allocation.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := gdb.First(&lot, pair.lot.Id).Error; err != nil {
			t.Fatal(err)
		}
		if allocation.ConsumedBytes != pair.want || lot.AvailableBytes != 0 || lot.ConsumedBytes != pair.want {
			t.Fatalf("incorrect split projection: allocation=%+v lot=%+v", allocation, lot)
		}
	}
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatalf("idempotent multi-effect replay failed: %v", err)
	}
	var ledgerCount int64
	if err := gdb.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil {
		t.Fatal(err)
	}
	if ledgerCount != 2 {
		t.Fatalf("replay duplicated effects: ledger count=%d want 2", ledgerCount)
	}
}

func quotaRetirementBatchTestInput(t *testing.T, batchKey string) (*gorm.DB, QuotaBatchCommit, int) {
	t.Helper()
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), batchKey+".db"))
	now := time.Now()
	intent := model.RadiusRetirementIntent{
		IntentKey: "retire:" + batchKey, VictimSessionKey: "radius-session:" + batchKey,
		VictimOwnerVersion: 3, VictimIP: "10.10.0.4", Protocol: "l2tp", GroupID: 22,
		NASIdentity: "nas-22", ClientIdentity: "client-a", CounterGeneration: "generation-a",
		CounterSampleID: "sample-" + batchKey, TrafficFoldState: "pending",
		TunnelTerminationState: "completed", TunnelTerminatedAt: now.Add(-time.Minute).Unix(),
		State: radiusRetirementProcessing, ClaimedBy: "worker-a", ClaimToken: "claim-a",
		LeaseExpiresAt: now.Add(time.Hour).Unix(),
	}
	if err := gdb.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	payload := radiusAllocationFoldSamplePayload{
		IntentID: intent.Id, SampleID: intent.CounterSampleID, VictimSessionKey: intent.VictimSessionKey,
		VictimOwnerVersion: intent.VictimOwnerVersion, CounterGeneration: intent.CounterGeneration,
		KernelBootID: "boot-a", RulesetIdentity: "rules-a", UpCounterName: "qa_up", DownCounterName: "qa_down",
		UpBytes: 1000, DownBytes: 2000, SampledAt: now.Unix(),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(encoded)
	sample := model.RadiusAllocationFoldSample{
		IntentID: intent.Id, SampleID: payload.SampleID, VictimSessionKey: payload.VictimSessionKey,
		VictimOwnerVersion: payload.VictimOwnerVersion, CounterGeneration: payload.CounterGeneration,
		KernelBootID: payload.KernelBootID, RulesetIdentity: payload.RulesetIdentity,
		UpCounterName: payload.UpCounterName, DownCounterName: payload.DownCounterName,
		UpBytes: payload.UpBytes, DownBytes: payload.DownBytes, SampledAt: payload.SampledAt,
		PayloadHash: hex.EncodeToString(sum[:]),
	}
	if err := gdb.Create(&sample).Error; err != nil {
		t.Fatal(err)
	}
	input := quotaTestInput(batchKey)
	input.Events[0].Journal.ClientIdentity = "client-a"
	input.Events[0].Journal.GroupID = 22
	input.Events[0].Journal.Direction = "up"
	input.Events[0].Journal.Bytes = 100
	input.Events[0].Ledger.DeltaBytes = -100
	input.Events[1].Journal.ClientIdentity = "client-a"
	input.Events[1].Journal.GroupID = 22
	input.Events[1].Journal.Direction = "down"
	input.Events[1].Journal.Bytes = 200
	input.Events[1].Ledger.DeltaBytes = -200
	previousJSON := `{"version":1,"clients":[{"clientIdentity":"client-a","groupId":22,"counters":{"Identity":{"KernelBootID":"boot-a","RulesetIdentity":"rules-a","GenerationKey":"generation-a","UpCounterName":"qa_up","DownCounterName":"qa_down"},"Up":{"Bytes":900},"Down":{"Bytes":1800}}},{"clientIdentity":"other","groupId":22,"counters":{"Identity":{"KernelBootID":"boot-a","RulesetIdentity":"rules-a","GenerationKey":"generation-a","UpCounterName":"qa_other_up","DownCounterName":"qa_other_down"},"Up":{"Bytes":10},"Down":{"Bytes":20}}}]} `
	previousCheckpoint := model.CollectorCheckpoint{SourceID: input.Checkpoint.SourceID, GenerationID: input.Checkpoint.GenerationID, StreamKey: input.Checkpoint.StreamKey, LastSequence: 0, SnapshotJSON: previousJSON, UpdatedAt: now.Unix()}
	if err := gdb.Create(&previousCheckpoint).Error; err != nil {
		t.Fatal(err)
	}
	input.Checkpoint.SnapshotJSON = `{"version":1,"clients":[{"clientIdentity":"other","groupId":22}]}`
	input.RetirementFold = &RadiusRetirementBatchFold{
		IntentID: intent.Id, WorkerID: "worker-a", ClaimToken: "claim-a", SampleID: intent.CounterSampleID,
		ExpectedUpBytes: 100, ExpectedDownBytes: 200, Now: now.Add(time.Second),
	}
	return gdb, input, intent.Id
}

func TestCommitQuotaBatchCompletesPositiveRadiusRetirementAtomically(t *testing.T) {
	gdb, input, intentID := quotaRetirementBatchTestInput(t, "radius-positive")
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatal(err)
	}
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, intentID).Error; err != nil {
		t.Fatal(err)
	}
	if intent.TrafficFoldState != "completed" {
		t.Fatalf("traffic fold state=%q", intent.TrafficFoldState)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatalf("exact committed replay failed: %v", err)
	}
	assertQuotaCounts(t, gdb, 1, 2, 1, 2)
	changed := input
	changed.RetirementFold = &RadiusRetirementBatchFold{IntentID: intentID, WorkerID: "worker-a", ClaimToken: "claim-a", SampleID: input.RetirementFold.SampleID, ExpectedUpBytes: 101, ExpectedDownBytes: 200, Now: input.RetirementFold.Now}
	if err := CommitQuotaBatch(gdb, changed); err == nil {
		t.Fatal("changed retirement delta accepted on replay")
	}
}

func TestCommitQuotaBatchRejectsPositiveRadiusFoldWhenFinalDeltaDiffersFromPriorCheckpoint(t *testing.T) {
	gdb, input, _ := quotaRetirementBatchTestInput(t, "radius-positive-wrong-prior")
	var checkpoint model.CollectorCheckpoint
	if err := gdb.Where("source_id = ? AND generation_id = ? AND stream_key = ?", input.Batch.SourceID, input.Batch.GenerationID, input.Batch.StreamKey).First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	var prior map[string]any
	if err := json.Unmarshal([]byte(checkpoint.SnapshotJSON), &prior); err != nil {
		t.Fatal(err)
	}
	clients := prior["clients"].([]any)
	client := clients[0].(map[string]any)
	counters := client["counters"].(map[string]any)
	up := counters["Up"].(map[string]any)
	up["Bytes"] = float64(899) // final sample now implies 101 bytes, not the 100-byte ledger event.
	encoded, err := json.Marshal(prior)
	if err != nil {
		t.Fatal(err)
	}
	if err := gdb.Model(&model.CollectorCheckpoint{}).Where("id = ?", checkpoint.Id).Update("snapshot_json", string(encoded)).Error; err != nil {
		t.Fatal(err)
	}
	if err := CommitQuotaBatch(gdb, input); !errors.Is(err, ErrRadiusAllocationConflict) {
		t.Fatalf("error=%v want final-delta conflict", err)
	}
	assertQuotaCounts(t, gdb, 0, 0, 1, 0)
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, input.RetirementFold.IntentID).Error; err != nil {
		t.Fatal(err)
	}
	if intent.TrafficFoldState != "pending" {
		t.Fatalf("fold state=%q want pending", intent.TrafficFoldState)
	}
}

func TestCommitQuotaBatchPositiveRadiusRetirementRollsBackTogether(t *testing.T) {
	gdb, input, intentID := quotaRetirementBatchTestInput(t, "radius-positive-rollback")
	err := commitQuotaBatchWithHook(gdb, input, func(stage string) error {
		if stage == "before_commit" {
			return errors.New("injected crash before commit")
		}
		return nil
	})
	if err == nil {
		t.Fatal("expected injected rollback")
	}
	assertQuotaCounts(t, gdb, 0, 0, 1, 0)
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, intentID).Error; err != nil {
		t.Fatal(err)
	}
	if intent.TrafficFoldState != "pending" {
		t.Fatalf("fold state escaped rolled-back transaction: %q", intent.TrafficFoldState)
	}
}

func TestCommitQuotaBatchRejectsPositiveRadiusFoldWithSharedCounterSibling(t *testing.T) {
	gdb, input, _ := quotaRetirementBatchTestInput(t, "radius-positive-shared")
	binding := model.NftQuotaBinding{GenerationKey: "generation-a", Protocol: "wireguard", MatchIP: "10.10.0.5", ClientIdentity: "client-a", GroupID: 22, UpCounterName: "qa_up", DownCounterName: "qa_down", State: "active"}
	if err := gdb.Create(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&model.NftQuotaBindingSession{SessionKey: "another-live-session", BindingID: binding.Id, State: "active"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := CommitQuotaBatch(gdb, input); !errors.Is(err, ErrRadiusAllocationSharedCounterActive) {
		t.Fatalf("error=%v want shared-counter-active", err)
	}
	assertQuotaCounts(t, gdb, 0, 0, 1, 0)
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, input.RetirementFold.IntentID).Error; err != nil {
		t.Fatal(err)
	}
	if intent.TrafficFoldState != "pending" {
		t.Fatalf("fold state changed despite sibling session: %q", intent.TrafficFoldState)
	}
}

func TestCollectorReconciliationDecisionIsImmutable(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "reconciliation-decision.db"))
	if err := installCollectorReconciliationDecisionGuards(gdb); err != nil {
		t.Fatal(err)
	}
	caseRow := model.CollectorReconciliation{
		ReconciliationKey: "legacy-effects-hash:batch:1",
		SourceID:          1, GenerationID: 1, StreamKey: "client-a",
		Reason: "legacy_batch_missing_effects_hash", State: model.QuotaPendingOpen,
	}
	if err := gdb.Create(&caseRow).Error; err != nil {
		t.Fatal(err)
	}
	decision := model.CollectorReconciliationDecision{
		ReconciliationID: caseRow.Id, ActorID: 7, ActorUsername: "owner",
		Decision: "accepted", Reason: "verified against source records",
		EvidenceJSON: `{"ticket":"audit-42"}`, CreatedAt: time.Now().UnixMilli(),
	}
	if err := gdb.Create(&decision).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Model(&decision).Update("reason", "rewritten").Error; err == nil {
		t.Fatal("decision UPDATE was not blocked")
	}
	if err := gdb.Delete(&decision).Error; err == nil {
		t.Fatal("decision DELETE was not blocked")
	}
	var count int64
	if err := gdb.Model(&model.CollectorReconciliationDecision{}).Where("reconciliation_id = ?", caseRow.Id).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("decision count=%d want 1", count)
	}
}

func TestCommitQuotaBatchAllowsLegacyZeroGroupAllocationForQuotaGroup(t *testing.T) {
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-projection-legacy-zero-group.db"))
	allocation, lot := seedRadiusQuotaUsageProjection(t, gdb, 1000, 1000)
	if err := gdb.Model(&model.QuotaAllocation{}).Where("id = ?", allocation.Id).Update("group_id", 0).Error; err != nil {
		t.Fatal(err)
	}
	input := radiusProjectionBatch("radius-projection-legacy-zero-group", allocation, lot)
	if err := CommitQuotaBatch(gdb, input); err != nil {
		t.Fatalf("legacy zero-group allocation should remain attributable to quota.GroupID: %v", err)
	}
	var got model.QuotaAllocation
	if err := gdb.First(&got, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.ConsumedBytes != 300 {
		t.Fatalf("legacy zero-group allocation consumed=%d want=300", got.ConsumedBytes)
	}
}
