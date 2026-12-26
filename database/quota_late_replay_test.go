package database

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// A source may redeliver an already committed batch after a later batch has
// advanced the durable checkpoint. Retrying the older payload must verify the
// original financial effects without rewinding the checkpoint or duplicating rows.
func TestCommitQuotaBatchLateReplayAfterCheckpointAdvanced(t *testing.T) {
	db := quotaTestDB(t, filepath.Join(t.TempDir(), "late-replay.db"))
	first := quotaTestInput("late-replay-batch-1")
	if err := CommitQuotaBatch(db, first); err != nil {
		t.Fatalf("commit first batch: %v", err)
	}

	second := quotaTestInput("late-replay-batch-2")
	second.Batch.FirstSequence = 3
	second.Batch.LastSequence = 4
	second.Checkpoint.LastSequence = 4
	second.Checkpoint.SnapshotJSON = "{\"counter\":600}"
	second.Events[0].Journal.Sequence = 3
	second.Events[0].Journal.EventKey = "late-replay-batch-2:1"
	second.Events[0].Ledger.IdempotencyKey = "late-replay-batch-2:effect:1"
	second.Events[1].Journal.Sequence = 4
	second.Events[1].Journal.EventKey = "late-replay-batch-2:2"
	second.Events[1].Ledger.IdempotencyKey = "late-replay-batch-2:effect:2"
	if err := CommitQuotaBatch(db, second); err != nil {
		t.Fatalf("commit second batch: %v", err)
	}

	if err := CommitQuotaBatch(db, first); err != nil {
		t.Fatalf("late replay of first committed batch: %v", err)
	}

	assertQuotaCounts(t, db, 2, 4, 1, 4)
	var checkpoint model.CollectorCheckpoint
	if err := db.Where("source_id = ? AND generation_id = ? AND stream_key = ?", 1, 1, "client-a").First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.LastSequence != 4 || checkpoint.SnapshotJSON != "{\"counter\":600}" {
		t.Fatalf("late replay rewound checkpoint: %+v", checkpoint)
	}
	var total int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Select("COALESCE(SUM(delta_bytes), 0)").Scan(&total).Error; err != nil {
		t.Fatal(err)
	}
	if total != -600 {
		t.Fatalf("ledger total=%d want -600 after late replay", total)
	}
}
