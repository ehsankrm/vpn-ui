package database

import (
	"errors"
	"fmt"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrRadiusQuotaUsageProjection = errors.New("radius quota usage projection rejected")

type radiusQuotaUsageProjection struct {
	allocations     map[int]int64
	creditLots      map[int]int64
	allocationSources map[int]int64
	preDeductedLots map[int]bool
}

// prepareRadiusQuotaUsageProjection validates exact allocation/lot attribution while
// still inside CommitQuotaBatch's transaction. No quota selection or Priority policy
// is performed here. Events without either reference remain legacy collector events;
// a partially specified pair is always rejected.
func prepareRadiusQuotaUsageProjection(tx *gorm.DB, events []QuotaBatchEvent) (*radiusQuotaUsageProjection, error) {
	projection := &radiusQuotaUsageProjection{
		allocations:     make(map[int]int64),
		creditLots:      make(map[int]int64),
		allocationSources: make(map[int]int64),
		preDeductedLots: make(map[int]bool),
	}
	hasLedgerTable := tx.Migrator().HasTable(&model.QuotaLedgerEntry{})
	allocations := make(map[int]model.QuotaAllocation)
	quotas := make(map[int]model.Quota)
	creditLots := make(map[int]model.QuotaCreditLot)
	now := time.Now().Unix()

	for i, event := range events {
		var usageBytes int64
		for effectIndex, ledger := range quotaBatchEventEffects(event) {
			if ledger.EntryType != "usage" {
				continue
			}
			if ledger.AllocationID == 0 && ledger.CreditLotID == 0 {
				continue
			}
			if ledger.AllocationID <= 0 || ledger.CreditLotID <= 0 || event.Journal.Bytes <= 0 || ledger.DeltaBytes >= 0 {
				return nil, fmt.Errorf("%w: event %d effect %d has incomplete debit identity or amount", ErrRadiusQuotaUsageProjection, i, effectIndex)
			}
			debitBytes := -ledger.DeltaBytes
			if debitBytes > event.Journal.Bytes-usageBytes {
				return nil, fmt.Errorf("%w: event %d debit effects exceed source bytes", ErrRadiusQuotaUsageProjection, i)
			}
			usageBytes += debitBytes

			allocation, ok := allocations[ledger.AllocationID]
			if !ok {
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&allocation, ledger.AllocationID).Error; err != nil {
					return nil, fmt.Errorf("%w: event %d allocation: %v", ErrRadiusQuotaUsageProjection, i, err)
				}
				allocations[ledger.AllocationID] = allocation
			}
			quota, ok := quotas[allocation.QuotaID]
			if !ok {
				if err := tx.First(&quota, allocation.QuotaID).Error; err != nil {
					return nil, fmt.Errorf("%w: event %d quota: %v", ErrRadiusQuotaUsageProjection, i, err)
				}
				quotas[allocation.QuotaID] = quota
			}
			lot, ok := creditLots[ledger.CreditLotID]
			if !ok {
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lot, ledger.CreditLotID).Error; err != nil {
					return nil, fmt.Errorf("%w: event %d credit lot: %v", ErrRadiusQuotaUsageProjection, i, err)
				}
				creditLots[ledger.CreditLotID] = lot
			}
			observedAt := event.Journal.ObservedAt
			if observedAt <= 0 {
				observedAt = now
			}
			// A quota with explicit group scopes may be shared by several groups.
			// In that mode allocation.GroupID=0 means the allocation is group-agnostic;
			// the authenticated event group must still be present in the quota scope.
			var scopeCount int64
			if err := tx.Model(&model.QuotaGroupScope{}).Where("quota_id = ?", quota.Id).Count(&scopeCount).Error; err != nil {
				return nil, fmt.Errorf("%w: event %d quota scopes: %v", ErrRadiusQuotaUsageProjection, i, err)
			}
			groupMatches := false
			if scopeCount > 0 {
				var matchingScope int64
				if err := tx.Model(&model.QuotaGroupScope{}).Where("quota_id = ? AND group_id = ?", quota.Id, event.Journal.GroupID).Count(&matchingScope).Error; err != nil {
					return nil, fmt.Errorf("%w: event %d quota group scope: %v", ErrRadiusQuotaUsageProjection, i, err)
				}
				groupMatches = matchingScope == 1 && (allocation.GroupID == 0 || allocation.GroupID == event.Journal.GroupID)
			} else {
				groupMatches = allocation.GroupID > 0 && allocation.GroupID == event.Journal.GroupID &&
					quota.GroupID == allocation.GroupID
			}
			isPreDeducted := false
			if hasLedgerTable {
				var preCnt int64
				if err := tx.Model(&model.QuotaLedgerEntry{}).
					Where("allocation_id = ? AND entry_type = ?", allocation.Id, "client_allocate").
					Count(&preCnt).Error; err != nil {
					return nil, fmt.Errorf("%w: event %d pre-deduct check: %v", ErrRadiusQuotaUsageProjection, i, err)
				}
				isPreDeducted = preCnt > 0
			}
			if isPreDeducted {
				var source model.QuotaAllocationSource
				if err := tx.Clauses(clause.Locking{Strength:"UPDATE"}).
					Where("allocation_id = ? AND credit_lot_id = ?", allocation.Id, ledger.CreditLotID).
					First(&source).Error; err != nil {
						return nil, fmt.Errorf("%w: event %d allocation/lot source slice: %v", ErrRadiusQuotaUsageProjection, i, err)
				}
				if source.AssignedBytes < 0 || source.ConsumedBytes < 0 || source.ReturnedBytes < 0 ||
					source.ConsumedBytes > source.AssignedBytes || source.ReturnedBytes > source.AssignedBytes-source.ConsumedBytes ||
					source.AssignedBytes-source.ConsumedBytes-source.ReturnedBytes < debitBytes {
					return nil, fmt.Errorf("%w: event %d allocation/lot source slice has insufficient bytes", ErrRadiusQuotaUsageProjection, i)
				}
				if debitBytes > int64(^uint64(0)>>1)-projection.allocationSources[source.Id] {
					return nil, fmt.Errorf("%w: event %d source slice usage overflows int64", ErrRadiusQuotaUsageProjection, i)
				}
				projection.allocationSources[source.Id] += debitBytes
				projection.preDeductedLots[ledger.CreditLotID] = true
			}
			lotStateOK := lot.State == model.QuotaLotAvailable
			if isPreDeducted {
				lotStateOK = lot.State == model.QuotaLotAvailable || lot.State == "active" || lot.State == model.QuotaLotExhausted
			}
			if allocation.QuotaID != ledger.QuotaID || allocation.AccountID != ledger.AccountID ||
				!groupMatches ||
				allocation.State != model.QuotaAllocationActive || (allocation.ExpiresAt != 0 && allocation.ExpiresAt <= observedAt) ||
				quota.OwnerUserID != ledger.OwnerUserID || quota.State != model.QuotaStateActive ||
				lot.QuotaID != quota.Id || lot.OwnerUserID != quota.OwnerUserID ||
				!lotStateOK || (lot.ExpiresAt != 0 && lot.ExpiresAt <= observedAt) {
				return nil, fmt.Errorf("%w: event %d exact owner/account/group/quota/lot tuple mismatch", ErrRadiusQuotaUsageProjection, i)
			}
			if allocation.AssignedBytes < 0 || allocation.ReservedBytes < 0 || allocation.ConsumedBytes < 0 ||
				lot.GrantedBytes < 0 || lot.AvailableBytes < 0 || lot.ReservedBytes < 0 ||
				lot.ConsumedBytes < 0 || lot.RevokedBytes < 0 {
				return nil, fmt.Errorf("%w: event %d has negative balance projection", ErrRadiusQuotaUsageProjection, i)
			}
			if debitBytes > int64(^uint64(0)>>1)-projection.allocations[ledger.AllocationID] ||
				debitBytes > int64(^uint64(0)>>1)-projection.creditLots[ledger.CreditLotID] {
				return nil, fmt.Errorf("%w: event %d aggregate usage overflows int64", ErrRadiusQuotaUsageProjection, i)
			}
			projection.allocations[ledger.AllocationID] += debitBytes
			projection.creditLots[ledger.CreditLotID] += debitBytes
		}
		hasOverageOrUnmapped := false
		for _, ledger := range quotaBatchEventEffects(event) {
			if ledger.EntryType == "usage_overage" || ledger.EntryType == "usage_unmapped" {
				hasOverageOrUnmapped = true
				break
			}
		}
		if usageBytes > 0 && !hasOverageOrUnmapped && usageBytes != event.Journal.Bytes {
			return nil, fmt.Errorf("%w: event %d debit effects do not equal source bytes", ErrRadiusQuotaUsageProjection, i)
		}
	}

	for id, amount := range projection.allocations {
		var allocation model.QuotaAllocation
		if err := tx.First(&allocation, id).Error; err != nil {
			return nil, fmt.Errorf("%w: allocation %d: %v", ErrRadiusQuotaUsageProjection, id, err)
		}
		if allocation.ReservedBytes > allocation.AssignedBytes ||
			allocation.ConsumedBytes > allocation.AssignedBytes-allocation.ReservedBytes {
			return nil, fmt.Errorf("%w: allocation %d has inconsistent balance projections", ErrRadiusQuotaUsageProjection, id)
		}
		if allocation.AssignedBytes-allocation.ReservedBytes-allocation.ConsumedBytes < amount {
			return nil, fmt.Errorf("%w: allocation %d has insufficient available bytes", ErrRadiusQuotaUsageProjection, id)
		}
	}
	for id, amount := range projection.creditLots {
		var lot model.QuotaCreditLot
		if err := tx.First(&lot, id).Error; err != nil {
			return nil, fmt.Errorf("%w: credit lot %d: %v", ErrRadiusQuotaUsageProjection, id, err)
		}
		if !projection.preDeductedLots[id] && lot.AvailableBytes < amount {
			return nil, fmt.Errorf("%w: credit lot %d has insufficient available bytes", ErrRadiusQuotaUsageProjection, id)
		}
		if lot.ConsumedBytes > int64(^uint64(0)>>1)-amount {
			return nil, fmt.Errorf("%w: credit lot %d consumed balance would overflow", ErrRadiusQuotaUsageProjection, id)
		}
	}
	return projection, nil
}

func applyRadiusQuotaUsageProjection(tx *gorm.DB, projection *radiusQuotaUsageProjection) error {
	if projection == nil {
		return nil
	}
	for id, amount := range projection.allocations {
		result := tx.Model(&model.QuotaAllocation{}).
			Where("id = ? AND state = ? AND assigned_bytes - reserved_bytes - consumed_bytes >= ?", id, "active", amount).
			Updates(map[string]any{
				"consumed_bytes": gorm.Expr("consumed_bytes + ?", amount),
				"state": gorm.Expr("CASE WHEN assigned_bytes - reserved_bytes - consumed_bytes = ? THEN ? ELSE state END",
					amount, model.QuotaAllocationExhausted),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("%w: allocation %d changed during commit", ErrRadiusQuotaUsageProjection, id)
		}
	}
	for id, amount := range projection.allocationSources {
		result := tx.Model(&model.QuotaAllocationSource{}).
			Where("id = ? AND assigned_bytes - consumed_bytes - returned_bytes >= ?", id, amount).
			Update("consumed_bytes", gorm.Expr("consumed_bytes + ?", amount))
		if result.Error != nil { return result.Error }
		if result.RowsAffected != 1 {
			return fmt.Errorf("%w: allocation source slice %d changed during commit", ErrRadiusQuotaUsageProjection, id)
		}
	}
	for id, amount := range projection.creditLots {
		if projection.preDeductedLots[id] {
			result := tx.Model(&model.QuotaCreditLot{}).
				Where("id = ? AND granted_bytes >= 0 AND reserved_bytes >= 0 AND consumed_bytes >= 0 AND revoked_bytes >= 0", id).
				Update("consumed_bytes", gorm.Expr("consumed_bytes + ?", amount))
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return fmt.Errorf("%w: credit lot %d changed during commit", ErrRadiusQuotaUsageProjection, id)
			}
			continue
		}
		result := tx.Model(&model.QuotaCreditLot{}).
			Where("id = ? AND state = ? AND available_bytes >= ? AND granted_bytes >= 0 AND reserved_bytes >= 0 AND consumed_bytes >= 0 AND revoked_bytes >= 0",
				id, "available", amount).
			Updates(map[string]any{
				"available_bytes": gorm.Expr("available_bytes - ?", amount),
				"consumed_bytes":  gorm.Expr("consumed_bytes + ?", amount),
				"state": gorm.Expr("CASE WHEN available_bytes - ? = 0 THEN ? ELSE state END",
					amount, model.QuotaLotExhausted),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("%w: credit lot %d changed during commit", ErrRadiusQuotaUsageProjection, id)
		}
	}
	return nil
}
