package service

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

type ClientThresholdRow struct {
	ID         int    `json:"id"`
	Email      string `json:"email"`
	Comment    string `json:"comment,omitempty"`
	Remaining  int64  `json:"remaining"`
	ExpiryTime int64  `json:"expiryTime,omitempty"`
}

const (
	lowQuotaRemainingSQL         = "t.total-COALESCE(t.up,0)-COALESCE(t.down,0)"
	defaultLowQuotaThresholdGB   = 1.0
	defaultLowValidityDays       = 1
	activityLowQuotaKeyPrefix    = "activityLowQuotaGB:"
	activityLowValidityKeyPrefix = "activityLowValidityDays:"
)

func readThresholdSetting(key string) (string, bool) {
	db := database.GetDB()
	if db == nil {
		return "", false
	}
	var s model.Setting
	if err := db.Where("key = ?", key).First(&s).Error; err != nil {
		return "", false
	}
	val := strings.TrimSpace(s.Value)
	return val, val != ""
}

// GetActivityThresholds returns the effective low-quota (GiB) and low-validity (days)
// thresholds for userID, falling back to global (userID=0) and then to 1 GiB / 1 day.
func GetActivityThresholds(userID int) (lowQuotaGB float64, lowValidityDays int) {
	lowQuotaGB = defaultLowQuotaThresholdGB
	lowValidityDays = defaultLowValidityDays
	for _, k := range []string{fmt.Sprintf("%s%d", activityLowQuotaKeyPrefix, userID), activityLowQuotaKeyPrefix + "0"} {
		if raw, ok := readThresholdSetting(k); ok {
			if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0.1 && v <= 10000 {
				lowQuotaGB = v
				break
			}
		}
	}
	for _, k := range []string{fmt.Sprintf("%s%d", activityLowValidityKeyPrefix, userID), activityLowValidityKeyPrefix + "0"} {
		if raw, ok := readThresholdSetting(k); ok {
			if v, err := strconv.Atoi(raw); err == nil && v >= 1 && v <= 365 {
				lowValidityDays = v
				break
			}
		}
	}
	return lowQuotaGB, lowValidityDays
}

// SetActivityThresholds persists lowQuotaGB (0.1..10000) and lowValidityDays (1..365)
// for userID (0 = global default for admins/resellers).
func SetActivityThresholds(userID int, lowQuotaGB float64, lowValidityDays int) error {
	if userID < 0 {
		return fmt.Errorf("invalid user id")
	}
	if lowQuotaGB < 0.1 || lowQuotaGB > 10000 {
		return fmt.Errorf("lowQuotaGB must be between 0.1 and 10000")
	}
	if lowValidityDays < 1 || lowValidityDays > 365 {
		return fmt.Errorf("lowValidityDays must be between 1 and 365")
	}
	db := database.GetDB()
	rows := []model.Setting{
		{Key: fmt.Sprintf("%s%d", activityLowQuotaKeyPrefix, userID), Value: strconv.FormatFloat(lowQuotaGB, 'f', -1, 64)},
		{Key: fmt.Sprintf("%s%d", activityLowValidityKeyPrefix, userID), Value: strconv.Itoa(lowValidityDays)},
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for _, r := range rows {
			res := tx.Model(&model.Setting{}).Where("key = ?", r.Key).Update("value", r.Value)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				if err := tx.Create(&r).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func lowQuotaClients(user *model.User) *gorm.DB {
	gb, _ := GetActivityThresholds(user.Id)
	return scopeThresholdClients(lowQuotaQueryBytes(time.Now(), int64(gb*(1<<30))), user)
}

func lowQuotaQuery(now time.Time) *gorm.DB {
	return lowQuotaQueryBytes(now, 1<<30)
}

func lowQuotaQueryBytes(now time.Time, thresholdBytes int64) *gorm.DB {
	if thresholdBytes <= 0 {
		thresholdBytes = 1 << 30
	}
	return database.GetDB().Table("accounts a").
		Joins("JOIN client_traffics t ON LOWER(TRIM(t.email))=LOWER(TRIM(a.email))").
		Where("a.enable AND NOT a.representative_blocked AND t.total>0 AND "+lowQuotaRemainingSQL+">0 AND "+lowQuotaRemainingSQL+"<?", thresholdBytes).
		Where("(t.expiry_time<=0 OR t.expiry_time>?)", now.UnixMilli())
}

const thresholdExpirySQL = "COALESCE(t.expiry_time,a.expiry_time)"

func scopeThresholdClients(query *gorm.DB, user *model.User) *gorm.DB {
	return query.Where(database.ActivityOwnerSQL+"=?", user.Id)
}

func lowValidityClients(user *model.User, now time.Time) *gorm.DB {
	_, days := GetActivityThresholds(user.Id)
	return scopeThresholdClients(lowValidityQueryDuration(now, time.Duration(days)*24*time.Hour), user)
}

func lowValidityQuery(now time.Time) *gorm.DB {
	return lowValidityQueryDuration(now, 24*time.Hour)
}

func lowValidityQueryDuration(now time.Time, within time.Duration) *gorm.DB {
	if within <= 0 {
		within = 24 * time.Hour
	}
	return database.GetDB().Table("accounts a").
		Joins("LEFT JOIN client_traffics t ON LOWER(TRIM(t.email))=LOWER(TRIM(a.email))").
		Where("a.enable AND NOT a.representative_blocked").
		Where(thresholdExpirySQL+">? AND "+thresholdExpirySQL+"<=?", now.UnixMilli(), now.Add(within).UnixMilli()).
		Where("(COALESCE(t.total,a.total_gb)<=0 OR COALESCE(t.total,a.total_gb)>COALESCE(t.up,0)+COALESCE(t.down,0))")
}

func (ActivityService) LowQuotaNotice(user *model.User) (ActivityNotice, error) {
	if !user.Can(model.PermAccessInbounds) || user.LowQuotaNoticesDisabled {
		return ActivityNotice{Names: []string{}}, nil
	}
	return clientThresholdNotice(lowQuotaClients(user), lowQuotaRemainingSQL)
}

func (ActivityService) LowValidityNotice(user *model.User) (ActivityNotice, error) {
	if !user.Can(model.PermAccessInbounds) || user.LowValidityNoticesDisabled {
		return ActivityNotice{Names: []string{}}, nil
	}
	return clientThresholdNotice(lowValidityClients(user, time.Now()), thresholdExpirySQL)
}

func clientThresholdNotice(query *gorm.DB, order string) (ActivityNotice, error) {
	result := ActivityNotice{Names: []string{}}
	if err := query.Session(&gorm.Session{}).Count(&result.Count).Error; err != nil || result.Count == 0 {
		return result, err
	}
	result.Through = 1 // the badge is dismissed for this login, independently of its count
	err := query.Order(order).Limit(8).Pluck("a.email", &result.Names).Error
	return result, err
}

func (ActivityService) LowQuotaClients(user *model.User, before int64) ([]ClientThresholdRow, error) {
	return clientThresholdRows(user, time.Now(), false, before, ActivityPageSize+1)
}

func (ActivityService) LowValidityClients(user *model.User, before int64) ([]ClientThresholdRow, error) {
	return clientThresholdRows(user, time.Now(), true, before, ActivityPageSize+1)
}

// A zero limit exports every matching row in the same order as the panel pages.
func clientThresholdRows(user *model.User, now time.Time, validity bool, before int64, limit int) ([]ClientThresholdRow, error) {
	if !user.Can(model.PermAccessInbounds) {
		return nil, nil
	}
	gb, days := GetActivityThresholds(user.Id)
	query := lowQuotaQueryBytes(now, int64(gb*(1<<30))).Select("a.id,a.email,a.comment," + lowQuotaRemainingSQL + " AS remaining")
	if validity {
		query = lowValidityQueryDuration(now, time.Duration(days)*24*time.Hour).Select("a.id,a.email,a.comment," + thresholdExpirySQL + " AS expiry_time")
	}
	query = scopeThresholdClients(query, user).Order("a.id DESC")
	if before > 0 {
		query = query.Where("a.id<?", before)
	}
	if limit > 0 {
		query = query.Limit(limit)
	}
	var rows []ClientThresholdRow
	err := query.Scan(&rows).Error
	return rows, err
}

func (ActivityService) SetLowQuotaNotices(user *model.User, enabled bool) error {
	return database.GetDB().Model(&model.User{}).Where("id=?", user.Id).UpdateColumn("low_quota_notices_disabled", !enabled).Error
}

func (ActivityService) SetLowValidityNotices(user *model.User, enabled bool) error {
	return database.GetDB().Model(&model.User{}).Where("id=?", user.Id).UpdateColumn("low_validity_notices_disabled", !enabled).Error
}
