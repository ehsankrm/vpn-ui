package database

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RadiusAllocationFoldSampleInput is a final, allocation-fenced NFT counter sample.
// It is source evidence only; quota attribution and ledger application are separate.
type RadiusAllocationFoldSampleInput struct {
	IntentID           int
	WorkerID           string
	ClaimToken         string
	SampleID           string
	VictimSessionKey   string
	VictimOwnerVersion uint64
	CounterGeneration  string
	KernelBootID       string
	RulesetIdentity    string
	UpCounterName      string
	DownCounterName    string
	UpBytes            int64
	DownBytes          int64
	SampledAt          time.Time
	Now                time.Time
}

type radiusAllocationFoldSamplePayload struct {
	IntentID           int    `json:"intentId"`
	SampleID           string `json:"sampleId"`
	VictimSessionKey   string `json:"victimSessionKey"`
	VictimOwnerVersion uint64 `json:"victimOwnerVersion"`
	CounterGeneration  string `json:"counterGeneration"`
	KernelBootID       string `json:"kernelBootId"`
	RulesetIdentity    string `json:"rulesetIdentity"`
	UpCounterName      string `json:"upCounterName"`
	DownCounterName    string `json:"downCounterName"`
	UpBytes            int64  `json:"upBytes"`
	DownBytes          int64  `json:"downBytes"`
	SampledAt          int64  `json:"sampledAt"`
}

var ErrRadiusAllocationPendingCollectorBatch = errors.New("radius allocation: NFT collector batch is pending")
var ErrRadiusAllocationNoSharedCounterSession = errors.New("radius allocation: no other active session shares this counter")
var ErrRadiusAllocationSharedCounterActive = errors.New("radius allocation: another active session still shares this counter")

// StageRadiusAllocationFoldSample durably spools one immutable final sample for the
// exact currently claimed retirement intent. Callers must hold the NFT coordinator's
// lifecycle lock so no collector snapshot can race this final sample. As a second
// fail-closed guard, this transaction refuses to stage a new sample while an NFT
// source batch for the same generation is awaiting commit/acknowledgement.
// Identical retries are verified no-ops; changed payloads are rejected. This function
// deliberately does not mark traffic_fold completed or write quota ledger entries.
func StageRadiusAllocationFoldSample(gdb *gorm.DB, input RadiusAllocationFoldSampleInput) error {
	if gdb == nil || input.IntentID <= 0 ||
		!safeNftQuotaToken(strings.TrimSpace(input.WorkerID)) ||
		!safeNftQuotaToken(strings.TrimSpace(input.ClaimToken)) ||
		!safeNftQuotaToken(strings.TrimSpace(input.SampleID)) ||
		strings.TrimSpace(input.VictimSessionKey) == "" ||
		input.VictimOwnerVersion == 0 ||
		strings.TrimSpace(input.CounterGeneration) == "" ||
		strings.TrimSpace(input.KernelBootID) == "" ||
		strings.TrimSpace(input.RulesetIdentity) == "" ||
		strings.TrimSpace(input.UpCounterName) == "" ||
		strings.TrimSpace(input.DownCounterName) == "" ||
		input.UpCounterName == input.DownCounterName ||
		input.UpBytes < 0 || input.DownBytes < 0 || input.SampledAt.IsZero() {
		return ErrRadiusAllocationInput
	}
	input.SampleID = strings.TrimSpace(input.SampleID)
	input.WorkerID = strings.TrimSpace(input.WorkerID)
	input.ClaimToken = strings.TrimSpace(input.ClaimToken)
	if input.Now.IsZero() {
		input.Now = time.Now()
	}
	payload := radiusAllocationFoldSamplePayload{
		IntentID: input.IntentID, SampleID: input.SampleID,
		VictimSessionKey: input.VictimSessionKey, VictimOwnerVersion: input.VictimOwnerVersion,
		CounterGeneration: input.CounterGeneration, KernelBootID: input.KernelBootID,
		RulesetIdentity: input.RulesetIdentity, UpCounterName: input.UpCounterName,
		DownCounterName: input.DownCounterName, UpBytes: input.UpBytes,
		DownBytes: input.DownBytes, SampledAt: input.SampledAt.Unix(),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(encoded)
	hash := hex.EncodeToString(sum[:])
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()
	return gdb.Transaction(func(tx *gorm.DB) error {
		var intent model.RadiusRetirementIntent
		if err := tx.Where("id = ?", input.IntentID).First(&intent).Error; err != nil {
			return err
		}
		// Validate the retirement/time fence before checking sample ownership so
		// malformed timestamps fail closed with a state error, independent of IDs.
		// The final sample must follow the durable tunnel-stop marker and cannot
		// claim a timestamp later than the caller's observation time.
		if intent.TunnelTerminationState != "completed" || intent.TunnelTerminatedAt <= 0 ||
			payload.SampledAt < intent.TunnelTerminatedAt || payload.SampledAt > input.Now.Unix() {
			return ErrRadiusAllocationState
		}
		if intent.VictimSessionKey != input.VictimSessionKey ||
			intent.VictimOwnerVersion != input.VictimOwnerVersion ||
			(intent.CounterGeneration != "" && intent.CounterGeneration != input.CounterGeneration) ||
			(intent.CounterSampleID != "" && intent.CounterSampleID != input.SampleID) {
			return ErrRadiusAllocationConflict
		}
		var existing model.RadiusAllocationFoldSample
		err := tx.Where("intent_id = ? AND sample_id = ?", input.IntentID, input.SampleID).First(&existing).Error
		if err == nil {
			if existing.PayloadHash != hash ||
				existing.VictimSessionKey != payload.VictimSessionKey ||
				existing.VictimOwnerVersion != payload.VictimOwnerVersion ||
				existing.CounterGeneration != payload.CounterGeneration ||
				existing.KernelBootID != payload.KernelBootID ||
				existing.RulesetIdentity != payload.RulesetIdentity ||
				existing.UpCounterName != payload.UpCounterName ||
				existing.DownCounterName != payload.DownCounterName ||
				existing.UpBytes != payload.UpBytes || existing.DownBytes != payload.DownBytes ||
				existing.SampledAt != payload.SampledAt {
				return ErrRadiusAllocationConflict
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if intent.State != radiusRetirementProcessing ||
			intent.TunnelTerminationState != "completed" ||
			intent.ClaimedBy != input.WorkerID || intent.ClaimToken != input.ClaimToken ||
			intent.LeaseExpiresAt <= input.Now.Unix() {
			return ErrRadiusAllocationState
		}
		var pendingBatches int64
		if err := tx.Model(&model.NFTCollectorPendingBatch{}).
			Where("source_key = ? AND generation_key = ? AND state = ?", "nft:local", input.CounterGeneration, "pending").
			Count(&pendingBatches).Error; err != nil {
			return err
		}
		if pendingBatches != 0 {
			return ErrRadiusAllocationPendingCollectorBatch
		}
		sample := model.RadiusAllocationFoldSample{
			IntentID: input.IntentID, SampleID: input.SampleID,
			VictimSessionKey:   payload.VictimSessionKey,
			VictimOwnerVersion: payload.VictimOwnerVersion,
			CounterGeneration:  payload.CounterGeneration, KernelBootID: payload.KernelBootID,
			RulesetIdentity: payload.RulesetIdentity, UpCounterName: payload.UpCounterName,
			DownCounterName: payload.DownCounterName, UpBytes: payload.UpBytes,
			DownBytes: payload.DownBytes, SampledAt: payload.SampledAt, PayloadHash: hash,
			CreatedAt: input.Now.Unix(),
		}
		result := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "intent_id"}, {Name: "sample_id"}},
			DoNothing: true,
		}).Create(&sample)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			// A competing process inserted the same key. Verify its complete payload.
			if err := tx.Where("intent_id = ? AND sample_id = ?", input.IntentID, input.SampleID).First(&existing).Error; err != nil {
				return err
			}
			if existing.PayloadHash != hash {
				return ErrRadiusAllocationConflict
			}
		}
		updated := tx.Model(&model.RadiusRetirementIntent{}).
			Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?",
				input.IntentID, radiusRetirementProcessing, input.WorkerID, input.ClaimToken, input.Now.Unix()).
			Where("(counter_generation = '' OR counter_generation = ?) AND (counter_sample_id = '' OR counter_sample_id = ?)",
				input.CounterGeneration, input.SampleID).
			Updates(map[string]any{"counter_generation": input.CounterGeneration,
				"counter_sample_id": input.SampleID, "updated_at": input.Now.Unix()})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrRadiusAllocationState
		}
		return nil
	})
}

// LoadRadiusAllocationFoldSample returns only the immutable final sample bound to
// the caller's current retirement claim. It verifies the complete payload hash and
// the exact victim/generation/sample fence before service code uses counter values.
func LoadRadiusAllocationFoldSample(
	gdb *gorm.DB,
	intentID int,
	sampleID, workerID, claimToken string,
	now time.Time,
) (model.RadiusRetirementIntent, model.RadiusAllocationFoldSample, error) {
	var intent model.RadiusRetirementIntent
	var sample model.RadiusAllocationFoldSample
	sampleID, workerID, claimToken = strings.TrimSpace(sampleID), strings.TrimSpace(workerID), strings.TrimSpace(claimToken)
	if gdb == nil || intentID <= 0 || !safeNftQuotaToken(sampleID) ||
		!safeNftQuotaToken(workerID) || !safeNftQuotaToken(claimToken) {
		return intent, sample, ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	err := gdb.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", intentID).First(&intent).Error; err != nil {
			return err
		}
		if intent.State != radiusRetirementProcessing || intent.ClaimedBy != workerID ||
			intent.ClaimToken != claimToken || intent.LeaseExpiresAt <= now.Unix() ||
			intent.TunnelTerminationState != "completed" || intent.TunnelTerminatedAt <= 0 ||
			intent.CounterSampleID != sampleID || intent.CounterGeneration == "" {
			return ErrRadiusAllocationState
		}
		if err := tx.Where("intent_id = ? AND sample_id = ?", intentID, sampleID).First(&sample).Error; err != nil {
			return err
		}
		if sample.VictimSessionKey != intent.VictimSessionKey ||
			sample.VictimOwnerVersion != intent.VictimOwnerVersion ||
			sample.CounterGeneration != intent.CounterGeneration ||
			sample.SampledAt < intent.TunnelTerminatedAt ||
			sample.KernelBootID == "" || sample.RulesetIdentity == "" ||
			sample.UpCounterName == "" || sample.DownCounterName == "" ||
			sample.UpCounterName == sample.DownCounterName || sample.UpBytes < 0 || sample.DownBytes < 0 {
			return ErrRadiusAllocationConflict
		}
		payload := radiusAllocationFoldSamplePayload{
			IntentID: sample.IntentID, SampleID: sample.SampleID,
			VictimSessionKey: sample.VictimSessionKey, VictimOwnerVersion: sample.VictimOwnerVersion,
			CounterGeneration: sample.CounterGeneration, KernelBootID: sample.KernelBootID,
			RulesetIdentity: sample.RulesetIdentity, UpCounterName: sample.UpCounterName,
			DownCounterName: sample.DownCounterName, UpBytes: sample.UpBytes,
			DownBytes: sample.DownBytes, SampledAt: sample.SampledAt,
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(encoded)
		if sample.PayloadHash != hex.EncodeToString(sum[:]) {
			return ErrRadiusAllocationConflict
		}
		return nil
	})
	if err != nil {
		return model.RadiusRetirementIntent{}, model.RadiusAllocationFoldSample{}, err
	}
	return intent, sample, nil
}

// RadiusRetirementNoTrafficCheckpointInput atomically removes a retired client's
// unchanged counter pair from the durable checkpoint and completes traffic_fold.
type RadiusRetirementNoTrafficCheckpointInput struct {
	IntentID           int
	WorkerID           string
	ClaimToken         string
	ExpectedCheckpoint model.CollectorCheckpoint
	NextCheckpoint     model.CollectorCheckpoint
	Now                time.Time
}

// CommitRadiusRetirementNoTrafficCheckpoint is the no-ledger counterpart to a
// final collector batch. It requires an exact immutable final sample, no pending
// source batch, and an unchanged checkpoint. The checkpoint CAS and traffic_fold
// completion share one transaction, so a crash cannot leave half-completed work.
func CommitRadiusRetirementNoTrafficCheckpoint(gdb *gorm.DB, input RadiusRetirementNoTrafficCheckpointInput) error {
	if gdb == nil || input.IntentID <= 0 ||
		!safeNftQuotaToken(strings.TrimSpace(input.WorkerID)) ||
		!safeNftQuotaToken(strings.TrimSpace(input.ClaimToken)) {
		return ErrRadiusAllocationInput
	}
	if input.Now.IsZero() {
		input.Now = time.Now()
	}
	expected, next := input.ExpectedCheckpoint, input.NextCheckpoint
	if expected.Id <= 0 || expected.SourceID <= 0 || expected.GenerationID <= 0 || expected.StreamKey == "" ||
		next.SourceID != expected.SourceID || next.GenerationID != expected.GenerationID ||
		next.StreamKey != expected.StreamKey || next.LastSequence != expected.LastSequence ||
		next.SnapshotJSON == "" || !json.Valid([]byte(next.SnapshotJSON)) ||
		next.SnapshotJSON == expected.SnapshotJSON {
		return ErrRadiusAllocationInput
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()
	return gdb.Transaction(func(tx *gorm.DB) error {
		var intent model.RadiusRetirementIntent
		if err := tx.Where("id = ?", input.IntentID).First(&intent).Error; err != nil {
			return err
		}
		if intent.State != radiusRetirementProcessing || intent.ClaimedBy != input.WorkerID ||
			intent.ClaimToken != input.ClaimToken || intent.LeaseExpiresAt <= input.Now.Unix() ||
			intent.TunnelTerminationState != "completed" || intent.TunnelTerminatedAt <= 0 ||
			intent.CounterGeneration == "" || intent.CounterSampleID == "" {
			return ErrRadiusAllocationState
		}
		var sample model.RadiusAllocationFoldSample
		if err := tx.Where("intent_id = ? AND sample_id = ?", intent.Id, intent.CounterSampleID).First(&sample).Error; err != nil {
			return err
		}
		if sample.VictimSessionKey != intent.VictimSessionKey ||
			sample.VictimOwnerVersion != intent.VictimOwnerVersion ||
			sample.CounterGeneration != intent.CounterGeneration ||
			sample.SampledAt < intent.TunnelTerminatedAt ||
			sample.UpBytes < 0 || sample.DownBytes < 0 ||
			sample.KernelBootID == "" || sample.RulesetIdentity == "" ||
			sample.UpCounterName == "" || sample.DownCounterName == "" ||
			sample.UpCounterName == sample.DownCounterName {
			return ErrRadiusAllocationConflict
		}
		payload := radiusAllocationFoldSamplePayload{
			IntentID: sample.IntentID, SampleID: sample.SampleID,
			VictimSessionKey: sample.VictimSessionKey, VictimOwnerVersion: sample.VictimOwnerVersion,
			CounterGeneration: sample.CounterGeneration, KernelBootID: sample.KernelBootID,
			RulesetIdentity: sample.RulesetIdentity, UpCounterName: sample.UpCounterName,
			DownCounterName: sample.DownCounterName, UpBytes: sample.UpBytes,
			DownBytes: sample.DownBytes, SampledAt: sample.SampledAt,
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(encoded)
		if sample.PayloadHash != hex.EncodeToString(sum[:]) {
			return ErrRadiusAllocationConflict
		}

		var source model.CollectorSource
		if err := tx.Where("source_key = ?", "nft:local").First(&source).Error; err != nil {
			return err
		}
		var generation model.CollectorGeneration
		if err := tx.Where("id = ? AND source_id = ? AND generation_key = ?",
			expected.GenerationID, source.Id, intent.CounterGeneration).First(&generation).Error; err != nil {
			return err
		}
		if generation.State != model.CollectorGenerationOpen {
			return ErrRadiusAllocationState
		}
		var pending int64
		if err := tx.Model(&model.NFTCollectorPendingBatch{}).
			Where("source_key = ? AND generation_key = ? AND state = ?", "nft:local", intent.CounterGeneration, "pending").
			Count(&pending).Error; err != nil {
			return err
		}
		if pending != 0 {
			return ErrRadiusAllocationPendingCollectorBatch
		}

		var checkpoint model.CollectorCheckpoint
		if err := tx.Where("id = ? AND source_id = ? AND generation_id = ? AND stream_key = ?",
			expected.Id, expected.SourceID, expected.GenerationID, expected.StreamKey).First(&checkpoint).Error; err != nil {
			return err
		}
		if intent.TrafficFoldState == "completed" {
			if checkpoint.LastSequence == next.LastSequence && checkpoint.SnapshotJSON == next.SnapshotJSON {
				return nil
			}
			return ErrRadiusAllocationConflict
		}
		if intent.TrafficFoldState != "pending" || checkpoint.LastSequence != expected.LastSequence ||
			checkpoint.SnapshotJSON != expected.SnapshotJSON {
			return ErrRadiusAllocationState
		}
		updatedCheckpoint := tx.Model(&model.CollectorCheckpoint{}).
			Where("id = ? AND last_sequence = ? AND snapshot_json = ?", expected.Id, expected.LastSequence, expected.SnapshotJSON).
			Updates(map[string]any{"snapshot_json": next.SnapshotJSON, "updated_at": next.UpdatedAt})
		if updatedCheckpoint.Error != nil {
			return updatedCheckpoint.Error
		}
		if updatedCheckpoint.RowsAffected != 1 {
			return ErrRadiusAllocationState
		}
		updatedIntent := tx.Model(&model.RadiusRetirementIntent{}).
			Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ? AND traffic_fold_state = ?",
				intent.Id, radiusRetirementProcessing, input.WorkerID, input.ClaimToken, input.Now.Unix(), "pending").
			Updates(map[string]any{"traffic_fold_state": "completed", "updated_at": input.Now.Unix()})
		if updatedIntent.Error != nil {
			return updatedIntent.Error
		}
		if updatedIntent.RowsAffected != 1 {
			return ErrRadiusAllocationState
		}
		return nil
	})
}

// CommitRadiusRetirementSharedCounterFold completes a retirement without moving
// the shared client/group checkpoint when another authenticated session still
// uses the same cumulative counter pair. The remaining session's future collector
// batch must account for all bytes since the last checkpoint exactly once.
func CommitRadiusRetirementSharedCounterFold(gdb *gorm.DB, input RadiusRetirementNoTrafficCheckpointInput) error {
	if gdb == nil || input.IntentID <= 0 ||
		!safeNftQuotaToken(strings.TrimSpace(input.WorkerID)) ||
		!safeNftQuotaToken(strings.TrimSpace(input.ClaimToken)) {
		return ErrRadiusAllocationInput
	}
	if input.Now.IsZero() {
		input.Now = time.Now()
	}
	return gdb.Transaction(func(tx *gorm.DB) error {
		var intent model.RadiusRetirementIntent
		if err := tx.Where("id = ?", input.IntentID).First(&intent).Error; err != nil {
			return err
		}
		if intent.TrafficFoldState == "completed" {
			return nil
		}
		if intent.State != radiusRetirementProcessing || intent.ClaimedBy != input.WorkerID ||
			intent.ClaimToken != input.ClaimToken || intent.LeaseExpiresAt <= input.Now.Unix() ||
			intent.TunnelTerminationState != "completed" || intent.TunnelTerminatedAt <= 0 ||
			intent.CounterGeneration == "" || intent.CounterSampleID == "" {
			return ErrRadiusAllocationState
		}
		var sample model.RadiusAllocationFoldSample
		if err := tx.Where("intent_id = ? AND sample_id = ?", intent.Id, intent.CounterSampleID).First(&sample).Error; err != nil {
			return err
		}
		if sample.VictimSessionKey != intent.VictimSessionKey || sample.VictimOwnerVersion != intent.VictimOwnerVersion ||
			sample.CounterGeneration != intent.CounterGeneration || sample.SampledAt < intent.TunnelTerminatedAt ||
			sample.SampledAt > input.Now.Unix() || sample.KernelBootID == "" || sample.RulesetIdentity == "" ||
			sample.UpCounterName == "" || sample.DownCounterName == "" || sample.UpCounterName == sample.DownCounterName ||
			sample.UpBytes < 0 || sample.DownBytes < 0 {
			return ErrRadiusAllocationConflict
		}
		payload := radiusAllocationFoldSamplePayload{
			IntentID: sample.IntentID, SampleID: sample.SampleID, VictimSessionKey: sample.VictimSessionKey,
			VictimOwnerVersion: sample.VictimOwnerVersion, CounterGeneration: sample.CounterGeneration,
			KernelBootID: sample.KernelBootID, RulesetIdentity: sample.RulesetIdentity,
			UpCounterName: sample.UpCounterName, DownCounterName: sample.DownCounterName,
			UpBytes: sample.UpBytes, DownBytes: sample.DownBytes, SampledAt: sample.SampledAt,
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(encoded)
		if sample.PayloadHash != hex.EncodeToString(sum[:]) {
			return ErrRadiusAllocationConflict
		}
		var source model.CollectorSource
		if err := tx.Where("source_key = ?", "nft:local").First(&source).Error; err != nil {
			return err
		}
		var generation model.CollectorGeneration
		if err := tx.Where("source_id = ? AND generation_key = ? AND state = ?", source.Id, intent.CounterGeneration, model.CollectorGenerationOpen).First(&generation).Error; err != nil {
			return ErrRadiusAllocationState
		}
		var checkpoint model.CollectorCheckpoint
		if err := tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?", source.Id, generation.Id, "nft:cumulative").First(&checkpoint).Error; err != nil {
			return err
		}
		if input.ExpectedCheckpoint.Id != checkpoint.Id || input.ExpectedCheckpoint.LastSequence != checkpoint.LastSequence ||
			input.ExpectedCheckpoint.SnapshotJSON != checkpoint.SnapshotJSON {
			return ErrRadiusAllocationState
		}
		var pending int64
		if err := tx.Model(&model.NFTCollectorPendingBatch{}).
			Where("source_key = ? AND generation_key = ? AND state = ?", "nft:local", intent.CounterGeneration, "pending").Count(&pending).Error; err != nil {
			return err
		}
		if pending != 0 {
			return ErrRadiusAllocationPendingCollectorBatch
		}
		var siblings int64
		if err := tx.Table("nft_quota_binding_sessions AS s").
			Joins("JOIN nft_quota_bindings AS b ON b.id = s.binding_id").
			Where("s.state = ? AND s.session_key <> ? AND b.state = ? AND b.generation_key = ? AND b.client_identity = ? AND b.group_id = ? AND b.up_counter_name = ? AND b.down_counter_name = ?",
				"active", intent.VictimSessionKey, "active", intent.CounterGeneration, intent.ClientIdentity, intent.GroupID, sample.UpCounterName, sample.DownCounterName).
			Count(&siblings).Error; err != nil {
			return err
		}
		if siblings == 0 {
			return ErrRadiusAllocationNoSharedCounterSession
		}
		updated := tx.Model(&model.RadiusRetirementIntent{}).
			Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ? AND traffic_fold_state = ? AND counter_sample_id = ?",
				intent.Id, radiusRetirementProcessing, input.WorkerID, input.ClaimToken, input.Now.Unix(), "pending", intent.CounterSampleID).
			Updates(map[string]any{"traffic_fold_state": "completed", "updated_at": input.Now.Unix()})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrRadiusAllocationState
		}
		return nil
	})
}
