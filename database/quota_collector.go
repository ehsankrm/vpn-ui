package database

import (
	"errors"
	"fmt"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// QuotaBatchEvent binds one immutable source fact to its financial effect.
// Both rows are committed with the batch and checkpoint in one SQLite transaction.
type QuotaBatchEvent struct {
	Journal model.CollectorJournal
	Ledger  model.QuotaLedgerEntry
}

// QuotaBatchCommit is the durable unit accepted from a collector.
type QuotaBatchCommit struct {
	Batch      model.CollectorBatch
	Checkpoint model.CollectorCheckpoint
	Events     []QuotaBatchEvent
}

// CommitQuotaBatch atomically persists the batch, source journal, financial ledger,
// and checkpoint. Repeating an already-applied BatchKey is safe only when the stored
// event identities and payload hashes match the retry.
func CommitQuotaBatch(gdb *gorm.DB, input QuotaBatchCommit) error {
	return commitQuotaBatch(gdb, input, nil)
}

// commitQuotaBatch has a test-only failure seam. The callback runs inside the
// transaction after all writes and before commit, so returning an error proves rollback.
func commitQuotaBatch(gdb *gorm.DB, input QuotaBatchCommit, beforeCommit func() error) error {
	if gdb == nil {
		return errors.New("quota batch: nil database")
	}
	if input.Batch.BatchKey == "" || input.Batch.SourceID <= 0 || input.Batch.GenerationID <= 0 {
		return errors.New("quota batch: batch identity is incomplete")
	}
	if len(input.Events) == 0 || input.Batch.EventCount != len(input.Events) {
		return errors.New("quota batch: event count mismatch")
	}
	if input.Checkpoint.SourceID != input.Batch.SourceID ||
		input.Checkpoint.GenerationID != input.Batch.GenerationID ||
		input.Checkpoint.StreamKey != input.Batch.StreamKey ||
		input.Checkpoint.LastSequence != input.Batch.LastSequence {
		return errors.New("quota batch: checkpoint does not match batch")
	}

	return gdb.Transaction(func(tx *gorm.DB) error {
		var existing model.CollectorBatch
		err := tx.Where("batch_key = ?", input.Batch.BatchKey).First(&existing).Error
		if err == nil {
			if existing.State != model.CollectorBatchApplied || existing.EventCount != len(input.Events) {
				return errors.New("quota batch: existing batch is not an identical completed retry")
			}
			for _, event := range input.Events {
				var stored model.CollectorJournal
				if err := tx.Where("source_id = ? AND generation_id = ? AND event_key = ?",
					event.Journal.SourceID, event.Journal.GenerationID, event.Journal.EventKey).First(&stored).Error; err != nil {
					return fmt.Errorf("quota batch: retry event missing: %w", err)
				}
				if stored.PayloadHash != event.Journal.PayloadHash || stored.Sequence != event.Journal.Sequence ||
					stored.State != model.CollectorEventApplied {
					return errors.New("quota batch: retry payload differs from committed event")
				}
				var ledgerCount int64
				if err := tx.Model(&model.QuotaLedgerEntry{}).
					Where("source_event_id = ? AND idempotency_key = ?", stored.Id, event.Ledger.IdempotencyKey).
					Count(&ledgerCount).Error; err != nil {
					return err
				}
				if ledgerCount != 1 {
					return errors.New("quota batch: retry financial effect is missing or differs")
				}
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		var checkpoint model.CollectorCheckpoint
		err = tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?",
			input.Checkpoint.SourceID, input.Checkpoint.GenerationID, input.Checkpoint.StreamKey).First(&checkpoint).Error
		if err == nil && input.Checkpoint.LastSequence <= checkpoint.LastSequence {
			return errors.New("quota batch: checkpoint would not advance")
		}
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		batch := input.Batch
		batch.State = model.CollectorBatchPending
		if err := tx.Create(&batch).Error; err != nil {
			return err
		}

		var previous int64
		if err == nil {
			previous = checkpoint.LastSequence
		}
		for i, item := range input.Events {
			journal := item.Journal
			if journal.SourceID != batch.SourceID || journal.GenerationID != batch.GenerationID ||
				journal.StreamKey != batch.StreamKey || journal.EventKey == "" ||
				journal.Sequence <= previous || journal.Bytes < 0 {
				return fmt.Errorf("quota batch: invalid event at index %d", i)
			}
			if item.Ledger.IdempotencyKey == "" || item.Ledger.EntryType == "" ||
				item.Ledger.DeltaBytes != -journal.Bytes {
				return fmt.Errorf("quota batch: invalid financial effect at index %d", i)
			}
			journal.BatchID = batch.Id
			journal.State = model.CollectorEventPending
			if err := tx.Create(&journal).Error; err != nil {
				return err
			}
			ledger := item.Ledger
			ledger.SourceEventID = journal.Id
			if err := tx.Create(&ledger).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.CollectorJournal{}).Where("id = ?", journal.Id).
				Update("state", model.CollectorEventApplied).Error; err != nil {
				return err
			}
			previous = journal.Sequence
		}
		if previous != batch.LastSequence || input.Events[0].Journal.Sequence != batch.FirstSequence {
			return errors.New("quota batch: sequence range does not match events")
		}

		if errors.Is(err, gorm.ErrRecordNotFound) {
			cp := input.Checkpoint
			cp.Id = 0
			if err := tx.Create(&cp).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Model(&model.CollectorCheckpoint{}).Where("id = ?", checkpoint.Id).
				Updates(map[string]any{
					"last_sequence": input.Checkpoint.LastSequence,
					"snapshot_json": input.Checkpoint.SnapshotJSON,
					"updated_at": input.Checkpoint.UpdatedAt,
				}).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&model.CollectorBatch{}).Where("id = ?", batch.Id).
			Updates(map[string]any{"state": model.CollectorBatchApplied, "applied_at": batch.AppliedAt}).Error; err != nil {
			return err
		}
		if beforeCommit != nil {
			if err := beforeCommit(); err != nil {
				return err
			}
		}
		return nil
	}, &sqlTxOptions)
}

var sqlTxOptions = clause.OnConflict{}
