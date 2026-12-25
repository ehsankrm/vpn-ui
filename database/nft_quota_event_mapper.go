package database

import (
	"context"
	"encoding/json"
	"errors"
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

// quotaGroupScopeTableExists checks whether quota_group_scopes exists without
// swallowing database errors as "table absent" (unlike Migrator().HasTable()).
func quotaGroupScopeTableExists(db *gorm.DB) (bool, error) {
	if db.Dialector.Name() == "sqlite" {
		var count int64
		if err := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", "quota_group_scopes").Scan(&count).Error; err != nil {
			return false, err
		}
		return count > 0, nil
	}
	return db.Migrator().HasTable(&model.QuotaGroupScope{}), nil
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
			ownerUnresolved := false
			var acc model.Account
			accErr := m.DB.WithContext(ctx).Where("LOWER(TRIM(email)) = LOWER(TRIM(?))", journal.ClientIdentity).First(&acc).Error
			if accErr != nil && !errors.Is(accErr, gorm.ErrRecordNotFound) {
				return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: load account for event %q: %w", journal.EventKey, accErr)
			}
			if accErr == nil {
				accountID = acc.Id
				var candidateAllocs []model.QuotaAllocation
				if aerr := m.DB.WithContext(ctx).Where("account_id = ?", acc.Id).Order("id DESC").Find(&candidateAllocs).Error; aerr != nil {
					return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: load allocations for event %q: %w", journal.EventKey, aerr)
				}
				if len(candidateAllocs) > 0 {
					hasScopeTable, herr := quotaGroupScopeTableExists(m.DB.WithContext(ctx))
					if herr != nil {
						return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: check quota_group_scopes table for event %q: %w", journal.EventKey, herr)
					}
					for _, alloc := range candidateAllocs {
						var qt model.Quota
						if qerr := m.DB.WithContext(ctx).First(&qt, alloc.QuotaID).Error; qerr != nil {
							if errors.Is(qerr, gorm.ErrRecordNotFound) {
								continue
							}
							return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: load quota %d for event %q: %w", alloc.QuotaID, journal.EventKey, qerr)
						}
						groupAllowed := false
						if hasScopeTable {
							var scopeCount int64
							if serr := m.DB.WithContext(ctx).Model(&model.QuotaGroupScope{}).Where("quota_id = ?", qt.Id).Count(&scopeCount).Error; serr != nil {
								return QuotaBatchCommit{}, serr
							}
							if scopeCount > 0 {
								var matchingScope int64
								if merr := m.DB.WithContext(ctx).Model(&model.QuotaGroupScope{}).Where("quota_id = ? AND group_id = ?", qt.Id, journal.GroupID).Count(&matchingScope).Error; merr != nil {
									return QuotaBatchCommit{}, merr
								}
								groupAllowed = matchingScope > 0
							} else {
								groupAllowed = (alloc.GroupID == journal.GroupID || alloc.GroupID == 0) && qt.GroupID == journal.GroupID
							}
						} else {
							groupAllowed = (alloc.GroupID == journal.GroupID || alloc.GroupID == 0) && qt.GroupID == journal.GroupID
						}
						if !groupAllowed {
							continue
						}
						quotaID = alloc.QuotaID
						allocID = alloc.Id
						if qt.OwnerUserID > 0 {
							ownerID = qt.OwnerUserID
						}
						if alloc.State == QuotaAllocationPeriodSuspended {
							reason = "period_suspended"
						} else if alloc.State == model.QuotaAllocationReleased {
							reason = "allocation_released"
						} else if alloc.ExpiresAt != 0 && alloc.ExpiresAt <= now.Unix() {
							reason = "allocation_expired"
						} else if alloc.AssignedBytes-alloc.ConsumedBytes-alloc.ReservedBytes <= 0 {
							reason = "allocation_exhausted"
						}
						break
					}
				} else {
					resolvedOwner, rerr := QuotaOwnerUserIDTx(m.DB.WithContext(ctx), &acc)
					if rerr != nil {
						return QuotaBatchCommit{}, fmt.Errorf("nft quota mapper: resolve owner for event %q: %w", journal.EventKey, rerr)
					}
					if resolvedOwner > 0 {
						ownerID = resolvedOwner
					}
				}
			}
			if ownerID <= 0 {
				ownerUnresolved = true
			}
			metadata, merr := json.Marshal(map[string]any{
				"source": "nftables", "eventKey": journal.EventKey, "groupId": journal.GroupID,
				"clientIdentity": journal.ClientIdentity, "unmappedBytes": journal.Bytes,
				"reason": reason, "needsReview": true, "ownerUnresolved": ownerUnresolved,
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
