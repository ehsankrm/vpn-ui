package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestWalletAdjustAuthorizationAndParentRefund(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if err := database.InitDB(filepath.Join(t.TempDir(), "wallet_adjust.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	defer database.CloseDB()

	parent := &model.User{Username: "parent_r", Enable: true, IsReseller: true}
	child := &model.User{Username: "child_r", Enable: true, IsReseller: true}
	other := &model.User{Username: "other_r", Enable: true, IsReseller: true}
	creditAdmin := &model.User{Username: "credit_admin", Enable: true, Permissions: model.PermManageCredits}
	plainAdmin := &model.User{Username: "plain_admin", Enable: true, Permissions: model.PermManageResellers}
	for _, u := range []*model.User{parent, child, other, creditAdmin, plainAdmin} {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}

	if err := db.Create(&model.OwnerWallet{OwnerUserID: parent.Id, Currency: "IRT"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.OwnerWallet{OwnerUserID: child.Id, ParentUserID: parent.Id, Currency: "IRT"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.OwnerWallet{OwnerUserID: other.Id, Currency: "IRT"}).Error; err != nil {
		t.Fatal(err)
	}

	// Fund parent with 1,000,000 IRT and transfer 1,000,000 to child (mistake: meant 100,000).
	now := time.Now().UTC()
	if _, _, err := database.TopupWalletBatch(db, database.TopupWalletBatchInput{
		OwnerUserID: parent.Id, Amount: 1000000, DurationDays: 30, Mode: model.WalletBatchStateActive,
		ActorUserID: 1, IdempotencyKey: "seed-p", Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.TransferWalletCredit(db, database.TransferWalletCreditInput{
		ParentUserID: parent.Id, ChildUserID: child.Id, Amount: 1000000, DurationDays: 10,
		ActorUserID: parent.Id, ActorIsOwner: false, IdempotencyKey: "seed-tr", Now: now,
	}); err != nil {
		t.Fatal(err)
	}

	newRouter := func(user *model.User) *gin.Engine {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("LOGIN_USER_ROW", user)
			c.Next()
		})
		api := r.Group("/panel/api")
		registerWalletRoutes(api)
		return r
	}
	postAdjust := func(r *gin.Engine, targetID int, delta int64, note string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"delta": delta, "note": note})
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/panel/api/wallet/owners/%d/adjust", targetID), bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 1. Plain admin without PermManageCredits -> 403
	if w := postAdjust(newRouter(plainAdmin), child.Id, -100000, "nope"); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for plainAdmin, got %d body=%s", w.Code, w.Body.String())
	}

	// 2. Unrelated reseller -> 403
	if w := postAdjust(newRouter(other), child.Id, -100000, "nope"); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unrelated reseller, got %d body=%s", w.Code, w.Body.String())
	}

	// 3. Parent cannot adjust own wallet -> 403
	if w := postAdjust(newRouter(parent), parent.Id, 100000, "nope"); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for self adjust, got %d body=%s", w.Code, w.Body.String())
	}

	// 4. Parent deducts 900,000 from child -> refunded atomically to parent (parent=900,000, child=100,000)
	if w := postAdjust(newRouter(parent), child.Id, -900000, "fix extra zero"); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"success":true`)) {
		t.Fatalf("expected parent deduct+refund success, got %d body=%s", w.Code, w.Body.String())
	}
	var pw, cw model.OwnerWallet
	db.Where("owner_user_id = ?", parent.Id).First(&pw)
	db.Where("owner_user_id = ?", child.Id).First(&cw)
	if pw.AvailableBalance != 900000 || cw.AvailableBalance != 100000 {
		t.Fatalf("unexpected balances after deduct+refund: parent=%d child=%d", pw.AvailableBalance, cw.AvailableBalance)
	}

	// 5. Parent adds 50,000 back to child -> transferred from parent (parent=850,000, child=150,000)
	if w := postAdjust(newRouter(parent), child.Id, 50000, "add back"); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"success":true`)) {
		t.Fatalf("expected parent add success, got %d body=%s", w.Code, w.Body.String())
	}
	db.Where("owner_user_id = ?", parent.Id).First(&pw)
	db.Where("owner_user_id = ?", child.Id).First(&cw)
	if pw.AvailableBalance != 850000 || cw.AvailableBalance != 150000 {
		t.Fatalf("unexpected balances after parent add: parent=%d child=%d", pw.AvailableBalance, cw.AvailableBalance)
	}

	// 6. Delegated admin WITH PermManageCredits can add/deduct reseller credit directly
	if w := postAdjust(newRouter(creditAdmin), child.Id, -50000, "admin adjust"); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"success":true`)) {
		t.Fatalf("expected creditAdmin adjust success, got %d body=%s", w.Code, w.Body.String())
	}
	db.Where("owner_user_id = ?", child.Id).First(&cw)
	if cw.AvailableBalance != 100000 {
		t.Fatalf("expected child balance 100000 after creditAdmin adjust, got %d", cw.AvailableBalance)
	}
}
