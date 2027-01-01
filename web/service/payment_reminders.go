package service

import (
	"math"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"gorm.io/gorm"
)

const (
	DefaultUnpaidCutoffGB = 1.0
	bytesPerGiB           = 1073741824.0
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

// ApplyUnpaidCutoff saves the unpaid-payment auto-disable limit for an account.
// When resetBase is true (manual renew) or when the rule is newly enabled, the
// current traffic total is snapshotted as unpaid_cutoff_base_bytes so the quota
// threshold measures usage accrued after this point.
func ApplyUnpaidCutoff(email string, enabled bool, gb float64, resetBase bool) error {
	key := strings.ToLower(strings.TrimSpace(email))
	if key == "" {
		return nil
	}
	if math.IsNaN(gb) || math.IsInf(gb, 0) || gb <= 0 {
		gb = DefaultUnpaidCutoffGB
	}
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		var row struct {
			ID      int
			Enabled bool
			Up      int64
			Down    int64
		}
		err := tx.Table("accounts a").
			Select("a.id, a.unpaid_cutoff_enabled AS enabled, COALESCE(t.up,0) AS up, COALESCE(t.down,0) AS down").
			Joins("LEFT JOIN client_traffics t ON LOWER(TRIM(t.email))=LOWER(TRIM(a.email))").
			Where("LOWER(TRIM(a.email)) = ?", key).
			Take(&row).Error
		if err != nil {
			if err == gorm.ErrRecordNotFound {
				return nil
			}
			return err
		}
		updates := map[string]any{
			"unpaid_cutoff_enabled": enabled,
			"unpaid_cutoff_gb":      gb,
		}
		if enabled && (resetBase || !row.Enabled) {
			updates["unpaid_cutoff_base_bytes"] = row.Up + row.Down
		}
		return tx.Table("accounts").Where("id = ?", row.ID).Updates(updates).Error
	})
}

// EnforceUnpaidPaymentCutoffs disables any enabled account that has an
// unconfirmed pending payment (neither confirmed paid nor marked free) and has
// consumed at least unpaid_cutoff_gb GiB since its cutoff baseline.
func EnforceUnpaidPaymentCutoffs() (bool, error) {
	db := database.GetDB()
	if db == nil {
		return false, nil
	}
	var candidates []struct {
		ID        int
		Email     string
		LimitGB   float64
		BaseBytes int64
		UsedBytes int64
	}
	err := db.Table("accounts a").
		Select("a.id, a.email, a.unpaid_cutoff_gb AS limit_gb, COALESCE(a.unpaid_cutoff_base_bytes,0) AS base_bytes, COALESCE(t.up,0)+COALESCE(t.down,0) AS used_bytes").
		Joins("LEFT JOIN client_traffics t ON LOWER(TRIM(t.email))=LOWER(TRIM(a.email))").
		Where("a.unpaid_cutoff_enabled = ? AND a.unpaid_cutoff_gb > 0 AND (a.enable = ? OR COALESCE(t.enable, ?) = ?)", true, true, false, true).
		Where("EXISTS (SELECT 1 FROM panel_payment_reminders p WHERE p.account_id = a.id AND p.confirmed_at = 0)").
		Scan(&candidates).Error
	if err != nil {
		return false, err
	}
	needRestart := false
	for _, c := range candidates {
		limitBytes := int64(c.LimitGB * bytesPerGiB)
		if limitBytes <= 0 {
			continue
		}
		if c.UsedBytes-c.BaseBytes < limitBytes {
			continue
		}
		txErr := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Table("accounts").Where("id = ?", c.ID).Update("enable", false).Error; err != nil {
				return err
			}
			key := strings.ToLower(strings.TrimSpace(c.Email))
			if err := tx.Table("client_traffics").Where("LOWER(TRIM(email)) = ?", key).Update("enable", false).Error; err != nil {
				return err
			}
			return nil
		})
		if txErr != nil {
			logger.Warning("failed to enforce unpaid cutoff for", c.Email, ":", txErr)
			continue
		}
		logger.Warning("disabled client", c.Email, "due to unconfirmed pending payment exceeding", c.LimitGB, "GB limit")
		needRestart = true
	}
	return needRestart, nil
}
