package database

import (
	"errors"
	"math"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var ErrRadiusQuotaDebitCandidates = errors.New("radius quota debit candidates unavailable")

// LoadRadiusQuotaDebitCandidates enriches the already group-scoped active allocations
// with spendable, unexpired credit lots. Allocation availability is capped by the
// sum of its eligible lots so the planner can never create a debit the ledger cannot fund.
func LoadRadiusQuotaDebitCandidates(db *gorm.DB, candidates []RadiusQuotaCandidate, now time.Time) ([]RadiusQuotaDebitCandidate, error) {
	if db == nil {
		return nil, ErrRadiusQuotaDebitCandidates
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	quotaIDs := make([]int, 0, len(candidates))
	seenQuotas := make(map[int]bool, len(candidates))
	seenAllocations := make(map[int]bool, len(candidates))
	for _, candidate := range candidates {
		if candidate.AllocationID <= 0 || candidate.AccountID <= 0 || candidate.QuotaID <= 0 ||
			candidate.OwnerUserID <= 0 || candidate.GroupID <= 0 || seenAllocations[candidate.AllocationID] {
			return nil, ErrRadiusQuotaDebitCandidates
		}
		seenAllocations[candidate.AllocationID] = true
		if !seenQuotas[candidate.QuotaID] {
			seenQuotas[candidate.QuotaID] = true
			quotaIDs = append(quotaIDs, candidate.QuotaID)
		}
	}

	var quotas []model.Quota
	if err := db.Where("id IN ? AND state = ?", quotaIDs, model.QuotaStateActive).Find(&quotas).Error; err != nil {
		return nil, err
	}
	quotaByID := make(map[int]model.Quota, len(quotas))
	for _, quota := range quotas {
		quotaByID[quota.Id] = quota
	}

	var lots []model.QuotaCreditLot
	if err := db.Where("quota_id IN ? AND state = ? AND available_bytes > 0 AND (expires_at = 0 OR expires_at > ?)",
		quotaIDs, model.QuotaLotAvailable, now.Unix()).Order("created_at ASC").Order("id ASC").Find(&lots).Error; err != nil {
		return nil, err
	}
	lotsByQuota := make(map[int][]RadiusQuotaDebitLot, len(quotaIDs))
	for _, lot := range lots {
		quota, ok := quotaByID[lot.QuotaID]
		if !ok || lot.OwnerUserID != quota.OwnerUserID || lot.AvailableBytes < 0 {
			continue
		}
		lotsByQuota[lot.QuotaID] = append(lotsByQuota[lot.QuotaID], RadiusQuotaDebitLot{
			ID: lot.Id, QuotaID: lot.QuotaID, AvailableBytes: lot.AvailableBytes, CreatedAt: lot.CreatedAt,
		})
	}

	allocIDs := make([]int, 0, len(candidates))
	for _, c := range candidates {
		allocIDs = append(allocIDs, c.AllocationID)
	}
	preDeductedAlloc := make(map[int]bool, len(candidates))
	if db.Migrator().HasTable(&model.QuotaLedgerEntry{}) {
		var preIDs []int
		if err := db.Model(&model.QuotaLedgerEntry{}).
			Distinct("allocation_id").
			Where("allocation_id IN ? AND entry_type = ?", allocIDs, "client_allocate").
			Pluck("allocation_id", &preIDs).Error; err != nil {
			return nil, err
		}
		for _, id := range preIDs { preDeductedAlloc[id] = true }
	}
	result := make([]RadiusQuotaDebitCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		quota, ok := quotaByID[candidate.QuotaID]
		if !ok || quota.OwnerUserID != candidate.OwnerUserID {
			continue
		}
		allocationAvailable := candidate.AssignedBytes - candidate.ReservedBytes - candidate.ConsumedBytes
		if candidate.AssignedBytes < 0 || candidate.ReservedBytes < 0 || candidate.ConsumedBytes < 0 ||
			candidate.ReservedBytes > candidate.AssignedBytes || candidate.ConsumedBytes > candidate.AssignedBytes-candidate.ReservedBytes {
			return nil, ErrRadiusQuotaDebitCandidates
		}
		if preDeductedAlloc[candidate.AllocationID] {
			var sources []model.QuotaAllocationSource
			if err := db.Where("allocation_id = ?", candidate.AllocationID).Order("id ASC").Find(&sources).Error; err != nil {
				return nil, err
			}
			if len(sources) == 0 { continue } // legacy funding provenance is unknown; fail closed
			var sourceLotIDs []int
			for _, source := range sources {
				if source.AssignedBytes < 0 || source.ConsumedBytes < 0 || source.ReturnedBytes < 0 ||
					source.ConsumedBytes > source.AssignedBytes || source.ReturnedBytes > source.AssignedBytes-source.ConsumedBytes {
					return nil, ErrRadiusQuotaDebitCandidates
				}
				if remaining := source.AssignedBytes-source.ConsumedBytes-source.ReturnedBytes; remaining > 0 {
					sourceLotIDs = append(sourceLotIDs, source.CreditLotID)
				}
			}
			var sourceLots []model.QuotaCreditLot
			if len(sourceLotIDs) > 0 {
				if err := db.Where("id IN ? AND quota_id = ? AND owner_user_id = ? AND (expires_at = 0 OR expires_at > ?)",
					sourceLotIDs, candidate.QuotaID, candidate.OwnerUserID, now.Unix()).Find(&sourceLots).Error; err != nil { return nil, err }
			}
			lotByID := make(map[int]model.QuotaCreditLot, len(sourceLots))
			for _, lot := range sourceLots { lotByID[lot.Id] = lot }
			var mappedLots []RadiusQuotaDebitLot
			var mappedAvailable int64
			for _, source := range sources {
				remaining := source.AssignedBytes-source.ConsumedBytes-source.ReturnedBytes
				lot, ok := lotByID[source.CreditLotID]
				if remaining <= 0 || !ok || (lot.State != model.QuotaLotAvailable && lot.State != model.QuotaLotExhausted && lot.State != "active") { continue }
				if remaining > int64(^uint64(0)>>1)-mappedAvailable { return nil, ErrRadiusQuotaDebitCandidates }
				mappedLots = append(mappedLots, RadiusQuotaDebitLot{ID:lot.Id,QuotaID:lot.QuotaID,AvailableBytes:remaining,CreatedAt:lot.CreatedAt})
				mappedAvailable += remaining
			}
			if mappedAvailable > allocationAvailable { mappedAvailable = allocationAvailable }
			if mappedAvailable <= 0 { continue }
			result = append(result, RadiusQuotaDebitCandidate{
				AllocationID:candidate.AllocationID,AccountID:candidate.AccountID,QuotaID:candidate.QuotaID,
				OwnerUserID:candidate.OwnerUserID,GroupID:candidate.GroupID,QuotaCreatedAt:quota.CreatedAt,
				AvailableBytes:mappedAvailable,Lots:mappedLots,
			})
			continue
		}
		eligibleLots := lotsByQuota[candidate.QuotaID]
		var lotAvailable int64
		for _, lot := range eligibleLots {
			if lot.AvailableBytes > math.MaxInt64-lotAvailable {
				return nil, ErrRadiusQuotaDebitCandidates
			}
			lotAvailable += lot.AvailableBytes
		}
		if lotAvailable < allocationAvailable {
			allocationAvailable = lotAvailable
		}
		if allocationAvailable <= 0 {
			continue
		}
		result = append(result, RadiusQuotaDebitCandidate{
			AllocationID: candidate.AllocationID, AccountID: candidate.AccountID, QuotaID: candidate.QuotaID,
			OwnerUserID: candidate.OwnerUserID, GroupID: candidate.GroupID, QuotaCreatedAt: quota.CreatedAt,
			AvailableBytes: allocationAvailable, Lots: eligibleLots,
		})
	}
	return result, nil
}
