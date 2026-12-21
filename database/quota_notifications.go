package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrQuotaNotificationAccessDenied = errors.New("quota notifications: access denied")

type QuotaAlertSettingInput struct {
	OwnerUserID            int   `json:"ownerUserId"`
	VolumeAlertEnabled     bool  `json:"volumeAlertEnabled"`
	VolumeThresholdBytes   int64 `json:"volumeThresholdBytes"`
	ExpiryAlertEnabled     bool  `json:"expiryAlertEnabled"`
	ExpiryThresholdSeconds int64 `json:"expiryThresholdSeconds"`
}

func EffectiveQuotaAlertSetting(db *gorm.DB, ownerUserID int) model.QuotaAlertSetting {
	def := model.QuotaAlertSetting{
		OwnerUserID:            ownerUserID,
		VolumeAlertEnabled:     true,
		VolumeThresholdBytes:   model.DefaultQuotaVolumeThresholdBytes,
		ExpiryAlertEnabled:     true,
		ExpiryThresholdSeconds: model.DefaultQuotaExpiryThresholdSecs,
	}
	if db == nil || !db.Migrator().HasTable(&model.QuotaAlertSetting{}) {
		return def
	}
	var global model.QuotaAlertSetting
	if err := db.Where("owner_user_id = ?", 0).First(&global).Error; err == nil {
		def.VolumeAlertEnabled = global.VolumeAlertEnabled
		def.VolumeThresholdBytes = global.VolumeThresholdBytes
		def.ExpiryAlertEnabled = global.ExpiryAlertEnabled
		def.ExpiryThresholdSeconds = global.ExpiryThresholdSeconds
	}
	if ownerUserID > 0 {
		var override model.QuotaAlertSetting
		if err := db.Where("owner_user_id = ?", ownerUserID).First(&override).Error; err == nil {
			override.OwnerUserID = ownerUserID
			return override
		}
	}
	return def
}

func GetQuotaAlertSettings(db *gorm.DB, caller *model.User) ([]model.QuotaAlertSetting, error) {
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	if caller == nil || caller.Id <= 0 {
		return nil, ErrQuotaNotificationAccessDenied
	}
	if !db.Migrator().HasTable(&model.QuotaAlertSetting{}) {
		return []model.QuotaAlertSetting{EffectiveQuotaAlertSetting(nil, 0)}, nil
	}
	if !caller.IsSuperAdmin {
		return []model.QuotaAlertSetting{EffectiveQuotaAlertSetting(db, caller.Id)}, nil
	}
	var rows []model.QuotaAlertSetting
	if err := db.Order("owner_user_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	hasGlobal := false
	for _, r := range rows {
		if r.OwnerUserID == 0 {
			hasGlobal = true
			break
		}
	}
	if !hasGlobal {
		rows = append([]model.QuotaAlertSetting{EffectiveQuotaAlertSetting(db, 0)}, rows...)
	}
	return rows, nil
}

func UpsertQuotaAlertSetting(db *gorm.DB, caller *model.User, in QuotaAlertSettingInput) (*model.QuotaAlertSetting, error) {
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	if caller == nil || !caller.IsSuperAdmin {
		return nil, ErrQuotaNotificationAccessDenied
	}
	if in.OwnerUserID < 0 {
		return nil, errors.New("invalid ownerUserId")
	}
	if in.VolumeThresholdBytes < 0 || in.ExpiryThresholdSeconds < 0 {
		return nil, errors.New("thresholds must be non-negative")
	}
	if !db.Migrator().HasTable(&model.QuotaAlertSetting{}) {
		return nil, errors.New("quota_alert_settings table unavailable")
	}
	now := time.Now().Unix()
	var existing model.QuotaAlertSetting
	err := db.Where("owner_user_id = ?", in.OwnerUserID).First(&existing).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return nil, err
	}
	if err == gorm.ErrRecordNotFound {
		rec := model.QuotaAlertSetting{
			OwnerUserID:            in.OwnerUserID,
			VolumeAlertEnabled:     in.VolumeAlertEnabled,
			VolumeThresholdBytes:   in.VolumeThresholdBytes,
			ExpiryAlertEnabled:     in.ExpiryAlertEnabled,
			ExpiryThresholdSeconds: in.ExpiryThresholdSeconds,
			UpdatedBy:              caller.Id,
			UpdatedAt:              now,
		}
		if err := db.Create(&rec).Error; err != nil {
			return nil, err
		}
		return &rec, nil
	}
	if err := db.Model(&model.QuotaAlertSetting{}).Where("id = ?", existing.Id).Updates(map[string]any{
		"volume_alert_enabled":     in.VolumeAlertEnabled,
		"volume_threshold_bytes":   in.VolumeThresholdBytes,
		"expiry_alert_enabled":     in.ExpiryAlertEnabled,
		"expiry_threshold_seconds": in.ExpiryThresholdSeconds,
		"updated_by":               caller.Id,
		"updated_at":               now,
	}).Error; err != nil {
		return nil, err
	}
	_ = db.First(&existing, existing.Id).Error
	return &existing, nil
}

func resolveOwnerTelegramID(db *gorm.DB, ownerUserID int) int64 {
	if db == nil || ownerUserID <= 0 || !db.Migrator().HasTable(&model.TelegramManager{}) {
		return 0
	}
	var mgr model.TelegramManager
	if err := db.Where("user_id = ? AND telegram_id > 0", ownerUserID).First(&mgr).Error; err == nil && mgr.TelegramID != nil && *mgr.TelegramID > 0 {
		return *mgr.TelegramID
	}
	return 0
}

// EnqueueQuotaNotification durably records a notification once per IdempotencyKey.
func EnqueueQuotaNotification(db *gorm.DB, rec model.QuotaNotification) (*model.QuotaNotification, bool, error) {
	if db == nil || strings.TrimSpace(rec.IdempotencyKey) == "" || !db.Migrator().HasTable(&model.QuotaNotification{}) {
		return nil, false, nil
	}
	now := time.Now().Unix()
	if rec.State == "" {
		rec.State = model.QuotaNotificationPending
	}
	if rec.CreatedAt == 0 {
		rec.CreatedAt = now
	}
	if rec.UpdatedAt == 0 {
		rec.UpdatedAt = now
	}
	if rec.RecipientTelegramID == 0 && rec.OwnerUserID > 0 {
		rec.RecipientTelegramID = resolveOwnerTelegramID(db, rec.OwnerUserID)
	}
	res := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "idempotency_key"}},
		DoNothing: true,
	}).Create(&rec)
	if res.Error != nil {
		return nil, false, res.Error
	}
	return &rec, res.RowsAffected == 1, nil
}

// EnqueueQuotaEventNotification builds and enqueues an idempotent notification
// for any of the 7 required quota lifecycle events.
func EnqueueQuotaEventNotification(db *gorm.DB, eventType string, quotaID int, quotaName string, ownerUserID int, idempotencySuffix, title, message string) (bool, error) {
	key := fmt.Sprintf("%s:%d:%s", strings.TrimSpace(eventType), quotaID, strings.TrimSpace(idempotencySuffix))
	_, inserted, err := EnqueueQuotaNotification(db, model.QuotaNotification{
		IdempotencyKey: key,
		EventType:      eventType,
		OwnerUserID:    ownerUserID,
		QuotaID:        quotaID,
		QuotaName:      quotaName,
		Title:          title,
		Message:        message,
	})
	return inserted, err
}

// EvaluateQuotaThresholdAlerts inspects real quota balances and expiry timestamps
// against configured thresholds and enqueues idempotent volume/expiry alerts.
func EvaluateQuotaThresholdAlerts(db *gorm.DB, nowUnix int64) (int, error) {
	if db == nil || !db.Migrator().HasTable(&model.Quota{}) || !db.Migrator().HasTable(&model.QuotaNotification{}) {
		return 0, nil
	}
	if nowUnix <= 0 {
		nowUnix = time.Now().Unix()
	}
	dash, err := GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 1)
	if err != nil {
		return 0, err
	}
	enqueued := 0
	for _, row := range dash.Quotas {
		if row.State != model.QuotaStateActive {
			continue
		}
		cfg := EffectiveQuotaAlertSetting(db, row.OwnerUserID)
		if cfg.VolumeAlertEnabled && cfg.VolumeThresholdBytes > 0 && row.TotalBalanceBytes <= cfg.VolumeThresholdBytes {
			msg := fmt.Sprintf("سهمیه: %s (#%d)\nمالک: %s\nمانده کل واقعی: %.2f GiB\nمانده آزاد: %.2f GiB\nتعداد کلاینت: %d / %d",
				row.Name, row.QuotaID, row.OwnerUsername,
				float64(row.TotalBalanceBytes)/(1<<30),
				float64(row.UnallocatedBalanceBytes)/(1<<30),
				row.ClientCount, row.MaxClients)
			suffix := fmt.Sprintf("thr-%d", cfg.VolumeThresholdBytes)
			inserted, enqueueErr := EnqueueQuotaEventNotification(db, model.QuotaAlertEventVolumeLow, row.QuotaID, row.Name, row.OwnerUserID, suffix, "هشدار نزدیک‌شدن به اتمام حجم سهمیه", msg)
			if enqueueErr != nil {
				return enqueued, fmt.Errorf("enqueue volume alert for quota %d: %w", row.QuotaID, enqueueErr)
			}
			if inserted {
				enqueued++
			}
		}
		if cfg.ExpiryAlertEnabled && cfg.ExpiryThresholdSeconds > 0 && row.ExpiresAt > nowUnix && (row.ExpiresAt-nowUnix) <= cfg.ExpiryThresholdSeconds {
			remHours := float64(row.ExpiresAt-nowUnix) / 3600.0
			msg := fmt.Sprintf("سهمیه: %s (#%d)\nمالک: %s\nزمان باقی‌مانده: %.1f ساعت\nمانده کل واقعی: %.2f GiB\nتمدید خودکار: %v",
				row.Name, row.QuotaID, row.OwnerUsername,
				remHours,
				float64(row.TotalBalanceBytes)/(1<<30),
				row.AutoRenewEnabled)
			suffix := fmt.Sprintf("exp-%d-thr-%d", row.ExpiresAt, cfg.ExpiryThresholdSeconds)
			inserted, enqueueErr := EnqueueQuotaEventNotification(db, model.QuotaAlertEventExpirySoon, row.QuotaID, row.Name, row.OwnerUserID, suffix, "هشدار نزدیک‌شدن به پایان اعتبار زمانی سهمیه", msg)
			if enqueueErr != nil {
				return enqueued, fmt.Errorf("enqueue expiry alert for quota %d: %w", row.QuotaID, enqueueErr)
			}
			if inserted {
				enqueued++
			}
		}
	}
	return enqueued, nil
}

func ListQuotaNotifications(db *gorm.DB, caller *model.User, ownerIDFilter int, stateFilter string, limit, before int) ([]model.QuotaNotification, error) {
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	if caller == nil || caller.Id <= 0 {
		return nil, ErrQuotaNotificationAccessDenied
	}
	if !caller.IsSuperAdmin {
		if ownerIDFilter > 0 && ownerIDFilter != caller.Id {
			return nil, ErrQuotaNotificationAccessDenied
		}
		ownerIDFilter = caller.Id
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if !db.Migrator().HasTable(&model.QuotaNotification{}) {
		return []model.QuotaNotification{}, nil
	}
	q := db.Model(&model.QuotaNotification{})
	if ownerIDFilter > 0 {
		q = q.Where("owner_user_id = ?", ownerIDFilter)
	}
	if s := strings.TrimSpace(stateFilter); s != "" && s != "all" {
		q = q.Where("state = ?", s)
	}
	if before > 0 {
		q = q.Where("id < ?", before)
	}
	var rows []model.QuotaNotification
	if err := q.Order("id DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// RetryQuotaNotification marks a failed notification back to pending without
// re-executing any financial or renewal operation.
func RetryQuotaNotification(db *gorm.DB, caller *model.User, id int) error {
	if db == nil {
		return errors.New("database unavailable")
	}
	if caller == nil || caller.Id <= 0 {
		return ErrQuotaNotificationAccessDenied
	}
	if id <= 0 {
		return errors.New("invalid notification id")
	}
	var row model.QuotaNotification
	if err := db.First(&row, id).Error; err != nil {
		return err
	}
	if !caller.IsSuperAdmin && row.OwnerUserID != caller.Id {
		return ErrQuotaNotificationAccessDenied
	}
	if row.State == model.QuotaNotificationSent || row.State == model.QuotaNotificationSending {
		return errors.New("notification already sent or in progress")
	}
	return db.Model(&model.QuotaNotification{}).Where("id = ?", id).Updates(map[string]any{
		"state":      model.QuotaNotificationPending,
		"updated_at": time.Now().Unix(),
	}).Error
}

var ErrAmbiguousNotificationDelivery = errors.New("ambiguous notification delivery outcome")

// RecoverStaleSendingQuotaNotifications transitions any outbox records left in
// 'sending' state (e.g. after a process crash/restart) older than maxAge to
// 'unknown' so they are never blindly auto-resent and require manual review/resend.
func RecoverStaleSendingQuotaNotifications(db *gorm.DB, maxAge time.Duration) (int64, error) {
	if db == nil || !db.Migrator().HasTable(&model.QuotaNotification{}) {
		return 0, nil
	}
	now := time.Now().Unix()
	cutoff := now
	if maxAge > 0 {
		cutoff = now - int64(maxAge.Seconds())
	}
	res := db.Model(&model.QuotaNotification{}).
		Where("state = ? AND updated_at <= ?", model.QuotaNotificationSending, cutoff).
		Updates(map[string]any{
			"state":      model.QuotaNotificationUnknown,
			"last_error": "delivery interrupted while sending; manual verification required",
			"updated_at": now,
		})
	return res.RowsAffected, res.Error
}

// DispatchPendingQuotaNotifications claims pending notifications atomically and
// delivers them via sendFn. Ambiguous/timeout errors transition to 'unknown'
// (manual resend only); definite pre-send errors transition to 'failed'.
func DispatchPendingQuotaNotifications(db *gorm.DB, limit int, sendFn func(model.QuotaNotification) error) (sentCount, failedCount int, err error) {
	if db == nil || sendFn == nil || !db.Migrator().HasTable(&model.QuotaNotification{}) {
		return 0, 0, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var pending []model.QuotaNotification
	if err := db.Where("state = ?", model.QuotaNotificationPending).Order("id ASC").Limit(limit).Find(&pending).Error; err != nil {
		return 0, 0, err
	}
	for _, n := range pending {
		now := time.Now().Unix()
		claim := db.Model(&model.QuotaNotification{}).
			Where("id = ? AND state = ?", n.Id, model.QuotaNotificationPending).
			Updates(map[string]any{
				"state":      model.QuotaNotificationSending,
				"updated_at": now,
			})
		if claim.Error != nil {
			return sentCount, failedCount, claim.Error
		}
		if claim.RowsAffected != 1 {
			continue
		}
		if n.RecipientTelegramID <= 0 {
			n.RecipientTelegramID = resolveOwnerTelegramID(db, n.OwnerUserID)
		}
		if n.RecipientTelegramID <= 0 {
			_ = db.Model(&model.QuotaNotification{}).Where("id = ?", n.Id).Updates(map[string]any{
				"state":       model.QuotaNotificationFailed,
				"retry_count": n.RetryCount + 1,
				"last_error":  "recipient telegram id is not configured",
				"updated_at":  now,
			}).Error
			failedCount++
			continue
		}
		if sendErr := sendFn(n); sendErr != nil {
			nextState := model.QuotaNotificationFailed
			if errors.Is(sendErr, ErrAmbiguousNotificationDelivery) || errors.Is(sendErr, context.DeadlineExceeded) {
				nextState = model.QuotaNotificationUnknown
			}
			_ = db.Model(&model.QuotaNotification{}).Where("id = ?", n.Id).Updates(map[string]any{
				"state":       nextState,
				"retry_count": n.RetryCount + 1,
				"last_error":  sendErr.Error(),
				"updated_at":  now,
			}).Error
			failedCount++
			continue
		}
		if err := db.Model(&model.QuotaNotification{}).Where("id = ?", n.Id).Updates(map[string]any{
			"state":                 model.QuotaNotificationSent,
			"recipient_telegram_id": n.RecipientTelegramID,
			"sent_at":               now,
			"last_error":            "",
			"updated_at":            now,
		}).Error; err != nil {
			return sentCount, failedCount, err
		}
		sentCount++
	}
	return sentCount, failedCount, nil
}
