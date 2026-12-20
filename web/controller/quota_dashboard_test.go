package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
)

func setupQuotaDashboardRouter(actor *model.User) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if actor != nil {
			c.Set("LOGIN_USER_ROW", actor)
		}
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	registerQuotaDashboardRoutes(r.Group("/panel/api"))
	return r
}

func TestQuotaDashboardRoutesAccessControlAndLedger(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newIdorFixture(t)
	db := database.GetDB()
	now := time.Now().Unix()

	// Unauthenticated request through checkAPIAuth is rejected with 404.
	unauth := gin.New()
	unauth.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("test-secret"))))
	api := unauth.Group("/panel/api", (&APIController{}).checkAPIAuth)
	registerQuotaDashboardRoutes(api)
	for _, path := range []string{
		"/panel/api/quota/dashboard",
		"/panel/api/quota/dashboard/1/ledger",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		unauth.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("unauthenticated %s: status=%d want 404", path, w.Code)
		}
	}

	// Non-super-admin without reseller or PermManageResellers is denied (success=false).
	regularAdmin := &model.User{Id: 99, Username: "regular", IsSuperAdmin: false, IsReseller: false}
	wForbidden := httptest.NewRecorder()
	setupQuotaDashboardRouter(regularAdmin).ServeHTTP(wForbidden, httptest.NewRequest(http.MethodGet, "/panel/api/quota/dashboard", nil))
	var denyResp struct {
		Success bool   `json:"success"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(wForbidden.Body.Bytes(), &denyResp); err != nil || denyResp.Success {
		t.Fatalf("non-reseller admin: expected success=false, got status=%d body=%s", wForbidden.Code, wForbidden.Body.String())
	}

	// Seed SuperAdmin + Reseller users and quotas.
	superAdmin := &model.User{Id: 101, Username: "dash-super", IsSuperAdmin: true, IsPanelOwner: true}
	reseller := &model.User{Id: 102, Username: "dash-reseller", IsReseller: true}
	for _, u := range []*model.User{superAdmin, reseller} {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}

	q1 := model.Quota{Id: 701, OwnerUserID: superAdmin.Id, Name: "Super Pool", GroupID: 1, State: model.QuotaStateActive, CreatedAt: now}
	q2 := model.Quota{Id: 702, OwnerUserID: reseller.Id, Name: "Reseller Pool", GroupID: 2, MaxClients: 5, State: model.QuotaStateActive, CreatedAt: now}
	for _, q := range []model.Quota{q1, q2} {
		if err := db.Create(&q).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.QuotaCreditLot{
		Id: 801, LotKey: "dash-lot-1", QuotaID: q2.Id, OwnerUserID: reseller.Id,
		GrantedBytes: 2000, AvailableBytes: 1500, State: model.QuotaLotAvailable, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "dash-grant-1", OwnerUserID: reseller.Id, QuotaID: q2.Id, CreditLotID: 801,
		EntryType: "lot_grant", DeltaBytes: 2000, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "dash-debit-1", OwnerUserID: reseller.Id, QuotaID: q2.Id,
		EntryType: "usage_debit", DeltaBytes: -500, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Main Admin sees both quotas + Owners summary.
	wSuper := httptest.NewRecorder()
	setupQuotaDashboardRouter(superAdmin).ServeHTTP(wSuper, httptest.NewRequest(http.MethodGet, "/panel/api/quota/dashboard?history=true", nil))
	if wSuper.Code != http.StatusOK {
		t.Fatalf("super admin dashboard status=%d body=%s", wSuper.Code, wSuper.Body.String())
	}
	var superResp struct {
		Success bool                            `json:"success"`
		Obj     database.QuotaDashboardResponse `json:"obj"`
	}
	if err := json.Unmarshal(wSuper.Body.Bytes(), &superResp); err != nil || !superResp.Success {
		t.Fatalf("unmarshal super dashboard: err=%v body=%s", err, wSuper.Body.String())
	}
	if len(superResp.Obj.Quotas) != 2 || len(superResp.Obj.Owners) != 2 {
		t.Fatalf("expected 2 quotas and 2 owners, got quotas=%d owners=%d", len(superResp.Obj.Quotas), len(superResp.Obj.Owners))
	}

	// Reseller sees only its own quota (q2) and cannot query superAdmin's ownerId or q1's ledger.
	wRes := httptest.NewRecorder()
	setupQuotaDashboardRouter(reseller).ServeHTTP(wRes, httptest.NewRequest(http.MethodGet, "/panel/api/quota/dashboard", nil))
	if wRes.Code != http.StatusOK {
		t.Fatalf("reseller dashboard status=%d body=%s", wRes.Code, wRes.Body.String())
	}
	var resResp struct {
		Success bool                            `json:"success"`
		Obj     database.QuotaDashboardResponse `json:"obj"`
	}
	if err := json.Unmarshal(wRes.Body.Bytes(), &resResp); err != nil || len(resResp.Obj.Quotas) != 1 || resResp.Obj.Quotas[0].QuotaID != q2.Id {
		t.Fatalf("unexpected reseller dashboard: err=%v obj=%+v", err, resResp.Obj)
	}
	if !resResp.Obj.Quotas[0].AccountingBalanced || resResp.Obj.Quotas[0].TotalBalanceBytes != 1500 {
		t.Fatalf("expected balanced total=1500, got %+v", resResp.Obj.Quotas[0])
	}

	wCross := httptest.NewRecorder()
	setupQuotaDashboardRouter(reseller).ServeHTTP(wCross, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/panel/api/quota/dashboard?ownerId=%d", superAdmin.Id), nil))
	var crossDeny struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(wCross.Body.Bytes(), &crossDeny); err != nil || crossDeny.Success {
		t.Fatalf("cross-owner dashboard query: expected success=false, got status=%d body=%s", wCross.Code, wCross.Body.String())
	}

	wCrossLedger := httptest.NewRecorder()
	setupQuotaDashboardRouter(reseller).ServeHTTP(wCrossLedger, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/panel/api/quota/dashboard/%d/ledger", q1.Id), nil))
	var crossLedgerDeny struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(wCrossLedger.Body.Bytes(), &crossLedgerDeny); err != nil || crossLedgerDeny.Success {
		t.Fatalf("cross-owner ledger query: expected success=false, got status=%d body=%s", wCrossLedger.Code, wCrossLedger.Body.String())
	}

	// Reseller can paginate its own quota ledger by category.
	wLedger := httptest.NewRecorder()
	setupQuotaDashboardRouter(reseller).ServeHTTP(wLedger, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/panel/api/quota/dashboard/%d/ledger?category=consumption&limit=10", q2.Id), nil))
	if wLedger.Code != http.StatusOK {
		t.Fatalf("reseller ledger status=%d body=%s", wLedger.Code, wLedger.Body.String())
	}
	var ledgerResp struct {
		Success bool                             `json:"success"`
		Obj     database.QuotaLedgerListResponse `json:"obj"`
	}
	if err := json.Unmarshal(wLedger.Body.Bytes(), &ledgerResp); err != nil || len(ledgerResp.Obj.Rows) != 1 || ledgerResp.Obj.Rows[0].DeltaBytes != -500 {
		t.Fatalf("unexpected ledger response: err=%v obj=%+v", err, ledgerResp.Obj)
	}
}

func TestStageGMigrationControllerRequiresOperationKeyAndConfirmApply(t *testing.T) {
	if err := database.InitDB(t.TempDir() + "/stageg_ctrl.db"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	superAdmin := &model.User{Id: 1, Username: "admin", IsSuperAdmin: true, IsPanelOwner: true}
	reseller := &model.User{Id: 2, Username: "reseller", IsReseller: true}

	post := func(u *model.User, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/panel/api/quota/migration/stage-g", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		setupQuotaDashboardRouter(u).ServeHTTP(w, req)
		return w
	}

	// 1. Non-superadmin rejected.
	wDenied := post(reseller, `{"dryRun":true}`)
	var denyResp struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(wDenied.Body.Bytes(), &denyResp); err != nil || denyResp.Success {
		t.Fatalf("expected non-superadmin to be rejected (success=false), got status=%d body=%s", wDenied.Code, wDenied.Body.String())
	}

	// 2. dryRun=false without confirmApply rejected.
	if w := post(superAdmin, `{"dryRun":false,"operationKey":"op-1"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when confirmApply=false, got status=%d body=%s", w.Code, w.Body.String())
	}

	// 3. dryRun=false with confirmApply=true but empty operationKey MUST be rejected (no auto-timestamp).
	if w := post(superAdmin, `{"dryRun":false,"confirmApply":true,"operationKey":""}`); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when operationKey empty on Apply, got status=%d body=%s", w.Code, w.Body.String())
	}

	// 4. dryRun=true succeeds without mutating state.
	if w := post(superAdmin, `{"dryRun":true}`); w.Code != http.StatusOK {
		t.Fatalf("expected 200 on dryRun=true, got status=%d body=%s", w.Code, w.Body.String())
	}
}
