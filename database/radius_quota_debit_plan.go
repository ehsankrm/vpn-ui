package database

import (
	"errors"
	"fmt"
	"sort"
)

var ErrRadiusQuotaDebitPlan = errors.New("radius quota debit plan rejected")

// RadiusQuotaDebitLot is the spendable part of one provenance-preserving credit lot.
type RadiusQuotaDebitLot struct {
	ID             int
	QuotaID        int
	AvailableBytes int64
	CreatedAt      int64
}

// RadiusQuotaDebitCandidate describes one active account allocation for the
// authenticated group. Candidates are ordered by quota age, never by caller map order.
type RadiusQuotaDebitCandidate struct {
	AllocationID   int
	AccountID      int
	QuotaID        int
	OwnerUserID    int
	GroupID        int
	QuotaCreatedAt int64
	AvailableBytes int64
	Lots           []RadiusQuotaDebitLot
}

// RadiusQuotaDebitEffect is one exact allocation/lot debit. A source usage event
// may produce several effects when it crosses an allocation or credit-lot boundary.
type RadiusQuotaDebitEffect struct {
	AllocationID int
	AccountID    int
	QuotaID      int
	OwnerUserID  int
	GroupID      int
	CreditLotID  int
	Bytes        int64
}

// PlanRadiusQuotaUsageDebits splits one measured usage amount across eligible
// same-group allocations, oldest quota first, then oldest available lot within
// that quota. It is pure: it reads no database state and changes no balances.
func PlanRadiusQuotaUsageDebits(groupID int, bytes int64, candidates []RadiusQuotaDebitCandidate) ([]RadiusQuotaDebitEffect, error) {
	if groupID <= 0 || bytes <= 0 || len(candidates) == 0 {
		return nil, fmt.Errorf("%w: group, positive usage, and candidates are required", ErrRadiusQuotaDebitPlan)
	}
	ordered := append([]RadiusQuotaDebitCandidate(nil), candidates...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].QuotaCreatedAt != ordered[j].QuotaCreatedAt {
			return ordered[i].QuotaCreatedAt < ordered[j].QuotaCreatedAt
		}
		if ordered[i].QuotaID != ordered[j].QuotaID {
			return ordered[i].QuotaID < ordered[j].QuotaID
		}
		return ordered[i].AllocationID < ordered[j].AllocationID
	})

	seenAllocations := make(map[int]bool, len(ordered))
	seenLots := make(map[[2]int]bool)
	remaining := bytes
	effects := make([]RadiusQuotaDebitEffect, 0, len(ordered))
	for _, candidate := range ordered {
		if candidate.AllocationID <= 0 || candidate.AccountID <= 0 || candidate.QuotaID <= 0 ||
			candidate.OwnerUserID <= 0 || candidate.GroupID != groupID || candidate.AvailableBytes < 0 ||
			seenAllocations[candidate.AllocationID] {
			return nil, fmt.Errorf("%w: invalid, duplicate, or cross-group allocation", ErrRadiusQuotaDebitPlan)
		}
		seenAllocations[candidate.AllocationID] = true
		if remaining == 0 {
			break
		}
		lots := append([]RadiusQuotaDebitLot(nil), candidate.Lots...)
		sort.Slice(lots, func(i, j int) bool {
			if lots[i].CreatedAt != lots[j].CreatedAt {
				return lots[i].CreatedAt < lots[j].CreatedAt
			}
			return lots[i].ID < lots[j].ID
		})
		allocationRemaining := candidate.AvailableBytes
		for _, lot := range lots {
			lotKey := [2]int{candidate.AllocationID, lot.ID}
			if lot.ID <= 0 || lot.QuotaID != candidate.QuotaID || lot.AvailableBytes < 0 || seenLots[lotKey] {
				return nil, fmt.Errorf("%w: invalid, duplicate, or mismatched allocation/credit-lot source", ErrRadiusQuotaDebitPlan)
			}
			seenLots[lotKey] = true
			if remaining == 0 || allocationRemaining == 0 {
				break
			}
			take := remaining
			if take > allocationRemaining {
				take = allocationRemaining
			}
			if take > lot.AvailableBytes {
				take = lot.AvailableBytes
			}
			if take == 0 {
				continue
			}
			effects = append(effects, RadiusQuotaDebitEffect{
				AllocationID: candidate.AllocationID, AccountID: candidate.AccountID,
				QuotaID: candidate.QuotaID, OwnerUserID: candidate.OwnerUserID,
				GroupID: groupID, CreditLotID: lot.ID, Bytes: take,
			})
			remaining -= take
			allocationRemaining -= take
		}
	}
	if remaining != 0 {
		return nil, fmt.Errorf("%w: insufficient available credit in the authenticated group", ErrRadiusQuotaDebitPlan)
	}
	return effects, nil
}
