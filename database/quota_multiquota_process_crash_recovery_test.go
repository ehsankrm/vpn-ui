package database

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// This combines Stage B's durable collector ACK boundary with split multi-quota ledger effects.
type stageDHMultiQuotaCrashMapper struct {
	effects []model.QuotaLedgerEntry
}

func (m stageDHMultiQuotaCrashMapper) MapBatch(_ context.Context, _ CollectorSourceDescriptor, source CollectorSourceBatch) (QuotaBatchCommit, error) {
	out := QuotaBatchCommit{Batch: source.Batch, Checkpoint: source.Checkpoint}
	for _, event := range source.Events {
		effects := append([]model.QuotaLedgerEntry(nil), m.effects...)
		out.Events = append(out.Events, QuotaBatchEvent{Journal: event, Effects: effects})
	}
	return out, nil
}

type stageDHCrashAtAckAdapter struct {
	*testCollectorAdapter
}

func (a *stageDHCrashAtAckAdapter) Acknowledge(context.Context, string) error {
	os.Exit(79)
	return nil
}

func stageDHMultiQuotaCrashFixture(t *testing.T, db *gorm.DB) (CollectorSourceDescriptor, CollectorSourceBatch, stageDHMultiQuotaCrashMapper) {
	t.Helper()
	now := int64(1700000000)
	quotas := []model.Quota{
		{OwnerUserID: 81, Name: "crash-silver", GroupID: 8, State: model.QuotaStateActive, CreatedAt: now},
		{OwnerUserID: 81, Name: "crash-bronze", GroupID: 8, State: model.QuotaStateActive, CreatedAt: now + 1},
	}
	amounts := []int64{100, 200}
	var effects []model.QuotaLedgerEntry
	for i := range quotas {
		if err := db.Create(&quotas[i]).Error; err != nil {
			t.Fatal(err)
		}
		allocation := model.QuotaAllocation{QuotaID: quotas[i].Id, AccountID: 91, GroupID: 8,
			AssignedBytes: amounts[i], State: model.QuotaAllocationActive}
		if err := db.Create(&allocation).Error; err != nil {
			t.Fatal(err)
		}
		lot := model.QuotaCreditLot{LotKey: quotas[i].Name + "-lot", QuotaID: quotas[i].Id,
			OwnerUserID: 81, GrantedBytes: amounts[i], AvailableBytes: amounts[i],
			State: model.QuotaLotAvailable, CreatedAt: now + int64(i)}
		if err := db.Create(&lot).Error; err != nil {
			t.Fatal(err)
		}
		effects = append(effects, model.QuotaLedgerEntry{
			IdempotencyKey: quotas[i].Name + ":source-event-1", OwnerUserID: 81,
			QuotaID: quotas[i].Id, AllocationID: allocation.Id, CreditLotID: lot.Id,
			AccountID: 91, EntryType: "usage", DeltaBytes: -amounts[i], CreatedAt: now,
		})
	}

	desc := CollectorSourceDescriptor{
		SourceKey: "stage-dh-multiquota-crash", SourceType: "test", NodeID: 8,
		InstanceKey: "multi-quota-crash-instance", GenerationKey: "multi-quota-crash-generation",
		ProcessIdentity: "multi-quota-crash-process", StreamKey: "multi-quota-crash-stream",
	}
	var source model.CollectorSource
	if err := db.Create(&model.CollectorSource{SourceKey: desc.SourceKey, SourceType: desc.SourceType,
		NodeID: desc.NodeID, InstanceKey: desc.InstanceKey, State: model.CollectorSourceActive}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("source_key = ?", desc.SourceKey).First(&source).Error; err != nil {
		t.Fatal(err)
	}
	var generation model.CollectorGeneration
	if err := db.Create(&model.CollectorGeneration{SourceID: source.Id, GenerationKey: desc.GenerationKey,
		ProcessIdentity: desc.ProcessIdentity, State: model.CollectorGenerationOpen}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("source_id = ? AND generation_key = ?", source.Id, desc.GenerationKey).First(&generation).Error; err != nil {
		t.Fatal(err)
	}
	event := model.CollectorJournal{SourceID: source.Id, GenerationID: generation.Id,
		EventKey: "multi-quota-crash-event-1", StreamKey: desc.StreamKey, Sequence: 1,
		ClientIdentity: "multi-quota-crash@example.test", GroupID: 8, Direction: "download",
		Bytes: 300, ObservedAt: now, ReceivedAt: now, PayloadHash: "multi-quota-crash-payload",
		PayloadJSON: `{"bytes":300}`, State: model.CollectorEventPending}
	batch := CollectorSourceBatch{
		Batch: model.CollectorBatch{BatchKey: "multi-quota-crash-batch", SourceID: source.Id,
			GenerationID: generation.Id, StreamKey: desc.StreamKey, FirstSequence: 1,
			LastSequence: 1, EventCount: 1, CreatedAt: now},
		Checkpoint: model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id,
			StreamKey: desc.StreamKey, LastSequence: 1, SnapshotJSON: `{"counter":300}`, UpdatedAt: now},
		Events: []model.CollectorJournal{event},
		AckToken: "multi-quota-crash-ack",
	}
	return desc, batch, stageDHMultiQuotaCrashMapper{effects: effects}
}

func TestQuotaMultiQuotaCrashAtAckHelper(t *testing.T) {
	path := os.Getenv("QUOTA_MULTIQUOTA_CRASH_DB")
	if path == "" {
		return
	}
	db := quotaTestDB(t, path)
	desc, batch, mapper := stageDHMultiQuotaCrashFixture(t, db)
	adapter := &stageDHCrashAtAckAdapter{testCollectorAdapter: &testCollectorAdapter{descriptor: desc, envelope: batch}}
	engine := &CollectorEngine{DB: db, Adapter: adapter, Mapper: mapper}
	_ = engine.IngestOnce(context.Background())
	t.Fatal("expected process exit at the source ACK boundary")
}

func TestMultiQuotaCollectorProcessCrashAfterCommitBeforeAck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "multi-quota-process-crash.db")
	initial := quotaTestDB(t, path)
	closeQuotaTestDB(t, initial)

	cmd := exec.Command(os.Args[0], "-test.run=^TestQuotaMultiQuotaCrashAtAckHelper$")
	cmd.Env = append(os.Environ(), "QUOTA_MULTIQUOTA_CRASH_DB="+path)
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 79 {
		t.Fatalf("child did not exit at the multi-quota ACK boundary: %v", err)
	}

	reopened := quotaTestDB(t, path)
	defer closeQuotaTestDB(t, reopened)
	assertQuotaCounts(t, reopened, 1, 1, 1, 2)
	var total int64
	if err := reopened.Model(&model.QuotaLedgerEntry{}).Select("COALESCE(SUM(delta_bytes), 0)").Scan(&total).Error; err != nil {
		t.Fatal(err)
	}
	if total != -300 {
		t.Fatalf("durable multi-quota debit after process crash=%d want -300", total)
	}

	var silver, bronze model.Quota
	if err := reopened.Where("name = ?", "crash-silver").First(&silver).Error; err != nil {
		t.Fatal(err)
	}
	if err := reopened.Where("name = ?", "crash-bronze").First(&bronze).Error; err != nil {
		t.Fatal(err)
	}
	var allocations []model.QuotaAllocation
	if err := reopened.Where("quota_id IN ?", []int{silver.Id, bronze.Id}).Order("quota_id asc").Find(&allocations).Error; err != nil {
		t.Fatal(err)
	}
	if len(allocations) != 2 || allocations[0].ConsumedBytes != 100 || allocations[1].ConsumedBytes != 200 {
		t.Fatalf("post-crash allocations do not match one debit per quota: %+v", allocations)
	}
	var lots []model.QuotaCreditLot
	if err := reopened.Where("quota_id IN ?", []int{silver.Id, bronze.Id}).Order("quota_id asc").Find(&lots).Error; err != nil {
		t.Fatal(err)
	}
	if len(lots) != 2 || lots[0].ConsumedBytes != 100 || lots[0].AvailableBytes != 0 ||
		lots[1].ConsumedBytes != 200 || lots[1].AvailableBytes != 0 {
		t.Fatalf("post-crash credit lots do not match their source effects: %+v", lots)
	}

	desc := CollectorSourceDescriptor{
		SourceKey: "stage-dh-multiquota-crash", SourceType: "test", NodeID: 8,
		InstanceKey: "multi-quota-crash-instance", GenerationKey: "multi-quota-crash-generation",
		ProcessIdentity: "multi-quota-crash-process", StreamKey: "multi-quota-crash-stream",
	}
	var source model.CollectorSource
	if err := reopened.Where("source_key = ?", desc.SourceKey).First(&source).Error; err != nil {
		t.Fatal(err)
	}
	var generation model.CollectorGeneration
	if err := reopened.Where("source_id = ? AND generation_key = ?", source.Id, desc.GenerationKey).First(&generation).Error; err != nil {
		t.Fatal(err)
	}
	now := int64(1700000000)
	event := model.CollectorJournal{SourceID: source.Id, GenerationID: generation.Id,
		EventKey: "multi-quota-crash-event-1", StreamKey: desc.StreamKey, Sequence: 1,
		ClientIdentity: "multi-quota-crash@example.test", GroupID: 8, Direction: "download",
		Bytes: 300, ObservedAt: now, ReceivedAt: now, PayloadHash: "multi-quota-crash-payload",
		PayloadJSON: `{"bytes":300}`, State: model.CollectorEventPending}
	batch := CollectorSourceBatch{
		Batch: model.CollectorBatch{BatchKey: "multi-quota-crash-batch", SourceID: source.Id,
			GenerationID: generation.Id, StreamKey: desc.StreamKey, FirstSequence: 1,
			LastSequence: 1, EventCount: 1, CreatedAt: now},
		Checkpoint: model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id,
			StreamKey: desc.StreamKey, LastSequence: 1, SnapshotJSON: `{"counter":300}`, UpdatedAt: now},
		Events: []model.CollectorJournal{event},
		AckToken: "multi-quota-crash-ack",
	}
	adapter := &testCollectorAdapter{descriptor: desc, envelope: batch}
	engine := &CollectorEngine{DB: reopened, Adapter: adapter, Mapper: stageDHMultiQuotaCrashMapper{
		effects: []model.QuotaLedgerEntry{
			{IdempotencyKey: "crash-silver:source-event-1", OwnerUserID: 81, QuotaID: silver.Id,
				AllocationID: allocations[0].Id, CreditLotID: lots[0].Id, AccountID: 91, EntryType: "usage", DeltaBytes: -100, CreatedAt: 1700000000},
			{IdempotencyKey: "crash-bronze:source-event-1", OwnerUserID: 81, QuotaID: bronze.Id,
				AllocationID: allocations[1].Id, CreditLotID: lots[1].Id, AccountID: 91, EntryType: "usage", DeltaBytes: -200, CreatedAt: 1700000000},
		},
	}}
	if err := engine.IngestOnce(context.Background()); err != nil {
		t.Fatalf("restart replay after multi-quota crash failed: %v", err)
	}
	if adapter.ackCalls != 1 {
		t.Fatalf("restart source ACK calls=%d want 1", adapter.ackCalls)
	}
	assertQuotaCounts(t, reopened, 1, 1, 1, 2)
	if err := reopened.Model(&model.QuotaLedgerEntry{}).Select("COALESCE(SUM(delta_bytes), 0)").Scan(&total).Error; err != nil {
		t.Fatal(err)
	}
	if total != -300 {
		t.Fatalf("restart replay duplicated multi-quota debit: got %d want -300", total)
	}
}
