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
			reason := "no_active_allocation"
			var ownerID, accountID, quotaID, allocID int
			var acc model.Account
			if err := m.DB.WithContext(ctx).Where("LOWER(TRIM(email)) = LOWER(TRIM(?))", journal.ClientIdentity).First(&acc).Error; err == nil {
				accountID = acc.Id
				ownerID = acc.OwnerAdminID
				var anyAlloc model.QuotaAllocation
				if aerr := m.DB.WithContext(ctx).Where("account_id = ?", acc.Id).Order("id DESC").First(&anyAlloc).Error; aerr == nil {
					quotaID = anyAlloc.QuotaID
					allocID = anyAlloc.Id
					if anyAlloc.State == QuotaAllocationPeriodSuspended {
						reason = "period_suspended"
					} else if anyAlloc.State == model.QuotaAllocationReleased {
						reason = "allocation_released"
					} else if anyAlloc.ExpiresAt != 0 && anyAlloc.ExpiresAt <= now.Unix() {
						reason = "allocation_expired"
					} else if anyAlloc.AssignedBytes-anyAlloc.ConsumedBytes-anyAlloc.ReservedBytes <= 0 {
						reason = "allocation_exhausted"
					}
				}
			}
			metadata, merr := json.Marshal(map[string]any{
				"source": "nftables", "eventKey": journal.EventKey, "groupId": journal.GroupID,
				"clientIdentity": journal.ClientIdentity, "unmappedBytes": journal.Bytes,
				"reason": reason, "needsReview": true,
			})
			if merr != nil {
				return QuotaBatchCommit{}, merr
			}
			item.Effects = append(item.Effects, model.QuotaLedgerEntry{
				IdempotencyKey: fmt.Sprintf("nftables:%d:%d:%s:unmapped", journal.SourceID, journal.GenerationID, journal.EventKey),
				OwnerUserID:    ownerID,
				QuotaID:        quotaID,
				AllocationID:   allocID,
				AccountID:      accountID,
				EntryType:      "usage_unmapped",
				DeltaBytes:     0,
				MetadataJSON:   string(metadata),
				CreatedAt:      journal.ObservedAt,
			})
			commit.Events = append(commit.Events, item)
			continue
		}
		debitCandidates, err := LoadRadiusQuotaDebitCandidates(m.DB.WithContext(ctx), candidates, now)
		if err != nil {
			return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: load credit for event %q: %w", journal.EventKey, err)
		}
		var totalAvailable int64
		for _, dc := range debitCandidates {
			var lotAvail int64
			for _, l := range dc.Lots {
				if l.AvailableBytes > 0 {
					lotAvail += l.AvailableBytes
				}
			}
			rem := dc.AvailableBytes
			if lotAvail < rem {
				rem = lotAvail
			}
			if rem > 0 {
				totalAvailable += rem
			}
		}
		debitAmount := journal.Bytes
		if debitAmount > totalAvailable {
			debitAmount = totalAvailable
		}
		if debitAmount > 0 {
			effects, err := PlanRadiusQuotaUsageDebits(journal.GroupID, debitAmount, debitCandidates)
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
					OwnerUserID:    effect.OwnerUserID, QuotaID: effect.QuotaID, CreditLotID: effect.CreditLotID,
					AllocationID: effect.AllocationID, AccountID: effect.AccountID, EntryType: "usage",
					DeltaBytes: -effect.Bytes, MetadataJSON: string(metadata), CreatedAt: journal.ObservedAt,
				})
			}
		}
		if overage := journal.Bytes - debitAmount; overage > 0 {
			last := candidates[len(candidates)-1]
			metadata, merr := json.Marshal(map[string]any{
				"source": "nftables", "eventKey": journal.EventKey, "groupId": journal.GroupID,
				"coreTotalBytes": journal.Bytes, "debitedBytes": debitAmount, "overageBytes": overage,
				"needsReview": true,
			})
			if merr != nil {
				return QuotaBatchCommit{}, merr
			}
			item.Effects = append(item.Effects, model.QuotaLedgerEntry{
				IdempotencyKey: fmt.Sprintf("nftables:%d:%d:%s:overage", journal.SourceID, journal.GenerationID, journal.EventKey),
				OwnerUserID:    last.OwnerUserID, QuotaID: last.QuotaID,
				AllocationID: last.AllocationID, AccountID: last.AccountID,
				EntryType: "usage_overage", DeltaBytes: 0,
				MetadataJSON: string(metadata), CreatedAt: journal.ObservedAt,
			})
		}
		commit.Events = append(commit.Events, item)
	}
	return commit, nil
}
