//go:build linux

package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type runtimeTestSnapshotReader struct {
	calls     atomic.Int64
	snapshots []nftQuotaClientSnapshot
	err       error
	onRead    func(context.Context) ([]nftQuotaClientSnapshot, error)
}

func (r *runtimeTestSnapshotReader) ReadQuotaSnapshots(ctx context.Context) ([]nftQuotaClientSnapshot, error) {
	r.calls.Add(1)
	if r.onRead != nil {
		return r.onRead(ctx)
	}
	if r.err != nil {
		return nil, r.err
	}
	return append([]nftQuotaClientSnapshot(nil), r.snapshots...), nil
}

type runtimeTestDBCounts struct {
	Batches     int64
	Journals    int64
	Ledgers     int64
	Pending     int64
	Bindings    int64
	Checkpoints int64
	LotAvail    int64
	LotConsumed int64
	AllocUsed   int64
	LastSeq     int64
	SnapJSON    string
}

func openNftQuotaRuntimeTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(
		sqlite.Open(filepath.Join(t.TempDir(), "nft-runtime.db")+"?_journal_mode=WAL&_busy_timeout=10000"),
		&gorm.Config{},
	)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	for _, item := range []any{
		&model.Account{},
		&model.Quota{},
		&model.QuotaGroupScope{},
		&model.QuotaAllocation{},
		&model.QuotaCreditLot{},
		&model.CollectorSource{},
		&model.CollectorGeneration{},
		&model.CollectorBatch{},
		&model.CollectorJournal{},
		&model.CollectorCheckpoint{},
		&model.QuotaLedgerEntry{},
		&model.NFTCollectorPendingBatch{},
		&model.NftQuotaBinding{},
		&model.CollectorReconciliation{},
	} {
		if err := db.AutoMigrate(item); err != nil {
			t.Fatalf("migrate %T: %v", item, err)
		}
	}
	return db
}

type runtimeTestFixture struct {
	db         *gorm.DB
	source     model.CollectorSource
	generation model.CollectorGeneration
	account    model.Account
	quota      model.Quota
	allocation model.QuotaAllocation
	lot        model.QuotaCreditLot
	lockPath   string
	groupID    int
	genKey     string
}

func runtimeTestClientSnapshot(genKey, identity string, groupID int, up, down uint64) nftQuotaClientSnapshot {
	return nftQuotaClientSnapshot{
		ClientIdentity: identity,
		GroupID:        groupID,
		Counters: nftQuotaCounterSnapshot{
			Identity: nftQuotaCounterIdentity{
				UpCounterName:   "q_l2tp_up_" + identity,
				DownCounterName: "q_l2tp_down_" + identity,
				GenerationKey:   genKey,
				KernelBootID:    "boot-runtime-a",
				RulesetIdentity: "ruleset-runtime-a",
			},
			Up:   nftQuotaCounterValue{Packets: 10, Bytes: up},
			Down: nftQuotaCounterValue{Packets: 20, Bytes: down},
		},
	}
}

func seedNftQuotaRuntimeFixture(t *testing.T, genKey string, initBaseline bool, addActiveBinding bool) runtimeTestFixture {
	t.Helper()
	db := openNftQuotaRuntimeTestDB(t)
	groupID := 17
	source := model.CollectorSource{
		SourceKey:   nftQuotaSourceKey,
		SourceType:  nftQuotaSourceType,
		NodeID:      0,
		InstanceKey: "local",
		State:       model.CollectorSourceActive,
	}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	gen := model.CollectorGeneration{
		SourceID:        source.Id,
		GenerationKey:   genKey,
		ProcessIdentity: localNftQuotaProcessIdentity,
		KernelBootID:    "boot-runtime-a",
		RulesetIdentity: "ruleset-runtime-a",
		State:           model.CollectorGenerationReadyToActivate,
	}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}

	account := model.Account{Email: "alice@example.test"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{
		OwnerUserID: 41,
		Name:        "group-17-quota",
		GroupID:     groupID,
		State:       model.QuotaStateActive,
		CreatedAt:   10,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{
		QuotaID:       quota.Id,
		AccountID:     account.Id,
		GroupID:       groupID,
		AssignedBytes: 1000,
		State:         model.QuotaAllocationActive,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{
		LotKey:         "runtime-lot-1",
		QuotaID:        quota.Id,
		OwnerUserID:    41,
		GrantedBytes:   1000,
		AvailableBytes: 1000,
		State:          model.QuotaLotAvailable,
		CreatedAt:      10,
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}

	if initBaseline {
		cursor := database.CollectorCursor{
			SourceID:     source.Id,
			GenerationID: gen.Id,
			StreamKey:    nftQuotaStreamKey,
		}
		baseline := []nftQuotaClientSnapshot{
			runtimeTestClientSnapshot(genKey, account.Email, groupID, 100, 200),
		}
		if err := InitializeNftQuotaBaseline(context.Background(), db, cursor, baseline, time.Unix(1000, 0)); err != nil {
			t.Fatal(err)
		}
		if err := db.First(&gen, gen.Id).Error; err != nil {
			t.Fatal(err)
		}
	}

	if addActiveBinding {
		binding := model.NftQuotaBinding{
			GenerationKey:   genKey,
			Protocol:        "l2tp",
			MatchIP:         "10.77.0.10",
			ClientIdentity:  account.Email,
			GroupID:         groupID,
			UpCounterName:   "q_l2tp_up_" + account.Email,
			DownCounterName: "q_l2tp_down_" + account.Email,
			State:           "active",
			CreatedAt:       1000,
			UpdatedAt:       1000,
		}
		if err := db.Create(&binding).Error; err != nil {
			t.Fatal(err)
		}
	}

	return runtimeTestFixture{
		db:         db,
		source:     source,
		generation: gen,
		account:    account,
		quota:      quota,
		allocation: allocation,
		lot:        lot,
		lockPath:   filepath.Join(t.TempDir(), "runtime.lock"),
		groupID:    groupID,
		genKey:     genKey,
	}
}

func captureRuntimeTestCounts(t *testing.T, f runtimeTestFixture) runtimeTestDBCounts {
	t.Helper()
	var out runtimeTestDBCounts
	if err := f.db.Model(&model.CollectorBatch{}).Count(&out.Batches).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.CollectorJournal{}).Count(&out.Journals).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.QuotaLedgerEntry{}).Count(&out.Ledgers).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.NFTCollectorPendingBatch{}).Count(&out.Pending).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.NftQuotaBinding{}).Count(&out.Bindings).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.CollectorCheckpoint{}).Count(&out.Checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	var lot model.QuotaCreditLot
	if err := f.db.First(&lot, f.lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	out.LotAvail = lot.AvailableBytes
	out.LotConsumed = lot.ConsumedBytes
	var alloc model.QuotaAllocation
	if err := f.db.First(&alloc, f.allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	out.AllocUsed = alloc.ConsumedBytes
	var cp model.CollectorCheckpoint
	if err := f.db.Where("source_id = ? AND generation_id = ? AND stream_key = ?",
		f.source.Id, f.generation.Id, nftQuotaStreamKey).First(&cp).Error; err == nil {
		out.LastSeq = cp.LastSequence
		out.SnapJSON = cp.SnapshotJSON
	}
	return out
}

func TestRunLocalNftQuotaCollectorOnceMissingGeneration(t *testing.T) {
	if err := RunLocalNftQuotaCollectorOnce(context.Background(), nil, "gen-1"); err == nil {
		t.Fatal("expected error for nil database")
	}
	db := openNftQuotaRuntimeTestDB(t)
	if err := RunLocalNftQuotaCollectorOnce(context.Background(), db, ""); err == nil {
		t.Fatal("expected error for empty generationKey")
	}
	if err := RunLocalNftQuotaCollectorOnce(context.Background(), db, "missing-gen"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected ErrRecordNotFound for missing source, got %v", err)
	}

	source := model.CollectorSource{
		SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local", State: model.CollectorSourceActive,
	}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if err := RunLocalNftQuotaCollectorOnce(context.Background(), db, "missing-gen"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected ErrRecordNotFound for missing generation, got %v", err)
	}
}

func TestRunLocalNftQuotaCollectorOnceDormantWhenGenerationNotOpen(t *testing.T) {
	for _, state := range []string{
		model.CollectorGenerationReadyToActivate,
		model.CollectorGenerationClosed,
		model.CollectorGenerationLost,
	} {
		t.Run(state, func(t *testing.T) {
			f := seedNftQuotaRuntimeFixture(t, "gen-non-open-"+state, true, true)
			if err := f.db.Model(&model.CollectorGeneration{}).Where("id = ?", f.generation.Id).
				Update("state", state).Error; err != nil {
				t.Fatal(err)
			}
			before := captureRuntimeTestCounts(t, f)
			reader := &runtimeTestSnapshotReader{
				snapshots: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(f.genKey, f.account.Email, f.groupID, 999, 999)},
			}
			if err := runLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey, localNftQuotaCollectorOptions{
				reader: reader, ruleManager: &fakeNftQuotaRuleManager{}, lockPath: f.lockPath,
			}); err != nil {
				t.Fatalf("expected dormant nil for state=%s, got %v", state, err)
			}
			if err := RunLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey); err != nil {
				t.Fatalf("public entrypoint expected dormant nil for state=%s, got %v", state, err)
			}
			if reader.calls.Load() != 0 {
				t.Fatalf("reader must not be called when generation state=%s, got %d calls", state, reader.calls.Load())
			}
			if after := captureRuntimeTestCounts(t, f); after != before {
				t.Fatalf("dormant state=%s mutated DB: before=%+v after=%+v", state, before, after)
			}
		})
	}
}

func TestRunLocalNftQuotaCollectorOnceMissingBaseline(t *testing.T) {
	t.Run("baseline_not_captured_is_dormant", func(t *testing.T) {
		f := seedNftQuotaRuntimeFixture(t, "gen-no-baseline-ts", false, true)
		if err := f.db.Model(&model.CollectorGeneration{}).Where("id = ?", f.generation.Id).
			Updates(map[string]any{"state": model.CollectorGenerationOpen, "baseline_captured_at": 0}).Error; err != nil {
			t.Fatal(err)
		}
		before := captureRuntimeTestCounts(t, f)
		reader := &runtimeTestSnapshotReader{
			snapshots: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(f.genKey, f.account.Email, f.groupID, 500, 600)},
		}
		if err := runLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey, localNftQuotaCollectorOptions{
			reader: reader, ruleManager: &fakeNftQuotaRuleManager{}, lockPath: f.lockPath,
		}); err != nil {
			t.Fatalf("expected dormant nil when baseline_captured_at==0, got %v", err)
		}
		if reader.calls.Load() != 0 {
			t.Fatalf("reader must not be called without baseline, got %d calls", reader.calls.Load())
		}
		if after := captureRuntimeTestCounts(t, f); after != before {
			t.Fatalf("missing baseline mutated DB: before=%+v after=%+v", before, after)
		}
	})

	t.Run("empty_checkpoint_snapshot_returns_baseline_required", func(t *testing.T) {
		f := seedNftQuotaRuntimeFixture(t, "gen-empty-baseline-json", true, true)
		if err := f.db.Model(&model.CollectorCheckpoint{}).
			Where("source_id = ? AND generation_id = ? AND stream_key = ?", f.source.Id, f.generation.Id, nftQuotaStreamKey).
			Update("snapshot_json", "").Error; err != nil {
			t.Fatal(err)
		}
		before := captureRuntimeTestCounts(t, f)
		reader := &runtimeTestSnapshotReader{}
		err := runLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey, localNftQuotaCollectorOptions{
			reader: reader, ruleManager: &fakeNftQuotaRuleManager{}, lockPath: f.lockPath,
		})
		if !errors.Is(err, ErrNftQuotaBaselineRequired) {
			t.Fatalf("expected ErrNftQuotaBaselineRequired, got %v", err)
		}
		if reader.calls.Load() != 0 {
			t.Fatalf("reader must not be called when snapshot JSON is empty, got %d calls", reader.calls.Load())
		}
		if after := captureRuntimeTestCounts(t, f); after != before {
			t.Fatalf("empty baseline snapshot mutated DB: before=%+v after=%+v", before, after)
		}
	})
}

func TestRunLocalNftQuotaCollectorOnceMissingCheckpoint(t *testing.T) {
	f := seedNftQuotaRuntimeFixture(t, "gen-missing-checkpoint", false, true)
	if err := f.db.Model(&model.CollectorGeneration{}).Where("id = ?", f.generation.Id).
		Updates(map[string]any{"state": model.CollectorGenerationOpen, "baseline_captured_at": 1000}).Error; err != nil {
		t.Fatal(err)
	}
	before := captureRuntimeTestCounts(t, f)
	reader := &runtimeTestSnapshotReader{}
	err := runLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey, localNftQuotaCollectorOptions{
		reader: reader, ruleManager: &fakeNftQuotaRuleManager{}, lockPath: f.lockPath,
	})
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected ErrRecordNotFound for missing checkpoint, got %v", err)
	}
	if reader.calls.Load() != 0 {
		t.Fatalf("reader must not be called without checkpoint, got %d calls", reader.calls.Load())
	}
	if after := captureRuntimeTestCounts(t, f); after != before {
		t.Fatalf("missing checkpoint mutated DB: before=%+v after=%+v", before, after)
	}
}

func TestRunLocalNftQuotaCollectorOnceDormantWithoutActiveBindings(t *testing.T) {
	f := seedNftQuotaRuntimeFixture(t, "gen-no-bindings", true, false)
	// Seed non-active bindings (released in same generation + active in another generation)
	// to prove only active bindings for the current generation unlock collection.
	nonMatching := []model.NftQuotaBinding{
		{
			GenerationKey: f.genKey, Protocol: "l2tp", MatchIP: "10.77.0.11",
			ClientIdentity: f.account.Email, GroupID: f.groupID,
			UpCounterName: "q_up_rel", DownCounterName: "q_down_rel", State: "released",
			CreatedAt: 1000, UpdatedAt: 1001,
		},
		{
			GenerationKey: "other-generation", Protocol: "l2tp", MatchIP: "10.77.0.12",
			ClientIdentity: f.account.Email, GroupID: f.groupID,
			UpCounterName: "q_up_other", DownCounterName: "q_down_other", State: "active",
			CreatedAt: 1000, UpdatedAt: 1000,
		},
	}
	for i := range nonMatching {
		if err := f.db.Create(&nonMatching[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	before := captureRuntimeTestCounts(t, f)
	reader := &runtimeTestSnapshotReader{
		snapshots: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(f.genKey, f.account.Email, f.groupID, 500, 600)},
	}
	if err := runLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey, localNftQuotaCollectorOptions{
		reader: reader, ruleManager: &fakeNftQuotaRuleManager{}, lockPath: f.lockPath,
	}); err != nil {
		t.Fatalf("expected dormant nil without active bindings, got %v", err)
	}
	if err := RunLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey); err != nil {
		t.Fatalf("public entrypoint expected dormant nil without active bindings, got %v", err)
	}
	if reader.calls.Load() != 0 {
		t.Fatalf("reader must not be called without active bindings, got %d calls", reader.calls.Load())
	}
	if after := captureRuntimeTestCounts(t, f); after != before {
		t.Fatalf("dormant no-active-binding run mutated DB: before=%+v after=%+v", before, after)
	}
}

func TestRunLocalNftQuotaCollectorOnceExecutesRealCollectorAndDebitsQuota(t *testing.T) {
	f := seedNftQuotaRuntimeFixture(t, "gen-live-collect", true, true)
	// Baseline is 100 up / 200 down; new snapshot reports 250 up (+150) / 450 down (+250).
	reader := &runtimeTestSnapshotReader{
		snapshots: []nftQuotaClientSnapshot{
			runtimeTestClientSnapshot(f.genKey, f.account.Email, f.groupID, 250, 450),
		},
	}
	err := runLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey, localNftQuotaCollectorOptions{
		reader:      reader,
		ruleManager: &fakeNftQuotaRuleManager{},
		lockPath:    f.lockPath,
		// mapper intentionally nil so production database.NftQuotaEventMapper runs end-to-end.
	})
	if err != nil {
		t.Fatalf("expected successful collector cycle, got %v", err)
	}
	if reader.calls.Load() != 1 {
		t.Fatalf("reader calls=%d want 1", reader.calls.Load())
	}

	counts := captureRuntimeTestCounts(t, f)
	if counts.Batches != 1 || counts.Journals != 2 || counts.Ledgers != 2 || counts.Pending != 0 {
		t.Fatalf("unexpected collector records: %+v", counts)
	}
	if counts.LotAvail != 600 || counts.LotConsumed != 400 || counts.AllocUsed != 400 {
		t.Fatalf("unexpected quota balances after 150+250 debit: %+v", counts)
	}
	if counts.LastSeq != 2 {
		t.Fatalf("checkpoint sequence=%d want 2", counts.LastSeq)
	}

	var batch model.CollectorBatch
	if err := f.db.First(&batch).Error; err != nil {
		t.Fatal(err)
	}
	if batch.State != model.CollectorBatchApplied || batch.EffectsHash == "" || batch.CheckpointHash == "" {
		t.Fatalf("batch not durably fingerprinted: %+v", batch)
	}
}

func TestRunLocalNftQuotaCollectorOncePropagatesReaderErrorAndRetriesCleanly(t *testing.T) {
	f := seedNftQuotaRuntimeFixture(t, "gen-reader-err", true, true)
	before := captureRuntimeTestCounts(t, f)
	boom := errors.New("nft snapshot command failed")
	reader := &runtimeTestSnapshotReader{err: boom}
	opts := localNftQuotaCollectorOptions{
		reader:      reader,
		ruleManager: &fakeNftQuotaRuleManager{},
		lockPath:    f.lockPath,
	}

	err := runLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey, opts)
	if !errors.Is(err, boom) {
		t.Fatalf("expected reader error %v, got %v", boom, err)
	}
	if afterFail := captureRuntimeTestCounts(t, f); afterFail != before {
		t.Fatalf("failed reader call must not mutate DB: before=%+v after=%+v", before, afterFail)
	}

	// Retry once the snapshot reader recovers: exact delta commits cleanly once.
	reader.err = nil
	reader.snapshots = []nftQuotaClientSnapshot{
		runtimeTestClientSnapshot(f.genKey, f.account.Email, f.groupID, 180, 220),
	}
	if err := runLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey, opts); err != nil {
		t.Fatalf("retry after reader error failed: %v", err)
	}
	afterRetry := captureRuntimeTestCounts(t, f)
	if afterRetry.Batches != 1 || afterRetry.Journals != 2 || afterRetry.Ledgers != 2 || afterRetry.Pending != 0 {
		t.Fatalf("unexpected records after retry: %+v", afterRetry)
	}
	if afterRetry.LotAvail != 900 || afterRetry.LotConsumed != 100 || afterRetry.AllocUsed != 100 {
		t.Fatalf("unexpected balances after 80+20 retry debit: %+v", afterRetry)
	}
}

func TestRunLocalNftQuotaCollectorOnceSwallowsNoTrafficError(t *testing.T) {
	f := seedNftQuotaRuntimeFixture(t, "gen-no-traffic", true, true)
	before := captureRuntimeTestCounts(t, f)
	// Exact same bytes as baseline (100 up / 200 down) => ErrNftQuotaNoTraffic.
	reader := &runtimeTestSnapshotReader{
		snapshots: []nftQuotaClientSnapshot{
			runtimeTestClientSnapshot(f.genKey, f.account.Email, f.groupID, 100, 200),
		},
	}
	err := runLocalNftQuotaCollectorOnce(context.Background(), f.db, f.genKey, localNftQuotaCollectorOptions{
		reader:      reader,
		ruleManager: &fakeNftQuotaRuleManager{},
		lockPath:    f.lockPath,
	})
	if err != nil {
		t.Fatalf("expected nil when ErrNftQuotaNoTraffic occurs, got %v", err)
	}
	if reader.calls.Load() != 1 {
		t.Fatalf("reader calls=%d want 1", reader.calls.Load())
	}
	if after := captureRuntimeTestCounts(t, f); after != before {
		t.Fatalf("no-traffic cycle must not mutate DB: before=%+v after=%+v", before, after)
	}
}

func TestRunLocalNftQuotaCollectorOnceRespectsContextCancellation(t *testing.T) {
	f := seedNftQuotaRuntimeFixture(t, "gen-canceled-ctx", true, true)
	before := captureRuntimeTestCounts(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reader := &runtimeTestSnapshotReader{
		snapshots: []nftQuotaClientSnapshot{
			runtimeTestClientSnapshot(f.genKey, f.account.Email, f.groupID, 999, 999),
		},
	}
	err := runLocalNftQuotaCollectorOnce(ctx, f.db, f.genKey, localNftQuotaCollectorOptions{
		reader:      reader,
		ruleManager: &fakeNftQuotaRuleManager{},
		lockPath:    f.lockPath,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if reader.calls.Load() != 0 {
		t.Fatalf("reader must not be called after context cancellation, got %d", reader.calls.Load())
	}
	if after := captureRuntimeTestCounts(t, f); after != before {
		t.Fatalf("canceled run must not mutate DB: before=%+v after=%+v", before, after)
	}
}
