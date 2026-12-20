package database

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func radiusFoldSampleTestDB(t *testing.T) (*gorm.DB, time.Time) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	gdb := quotaTestDB(t, filepath.Join(t.TempDir(), "radius-fold-sample.db"))
	if err := gdb.AutoMigrate(&model.RadiusRetirementIntent{}, &model.RadiusAllocationFoldSample{}, &model.NFTCollectorPendingBatch{}, &model.CollectorSource{}, &model.CollectorGeneration{}, &model.CollectorCheckpoint{}, &model.NftQuotaBinding{}, &model.NftQuotaBindingSession{}); err != nil {
		t.Fatal(err)
	}
	intent := model.RadiusRetirementIntent{
		IntentKey: "reservation-retire-1", VictimSessionKey: "victim-session-1",
		VictimOwnerVersion: 4, VictimIP: "192.0.2.10", Protocol: "wireguard",
		GroupID: 12, NASIdentity: "nas-1", ClientIdentity: "client-1",
		State: radiusRetirementProcessing, ClaimToken: "claim-token-1",
		ClaimedBy: "worker-1", LeaseExpiresAt: now.Add(time.Hour).Unix(),
		TrafficFoldState: "pending", AccountingDetachState: "pending",
		TunnelTerminationState: "completed", TunnelTerminatedAt: now.Add(-time.Minute).Unix(),
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if err := gdb.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	return gdb, now
}

func radiusFoldSampleTestInput(now time.Time) RadiusAllocationFoldSampleInput {
	return RadiusAllocationFoldSampleInput{
		IntentID: 1, WorkerID: "worker-1", ClaimToken: "claim-token-1",
		SampleID: "sample-001", VictimSessionKey: "victim-session-1",
		VictimOwnerVersion: 4, CounterGeneration: "alloc-gen-4",
		KernelBootID: "boot-abc", RulesetIdentity: "ruleset-hash",
		UpCounterName: "qa_123_up", DownCounterName: "qa_123_down",
		UpBytes: 12345, DownBytes: 67890,
		SampledAt: now, Now: now,
	}
}

func TestRadiusAllocationFoldSampleIsImmutableAndIdempotent(t *testing.T) {
	gdb, now := radiusFoldSampleTestDB(t)
	input := radiusFoldSampleTestInput(now)
	if err := StageRadiusAllocationFoldSample(gdb, input); err != nil {
		t.Fatal(err)
	}
	if err := StageRadiusAllocationFoldSample(gdb, input); err != nil {
		t.Fatalf("identical retry failed: %v", err)
	}
	var samples []model.RadiusAllocationFoldSample
	if err := gdb.Find(&samples).Error; err != nil {
		t.Fatal(err)
	}
	if len(samples) != 1 {
		t.Fatalf("samples=%d want 1", len(samples))
	}
	if samples[0].UpBytes != input.UpBytes || samples[0].DownBytes != input.DownBytes || samples[0].PayloadHash == "" {
		t.Fatalf("stored sample differs from input: %+v", samples[0])
	}
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, input.IntentID).Error; err != nil {
		t.Fatal(err)
	}
	if intent.CounterGeneration != input.CounterGeneration || intent.CounterSampleID != input.SampleID {
		t.Fatalf("intent not bound to staged sample: %+v", intent)
	}
	if intent.TrafficFoldState != "pending" {
		t.Fatalf("staging sample incorrectly completed traffic fold: %q", intent.TrafficFoldState)
	}
	var ledgerCount int64
	if err := gdb.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil {
		t.Fatal(err)
	}
	if ledgerCount != 0 {
		t.Fatalf("staging source sample created %d ledger rows", ledgerCount)
	}
}

func TestRadiusAllocationFoldSampleRejectsChangedPayloadAndIdentity(t *testing.T) {
	gdb, now := radiusFoldSampleTestDB(t)
	input := radiusFoldSampleTestInput(now)
	if err := StageRadiusAllocationFoldSample(gdb, input); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(*RadiusAllocationFoldSampleInput)
	}{
		{"up_bytes", func(v *RadiusAllocationFoldSampleInput) { v.UpBytes++ }},
		{"down_bytes", func(v *RadiusAllocationFoldSampleInput) { v.DownBytes++ }},
		{"generation", func(v *RadiusAllocationFoldSampleInput) { v.CounterGeneration = "other-generation" }},
		{"boot_id", func(v *RadiusAllocationFoldSampleInput) { v.KernelBootID = "other-boot" }},
		{"ruleset", func(v *RadiusAllocationFoldSampleInput) { v.RulesetIdentity = "other-ruleset" }},
		{"counter_name", func(v *RadiusAllocationFoldSampleInput) { v.UpCounterName = "other-counter" }},
		{"owner_version", func(v *RadiusAllocationFoldSampleInput) { v.VictimOwnerVersion++ }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed := input
			tc.mutate(&changed)
			if err := StageRadiusAllocationFoldSample(gdb, changed); !errors.Is(err, ErrRadiusAllocationConflict) {
				t.Fatalf("error=%v want allocation conflict", err)
			}
		})
	}
	for _, tc := range []struct {
		name      string
		sampledAt time.Time
	}{
		{name: "before_tunnel_termination", sampledAt: now.Add(-2 * time.Minute)},
		{name: "after_observation_time", sampledAt: now.Add(time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := input
			invalid.SampleID = "sample-" + tc.name
			invalid.SampledAt = tc.sampledAt
			if err := StageRadiusAllocationFoldSample(gdb, invalid); !errors.Is(err, ErrRadiusAllocationState) {
				t.Fatalf("error=%v want state error", err)
			}
		})
	}
}

func TestRadiusAllocationFoldSampleRequiresLiveFenceAndExactVictim(t *testing.T) {
	t.Run("stale_claim", func(t *testing.T) {
		gdb, now := radiusFoldSampleTestDB(t)
		input := radiusFoldSampleTestInput(now)
		input.ClaimToken = "stale-claim"
		if err := StageRadiusAllocationFoldSample(gdb, input); !errors.Is(err, ErrRadiusAllocationState) {
			t.Fatalf("error=%v want state error", err)
		}
	})
	t.Run("wrong_victim", func(t *testing.T) {
		gdb, now := radiusFoldSampleTestDB(t)
		input := radiusFoldSampleTestInput(now)
		input.VictimSessionKey = "different-session"
		if err := StageRadiusAllocationFoldSample(gdb, input); !errors.Is(err, ErrRadiusAllocationConflict) {
			t.Fatalf("error=%v want conflict", err)
		}
	})
	t.Run("expired_lease", func(t *testing.T) {
		gdb, now := radiusFoldSampleTestDB(t)
		input := radiusFoldSampleTestInput(now)
		input.Now = now.Add(2 * time.Hour)
		if err := StageRadiusAllocationFoldSample(gdb, input); !errors.Is(err, ErrRadiusAllocationState) {
			t.Fatalf("error=%v want state error", err)
		}
	})
}

func TestRadiusAllocationFoldSampleConcurrentIdenticalRetries(t *testing.T) {
	gdb, now := radiusFoldSampleTestDB(t)
	input := radiusFoldSampleTestInput(now)
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- StageRadiusAllocationFoldSample(gdb, input) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent identical retry failed: %v", err)
		}
	}
	var count int64
	if err := gdb.Model(&model.RadiusAllocationFoldSample{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("sample rows=%d want 1", count)
	}
}

func TestRadiusAllocationFoldSampleWaitsForPendingCollectorBatch(t *testing.T) {
	gdb, now := radiusFoldSampleTestDB(t)
	input := radiusFoldSampleTestInput(now)
	pending := model.NFTCollectorPendingBatch{
		SourceKey: "nft:local", GenerationKey: input.CounterGeneration,
		ProcessIdentity: "process-1", StreamKey: "nft:cumulative",
		BatchKey: "batch-pending-1", AckToken: "ack-pending-1",
		FirstSequence: 1, LastSequence: 1, PayloadJSON: "{}", State: "pending",
		CreatedAt: now.Unix(),
	}
	if err := gdb.Create(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if err := StageRadiusAllocationFoldSample(gdb, input); !errors.Is(err, ErrRadiusAllocationPendingCollectorBatch) {
		t.Fatalf("error=%v want pending collector batch", err)
	}
	var samples int64
	if err := gdb.Model(&model.RadiusAllocationFoldSample{}).Count(&samples).Error; err != nil {
		t.Fatal(err)
	}
	if samples != 0 {
		t.Fatalf("staged %d final samples while collector batch was pending", samples)
	}
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, input.IntentID).Error; err != nil {
		t.Fatal(err)
	}
	if intent.CounterGeneration != "" || intent.CounterSampleID != "" {
		t.Fatalf("intent bound to a sample despite pending collector batch: %+v", intent)
	}
}

func TestLoadRadiusAllocationFoldSampleRequiresExactLiveClaimAndValidPayload(t *testing.T) {
	gdb, now := radiusFoldSampleTestDB(t)
	input := radiusFoldSampleTestInput(now)
	if err := StageRadiusAllocationFoldSample(gdb, input); err != nil {
		t.Fatal(err)
	}
	intent, sample, err := LoadRadiusAllocationFoldSample(gdb, input.IntentID, input.SampleID, input.WorkerID, input.ClaimToken, now)
	if err != nil {
		t.Fatal(err)
	}
	if intent.Id != input.IntentID || sample.UpBytes != input.UpBytes || sample.DownBytes != input.DownBytes {
		t.Fatalf("loaded sample differs from staged evidence: intent=%+v sample=%+v", intent, sample)
	}
	if _, _, err := LoadRadiusAllocationFoldSample(gdb, input.IntentID, input.SampleID, input.WorkerID, "stale-claim", now); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("stale claim error=%v want state error", err)
	}
	if _, _, err := LoadRadiusAllocationFoldSample(gdb, input.IntentID, "missing-sample", input.WorkerID, input.ClaimToken, now); err == nil {
		t.Fatal("missing sample unexpectedly loaded")
	}
	// Bypass GORM model hooks deliberately: simulate on-disk corruption so the
	// loader's payload-hash verification, rather than the immutability hook, is tested.
	if err := gdb.Exec("UPDATE radius_allocation_fold_samples SET up_bytes = ? WHERE intent_id = ? AND sample_id = ?",
		input.UpBytes+1, input.IntentID, input.SampleID).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadRadiusAllocationFoldSample(gdb, input.IntentID, input.SampleID, input.WorkerID, input.ClaimToken, now); !errors.Is(err, ErrRadiusAllocationConflict) {
		t.Fatalf("tampered immutable payload error=%v want conflict", err)
	}
}

func TestRadiusAllocationFoldSampleCommitsNoTrafficCheckpointAtomically(t *testing.T) {
	gdb, now := radiusFoldSampleTestDB(t)
	input := radiusFoldSampleTestInput(now)
	if err := StageRadiusAllocationFoldSample(gdb, input); err != nil {
		t.Fatal(err)
	}
	var source model.CollectorSource
	if err := gdb.Create(&model.CollectorSource{SourceKey: "nft:local", SourceType: "nftables", State: model.CollectorSourceActive}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.First(&source, "source_key = ?", "nft:local").Error; err != nil {
		t.Fatal(err)
	}
	var generation model.CollectorGeneration
	generation = model.CollectorGeneration{SourceID: source.Id, GenerationKey: input.CounterGeneration, State: model.CollectorGenerationOpen}
	if err := gdb.Create(&generation).Error; err != nil {
		t.Fatal(err)
	}
	previousJSON := `{"version":1,"clients":[{"clientIdentity":"client-1","groupId":12}]}`
	nextJSON := `{"version":1,"clients":[]}`
	checkpoint := model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id, StreamKey: "nft:cumulative", LastSequence: 17, SnapshotJSON: previousJSON, UpdatedAt: now.Unix()}
	if err := gdb.Create(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	args := RadiusRetirementNoTrafficCheckpointInput{
		IntentID: input.IntentID, WorkerID: input.WorkerID, ClaimToken: input.ClaimToken,
		ExpectedCheckpoint: checkpoint,
		NextCheckpoint:     model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id, StreamKey: checkpoint.StreamKey, LastSequence: checkpoint.LastSequence, SnapshotJSON: nextJSON, UpdatedAt: now.Add(time.Second).Unix()},
		Now:                now.Add(time.Second),
	}
	if err := CommitRadiusRetirementNoTrafficCheckpoint(gdb, args); err != nil {
		t.Fatal(err)
	}
	var got model.CollectorCheckpoint
	if err := gdb.First(&got, checkpoint.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.SnapshotJSON != nextJSON || got.LastSequence != checkpoint.LastSequence {
		t.Fatalf("checkpoint=%+v", got)
	}
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, input.IntentID).Error; err != nil {
		t.Fatal(err)
	}
	if intent.TrafficFoldState != "completed" {
		t.Fatalf("traffic fold state=%q", intent.TrafficFoldState)
	}
	// Simulate a lost response: exact replay remains a no-op after both writes committed.
	if err := CommitRadiusRetirementNoTrafficCheckpoint(gdb, args); err != nil {
		t.Fatalf("idempotent replay failed: %v", err)
	}
}

func TestRadiusAllocationFoldSampleNoTrafficCheckpointRejectsPendingBatchAndStaleCursor(t *testing.T) {
	for _, tc := range []string{"pending_batch", "stale_cursor"} {
		t.Run(tc, func(t *testing.T) {
			gdb, now := radiusFoldSampleTestDB(t)
			input := radiusFoldSampleTestInput(now)
			if err := StageRadiusAllocationFoldSample(gdb, input); err != nil {
				t.Fatal(err)
			}
			var source model.CollectorSource
			if err := gdb.Create(&model.CollectorSource{SourceKey: "nft:local", SourceType: "nftables", State: model.CollectorSourceActive}).Error; err != nil {
				t.Fatal(err)
			}
			if err := gdb.First(&source, "source_key = ?", "nft:local").Error; err != nil {
				t.Fatal(err)
			}
			var generation model.CollectorGeneration
			generation = model.CollectorGeneration{SourceID: source.Id, GenerationKey: input.CounterGeneration, State: model.CollectorGenerationOpen}
			if err := gdb.Create(&generation).Error; err != nil {
				t.Fatal(err)
			}
			checkpoint := model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id, StreamKey: "nft:cumulative", LastSequence: 17, SnapshotJSON: `{"version":1,"clients":[{"clientIdentity":"client-1","groupId":12}]}`, UpdatedAt: now.Unix()}
			if err := gdb.Create(&checkpoint).Error; err != nil {
				t.Fatal(err)
			}
			if tc == "pending_batch" {
				pending := model.NFTCollectorPendingBatch{SourceKey: "nft:local", GenerationKey: input.CounterGeneration, ProcessIdentity: "proc", StreamKey: "nft:cumulative", BatchKey: "pending", AckToken: "ack", FirstSequence: 18, LastSequence: 18, PayloadJSON: "{}", State: "pending", CreatedAt: now.Unix()}
				if err := gdb.Create(&pending).Error; err != nil {
					t.Fatal(err)
				}
			}
			args := RadiusRetirementNoTrafficCheckpointInput{IntentID: input.IntentID, WorkerID: input.WorkerID, ClaimToken: input.ClaimToken, ExpectedCheckpoint: checkpoint, NextCheckpoint: model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id, StreamKey: checkpoint.StreamKey, LastSequence: checkpoint.LastSequence, SnapshotJSON: `{"version":1,"clients":[]}`, UpdatedAt: now.Add(time.Second).Unix()}, Now: now.Add(time.Second)}
			if tc == "stale_cursor" {
				if err := gdb.Model(&model.CollectorCheckpoint{}).Where("id = ?", checkpoint.Id).Update("snapshot_json", `{"version":1,"clients":[{"clientIdentity":"other","groupId":99}]}`).Error; err != nil {
					t.Fatal(err)
				}
			}
			err := CommitRadiusRetirementNoTrafficCheckpoint(gdb, args)
			if tc == "pending_batch" && !errors.Is(err, ErrRadiusAllocationPendingCollectorBatch) {
				t.Fatalf("err=%v", err)
			}
			if tc == "stale_cursor" && !errors.Is(err, ErrRadiusAllocationState) {
				t.Fatalf("err=%v", err)
			}
			var intent model.RadiusRetirementIntent
			if err := gdb.First(&intent, input.IntentID).Error; err != nil {
				t.Fatal(err)
			}
			if intent.TrafficFoldState != "pending" {
				t.Fatalf("traffic fold unexpectedly completed: %q", intent.TrafficFoldState)
			}
		})
	}
}

func TestRadiusRetirementSharedCounterKeepsCheckpointForRemainingSession(t *testing.T) {
	gdb, now := radiusFoldSampleTestDB(t)
	input := radiusFoldSampleTestInput(now)
	if err := StageRadiusAllocationFoldSample(gdb, input); err != nil {
		t.Fatal(err)
	}
	var source model.CollectorSource
	if err := gdb.Create(&model.CollectorSource{SourceKey: "nft:local", SourceType: "nftables", State: model.CollectorSourceActive}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.First(&source, "source_key = ?", "nft:local").Error; err != nil {
		t.Fatal(err)
	}
	generation := model.CollectorGeneration{SourceID: source.Id, GenerationKey: input.CounterGeneration, State: model.CollectorGenerationOpen}
	if err := gdb.Create(&generation).Error; err != nil {
		t.Fatal(err)
	}
	previous := `{"version":1,"clients":[{"clientIdentity":"client-1","groupId":12}]}`
	checkpoint := model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id, StreamKey: "nft:cumulative", LastSequence: 23, SnapshotJSON: previous, UpdatedAt: now.Unix()}
	if err := gdb.Create(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	binding := model.NftQuotaBinding{GenerationKey: input.CounterGeneration, Protocol: "wireguard", MatchIP: "192.0.2.11", ClientIdentity: "client-1", GroupID: 12, UpCounterName: input.UpCounterName, DownCounterName: input.DownCounterName, State: "active"}
	if err := gdb.Create(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&model.NftQuotaBindingSession{SessionKey: "another-live-session", BindingID: binding.Id, State: "active"}).Error; err != nil {
		t.Fatal(err)
	}
	args := RadiusRetirementNoTrafficCheckpointInput{IntentID: input.IntentID, WorkerID: input.WorkerID, ClaimToken: input.ClaimToken, ExpectedCheckpoint: checkpoint, Now: now.Add(time.Second)}
	if err := CommitRadiusRetirementSharedCounterFold(gdb, args); err != nil {
		t.Fatal(err)
	}
	var got model.CollectorCheckpoint
	if err := gdb.First(&got, checkpoint.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.SnapshotJSON != previous || got.LastSequence != checkpoint.LastSequence {
		t.Fatalf("shared checkpoint moved: %+v", got)
	}
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, input.IntentID).Error; err != nil {
		t.Fatal(err)
	}
	if intent.TrafficFoldState != "completed" {
		t.Fatalf("traffic fold state=%q", intent.TrafficFoldState)
	}
}

func TestRadiusRetirementSharedCounterRequiresAnotherLiveSession(t *testing.T) {
	gdb, now := radiusFoldSampleTestDB(t)
	input := radiusFoldSampleTestInput(now)
	if err := StageRadiusAllocationFoldSample(gdb, input); err != nil {
		t.Fatal(err)
	}
	var source model.CollectorSource
	if err := gdb.Create(&model.CollectorSource{SourceKey: "nft:local", SourceType: "nftables", State: model.CollectorSourceActive}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.First(&source, "source_key = ?", "nft:local").Error; err != nil {
		t.Fatal(err)
	}
	generation := model.CollectorGeneration{SourceID: source.Id, GenerationKey: input.CounterGeneration, State: model.CollectorGenerationOpen}
	if err := gdb.Create(&generation).Error; err != nil {
		t.Fatal(err)
	}
	checkpoint := model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id, StreamKey: "nft:cumulative", LastSequence: 23, SnapshotJSON: `{"version":1,"clients":[{"clientIdentity":"client-1","groupId":12}]}`, UpdatedAt: now.Unix()}
	if err := gdb.Create(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	args := RadiusRetirementNoTrafficCheckpointInput{IntentID: input.IntentID, WorkerID: input.WorkerID, ClaimToken: input.ClaimToken, ExpectedCheckpoint: checkpoint, Now: now.Add(time.Second)}
	if err := CommitRadiusRetirementSharedCounterFold(gdb, args); !errors.Is(err, ErrRadiusAllocationNoSharedCounterSession) {
		t.Fatalf("error=%v", err)
	}
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, input.IntentID).Error; err != nil {
		t.Fatal(err)
	}
	if intent.TrafficFoldState != "pending" {
		t.Fatalf("fold state changed without sibling: %q", intent.TrafficFoldState)
	}
}
