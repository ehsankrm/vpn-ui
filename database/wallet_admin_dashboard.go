package database

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func tierBadgeRank(badgeKey, name string) int {
	b := strings.ToLower(strings.TrimSpace(badgeKey))
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case b == "diamond" || strings.Contains(n, "diamond") || strings.Contains(n, "الماس"):
		return 1
	case b == "gold" || strings.Contains(n, "gold") || strings.Contains(n, "طلا"):
		return 2
	case b == "silver" || strings.Contains(n, "silver") || strings.Contains(n, "نقره"):
		return 3
	case b == "bronze" || strings.Contains(n, "bronze") || strings.Contains(n, "برنز"):
		return 4
	case b == "eco_plus" || strings.Contains(n, "eco+") || strings.Contains(n, "eco plus") || strings.Contains(n, "اکو+") || strings.Contains(n, "اکو پلاس"):
		return 6
	case b == "eco" || strings.Contains(n, "eco") || strings.Contains(n, "اکو"):
		return 5
	default:
		return 7
	}
}

// SortGroupTiersCanonical orders plans consistently everywhere in the panel:
// Diamond -> Gold -> Silver -> Bronze -> Eco -> ECO+ -> custom.
func SortGroupTiersCanonical(tiers []model.GroupTier) {
	sort.SliceStable(tiers, func(i, j int) bool {
		ri := tierBadgeRank(tiers[i].BadgeKey, tiers[i].Name)
		rj := tierBadgeRank(tiers[j].BadgeKey, tiers[j].Name)
		if ri != rj {
			return ri < rj
		}
		if tiers[i].PricePerGiB != tiers[j].PricePerGiB {
			return tiers[i].PricePerGiB > tiers[j].PricePerGiB
		}
		return tiers[i].ID < tiers[j].ID
	})
}

// CreateGroupTier creates a new pricing tier.
func CreateGroupTier(db *gorm.DB, t *model.GroupTier) error {
	if t == nil || strings.TrimSpace(t.Name) == "" || t.PricePerGiB < 0 || t.MaxDownloadKbps < 0 || t.MaxUploadKbps < 0 || t.MaxClients < 0 {
		return ErrWalletInvalidInput
	}
	t.Name = strings.TrimSpace(t.Name)
	if t.BadgeKey == "" {
		t.BadgeKey = "custom"
	}
	if t.ColorHex == "" {
		t.ColorHex = "#3ad3ba"
	}
	if t.Currency == "" {
		t.Currency = "IRT"
	}
	return db.Create(t).Error
}

// UpdateGroupTier updates an existing tier. Price edits affect only NEW holds/accounts;
// existing accounts retain their immutable WalletAccountHold snapshot.
func UpdateGroupTier(db *gorm.DB, id int, patch map[string]any) (*model.GroupTier, error) {
	if id <= 0 {
		return nil, ErrWalletInvalidInput
	}
	var t model.GroupTier
	if err := db.First(&t, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrWalletTierNotFound
		}
		return nil, err
	}
	if err := db.Model(&t).Updates(patch).Error; err != nil {
		return nil, err
	}
	if err := db.First(&t, id).Error; err != nil {
		return nil, err
	}
	return &t, nil
}

// DeleteGroupTier removes a tier and unassigns any linked groups back to legacy quota path.
func DeleteGroupTier(db *gorm.DB, id int) error {
	if id <= 0 {
		return ErrWalletInvalidInput
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.ClientGroup{}).Where("tier_id = ?", id).Update("tier_id", nil).Error; err != nil {
			return err
		}
		res := tx.Delete(&model.GroupTier{}, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrWalletTierNotFound
		}
		return nil
	})
}

// AssignGroupToTier links a ClientGroup to a GroupTier (N:1). Passing nil unassigns it.
func AssignGroupToTier(db *gorm.DB, groupID int, tierID *int) error {
	if groupID <= 0 {
		return ErrWalletInvalidInput
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if tierID != nil && *tierID > 0 {
			var t model.GroupTier
			if err := tx.First(&t, *tierID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrWalletTierNotFound
				}
				return err
			}
		}
		res := tx.Model(&model.ClientGroup{}).Where("id = ?", groupID).Update("tier_id", tierID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
}

// UpdateOwnerWalletLimits updates max_clients, daily_spend_cap, and monthly_spend_cap for an owner.
func UpdateOwnerWalletLimits(db *gorm.DB, ownerUserID, maxClients int, dailyCap, monthlyCap int64) (*model.OwnerWallet, error) {
	if ownerUserID <= 0 || maxClients < 0 || dailyCap < 0 || monthlyCap < 0 {
		return nil, ErrWalletInvalidInput
	}
	var w *model.OwnerWallet
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		w, err = GetOrCreateOwnerWalletTx(tx, ownerUserID)
		if err != nil {
			return err
		}
		w.MaxClients = maxClients
		w.DailySpendCap = dailyCap
		w.MonthlySpendCap = monthlyCap
		return tx.Save(w).Error
	})
	if err != nil {
		return nil, err
	}
	return w, nil
}

// CreateTopupRequest lets a reseller/admin submit a wallet charge request.
func CreateTopupRequest(db *gorm.DB, ownerUserID int, amount int64, durationDays int, trackingCode, note string) (*model.WalletTopupRequest, error) {
	if ownerUserID <= 0 || amount <= 0 || durationDays < 0 {
		return nil, ErrWalletInvalidInput
	}
	req := &model.WalletTopupRequest{
		OwnerUserID:  ownerUserID,
		Amount:       amount,
		DurationDays: durationDays,
		TrackingCode: strings.TrimSpace(trackingCode),
		Note:         strings.TrimSpace(note),
		State:        model.WalletTopupStatePending,
	}
	if err := db.Create(req).Error; err != nil {
		return nil, err
	}
	return req, nil
}

// ApproveTopupRequest lets Super Admin approve a request as either "active" or "queued" with 1 click.
func ApproveTopupRequest(db *gorm.DB, reqID, reviewerID int, mode string, now time.Time) (*model.WalletTopupRequest, *model.WalletCreditBatch, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != model.WalletBatchStateActive && mode != model.WalletBatchStateQueued {
		mode = model.WalletBatchStateActive
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var req model.WalletTopupRequest
	if err := db.First(&req, reqID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, ErrWalletTopupReqNotFound
		}
		return nil, nil, err
	}
	if req.State != model.WalletTopupStatePending {
		return nil, nil, ErrWalletTopupReqReviewed
	}
	idemKey := fmt.Sprintf("topup_req_approve:%d", req.ID)
	batch, _, err := TopupWalletBatch(db, TopupWalletBatchInput{
		OwnerUserID:    req.OwnerUserID,
		Amount:         req.Amount,
		DurationDays:   req.DurationDays,
		Mode:           mode,
		Note:           fmt.Sprintf("approved request #%d (%s)", req.ID, req.TrackingCode),
		ActorUserID:    reviewerID,
		IdempotencyKey: idemKey,
		Now:            now,
	})
	if err != nil {
		return nil, nil, err
	}
	req.State = model.WalletTopupStateApproved
	req.ApprovedMode = mode
	req.BatchID = batch.ID
	req.ReviewedBy = reviewerID
	req.ReviewedAt = &now
	if err := db.Save(&req).Error; err != nil {
		return nil, nil, err
	}
	return &req, batch, nil
}

// ApproveTopupRequestByParent lets a parent reseller approve a direct sub-reseller's
// pending top-up request by transferring funds atomically from the parent's own wallet.
// Guarantees zero money printing, currency safety, and childExpiry <= parentExpiry.
func ApproveTopupRequestByParent(db *gorm.DB, reqID, parentUserID int, mode string, now time.Time) (*model.WalletTopupRequest, *model.WalletCreditBatch, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != model.WalletBatchStateActive && mode != model.WalletBatchStateQueued {
		mode = model.WalletBatchStateActive
	}
	if parentUserID <= 0 || reqID <= 0 {
		return nil, nil, ErrWalletInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var req model.WalletTopupRequest
	var batch model.WalletCreditBatch

	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&req, reqID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWalletTopupReqNotFound
			}
			return err
		}
		child, err := GetOrCreateOwnerWalletTx(tx, req.OwnerUserID)
		if err != nil {
			return err
		}
		if req.OwnerUserID == parentUserID || child.ParentUserID != parentUserID {
			return ErrSubResellerAccessDenied
		}
		if req.State != model.WalletTopupStatePending {
			return ErrWalletTopupReqReviewed
		}
		if _, err := ExpireAndAutoActivateBatchesTx(tx, parentUserID, now); err != nil {
			return err
		}
		parent, err := GetOrCreateOwnerWalletTx(tx, parentUserID)
		if err != nil {
			return err
		}
		if parent.AvailableBalance < req.Amount {
			return ErrInsufficientWalletFunds
		}
		parentCur := strings.ToUpper(strings.TrimSpace(parent.Currency))
		childCur := strings.ToUpper(strings.TrimSpace(child.Currency))
		if parentCur != "" && childCur != parentCur {
			if child.AvailableBalance > 0 || child.HeldBalance > 0 {
				return fmt.Errorf("this reseller already has credit in %s; remove previous credit before transferring %s", childCur, parentCur)
			}
			child.Currency = parentCur
		}

		// Compute child expiry and enforce childExpiry <= parent earliest active expiry when parent is bounded.
		var parentExp *time.Time
		var earliest model.WalletCreditBatch
		if err := tx.Where("owner_user_id = ? AND state = ? AND expires_at IS NOT NULL", parentUserID, model.WalletBatchStateActive).
			Order("expires_at ASC").First(&earliest).Error; err == nil {
			parentExp = earliest.ExpiresAt
		}
		durationDays := req.DurationDays
		var childExp *time.Time
		if durationDays > 0 {
			exp := now.Add(time.Duration(durationDays) * 24 * time.Hour)
			childExp = &exp
		}
		if parentExp != nil {
			if childExp == nil {
				exp := *parentExp
				childExp = &exp
				daysLeft := int(exp.Sub(now).Hours() / 24)
				if exp.Sub(now)%(24*time.Hour) > 0 {
					daysLeft++
				}
				if daysLeft < 1 {
					daysLeft = 1
				}
				durationDays = daysLeft
			} else if childExp.After(*parentExp) {
				return ErrSubResellerExpiryEscalate
			}
		}

		if _, err := consumeBatchesFIFOTx(tx, parentUserID, req.Amount, now); err != nil {
			return err
		}
		parent.AvailableBalance -= req.Amount
		if err := tx.Save(parent).Error; err != nil {
			return err
		}

		var activatedAt *time.Time
		var expiresAt *time.Time
		inEvent := model.WalletLedgerTransferIn
		if mode == model.WalletBatchStateActive {
			t := now
			activatedAt = &t
			expiresAt = childExp
			child.AvailableBalance += req.Amount
		} else {
			inEvent = model.WalletLedgerBatchQueued
		}
		batch = model.WalletCreditBatch{
			OwnerUserID:     req.OwnerUserID,
			Amount:          req.Amount,
			RemainingAmount: req.Amount,
			DurationDays:    durationDays,
			State:           mode,
			ActivatedAt:     activatedAt,
			ExpiresAt:       expiresAt,
			Note:            fmt.Sprintf("approved request #%d (%s) from parent #%d", req.ID, req.TrackingCode, parentUserID),
			CreatedBy:       parentUserID,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := tx.Create(&batch).Error; err != nil {
			return err
		}
		if err := tx.Save(child).Error; err != nil {
			return err
		}

		idemBase := fmt.Sprintf("topup_req_approve:%d", req.ID)
		note := fmt.Sprintf("approved request #%d (%s)", req.ID, req.TrackingCode)
		if err := tx.Create(&model.WalletLedger{
			IdempotencyKey: idemBase + ":out",
			OwnerUserID:    parentUserID,
			EventType:      model.WalletLedgerTransferOut,
			Amount:         -req.Amount,
			BalanceAfter:   parent.AvailableBalance,
			BatchID:        batch.ID,
			ActorUserID:    parentUserID,
			Note:           note,
			CreatedAt:      now,
		}).Error; err != nil {
			return err
		}
		if err := tx.Create(&model.WalletLedger{
			IdempotencyKey: idemBase + ":in",
			OwnerUserID:    req.OwnerUserID,
			EventType:      inEvent,
			Amount:         req.Amount,
			BalanceAfter:   child.AvailableBalance,
			BatchID:        batch.ID,
			ActorUserID:    parentUserID,
			Note:           note,
			CreatedAt:      now,
		}).Error; err != nil {
			return err
		}

		req.State = model.WalletTopupStateApproved
		req.ApprovedMode = mode
		req.BatchID = batch.ID
		req.ReviewedBy = parentUserID
		req.ReviewedAt = &now
		return tx.Save(&req).Error
	})
	if err != nil {
		return nil, nil, err
	}
	return &req, &batch, nil
}

// RejectTopupRequest marks a pending top-up request as rejected.
func RejectTopupRequest(db *gorm.DB, reqID, reviewerID int, note string, now time.Time) (*model.WalletTopupRequest, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var req model.WalletTopupRequest
	if err := db.First(&req, reqID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrWalletTopupReqNotFound
		}
		return nil, err
	}
	if req.State != model.WalletTopupStatePending {
		return nil, ErrWalletTopupReqReviewed
	}
	req.State = model.WalletTopupStateRejected
	req.ReviewedBy = reviewerID
	req.ReviewedAt = &now
	if strings.TrimSpace(note) != "" {
		req.Note = strings.TrimSpace(note)
	}
	if err := db.Save(&req).Error; err != nil {
		return nil, err
	}
	return &req, nil
}

// WalletTierSummary describes one tier card/bar on the v1.1.6 dashboard.
type WalletTierSummary struct {
	model.GroupTier
	Groups              []model.ClientGroup `json:"groups"`
	UpstreamGroupIDs    []int               `json:"upstreamGroupIds"`
	ActiveClients       int                 `json:"activeClients"`
	MaxPurchasableGiB   int64               `json:"maxPurchasableGib"`
	ConsumedBytesTotal  int64               `json:"consumedBytesTotal"`
	ConsumedSharePct    float64             `json:"consumedSharePct"`
	UpstreamPricePerGiB int64               `json:"upstreamPricePerGib"`
	SellingPricePerGiB  int64               `json:"sellingPricePerGib"`
	HasSellingOverride  bool                `json:"hasSellingOverride"`
}

// WalletDashboardDTO is the full payload for the professional v1.1.6 wallet dashboard.
type WalletDashboardDTO struct {
	OwnerUserID        int                      `json:"ownerUserId"`
	Wallet             model.OwnerWallet        `json:"wallet"`
	ActiveClientsCount int                      `json:"activeClientsCount"`
	ActiveExpiresAt    *time.Time               `json:"activeExpiresAt,omitempty"`
	EstimatedDaysLeft  int                      `json:"estimatedDaysLeft"`
	QueuedAmountTotal  int64                    `json:"queuedAmountTotal"`
	QueuedBatchCount   int                      `json:"queuedBatchCount"`
	ActiveBatches      []model.WalletCreditBatch `json:"activeBatches"`
	QueuedBatches      []model.WalletCreditBatch `json:"queuedBatches"`
	Tiers              []WalletTierSummary      `json:"tiers"`
	PendingRequests    []model.WalletTopupRequest `json:"pendingRequests,omitempty"`
}

// ResolveWalletAllowedGroupIDs returns the explicit allowed group IDs for a non-owner
// wallet account. It prefers owner_wallets.allowed_group_ids_json and falls back to
// representative_group_accesses / admin_group_accesses so accounts created or updated
// outside the wallet API always see their assigned groups.
func ResolveWalletAllowedGroupIDs(tx *gorm.DB, ownerUserID int, walletAllowedJSON string) []int {
	ids := parseGroupIDsJSON(walletAllowedJSON)
	if len(ids) > 0 || tx == nil || ownerUserID <= 0 {
		return ids
	}
	var out []int
	if tx.Migrator().HasTable(&model.RepresentativeGroupAccess{}) {
		_ = tx.Model(&model.RepresentativeGroupAccess{}).
			Where("user_id = ?", ownerUserID).
			Order("group_id ASC").
			Pluck("group_id", &out).Error
	}
	if len(out) == 0 && tx.Migrator().HasTable(&model.AdminGroupAccess{}) {
		_ = tx.Model(&model.AdminGroupAccess{}).
			Where("user_id = ?", ownerUserID).
			Order("group_id ASC").
			Pluck("group_id", &out).Error
	}
	return out
}

// GetWalletDashboard computes the live dashboard snapshot for a given owner.
func GetWalletDashboard(db *gorm.DB, ownerUserID int, now time.Time) (*WalletDashboardDTO, error) {
	if ownerUserID <= 0 {
		return nil, ErrWalletInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var dto WalletDashboardDTO
	dto.OwnerUserID = ownerUserID

	err := db.Transaction(func(tx *gorm.DB) error {
		if _, err := ExpireAndAutoActivateBatchesTx(tx, ownerUserID, now); err != nil {
			return err
		}
		w, err := GetOrCreateOwnerWalletTx(tx, ownerUserID)
		if err != nil {
			return err
		}
		dto.Wallet = *w

		var activeCnt int64
		if err := tx.Model(&model.WalletAccountHold{}).
			Where("owner_user_id = ? AND state = ?", ownerUserID, model.WalletHoldStateActive).
			Count(&activeCnt).Error; err != nil {
			return err
		}
		dto.ActiveClientsCount = int(activeCnt)

		if err := tx.Where("owner_user_id = ? AND state = ?", ownerUserID, model.WalletBatchStateActive).
			Order("CASE WHEN expires_at IS NULL THEN 1 ELSE 0 END ASC, expires_at ASC, id ASC").
			Find(&dto.ActiveBatches).Error; err != nil {
			return err
		}
		for _, b := range dto.ActiveBatches {
			if b.ExpiresAt != nil {
				exp := *b.ExpiresAt
				dto.ActiveExpiresAt = &exp
				break
			}
		}

		if err := tx.Where("owner_user_id = ? AND state = ?", ownerUserID, model.WalletBatchStateQueued).
			Order("priority ASC, id ASC").
			Find(&dto.QueuedBatches).Error; err != nil {
			return err
		}
		dto.QueuedBatchCount = len(dto.QueuedBatches)
		for _, b := range dto.QueuedBatches {
			dto.QueuedAmountTotal += b.Amount
		}

		// Estimate days left based on last 7 days of wallet_settle spend.
		sevenDaysAgo := now.Add(-7 * 24 * time.Hour)
		var spent7d int64
		if err := tx.Model(&model.WalletLedger{}).
			Where("owner_user_id = ? AND event_type = ? AND created_at >= ?", ownerUserID, model.WalletLedgerSettle, sevenDaysAgo).
			Select("COALESCE(SUM(ABS(amount)), 0)").Scan(&spent7d).Error; err != nil {
			return err
		}
		if spent7d > 0 {
			dailyAvg := spent7d / 7
			if dailyAvg > 0 {
				dto.EstimatedDaysLeft = int(w.AvailableBalance / dailyAvg)
			}
		}

		// Tiers + linked groups (N:1) + active clients + usage breakdown.
		var tiers []model.GroupTier
		if err := tx.Order("sort_order ASC, id ASC").Find(&tiers).Error; err != nil {
			return err
		}
		SortGroupTiersCanonical(tiers)
		// Determine whether this dashboard belongs to a Panel Owner (super admin)
		// or a scoped Admin / Reseller / Sub-Reseller.
		isPanelOwner := false
		if tx.Migrator().HasTable(&model.User{}) {
			var u model.User
			if err := tx.Select("id, is_reseller, is_panel_owner").Where("id = ?", ownerUserID).First(&u).Error; err == nil {
				isPanelOwner = !u.IsReseller && u.IsPanelOwner
			}
		}
		allowedGroupSet := map[int]bool{}
		if !isPanelOwner {
			for _, gid := range ResolveWalletAllowedGroupIDs(tx, ownerUserID, w.AllowedGroupIDsJSON) {
				if gid > 0 {
					allowedGroupSet[gid] = true
				}
			}
		}

		// Load reseller tier prices & optional per-reseller group mappings first so
		// Purchasing Power by Tier shows each owner's own assigned groups.
		ownerOverrides := map[int]int64{}
		if tx.Migrator().HasTable(&model.OwnerTierPrice{}) {
			var ovs []model.OwnerTierPrice
			if err := tx.Where("owner_user_id = ?", ownerUserID).Find(&ovs).Error; err == nil {
				for _, ov := range ovs {
					ownerOverrides[ov.TierID] = ov.PricePerGiB
				}
			}
		}
		parentSelling := map[int]int64{}
		ownSelling := map[int]int64{}
		parentGroupTiers := map[int][]int{}
		ownGroupTiers := map[int][]int{}
		if tx.Migrator().HasTable(&model.ResellerTierPrice{}) {
			if w.ParentUserID > 0 {
				var pRows []model.ResellerTierPrice
				if err := tx.Where("reseller_user_id = ?", w.ParentUserID).Find(&pRows).Error; err == nil {
					for _, pr := range pRows {
						parentSelling[pr.TierID] = pr.PricePerGiB
						for _, gid := range parseGroupIDsJSON(pr.GroupIDsJSON) {
							if gid > 0 {
								parentGroupTiers[gid] = append(parentGroupTiers[gid], pr.TierID)
							}
						}
					}
				}
			}
			var sRows []model.ResellerTierPrice
			if err := tx.Where("reseller_user_id = ?", ownerUserID).Find(&sRows).Error; err == nil {
				for _, sr := range sRows {
					ownSelling[sr.TierID] = sr.PricePerGiB
					for _, gid := range parseGroupIDsJSON(sr.GroupIDsJSON) {
						if gid > 0 {
							ownGroupTiers[gid] = append(ownGroupTiers[gid], sr.TierID)
						}
					}
				}
			}
		}

		var groups []model.ClientGroup
		if err := tx.Find(&groups).Error; err != nil {
			return err
		}
		groupsByTier := map[int][]model.ClientGroup{}
		seenTierGroup := map[int]map[int]bool{}
		addTierGroup := func(tid int, g model.ClientGroup) {
			if seenTierGroup[tid] == nil {
				seenTierGroup[tid] = map[int]bool{}
			}
			if !seenTierGroup[tid][g.ID] {
				seenTierGroup[tid][g.ID] = true
				groupsByTier[tid] = append(groupsByTier[tid], g)
			}
		}
		upstreamGroupIDsByTier := map[int][]int{}
		seenUpstreamTierGroup := map[int]map[int]bool{}
		addUpstreamTierGroup := func(tid int, gid int) {
			if seenUpstreamTierGroup[tid] == nil {
				seenUpstreamTierGroup[tid] = map[int]bool{}
			}
			if !seenUpstreamTierGroup[tid][gid] {
				seenUpstreamTierGroup[tid][gid] = true
				upstreamGroupIDsByTier[tid] = append(upstreamGroupIDsByTier[tid], gid)
			}
		}
		for _, g := range groups {
			if isPanelOwner {
				if g.TierID != nil {
					addTierGroup(*g.TierID, g)
					addUpstreamTierGroup(*g.TierID, g.ID)
				}
				continue
			}
			if !allowedGroupSet[g.ID] {
				continue
			}
			// Upstream mapping ignores the reseller's own overrides so Create Tier can inherit the parent manager's assignment.
			if tids := parentGroupTiers[g.ID]; len(tids) > 0 {
				for _, tid := range tids {
					addUpstreamTierGroup(tid, g.ID)
				}
			} else if g.TierID != nil {
				addUpstreamTierGroup(*g.TierID, g.ID)
			}
			if tids := ownGroupTiers[g.ID]; len(tids) > 0 {
				for _, tid := range tids {
					addTierGroup(tid, g)
				}
			} else if tids := parentGroupTiers[g.ID]; len(tids) > 0 {
				for _, tid := range tids {
					addTierGroup(tid, g)
				}
			} else if g.TierID != nil {
				addTierGroup(*g.TierID, g)
			}
		}

		var holds []model.WalletAccountHold
		if err := tx.Where("state = ?", model.WalletHoldStateActive).Find(&holds).Error; err != nil {
			return err
		}
		clientsByTier := map[int]int{}
		for _, h := range holds {
			m := map[string]int64{}
			if json.Unmarshal([]byte(h.TierPricesJSON), &m) == nil {
				for k := range m {
					if tid, err := strconv.Atoi(k); err == nil {
						clientsByTier[tid]++
					}
				}
			}
		}

		type tierUsageRow struct {
			TierID int
			Bytes  int64
		}
		var usageRows []tierUsageRow
		if err := tx.Model(&model.WalletLedger{}).
			Where("owner_user_id = ? AND event_type = ?", ownerUserID, model.WalletLedgerSettle).
			Select("tier_id, COALESCE(SUM(bytes_delta), 0) AS bytes").
			Group("tier_id").Scan(&usageRows).Error; err != nil {
			return err
		}
		usageByTier := map[int]int64{}
		var totalBytes int64
		for _, r := range usageRows {
			usageByTier[r.TierID] = r.Bytes
			totalBytes += r.Bytes
		}

		dto.Tiers = make([]WalletTierSummary, 0, len(tiers))
		for _, t := range tiers {
			upstreamPrice := t.PricePerGiB
			if ov, ok := ownerOverrides[t.ID]; ok && ov >= 0 {
				upstreamPrice = ov
			} else if ps, ok := parentSelling[t.ID]; ok && ps >= 0 {
				upstreamPrice = ps
			}
			sellingPrice := upstreamPrice
			hasSell := false
			if sp, ok := ownSelling[t.ID]; ok && sp >= 0 {
				sellingPrice = sp
				hasSell = true
			}
			t.PricePerGiB = upstreamPrice
			var maxGiB int64
			if upstreamPrice > 0 && w.AvailableBalance > 0 {
				maxGiB = w.AvailableBalance / upstreamPrice
			}
			used := usageByTier[t.ID]
			var share float64
			if totalBytes > 0 {
				share = float64(used*1000/totalBytes) / 10.0
			}
			upstreamGroupIDs := upstreamGroupIDsByTier[t.ID]
			if upstreamGroupIDs == nil {
				upstreamGroupIDs = []int{}
			} else {
				sort.Ints(upstreamGroupIDs)
			}
			dto.Tiers = append(dto.Tiers, WalletTierSummary{
				GroupTier:           t,
				Groups:              groupsByTier[t.ID],
				UpstreamGroupIDs:    upstreamGroupIDs,
				ActiveClients:       clientsByTier[t.ID],
				MaxPurchasableGiB:   maxGiB,
				ConsumedBytesTotal:  used,
				ConsumedSharePct:    share,
				UpstreamPricePerGiB: upstreamPrice,
				SellingPricePerGiB:  sellingPrice,
				HasSellingOverride:  hasSell,
			})
		}

		if err := tx.Where("owner_user_id = ? AND state = ?", ownerUserID, model.WalletTopupStatePending).
			Order("id DESC").Find(&dto.PendingRequests).Error; err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	return &dto, nil
}

// WalletLedgerFilter configures ledger queries.
type WalletLedgerFilter struct {
	OwnerUserID int
	EventType   string
	From        *time.Time
	To          *time.Time
	Page        int
	PageSize    int
}

// QueryWalletLedger returns paginated append-only ledger rows scoped to ownerUserID.
func QueryWalletLedger(db *gorm.DB, f WalletLedgerFilter) ([]model.WalletLedger, int64, error) {
	if f.OwnerUserID <= 0 {
		return nil, 0, ErrWalletInvalidInput
	}
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize < 1 || f.PageSize > 200 {
		f.PageSize = 25
	}
	q := db.Model(&model.WalletLedger{}).Where("owner_user_id = ?", f.OwnerUserID)
	if et := strings.TrimSpace(f.EventType); et != "" && et != "all" {
		q = q.Where("event_type = ?", et)
	}
	if f.From != nil {
		q = q.Where("created_at >= ?", *f.From)
	}
	if f.To != nil {
		q = q.Where("created_at <= ?", *f.To)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []model.WalletLedger
	if err := q.Order("id DESC").Offset((f.Page - 1) * f.PageSize).Limit(f.PageSize).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// ExportWalletLedgerCSV renders ledger rows as Excel-compatible UTF-8 BOM CSV.
func ExportWalletLedgerCSV(rows []model.WalletLedger) ([]byte, error) {
	var buf bytes.Buffer
	// UTF-8 BOM for Excel compatibility (especially Persian/Arabic text).
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(&buf)
	header := []string{"id", "created_at", "event_type", "amount", "balance_after", "held_after", "account_id", "group_id", "tier_id", "batch_id", "bytes_delta", "hold_price_per_gib", "tier_price_per_gib", "remainder", "idempotency_key", "note"}
	if err := w.Write(header); err != nil {
		return nil, err
	}
	for _, r := range rows {
		rec := []string{
			strconv.FormatInt(r.ID, 10),
			r.CreatedAt.UTC().Format(time.RFC3339),
			r.EventType,
			strconv.FormatInt(r.Amount, 10),
			strconv.FormatInt(r.BalanceAfter, 10),
			strconv.FormatInt(r.HeldAfter, 10),
			strconv.Itoa(r.AccountID),
			strconv.Itoa(r.GroupID),
			strconv.Itoa(r.TierID),
			strconv.Itoa(r.BatchID),
			strconv.FormatInt(r.BytesDelta, 10),
			strconv.FormatInt(r.HoldPriceGiB, 10),
			strconv.FormatInt(r.TierPriceGiB, 10),
			strconv.FormatInt(r.Remainder, 10),
			r.IdempotencyKey,
			r.Note,
		}
		if err := w.Write(rec); err != nil {
			return nil, err
		}
	}
	w.Flush()
	return buf.Bytes(), w.Error()
}
