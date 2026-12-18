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
	IntentID int
	WorkerID string
	ClaimToken string
	SampleID string
	VictimSessionKey string
	VictimOwnerVersion uint64
	CounterGeneration string
	KernelBootID string
	RulesetIdentity string
	UpCounterName string
	DownCounterName string
	UpBytes int64
	DownBytes int64
	SampledAt time.Time
	Now time.Time
}

type radiusAllocationFoldSamplePayload struct {
	IntentID int `json:"intentId"`
	SampleID string `json:"sampleId"`
	VictimSessionKey string `json:"victimSessionKey"`
	VictimOwnerVersion uint64 `json:"victimOwnerVersion"`
	CounterGeneration string `json:"counterGeneration"`
	KernelBootID string `json:"kernelBootId"`
	RulesetIdentity string `json:"rulesetIdentity"`
	UpCounterName string `json:"upCounterName"`
	DownCounterName string `json:"downCounterName"`
	UpBytes int64 `json:"upBytes"`
	DownBytes int64 `json:"downBytes"`
	SampledAt int64 `json:"sampledAt"`
}

var ErrRadiusAllocationPendingCollectorBatch = errors.New("radius allocation: NFT collector batch is pending")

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
	if input.Now.IsZero() { input.Now = time.Now() }
	payload := radiusAllocationFoldSamplePayload{
		IntentID: input.IntentID, SampleID: input.SampleID,
		VictimSessionKey: input.VictimSessionKey, VictimOwnerVersion: input.VictimOwnerVersion,
		CounterGeneration: input.CounterGeneration, KernelBootID: input.KernelBootID,
		RulesetIdentity: input.RulesetIdentity, UpCounterName: input.UpCounterName,
		DownCounterName: input.DownCounterName, UpBytes: input.UpBytes,
		DownBytes: input.DownBytes, SampledAt: input.SampledAt.Unix(),
	}
	encoded, err := json.Marshal(payload)
	if err != nil { return err }
	sum := sha256.Sum256(encoded)
	hash := hex.EncodeToString(sum[:])
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()
	return gdb.Transaction(func(tx *gorm.DB) error {
		var intent model.RadiusRetirementIntent
		if err := tx.Where("id = ?", input.IntentID).First(&intent).Error; err != nil { return err }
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
		if !errors.Is(err, gorm.ErrRecordNotFound) { return err }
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
			VictimSessionKey: payload.VictimSessionKey,
			VictimOwnerVersion: payload.VictimOwnerVersion,
			CounterGeneration: payload.CounterGeneration, KernelBootID: payload.KernelBootID,
			RulesetIdentity: payload.RulesetIdentity, UpCounterName: payload.UpCounterName,
			DownCounterName: payload.DownCounterName, UpBytes: payload.UpBytes,
			DownBytes: payload.DownBytes, SampledAt: payload.SampledAt, PayloadHash: hash,
			CreatedAt: input.Now.Unix(),
		}
		result := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "intent_id"}, {Name: "sample_id"}},
			DoNothing: true,
		}).Create(&sample)
		if result.Error != nil { return result.Error }
		if result.RowsAffected == 0 {
			// A competing process inserted the same key. Verify its complete payload.
			if err := tx.Where("intent_id = ? AND sample_id = ?", input.IntentID, input.SampleID).First(&existing).Error; err != nil { return err }
			if existing.PayloadHash != hash { return ErrRadiusAllocationConflict }
		}
		updated := tx.Model(&model.RadiusRetirementIntent{}).
			Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?",
				input.IntentID, radiusRetirementProcessing, input.WorkerID, input.ClaimToken, input.Now.Unix()).
			Where("(counter_generation = '' OR counter_generation = ?) AND (counter_sample_id = '' OR counter_sample_id = ?)",
				input.CounterGeneration, input.SampleID).
			Updates(map[string]any{"counter_generation": input.CounterGeneration,
				"counter_sample_id": input.SampleID, "updated_at": input.Now.Unix()})
		if updated.Error != nil { return updated.Error }
		if updated.RowsAffected != 1 { return ErrRadiusAllocationState }
		return nil
	})
}
