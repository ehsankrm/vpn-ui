package service

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type nftQuotaTestReader struct{ snapshots []nftQuotaClientSnapshot }

func (r *nftQuotaTestReader) ReadQuotaSnapshots(context.Context) ([]nftQuotaClientSnapshot, error) {
	return append([]nftQuotaClientSnapshot(nil), r.snapshots...), nil
}

func openNftQuotaAdapterTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "nft-adapter.db")+"?_journal_mode=WAL&_busy_timeout=10000"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []any{
		&model.CollectorSource{}, &model.CollectorGeneration{}, &model.CollectorBatch{},
		&model.CollectorJournal{}, &model.CollectorCheckpoint{}, &model.QuotaLedgerEntry{}, &model.NFTCollectorPendingBatch{},
	} {
		if err := gdb.AutoMigrate(item); err != nil {
			t.Fatalf("migrate %T: %v", item, err)
		}
	}
	return gdb
}

func nftAdapterClient(identity string, group int, up, down uint64) nftQuotaClientSnapshot {
	id := testNftQuotaIdentity()
	id.UpCounterName = "up_" + identity
	id.DownCounterName = "down_" + identity
	return nftQuotaClientSnapshot{ClientIdentity: identity, GroupID: group, Counters: nftQuotaCounterSnapshot{
		Identity: id, Up: nftQuotaCounterValue{Bytes: up}, Down: nftQuotaCounterValue{Bytes: down},
	}}
}

func TestNftQuotaAdapterStagesAndReplaysDurableBatchUntilAck(t *testing.T) {
	ctx := context.Background()
	db := openNftQuotaAdapterTestDB(t)
	source := model.CollectorSource{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local-panel", State: model.CollectorSourceActive}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	gen := model.CollectorGeneration{SourceID: source.Id, GenerationKey: "generation-a", ProcessIdentity: "proc-a",
		KernelBootID: "boot-a", RulesetIdentity: "ruleset-a", State: model.CollectorGenerationReadyToActivate}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}
	cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: gen.Id, StreamKey: nftQuotaStreamKey}
	baseline := []nftQuotaClientSnapshot{nftAdapterClient("alice@example.test", 7, 100, 200)}
	if err := InitializeNftQuotaBaseline(ctx, db, cursor, baseline, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	var activated model.CollectorGeneration
	if err := db.First(&activated, gen.Id).Error; err != nil {
		t.Fatal(err)
	}
	if activated.State != model.CollectorGenerationOpen || activated.BaselineUpBytes != 100 ||
		activated.BaselineDownBytes != 200 || activated.BaselineCapturedAt != 100 || activated.StartedAt != 100 {
		t.Fatalf("baseline did not atomically activate generation: %+v", activated)
	}
	// Repeating the exact baseline is idempotent; changing its source snapshot is not.
	if err := InitializeNftQuotaBaseline(ctx, db, cursor, baseline, time.Unix(101, 0)); err != nil {
		t.Fatalf("idempotent baseline retry: %v", err)
	}
	changed := []nftQuotaClientSnapshot{nftAdapterClient("alice@example.test", 7, 101, 200)}
	if err := InitializeNftQuotaBaseline(ctx, db, cursor, changed, time.Unix(102, 0)); err == nil {
		t.Fatal("baseline retry with different counter values was accepted")
	}

	reader := &nftQuotaTestReader{snapshots: []nftQuotaClientSnapshot{nftAdapterClient("alice@example.test", 7, 175, 260)}}
	desc := database.CollectorSourceDescriptor{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType,
		InstanceKey: "local-panel", GenerationKey: "generation-a", ProcessIdentity: "proc-a", StreamKey: nftQuotaStreamKey}
	adapter, err := NewNftQuotaAdapter(db, desc, reader)
	if err != nil {
		t.Fatal(err)
	}

	first, err := adapter.FetchBatch(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if first.Batch.EventCount != 2 || first.Events[0].Bytes != 75 || first.Events[1].Bytes != 60 {
		t.Fatalf("unexpected staged batch: %+v", first)
	}
	var pending int64
	if err := db.Model(&model.NFTCollectorPendingBatch{}).Count(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("pending spool count=%d want 1", pending)
	}

	// A process restart/retry sees the exact staged bytes, not a fresh kernel sample.
	reader.snapshots = nil
	replayed, err := adapter.FetchBatch(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	left, _ := json.Marshal(first)
	right, _ := json.Marshal(replayed)
	if string(left) != string(right) {
		t.Fatal("pending batch replay changed source facts")
	}
	if err := adapter.Acknowledge(ctx, first.AckToken); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.NFTCollectorPendingBatch{}).Count(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("pending spool count after ACK=%d want 0", pending)
	}
}

func TestInitializeNftQuotaBaselineRequiresMatchingGenerationIdentity(t *testing.T) {
	ctx := context.Background()
	db := openNftQuotaAdapterTestDB(t)
	source := model.CollectorSource{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local-panel"}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	gen := model.CollectorGeneration{SourceID: source.Id, GenerationKey: "generation-a", ProcessIdentity: "proc-a",
		KernelBootID: "wrong-boot", RulesetIdentity: "ruleset-a", State: model.CollectorGenerationReadyToActivate}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}
	cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: gen.Id, StreamKey: nftQuotaStreamKey}
	err := InitializeNftQuotaBaseline(ctx, db, cursor,
		[]nftQuotaClientSnapshot{nftAdapterClient("alice@example.test", 7, 1, 2)}, time.Now())
	if err == nil {
		t.Fatal("expected baseline generation mismatch to be rejected")
	}
}

func TestInitializeNftQuotaBaselineAcceptsMultipleClientCounterPairs(t *testing.T) {
	ctx := context.Background()
	db := openNftQuotaAdapterTestDB(t)
	source := model.CollectorSource{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local-panel"}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	gen := model.CollectorGeneration{SourceID: source.Id, GenerationKey: "generation-a", ProcessIdentity: "proc-a",
		KernelBootID: "boot-a", RulesetIdentity: "ruleset-a", State: model.CollectorGenerationReadyToActivate}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}
	cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: gen.Id, StreamKey: nftQuotaStreamKey}
	snapshots := []nftQuotaClientSnapshot{
		nftAdapterClient("alice@example.test", 7, 100, 200),
		nftAdapterClient("bob@example.test", 7, 300, 400),
	}
	if err := InitializeNftQuotaBaseline(ctx, db, cursor, snapshots, time.Unix(500, 0)); err != nil {
		t.Fatalf("baseline with distinct client counter pairs was rejected: %v", err)
	}
	var activated model.CollectorGeneration
	if err := db.First(&activated, gen.Id).Error; err != nil {
		t.Fatal(err)
	}
	if activated.State != model.CollectorGenerationOpen || activated.BaselineUpBytes != 400 ||
		activated.BaselineDownBytes != 600 || activated.BaselineCapturedAt != 500 {
		t.Fatalf("incorrect aggregate baseline: %+v", activated)
	}
	var checkpoint model.CollectorCheckpoint
	if err := db.Where("source_id = ? AND generation_id = ? AND stream_key = ?", source.Id, gen.Id, nftQuotaStreamKey).First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.LastSequence != 0 {
		t.Fatalf("baseline checkpoint sequence=%d want 0", checkpoint.LastSequence)
	}
	var stored nftQuotaCheckpoint
	if err := json.Unmarshal([]byte(checkpoint.SnapshotJSON), &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Clients) != 2 {
		t.Fatalf("baseline snapshot clients=%d want 2", len(stored.Clients))
	}

	mixed := []nftQuotaClientSnapshot{snapshots[0], snapshots[1]}
	mixed[1].Counters.Identity.KernelBootID = "another-boot"
	if err := InitializeNftQuotaBaseline(ctx, db, cursor, mixed, time.Unix(501, 0)); err == nil {
		t.Fatal("baseline with mixed kernel identities was accepted")
	}
}

type nftQuotaTestMapper struct{}

func (nftQuotaTestMapper) MapBatch(_ context.Context, _ database.CollectorSourceDescriptor, source database.CollectorSourceBatch) (database.QuotaBatchCommit, error) {
	commit := database.QuotaBatchCommit{Batch: source.Batch, Checkpoint: source.Checkpoint}
	for _, event := range source.Events {
		commit.Events = append(commit.Events, database.QuotaBatchEvent{Journal: event, Ledger: model.QuotaLedgerEntry{
			IdempotencyKey: "nft-test:" + event.EventKey, OwnerUserID: 1, QuotaID: 1,
			AccountID: 1, EntryType: "usage", DeltaBytes: -event.Bytes,
		}})
	}
	return commit, nil
}

func TestNftQuotaAdapterIngestsThroughCollectorEngine(t *testing.T) {
	ctx := context.Background()
	db := openNftQuotaAdapterTestDB(t)
	source := model.CollectorSource{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local-panel"}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	gen := model.CollectorGeneration{SourceID: source.Id, GenerationKey: "generation-a", ProcessIdentity: "proc-a",
		KernelBootID: "boot-a", RulesetIdentity: "ruleset-a", State: model.CollectorGenerationReadyToActivate}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}
	cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: gen.Id, StreamKey: nftQuotaStreamKey}
	if err := InitializeNftQuotaBaseline(ctx, db, cursor,
		[]nftQuotaClientSnapshot{nftAdapterClient("alice@example.test", 7, 100, 200)}, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	reader := &nftQuotaTestReader{snapshots: []nftQuotaClientSnapshot{nftAdapterClient("alice@example.test", 7, 125, 260)}}
	desc := database.CollectorSourceDescriptor{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType,
		InstanceKey: "local-panel", GenerationKey: "generation-a", ProcessIdentity: "proc-a", StreamKey: nftQuotaStreamKey}
	adapter, err := NewNftQuotaAdapter(db, desc, reader)
	if err != nil {
		t.Fatal(err)
	}
	engine := &database.CollectorEngine{DB: db, Adapter: adapter, Mapper: nftQuotaTestMapper{}}
	if err := engine.IngestOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var journals, ledgers, pending int64
	if err := db.Model(&model.CollectorJournal{}).Count(&journals).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&ledgers).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.NFTCollectorPendingBatch{}).Count(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if journals != 2 || ledgers != 2 || pending != 0 {
		t.Fatalf("journal=%d ledger=%d pending=%d", journals, ledgers, pending)
	}
}

func TestExtendOpenNftQuotaBaselinePreservesExistingClientAndAddsNewClient(t *testing.T) {
	ctx := context.Background()
	db := openNftQuotaAdapterTestDB(t)
	source := model.CollectorSource{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local-panel"}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	gen := model.CollectorGeneration{SourceID: source.Id, GenerationKey: "generation-a", ProcessIdentity: "proc-a",
		KernelBootID: "boot-a", RulesetIdentity: "ruleset-a", State: model.CollectorGenerationReadyToActivate}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}
	cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: gen.Id, StreamKey: nftQuotaStreamKey}
	initial := nftAdapterClient("alice@example.test", 7, 100, 200)
	if err := InitializeNftQuotaBaseline(ctx, db, cursor, []nftQuotaClientSnapshot{initial}, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}

	// Alice's counters have advanced, but her original baseline must remain 100/200.
	aliceCurrent := nftAdapterClient("alice@example.test", 7, 180, 260)
	bobCurrent := nftAdapterClient("bob@example.test", 7, 50, 70)
	if err := ExtendOpenNftQuotaBaseline(ctx, db, cursor, []nftQuotaClientSnapshot{aliceCurrent, bobCurrent}, time.Unix(200, 0)); err != nil {
		t.Fatalf("extend baseline: %v", err)
	}
	var checkpoint model.CollectorCheckpoint
	if err := db.Where("source_id = ? AND generation_id = ? AND stream_key = ?", source.Id, gen.Id, nftQuotaStreamKey).First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.LastSequence != 0 {
		t.Fatalf("extension changed sequence to %d", checkpoint.LastSequence)
	}
	var stored nftQuotaCheckpoint
	if err := json.Unmarshal([]byte(checkpoint.SnapshotJSON), &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Clients) != 2 {
		t.Fatalf("stored clients=%d want 2", len(stored.Clients))
	}
	byID := map[string]nftQuotaClientSnapshot{}
	for _, item := range stored.Clients {
		byID[item.ClientIdentity] = item
	}
	if byID["alice@example.test"].Counters.Up.Bytes != 100 || byID["alice@example.test"].Counters.Down.Bytes != 200 {
		t.Fatalf("existing client's baseline was overwritten: %+v", byID["alice@example.test"].Counters)
	}
	if byID["bob@example.test"].Counters.Up.Bytes != 50 || byID["bob@example.test"].Counters.Down.Bytes != 70 {
		t.Fatalf("new client's current counters were not baselined: %+v", byID["bob@example.test"].Counters)
	}

	// Replaying the same extension is idempotent and does not change the checkpoint.
	before := checkpoint.SnapshotJSON
	if err := ExtendOpenNftQuotaBaseline(ctx, db, cursor, []nftQuotaClientSnapshot{aliceCurrent, bobCurrent}, time.Unix(201, 0)); err != nil {
		t.Fatalf("idempotent extension: %v", err)
	}
	if err := db.First(&checkpoint, checkpoint.Id).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.SnapshotJSON != before {
		t.Fatal("idempotent extension changed checkpoint")
	}
}

func TestExtendOpenNftQuotaBaselineRejectsPendingBatchAndIdentityChange(t *testing.T) {
	ctx := context.Background()
	db := openNftQuotaAdapterTestDB(t)
	source := model.CollectorSource{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local-panel"}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	gen := model.CollectorGeneration{SourceID: source.Id, GenerationKey: "generation-a", ProcessIdentity: "proc-a",
		KernelBootID: "boot-a", RulesetIdentity: "ruleset-a", State: model.CollectorGenerationReadyToActivate}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}
	cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: gen.Id, StreamKey: nftQuotaStreamKey}
	alice := nftAdapterClient("alice@example.test", 7, 100, 200)
	if err := InitializeNftQuotaBaseline(ctx, db, cursor, []nftQuotaClientSnapshot{alice}, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}

	changed := nftAdapterClient("alice@example.test", 7, 120, 220)
	changed.Counters.Identity.UpCounterName = "different-counter"
	if err := ExtendOpenNftQuotaBaseline(ctx, db, cursor, []nftQuotaClientSnapshot{changed}, time.Unix(200, 0)); err == nil {
		t.Fatal("existing client counter identity change was accepted")
	}

	pending := model.NFTCollectorPendingBatch{SourceKey: nftQuotaSourceKey, GenerationKey: gen.GenerationKey,
		ProcessIdentity: gen.ProcessIdentity, StreamKey: nftQuotaStreamKey, BatchKey: "pending-batch", AckToken: "ack",
		FirstSequence: 1, LastSequence: 1, PayloadJSON: "{}", State: "pending", CreatedAt: 150}
	if err := db.Create(&pending).Error; err != nil {
		t.Fatal(err)
	}
	bob := nftAdapterClient("bob@example.test", 7, 1, 2)
	if err := ExtendOpenNftQuotaBaseline(ctx, db, cursor, []nftQuotaClientSnapshot{alice, bob}, time.Unix(200, 0)); err == nil {
		t.Fatal("baseline extension was accepted while a source batch was pending")
	}
}
