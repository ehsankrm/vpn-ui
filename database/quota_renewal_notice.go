package database

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ClaimNextQuotaRenewalNotice atomically claims one pending notice. It changes
// the state to unknown BEFORE any external request, so a process crash cannot
// cause an automatic duplicate delivery on restart.
func ClaimNextQuotaRenewalNotice(db *gorm.DB, attemptedAt int64) (*model.QuotaRenewalNotice, error) {
	if db == nil {
		return nil, errors.New("quota renewal notice database is unavailable")
	}
	if attemptedAt <= 0 {
		attemptedAt = time.Now().Unix()
	}
	var notice model.QuotaRenewalNotice
	claimed := false
	err := db.Transaction(func(tx *gorm.DB) error {
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("state = ?", model.QuotaNoticePending).
			Order("created_at ASC").Order("id ASC").First(&notice).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		result := tx.Model(&model.QuotaRenewalNotice{}).
			Where("id = ? AND state = ?", notice.Id, model.QuotaNoticePending).
			Updates(map[string]any{"state": model.QuotaNoticeUnknown, "attempted_at": attemptedAt})
		if result.Error != nil {
			return result.Error
		}
		claimed = result.RowsAffected == 1
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("claim quota renewal notice: %w", err)
	}
	if !claimed {
		return nil, nil
	}
	notice.State = model.QuotaNoticeUnknown
	notice.AttemptedAt = attemptedAt
	return &notice, nil
}

// MarkQuotaRenewalNoticeSent records a confirmed Telegram success. It only
// transitions an already-claimed (unknown) row and cannot resurrect pending work.
func MarkQuotaRenewalNoticeSent(db *gorm.DB, noticeID int, sentAt int64) error {
	if db == nil || noticeID <= 0 {
		return errors.New("invalid quota renewal notice identity")
	}
	if sentAt <= 0 {
		sentAt = time.Now().Unix()
	}
	result := db.Model(&model.QuotaRenewalNotice{}).
		Where("id = ? AND state = ?", noticeID, model.QuotaNoticeUnknown).
		Updates(map[string]any{"state": model.QuotaNoticeSent, "sent_at": sentAt, "last_error": ""})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("quota renewal notice is not in an attempted state")
	}
	return nil
}

// RecordQuotaRenewalNoticeError records an ambiguous delivery outcome. The
// state intentionally remains unknown and is never picked up by the worker again.
func RecordQuotaRenewalNoticeError(db *gorm.DB, noticeID int, message string) error {
	if db == nil || noticeID <= 0 {
		return errors.New("invalid quota renewal notice identity")
	}
	message = strings.TrimSpace(message)
	if len(message) > 1000 {
		message = message[:1000]
	}
	result := db.Model(&model.QuotaRenewalNotice{}).
		Where("id = ? AND state = ?", noticeID, model.QuotaNoticeUnknown).
		Update("last_error", message)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("quota renewal notice is not in an attempted state")
	}
	return nil
}
