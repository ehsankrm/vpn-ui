package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrWalletInvalidInput       = errors.New("invalid wallet input")
	ErrWalletTierNotFound       = errors.New("group tier not found")
	ErrWalletTierDisabled       = errors.New("group tier is disabled")
	ErrInsufficientWalletFunds  = errors.New("insufficient wallet available balance")
	ErrWalletGroupAccessDenied  = errors.New("group is not assigned to any plan/tier for this account")
	ErrWalletBatchNotFound      = errors.New("wallet credit batch not found")
	ErrWalletBatchInvalidState  = errors.New("wallet credit batch state does not allow this operation")
	ErrWalletMaxClientsReached  = errors.New("owner max clients limit reached")
	ErrTierMaxClientsReached    = errors.New("tier max clients limit reached")
	ErrWalletDailySpendCapHit   = errors.New("daily spend cap exceeded")
	ErrWalletMonthlySpendCapHit = errors.New("monthly spend cap exceeded")
	ErrWalletHoldNotFound       = errors.New("wallet account hold not found")
	ErrWalletHoldReleased       = errors.New("wallet account hold already released")
	ErrWalletNoActiveBatch      = errors.New("no active or queued wallet credit batch available")
	ErrWalletTopupReqNotFound   = errors.New("wallet topup request not found")
	ErrWalletTopupReqReviewed   = errors.New("wallet topup request already reviewed")
	ErrWalletDuplicateIdemKey   = errors.New("duplicate idempotency key")
)

// calcProRatedBig computes exact integer division with remainder carry for 1 GiB = 1073741824 B.
// Uses math/big to guarantee zero overflow and zero rounding error across arbitrary splits.
func calcProRatedBig(bytes, pricePerGiB, prevRemainder int64) (amount int64, newRemainder int64) {
	if bytes <= 0 || pricePerGiB <= 0 {
		return 0, prevRemainder
	}
	b := big.NewInt(bytes)
	p := big.NewInt(pricePerGiB)
	r := big.NewInt(prevRemainder)
	num := new(big.Int).Mul(b, p)
	num.Add(num, r)
	denom := big.NewInt(model.BytesPerGiB)
	q := new(big.Int)
	rem := new(big.Int)
	q.QuoRem(num, denom, rem)
	return q.Int64(), rem.Int64()
}

func isDuplicateConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "duplicate")
}

// GetOrCreateOwnerWalletTx loads or creates an OwnerWallet row inside a transaction.
func GetOrCreateOwnerWalletTx(tx *gorm.DB, ownerUserID int) (*model.OwnerWallet, error) {
	if ownerUserID <= 0 {
		return nil, ErrWalletInvalidInput
	}
	var w model.OwnerWallet
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("owner_user_id = ?", ownerUserID).
		First(&w).Error
	if err == nil {
		return &w, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	w = model.OwnerWallet{
		OwnerUserID: ownerUserID,
		Currency:    "IRT",
	}
	if err := tx.Create(&w).Error; err != nil {
		if isDuplicateConstraintErr(err) {
			if err2 := tx.Where("owner_user_id = ?", ownerUserID).First(&w).Error; err2 == nil {
				return &w, nil
			}
		}
		return nil, err
	}
	return &w, nil
}

// ExpireAndAutoActivateBatchesTx atomically expires due active batches, marks exhausted
// batches, and if no valid active batch remains, activates the oldest queued batch
// (computing expires_at = now + duration_days from activation time).
func ExpireAndAutoActivateBatchesTx(tx *gorm.DB, ownerUserID int, now time.Time) ([]model.WalletCreditBatch, error) {
	if ownerUserID <= 0 {
		return nil, ErrWalletInvalidInput
	}
	w, err := GetOrCreateOwnerWalletTx(tx, ownerUserID)
	if err != nil {
		return nil, err
	}

	var activeBatches []model.WalletCreditBatch
	if err := tx.Where("owner_user_id = ? AND state = ?", ownerUserID, model.WalletBatchStateActive).
		Order("CASE WHEN expires_at IS NULL THEN 1 ELSE 0 END ASC, expires_at ASC, priority ASC, id ASC").
		Find(&activeBatches).Error; err != nil {
		return nil, err
	}

	validActiveCount := 0
	for i := range activeBatches {
		b := &activeBatches[i]
		if b.ExpiresAt != nil && !now.Before(*b.ExpiresAt) {
			expiredAmt := b.RemainingAmount
			b.State = model.WalletBatchStateExpired
			b.RemainingAmount = 0
			if err := tx.Save(b).Error; err != nil {
				return nil, err
			}
			if expiredAmt > 0 {
				if w.AvailableBalance >= expiredAmt {
					w.AvailableBalance -= expiredAmt
				} else {
					expiredAmt = w.AvailableBalance
					w.AvailableBalance = 0
				}
				if err := tx.Save(w).Error; err != nil {
					return nil, err
				}
				entry := model.WalletLedger{
					IdempotencyKey: fmt.Sprintf("wallet_expire:batch:%d", b.ID),
					OwnerUserID:    ownerUserID,
					EventType:      model.WalletLedgerExpire,
					Amount:         -expiredAmt,
					BalanceAfter:   w.AvailableBalance,
					HeldAfter:      w.HeldBalance,
					BatchID:        b.ID,
					Note:           "credit batch expired",
					CreatedAt:      now,
				}
				if err := tx.Create(&entry).Error; err != nil && !isDuplicateConstraintErr(err) {
					return nil, err
				}
			}
			continue
		}
		if b.RemainingAmount <= 0 {
			b.State = model.WalletBatchStateExhausted
			if err := tx.Save(b).Error; err != nil {
				return nil, err
			}
			continue
		}
		validActiveCount++
	}

	var activated []model.WalletCreditBatch
	if validActiveCount == 0 {
		var nextQueued model.WalletCreditBatch
		err := tx.Where("owner_user_id = ? AND state = ?", ownerUserID, model.WalletBatchStateQueued).
			Order("priority ASC, id ASC").
			First(&nextQueued).Error
		if err == nil {
			activatedAt := now
			nextQueued.State = model.WalletBatchStateActive
			nextQueued.ActivatedAt = &activatedAt
			nextQueued.RemainingAmount = nextQueued.Amount
			if nextQueued.DurationDays > 0 {
				exp := now.Add(time.Duration(nextQueued.DurationDays) * 24 * time.Hour)
				nextQueued.ExpiresAt = &exp
			} else {
				nextQueued.ExpiresAt = nil
			}
			if err := tx.Save(&nextQueued).Error; err != nil {
				return nil, err
			}
			w.AvailableBalance += nextQueued.Amount
			if err := tx.Save(w).Error; err != nil {
				return nil, err
			}
			entry := model.WalletLedger{
				IdempotencyKey: fmt.Sprintf("wallet_batch_activated:batch:%d", nextQueued.ID),
				OwnerUserID:    ownerUserID,
				EventType:      model.WalletLedgerBatchActivated,
				Amount:         nextQueued.Amount,
				BalanceAfter:   w.AvailableBalance,
				HeldAfter:      w.HeldBalance,
				BatchID:        nextQueued.ID,
				Note:           fmt.Sprintf("auto-activated queued batch #%d", nextQueued.ID),
				CreatedAt:      now,
			}
			if err := tx.Create(&entry).Error; err != nil && !isDuplicateConstraintErr(err) {
				return nil, err
			}
			activated = append(activated, nextQueued)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}

	return activated, nil
}

// TopupWalletBatchInput defines a top-up or queued Auto-Renewal batch request.
type TopupWalletBatchInput struct {
	OwnerUserID    int
	Amount         int64
	DurationDays   int
	Mode           string // "active" | "queued"
	Priority       int
	Note           string
	ActorUserID    int
	IdempotencyKey string
	Now            time.Time
}

// TopupWalletBatch creates an active or queued credit batch atomically.
func TopupWalletBatch(db *gorm.DB, in TopupWalletBatchInput) (*model.WalletCreditBatch, []model.WalletCreditBatch, error) {
	if in.OwnerUserID <= 0 || in.Amount <= 0 || in.DurationDays < 0 || strings.TrimSpace(in.IdempotencyKey) == "" {
		return nil, nil, ErrWalletInvalidInput
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = model.WalletBatchStateActive
	}
	if mode != model.WalletBatchStateActive && mode != model.WalletBatchStateQueued {
		return nil, nil, ErrWalletInvalidInput
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var batch model.WalletCreditBatch
	var autoActivated []model.WalletCreditBatch

	err := db.Transaction(func(tx *gorm.DB) error {
		// Idempotency check
		var existing model.WalletLedger
		if err := tx.Where("idempotency_key = ?", in.IdempotencyKey).First(&existing).Error; err == nil {
			if existing.BatchID > 0 {
				if err2 := tx.First(&batch, existing.BatchID).Error; err2 == nil {
					return nil
				}
			}
			return ErrWalletDuplicateIdemKey
		}

		w, err := GetOrCreateOwnerWalletTx(tx, in.OwnerUserID)
		if err != nil {
			return err
		}

		if mode == model.WalletBatchStateActive {
			activatedAt := now
			var expiresAt *time.Time
			if in.DurationDays > 0 {
				exp := now.Add(time.Duration(in.DurationDays) * 24 * time.Hour)
				expiresAt = &exp
			}
			batch = model.WalletCreditBatch{
				OwnerUserID:     in.OwnerUserID,
				Amount:          in.Amount,
				RemainingAmount: in.Amount,
				DurationDays:    in.DurationDays,
				State:           model.WalletBatchStateActive,
				ActivatedAt:     &activatedAt,
				ExpiresAt:       expiresAt,
				Priority:        in.Priority,
				Note:            in.Note,
				CreatedBy:       in.ActorUserID,
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			if err := tx.Create(&batch).Error; err != nil {
				return err
			}
			w.AvailableBalance += in.Amount
			if err := tx.Save(w).Error; err != nil {
				return err
			}
			entry := model.WalletLedger{
				IdempotencyKey: in.IdempotencyKey,
				OwnerUserID:    in.OwnerUserID,
				EventType:      model.WalletLedgerTopup,
				Amount:         in.Amount,
				BalanceAfter:   w.AvailableBalance,
				HeldAfter:      w.HeldBalance,
				BatchID:        batch.ID,
				ActorUserID:    in.ActorUserID,
				Note:           in.Note,
				CreatedAt:      now,
			}
			if err := tx.Create(&entry).Error; err != nil {
				return err
			}
		} else {
			// Queued batch: expires_at stays nil until activated!
			batch = model.WalletCreditBatch{
				OwnerUserID:     in.OwnerUserID,
				Amount:          in.Amount,
				RemainingAmount: in.Amount,
				DurationDays:    in.DurationDays,
				State:           model.WalletBatchStateQueued,
				ActivatedAt:     nil,
				ExpiresAt:       nil,
				Priority:        in.Priority,
				Note:            in.Note,
				CreatedBy:       in.ActorUserID,
				CreatedAt:       now,
				UpdatedAt:       now,
			}
			if err := tx.Create(&batch).Error; err != nil {
				return err
			}
			entry := model.WalletLedger{
				IdempotencyKey: in.IdempotencyKey,
				OwnerUserID:    in.OwnerUserID,
				EventType:      model.WalletLedgerBatchQueued,
				Amount:         in.Amount,
				BalanceAfter:   w.AvailableBalance,
				HeldAfter:      w.HeldBalance,
				BatchID:        batch.ID,
				ActorUserID:    in.ActorUserID,
				Note:           in.Note,
				CreatedAt:      now,
			}
			if err := tx.Create(&entry).Error; err != nil {
				return err
			}
			// If owner currently has no valid active batch, auto-activate now.
			act, err := ExpireAndAutoActivateBatchesTx(tx, in.OwnerUserID, now)
			if err != nil {
				return err
			}
			autoActivated = act
			if err := tx.First(&batch, batch.ID).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return &batch, autoActivated, nil
}

// CancelQueuedBatch cancels a queued batch before it activates.
func CancelQueuedBatch(db *gorm.DB, batchID, actorUserID int, idemKey, note string, now time.Time) (*model.WalletCreditBatch, error) {
	if batchID <= 0 || strings.TrimSpace(idemKey) == "" {
		return nil, ErrWalletInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var batch model.WalletCreditBatch
	err := db.Transaction(func(tx *gorm.DB) error {
		var existing model.WalletLedger
		if err := tx.Where("idempotency_key = ?", idemKey).First(&existing).Error; err == nil {
			return tx.First(&batch, batchID).Error
		}
		if err := tx.First(&batch, batchID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWalletBatchNotFound
			}
			return err
		}
		if batch.State != model.WalletBatchStateQueued {
			return ErrWalletBatchInvalidState
		}
		w, err := GetOrCreateOwnerWalletTx(tx, batch.OwnerUserID)
		if err != nil {
			return err
		}
		batch.State = model.WalletBatchStateCancelled
		batch.RemainingAmount = 0
		if err := tx.Save(&batch).Error; err != nil {
			return err
		}
		entry := model.WalletLedger{
			IdempotencyKey: idemKey,
			OwnerUserID:    batch.OwnerUserID,
			EventType:      model.WalletLedgerBatchCancelled,
			Amount:         0,
			BalanceAfter:   w.AvailableBalance,
			HeldAfter:      w.HeldBalance,
			BatchID:        batch.ID,
			ActorUserID:    actorUserID,
			Note:           note,
			CreatedAt:      now,
		}
		return tx.Create(&entry).Error
	})
	if err != nil {
		return nil, err
	}
	return &batch, nil
}

// consumeBatchesFIFOTx deducts amount from active batches using soonest-expiring FIFO order,
// automatically activating queued batches if an active batch runs dry mid-deduction.
func consumeBatchesFIFOTx(tx *gorm.DB, ownerUserID int, amount int64, now time.Time) ([]model.WalletCreditBatch, error) {
	var autoActivated []model.WalletCreditBatch
	remaining := amount
	for remaining > 0 {
		act, err := ExpireAndAutoActivateBatchesTx(tx, ownerUserID, now)
		if err != nil {
			return autoActivated, err
		}
		autoActivated = append(autoActivated, act...)

		var batches []model.WalletCreditBatch
		if err := tx.Where("owner_user_id = ? AND state = ? AND remaining_amount > 0", ownerUserID, model.WalletBatchStateActive).
			Order("CASE WHEN expires_at IS NULL THEN 1 ELSE 0 END ASC, expires_at ASC, priority ASC, id ASC").
			Find(&batches).Error; err != nil {
			return autoActivated, err
		}
		if len(batches) == 0 {
			return autoActivated, ErrInsufficientWalletFunds
		}
		deductedAny := false
		for i := range batches {
			if remaining <= 0 {
				break
			}
			b := &batches[i]
			take := b.RemainingAmount
			if take > remaining {
				take = remaining
			}
			b.RemainingAmount -= take
			remaining -= take
			deductedAny = true
			if b.RemainingAmount == 0 {
				b.State = model.WalletBatchStateExhausted
			}
			if err := tx.Save(b).Error; err != nil {
				return autoActivated, err
			}
		}
		if !deductedAny {
			return autoActivated, ErrInsufficientWalletFunds
		}
	}
	return autoActivated, nil
}

// restoreToActiveBatchTx adds refunded/released amount back into the soonest-expiring valid
// active batch (or creates a non-expiring refund batch if none are active so invariants hold).
func restoreToActiveBatchTx(tx *gorm.DB, ownerUserID int, amount int64, now time.Time) error {
	if amount <= 0 {
		return nil
	}
	var b model.WalletCreditBatch
	err := tx.Where("owner_user_id = ? AND state = ?", ownerUserID, model.WalletBatchStateActive).
		Order("CASE WHEN expires_at IS NULL THEN 1 ELSE 0 END ASC, expires_at ASC, priority ASC, id ASC").
		First(&b).Error
	if err == nil {
		b.RemainingAmount += amount
		return tx.Save(&b).Error
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	activatedAt := now
	refundBatch := model.WalletCreditBatch{
		OwnerUserID:     ownerUserID,
		Amount:          amount,
		RemainingAmount: amount,
		DurationDays:    0,
		State:           model.WalletBatchStateActive,
		ActivatedAt:     &activatedAt,
		ExpiresAt:       nil,
		Priority:        0,
		Note:            "refund/release restored credit",
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	return tx.Create(&refundBatch).Error
}

func checkSpendCapsTx(tx *gorm.DB, w *model.OwnerWallet, additionalHold int64, now time.Time) error {
	if w.DailySpendCap > 0 {
		dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		var dailySpent int64
		if err := tx.Model(&model.WalletLedger{}).
			Where("owner_user_id = ? AND event_type = ? AND created_at >= ?", w.OwnerUserID, model.WalletLedgerHold, dayStart).
			Select("COALESCE(SUM(ABS(amount)), 0)").Scan(&dailySpent).Error; err != nil {
			return err
		}
		if dailySpent+additionalHold > w.DailySpendCap {
			return ErrWalletDailySpendCapHit
		}
	}
	if w.MonthlySpendCap > 0 {
		monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		var monthlySpent int64
		if err := tx.Model(&model.WalletLedger{}).
			Where("owner_user_id = ? AND event_type = ? AND created_at >= ?", w.OwnerUserID, model.WalletLedgerHold, monthStart).
			Select("COALESCE(SUM(ABS(amount)), 0)").Scan(&monthlySpent).Error; err != nil {
			return err
		}
		if monthlySpent+additionalHold > w.MonthlySpendCap {
			return ErrWalletMonthlySpendCapHit
		}
	}
	return nil
}

func resolveTiersFromGroupIDsTx(tx *gorm.DB, groupIDs []int) (tiers []model.GroupTier, priceMap map[int]int64, maxPrice int64, primaryTierID int, effDown int64, effUp int64, err error) {
	return resolveTiersFromGroupIDsForOwnerTx(tx, 0, groupIDs)
}

// GroupTierIDsFromResellerPricesTx returns tier IDs linked to groupIDs via the parent
// reseller's or owner's ResellerTierPrice.GroupIDsJSON mappings.
func GroupTierIDsFromResellerPricesTx(tx *gorm.DB, ownerUserID int, groupIDs []int) []int {
	return groupTierIDsFromResellerPricesTx(tx, ownerUserID, groupIDs)
}

func groupTierIDsFromResellerPricesTx(tx *gorm.DB, ownerUserID int, groupIDs []int) []int {
	if tx == nil || ownerUserID <= 0 || len(groupIDs) == 0 || !tx.Migrator().HasTable(&model.ResellerTierPrice{}) {
		return nil
	}
	wantGroup := make(map[int]bool, len(groupIDs))
	for _, gid := range groupIDs {
		if gid > 0 {
			wantGroup[gid] = true
		}
	}
	// Prefer parent reseller's mapping first (for sub-resellers), then the owner's own mapping.
	candidateResellers := []int{}
	if tx.Migrator().HasTable(&model.OwnerWallet{}) {
		var ow model.OwnerWallet
		if err := tx.Select("parent_user_id").Where("owner_user_id = ?", ownerUserID).First(&ow).Error; err == nil && ow.ParentUserID > 0 {
			candidateResellers = append(candidateResellers, ow.ParentUserID)
		}
	}
	candidateResellers = append(candidateResellers, ownerUserID)
	seen := map[int]bool{}
	var out []int
	for _, rid := range candidateResellers {
		var rows []model.ResellerTierPrice
		if err := tx.Select("tier_id, group_ids_json").Where("reseller_user_id = ?", rid).Find(&rows).Error; err != nil {
			continue
		}
		for _, r := range rows {
			if r.TierID <= 0 || seen[r.TierID] {
				continue
			}
			raw := strings.TrimSpace(r.GroupIDsJSON)
			if raw == "" || raw == "[]" {
				continue
			}
			var gids []int
			if json.Unmarshal([]byte(raw), &gids) != nil {
				continue
			}
			for _, gid := range gids {
				if wantGroup[gid] {
					seen[r.TierID] = true
					out = append(out, r.TierID)
					break
				}
			}
		}
	}
	return out
}

func resolveTiersFromGroupIDsForOwnerTx(tx *gorm.DB, ownerUserID int, groupIDs []int) (tiers []model.GroupTier, priceMap map[int]int64, maxPrice int64, primaryTierID int, effDown int64, effUp int64, err error) {
	if len(groupIDs) == 0 {
		return nil, map[int]int64{}, 0, 0, 0, 0, ErrWalletInvalidInput
	}
	var groups []model.ClientGroup
	if err = tx.Where("id IN ?", groupIDs).Find(&groups).Error; err != nil {
		return
	}
	tierIDSet := map[int]bool{}
	var tierIDs []int
	for _, g := range groups {
		if g.TierID != nil && *g.TierID > 0 && !tierIDSet[*g.TierID] {
			tierIDSet[*g.TierID] = true
			tierIDs = append(tierIDs, *g.TierID)
		}
	}
	if len(tierIDs) == 0 && ownerUserID > 0 {
		for _, tid := range groupTierIDsFromResellerPricesTx(tx, ownerUserID, groupIDs) {
			if !tierIDSet[tid] {
				tierIDSet[tid] = true
				tierIDs = append(tierIDs, tid)
			}
		}
	}
	priceMap = map[int]int64{}
	if len(tierIDs) == 0 {
		return nil, priceMap, 0, 0, 0, 0, ErrWalletTierNotFound
	}
	if err = tx.Where("id IN ?", tierIDs).Find(&tiers).Error; err != nil {
		return
	}
	if len(tiers) != len(tierIDs) {
		return nil, nil, 0, 0, 0, 0, ErrWalletTierNotFound
	}
	overrides := map[int]int64{}
	parentSelling := map[int]int64{}
	if ownerUserID > 0 {
		if tx.Migrator().HasTable(&model.OwnerTierPrice{}) {
			var rows []model.OwnerTierPrice
			if oErr := tx.Where("owner_user_id = ? AND tier_id IN ?", ownerUserID, tierIDs).Find(&rows).Error; oErr == nil {
				for _, r := range rows {
					overrides[r.TierID] = r.PricePerGiB
				}
			}
		}
		// Fallback to parent reseller's default selling price (ResellerTierPrice) for sub-resellers.
		// The reseller's own ResellerTierPrice is NEVER applied to themselves — only to their children.
		if tx.Migrator().HasTable(&model.OwnerWallet{}) && tx.Migrator().HasTable(&model.ResellerTierPrice{}) {
			var ow model.OwnerWallet
			if wErr := tx.Select("parent_user_id").Where("owner_user_id = ?", ownerUserID).First(&ow).Error; wErr == nil && ow.ParentUserID > 0 {
				var pRows []model.ResellerTierPrice
				if pErr := tx.Where("reseller_user_id = ? AND tier_id IN ?", ow.ParentUserID, tierIDs).Find(&pRows).Error; pErr == nil {
					for _, pr := range pRows {
						parentSelling[pr.TierID] = pr.PricePerGiB
					}
				}
			}
		}
	}
	for _, t := range tiers {
		if !t.Enabled {
			return nil, nil, 0, 0, 0, 0, ErrWalletTierDisabled
		}
		effPrice := t.PricePerGiB
		if customPrice, has := overrides[t.ID]; has && customPrice >= 0 {
			effPrice = customPrice
		} else if sellPrice, has := parentSelling[t.ID]; has && sellPrice >= 0 {
			effPrice = sellPrice
		}
		priceMap[t.ID] = effPrice
		if effPrice >= maxPrice {
			maxPrice = effPrice
			primaryTierID = t.ID
		}
		if t.MaxDownloadKbps > 0 && (effDown == 0 || t.MaxDownloadKbps < effDown) {
			effDown = t.MaxDownloadKbps
		}
		if t.MaxUploadKbps > 0 && (effUp == 0 || t.MaxUploadKbps < effUp) {
			effUp = t.MaxUploadKbps
		}
	}
	return
}

func checkTierClientLimitsTx(tx *gorm.DB, tiers []model.GroupTier, excludeAccountID int) error {
	for _, t := range tiers {
		if t.MaxClients <= 0 {
			continue
		}
		var activeHolds []model.WalletAccountHold
		q := tx.Where("state = ?", model.WalletHoldStateActive)
		if excludeAccountID > 0 {
			q = q.Where("account_id <> ?", excludeAccountID)
		}
		if err := q.Find(&activeHolds).Error; err != nil {
			return err
		}
		key := strconv.Itoa(t.ID)
		count := 0
		for _, h := range activeHolds {
			m := map[string]int64{}
			if json.Unmarshal([]byte(h.TierPricesJSON), &m) == nil {
				if _, ok := m[key]; ok {
					count++
				}
			}
		}
		if count >= t.MaxClients {
			return ErrTierMaxClientsReached
		}
	}
	return nil
}

// HoldForAccountInput requests a Max-Tier Hold for a new tiered account.
type HoldForAccountInput struct {
	AccountID      int
	OwnerUserID    int
	GroupIDs       []int
	AllocatedBytes int64
	ActorUserID    int
	IdempotencyKey string
	Note           string
	Now            time.Time
}

// HoldForAccount atomically performs Max-Tier Hold with full fail-closed checks.
func HoldForAccount(db *gorm.DB, in HoldForAccountInput) (*model.WalletAccountHold, []model.WalletCreditBatch, error) {
	if in.AccountID <= 0 || in.OwnerUserID <= 0 || in.AllocatedBytes <= 0 || len(in.GroupIDs) == 0 || strings.TrimSpace(in.IdempotencyKey) == "" {
		return nil, nil, ErrWalletInvalidInput
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var hold model.WalletAccountHold
	var autoActivated []model.WalletCreditBatch

	err := db.Transaction(func(tx *gorm.DB) error {
		var existing model.WalletLedger
		if err := tx.Where("idempotency_key = ?", in.IdempotencyKey).First(&existing).Error; err == nil {
			return tx.Where("account_id = ?", in.AccountID).First(&hold).Error
		}

		tiers, priceMap, maxPrice, primaryTierID, effDown, effUp, err := resolveTiersFromGroupIDsForOwnerTx(tx, in.OwnerUserID, in.GroupIDs)
		if err != nil {
			return err
		}

		act, err := ExpireAndAutoActivateBatchesTx(tx, in.OwnerUserID, now)
		if err != nil {
			return err
		}
		autoActivated = append(autoActivated, act...)

		w, err := GetOrCreateOwnerWalletTx(tx, in.OwnerUserID)
		if err != nil {
			return err
		}

		// Owner total max_clients check.
		if w.MaxClients > 0 {
			var cnt int64
			if err := tx.Model(&model.WalletAccountHold{}).
				Where("owner_user_id = ? AND state = ?", in.OwnerUserID, model.WalletHoldStateActive).
				Count(&cnt).Error; err != nil {
				return err
			}
			if int(cnt) >= w.MaxClients {
				return ErrWalletMaxClientsReached
			}
		}

		// Per-tier max_clients check.
		if err := checkTierClientLimitsTx(tx, tiers, 0); err != nil {
			return err
		}

		holdAmount, holdRem := calcProRatedBig(in.AllocatedBytes, maxPrice, 0)
		if err := checkSpendCapsTx(tx, w, holdAmount, now); err != nil {
			return err
		}

		if w.AvailableBalance < holdAmount {
			return ErrInsufficientWalletFunds
		}

		act2, err := consumeBatchesFIFOTx(tx, in.OwnerUserID, holdAmount, now)
		if err != nil {
			return err
		}
		autoActivated = append(autoActivated, act2...)

		snapshotBytes, _ := json.Marshal(priceMap)
		w.AvailableBalance -= holdAmount
		w.HeldBalance += holdAmount
		if err := tx.Save(w).Error; err != nil {
			return err
		}

		hold = model.WalletAccountHold{
			AccountID:       in.AccountID,
			OwnerUserID:     in.OwnerUserID,
			HoldPricePerGiB: maxPrice,
			TierPricesJSON:  string(snapshotBytes),
			AllocatedBytes:  in.AllocatedBytes,
			HeldAmount:      holdAmount,
			HoldRemainder:   holdRem,
			MaxDownloadKbps: effDown,
			MaxUploadKbps:   effUp,
			PrimaryTierID:   primaryTierID,
			State:           model.WalletHoldStateActive,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := tx.Create(&hold).Error; err != nil {
			return err
		}

		entry := model.WalletLedger{
			IdempotencyKey: in.IdempotencyKey,
			OwnerUserID:    in.OwnerUserID,
			EventType:      model.WalletLedgerHold,
			Amount:         -holdAmount,
			BalanceAfter:   w.AvailableBalance,
			HeldAfter:      w.HeldBalance,
			AccountID:      in.AccountID,
			TierID:         primaryTierID,
			BytesDelta:     in.AllocatedBytes,
			HoldPriceGiB:   maxPrice,
			TierPricesJSON: string(snapshotBytes),
			Remainder:      holdRem,
			ActorUserID:    in.ActorUserID,
			Note:           in.Note,
			CreatedAt:      now,
		}
		return tx.Create(&entry).Error
	})
	if err != nil {
		return nil, nil, err
	}
	return &hold, autoActivated, nil
}

// SettleUsageInput settles actual traffic consumed on a specific Group/Tier using the immutable snapshot.
type SettleUsageInput struct {
	AccountID      int
	GroupID        int
	TierID         int
	ConsumedBytes  int64
	IdempotencyKey string
	Note           string
	Now            time.Time
}

// SettleUsageOutput returns exact settled and refunded integer amounts.
type SettleUsageOutput struct {
	SettledAmount  int64
	RefundedAmount int64
	HoldChunk      int64
	TierPriceGiB   int64
	HoldPriceGiB   int64
}

// SettleUsage settles consumed traffic against the account's snapshot hold and immediately
// refunds the difference (hold_price - tier_price) back to available balance.
func SettleUsage(db *gorm.DB, in SettleUsageInput) (*SettleUsageOutput, error) {
	if in.AccountID <= 0 || in.TierID <= 0 || in.ConsumedBytes <= 0 || strings.TrimSpace(in.IdempotencyKey) == "" {
		return nil, ErrWalletInvalidInput
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var out SettleUsageOutput
	err := db.Transaction(func(tx *gorm.DB) error {
		settleKey := in.IdempotencyKey + ":settle"
		var existing model.WalletLedger
		if err := tx.Where("idempotency_key = ?", settleKey).First(&existing).Error; err == nil {
			out.SettledAmount = -existing.Amount
			out.TierPriceGiB = existing.TierPriceGiB
			out.HoldPriceGiB = existing.HoldPriceGiB
			return nil
		}

		var hold model.WalletAccountHold
		if err := tx.Where("account_id = ?", in.AccountID).First(&hold).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWalletHoldNotFound
			}
			return err
		}
		if hold.State != model.WalletHoldStateActive {
			return ErrWalletHoldReleased
		}

		// Always read tier price from IMMUTABLE allocation snapshot!
		priceMap := map[string]int64{}
		if err := json.Unmarshal([]byte(hold.TierPricesJSON), &priceMap); err != nil {
			return err
		}
		tierPrice, ok := priceMap[strconv.Itoa(in.TierID)]
		if !ok {
			return ErrWalletTierNotFound
		}

		w, err := GetOrCreateOwnerWalletTx(tx, hold.OwnerUserID)
		if err != nil {
			return err
		}

		// Exact integer math with remainder carry.
		holdChunk, newHoldRem := calcProRatedBig(in.ConsumedBytes, hold.HoldPricePerGiB, hold.HoldRemainder)
		settleAmt, newSettleRem := calcProRatedBig(in.ConsumedBytes, tierPrice, hold.SettleRemainder)
		if holdChunk > hold.HeldAmount {
			holdChunk = hold.HeldAmount
		}
		refundAmt := holdChunk - settleAmt
		if refundAmt < 0 {
			refundAmt = 0
			settleAmt = holdChunk
		}

		hold.ConsumedBytes += in.ConsumedBytes
		hold.HeldAmount -= holdChunk
		hold.SettledAmount += settleAmt
		hold.RefundedAmount += refundAmt
		hold.HoldRemainder = newHoldRem
		hold.SettleRemainder = newSettleRem
		if err := tx.Save(&hold).Error; err != nil {
			return err
		}

		w.HeldBalance -= holdChunk
		w.TotalSpent += settleAmt
		w.AvailableBalance += refundAmt
		w.TotalHoldRefunded += refundAmt
		if err := tx.Save(w).Error; err != nil {
			return err
		}
		if refundAmt > 0 {
			if err := restoreToActiveBatchTx(tx, hold.OwnerUserID, refundAmt, now); err != nil {
				return err
			}
		}

		settleEntry := model.WalletLedger{
			IdempotencyKey: settleKey,
			OwnerUserID:    hold.OwnerUserID,
			EventType:      model.WalletLedgerSettle,
			Amount:         -settleAmt,
			BalanceAfter:   w.AvailableBalance,
			HeldAfter:      w.HeldBalance,
			AccountID:      hold.AccountID,
			GroupID:        in.GroupID,
			TierID:         in.TierID,
			BytesDelta:     in.ConsumedBytes,
			HoldPriceGiB:   hold.HoldPricePerGiB,
			TierPriceGiB:   tierPrice,
			TierPricesJSON: hold.TierPricesJSON,
			Remainder:      newSettleRem,
			Note:           in.Note,
			CreatedAt:      now,
		}
		if err := tx.Create(&settleEntry).Error; err != nil {
			return err
		}

		if refundAmt > 0 {
			refundEntry := model.WalletLedger{
				IdempotencyKey: in.IdempotencyKey + ":refund",
				OwnerUserID:    hold.OwnerUserID,
				EventType:      model.WalletLedgerHoldRefund,
				Amount:         refundAmt,
				BalanceAfter:   w.AvailableBalance,
				HeldAfter:      w.HeldBalance,
				AccountID:      hold.AccountID,
				GroupID:        in.GroupID,
				TierID:         in.TierID,
				BytesDelta:     in.ConsumedBytes,
				HoldPriceGiB:   hold.HoldPricePerGiB,
				TierPriceGiB:   tierPrice,
				TierPricesJSON: hold.TierPricesJSON,
				Remainder:      newHoldRem,
				Note:           "instant max-tier hold refund",
				CreatedAt:      now,
			}
			if err := tx.Create(&refundEntry).Error; err != nil {
				return err
			}
		}

		out = SettleUsageOutput{
			SettledAmount:  settleAmt,
			RefundedAmount: refundAmt,
			HoldChunk:      holdChunk,
			TierPriceGiB:   tierPrice,
			HoldPriceGiB:   hold.HoldPricePerGiB,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateAccountHoldGroups updates allowed groups on an existing active hold:
// adding a pricier tier holds the delta on remaining bytes; removing a pricier tier releases the delta.
func UpdateAccountHoldGroups(db *gorm.DB, accountID int, newGroupIDs []int, actorUserID int, idemKey, note string, now time.Time) (*model.WalletAccountHold, error) {
	if accountID <= 0 || len(newGroupIDs) == 0 || strings.TrimSpace(idemKey) == "" {
		return nil, ErrWalletInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var hold model.WalletAccountHold
	err := db.Transaction(func(tx *gorm.DB) error {
		var existing model.WalletLedger
		if err := tx.Where("idempotency_key = ?", idemKey).First(&existing).Error; err == nil {
			return tx.Where("account_id = ?", accountID).First(&hold).Error
		}
		if err := tx.Where("account_id = ?", accountID).First(&hold).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWalletHoldNotFound
			}
			return err
		}
		if hold.State != model.WalletHoldStateActive {
			return ErrWalletHoldReleased
		}
		tiers, newPriceMap, newMax, newPrimary, effDown, effUp, err := resolveTiersFromGroupIDsForOwnerTx(tx, hold.OwnerUserID, newGroupIDs)
		if err != nil {
			return err
		}
		if err := checkTierClientLimitsTx(tx, tiers, accountID); err != nil {
			return err
		}
		remBytes := hold.AllocatedBytes - hold.ConsumedBytes
		if remBytes < 0 {
			remBytes = 0
		}
		oldMax := hold.HoldPricePerGiB
		w, err := GetOrCreateOwnerWalletTx(tx, hold.OwnerUserID)
		if err != nil {
			return err
		}
		snapBytes, _ := json.Marshal(newPriceMap)

		if newMax > oldMax {
			deltaHold, _ := calcProRatedBig(remBytes, newMax-oldMax, 0)
			if err := checkSpendCapsTx(tx, w, deltaHold, now); err != nil {
				return err
			}
			if w.AvailableBalance < deltaHold {
				return ErrInsufficientWalletFunds
			}
			if _, err := consumeBatchesFIFOTx(tx, hold.OwnerUserID, deltaHold, now); err != nil {
				return err
			}
			w.AvailableBalance -= deltaHold
			w.HeldBalance += deltaHold
			hold.HeldAmount += deltaHold
			if err := tx.Save(w).Error; err != nil {
				return err
			}
			if err := tx.Create(&model.WalletLedger{
				IdempotencyKey: idemKey,
				OwnerUserID:    hold.OwnerUserID,
				EventType:      model.WalletLedgerHold,
				Amount:         -deltaHold,
				BalanceAfter:   w.AvailableBalance,
				HeldAfter:      w.HeldBalance,
				AccountID:      hold.AccountID,
				TierID:         newPrimary,
				BytesDelta:     remBytes,
				HoldPriceGiB:   newMax,
				TierPricesJSON: string(snapBytes),
				ActorUserID:    actorUserID,
				Note:           note,
				CreatedAt:      now,
			}).Error; err != nil {
				return err
			}
		} else if newMax < oldMax {
			deltaRelease, _ := calcProRatedBig(remBytes, oldMax-newMax, 0)
			if deltaRelease > hold.HeldAmount {
				deltaRelease = hold.HeldAmount
			}
			w.HeldBalance -= deltaRelease
			w.AvailableBalance += deltaRelease
			hold.HeldAmount -= deltaRelease
			hold.ReleasedAmount += deltaRelease
			if err := tx.Save(w).Error; err != nil {
				return err
			}
			if err := restoreToActiveBatchTx(tx, hold.OwnerUserID, deltaRelease, now); err != nil {
				return err
			}
			if err := tx.Create(&model.WalletLedger{
				IdempotencyKey: idemKey,
				OwnerUserID:    hold.OwnerUserID,
				EventType:      model.WalletLedgerHoldRelease,
				Amount:         deltaRelease,
				BalanceAfter:   w.AvailableBalance,
				HeldAfter:      w.HeldBalance,
				AccountID:      hold.AccountID,
				TierID:         newPrimary,
				BytesDelta:     remBytes,
				HoldPriceGiB:   newMax,
				TierPricesJSON: string(snapBytes),
				ActorUserID:    actorUserID,
				Note:           note,
				CreatedAt:      now,
			}).Error; err != nil {
				return err
			}
		}

		hold.HoldPricePerGiB = newMax
		hold.PrimaryTierID = newPrimary
		hold.TierPricesJSON = string(snapBytes)
		hold.MaxDownloadKbps = effDown
		hold.MaxUploadKbps = effUp
		return tx.Save(&hold).Error
	})
	if err != nil {
		return nil, err
	}
	return &hold, nil
}

// ReleaseAccountHold immediately releases all remaining held funds for an account.
func ReleaseAccountHold(db *gorm.DB, accountID, actorUserID int, idemKey, note string, now time.Time) (*model.WalletAccountHold, error) {
	if accountID <= 0 || strings.TrimSpace(idemKey) == "" {
		return nil, ErrWalletInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var hold model.WalletAccountHold
	err := db.Transaction(func(tx *gorm.DB) error {
		var existing model.WalletLedger
		if err := tx.Where("idempotency_key = ?", idemKey).First(&existing).Error; err == nil {
			return tx.Where("account_id = ?", accountID).First(&hold).Error
		}
		if err := tx.Where("account_id = ?", accountID).First(&hold).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWalletHoldNotFound
			}
			return err
		}
		if hold.State == model.WalletHoldStateReleased {
			return nil
		}
		w, err := GetOrCreateOwnerWalletTx(tx, hold.OwnerUserID)
		if err != nil {
			return err
		}
		releaseAmt := hold.HeldAmount
		hold.HeldAmount = 0
		hold.ReleasedAmount += releaseAmt
		hold.State = model.WalletHoldStateReleased
		if err := tx.Save(&hold).Error; err != nil {
			return err
		}
		w.HeldBalance -= releaseAmt
		if w.HeldBalance < 0 {
			w.HeldBalance = 0
		}
		w.AvailableBalance += releaseAmt
		if err := tx.Save(w).Error; err != nil {
			return err
		}
		if err := restoreToActiveBatchTx(tx, hold.OwnerUserID, releaseAmt, now); err != nil {
			return err
		}
		return tx.Create(&model.WalletLedger{
			IdempotencyKey: idemKey,
			OwnerUserID:    hold.OwnerUserID,
			EventType:      model.WalletLedgerHoldRelease,
			Amount:         releaseAmt,
			BalanceAfter:   w.AvailableBalance,
			HeldAfter:      w.HeldBalance,
			AccountID:      hold.AccountID,
			TierID:         hold.PrimaryTierID,
			ActorUserID:    actorUserID,
			Note:           note,
			CreatedAt:      now,
		}).Error
	})
	if err != nil {
		return nil, err
	}
	return &hold, nil
}

// AdjustOwnerWallet records an append-only manual adjustment by the Super Admin.
func AdjustOwnerWallet(db *gorm.DB, ownerUserID int, delta int64, actorUserID int, idemKey, note string, now time.Time) (*model.OwnerWallet, error) {
	if ownerUserID <= 0 || delta == 0 || strings.TrimSpace(idemKey) == "" {
		return nil, ErrWalletInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var w *model.OwnerWallet
	err := db.Transaction(func(tx *gorm.DB) error {
		var existing model.WalletLedger
		if err := tx.Where("idempotency_key = ?", idemKey).First(&existing).Error; err == nil {
			var err2 error
			w, err2 = GetOrCreateOwnerWalletTx(tx, ownerUserID)
			return err2
		}
		var err error
		w, err = GetOrCreateOwnerWalletTx(tx, ownerUserID)
		if err != nil {
			return err
		}
		if delta < 0 && w.AvailableBalance+delta < 0 {
			return ErrInsufficientWalletFunds
		}
		if delta > 0 {
			if err := restoreToActiveBatchTx(tx, ownerUserID, delta, now); err != nil {
				return err
			}
		} else {
			if _, err := consumeBatchesFIFOTx(tx, ownerUserID, -delta, now); err != nil {
				return err
			}
		}
		w.AvailableBalance += delta
		if err := tx.Save(w).Error; err != nil {
			return err
		}
		return tx.Create(&model.WalletLedger{
			IdempotencyKey: idemKey,
			OwnerUserID:    ownerUserID,
			EventType:      model.WalletLedgerAdjustment,
			Amount:         delta,
			BalanceAfter:   w.AvailableBalance,
			HeldAfter:      w.HeldBalance,
			ActorUserID:    actorUserID,
			Note:           note,
			CreatedAt:      now,
		}).Error
	})
	if err != nil {
		return nil, err
	}
	return w, nil
}

// AdjustSubResellerWalletByParent lets a parent reseller add credit to or deduct credit from
// their direct sub-reseller while conserving total funds:
//   - delta > 0 transfers from parent -> child via TransferWalletCredit.
//   - delta < 0 deducts (-delta) from child FIFO batches and refunds it atomically to parent.
func AdjustSubResellerWalletByParent(db *gorm.DB, parentUserID, childUserID int, delta int64, idemKey, note string, now time.Time) (*model.OwnerWallet, error) {
	if parentUserID <= 0 || childUserID <= 0 || parentUserID == childUserID || delta == 0 || strings.TrimSpace(idemKey) == "" {
		return nil, ErrWalletInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// Verify direct parent-child relationship first.
	var childCheck model.OwnerWallet
	if err := db.Where("owner_user_id = ?", childUserID).First(&childCheck).Error; err != nil {
		return nil, ErrSubResellerAccessDenied
	}
	if childCheck.ParentUserID != parentUserID {
		return nil, ErrSubResellerAccessDenied
	}

	if delta > 0 {
		err := TransferWalletCredit(db, TransferWalletCreditInput{
			ParentUserID:   parentUserID,
			ChildUserID:    childUserID,
			Amount:         delta,
			DurationDays:   0,
			ActorUserID:    parentUserID,
			ActorIsOwner:   false,
			IdempotencyKey: idemKey,
			Note:           note,
			Now:            now,
		})
		if err != nil {
			return nil, err
		}
		var out model.OwnerWallet
		if err := db.Where("owner_user_id = ?", childUserID).First(&out).Error; err != nil {
			return nil, err
		}
		return &out, nil
	}

	amount := -delta
	var child *model.OwnerWallet
	err := db.Transaction(func(tx *gorm.DB) error {
		outKey := idemKey + ":out"
		inKey := idemKey + ":in"
		var existing model.WalletLedger
		if err := tx.Where("idempotency_key = ?", outKey).First(&existing).Error; err == nil {
			var err2 error
			child, err2 = GetOrCreateOwnerWalletTx(tx, childUserID)
			return err2
		}

		var err error
		child, err = GetOrCreateOwnerWalletTx(tx, childUserID)
		if err != nil {
			return err
		}
		if child.ParentUserID != parentUserID {
			return ErrSubResellerAccessDenied
		}
		if _, err := ExpireAndAutoActivateBatchesTx(tx, childUserID, now); err != nil {
			return err
		}
		if child.AvailableBalance < amount {
			return ErrInsufficientWalletFunds
		}
		parent, err := GetOrCreateOwnerWalletTx(tx, parentUserID)
		if err != nil {
			return err
		}
		parentCur := strings.ToUpper(strings.TrimSpace(parent.Currency))
		childCur := strings.ToUpper(strings.TrimSpace(child.Currency))
		if parentCur != "" && childCur != "" && parentCur != childCur {
			return fmt.Errorf("currency mismatch: child has %s, parent has %s", childCur, parentCur)
		}

		if _, err := consumeBatchesFIFOTx(tx, childUserID, amount, now); err != nil {
			return err
		}
		child.AvailableBalance -= amount
		if err := tx.Save(child).Error; err != nil {
			return err
		}

		if err := restoreToActiveBatchTx(tx, parentUserID, amount, now); err != nil {
			return err
		}
		parent.AvailableBalance += amount
		if err := tx.Save(parent).Error; err != nil {
			return err
		}

		if err := tx.Create(&model.WalletLedger{
			IdempotencyKey: outKey,
			OwnerUserID:    childUserID,
			EventType:      model.WalletLedgerTransferOut,
			Amount:         -amount,
			BalanceAfter:   child.AvailableBalance,
			HeldAfter:      child.HeldBalance,
			ActorUserID:    parentUserID,
			Note:           fmt.Sprintf("reclaimed by parent #%d: %s", parentUserID, note),
			CreatedAt:      now,
		}).Error; err != nil {
			return err
		}
		return tx.Create(&model.WalletLedger{
			IdempotencyKey: inKey,
			OwnerUserID:    parentUserID,
			EventType:      model.WalletLedgerTransferIn,
			Amount:         amount,
			BalanceAfter:   parent.AvailableBalance,
			HeldAfter:      parent.HeldBalance,
			ActorUserID:    parentUserID,
			Note:           fmt.Sprintf("reclaimed from sub-reseller #%d: %s", childUserID, note),
			CreatedAt:      now,
		}).Error
	})
	if err != nil {
		return nil, err
	}
	return child, nil
}

