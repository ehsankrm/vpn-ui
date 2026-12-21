package database

import (
	"encoding/json"
	"fmt"
	"errors"
	"sort"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var ErrQuotaDashboardAccessDenied = errors.New("quota dashboard: access denied")

// QuotaLedgerHistorySummary aggregates ledger movements by financial category.
type QuotaLedgerHistorySummary struct {
	AllocationsBytes int64 `json:"allocationsBytes"`
	ReductionsBytes  int64 `json:"reductionsBytes"`
	DeletionsBytes   int64 `json:"deletionsBytes"`
	ConsumptionBytes int64 `json:"consumptionBytes"`
	OverageBytes     int64 `json:"overageBytes"`
	UnmappedBytes    int64 `json:"unmappedBytes"`
	RefundsBytes     int64 `json:"refundsBytes"`
	AdjustmentsBytes int64 `json:"adjustmentsBytes"`
	TransferInBytes  int64 `json:"transferInBytes"`
	TransferOutBytes int64 `json:"transferOutBytes"`
	RevokedBytes     int64 `json:"revokedBytes"`
	TotalEntries     int64 `json:"totalEntries"`
}

// QuotaLedgerHistoryEntry is a safe projection of one immutable QuotaLedgerEntry.
type QuotaLedgerHistoryEntry struct {
	Id                 int    `json:"id"`
	EntryType          string `json:"entryType"`
	Category           string `json:"category"`
	DeltaBytes         int64  `json:"deltaBytes"`
	OwnerUserID        int    `json:"ownerUserId"`
	QuotaID            int    `json:"quotaId"`
	CreditLotID        int    `json:"creditLotId"`
	RelatedCreditLotID int    `json:"relatedCreditLotId"`
	AllocationID       int    `json:"allocationId"`
	AccountID          int    `json:"accountId"`
	OperationID        int    `json:"operationId"`
	SourceEventID      int    `json:"sourceEventId"`
	MetadataJSON       string `json:"metadataJson"`
	CreatedAt          int64  `json:"createdAt"`
}

// QuotaDashboardRow represents the complete, ledger-backed financial and policy
// state of a single Quota owned by an Admin or Reseller.
type QuotaDashboardRow struct {
	QuotaID                      int                       `json:"quotaId"`
	Name                         string                    `json:"name"`
	State                        string                    `json:"state"`
	OwnerUserID                  int                       `json:"ownerUserId"`
	OwnerUsername                string                    `json:"ownerUsername"`
	OwnerIsReseller              bool                      `json:"ownerIsReseller"`
	OwnerIsSuperAdmin            bool                      `json:"ownerIsSuperAdmin"`
	CreatedBy                    int                       `json:"createdBy"`
	InitialCreditBytes           int64                     `json:"initialCreditBytes"`
	AssignedCreditBytes          int64                     `json:"assignedCreditBytes"`
	ConsumedBytes                int64                     `json:"consumedBytes"`
	OverageBytes                 int64                     `json:"overageBytes"`
	UnmappedBytes                int64                     `json:"unmappedBytes"`
	RefundedBytes                int64                     `json:"refundedBytes"`
	AdjustmentBytes              int64                     `json:"adjustmentBytes"`
	TotalBalanceBytes            int64                     `json:"totalBalanceBytes"`
	UnallocatedBalanceBytes      int64                     `json:"unallocatedBalanceBytes"`
	ClientAssignedBytes          int64                     `json:"clientAssignedBytes"`
	ClientRealRemainingBytes     int64                     `json:"clientRealRemainingBytes"`
	ReservedBytes                int64                     `json:"reservedBytes"`
	ClientCount                  int                       `json:"clientCount"`
	MaxClients                   int                       `json:"maxClients"`
	RemainingClientCapacity      int                       `json:"remainingClientCapacity"`
	SpeedLimitUpBytesPerSecond   int64                     `json:"speedLimitUpBytesPerSecond"`
	SpeedLimitDownBytesPerSecond int64                     `json:"speedLimitDownBytesPerSecond"`
	DailyLimitBytes              int64                     `json:"dailyLimitBytes"`
	MonthlyLimitBytes            int64                     `json:"monthlyLimitBytes"`
	YearlyLimitBytes             int64                     `json:"yearlyLimitBytes"`
	AllowedGroupIDs              []int                     `json:"allowedGroupIds"`
	StartsAt                     int64                     `json:"startsAt"`
	ExpiresAt                    int64                     `json:"expiresAt"`
	AutoRenewEnabled             bool                      `json:"autoRenewEnabled"`
	AutoRenewCount               int                       `json:"autoRenewCount"`
	AutoRenewLimit               int                       `json:"autoRenewLimit"`
	AccountingBalanced           bool                      `json:"accountingBalanced"`
	InvariantDeltaBytes          int64                     `json:"invariantDeltaBytes"`
	History                      QuotaLedgerHistorySummary `json:"history"`
	RecentEntries                []QuotaLedgerHistoryEntry `json:"recentEntries,omitempty"`
}

// QuotaOwnerSummary aggregates financial quota metrics per Admin or Reseller
// for the Main Admin dashboard view.
type QuotaOwnerSummary struct {
	OwnerUserID              int    `json:"ownerUserId"`
	OwnerUsername            string `json:"ownerUsername"`
	OwnerIsReseller          bool   `json:"ownerIsReseller"`
	OwnerIsSuperAdmin        bool   `json:"ownerIsSuperAdmin"`
	QuotaCount               int    `json:"quotaCount"`
	InitialCreditBytes       int64  `json:"initialCreditBytes"`
	AssignedCreditBytes      int64  `json:"assignedCreditBytes"`
	ConsumedBytes            int64  `json:"consumedBytes"`
	OverageBytes             int64  `json:"overageBytes"`
	UnmappedBytes            int64  `json:"unmappedBytes"`
	RefundedBytes            int64  `json:"refundedBytes"`
	AdjustmentBytes          int64  `json:"adjustmentBytes"`
	TotalBalanceBytes        int64  `json:"totalBalanceBytes"`
	UnallocatedBalanceBytes  int64  `json:"unallocatedBalanceBytes"`
	ClientRealRemainingBytes int64  `json:"clientRealRemainingBytes"`
	ReservedBytes            int64  `json:"reservedBytes"`
	ClientCount              int    `json:"clientCount"`
	AllAccountingBalanced    bool   `json:"allAccountingBalanced"`
}

// QuotaDashboardResponse is returned by GetQuotaDashboard.
type QuotaDashboardResponse struct {
	Quotas []QuotaDashboardRow `json:"quotas"`
	Owners []QuotaOwnerSummary `json:"owners,omitempty"`
}

// QuotaLedgerListResponse is returned by ListQuotaLedgerEntries.
type QuotaLedgerListResponse struct {
	Rows       []QuotaLedgerHistoryEntry `json:"rows"`
	More       bool                      `json:"more"`
	NextBefore int                       `json:"nextBefore"`
}

// ClassifyQuotaLedgerEntry maps an immutable QuotaLedgerEntry.EntryType to a
// canonical financial history category.
func ClassifyQuotaLedgerEntry(entryType string) string {
	t := strings.ToLower(strings.TrimSpace(entryType))
	switch {
	case strings.Contains(t, "refund") || strings.Contains(t, "return"):
		return "refunds"
	case strings.Contains(t, "adjust") || strings.Contains(t, "reconcile"):
		return "adjustments"
	case strings.Contains(t, "delete") || strings.Contains(t, "remove") || strings.Contains(t, "release"):
		return "deletions"
	case strings.Contains(t, "reduce") || strings.Contains(t, "decrease") || strings.Contains(t, "revoke"):
		return "reductions"
	case strings.Contains(t, "alloc") || strings.Contains(t, "assign"):
		return "allocations"
	case strings.Contains(t, "unmapped"):
		return "unmapped"
	case strings.Contains(t, "usage") || strings.Contains(t, "debit") || strings.Contains(t, "consume") || strings.Contains(t, "traffic"):
		return "consumption"
	case strings.Contains(t, "transfer_in") || strings.Contains(t, "renew_in") || strings.Contains(t, "renewal_in") || strings.Contains(t, "grant") || strings.Contains(t, "lot"):
		return "grants"
	case strings.Contains(t, "transfer_out") || strings.Contains(t, "renew_out") || strings.Contains(t, "renewal_out"):
		return "transfers_out"
	default:
		return "other"
	}
}


const quotaLedgerSummaryBatchSize = 500

type quotaLedgerSummary struct {
	history        QuotaLedgerHistorySummary
	netBalance     int64
	grants         int64
	consumedByAlloc map[int]int64
	recent         []QuotaLedgerHistoryEntry
}

// summarizeQuotaLedger reads immutable ledger rows in bounded keyset batches.
// Financial totals still cover the complete ledger; only recent display rows
// are retained in memory when requested.
func summarizeQuotaLedger(db *gorm.DB, quotaID int, includeHistory bool, historyLimit int) (quotaLedgerSummary, error) {
	out := quotaLedgerSummary{consumedByAlloc: make(map[int]int64)}
	if includeHistory {
		out.recent = make([]QuotaLedgerHistoryEntry, 0, historyLimit)
	}
	beforeID := 0
	for {
		var batch []model.QuotaLedgerEntry
		q := db.Model(&model.QuotaLedgerEntry{}).Where("quota_id = ?", quotaID)
		if beforeID > 0 {
			q = q.Where("id < ?", beforeID)
		}
		if err := q.Select("id, entry_type, delta_bytes, owner_user_id, quota_id, credit_lot_id, related_credit_lot_id, allocation_id, account_id, operation_id, source_event_id, metadata_json, created_at").Order("id DESC").Limit(quotaLedgerSummaryBatchSize).Find(&batch).Error; err != nil {
			return quotaLedgerSummary{}, err
		}
		if len(batch) == 0 {
			break
		}
		for _, e := range batch {
			out.history.TotalEntries++
			cat := ClassifyQuotaLedgerEntry(e.EntryType)
			if e.AllocationID > 0 && cat == "consumption" {
				out.consumedByAlloc[e.AllocationID] += absInt64(e.DeltaBytes)
			}
			switch cat {
			case "grants":
				if e.DeltaBytes > 0 { out.grants += e.DeltaBytes }
				lower := strings.ToLower(e.EntryType)
				if strings.Contains(lower, "transfer_in") || strings.Contains(lower, "renew_in") || strings.Contains(lower, "renewal_in") {
					out.history.TransferInBytes += absInt64(e.DeltaBytes)
				}
				out.netBalance += e.DeltaBytes
			case "transfers_out":
				out.history.TransferOutBytes += absInt64(e.DeltaBytes)
				out.netBalance += e.DeltaBytes
			case "allocations":
				amt := absInt64(e.DeltaBytes)
				if amt == 0 && e.MetadataJSON != "" {
					var meta struct { AssignedBytes int64 `json:"assignedBytes"` }
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.AssignedBytes > 0 { amt = meta.AssignedBytes }
				}
				out.history.AllocationsBytes += amt
			case "reductions":
				amt := absInt64(e.DeltaBytes)
				if amt == 0 && e.MetadataJSON != "" {
					var meta struct { RefundedBytes int64 `json:"refundedBytes"` }
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.RefundedBytes > 0 { amt = meta.RefundedBytes }
				}
				out.history.ReductionsBytes += amt
				if strings.Contains(strings.ToLower(e.EntryType), "revoke") {
					out.history.RevokedBytes += absInt64(e.DeltaBytes)
					out.netBalance += e.DeltaBytes
				}
			case "deletions":
				amt := absInt64(e.DeltaBytes)
				if amt == 0 && e.MetadataJSON != "" {
					var meta struct { RefundedBytes int64 `json:"refundedBytes"` }
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.RefundedBytes > 0 { amt = meta.RefundedBytes }
				}
				out.history.DeletionsBytes += amt
			case "unmapped":
				if e.MetadataJSON != "" {
					var meta struct { UnmappedBytes int64 `json:"unmappedBytes"` }
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.UnmappedBytes > 0 { out.history.UnmappedBytes += meta.UnmappedBytes }
				}
			case "consumption":
				if strings.EqualFold(e.EntryType, "usage_overage") && e.MetadataJSON != "" {
					var meta struct { OverageBytes int64 `json:"overageBytes"` }
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.OverageBytes > 0 { out.history.OverageBytes += meta.OverageBytes }
				}
				amt := absInt64(e.DeltaBytes)
				out.history.ConsumptionBytes += amt
				out.netBalance -= amt
			case "refunds":
				amt := absInt64(e.DeltaBytes)
				out.history.RefundsBytes += amt
				out.netBalance += amt
			case "adjustments":
				out.history.AdjustmentsBytes += e.DeltaBytes
				out.netBalance += e.DeltaBytes
			}
			if includeHistory && len(out.recent) < historyLimit {
				out.recent = append(out.recent, QuotaLedgerHistoryEntry{
					Id:e.Id, EntryType:e.EntryType, Category:cat, DeltaBytes:e.DeltaBytes,
					OwnerUserID:e.OwnerUserID, QuotaID:e.QuotaID, CreditLotID:e.CreditLotID,
					RelatedCreditLotID:e.RelatedCreditLotID, AllocationID:e.AllocationID,
					AccountID:e.AccountID, OperationID:e.OperationID, SourceEventID:e.SourceEventID,
					MetadataJSON:e.MetadataJSON, CreatedAt:e.CreatedAt,
				})
			}
		}
		beforeID = batch[len(batch)-1].Id
		if len(batch) < quotaLedgerSummaryBatchSize { break }
	}
	return out, nil
}

// GetQuotaDashboard computes per-quota and per-owner financial metrics directly
// from QuotaLedgerEntry, QuotaCreditLot, QuotaAllocation, and QuotaGroupScope.
// Main Admins (IsSuperAdmin) can inspect all admins/resellers or filter by owner;
// non-super-admins/resellers are strictly scoped to their own OwnerUserID.
func GetQuotaDashboard(db *gorm.DB, caller *model.User, ownerUserIDFilter int, includeHistory bool, historyLimit int) (*QuotaDashboardResponse, error) {
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	if caller == nil || caller.Id <= 0 {
		return nil, ErrQuotaDashboardAccessDenied
	}
	if !caller.IsSuperAdmin {
		if ownerUserIDFilter > 0 && ownerUserIDFilter != caller.Id {
			return nil, ErrQuotaDashboardAccessDenied
		}
		ownerUserIDFilter = caller.Id
	}
	if historyLimit <= 0 || historyLimit > 100 {
		historyLimit = 20
	}

	if !db.Migrator().HasTable(&model.Quota{}) {
		return &QuotaDashboardResponse{Quotas: []QuotaDashboardRow{}}, nil
	}

	var quotas []model.Quota
	q := db.Model(&model.Quota{})
	if ownerUserIDFilter > 0 {
		q = q.Where("owner_user_id = ?", ownerUserIDFilter)
	}
	if err := q.Order("owner_user_id ASC, id ASC").Find(&quotas).Error; err != nil {
		return nil, err
	}
	if len(quotas) == 0 {
		return &QuotaDashboardResponse{Quotas: []QuotaDashboardRow{}, Owners: []QuotaOwnerSummary{}}, nil
	}

	quotaIDs := make([]int, 0, len(quotas))
	ownerIDSet := make(map[int]bool, len(quotas))
	for _, item := range quotas {
		quotaIDs = append(quotaIDs, item.Id)
		ownerIDSet[item.OwnerUserID] = true
	}
	ownerIDs := make([]int, 0, len(ownerIDSet))
	for id := range ownerIDSet {
		ownerIDs = append(ownerIDs, id)
	}

	usersByID := make(map[int]model.User, len(ownerIDs))
	if db.Migrator().HasTable(&model.User{}) && len(ownerIDs) > 0 {
		var users []model.User
		if err := db.Model(&model.User{}).Where("id IN ?", ownerIDs).Find(&users).Error; err != nil {
			return nil, err
		}
		for _, u := range users {
			usersByID[u.Id] = u
		}
	}

	scopesByQuota := make(map[int][]int)
	if db.Migrator().HasTable(&model.QuotaGroupScope{}) {
		var scopes []model.QuotaGroupScope
		if err := db.Model(&model.QuotaGroupScope{}).Where("quota_id IN ?", quotaIDs).Order("group_id ASC").Find(&scopes).Error; err != nil {
			return nil, err
		}
		for _, sc := range scopes {
			scopesByQuota[sc.QuotaID] = append(scopesByQuota[sc.QuotaID], sc.GroupID)
		}
	}

	lotsByQuota := make(map[int][]model.QuotaCreditLot)
	if db.Migrator().HasTable(&model.QuotaCreditLot{}) {
		var lots []model.QuotaCreditLot
		if err := db.Model(&model.QuotaCreditLot{}).Where("quota_id IN ?", quotaIDs).Find(&lots).Error; err != nil {
			return nil, err
		}
		for _, lot := range lots {
			lotsByQuota[lot.QuotaID] = append(lotsByQuota[lot.QuotaID], lot)
		}
	}

	allocsByQuota := make(map[int][]model.QuotaAllocation)
	if db.Migrator().HasTable(&model.QuotaAllocation{}) {
		var allocs []model.QuotaAllocation
		if err := db.Model(&model.QuotaAllocation{}).Where("quota_id IN ?", quotaIDs).Find(&allocs).Error; err != nil {
			return nil, err
		}
		for _, a := range allocs {
			allocsByQuota[a.QuotaID] = append(allocsByQuota[a.QuotaID], a)
		}
	}

	ledgerAvailable := db.Migrator().HasTable(&model.QuotaLedgerEntry{})

	rows := make([]QuotaDashboardRow, 0, len(quotas))
	ownerAgg := make(map[int]*QuotaOwnerSummary)

	for _, qt := range quotas {
		u := usersByID[qt.OwnerUserID]
		allowedGroups := scopesByQuota[qt.Id]
		if len(allowedGroups) == 0 && qt.GroupID > 0 {
			allowedGroups = []int{qt.GroupID}
		}

		lots := lotsByQuota[qt.Id]
		allocs := allocsByQuota[qt.Id]

		var lotGranted, lotAvailable, lotReserved, lotRevoked int64
		var startsAt, expiresAt int64
		for _, lot := range lots {
			lotGranted += lot.GrantedBytes
			lotAvailable += lot.AvailableBytes
			lotReserved += lot.ReservedBytes
			lotRevoked += lot.RevokedBytes
			if lot.CreatedAt > 0 && (startsAt == 0 || lot.CreatedAt < startsAt) {
				startsAt = lot.CreatedAt
			}
			if lot.ExpiresAt > expiresAt {
				expiresAt = lot.ExpiresAt
			}
		}
		if startsAt == 0 {
			startsAt = qt.CreatedAt
		}

		ledgerSummary := quotaLedgerSummary{}
		if ledgerAvailable {
			var err error
			ledgerSummary, err = summarizeQuotaLedger(db, qt.Id, includeHistory, historyLimit)
			if err != nil {
				return nil, fmt.Errorf("summarize ledger for quota %d: %w", qt.Id, err)
			}
		}
		consumedByAlloc := ledgerSummary.consumedByAlloc

		var clientAssigned, clientRemaining, allocReserved int64
		var clientCount int
		var autoRenewEnabled bool
		var autoRenewCount, autoRenewLimit int
		for _, a := range allocs {
			if a.State != model.QuotaAllocationReleased {
				clientCount++
				clientAssigned += a.AssignedBytes
				allocReserved += a.ReservedBytes
				consumed := consumedByAlloc[a.Id]
				if consumed == 0 && a.ConsumedBytes > 0 {
					consumed = a.ConsumedBytes
				}
				rem := a.AssignedBytes - consumed - a.ReservedBytes
				if rem > 0 {
					clientRemaining += rem
				}
			}
			if a.AutoRenewEnabled {
				autoRenewEnabled = true
			}
			autoRenewCount += a.AutoRenewCount
			if a.AutoRenewLimit > autoRenewLimit {
				autoRenewLimit = a.AutoRenewLimit
			}
			if a.ExpiresAt > expiresAt {
				expiresAt = a.ExpiresAt
			}
		}

		hist := ledgerSummary.history
		ledgerNetBalance := ledgerSummary.netBalance
		ledgerGrants := ledgerSummary.grants
		recent := ledgerSummary.recent

		/* Ledger history and balances are summarized in bounded keyset batches above.
		for _, e := range entries {
			hist.TotalEntries++
			cat := ClassifyQuotaLedgerEntry(e.EntryType)
			switch cat {
			case "grants":
				if e.DeltaBytes > 0 {
					ledgerGrants += e.DeltaBytes
				}
				if strings.Contains(strings.ToLower(e.EntryType), "transfer_in") || strings.Contains(strings.ToLower(e.EntryType), "renew_in") || strings.Contains(strings.ToLower(e.EntryType), "renewal_in") {
					hist.TransferInBytes += absInt64(e.DeltaBytes)
				}
				ledgerNetBalance += e.DeltaBytes
			case "transfers_out":
				hist.TransferOutBytes += absInt64(e.DeltaBytes)
				ledgerNetBalance += e.DeltaBytes
			case "allocations":
				amt := absInt64(e.DeltaBytes)
				if amt == 0 && e.MetadataJSON != "" {
					var meta struct {
						AssignedBytes int64 `json:"assignedBytes"`
					}
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.AssignedBytes > 0 {
						amt = meta.AssignedBytes
					}
				}
				hist.AllocationsBytes += amt
			case "reductions":
				amt := absInt64(e.DeltaBytes)
				if amt == 0 && e.MetadataJSON != "" {
					var meta struct {
						RefundedBytes int64 `json:"refundedBytes"`
					}
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.RefundedBytes > 0 {
						amt = meta.RefundedBytes
					}
				}
				hist.ReductionsBytes += amt
				if strings.Contains(strings.ToLower(e.EntryType), "revoke") {
					hist.RevokedBytes += absInt64(e.DeltaBytes)
					ledgerNetBalance += e.DeltaBytes
				}
			case "deletions":
				amt := absInt64(e.DeltaBytes)
				if amt == 0 && e.MetadataJSON != "" {
					var meta struct {
						RefundedBytes int64 `json:"refundedBytes"`
					}
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.RefundedBytes > 0 {
						amt = meta.RefundedBytes
					}
				}
				hist.DeletionsBytes += amt
			case "unmapped":
				if e.MetadataJSON != "" {
					var meta struct {
						UnmappedBytes int64 `json:"unmappedBytes"`
					}
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.UnmappedBytes > 0 {
						hist.UnmappedBytes += meta.UnmappedBytes
					}
				}
			case "consumption":
				if strings.EqualFold(e.EntryType, "usage_overage") && e.MetadataJSON != "" {
					var meta struct {
						OverageBytes int64 `json:"overageBytes"`
					}
					if json.Unmarshal([]byte(e.MetadataJSON), &meta) == nil && meta.OverageBytes > 0 {
						hist.OverageBytes += meta.OverageBytes
					}
				}
				amt := absInt64(e.DeltaBytes)
				hist.ConsumptionBytes += amt
				ledgerNetBalance -= amt
			case "refunds":
				amt := absInt64(e.DeltaBytes)
				hist.RefundsBytes += amt
				ledgerNetBalance += amt
			case "adjustments":
				hist.AdjustmentsBytes += e.DeltaBytes
				ledgerNetBalance += e.DeltaBytes
			}

			if includeHistory && len(recent) < historyLimit {
				recent = append(recent, QuotaLedgerHistoryEntry{
					Id:                 e.Id,
					EntryType:          e.EntryType,
					Category:           cat,
					DeltaBytes:         e.DeltaBytes,
					OwnerUserID:        e.OwnerUserID,
					QuotaID:            e.QuotaID,
					CreditLotID:        e.CreditLotID,
					RelatedCreditLotID: e.RelatedCreditLotID,
					AllocationID:       e.AllocationID,
					AccountID:          e.AccountID,
					OperationID:        e.OperationID,
					SourceEventID:      e.SourceEventID,
					MetadataJSON:       e.MetadataJSON,
					CreatedAt:          e.CreatedAt,
				})
			}
		}
		*/

		initialCredit := ledgerGrants
		if initialCredit == 0 && lotGranted > 0 {
			initialCredit = lotGranted
		}
		assignedCredit := hist.AllocationsBytes
		if assignedCredit == 0 && clientAssigned > 0 {
			assignedCredit = clientAssigned
		}
		totalReserved := lotReserved + allocReserved

		// Accounting identity:
		// TotalBalanceBytes == UnallocatedBalanceBytes + ClientRealRemainingBytes + ReservedBytes.
		// When ledger entries exist, ledgerNetBalance is the source of truth;
		// if a legacy/seeded quota only has lots & allocations without initial grant
		// ledger entries yet, fall back to the lot+allocation projection.
		totalBalance := ledgerNetBalance
		if hist.TotalEntries == 0 && (lotAvailable > 0 || clientRemaining > 0 || totalReserved > 0) {
			totalBalance = lotAvailable + clientRemaining + totalReserved
		}
		invariantDelta := totalBalance - (lotAvailable + clientRemaining + totalReserved)
		balanced := invariantDelta == 0

		remainingCap := 0
		if qt.MaxClients > 0 {
			remainingCap = qt.MaxClients - clientCount
			if remainingCap < 0 {
				remainingCap = 0
			}
		}
		row := QuotaDashboardRow{
			QuotaID:                      qt.Id,
			Name:                         qt.Name,
			State:                        qt.State,
			OwnerUserID:                  qt.OwnerUserID,
			OwnerUsername:                u.Username,
			OwnerIsReseller:              u.IsReseller,
			OwnerIsSuperAdmin:            u.IsSuperAdmin,
			CreatedBy:                    qt.CreatedBy,
			InitialCreditBytes:           initialCredit,
			AssignedCreditBytes:          assignedCredit,
			ConsumedBytes:                hist.ConsumptionBytes,
			OverageBytes:                 hist.OverageBytes,
			UnmappedBytes:                hist.UnmappedBytes,
			RefundedBytes:                hist.RefundsBytes,
			AdjustmentBytes:              hist.AdjustmentsBytes,
			TotalBalanceBytes:            totalBalance,
			UnallocatedBalanceBytes:      lotAvailable,
			ClientAssignedBytes:          clientAssigned,
			ClientRealRemainingBytes:     clientRemaining,
			ReservedBytes:                totalReserved,
			ClientCount:                  clientCount,
			MaxClients:                   qt.MaxClients,
			RemainingClientCapacity:      remainingCap,
			SpeedLimitUpBytesPerSecond:   qt.SpeedLimitUpBytesPerSecond,
			SpeedLimitDownBytesPerSecond: qt.SpeedLimitDownBytesPerSecond,
			DailyLimitBytes:              qt.DailyLimitBytes,
			MonthlyLimitBytes:            qt.MonthlyLimitBytes,
			YearlyLimitBytes:             qt.YearlyLimitBytes,
			AllowedGroupIDs:              allowedGroups,
			StartsAt:                     startsAt,
			ExpiresAt:                    expiresAt,
			AutoRenewEnabled:             autoRenewEnabled,
			AutoRenewCount:               autoRenewCount,
			AutoRenewLimit:               autoRenewLimit,
			AccountingBalanced:           balanced,
			InvariantDeltaBytes:          invariantDelta,
			History:                      hist,
			RecentEntries:                recent,
		}
		rows = append(rows, row)

		agg := ownerAgg[qt.OwnerUserID]
		if agg == nil {
			agg = &QuotaOwnerSummary{
				OwnerUserID:           qt.OwnerUserID,
				OwnerUsername:         u.Username,
				OwnerIsReseller:       u.IsReseller,
				OwnerIsSuperAdmin:     u.IsSuperAdmin,
				AllAccountingBalanced: true,
			}
			ownerAgg[qt.OwnerUserID] = agg
		}
		agg.QuotaCount++
		agg.InitialCreditBytes += row.InitialCreditBytes
		agg.AssignedCreditBytes += row.AssignedCreditBytes
		agg.ConsumedBytes += row.ConsumedBytes
		agg.OverageBytes += row.OverageBytes
		agg.UnmappedBytes += row.UnmappedBytes
		agg.RefundedBytes += row.RefundedBytes
		agg.AdjustmentBytes += row.AdjustmentBytes
		agg.TotalBalanceBytes += row.TotalBalanceBytes
		agg.UnallocatedBalanceBytes += row.UnallocatedBalanceBytes
		agg.ClientRealRemainingBytes += row.ClientRealRemainingBytes
		agg.ReservedBytes += row.ReservedBytes
		agg.ClientCount += row.ClientCount
		if !row.AccountingBalanced {
			agg.AllAccountingBalanced = false
		}
	}

	var owners []QuotaOwnerSummary
	if caller.IsSuperAdmin {
		owners = make([]QuotaOwnerSummary, 0, len(ownerAgg))
		for _, o := range ownerAgg {
			owners = append(owners, *o)
		}
		sort.Slice(owners, func(i, j int) bool {
			return owners[i].OwnerUserID < owners[j].OwnerUserID
		})
	}

	return &QuotaDashboardResponse{
		Quotas: rows,
		Owners: owners,
	}, nil
}

// ListQuotaLedgerEntries returns paginated immutable ledger entries for one quota,
// enforcing owner scoping for non-super-admin callers.
func ListQuotaLedgerEntries(db *gorm.DB, caller *model.User, quotaID int, category string, limit int, before int) (*QuotaLedgerListResponse, error) {
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	if caller == nil || caller.Id <= 0 {
		return nil, ErrQuotaDashboardAccessDenied
	}
	if quotaID <= 0 {
		return nil, errors.New("invalid quotaId")
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	var qt model.Quota
	if err := db.Where("id = ?", quotaID).First(&qt).Error; err != nil {
		return nil, err
	}
	if !caller.IsSuperAdmin && qt.OwnerUserID != caller.Id {
		return nil, ErrQuotaDashboardAccessDenied
	}

	catFilter := strings.ToLower(strings.TrimSpace(category))
	if catFilter == "" {
		catFilter = "all"
	}

	query := db.Model(&model.QuotaLedgerEntry{}).Where("quota_id = ?", quotaID)
	if before > 0 {
		query = query.Where("id < ?", before)
	}
	query = applyQuotaLedgerCategorySQLFilter(query, catFilter)

	var matched []model.QuotaLedgerEntry
	if err := query.Order("id DESC").Limit(limit + 1).Find(&matched).Error; err != nil {
		return nil, err
	}

	more := len(matched) > limit
	if more {
		matched = matched[:limit]
	}

	filtered := make([]QuotaLedgerHistoryEntry, 0, len(matched))
	for _, e := range matched {
		filtered = append(filtered, QuotaLedgerHistoryEntry{
			Id:                 e.Id,
			EntryType:          e.EntryType,
			Category:           ClassifyQuotaLedgerEntry(e.EntryType),
			DeltaBytes:         e.DeltaBytes,
			OwnerUserID:        e.OwnerUserID,
			QuotaID:            e.QuotaID,
			CreditLotID:        e.CreditLotID,
			RelatedCreditLotID: e.RelatedCreditLotID,
			AllocationID:       e.AllocationID,
			AccountID:          e.AccountID,
			OperationID:        e.OperationID,
			SourceEventID:      e.SourceEventID,
			MetadataJSON:       e.MetadataJSON,
			CreatedAt:          e.CreatedAt,
		})
	}

	nextBefore := 0
	if len(filtered) > 0 {
		nextBefore = filtered[len(filtered)-1].Id
	}

	return &QuotaLedgerListResponse{
		Rows:       filtered,
		More:       more,
		NextBefore: nextBefore,
	}, nil
}

func applyQuotaLedgerCategorySQLFilter(query *gorm.DB, catFilter string) *gorm.DB {
	if catFilter == "" || catFilter == "all" {
		return query
	}
	col := "LOWER(TRIM(entry_type))"
	isRefund := "(" + col + " LIKE '%refund%' OR " + col + " LIKE '%return%')"
	isAdjust := "(" + col + " LIKE '%adjust%' OR " + col + " LIKE '%reconcile%')"
	isDelete := "(" + col + " LIKE '%delete%' OR " + col + " LIKE '%remove%' OR " + col + " LIKE '%release%')"
	isReduce := "(" + col + " LIKE '%reduce%' OR " + col + " LIKE '%decrease%' OR " + col + " LIKE '%revoke%')"
	isAlloc := "(" + col + " LIKE '%alloc%' OR " + col + " LIKE '%assign%')"
	isConsume := "(" + col + " LIKE '%usage%' OR " + col + " LIKE '%debit%' OR " + col + " LIKE '%consume%' OR " + col + " LIKE '%traffic%')"
	isGrant := "(" + col + " LIKE '%transfer_in%' OR " + col + " LIKE '%renew_in%' OR " + col + " LIKE '%renewal_in%' OR " + col + " LIKE '%grant%' OR " + col + " LIKE '%lot%')"
	isTransferOut := "(" + col + " LIKE '%transfer_out%' OR " + col + " LIKE '%renew_out%' OR " + col + " LIKE '%renewal_out%')"

	switch catFilter {
	case "refunds":
		return query.Where(isRefund)
	case "adjustments":
		return query.Where("NOT " + isRefund + " AND " + isAdjust)
	case "deletions":
		return query.Where("NOT " + isRefund + " AND NOT " + isAdjust + " AND " + isDelete)
	case "reductions":
		return query.Where("NOT " + isRefund + " AND NOT " + isAdjust + " AND NOT " + isDelete + " AND " + isReduce)
	case "allocations":
		return query.Where("NOT " + isRefund + " AND NOT " + isAdjust + " AND NOT " + isDelete + " AND NOT " + isReduce + " AND " + isAlloc)
	case "consumption":
		return query.Where("NOT " + isRefund + " AND NOT " + isAdjust + " AND NOT " + isDelete + " AND NOT " + isReduce + " AND NOT " + isAlloc + " AND " + isConsume)
	case "grants":
		return query.Where("NOT " + isRefund + " AND NOT " + isAdjust + " AND NOT " + isDelete + " AND NOT " + isReduce + " AND NOT " + isAlloc + " AND NOT " + isConsume + " AND " + isGrant)
	case "transfers_out":
		return query.Where("NOT " + isRefund + " AND NOT " + isAdjust + " AND NOT " + isDelete + " AND NOT " + isReduce + " AND NOT " + isAlloc + " AND NOT " + isConsume + " AND NOT " + isGrant + " AND " + isTransferOut)
	case "other":
		return query.Where("NOT " + isRefund + " AND NOT " + isAdjust + " AND NOT " + isDelete + " AND NOT " + isReduce + " AND NOT " + isAlloc + " AND NOT " + isConsume + " AND NOT " + isGrant + " AND NOT " + isTransferOut)
	default:
		return query.Where("1 = 0")
	}
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// QuotaDetailsResponse holds the full drilldown for a single quota: summary,
// connected client allocations, credit lots/reservations, operations, and ledger.
type QuotaDetailsResponse struct {
	Quota       QuotaDashboardRow         `json:"quota"`
	Allocations []model.QuotaAllocation   `json:"allocations"`
	Lots        []model.QuotaCreditLot    `json:"lots"`
	Operations  []model.QuotaOperation    `json:"operations"`
	Ledger      []QuotaLedgerHistoryEntry `json:"ledger"`
}

// GetQuotaDetails returns full details for one quota, enforcing owner scoping.
func GetQuotaDetails(db *gorm.DB, caller *model.User, quotaID int) (*QuotaDetailsResponse, error) {
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	if caller == nil || caller.Id <= 0 {
		return nil, ErrQuotaDashboardAccessDenied
	}
	if quotaID <= 0 {
		return nil, errors.New("invalid quotaId")
	}
	var qt model.Quota
	if err := db.Where("id = ?", quotaID).First(&qt).Error; err != nil {
		return nil, err
	}
	if !caller.IsSuperAdmin && qt.OwnerUserID != caller.Id {
		return nil, ErrQuotaDashboardAccessDenied
	}

	dash, err := GetQuotaDashboard(db, caller, qt.OwnerUserID, true, 50)
	if err != nil {
		return nil, err
	}
	var summary QuotaDashboardRow
	found := false
	for _, r := range dash.Quotas {
		if r.QuotaID == quotaID {
			summary = r
			found = true
			break
		}
	}
	if !found {
		return nil, gorm.ErrRecordNotFound
	}

	var allocs []model.QuotaAllocation
	if db.Migrator().HasTable(&model.QuotaAllocation{}) {
		if err := db.Where("quota_id = ?", quotaID).Order("id DESC").Limit(200).Find(&allocs).Error; err != nil {
			return nil, fmt.Errorf("load quota allocations: %w", err)
		}
	}
	var lots []model.QuotaCreditLot
	if db.Migrator().HasTable(&model.QuotaCreditLot{}) {
		if err := db.Where("quota_id = ?", quotaID).Order("id DESC").Limit(100).Find(&lots).Error; err != nil {
			return nil, fmt.Errorf("load quota credit lots: %w", err)
		}
	}
	var ops []model.QuotaOperation
	if db.Migrator().HasTable(&model.QuotaOperation{}) && db.Migrator().HasTable(&model.QuotaLedgerEntry{}) {
		if err := db.Where("id IN (?)",
			db.Model(&model.QuotaLedgerEntry{}).
				Distinct("operation_id").
				Where("quota_id = ? AND operation_id > 0", quotaID),
		).Order("id DESC").Limit(100).Find(&ops).Error; err != nil {
			return nil, fmt.Errorf("load quota operations: %w", err)
		}
	}
	ledgerResp, err := ListQuotaLedgerEntries(db, caller, quotaID, "all", 50, 0)
	if err != nil {
		return nil, fmt.Errorf("load quota ledger: %w", err)
	}
	var ledger []QuotaLedgerHistoryEntry
	if ledgerResp != nil {
		ledger = ledgerResp.Rows
	}

	return &QuotaDetailsResponse{
		Quota:       summary,
		Allocations: allocs,
		Lots:        lots,
		Operations:  ops,
		Ledger:      ledger,
	}, nil
}
