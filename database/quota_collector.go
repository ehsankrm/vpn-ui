package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"sort"
)

type QuotaBatchEvent struct {
	Journal model.CollectorJournal
	// Ledger preserves the legacy single-effect form; Effects supports split debits.
	Ledger  model.QuotaLedgerEntry
	Effects []model.QuotaLedgerEntry
}

func quotaBatchEventEffects(item QuotaBatchEvent) []model.QuotaLedgerEntry {
	if len(item.Effects) > 0 {
		return item.Effects
	}
	return []model.QuotaLedgerEntry{item.Ledger}
}

type RadiusRetirementBatchFold struct {
	IntentID          int
	WorkerID          string
	ClaimToken        string
	SampleID          string
	ExpectedUpBytes   int64
	ExpectedDownBytes int64
	Now               time.Time
}

type QuotaBatchCommit struct {
	Batch          model.CollectorBatch
	Checkpoint     model.CollectorCheckpoint
	Events         []QuotaBatchEvent
	RetirementFold *RadiusRetirementBatchFold
}

// CollectorSourceDescriptor is the stable identity an adapter presents to the engine.
// SourceKey is provisioned by the control plane; adapters must not invent a new key on restart.
type CollectorSourceDescriptor struct {
	SourceKey       string
	SourceType      string
	NodeID          int
	InstanceKey     string
	GenerationKey   string
	ProcessIdentity string
	StreamKey       string
}

// CollectorCursor is the last position committed by the engine for one source stream.
type CollectorCursor struct {
	SourceID     int
	GenerationID int
	StreamKey    string
	LastSequence int64
}

// CollectorSourceBatch contains source facts only. Financial effects are deliberately
// produced by a mapper owned by the accounting layer, never by a protocol adapter.
type CollectorSourceBatch struct {
	Batch      model.CollectorBatch
	Checkpoint model.CollectorCheckpoint
	Events     []model.CollectorJournal
	AckToken   string
}

// CollectorAdapter implementations perform source I/O only. FetchBatch must not mutate
// or acknowledge the source. It must replay an unacknowledged batch even when the
// supplied cursor already includes that batch. Acknowledge is called only after commit.
type CollectorAdapter interface {
	Descriptor() CollectorSourceDescriptor
	FetchBatch(context.Context, CollectorCursor) (CollectorSourceBatch, error)
	Acknowledge(context.Context, string) error
}

// CollectorEventMapper translates immutable source facts into accounting effects.
// It is a pure/local mapping boundary: implementations must not perform source I/O.
type CollectorEventMapper interface {
	MapBatch(context.Context, CollectorSourceDescriptor, CollectorSourceBatch) (QuotaBatchCommit, error)
}

// CollectorEngine owns the durable hand-off boundary between an adapter and quota journal.
// It deliberately does not register, start, or configure any real source adapter.
type CollectorEngine struct {
	DB      *gorm.DB
	Adapter CollectorAdapter
	Mapper  CollectorEventMapper
}

// IngestOnce fetches source facts, maps them, commits atomically, and only then acknowledges.
// If acknowledgement fails, retry is safe: the same committed batch is fully verified.
func (e *CollectorEngine) IngestOnce(ctx context.Context) error {
	if e == nil || e.DB == nil || e.Adapter == nil || e.Mapper == nil {
		return fmt.Errorf("%w: engine, database, adapter, and mapper are required", ErrCollectorAdapterContract)
	}
	descriptor := e.Adapter.Descriptor()
	if descriptor.SourceKey == "" || descriptor.SourceType == "" || descriptor.GenerationKey == "" || descriptor.StreamKey == "" {
		return fmt.Errorf("%w: source, generation, and stream identity are required", ErrCollectorAdapterContract)
	}

	var source model.CollectorSource
	err := e.DB.WithContext(ctx).Where("source_key = ?", descriptor.SourceKey).First(&source).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		source = model.CollectorSource{SourceKey: descriptor.SourceKey, SourceType: descriptor.SourceType, NodeID: descriptor.NodeID, InstanceKey: descriptor.InstanceKey, State: model.CollectorSourceActive}
		if err = e.DB.WithContext(ctx).Create(&source).Error; err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if source.SourceType != descriptor.SourceType || source.NodeID != descriptor.NodeID || source.InstanceKey != descriptor.InstanceKey {
		return fmt.Errorf("%w: source key is bound to a different identity", ErrCollectorAdapterContract)
	}

	var generation model.CollectorGeneration
	err = e.DB.WithContext(ctx).Where("source_id = ? AND generation_key = ?", source.Id, descriptor.GenerationKey).First(&generation).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("%w: collector generation must be explicitly prepared before ingestion (source=%s generation=%s)",
			ErrCollectorAdapterContract, descriptor.SourceKey, descriptor.GenerationKey)
	} else if err != nil {
		return err
	} else if generation.State != model.CollectorGenerationOpen || generation.ProcessIdentity != descriptor.ProcessIdentity {
		return fmt.Errorf("%w: generation is closed or process identity differs", ErrCollectorAdapterContract)
	}

	cursor := CollectorCursor{SourceID: source.Id, GenerationID: generation.Id, StreamKey: descriptor.StreamKey}
	var checkpoint model.CollectorCheckpoint
	err = e.DB.WithContext(ctx).Where("source_id = ? AND generation_id = ? AND stream_key = ?", source.Id, generation.Id, descriptor.StreamKey).First(&checkpoint).Error
	if err == nil {
		cursor.LastSequence = checkpoint.LastSequence
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	sourceBatch, err := e.Adapter.FetchBatch(ctx, cursor)
	if err != nil {
		return err
	}
	if sourceBatch.AckToken == "" || sourceBatch.Batch.BatchKey == "" || sourceBatch.Batch.SourceID != source.Id ||
		sourceBatch.Batch.GenerationID != generation.Id || sourceBatch.Batch.StreamKey != descriptor.StreamKey ||
		sourceBatch.Checkpoint.SourceID != source.Id || sourceBatch.Checkpoint.GenerationID != generation.Id ||
		sourceBatch.Checkpoint.StreamKey != descriptor.StreamKey || sourceBatch.Batch.EventCount != len(sourceBatch.Events) || len(sourceBatch.Events) == 0 {
		return fmt.Errorf("%w: source batch identity or cardinality is invalid", ErrCollectorAdapterContract)
	}
	if sourceBatch.Checkpoint.LastSequence != sourceBatch.Batch.LastSequence || sourceBatch.Batch.FirstSequence <= 0 || sourceBatch.Batch.LastSequence < sourceBatch.Batch.FirstSequence {
		return fmt.Errorf("%w: source batch sequence range is invalid", ErrCollectorAdapterContract)
	}
	for i, event := range sourceBatch.Events {
		if event.SourceID != source.Id || event.GenerationID != generation.Id || event.StreamKey != descriptor.StreamKey || event.EventKey == "" || event.PayloadHash == "" ||
			(i > 0 && event.Sequence <= sourceBatch.Events[i-1].Sequence) {
			return fmt.Errorf("%w: source event %d identity or order is invalid", ErrCollectorAdapterContract, i)
		}
	}
	if sourceBatch.Events[0].Sequence != sourceBatch.Batch.FirstSequence || sourceBatch.Events[len(sourceBatch.Events)-1].Sequence != sourceBatch.Batch.LastSequence {
		return fmt.Errorf("%w: source events do not match batch sequence range", ErrCollectorAdapterContract)
	}

	// If the source replays a batch whose commit already completed (for example
	// because the previous ACK was lost), verify its immutable source facts before
	// mapping. Mapping again could fail because the original debit exhausted the
	// allocation, even though this is a harmless replay.
	var committed model.CollectorBatch
	lookupErr := e.DB.WithContext(ctx).Where("batch_key = ?", sourceBatch.Batch.BatchKey).First(&committed).Error
	if lookupErr == nil {
		if committed.State != model.CollectorBatchApplied || !sameAdapterBatch(committed, sourceBatch.Batch) ||
			committed.CheckpointHash != checkpointSnapshotHash(sourceBatch.Checkpoint.SnapshotJSON) {
			return errors.New("quota batch: committed replay identity or checkpoint differs")
		}
		var storedEvents []model.CollectorJournal
		if err := e.DB.WithContext(ctx).Where("batch_id = ?", committed.Id).Order("sequence asc").Find(&storedEvents).Error; err != nil {
			return err
		}
		if len(storedEvents) != len(sourceBatch.Events) {
			return errors.New("quota batch: committed replay event count differs")
		}
		for i := range sourceBatch.Events {
			want := sourceBatch.Events[i]
			stored := storedEvents[i]
			// sameSourceEvent intentionally ignores database-owned fields. Validate
			// those fields separately before treating the committed batch as ACK-safe.
			if stored.BatchID != committed.Id || stored.State != model.CollectorEventApplied {
				return fmt.Errorf("quota batch: committed replay event %d is not durably applied", i)
			}
			if !sameSourceEvent(stored, want) {
				return fmt.Errorf("quota batch: committed replay event %d differs", i)
			}
		}
		if err := verifyCommittedCollectorEffects(e.DB.WithContext(ctx), committed.Id, storedEvents); err != nil {
			if errors.Is(err, ErrCollectorLegacyEffectsHash) {
				if recordErr := recordLegacyCollectorBatchReconciliation(e.DB.WithContext(ctx), committed); recordErr != nil {
					return fmt.Errorf("%w; failed to persist reconciliation record: %v", err, recordErr)
				}
			}
			return err
		}
		if err := e.Adapter.Acknowledge(ctx, sourceBatch.AckToken); err != nil {
			return fmt.Errorf("%w: %v", ErrCollectorAckPending, err)
		}
		return nil
	} else if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
		return lookupErr
	}

	commit, err := e.Mapper.MapBatch(ctx, descriptor, sourceBatch)
	if err != nil {
		return err
	}
	if !sameAdapterBatch(commit.Batch, sourceBatch.Batch) || commit.Checkpoint.SourceID != sourceBatch.Checkpoint.SourceID ||
		commit.Checkpoint.GenerationID != sourceBatch.Checkpoint.GenerationID || commit.Checkpoint.StreamKey != sourceBatch.Checkpoint.StreamKey ||
		commit.Checkpoint.LastSequence != sourceBatch.Checkpoint.LastSequence || commit.Checkpoint.SnapshotJSON != sourceBatch.Checkpoint.SnapshotJSON ||
		commit.Checkpoint.UpdatedAt != sourceBatch.Checkpoint.UpdatedAt || len(commit.Events) != len(sourceBatch.Events) {
		return fmt.Errorf("%w: mapper changed source batch or checkpoint", ErrCollectorAdapterContract)
	}
	for i := range sourceBatch.Events {
		if !sameSourceEvent(commit.Events[i].Journal, sourceBatch.Events[i]) {
			return fmt.Errorf("%w: mapper changed source event %d", ErrCollectorAdapterContract, i)
		}
	}
	if err := CommitQuotaBatch(e.DB.WithContext(ctx), commit); err != nil {
		return err
	}
	if err := e.Adapter.Acknowledge(ctx, sourceBatch.AckToken); err != nil {
		return fmt.Errorf("%w: %v", ErrCollectorAckPending, err)
	}
	return nil
}

// verifyCommittedCollectorEffects checks the durable financial graph before a
// source ACK is retried. It intentionally does not rerun the mapper: allocations
// may have been exhausted by the original commit. The aggregate invariant is the
// same one enforced on first commit: every source event's effects sum to -Bytes.

type collectorLedgerEffectDigest struct {
	SourceEventID      int
	IdempotencyKey     string
	OperationID        int
	OwnerUserID        int
	QuotaID            int
	CreditLotID        int
	RelatedCreditLotID int
	AllocationID       int
	AccountID          int
	EntryType          string
	DeltaBytes         int64
	MetadataJSON       string
	CreatedAt          int64
}

// collectorEffectsHash hashes the exact persisted ledger payload for one batch.
// Database-generated row IDs are deliberately excluded; every financial field is included.
func collectorEffectsHash(db *gorm.DB, batchID int) (string, error) {
	var journals []model.CollectorJournal
	if err := db.Where("batch_id = ?", batchID).Order("sequence asc").Find(&journals).Error; err != nil {
		return "", fmt.Errorf("quota batch: effects fingerprint journal lookup: %w", err)
	}
	if len(journals) == 0 {
		return "", errors.New("quota batch: effects fingerprint has no journal rows")
	}
	ids := make([]int, 0, len(journals))
	known := make(map[int]struct{}, len(journals))
	for _, journal := range journals {
		if journal.Id <= 0 || journal.BatchID != batchID {
			return "", errors.New("quota batch: effects fingerprint has invalid journal identity")
		}
		ids = append(ids, journal.Id)
		known[journal.Id] = struct{}{}
	}
	var ledger []model.QuotaLedgerEntry
	if err := db.Where("source_event_id IN ?", ids).Find(&ledger).Error; err != nil {
		return "", fmt.Errorf("quota batch: effects fingerprint ledger lookup: %w", err)
	}
	if len(ledger) == 0 {
		return "", errors.New("quota batch: effects fingerprint has no financial effects")
	}
	canonical := make([]collectorLedgerEffectDigest, 0, len(ledger))
	keys := make(map[string]struct{}, len(ledger))
	for _, entry := range ledger {
		if _, ok := known[entry.SourceEventID]; !ok || entry.IdempotencyKey == "" {
			return "", errors.New("quota batch: effects fingerprint found an unlinked or unidentified ledger row")
		}
		if _, duplicate := keys[entry.IdempotencyKey]; duplicate {
			return "", errors.New("quota batch: effects fingerprint found duplicate idempotency keys")
		}
		keys[entry.IdempotencyKey] = struct{}{}
		canonical = append(canonical, collectorLedgerEffectDigest{
			SourceEventID: entry.SourceEventID, IdempotencyKey: entry.IdempotencyKey,
			OperationID: entry.OperationID, OwnerUserID: entry.OwnerUserID, QuotaID: entry.QuotaID,
			CreditLotID: entry.CreditLotID, RelatedCreditLotID: entry.RelatedCreditLotID,
			AllocationID: entry.AllocationID, AccountID: entry.AccountID, EntryType: entry.EntryType,
			DeltaBytes: entry.DeltaBytes, MetadataJSON: entry.MetadataJSON, CreatedAt: entry.CreatedAt,
		})
	}
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].SourceEventID != canonical[j].SourceEventID {
			return canonical[i].SourceEventID < canonical[j].SourceEventID
		}
		return canonical[i].IdempotencyKey < canonical[j].IdempotencyKey
	})
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("quota batch: encode effects fingerprint: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func verifyCommittedCollectorEffects(db *gorm.DB, batchID int, events []model.CollectorJournal) error {
	for i, event := range events {
		var effects []model.QuotaLedgerEntry
		if err := db.Where("source_event_id = ?", event.Id).Order("id asc").Find(&effects).Error; err != nil {
			return fmt.Errorf("quota batch: committed replay event %d ledger lookup: %w", i, err)
		}
		if len(effects) == 0 {
			return fmt.Errorf("quota batch: committed replay event %d has no financial effects", i)
		}
		var total int64
		for j, effect := range effects {
			if effect.SourceEventID != event.Id || effect.IdempotencyKey == "" || effect.EntryType == "" {
				return fmt.Errorf("quota batch: committed replay event %d effect %d has invalid identity", i, j)
			}
			if (effect.DeltaBytes > 0 && total > int64(^uint64(0)>>1)-effect.DeltaBytes) ||
				(effect.DeltaBytes < 0 && total < -int64(^uint64(0)>>1)-effect.DeltaBytes) {
				return fmt.Errorf("quota batch: committed replay event %d effect total overflows", i)
			}
			total += effect.DeltaBytes
		}
		if event.Bytes < 0 || total != -event.Bytes {
			return fmt.Errorf("quota batch: committed replay event %d ledger total differs from source bytes", i)
		}
	}
	var actualCount int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("source_event_id IN (?)",
		db.Model(&model.CollectorJournal{}).Select("id").Where("batch_id = ?", batchID)).Count(&actualCount).Error; err != nil {
		return err
	}
	var expectedCount int64
	for _, event := range events {
		var count int64
		if err := db.Model(&model.QuotaLedgerEntry{}).Where("source_event_id = ?", event.Id).Count(&count).Error; err != nil {
			return err
		}
		expectedCount += count
	}
	if actualCount != expectedCount {
		return errors.New("quota batch: committed replay contains unexpected ledger rows")
	}
	var batch model.CollectorBatch
	if err := db.First(&batch, batchID).Error; err != nil {
		return fmt.Errorf("quota batch: committed replay batch lookup: %w", err)
	}
	if batch.EffectsHash == "" {
		return ErrCollectorLegacyEffectsHash
	}
	actualHash, err := collectorEffectsHash(db, batchID)
	if err != nil {
		return err
	}
	if actualHash != batch.EffectsHash {
		return errors.New("quota batch: committed financial effects fingerprint mismatch")
	}
	return nil
}

func sameAdapterBatch(a, b model.CollectorBatch) bool {
	return a.BatchKey == b.BatchKey && a.SourceID == b.SourceID && a.GenerationID == b.GenerationID && a.StreamKey == b.StreamKey &&
		a.FirstSequence == b.FirstSequence && a.LastSequence == b.LastSequence && a.EventCount == b.EventCount &&
		a.CreatedAt == b.CreatedAt && a.AppliedAt == b.AppliedAt
}

func sameSourceEvent(mapped, source model.CollectorJournal) bool {
	mapped.Id, mapped.BatchID, mapped.State = 0, 0, ""
	source.Id, source.BatchID, source.State = 0, 0, ""
	return reflect.DeepEqual(mapped, source)
}

var (
	ErrCollectorAdapterContract   = errors.New("collector adapter contract violation")
	ErrCollectorAckPending        = errors.New("collector batch committed; source acknowledgement is pending")
	ErrCollectorLegacyEffectsHash = errors.New("quota batch: legacy batch has no financial effects fingerprint; reconciliation is required before ACK")
)

// recordLegacyCollectorBatchReconciliation creates one durable, non-financial
// reconciliation item per legacy batch. It never estimates or changes usage.
func recordLegacyCollectorBatchReconciliation(db *gorm.DB, batch model.CollectorBatch) error {
	details, err := json.Marshal(map[string]any{
		"batchKey":          batch.BatchKey,
		"batchId":           batch.Id,
		"reason":            "missing_effects_hash",
		"financialMutation": false,
	})
	if err != nil {
		return err
	}
	item := model.CollectorReconciliation{
		ReconciliationKey:    fmt.Sprintf("legacy-effects-hash:batch:%d", batch.Id),
		SourceID:             batch.SourceID,
		GenerationID:         batch.GenerationID,
		StreamKey:            batch.StreamKey,
		Reason:               "legacy_batch_missing_effects_hash",
		ExpectedFromSequence: batch.FirstSequence,
		ExpectedToSequence:   batch.LastSequence,
		DetailsJSON:          string(details),
		State:                "open",
		CreatedAt:            time.Now().Unix(),
	}
	return db.Where("reconciliation_key = ?", item.ReconciliationKey).FirstOrCreate(&item).Error
}

func CommitQuotaBatch(gdb *gorm.DB, input QuotaBatchCommit) error {
	return commitQuotaBatchWithHook(gdb, input, nil)
}

// Kept as a small failure seam for rollback tests.
func commitQuotaBatch(gdb *gorm.DB, input QuotaBatchCommit, beforeCommit func() error) error {
	if beforeCommit == nil {
		return commitQuotaBatchWithHook(gdb, input, nil)
	}
	return commitQuotaBatchWithHook(gdb, input, func(stage string) error {
		if stage == "before_commit" {
			return beforeCommit()
		}
		return nil
	})
}

// commitQuotaBatchWithHook makes batch, source facts, financial effects, and checkpoint
// one SQLite transaction. Hook points exist only to exercise process-crash recovery tests.
func commitQuotaBatchWithHook(gdb *gorm.DB, input QuotaBatchCommit, hook func(string) error) error {
	if gdb == nil {
		return errors.New("quota batch: nil database")
	}
	if input.Batch.BatchKey == "" || input.Batch.SourceID <= 0 || input.Batch.GenerationID <= 0 || input.Batch.StreamKey == "" {
		return errors.New("quota batch: batch identity is incomplete")
	}
	if len(input.Events) == 0 || input.Batch.EventCount != len(input.Events) {
		return errors.New("quota batch: event count mismatch")
	}
	if input.Checkpoint.SourceID != input.Batch.SourceID || input.Checkpoint.GenerationID != input.Batch.GenerationID ||
		input.Checkpoint.StreamKey != input.Batch.StreamKey || input.Checkpoint.LastSequence != input.Batch.LastSequence {
		return errors.New("quota batch: checkpoint does not match batch")
	}
	if input.Batch.FirstSequence <= 0 || input.Batch.LastSequence < input.Batch.FirstSequence {
		return errors.New("quota batch: invalid sequence range")
	}
	input.Batch.CheckpointHash = checkpointSnapshotHash(input.Checkpoint.SnapshotJSON)
	runHook := func(stage string) error {
		if hook != nil {
			return hook(stage)
		}
		return nil
	}

	return gdb.Transaction(func(tx *gorm.DB) error {
		var existing model.CollectorBatch
		err := tx.Where("batch_key = ?", input.Batch.BatchKey).First(&existing).Error
		if err == nil {
			if err := verifyQuotaBatchRetry(tx, existing, input); err != nil {
				return err
			}
			return verifyRadiusRetirementBatchFold(tx, input.RetirementFold, input.Checkpoint, input.Events)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		// A committed replay (for example after a lost source ACK) is verified before
		// checking the current cursor, which may already include this batch.
		previous := int64(0)
		if err := tx.Model(&model.CollectorCheckpoint{}).Where("source_id = ? AND generation_id = ? AND stream_key = ?", input.Batch.SourceID, input.Batch.GenerationID, input.Batch.StreamKey).Select("last_sequence").Scan(&previous).Error; err != nil {
			return err
		}
		for i, item := range input.Events {
			j := item.Journal
			if j.SourceID != input.Batch.SourceID || j.GenerationID != input.Batch.GenerationID || j.StreamKey != input.Batch.StreamKey || j.EventKey == "" || j.PayloadHash == "" || j.Sequence <= previous || j.Bytes < 0 || j.Direction == "" {
				return fmt.Errorf("quota batch: invalid event at index %d", i)
			}
			effects := quotaBatchEventEffects(item)
			if len(effects) == 0 {
				return fmt.Errorf("quota batch: event %d has no financial effects", i)
			}
			var totalDelta int64
			hasOverageOrUnmapped := false
			for effectIndex, effect := range effects {
				if effect.IdempotencyKey == "" || effect.EntryType == "" || effect.SourceEventID != 0 ||
					(effect.DeltaBytes > 0 && totalDelta > int64(^uint64(0)>>1)-effect.DeltaBytes) ||
					(effect.DeltaBytes < 0 && totalDelta < -int64(^uint64(0)>>1)-effect.DeltaBytes) {
					return fmt.Errorf("quota batch: invalid financial effect %d for event %d", effectIndex, i)
				}
				if effect.EntryType == "usage_overage" || effect.EntryType == "usage_unmapped" {
					hasOverageOrUnmapped = true
				}
				totalDelta += effect.DeltaBytes
			}
			if hasOverageOrUnmapped {
				if totalDelta > 0 || totalDelta < -j.Bytes {
					return fmt.Errorf("quota batch: financial effects for event %d out of range", i)
				}
			} else if totalDelta != -j.Bytes {
				return fmt.Errorf("quota batch: financial effects for event %d do not sum to source bytes", i)
			}
			previous = j.Sequence
		}
		if input.Events[0].Journal.Sequence != input.Batch.FirstSequence || previous != input.Batch.LastSequence {
			return errors.New("quota batch: sequence range does not match events")
		}
		var checkpoint model.CollectorCheckpoint
		checkpointErr := tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?",
			input.Checkpoint.SourceID, input.Checkpoint.GenerationID, input.Checkpoint.StreamKey).First(&checkpoint).Error
		if checkpointErr != nil && !errors.Is(checkpointErr, gorm.ErrRecordNotFound) {
			return checkpointErr
		}
		previousCheckpoint := checkpoint
		if input.RetirementFold != nil && checkpointErr != nil {
			return ErrRadiusAllocationState
		}
		currentSequence := int64(0)
		if checkpointErr == nil {
			currentSequence = checkpoint.LastSequence
		}
		if input.Batch.FirstSequence <= currentSequence {
			return errors.New("quota batch: sequence overlaps or precedes committed checkpoint")
		}

		// RADIUS usage events that carry exact allocation and credit-lot IDs update
		// their balance projections in this same transaction. Legacy collectors that
		// omit both IDs retain their existing journal/ledger-only behavior.
		radiusProjection, err := prepareRadiusQuotaUsageProjection(tx, input.Events)
		if err != nil {
			return err
		}

		batch := input.Batch
		batch.Id = 0
		batch.State = model.CollectorBatchPending
		if err := tx.Create(&batch).Error; err != nil {
			return err
		}
		if err := runHook("batch_created"); err != nil {
			return err
		}

		for i, item := range input.Events {
			journal := item.Journal
			journal.Id = 0
			journal.BatchID = batch.Id
			journal.State = model.CollectorEventPending
			if err := tx.Create(&journal).Error; err != nil {
				return err
			}
			if err := runHook("journal_created"); err != nil {
				return err
			}

			for effectIndex, effect := range quotaBatchEventEffects(item) {
				effect.Id = 0
				effect.SourceEventID = journal.Id
				if err := tx.Create(&effect).Error; err != nil {
					return fmt.Errorf("quota batch: ledger event %d effect %d: %w", i, effectIndex, err)
				}
				if err := runHook("ledger_created"); err != nil {
					return err
				}
			}
			if err := tx.Model(&model.CollectorJournal{}).Where("id = ?", journal.Id).
				Update("state", model.CollectorEventApplied).Error; err != nil {
				return err
			}
			if err := runHook("journal_applied"); err != nil {
				return err
			}
		}

		if errors.Is(checkpointErr, gorm.ErrRecordNotFound) {
			cp := input.Checkpoint
			cp.Id = 0
			if err := tx.Create(&cp).Error; err != nil {
				return err
			}
		} else if err := tx.Model(&model.CollectorCheckpoint{}).Where("id = ?", checkpoint.Id).
			Updates(map[string]any{"last_sequence": input.Checkpoint.LastSequence,
				"snapshot_json": input.Checkpoint.SnapshotJSON, "updated_at": input.Checkpoint.UpdatedAt}).Error; err != nil {
			return err
		}
		effectsHash, err := collectorEffectsHash(tx, batch.Id)
		if err != nil {
			return err
		}
		if err := tx.Model(&model.CollectorBatch{}).Where("id = ?", batch.Id).Update("effects_hash", effectsHash).Error; err != nil {
			return err
		}
		if err := runHook("checkpoint_updated"); err != nil {
			return err
		}
		if err := applyRadiusQuotaUsageProjection(tx, radiusProjection); err != nil {
			return err
		}
		seenPeriodQuotas := make(map[int]bool)
		nowUnix := time.Now().Unix()
		for _, ev := range input.Events {
			for _, eff := range quotaBatchEventEffects(ev) {
				if eff.QuotaID > 0 && eff.DeltaBytes < 0 && !seenPeriodQuotas[eff.QuotaID] {
					seenPeriodQuotas[eff.QuotaID] = true
					if _, rerr := ReconcileQuotaPeriodLimitsTx(tx, eff.QuotaID, nowUnix); rerr != nil {
						return rerr
					}
				}
			}
		}
		if err := runHook("radius_quota_projection_applied"); err != nil {
			return err
		}
		if err := completeRadiusRetirementBatchFold(tx, input.RetirementFold, input.Checkpoint, previousCheckpoint, input.Batch, input.Events); err != nil {
			return err
		}
		if err := tx.Model(&model.CollectorBatch{}).Where("id = ?", batch.Id).
			Updates(map[string]any{"state": model.CollectorBatchApplied, "applied_at": batch.AppliedAt}).Error; err != nil {
			return err
		}
		if err := runHook("batch_applied"); err != nil {
			return err
		}
		return runHook("before_commit")
	})
}

func verifyQuotaBatchRetry(tx *gorm.DB, existing model.CollectorBatch, input QuotaBatchCommit) error {
	wantBatch := input.Batch
	wantBatch.Id = existing.Id
	wantBatch.State = model.CollectorBatchApplied
	if existing.State != model.CollectorBatchApplied || !sameBatchIdentity(existing, wantBatch) {
		return errors.New("quota batch: batch key reused with different or incomplete batch")
	}
	var storedEvents []model.CollectorJournal
	if err := tx.Where("batch_id = ?", existing.Id).Order("sequence asc").Find(&storedEvents).Error; err != nil {
		return err
	}
	if len(storedEvents) != len(input.Events) {
		return errors.New("quota batch: retry event set differs")
	}
	for i, item := range input.Events {
		stored := storedEvents[i]
		want := item.Journal
		want.Id, want.BatchID, want.State = stored.Id, existing.Id, model.CollectorEventApplied
		if !reflect.DeepEqual(stored, want) {
			return fmt.Errorf("quota batch: event %d payload or identity differs on retry", i)
		}
		var ledgers []model.QuotaLedgerEntry
		if err := tx.Where("source_event_id = ?", stored.Id).Order("id asc").Find(&ledgers).Error; err != nil {
			return fmt.Errorf("quota batch: event %d ledgers: %w", i, err)
		}
		wantEffects := quotaBatchEventEffects(item)
		if len(ledgers) != len(wantEffects) {
			return fmt.Errorf("quota batch: event %d financial effect count differs on retry", i)
		}
		for effectIndex, wantLedger := range wantEffects {
			storedLedger := ledgers[effectIndex]
			wantLedger.Id, wantLedger.SourceEventID = storedLedger.Id, stored.Id
			wantLedger.CreatedAt = storedLedger.CreatedAt
			if !reflect.DeepEqual(storedLedger, wantLedger) {
				return fmt.Errorf("quota batch: event %d financial effect %d differs on retry", i, effectIndex)
			}
		}
	}
	var extraLedger int64
	if err := tx.Model(&model.QuotaLedgerEntry{}).Where("source_event_id IN (?)",
		tx.Model(&model.CollectorJournal{}).Select("id").Where("batch_id = ?", existing.Id)).Count(&extraLedger).Error; err != nil {
		return err
	}
	wantLedgerCount := 0
	for _, item := range input.Events {
		wantLedgerCount += len(quotaBatchEventEffects(item))
	}
	if extraLedger != int64(wantLedgerCount) {
		return errors.New("quota batch: unexpected or missing ledger rows")
	}
	var checkpoint model.CollectorCheckpoint
	if err := tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?",
		existing.SourceID, existing.GenerationID, existing.StreamKey).First(&checkpoint).Error; err != nil {
		return err
	}
	if checkpoint.LastSequence < existing.LastSequence {
		return errors.New("quota batch: committed checkpoint is behind the batch")
	}
	if err := verifyCommittedCollectorEffects(tx, existing.Id, storedEvents); err != nil {
		return err
	}
	return nil
}

func checkpointSnapshotHash(snapshot string) string {
	sum := sha256.Sum256([]byte(snapshot))
	return hex.EncodeToString(sum[:])
}

func sameBatchIdentity(a, b model.CollectorBatch) bool {
	return a.BatchKey == b.BatchKey && a.SourceID == b.SourceID && a.GenerationID == b.GenerationID &&
		a.StreamKey == b.StreamKey && a.FirstSequence == b.FirstSequence && a.LastSequence == b.LastSequence &&
		a.CheckpointHash == b.CheckpointHash && a.EventCount == b.EventCount
}

// completeRadiusRetirementBatchFold binds positive final traffic to the exact
// immutable RADIUS sample and completes traffic_fold inside the same transaction
// as its ledger effects and collector checkpoint.
func completeRadiusRetirementBatchFold(tx *gorm.DB, fold *RadiusRetirementBatchFold, checkpoint, previousCheckpoint model.CollectorCheckpoint, batch model.CollectorBatch, events []QuotaBatchEvent) error {
	if fold == nil {
		return nil
	}
	if fold.Now.IsZero() {
		fold.Now = time.Now()
	}
	if fold.IntentID <= 0 || !safeNftQuotaToken(strings.TrimSpace(fold.WorkerID)) ||
		!safeNftQuotaToken(strings.TrimSpace(fold.ClaimToken)) || !safeNftQuotaToken(strings.TrimSpace(fold.SampleID)) ||
		fold.ExpectedUpBytes < 0 || fold.ExpectedDownBytes < 0 ||
		fold.ExpectedUpBytes == 0 && fold.ExpectedDownBytes == 0 {
		return ErrRadiusAllocationInput
	}
	var intent model.RadiusRetirementIntent
	if err := tx.Where("id = ?", fold.IntentID).First(&intent).Error; err != nil {
		return err
	}
	var sample model.RadiusAllocationFoldSample
	if err := tx.Where("intent_id = ? AND sample_id = ?", intent.Id, fold.SampleID).First(&sample).Error; err != nil {
		return err
	}
	if intent.CounterSampleID != fold.SampleID || intent.CounterGeneration == "" ||
		intent.TunnelTerminationState != "completed" || intent.TunnelTerminatedAt <= 0 ||
		sample.IntentID != intent.Id || sample.SampledAt < intent.TunnelTerminatedAt || sample.SampledAt > fold.Now.Unix() ||
		sample.VictimSessionKey != intent.VictimSessionKey || sample.VictimOwnerVersion != intent.VictimOwnerVersion ||
		sample.CounterGeneration != intent.CounterGeneration || sample.KernelBootID == "" ||
		sample.RulesetIdentity == "" || sample.UpCounterName == "" || sample.DownCounterName == "" ||
		sample.UpCounterName == sample.DownCounterName || sample.UpBytes < fold.ExpectedUpBytes ||
		sample.DownBytes < fold.ExpectedDownBytes || sample.UpBytes < 0 || sample.DownBytes < 0 {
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
	var checkpointPayload struct {
		Version int `json:"version"`
		Clients []struct {
			ClientIdentity string `json:"clientIdentity"`
			GroupID        int    `json:"groupId"`
		} `json:"clients"`
	}
	if err := json.Unmarshal([]byte(checkpoint.SnapshotJSON), &checkpointPayload); err != nil || checkpointPayload.Version != 1 {
		return ErrRadiusAllocationConflict
	}
	for _, client := range checkpointPayload.Clients {
		if client.ClientIdentity == intent.ClientIdentity && client.GroupID == intent.GroupID {
			return ErrRadiusAllocationConflict
		}
	}
	var up, down int64
	for _, event := range events {
		j := event.Journal
		if j.ClientIdentity != intent.ClientIdentity || j.GroupID != intent.GroupID {
			continue
		}
		if j.Bytes < 0 {
			return ErrRadiusAllocationConflict
		}
		switch strings.ToLower(j.Direction) {
		case "up":
			if up > int64(^uint64(0)>>1)-j.Bytes {
				return ErrRadiusAllocationConflict
			}
			up += j.Bytes
		case "down":
			if down > int64(^uint64(0)>>1)-j.Bytes {
				return ErrRadiusAllocationConflict
			}
			down += j.Bytes
		default:
			return ErrRadiusAllocationConflict
		}
	}
	if up != fold.ExpectedUpBytes || down != fold.ExpectedDownBytes {
		return ErrRadiusAllocationConflict
	}
	// A committed replay has already passed the exact previous-checkpoint check
	// in the original transaction; verify its immutable events and sample above.
	if intent.TrafficFoldState == "completed" {
		return nil
	}
	if previousCheckpoint.Id <= 0 ||
		previousCheckpoint.SourceID != checkpoint.SourceID ||
		previousCheckpoint.GenerationID != checkpoint.GenerationID ||
		previousCheckpoint.StreamKey != checkpoint.StreamKey ||
		previousCheckpoint.LastSequence+1 != batch.FirstSequence ||
		batch.LastSequence != checkpoint.LastSequence {
		return ErrRadiusAllocationState
	}
	var previousSnapshot struct {
		Version int `json:"version"`
		Clients []struct {
			ClientIdentity string `json:"clientIdentity"`
			GroupID        int    `json:"groupId"`
			Counters       struct {
				Identity struct {
					KernelBootID    string `json:"KernelBootID"`
					RulesetIdentity string `json:"RulesetIdentity"`
					GenerationKey   string `json:"GenerationKey"`
					UpCounterName   string `json:"UpCounterName"`
					DownCounterName string `json:"DownCounterName"`
				} `json:"Identity"`
				Up struct {
					Bytes uint64 `json:"Bytes"`
				} `json:"Up"`
				Down struct {
					Bytes uint64 `json:"Bytes"`
				} `json:"Down"`
			} `json:"counters"`
		} `json:"clients"`
	}
	if err := json.Unmarshal([]byte(previousCheckpoint.SnapshotJSON), &previousSnapshot); err != nil || previousSnapshot.Version != 1 {
		return ErrRadiusAllocationConflict
	}
	matchedPrevious := 0
	for _, client := range previousSnapshot.Clients {
		if client.ClientIdentity != intent.ClientIdentity || client.GroupID != intent.GroupID {
			continue
		}
		matchedPrevious++
		id := client.Counters.Identity
		if id.GenerationKey != sample.CounterGeneration || id.KernelBootID != sample.KernelBootID ||
			id.RulesetIdentity != sample.RulesetIdentity || id.UpCounterName != sample.UpCounterName ||
			id.DownCounterName != sample.DownCounterName ||
			uint64(sample.UpBytes) < client.Counters.Up.Bytes || uint64(sample.DownBytes) < client.Counters.Down.Bytes ||
			uint64(sample.UpBytes)-client.Counters.Up.Bytes != uint64(fold.ExpectedUpBytes) ||
			uint64(sample.DownBytes)-client.Counters.Down.Bytes != uint64(fold.ExpectedDownBytes) {
			return ErrRadiusAllocationConflict
		}
	}
	if matchedPrevious != 1 {
		return ErrRadiusAllocationConflict
	}
	var activeSiblingSessions int64
	if err := tx.Table("nft_quota_binding_sessions AS s").
		Joins("JOIN nft_quota_bindings AS b ON b.id = s.binding_id").
		Where("s.state = ? AND s.session_key <> ? AND b.state = ? AND b.generation_key = ? AND b.client_identity = ? AND b.group_id = ? AND b.up_counter_name = ? AND b.down_counter_name = ?",
			"active", intent.VictimSessionKey, "active", intent.CounterGeneration, intent.ClientIdentity, intent.GroupID, sample.UpCounterName, sample.DownCounterName).
		Count(&activeSiblingSessions).Error; err != nil {
		return err
	}
	if activeSiblingSessions != 0 {
		return ErrRadiusAllocationSharedCounterActive
	}
	if intent.State != radiusRetirementProcessing || intent.TrafficFoldState != "pending" ||
		intent.ClaimedBy != fold.WorkerID || intent.ClaimToken != fold.ClaimToken ||
		intent.LeaseExpiresAt <= fold.Now.Unix() {
		return ErrRadiusAllocationState
	}
	updated := tx.Model(&model.RadiusRetirementIntent{}).
		Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ? AND traffic_fold_state = ? AND counter_sample_id = ?",
			intent.Id, radiusRetirementProcessing, fold.WorkerID, fold.ClaimToken, fold.Now.Unix(), "pending", fold.SampleID).
		Updates(map[string]any{"traffic_fold_state": "completed", "updated_at": fold.Now.Unix()})
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return ErrRadiusAllocationState
	}
	return nil
}

func verifyRadiusRetirementBatchFold(tx *gorm.DB, fold *RadiusRetirementBatchFold, checkpoint model.CollectorCheckpoint, events []QuotaBatchEvent) error {
	if fold == nil {
		return nil
	}
	var intent model.RadiusRetirementIntent
	if err := tx.Where("id = ?", fold.IntentID).First(&intent).Error; err != nil {
		return err
	}
	if intent.TrafficFoldState != "completed" {
		return ErrRadiusAllocationState
	}
	return completeRadiusRetirementBatchFold(tx, fold, checkpoint, model.CollectorCheckpoint{}, model.CollectorBatch{}, events)
}

// CI-only trigger: run the isolated quota collector, ledger recovery, and protocol regression matrix.
