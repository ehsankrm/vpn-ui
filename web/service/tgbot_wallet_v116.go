package service

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"
)

// ErrTelegramForbidden is returned when a non-authorized operator (e.g., Admin/Reseller/Sub-Reseller)
// tries to execute a Super Admin or cross-branch Telegram command/callback.
var ErrTelegramForbidden = errors.New("forbidden: insufficient permission for this telegram action")

// WalletAlertThresholds defines default alert triggers for reseller/sub-reseller wallets.
type WalletAlertThresholds struct {
	LowBalance      int64
	ExpiryDays      []int // e.g., 7, 3, 1
	MaxClientPct    int   // e.g., 85
}

// DefaultWalletAlertThresholds returns standard v1.1.6 thresholds.
func DefaultWalletAlertThresholds() WalletAlertThresholds {
	return WalletAlertThresholds{
		LowBalance:   100000,
		ExpiryDays:   []int{7, 3, 1},
		MaxClientPct: 85,
	}
}

// EvaluateWalletAlerts inspects an owner's wallet and active/queued batches and returns
// human-readable warning messages (low balance, near expiry 7d/3d/24h, 85%/100% max_clients).
func EvaluateWalletAlerts(ownerUserID int, th WalletAlertThresholds, now time.Time) ([]string, error) {
	db := database.GetDB()
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	var w model.OwnerWallet
	if err := db.Where("owner_user_id = ?", ownerUserID).First(&w).Error; err != nil {
		return nil, err
	}
	var alerts []string
	if th.LowBalance > 0 && w.AvailableBalance < th.LowBalance {
		alerts = append(alerts, fmt.Sprintf("LOW_BALANCE: available=%d %s (< %d)", w.AvailableBalance, w.Currency, th.LowBalance))
	}
	// Check active batches expiry.
	var batches []model.WalletCreditBatch
	if err := db.Where("owner_user_id = ? AND state = ? AND expires_at IS NOT NULL", ownerUserID, "active").Find(&batches).Error; err == nil {
		for _, b := range batches {
			if b.ExpiresAt == nil {
				continue
			}
			hours := b.ExpiresAt.Sub(now).Hours()
			switch {
			case hours > 0 && hours <= 24:
				alerts = append(alerts, fmt.Sprintf("EXPIRY_24H: batch #%d expires in %.0fh", b.ID, hours))
			case hours > 24 && hours <= 72:
				alerts = append(alerts, fmt.Sprintf("EXPIRY_3D: batch #%d expires in %.1fd", b.ID, hours/24))
			case hours > 72 && hours <= 168:
				alerts = append(alerts, fmt.Sprintf("EXPIRY_7D: batch #%d expires in %.1fd", b.ID, hours/24))
			}
		}
	}
	// Check active account count vs MaxClients.
	if w.MaxClients > 0 {
		var count int64
		db.Model(&model.Account{}).Where("owner_admin_id = ? AND enable = ?", ownerUserID, true).Count(&count)
		pct := int((count * 100) / int64(w.MaxClients))
		if pct >= 100 {
			alerts = append(alerts, fmt.Sprintf("MAX_CLIENTS_100: %d/%d", count, w.MaxClients))
		} else if th.MaxClientPct > 0 && pct >= th.MaxClientPct {
			alerts = append(alerts, fmt.Sprintf("MAX_CLIENTS_85: %d/%d (%d%%)", count, w.MaxClients, pct))
		}
	}
	return alerts, nil
}

// TopupApprovalKeyboard returns the 3-button inline keyboard for Super Admin Telegram approvals:
// Approve (active), Approve (queued reserve), Reject.
func TopupApprovalKeyboard(requestID int) *telego.InlineKeyboardMarkup {
	return tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton("✅ تأیید (فعال)").WithCallbackData(fmt.Sprintf("wallet_topup_approve_active:%d", requestID)),
			tu.InlineKeyboardButton("⏳ تأیید (رزرو در صف)").WithCallbackData(fmt.Sprintf("wallet_topup_approve_queued:%d", requestID)),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton("❌ رد").WithCallbackData(fmt.Sprintf("wallet_topup_reject:%d", requestID)),
		),
	)
}

// HandleTopupApprovalAction processes a Super Admin Telegram callback for WalletTopupRequest.
// Strictly fail-closed: rejects any non-SuperAdmin actor with ErrTelegramForbidden.
func HandleTopupApprovalAction(actor *model.User, requestID int, action string) (*model.WalletTopupRequest, error) {
	if actor == nil || !actor.Enable || !actor.IsSuperAdmin {
		return nil, ErrTelegramForbidden
	}
	db := database.GetDB()
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	now := time.Now().UTC()
	switch action {
	case "approve_active":
		req, _, err := database.ApproveTopupRequest(db, requestID, actor.Id, "active", now)
		return req, err
	case "approve_queued":
		req, _, err := database.ApproveTopupRequest(db, requestID, actor.Id, "queued", now)
		return req, err
	case "reject":
		return database.RejectTopupRequest(db, requestID, actor.Id, "rejected via telegram", now)
	default:
		return nil, fmt.Errorf("unknown topup action: %s", action)
	}
}

// FormatWalletCommandText formats the `/wallet` Telegram command output strictly scoped to `actor`
// (or `targetOwnerID` if Super Admin or direct parent of that sub-reseller).
func FormatWalletCommandText(actor *model.User, targetOwnerID int) (string, error) {
	if actor == nil || !actor.Enable {
		return "", ErrTelegramForbidden
	}
	db := database.GetDB()
	if db == nil {
		return "", errors.New("database unavailable")
	}
	if targetOwnerID <= 0 {
		targetOwnerID = actor.Id
	}
	if targetOwnerID != actor.Id && !actor.IsSuperAdmin {
		// Sub-reseller isolation: only direct parent may inspect a child's wallet.
		var child model.OwnerWallet
		if err := db.Where("owner_user_id = ? AND parent_user_id = ?", targetOwnerID, actor.Id).First(&child).Error; err != nil {
			return "", ErrTelegramForbidden
		}
	}
	var w model.OwnerWallet
	if err := db.Where("owner_user_id = ?", targetOwnerID).First(&w).Error; err != nil {
		return fmt.Sprintf("💼 کیف پول (#%d): هنوز فعال نشده است.", targetOwnerID), nil
	}
	var queuedCount int64
	var queuedTotal int64
	var queued []model.WalletCreditBatch
	db.Where("owner_user_id = ? AND state = ?", targetOwnerID, "queued").Find(&queued)
	queuedCount = int64(len(queued))
	for _, b := range queued {
		queuedTotal += b.Amount
	}
	var activeClients int64
	db.Model(&model.Account{}).Where("owner_admin_id = ? AND enable = ?", targetOwnerID, true).Count(&activeClients)
	maxStr := "∞"
	if w.MaxClients > 0 {
		maxStr = fmt.Sprintf("%d", w.MaxClients)
	}
	return fmt.Sprintf(
		"💼 کیف پول (#%d)\n• موجودی آزاد: %d %s\n• رزروشده (Hold): %d %s\n• مصرف قطعی: %d %s\n• برگشتی از Hold: %d %s\n• بسته رزرو در صف: %d (%d %s)\n• ظرفیت اکانت: %d / %s",
		w.OwnerUserID,
		w.AvailableBalance, w.Currency,
		w.HeldBalance, w.Currency,
		w.TotalSpent, w.Currency,
		w.TotalHoldRefunded, w.Currency,
		queuedCount, queuedTotal, w.Currency,
		activeClients, maxStr,
	), nil
}

// FormatResellersCommandText formats the `/resellers` Telegram command output.
// Super Admin sees all resellers; Admin/Reseller/Sub-Reseller sees ONLY their direct children.
func FormatResellersCommandText(actor *model.User) (string, error) {
	if actor == nil || !actor.Enable {
		return "", ErrTelegramForbidden
	}
	db := database.GetDB()
	if db == nil {
		return "", errors.New("database unavailable")
	}
	var rows []model.OwnerWallet
	q := db.Model(&model.OwnerWallet{}).Order("owner_user_id asc")
	if !actor.IsSuperAdmin {
		q = q.Where("parent_user_id = ?", actor.Id)
	}
	if err := q.Find(&rows).Error; err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "👥 زیرنماینده‌ای در شاخه شما ثبت نشده است.", nil
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("👥 لیست زیرنماینده‌ها (%d):\n", len(rows)))
	for _, r := range rows {
		sb.WriteString(fmt.Sprintf("• #%d | depth=%d | free=%d %s | hold=%d | maxClients=%d\n",
			r.OwnerUserID, r.ResellerDepth, r.AvailableBalance, r.Currency, r.HeldBalance, r.MaxClients))
	}
	return strings.TrimSpace(sb.String()), nil
}

// FormatServiceHealthAlert builds a concise protocol downtime or wallet settlement error message.
func FormatServiceHealthAlert(serviceName string, detail string) string {
	return fmt.Sprintf("🚨 هشدار سرویس (%s): %s", strings.TrimSpace(serviceName), strings.TrimSpace(detail))
}

// FormatBatchActivatedAlert builds the Telegram message sent on atomic queued -> active Auto-Renewal.
func FormatBatchActivatedAlert(ownerUserID, batchID int, amount int64, currency string, expiresAt *time.Time) string {
	exp := "نامحدود"
	if expiresAt != nil {
		exp = expiresAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	return fmt.Sprintf(
		"♻️ بسته رزرو فعال شد (Auto-Renewal)\n• مالک: #%d\n• بسته: #%d\n• مبلغ: %d %s\n• انقضا: %s",
		ownerUserID, batchID, amount, currency, exp,
	)
}
