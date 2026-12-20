package database

import (
	"errors"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

const QuotaAllocationPeriodSuspended = "period_suspended"

var ErrQuotaPeriodLimitExceeded = errors.New("quota period limit exceeded")

// ResolveQuotaTimeLocation resolves the panel's configured timeLocation setting,
// falling back to time.Local when unset or "Local".
func ResolveQuotaTimeLocation(tx *gorm.DB) *time.Location {
	if tx != nil && tx.Migrator().HasTable(&model.Setting{}) {
		var s model.Setting
		if err := tx.Where("key = ?", "timeLocation").First(&s).Error; err == nil {
			val := s.Value
			if val != "" && val != "Local" {
				if loc, lerr := time.LoadLocation(val); lerr == nil && loc != nil {
					return loc
				}
			}
		}
	}
	return time.Local
}

// QuotaPeriodBoundaries returns the Unix start timestamps for the current day,
// month, and year containing nowUnix in loc.
func QuotaPeriodBoundaries(nowUnix int64, loc *time.Location) (dayStart, monthStart, yearStart int64) {
	if loc == nil {
		loc = time.Local
	}
	if nowUnix <= 0 {
		nowUnix = time.Now().Unix()
	}
	t := time.Unix(nowUnix, 0).In(loc)
	dayStart = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc).Unix()
	monthStart = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc).Unix()
	yearStart = time.Date(t.Year(), time.January, 1, 0, 0, 0, 0, loc).Unix()
	return dayStart, monthStart, yearStart
}

// GetQuotaPeriodUsageTx computes persisted daily, monthly, and yearly usage for
// quotaID from existing immutable usage_debit ledger entries without creating
// duplicate ledger records or double-counting volume.
func GetQuotaPeriodUsageTx(tx *gorm.DB, quotaID int, nowUnix int64) (dailyUsed, monthlyUsed, yearlyUsed int64, err error) {
	if tx == nil || quotaID <= 0 || !tx.Migrator().HasTable(&model.QuotaLedgerEntry{}) {
		return 0, 0, 0, nil
	}
	loc := ResolveQuotaTimeLocation(tx)
	dayStart, monthStart, yearStart := QuotaPeriodBoundaries(nowUnix, loc)

	sumSince := func(since int64) (int64, error) {
		var total int64
		err := tx.Model(&model.QuotaLedgerEntry{}).
			Select("COALESCE(SUM(-delta_bytes), 0)").
			Where("quota_id = ? AND entry_type IN ? AND delta_bytes < 0 AND created_at >= ?", quotaID, []string{"usage_debit", "usage"}, since).
			Scan(&total).Error
		return total, err
	}

	if dailyUsed, err = sumSince(dayStart); err != nil {
		return 0, 0, 0, err
	}
	if monthlyUsed, err = sumSince(monthStart); err != nil {
		return 0, 0, 0, err
	}
	if yearlyUsed, err = sumSince(yearStart); err != nil {
		return 0, 0, 0, err
	}
	return dailyUsed, monthlyUsed, yearlyUsed, nil
}

// CheckQuotaPeriodLimitsTx checks whether qt has reached or exceeded any enabled
// DailyLimitBytes, MonthlyLimitBytes, or YearlyLimitBytes for the current period.
func CheckQuotaPeriodLimitsTx(tx *gorm.DB, qt *model.Quota, nowUnix int64) (exceededPeriod string, used, limit int64, err error) {
	if tx == nil || qt == nil || (qt.DailyLimitBytes <= 0 && qt.MonthlyLimitBytes <= 0 && qt.YearlyLimitBytes <= 0) {
		return "", 0, 0, nil
	}
	dailyUsed, monthlyUsed, yearlyUsed, err := GetQuotaPeriodUsageTx(tx, qt.Id, nowUnix)
	if err != nil {
		return "", 0, 0, err
	}
	if qt.DailyLimitBytes > 0 && dailyUsed >= qt.DailyLimitBytes {
		return "daily", dailyUsed, qt.DailyLimitBytes, nil
	}
	if qt.MonthlyLimitBytes > 0 && monthlyUsed >= qt.MonthlyLimitBytes {
		return "monthly", monthlyUsed, qt.MonthlyLimitBytes, nil
	}
	if qt.YearlyLimitBytes > 0 && yearlyUsed >= qt.YearlyLimitBytes {
		return "yearly", yearlyUsed, qt.YearlyLimitBytes, nil
	}
	return "", 0, 0, nil
}

// ReconcileQuotaPeriodLimitsTx suspends active allocations when a period limit is
// reached and automatically restores period_suspended allocations when the period
// resets or the limit is raised.
func ReconcileQuotaPeriodLimitsTx(tx *gorm.DB, quotaID int, nowUnix int64) (bool, error) {
	if tx == nil || quotaID <= 0 || !tx.Migrator().HasTable(&model.Quota{}) {
		return false, nil
	}
	var qt model.Quota
	if err := tx.First(&qt, quotaID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	period, _, _, err := CheckQuotaPeriodLimitsTx(tx, &qt, nowUnix)
	if err != nil {
		return false, err
	}
	if nowUnix <= 0 {
		nowUnix = time.Now().Unix()
	}
	if period != "" {
		if err := tx.Model(&model.QuotaAllocation{}).
			Where("quota_id = ? AND state = ?", quotaID, model.QuotaAllocationActive).
			Updates(map[string]any{
				"state":      QuotaAllocationPeriodSuspended,
				"updated_at": nowUnix,
			}).Error; err != nil {
			return false, err
		}
		return true, nil
	}
	if err := tx.Model(&model.QuotaAllocation{}).
		Where("quota_id = ? AND state = ?", quotaID, QuotaAllocationPeriodSuspended).
		Updates(map[string]any{
			"state":      model.QuotaAllocationActive,
			"updated_at": nowUnix,
		}).Error; err != nil {
		return false, err
	}
	return false, nil
}

// ReconcileAllQuotaPeriodLimitsTx reconciles all active quotas that have
// DailyLimitBytes, MonthlyLimitBytes, or YearlyLimitBytes configured so period
// rollovers automatically restore period_suspended allocations.
func ReconcileAllQuotaPeriodLimitsTx(db *gorm.DB, nowUnix int64) error {
	if db == nil || !db.Migrator().HasTable(&model.Quota{}) {
		return nil
	}
	var quotaIDs []int
	if err := db.Model(&model.Quota{}).
		Where("state = ? AND (daily_limit_bytes > 0 OR monthly_limit_bytes > 0 OR yearly_limit_bytes > 0)", model.QuotaStateActive).
		Pluck("id", &quotaIDs).Error; err != nil {
		return err
	}
	for _, qid := range quotaIDs {
		if _, err := ReconcileQuotaPeriodLimitsTx(db, qid, nowUnix); err != nil {
			return err
		}
	}
	return nil
}

// ListPeriodSuspendedAccountEmails returns distinct normalized emails for
// accounts that have a period_suspended allocation and no remaining active allocation.
func ListPeriodSuspendedAccountEmails(db *gorm.DB) ([]string, error) {
	if db == nil || !db.Migrator().HasTable(&model.QuotaAllocation{}) {
		return nil, nil
	}
	var suspended []string
	if err := db.Model(&model.QuotaAllocation{}).
		Distinct("LOWER(TRIM(account_email))").
		Where("state = ? AND TRIM(account_email) != ''", QuotaAllocationPeriodSuspended).
		Pluck("LOWER(TRIM(account_email))", &suspended).Error; err != nil {
		return nil, err
	}
	if len(suspended) == 0 {
		return nil, nil
	}
	var active []string
	if err := db.Model(&model.QuotaAllocation{}).
		Distinct("LOWER(TRIM(account_email))").
		Where("state = ? AND LOWER(TRIM(account_email)) IN ?", model.QuotaAllocationActive, suspended).
		Pluck("LOWER(TRIM(account_email))", &active).Error; err != nil {
		return nil, err
	}
	activeSet := make(map[string]bool, len(active))
	for _, e := range active {
		activeSet[e] = true
	}
	out := make([]string, 0, len(suspended))
	for _, e := range suspended {
		if !activeSet[e] {
			out = append(out, e)
		}
	}
	return out, nil
}
