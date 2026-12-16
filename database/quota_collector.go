package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

type QuotaBatchEvent struct {
	Journal model.CollectorJournal
	Ledger  model.QuotaLedgerEntry
}

type QuotaBatchCommit struct {
	Batch      model.CollectorBatch
	Checkpoint model.CollectorCheckpoint
	Events     []QuotaBatchEvent
}

// CollectorSourceDescriptor is the stable identity an adapter presents to the engine.
// SourceKey is provisioned by the control plane; adapters must not invent a new key on restart.
type CollectorSourceDescriptor struct {
	SourceKey string
	SourceType string
	NodeID int
	InstanceKey string
	GenerationKey string
	ProcessIdentity string
	StreamKey string
}

// CollectorCursor is the last position committed by the engine for one source stream.
type CollectorCursor struct {
	SourceID int
	GenerationID int
	StreamKey string
	LastSequence int64
}

// CollectorBatchEnvelope is the adapter-to-engine transfer contract. AckToken is opaque
// to the engine and must be stable for a replay of the same source batch.
type CollectorBatchEnvelope struct {
	Commit QuotaBatchCommit
	AckToken string
}

// CollectorAdapter implementations perform source I/O only. FetchBatch must not mutate
// or acknowledge the source. Acknowledge is called only after the database transaction
// commits. The engine never calls either method while holding a DB transaction.
type CollectorAdapter interface {
	Descriptor() CollectorSourceDescriptor
	FetchBatch(context.Context, CollectorCursor) (CollectorBatchEnvelope, error)
	Acknowledge(context.Context, string) error
}

var (
	ErrCollectorAdapterContract = errors.New("collector adapter contract violation")
	ErrCollectorAckPending = errors.New("collector batch committed; source acknowledgement is pending")
)

// CollectorEngine owns the durable hand-off boundary between an adapter and quota journal.
// It deliberately does not register, start, or configure any real source adapter.
type CollectorEngine struct {
	DB *gorm.DB
	Adapter CollectorAdapter
}

// IngestOnce fetches one batch, commits it atomically, and only then acknowledges the source.
// If acknowledgement fails, the caller may safely retry: CommitQuotaBatch verifies the full
// immutable payload and returns success for the already-committed identical batch.
func (e *CollectorEngine) IngestOnce(ctx context.Context) error {
	if e == nil || e.DB == nil || e.Adapter == nil {
		return fmt.Errorf("%w: engine, database, and adapter are required", ErrCollectorAdapterContract)
	}
	descriptor := e.Adapter.Descriptor()
	if descriptor.SourceKey == "" || descriptor.SourceType == "" || descriptor.GenerationKey == "" || descriptor.StreamKey == "" {
		return fmt.Errorf("%w: source, generation, and stream identity are required", ErrCollectorAdapterContract)
	}

	var source model.CollectorSource
	err := e.DB.WithContext(ctx).Where("source_key = ?", descriptor.SourceKey).First(&source).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		source = model.CollectorSource{SourceKey: descriptor.SourceKey, SourceType: descriptor.SourceType,
			NodeID: descriptor.NodeID, InstanceKey: descriptor.InstanceKey, State: model.CollectorSourceActive}
		if err = e.DB.WithContext(ctx).Create(&source).Error; err != nil { return err }
	} else if err != nil { return err
	} else if source.SourceType != descriptor.SourceType || source.NodeID != descriptor.NodeID || source.InstanceKey != descriptor.InstanceKey {
		return fmt.Errorf("%w: source key is already bound to a different source identity", ErrCollectorAdapterContract)
	}

	var generation model.CollectorGeneration
	err = e.DB.WithContext(ctx).Where("source_id = ? AND generation_key = ?", source.Id, descriptor.GenerationKey).First(&generation).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		generation = model.CollectorGeneration{SourceID: source.Id, GenerationKey: descriptor.GenerationKey,
			ProcessIdentity: descriptor.ProcessIdentity, State: model.CollectorGenerationOpen}
		if err = e.DB.WithContext(ctx).Create(&generation).Error; err != nil { return err }
	} else if err != nil { return err
	} else if generation.State != model.CollectorGenerationOpen || generation.ProcessIdentity != descriptor.ProcessIdentity {
		return fmt.Errorf("%w: generation is closed or has a different process identity", ErrCollectorAdapterContract)
	}

	cursor := CollectorCursor{SourceID: source.Id, GenerationID: generation.Id, StreamKey: descriptor.StreamKey}
	var checkpoint model.CollectorCheckpoint
	err = e.DB.WithContext(ctx).Where("source_id = ? AND generation_id = ? AND stream_key = ?",
		source.Id, generation.Id, descriptor.StreamKey).First(&checkpoint).Error
	if err == nil { cursor.LastSequence = checkpoint.LastSequence
	} else if !errors.Is(err, gorm.ErrRecordNotFound) { return err }

	envelope, err := e.Adapter.FetchBatch(ctx, cursor)
	if err != nil { return err }
	input := envelope.Commit
	if input.Batch.BatchKey == "" || input.Batch.SourceID != source.Id || input.Batch.GenerationID != generation.Id ||
		input.Batch.StreamKey != descriptor.StreamKey || input.Checkpoint.SourceID != source.Id ||
		input.Checkpoint.GenerationID != generation.Id || input.Checkpoint.StreamKey != descriptor.StreamKey ||
		input.Batch.LastSequence < input.Batch.FirstSequence {
		return fmt.Errorf("%w: returned batch does not match source cursor", ErrCollectorAdapterContract)
	}
	if envelope.AckToken == "" {
		return fmt.Errorf("%w: acknowledgement token is required", ErrCollectorAdapterContract)
	}
	if err := CommitQuotaBatch(e.DB.WithContext(ctx), input); err != nil { return err }
	if err := e.Adapter.Acknowledge(ctx, envelope.AckToken); err != nil {
		return fmt.Errorf("%w: %v", ErrCollectorAckPending, err)
	}
	return nil
}

func CommitQuotaBatch(gdb *gorm.DB, input QuotaBatchCommit) error {
	return commitQuotaBatchWithHook(gdb, input, nil)
}

// Kept as a small failure seam for rollback tests.
func commitQuotaBatch(gdb *gorm.DB, input QuotaBatchCommit, beforeCommit func() error) error {
	if beforeCommit == nil { return commitQuotaBatchWithHook(gdb, input, nil) }
	return commitQuotaBatchWithHook(gdb, input, func(stage string) error {
		if stage == "before_commit" { return beforeCommit() }
		return nil
	})
}

// commitQuotaBatchWithHook makes batch, source facts, financial effects, and checkpoint
// one SQLite transaction. Hook points exist only to exercise process-crash recovery tests.
func commitQuotaBatchWithHook(gdb *gorm.DB, input QuotaBatchCommit, hook func(string) error) error {
	if gdb == nil { return errors.New("quota batch: nil database") }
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
	runHook := func(stage string) error { if hook != nil { return hook(stage) }; return nil }

	return gdb.Transaction(func(tx *gorm.DB) error {
		var existing model.CollectorBatch
		err := tx.Where("batch_key = ?", input.Batch.BatchKey).First(&existing).Error
		if err == nil { return verifyQuotaBatchRetry(tx, existing, input) }
		if !errors.Is(err, gorm.ErrRecordNotFound) { return err }

		// A committed replay (for example after a lost source ACK) is verified before
		// checking the current cursor, which may already include this batch.
		previous := int64(0)
		if err := tx.Model(&model.CollectorCheckpoint{}).Where("source_id = ? AND generation_id = ? AND stream_key = ?", input.Batch.SourceID, input.Batch.GenerationID, input.Batch.StreamKey).Select("last_sequence").Scan(&previous).Error; err != nil { return err }
		for i, item := range input.Events {
			j := item.Journal
			if j.SourceID != input.Batch.SourceID || j.GenerationID != input.Batch.GenerationID || j.StreamKey != input.Batch.StreamKey || j.EventKey == "" || j.PayloadHash == "" || j.Sequence <= previous || j.Bytes < 0 || j.Direction == "" { return fmt.Errorf("quota batch: invalid event at index %d", i) }
			l := item.Ledger
			if l.IdempotencyKey == "" || l.EntryType == "" || l.DeltaBytes != -j.Bytes || l.SourceEventID != 0 { return fmt.Errorf("quota batch: invalid financial effect at index %d", i) }
			previous = j.Sequence
		}
		if input.Events[0].Journal.Sequence != input.Batch.FirstSequence || previous != input.Batch.LastSequence { return errors.New("quota batch: sequence range does not match events") }
		var checkpoint model.CollectorCheckpoint
		checkpointErr := tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?",
			input.Checkpoint.SourceID, input.Checkpoint.GenerationID, input.Checkpoint.StreamKey).First(&checkpoint).Error
		if checkpointErr != nil && !errors.Is(checkpointErr, gorm.ErrRecordNotFound) { return checkpointErr }
		currentSequence := int64(0)
		if checkpointErr == nil { currentSequence = checkpoint.LastSequence }
		if input.Batch.FirstSequence <= currentSequence {
			return errors.New("quota batch: sequence overlaps or precedes committed checkpoint")
		}

		batch := input.Batch
		batch.Id = 0
		batch.State = model.CollectorBatchPending
		if err := tx.Create(&batch).Error; err != nil { return err }
		if err := runHook("batch_created"); err != nil { return err }

		for i, item := range input.Events {
			journal := item.Journal
			journal.Id = 0
			journal.BatchID = batch.Id
			journal.State = model.CollectorEventPending
			if err := tx.Create(&journal).Error; err != nil { return err }
			if err := runHook("journal_created"); err != nil { return err }

			ledger := item.Ledger
			ledger.Id = 0
			ledger.SourceEventID = journal.Id
			if err := tx.Create(&ledger).Error; err != nil { return fmt.Errorf("quota batch: ledger event %d: %w", i, err) }
			if err := runHook("ledger_created"); err != nil { return err }
			if err := tx.Model(&model.CollectorJournal{}).Where("id = ?", journal.Id).
				Update("state", model.CollectorEventApplied).Error; err != nil { return err }
			if err := runHook("journal_applied"); err != nil { return err }
		}

		if errors.Is(checkpointErr, gorm.ErrRecordNotFound) {
			cp := input.Checkpoint
			cp.Id = 0
			if err := tx.Create(&cp).Error; err != nil { return err }
		} else if err := tx.Model(&model.CollectorCheckpoint{}).Where("id = ?", checkpoint.Id).
			Updates(map[string]any{"last_sequence": input.Checkpoint.LastSequence,
				"snapshot_json": input.Checkpoint.SnapshotJSON, "updated_at": input.Checkpoint.UpdatedAt}).Error; err != nil {
			return err
		}
		if err := runHook("checkpoint_updated"); err != nil { return err }
		if err := tx.Model(&model.CollectorBatch{}).Where("id = ?", batch.Id).
			Updates(map[string]any{"state": model.CollectorBatchApplied, "applied_at": batch.AppliedAt}).Error; err != nil { return err }
		if err := runHook("batch_applied"); err != nil { return err }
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
	if err := tx.Where("batch_id = ?", existing.Id).Order("sequence asc").Find(&storedEvents).Error; err != nil { return err }
	if len(storedEvents) != len(input.Events) { return errors.New("quota batch: retry event set differs") }
	for i, item := range input.Events {
		stored := storedEvents[i]
		want := item.Journal
		want.Id, want.BatchID, want.State = stored.Id, existing.Id, model.CollectorEventApplied
		if !reflect.DeepEqual(stored, want) {
			return fmt.Errorf("quota batch: event %d payload or identity differs on retry", i)
		}
		var ledger model.QuotaLedgerEntry
		if err := tx.Where("source_event_id = ?", stored.Id).First(&ledger).Error; err != nil {
			return fmt.Errorf("quota batch: event %d ledger missing: %w", i, err)
		}
		wantLedger := item.Ledger
		wantLedger.Id, wantLedger.SourceEventID = ledger.Id, stored.Id
		if !reflect.DeepEqual(ledger, wantLedger) {
			return fmt.Errorf("quota batch: event %d financial effect differs on retry", i)
		}
	}
	var extraLedger int64
	if err := tx.Model(&model.QuotaLedgerEntry{}).Where("source_event_id IN (?)",
		tx.Model(&model.CollectorJournal{}).Select("id").Where("batch_id = ?", existing.Id)).Count(&extraLedger).Error; err != nil { return err }
	if extraLedger != int64(len(input.Events)) { return errors.New("quota batch: unexpected or missing ledger rows") }
	var checkpoint model.CollectorCheckpoint
	if err := tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?",
		existing.SourceID, existing.GenerationID, existing.StreamKey).First(&checkpoint).Error; err != nil { return err }
	if checkpoint.LastSequence < existing.LastSequence {
		return errors.New("quota batch: committed checkpoint is behind the batch")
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
		a.CheckpointHash == b.CheckpointHash && a.EventCount == b.EventCount &&
		a.CreatedAt == b.CreatedAt && a.AppliedAt == b.AppliedAt
}
