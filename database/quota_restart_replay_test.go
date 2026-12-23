package database

import (
    "path/filepath"
    "testing"

    "github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestQuotaBatchCommittedReplayAfterDatabaseRestartDoesNotDoubleDebit(t *testing.T) {
    dbPath := filepath.Join(t.TempDir(), "quota-restart-replay.db")
    first := quotaTestDB(t, dbPath)
    input := quotaTestInput("restart-replay-stable-key")
    if err := CommitQuotaBatch(first, input); err != nil {
        t.Fatalf("initial commit failed: %v", err)
    }
    closeQuotaTestDB(t, first)

    reopened := quotaTestDB(t, dbPath)
    defer closeQuotaTestDB(t, reopened)
    if err := CommitQuotaBatch(reopened, input); err != nil {
        t.Fatalf("same committed batch should replay safely after restart: %v", err)
    }
    assertQuotaCounts(t, reopened, 1, 2, 1, 2)

    var debitTotal int64
    if err := reopened.Model(&model.QuotaLedgerEntry{}).
        Where("idempotency_key LIKE ?", "restart-replay-stable-key:effect:%").
        Select("COALESCE(SUM(delta_bytes), 0)").Scan(&debitTotal).Error; err != nil {
        t.Fatal(err)
    }
    if debitTotal != -300 {
        t.Fatalf("restart replay changed the committed debit total: got %d want -300", debitTotal)
    }

    var checkpoint model.CollectorCheckpoint
    if err := reopened.Where("stream_key = ?", "client-a").First(&checkpoint).Error; err != nil {
        t.Fatalf("durable checkpoint missing after restart: %v", err)
    }
    if checkpoint.LastSequence != 2 {
        t.Fatalf("checkpoint sequence after replay=%d want 2", checkpoint.LastSequence)
    }
}
