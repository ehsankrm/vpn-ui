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

func TestResellerPendingTopupRequestsFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if err := database.InitDB(filepath.Join(t.TempDir(), "wallet_reseller_topup.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	defer database.CloseDB()

	parent := &model.User{Username: "parent_reseller", Enable: true, IsReseller: true}
	child := &model.User{Username: "child_sub", Enable: true, IsReseller: true}
	other := &model.User{Username: "other_reseller", Enable: true, IsReseller: true}
	if err := db.Create(parent).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(child).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(other).Error; err != nil {
		t.Fatal(err)
	}

	if err := db.Create(&model.OwnerWallet{OwnerUserID: parent.Id, Currency: "USD", AvailableBalance: 0}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.OwnerWallet{OwnerUserID: child.Id, ParentUserID: parent.Id, Currency: "USD"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.OwnerWallet{OwnerUserID: other.Id, Currency: "USD"}).Error; err != nil {
		t.Fatal(err)
	}

	// Fund parent with 1000 cents ($10.00)
	if _, _, err := database.TopupWalletBatch(db, database.TopupWalletBatchInput{
		OwnerUserID:    parent.Id,
		Amount:         1000,
		DurationDays:   30,
		Mode:           model.WalletBatchStateActive,
		ActorUserID:    1,
		IdempotencyKey: "seed-parent",
		Now:            time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	childReqActive, err := database.CreateTopupRequest(db, child.Id, 300, 10, "TRK-1", "need credit")
	if err != nil {
		t.Fatal(err)
	}
	childReqQueued, err := database.CreateTopupRequest(db, child.Id, 200, 10, "TRK-2", "queue credit")
	if err != nil {
		t.Fatal(err)
	}
	childReqReject, err := database.CreateTopupRequest(db, child.Id, 100, 5, "TRK-3", "reject me")
	if err != nil {
		t.Fatal(err)
	}
	parentOwnReq, err := database.CreateTopupRequest(db, parent.Id, 500, 15, "TRK-OWN", "for owner")
	if err != nil {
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

	// 1. Parent lists requests: sees child requests (isIncoming=true) and own (isIncoming=false)
	pr := newRouter(parent)
	w := httptest.NewRecorder()
	pr.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panel/api/wallet/topup-requests", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status: %d body=%s", w.Code, w.Body.String())
	}
	var listResp struct {
		Success bool `json:"success"`
		Obj     []struct {
			ID            int    `json:"id"`
			OwnerUserID   int    `json:"ownerUserId"`
			OwnerUsername string `json:"ownerUsername"`
			Currency      string `json:"currency"`
			IsIncoming    bool   `json:"isIncoming"`
		} `json:"obj"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil || !listResp.Success {
		t.Fatalf("list decode failed: %v body=%s", err, w.Body.String())
	}
	if len(listResp.Obj) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(listResp.Obj))
	}
	for _, r := range listResp.Obj {
		if r.ID == parentOwnReq.ID && r.IsIncoming {
			t.Fatalf("parent's own request must have isIncoming=false")
		}
		if r.OwnerUserID == child.Id && (!r.IsIncoming || r.OwnerUsername != "child_sub" || r.Currency != "USD") {
			t.Fatalf("unexpected child req DTO: %+v", r)
		}
	}

	// 2. Parent cannot approve own request -> 403
	w = httptest.NewRecorder()
	pr.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/panel/api/wallet/topup-requests/%d/approve", parentOwnReq.ID), nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for self-approve, got %d body=%s", w.Code, w.Body.String())
	}

	// 3. Unrelated reseller cannot approve or reject child's request -> 403
	or := newRouter(other)
	w = httptest.NewRecorder()
	or.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/panel/api/wallet/topup-requests/%d/approve", childReqActive.ID), nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unrelated reseller approve, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	or.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/panel/api/wallet/topup-requests/%d/reject", childReqReject.ID), nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unrelated reseller reject, got %d", w.Code)
	}

	// 4. Parent approves childReqActive (active mode) -> parent=700, child=300
	bodyActive, _ := json.Marshal(map[string]string{"mode": "active"})
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/panel/api/wallet/topup-requests/%d/approve", childReqActive.ID), bytes.NewReader(bodyActive))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	pr.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"success":true`)) {
		t.Fatalf("expected active approve success, got %d body=%s", w.Code, w.Body.String())
	}

	// 5. Parent approves childReqQueued (queued mode) -> parent=500, child available stays 300, queued batch=200
	bodyQueued, _ := json.Marshal(map[string]string{"mode": "queued"})
	req = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/panel/api/wallet/topup-requests/%d/approve", childReqQueued.ID), bytes.NewReader(bodyQueued))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	pr.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"success":true`)) {
		t.Fatalf("expected queued approve success, got %d body=%s", w.Code, w.Body.String())
	}

	var pw, cw model.OwnerWallet
	db.Where("owner_user_id = ?", parent.Id).First(&pw)
	db.Where("owner_user_id = ?", child.Id).First(&cw)
	if pw.AvailableBalance != 500 || cw.AvailableBalance != 300 {
		t.Fatalf("unexpected balances after active+queued: parent=%d child=%d", pw.AvailableBalance, cw.AvailableBalance)
	}

	// 6. Parent rejects childReqReject
	w = httptest.NewRecorder()
	pr.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/panel/api/wallet/topup-requests/%d/reject", childReqReject.ID), nil))
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"success":true`)) {
		t.Fatalf("expected reject success, got %d body=%s", w.Code, w.Body.String())
	}
	var rejReq model.WalletTopupRequest
	db.First(&rejReq, childReqReject.ID)
	if rejReq.State != model.WalletTopupStateRejected || rejReq.ReviewedBy != parent.Id {
		t.Fatalf("unexpected rejected request state: %+v", rejReq)
	}
}
