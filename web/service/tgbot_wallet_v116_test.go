package service

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func initTgWalletTestDB(t *testing.T) {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "tg_wallet.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
}

func TestTgbotWalletAlertsAndSubResellerRBAC(t *testing.T) {
	initTgWalletTestDB(t)
	db := database.GetDB()

	super := &model.User{Id: 1, Username: "owner", Enable: true, IsSuperAdmin: true}
	parent := &model.User{Id: 10, Username: "parent", Enable: true, IsSuperAdmin: false}
	child := &model.User{Id: 11, Username: "child", Enable: true, IsSuperAdmin: false}
	other := &model.User{Id: 12, Username: "other", Enable: true, IsSuperAdmin: false}

	now := time.Now().UTC()
	exp := now.Add(48 * time.Hour)
	for _, w := range []model.OwnerWallet{
		{OwnerUserID: 10, ParentUserID: 0, ResellerDepth: 0, AvailableBalance: 50000, Currency: "IRT", MaxClients: 2},
		{OwnerUserID: 11, ParentUserID: 10, ResellerDepth: 1, AvailableBalance: 200000, Currency: "IRT", MaxClients: 5},
		{OwnerUserID: 12, ParentUserID: 0, ResellerDepth: 0, AvailableBalance: 900000, Currency: "IRT", MaxClients: 5},
	} {
		if err := db.Create(&w).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.WalletCreditBatch{
		OwnerUserID: 10, Amount: 50000, RemainingAmount: 50000, DurationDays: 7, State: "active", ExpiresAt: &exp,
	}).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.Create(&model.Account{
			Email:        "p" + string(rune('a'+i)) + "@ex.com",
			OwnerAdminID: 10,
			Enable:       true,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	// Alerts: low balance step (50,000) + <2d expiry + 100% max_clients.
	alerts, err := EvaluateWalletAlerts(10, DefaultWalletAlertThresholds(), now)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(alerts, "\n")
	for _, want := range []string{"LOW_BALANCE_50000", "EXPIRY_2D", "MAX_CLIENTS_100"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected alert %s in:\n%s", want, joined)
		}
	}

	// Topup request RBAC: non-super-admin MUST be rejected.
	req, err := database.CreateTopupRequest(db, 10, 500000, 30, "TRK-1", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, actor := range []*model.User{parent, child, other} {
		if _, err := HandleTopupApprovalAction(actor, req.ID, "approve_active"); !errors.Is(err, ErrTelegramForbidden) {
			t.Fatalf("expected ErrTelegramForbidden for user %d, got %v", actor.Id, err)
		}
	}
	if _, err := HandleTopupApprovalAction(super, req.ID, "approve_queued"); err != nil {
		t.Fatalf("expected Super Admin approval to succeed, got %v", err)
	}

	// /wallet Owner Isolation & Sub-Reseller Parity.
	if _, err := FormatWalletCommandText(child, 12); !errors.Is(err, ErrTelegramForbidden) {
		t.Fatalf("expected cross-branch /wallet denial for child, got %v", err)
	}
	if _, err := FormatWalletCommandText(parent, 12); !errors.Is(err, ErrTelegramForbidden) {
		t.Fatalf("expected cross-branch /wallet denial for parent, got %v", err)
	}
	childView, err := FormatWalletCommandText(parent, 11)
	if err != nil || !strings.Contains(childView, "#11") {
		t.Fatalf("expected parent to view direct child wallet, got %q err=%v", childView, err)
	}

	// /resellers isolation.
	parentList, err := FormatResellersCommandText(parent)
	if err != nil || !strings.Contains(parentList, "#11") || strings.Contains(parentList, "#12") {
		t.Fatalf("unexpected /resellers output for parent: %q err=%v", parentList, err)
	}
	kb := TopupApprovalKeyboard(req.ID)
	if len(kb.InlineKeyboard) != 2 || len(kb.InlineKeyboard[0]) != 2 || len(kb.InlineKeyboard[1]) != 1 {
		t.Fatalf("expected 3-button inline keyboard (2+1), got %+v", kb.InlineKeyboard)
	}
}
