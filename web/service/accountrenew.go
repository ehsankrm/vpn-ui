package service

import (
	"errors"
	"math"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/gorm"
)

const maxRenewalDuration = int64(100 * 365 * 24 * 60 * 60 * 1000)

var ErrRenewalDurationUnknown = errors.New("the original package duration is unknown; enter the renewal period in days")

// A deadline alone cannot reveal a legacy customer's original package duration.
// Never derive it from CreatedAt, remaining time, or the automatic-reset setting.
func captureRenewalDuration(next, old *model.Account, entry map[string]any) error {
	if old != nil {
		next.RenewalDuration = old.RenewalDuration
	}
	if value, mentioned := entry["renewalDuration"]; mentioned {
		f, ok := value.(float64)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > float64(maxRenewalDuration) || math.Trunc(f) != f {
			return common.NewError("invalid renewal period")
		}
		next.RenewalDuration = int64(f)
	}
	if next.ExpiryTime == 0 {
		next.RenewalDuration = 0
	} else if next.RenewalDuration == 0 && next.ExpiryTime < 0 && next.Enable && (old == nil || old.Enable) {
		// Unstarted first-use plans encode their full duration. A disabled frozen
		// account encodes only its REMAINING time, so cannot supply a full period.
		if next.ExpiryTime < -maxRenewalDuration {
			return common.NewError("invalid renewal period")
		}
		next.RenewalDuration = -next.ExpiryTime
	}
	return nil
}

func renewalPeriod(account *model.Account, requested *int64) (int64, error) {
	if account.ExpiryTime == 0 {
		if requested != nil && *requested != 0 {
			return 0, common.NewError("an unlimited-time account must keep its unlimited duration")
		}
		return 0, nil
	}
	period := account.RenewalDuration
	if period == 0 && account.ExpiryTime < 0 && account.Enable {
		period = -account.ExpiryTime
	}
	if requested != nil {
		if period > 0 && *requested != period {
			return 0, common.NewError("the package duration changed; refresh the client list before renewing")
		}
		period = *requested
	}
	if period <= 0 {
		return 0, ErrRenewalDurationUnknown
	}
	if period > maxRenewalDuration {
		return 0, common.NewError("invalid renewal period")
	}
	return period, nil
}

// PackageFor resolves the quota and validity for an automatic renewal.
func (plan AutoRenewPlan) PackageFor(account *model.Account) (quota, period int64, err error) {
	quota = account.TotalGB
	if plan.Quota != nil {
		quota = *plan.Quota
	}
	if plan.Duration == nil {
		period, err = renewalPeriod(account, nil)
	} else {
		period = *plan.Duration
	}
	if err == nil && account.FairUse != nil && quota != 0 {
		err = common.NewError("Fair use requires an unlimited automatic renewal package")
	}
	if err == nil && quota == 0 && period == 0 {
		err = common.NewError("automatic renewal requires a quota or expiration")
	}
	return
}

// RenewAccount resets the current period, not the customer's identity or access.
// Ledger, account, membership breakdown and projection commit together. Cumulative
// core/node cursors and lifetime usage remain monotonic for billing and deltas.
func (s *AccountService) RenewAccount(user *model.User, email string, requested *int64) error {
	if user == nil {
		return common.NewError("authentication required")
	}
	err := database.AccountAuditTransaction(database.GetDB(), func(tx *gorm.DB) error {
		account, err := s.GetAccountByEmailTx(tx, email)
		if err != nil {
			return err
		}
		if account == nil {
			return gorm.ErrRecordNotFound
		}
		var traffic xray.ClientTraffic
		if err := tx.Where("LOWER(TRIM(email)) = ?", accountKey(email)).First(&traffic).Error; err != nil {
			return err
		}
		_, err = s.renewAccountTx(tx, user, account, &traffic, requested, time.Now().UnixMilli(), false)
		return err
	}, database.AccountAudit{ActorID: user.Id})
	if err == nil {
		MarkSpeedLimitsDirty()
		RequestAdmissionRefresh()
	}
	return err
}

func (s *AccountService) renewAccountTx(tx *gorm.DB, user *model.User, account *model.Account, traffic *xray.ClientTraffic, requested *int64, now int64, automatic bool) ([]int, error) {
	quota := account.TotalGB
	var period int64
	var err error
	if automatic {
		quota, period, err = (AutoRenewPlan{Quota: account.AutoRenewQuota, Duration: account.AutoRenewDuration}).PackageFor(account)
	} else {
		period, err = renewalPeriod(account, requested)
	}
	if err != nil {
		return nil, err
	}
	expiry := int64(0)
	if period > 0 {
		// A renewal starts a new package even if the old quota ran out early.
		expiry = now + period
	}
	if err := chargeAccountRenewal(tx, user, account, traffic, quota, expiry, now); err != nil {
		return nil, err
	}

	updates := map[string]any{
		"enable": true, "expiry_time": expiry, "renewal_duration": period, "total_gb": quota,
		"last_renewed_at": max(now, account.LastRenewedAt+1), "last_renewal_automatic": automatic,
		"imported_reset_disabled": false, "imported_last_reset_at": now,
	}
	if account.TgID > 0 && account.TelegramConnectedAt > 0 {
		if account.TelegramLowQuotaSentTo != 0 || account.TelegramLowTimeSentTo != 0 {
			quotaThreshold, timeThreshold := telegramWarningLimits(tx)
			warningReset := map[string]any{}
			if quota == 0 || quota > quotaThreshold {
				warningReset["telegram_low_quota_sent_to"] = 0
			}
			if period == 0 || period > timeThreshold {
				warningReset["telegram_low_time_sent_to"] = 0
			}
			if len(warningReset) > 0 {
				warningReset["telegram_low_quota_attempt_at"] = 0
				if err := tx.Table("accounts").Where("id=?", account.Id).UpdateColumns(warningReset).Error; err != nil {
					return nil, err
				}
			}
		}
		notice := model.TelegramRenewalNotice{AccountID: account.Id, TelegramID: account.TgID, Quota: quota, Expiry: expiry, Duration: period, CreatedAt: now}
		if err := tx.Create(&notice).Error; err != nil {
			return nil, err
		}
	}
	if automatic {
		updates["updated_at"] = now
		updates["auto_renew_reserved_at"] = 0
		updates["auto_renew_count"] = gorm.Expr("auto_renew_count + 1")
		updates["auto_renew"] = gorm.Expr("auto_renew_limit = 0 OR auto_renew_count + 1 < auto_renew_limit")
		result := tx.Table("accounts").Where("id=? AND auto_renew AND (auto_renew_limit=0 OR auto_renew_count<auto_renew_limit)", account.Id).
			UpdateColumns(updates)
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected != 1 {
			return nil, gorm.ErrRecordNotFound
		}
	} else if err := tx.Model(account).Updates(updates).Error; err != nil {
		return nil, err
	}
	if err := tx.Model(traffic).Updates(map[string]any{
		"up": 0, "down": 0, "enable": !account.RepresentativeBlocked,
		"expiry_time": expiry, "total": quota,
	}).Error; err != nil {
		return nil, err
	}
	if err := tx.Model(&model.AccountInbound{}).Where("account_id = ?", account.Id).
		Updates(map[string]any{"up": 0, "down": 0}).Error; err != nil {
		return nil, err
	}
	return s.ProjectAccount(tx, account.Id)
}

// Match traffic-reset pricing without a separate reservation/rollback window.
// A days-per-GB seller purchases a full timed package on renewal; granting its
// original full duration for only the consumed bytes would bypass that policy.
func chargeAccountRenewal(tx *gorm.DB, user *model.User, account *model.Account, traffic *xray.ClientTraffic, quota, expiry, now int64) error {
	if user == nil {
		return common.NewError("authentication required")
	}
	if !user.IsReseller {
		return nil
	}
	// A quota-managed allocation is already funded through its owner's named
	// quota lots and ledger. Manual account renewal changes the account's own
	// validity/reset window only; charging the legacy reseller balance as well
	// would bill the same customer through two independent accounting systems.
	if tx.Migrator().HasTable(&model.QuotaAllocation{}) && tx.Migrator().HasTable(&model.Quota{}) {
		var managed int64
		if err := tx.Table("quota_allocations AS qa").
			Joins("JOIN quotas AS q ON q.id = qa.quota_id").
			Where("qa.account_id = ? AND q.owner_user_id = ? AND qa.state <> ?",
				account.Id, user.Id, model.QuotaAllocationReleased).
			Count(&managed).Error; err != nil {
			return err
		}
		if managed > 0 {
			return nil
		}
	}
	var owner model.ResellerClient
	if err := tx.Where("LOWER(TRIM(email)) = ? AND user_id = ?", accountKey(account.Email), user.Id).First(&owner).Error; err != nil {
		return ErrResetNotOwned
	}
	loaded, err := (&ResellerService{}).profileForDB(tx, user.Id)
	if err != nil {
		return err
	}
	profile := *loaded
	if profile.ConsumptionBased {
		// Unlike a plain counter reset, renewal also changes expiry. Validate the
		// ordinary edit limits before applying the reset's billing semantics.
		if _, err := Quote(QuoteInput{Profile: profile, OldTotal: account.TotalGB, NewTotal: quota,
			CurrentExpiry: account.ExpiryTime, RequestedExpiry: &expiry, NowMillis: now}); err != nil {
			return err
		}
	}
	cleared := traffic.Up + traffic.Down
	if !profile.ConsumptionBased && quota != account.TotalGB {
		if quota == 0 && (!profile.Unlimited || owner.ChargedBytes > 0) {
			return ErrUnlimitedAccount
		}
		if minimum := gbToBytes(profile.MinCreateGB); quota < minimum {
			return ErrBelowMinCreate
		}
		// Apply the unused portion of the current reservation to the next
		// package. A smaller renewal never refunds previously charged bytes.
		unusedReservation := max(0, owner.ChargedBytes-max(0, traffic.AllTime-owner.AllTimeBase))
		cleared = max(0, quota-min(unusedReservation, max(0, account.TotalGB-cleared)))
	}
	if !profile.ConsumptionBased && profile.DaysPerGB > 0 {
		cleared = max(cleared, quota)
		allowed := float64(quota) / float64(oneGB) * float64(profile.DaysPerGB) * 86400000
		if (expiry == 0 && account.ExpiryTime != 0) || float64(expiry-now) > allowed {
			return common.NewError("the renewal period exceeds the representative's days-per-GB allowance")
		}
	}
	quote, err := Quote(QuoteInput{Profile: profile, Reset: true, ClearedBytes: cleared,
		OldCharged: owner.ChargedBytes, NewTotal: quota, CurrentExpiry: account.ExpiryTime, NowMillis: now})
	if err != nil {
		return err
	}
	if err := addSpent(tx, user.Id, quote.DeltaSpent); err != nil {
		return err
	}
	return tx.Model(&owner).Update("charged_bytes", quote.NewCharged).Error
}
