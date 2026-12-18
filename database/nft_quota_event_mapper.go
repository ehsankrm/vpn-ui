package database

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

// NftQuotaEventMapper converts immutable cumulative-counter journal facts into
// exact account/group debits. It performs database reads only; CommitQuotaBatch
// repeats financial validation atomically before applying any effects.
type NftQuotaEventMapper struct {
	DB  *gorm.DB
	Now func() time.Time
}

func (m *NftQuotaEventMapper) MapBatch(ctx context.Context, _ CollectorSourceDescriptor, source CollectorSourceBatch) (QuotaBatchCommit, error) {
	if m == nil || m.DB == nil {
		return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: database is required")
	}
	now := time.Now()
	if m.Now != nil {
		now = m.Now()
	}
	if now.IsZero() {
		return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: current time is required")
	}
	commit := QuotaBatchCommit{Batch: source.Batch, Checkpoint: source.Checkpoint,
		Events: make([]QuotaBatchEvent, 0, len(source.Events))}
	for _, journal := range source.Events {
		item := QuotaBatchEvent{Journal: journal}
		if journal.Bytes <= 0 || journal.GroupID <= 0 || journal.ClientIdentity == "" {
			return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: event %q has invalid identity, group, or byte count", journal.EventKey)
		}
		candidates, err := ListRadiusQuotaCandidates(m.DB.WithContext(ctx), journal.ClientIdentity, journal.GroupID, now)
		if err != nil {
			return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: resolve event %q: %w", journal.EventKey, err)
		}
		if len(candidates) == 0 {
			return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: event %q has no active allocation in group %d", journal.EventKey, journal.GroupID)
		}
		debitCandidates, err := LoadRadiusQuotaDebitCandidates(m.DB.WithContext(ctx), candidates, now)
		if err != nil {
			return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: load credit for event %q: %w", journal.EventKey, err)
		}
		effects, err := PlanRadiusQuotaUsageDebits(journal.GroupID, journal.Bytes, debitCandidates)
		if err != nil {
			return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: plan event %q: %w", journal.EventKey, err)
		}
		for index, effect := range effects {
			metadata, err := json.Marshal(map[string]any{
				"source": "nftables", "eventKey": journal.EventKey, "groupId": effect.GroupID,
				"allocationId": effect.AllocationID, "creditLotId": effect.CreditLotID,
			})
			if err != nil {
				return QuotaBatchCommit{}, err
			}
			item.Effects = append(item.Effects, model.QuotaLedgerEntry{
				IdempotencyKey: fmt.Sprintf("nftables:%d:%d:%s:%d", journal.SourceID, journal.GenerationID, journal.EventKey, index),
				OwnerUserID: effect.OwnerUserID, QuotaID: effect.QuotaID, CreditLotID: effect.CreditLotID,
				AllocationID: effect.AllocationID, AccountID: effect.AccountID, EntryType: "usage",
				DeltaBytes: -effect.Bytes, MetadataJSON: string(metadata), CreatedAt: journal.ObservedAt,
			})
		}
		commit.Events = append(commit.Events, item)
	}
	return commit, nil
}
