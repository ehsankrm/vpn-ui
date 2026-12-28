package service

import (
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

type PaymentReminder struct {
	ID      int64  `json:"id"`
	Email   string `json:"email"`
	Comment string `json:"comment,omitempty"`
	Kind    string `json:"kind"`
	At      int64  `json:"at"`
	Owner   string `json:"owner,omitempty"`
	Actor   string `json:"actor,omitempty"`
	Enable  bool   `json:"enable"`
}

func pendingPayments(user *model.User) *gorm.DB {
	return database.GetDB().Table("panel_payment_reminders p").
		Joins("JOIN accounts a ON a.id=p.account_id").
		Where("p.confirmed_at=0 AND p.actor_id=? AND p.revision >= (SELECT payment_reminder_start_revision FROM users WHERE id=?)", user.Id, user.Id)
}

func (ActivityService) PendingPayments(user *model.User, before int64) ([]PaymentReminder, error) {
	rows := []PaymentReminder{}
	if !user.Can(model.PermAccessInbounds) || !user.PaymentReminders {
		return rows, nil
	}
	query := pendingPayments(user).
		Joins("LEFT JOIN client_traffics t ON LOWER(TRIM(t.email))=LOWER(TRIM(a.email))").
		Select("p.revision AS id, a.email, a.comment, p.kind, p.at, (COALESCE(t.enable,a.enable) AND NOT a.representative_blocked) AS enable, " +
			database.AccountOwnerNameSQL + " AS owner, (SELECT username FROM users WHERE id=p.actor_id) AS actor")
	if before > 0 {
		query = query.Where("p.revision < ?", before)
	}
	err := query.Order("p.revision DESC").Limit(ActivityPageSize + 1).Scan(&rows).Error
	return rows, err
}

func (ActivityService) SetPaymentReminders(user *model.User, enabled bool) error {
	if !user.Can(model.PermAccessInbounds) {
		return gorm.ErrRecordNotFound
	}
	return database.GetDB().Exec(`UPDATE users SET payment_reminders=?,
		payment_reminder_start_revision=CASE WHEN ? AND payment_reminder_start_revision=0
			THEN MAX((SELECT COALESCE(MAX(id),0) FROM account_events), (SELECT COALESCE(MAX(revision),0) FROM panel_payment_reminders))+1 ELSE payment_reminder_start_revision END
		WHERE id=?`, enabled, enabled, user.Id).Error
}

func (ActivityService) resolvePayment(user *model.User, revision int64, status string) error {
	if !user.Can(model.PermAccessInbounds) || revision <= 0 {
		return gorm.ErrRecordNotFound
	}
	if status != "paid" && status != "free" {
		status = "paid"
	}
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		// Authorize and confirm the exact displayed revision in one write, so an
		// newer billable change cannot be approved from a stale tab.
		result := tx.Exec(`UPDATE panel_payment_reminders
			SET confirmed_at=?, confirmed_by=?, status=? WHERE revision=? AND confirmed_at=0 AND actor_id=?
			AND EXISTS (SELECT 1 FROM users WHERE id=? AND enable AND payment_reminders AND ? >= payment_reminder_start_revision)`,
			time.Now().UnixMilli(), user.Id, status, revision, user.Id, user.Id, revision)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return tx.Exec(`UPDATE account_events SET payment_status=? WHERE id=?`, status, revision).Error
	})
}

func (a ActivityService) ConfirmPayment(user *model.User, revision int64) error {
	return a.resolvePayment(user, revision, "paid")
}

func (a ActivityService) MarkPaymentFree(user *model.User, revision int64) error {
	return a.resolvePayment(user, revision, "free")
}
