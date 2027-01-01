package database

import (
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func walletTablesReady(tx *gorm.DB) bool {
	return tx != nil &&
		tx.Migrator().HasTable(&model.OwnerWallet{}) &&
		tx.Migrator().HasTable(&model.GroupTier{}) &&
		tx.Migrator().HasTable(&model.WalletAccountHold{}) &&
		tx.Migrator().HasTable(&model.WalletCreditBatch{}) &&
		tx.Migrator().HasTable(&model.WalletLedger{})
}

func hasTieredGroupTx(tx *gorm.DB, groupIDs []int) (bool, error) {
	if len(groupIDs) == 0 {
		return false, nil
	}
	var cnt int64
	if err := tx.Model(&model.ClientGroup{}).
		Where("id IN ? AND tier_id IS NOT NULL AND tier_id > 0", groupIDs).
		Count(&cnt).Error; err != nil {
		return false, err
	}
	return cnt > 0, nil
}

// HoldOrUpdateAccountGroupsTx wires Max-Tier Hold (create) and delta hold/release (edit)
// directly into the panel's transactional account-group write path.
// It is a strict no-op for legacy owners without a wallet or accounts using only untiered groups.
func HoldOrUpdateAccountGroupsTx(
	tx *gorm.DB,
	accountID int,
	ownerUserID int,
	groupIDs []int,
	allocatedBytes int64,
	actorUserID int,
	idemKey string,
	note string,
	now time.Time,
) (*model.WalletAccountHold, error) {
	if !walletTablesReady(tx) || accountID <= 0 || ownerUserID <= 0 || len(groupIDs) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// Panel Owner is never billed against a credit wallet (even if an OwnerWallet row
	// was auto-created by visiting /panel/wallet with balance 0).
	var ownerUser model.User
	if err := tx.Select("id", "is_panel_owner").Where("id = ?", ownerUserID).First(&ownerUser).Error; err == nil && ownerUser.IsPanelOwner {
		return nil, nil
	}
	if actorUserID > 0 && actorUserID != ownerUserID {
		var actorUser model.User
		if err := tx.Select("id", "is_panel_owner").Where("id = ?", actorUserID).First(&actorUser).Error; err == nil && actorUser.IsPanelOwner {
			var existingCount int64
			_ = tx.Model(&model.WalletAccountHold{}).Where("account_id = ? AND state = ?", accountID, model.WalletHoldStateActive).Count(&existingCount).Error
			if existingCount == 0 {
				return nil, nil
			}
		}
	}

	// Only activate tiered wallet billing if owner has a configured wallet AND at least one group has a Tier.
	var walletCount int64
	if err := tx.Model(&model.OwnerWallet{}).Where("owner_user_id = ?", ownerUserID).Count(&walletCount).Error; err != nil {
		return nil, err
	}
	if walletCount == 0 {
		return nil, nil
	}
	tiered, err := hasTieredGroupTx(tx, groupIDs)
	if err != nil {
		return nil, err
	}
	if !tiered && len(groupTierIDsFromResellerPricesTx(tx, ownerUserID, groupIDs)) > 0 {
		tiered = true
	}
	if !tiered {
		// If account previously had an active hold and moved entirely off tiered groups, release it.
		var existing model.WalletAccountHold
		if err := tx.Where("account_id = ? AND state = ?", accountID, model.WalletHoldStateActive).First(&existing).Error; err == nil {
			return releaseAccountHoldTx(tx, accountID, actorUserID, idemKey, note, now)
		}
		return nil, nil
	}

	var existing model.WalletAccountHold
	err = tx.Where("account_id = ? AND state = ?", accountID, model.WalletHoldStateActive).First(&existing).Error
	if err == nil {
		return updateAccountHoldGroupsTx(tx, accountID, groupIDs, actorUserID, idemKey, note, now)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if allocatedBytes <= 0 {
		return nil, ErrWalletInvalidInput
	}
	hold, _, err := holdForAccountTx(tx, HoldForAccountInput{
		AccountID:      accountID,
		OwnerUserID:    ownerUserID,
		GroupIDs:       groupIDs,
		AllocatedBytes: allocatedBytes,
		ActorUserID:    actorUserID,
		IdempotencyKey: idemKey,
		Note:           note,
		Now:            now,
	})
	return hold, err
}

// ReleaseOrShrinkAccountGroupsTx releases or shrinks an account's active wallet hold when
// groups are removed or the account is deleted.
func ReleaseOrShrinkAccountGroupsTx(
	tx *gorm.DB,
	accountID int,
	remainingGroupIDs []int,
	actorUserID int,
	idemKey string,
	note string,
	now time.Time,
) (*model.WalletAccountHold, error) {
	if !walletTablesReady(tx) || accountID <= 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var existing model.WalletAccountHold
	if err := tx.Where("account_id = ? AND state = ?", accountID, model.WalletHoldStateActive).First(&existing).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	tiered, err := hasTieredGroupTx(tx, remainingGroupIDs)
	if err != nil {
		return nil, err
	}
	if !tiered {
		return releaseAccountHoldTx(tx, accountID, actorUserID, idemKey, note, now)
	}
	return updateAccountHoldGroupsTx(tx, accountID, remainingGroupIDs, actorUserID, idemKey, note, now)
}

// SettleUsageByGroupTx settles actual traffic consumed on a specific group using the account's
// immutable allocation price snapshot, refunding (hold_price - tier_price) immediately.
// Strict no-op if the account has no active wallet hold.
func SettleUsageByGroupTx(
	tx *gorm.DB,
	accountID int,
	groupID int,
	consumedBytes int64,
	idemKey string,
	note string,
	now time.Time,
) (*SettleUsageOutput, error) {
	if !walletTablesReady(tx) || accountID <= 0 || groupID <= 0 || consumedBytes <= 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var hold model.WalletAccountHold
	if err := tx.Where("account_id = ? AND state = ?", accountID, model.WalletHoldStateActive).First(&hold).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var g model.ClientGroup
	if err := tx.First(&g, groupID).Error; err != nil {
		return nil, err
	}
	if g.TierID == nil || *g.TierID <= 0 {
		return nil, nil
	}
	return settleUsageTx(tx, SettleUsageInput{
		AccountID:      accountID,
		GroupID:        groupID,
		TierID:         *g.TierID,
		ConsumedBytes:  consumedBytes,
		IdempotencyKey: idemKey,
		Note:           note,
		Now:            now,
	})
}

func holdForAccountTx(tx *gorm.DB, in HoldForAccountInput) (*model.WalletAccountHold, []model.WalletCreditBatch, error) {
	var hold model.WalletAccountHold
	var autoActivated []model.WalletCreditBatch

	var existing model.WalletLedger
	if err := tx.Where("idempotency_key = ?", in.IdempotencyKey).First(&existing).Error; err == nil {
		err2 := tx.Where("account_id = ?", in.AccountID).First(&hold).Error
		return &hold, nil, err2
	}

	tiers, priceMap, maxPrice, primaryTierID, effDown, effUp, err := resolveTiersFromGroupIDsForOwnerTx(tx, in.OwnerUserID, in.GroupIDs)
	if err != nil {
		return nil, nil, err
	}
	act, err := ExpireAndAutoActivateBatchesTx(tx, in.OwnerUserID, in.Now)
	if err != nil {
		return nil, nil, err
	}
	autoActivated = append(autoActivated, act...)

	w, err := GetOrCreateOwnerWalletTx(tx, in.OwnerUserID)
	if err != nil {
		return nil, nil, err
	}
	if w.MaxClients > 0 {
		var cnt int64
		if err := tx.Model(&model.WalletAccountHold{}).
			Where("owner_user_id = ? AND state = ?", in.OwnerUserID, model.WalletHoldStateActive).
			Count(&cnt).Error; err != nil {
			return nil, nil, err
		}
		if int(cnt) >= w.MaxClients {
			return nil, nil, ErrWalletMaxClientsReached
		}
	}
	if err := checkTierClientLimitsTx(tx, tiers, 0); err != nil {
		return nil, nil, err
	}
	holdAmount, holdRem := calcProRatedBig(in.AllocatedBytes, maxPrice, 0)
	if err := checkSpendCapsTx(tx, w, holdAmount, in.Now); err != nil {
		return nil, nil, err
	}
	if w.AvailableBalance < holdAmount {
		return nil, nil, ErrInsufficientWalletFunds
	}
	act2, err := consumeBatchesFIFOTx(tx, in.OwnerUserID, holdAmount, in.Now)
	if err != nil {
		return nil, nil, err
	}
	autoActivated = append(autoActivated, act2...)

	snapshotBytes, _ := json.Marshal(priceMap)
	w.AvailableBalance -= holdAmount
	w.HeldBalance += holdAmount
	if err := tx.Save(w).Error; err != nil {
		return nil, nil, err
	}
	var prior model.WalletAccountHold
	priorErr := tx.Where("account_id = ?", in.AccountID).First(&prior).Error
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
		CreatedAt:       in.Now,
		UpdatedAt:       in.Now,
	}
	if priorErr == nil {
		hold.ID = prior.ID
		hold.SettledAmount = prior.SettledAmount
		hold.RefundedAmount = prior.RefundedAmount
		hold.ReleasedAmount = prior.ReleasedAmount
		hold.ConsumedBytes = prior.ConsumedBytes
		hold.CreatedAt = prior.CreatedAt
		if err := tx.Save(&hold).Error; err != nil {
			return nil, nil, err
		}
	} else {
		if err := tx.Create(&hold).Error; err != nil {
			return nil, nil, err
		}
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
		CreatedAt:      in.Now,
	}
	if err := tx.Create(&entry).Error; err != nil {
		return nil, nil, err
	}
	return &hold, autoActivated, nil
}

func settleUsageTx(tx *gorm.DB, in SettleUsageInput) (*SettleUsageOutput, error) {
	settleKey := in.IdempotencyKey + ":settle"
	var existing model.WalletLedger
	if err := tx.Where("idempotency_key = ?", settleKey).First(&existing).Error; err == nil {
		return &SettleUsageOutput{
			SettledAmount: -existing.Amount,
			TierPriceGiB:  existing.TierPriceGiB,
			HoldPriceGiB:  existing.HoldPriceGiB,
		}, nil
	}
	var hold model.WalletAccountHold
	if err := tx.Where("account_id = ?", in.AccountID).First(&hold).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrWalletHoldNotFound
		}
		return nil, err
	}
	if hold.State != model.WalletHoldStateActive {
		return nil, ErrWalletHoldReleased
	}
	priceMap := map[string]int64{}
	if err := json.Unmarshal([]byte(hold.TierPricesJSON), &priceMap); err != nil {
		return nil, err
	}
	tierPrice, ok := priceMap[strconv.Itoa(in.TierID)]
	if !ok {
		return nil, ErrWalletTierNotFound
	}
	w, err := GetOrCreateOwnerWalletTx(tx, hold.OwnerUserID)
	if err != nil {
		return nil, err
	}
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
		return nil, err
	}
	w.HeldBalance -= holdChunk
	w.TotalSpent += settleAmt
	w.AvailableBalance += refundAmt
	w.TotalHoldRefunded += refundAmt
	if err := tx.Save(w).Error; err != nil {
		return nil, err
	}
	if refundAmt > 0 {
		if err := restoreToActiveBatchTx(tx, hold.OwnerUserID, refundAmt, in.Now); err != nil {
			return nil, err
		}
	}
	if err := tx.Create(&model.WalletLedger{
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
		CreatedAt:      in.Now,
	}).Error; err != nil {
		return nil, err
	}
	if refundAmt > 0 {
		if err := tx.Create(&model.WalletLedger{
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
			CreatedAt:      in.Now,
		}).Error; err != nil {
			return nil, err
		}
	}
	return &SettleUsageOutput{
		SettledAmount:  settleAmt,
		RefundedAmount: refundAmt,
		HoldChunk:      holdChunk,
		TierPriceGiB:   tierPrice,
		HoldPriceGiB:   hold.HoldPricePerGiB,
	}, nil
}

func updateAccountHoldGroupsTx(tx *gorm.DB, accountID int, newGroupIDs []int, actorUserID int, idemKey, note string, now time.Time) (*model.WalletAccountHold, error) {
	var hold model.WalletAccountHold
	var existing model.WalletLedger
	if err := tx.Where("idempotency_key = ?", idemKey).First(&existing).Error; err == nil {
		err2 := tx.Where("account_id = ?", accountID).First(&hold).Error
		return &hold, err2
	}
	if err := tx.Where("account_id = ?", accountID).First(&hold).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrWalletHoldNotFound
		}
		return nil, err
	}
	if hold.State != model.WalletHoldStateActive {
		return nil, ErrWalletHoldReleased
	}
	tiers, newPriceMap, newMax, newPrimary, effDown, effUp, err := resolveTiersFromGroupIDsForOwnerTx(tx, hold.OwnerUserID, newGroupIDs)
	if err != nil {
		return nil, err
	}
	if err := checkTierClientLimitsTx(tx, tiers, accountID); err != nil {
		return nil, err
	}
	remBytes := hold.AllocatedBytes - hold.ConsumedBytes
	if remBytes < 0 {
		remBytes = 0
	}
	oldMax := hold.HoldPricePerGiB
	w, err := GetOrCreateOwnerWalletTx(tx, hold.OwnerUserID)
	if err != nil {
		return nil, err
	}
	snapBytes, _ := json.Marshal(newPriceMap)
	if newMax > oldMax {
		deltaHold, _ := calcProRatedBig(remBytes, newMax-oldMax, 0)
		if err := checkSpendCapsTx(tx, w, deltaHold, now); err != nil {
			return nil, err
		}
		if w.AvailableBalance < deltaHold {
			return nil, ErrInsufficientWalletFunds
		}
		if _, err := consumeBatchesFIFOTx(tx, hold.OwnerUserID, deltaHold, now); err != nil {
			return nil, err
		}
		w.AvailableBalance -= deltaHold
		w.HeldBalance += deltaHold
		hold.HeldAmount += deltaHold
		if err := tx.Save(w).Error; err != nil {
			return nil, err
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
			return nil, err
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
			return nil, err
		}
		if err := restoreToActiveBatchTx(tx, hold.OwnerUserID, deltaRelease, now); err != nil {
			return nil, err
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
			return nil, err
		}
	}
	hold.HoldPricePerGiB = newMax
	hold.PrimaryTierID = newPrimary
	hold.TierPricesJSON = string(snapBytes)
	hold.MaxDownloadKbps = effDown
	hold.MaxUploadKbps = effUp
	if err := tx.Save(&hold).Error; err != nil {
		return nil, err
	}
	return &hold, nil
}

func releaseAccountHoldTx(tx *gorm.DB, accountID, actorUserID int, idemKey, note string, now time.Time) (*model.WalletAccountHold, error) {
	var hold model.WalletAccountHold
	var existing model.WalletLedger
	if err := tx.Where("idempotency_key = ?", idemKey).First(&existing).Error; err == nil {
		err2 := tx.Where("account_id = ?", accountID).First(&hold).Error
		return &hold, err2
	}
	if err := tx.Where("account_id = ?", accountID).First(&hold).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrWalletHoldNotFound
		}
		return nil, err
	}
	if hold.State == model.WalletHoldStateReleased {
		return &hold, nil
	}
	w, err := GetOrCreateOwnerWalletTx(tx, hold.OwnerUserID)
	if err != nil {
		return nil, err
	}
	releaseAmt := hold.HeldAmount
	hold.HeldAmount = 0
	hold.ReleasedAmount += releaseAmt
	hold.State = model.WalletHoldStateReleased
	if err := tx.Save(&hold).Error; err != nil {
		return nil, err
	}
	w.HeldBalance -= releaseAmt
	if w.HeldBalance < 0 {
		w.HeldBalance = 0
	}
	w.AvailableBalance += releaseAmt
	if err := tx.Save(w).Error; err != nil {
		return nil, err
	}
	if err := restoreToActiveBatchTx(tx, hold.OwnerUserID, releaseAmt, now); err != nil {
		return nil, err
	}
	if err := tx.Create(&model.WalletLedger{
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
	}).Error; err != nil {
		return nil, err
	}
	return &hold, nil
}
