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

	// 2. Apply is never allowed through the live panel API, even with explicit confirmation.
	if w := post(superAdmin, `{"dryRun":false,"operationKey":"op-1"}`); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for panel API Apply, got status=%d body=%s", w.Code, w.Body.String())
	}
	if w := post(superAdmin, `{"dryRun":false,"operationKey":"op-1","confirmApply":true}`); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for confirmed panel API Apply, got status=%d body=%s", w.Code, w.Body.String())
	}

	// 4. dryRun=true succeeds without mutating state.
	if w := post(superAdmin, `{"dryRun":true}`); w.Code != http.StatusOK {
		t.Fatalf("expected 200 on dryRun=true, got status=%d body=%s", w.Code, w.Body.String())
	}
}


func TestQuotaPolicyCRUDAndOwnerIsolation(t *testing.T) {
	if err := database.InitDB(t.TempDir() + "/quota_policy.db"); err != nil { t.Fatal(err) }
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()
	admin := &model.User{Id: 101, Username: "policy-admin", IsSuperAdmin: true, IsPanelOwner: true, Enable: true}
	reseller := &model.User{Id: 102, Username: "policy-reseller", IsReseller: true, Enable: true}
	for _, user := range []*model.User{admin, reseller} {
		if err := db.Create(user).Error; err != nil { t.Fatal(err) }
	}
	group := &model.ClientGroup{ID: 1, Name: "Policy Group"}
	if err := db.Create(group).Error; err != nil { t.Fatal(err) }

	request := func(actor *model.User, method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		setupQuotaDashboardRouter(actor).ServeHTTP(w, req)
		return w
	}
	created := request(admin, http.MethodPost, "/panel/api/quota/policies",
		`{"ownerUserId":101,"name":"Gold","groupIds":[1],"defaultAllocationBytes":1073741824,"maxClients":10,"dailyLimitBytes":0,"monthlyLimitBytes":0,"yearlyLimitBytes":0,"speedLimitUpBytesPerSecond":1048576,"speedLimitDownBytesPerSecond":2097152}`)
	if created.Code != http.StatusOK || !strings.Contains(created.Body.String(), `"success":true`) {
		t.Fatalf("create quota policy status=%d body=%s", created.Code, created.Body.String())
	}
	var quota model.Quota
	if err := db.Where("owner_user_id = ? AND name = ?", admin.Id, "Gold").First(&quota).Error; err != nil { t.Fatal(err) }
	var scopes []model.QuotaGroupScope
	if err := db.Where("quota_id = ?", quota.Id).Find(&scopes).Error; err != nil || len(scopes) != 1 || scopes[0].GroupID != group.ID {
		t.Fatalf("quota group scope=%+v err=%v", scopes, err)
	}

	updated := request(admin, http.MethodPut, fmt.Sprintf("/panel/api/quota/policies/%d", quota.Id),
		`{"name":"Gold Plus","groupIds":[1],"defaultAllocationBytes":2147483648,"maxClients":12,"dailyLimitBytes":0,"monthlyLimitBytes":0,"yearlyLimitBytes":0,"speedLimitUpBytesPerSecond":1048576,"speedLimitDownBytesPerSecond":2097152}`)
	if updated.Code != http.StatusOK || !strings.Contains(updated.Body.String(), `"success":true`) {
		t.Fatalf("update quota policy status=%d body=%s", updated.Code, updated.Body.String())
	}
	if err := db.First(&quota, quota.Id).Error; err != nil || quota.Name != "Gold Plus" || quota.DefaultAllocationBytes != 2147483648 {
		t.Fatalf("updated quota=%+v err=%v", quota, err)
	}

	if err := db.Create(&model.QuotaAllocation{QuotaID: quota.Id, AccountID: 99, AssignedBytes: 100, State: model.QuotaAllocationActive}).Error; err != nil { t.Fatal(err) }
	blockedClose := request(admin, http.MethodPost, fmt.Sprintf("/panel/api/quota/policies/%d/close", quota.Id), `{}`)
	if !strings.Contains(blockedClose.Body.String(), "live allocations") {
		t.Fatalf("close with active allocation should be blocked: %s", blockedClose.Body.String())
	}

	crossOwner := request(reseller, http.MethodPost, "/panel/api/quota/policies",
		`{"ownerUserId":101,"name":"Intrusion","groupIds":[1],"defaultAllocationBytes":1,"maxClients":1}`)
	if !strings.Contains(crossOwner.Body.String(), `"success":false`) {
		t.Fatalf("reseller created a quota for another owner: %s", crossOwner.Body.String())
	}
}

func TestQuotaDashboardVisibilityPreferencesEnforcedAtAPI(t *testing.T) {
	newIdorFixture(t)
	db:=database.GetDB()
	owner:=&model.User{Id:801,Username:"visibility-owner",IsSuperAdmin:true,IsPanelOwner:true}
	rep:=&model.User{Id:802,Username:"visibility-rep",IsReseller:true}
	for _,u:=range []*model.User{owner,rep} { if err:=db.Create(u).Error; err!=nil { t.Fatal(err) } }
	now:=time.Now().Unix()
	q:=model.Quota{Id:8802,OwnerUserID:rep.Id,Name:"visibility-pool",GroupID:1,State:model.QuotaStateActive,MaxClients:4,CreatedAt:now,DefaultAllocationBytes:1234}
	if err:=db.Create(&q).Error;err!=nil {t.Fatal(err)}
	if err:=db.Create(&model.QuotaCreditLot{Id:8803,LotKey:"visibility-lot",QuotaID:q.Id,OwnerUserID:rep.Id,GrantedBytes:5000,AvailableBytes:4000,State:model.QuotaLotAvailable,CreatedAt:now}).Error;err!=nil {t.Fatal(err)}
	if err:=db.Create(&model.QuotaLedgerEntry{IdempotencyKey:"visibility-grant",OwnerUserID:rep.Id,QuotaID:q.Id,CreditLotID:8803,EntryType:"lot_grant",DeltaBytes:5000,CreatedAt:now}).Error;err!=nil {t.Fatal(err)}
	request:=func(actor *model.User,method,path,body string)*httptest.ResponseRecorder {
		w:=httptest.NewRecorder()
		req:=httptest.NewRequest(method,path,strings.NewReader(body))
		req.Header.Set("Content-Type","application/json")
		setupQuotaDashboardRouter(actor).ServeHTTP(w,req)
		return w
	}
	requestForm:=func(actor *model.User,method,path,body string)*httptest.ResponseRecorder {
		w:=httptest.NewRecorder()
		req:=httptest.NewRequest(method,path,strings.NewReader(body))
		req.Header.Set("Content-Type","application/x-www-form-urlencoded")
		setupQuotaDashboardRouter(actor).ServeHTTP(w,req)
		return w
	}
	// Existing accounts without a preference retain the complete dashboard.
	defaults:=request(rep,http.MethodGet,"/panel/api/quota/dashboard","")
	var initial struct { Obj database.QuotaDashboardResponse `json:"obj"` }
	if err:=json.Unmarshal(defaults.Body.Bytes(),&initial);err!=nil {t.Fatal(err)}
	if len(initial.Obj.Quotas)!=1 || initial.Obj.Quotas[0].InitialCreditBytes!=5000 || initial.Obj.Quotas[0].MaxClients!=4 {t.Fatalf("legacy default visibility changed: %+v",initial.Obj)}
	// The panel's JSON API keeps HTTP 200 for application-level denials; assert the
	// response envelope, not an HTTP 403 that this legacy endpoint does not emit.
	assertDenied := func(w *httptest.ResponseRecorder, action string) {
		t.Helper()
		var envelope struct { Success bool `json:"success"` }
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Success {
			t.Fatalf("%s was not denied: status=%d body=%s", action, w.Code, w.Body.String())
		}
	}
	// Only Main Admin may configure another account's visibility.
	payload:=`{"summary":false,"consumption":false,"clientCapacity":false,"limitsSpeed":false,"history":false,"autoRenew":false}`
	assertDenied(request(rep,http.MethodPut,fmt.Sprintf("/panel/api/quota/dashboard/preferences/%d",owner.Id),payload), "representative changing another account's visibility")
	saved:=request(owner,http.MethodPut,fmt.Sprintf("/panel/api/quota/dashboard/preferences/%d",rep.Id),payload)
	var savedEnvelope struct {
		Success bool `json:"success"`
		Obj model.QuotaDashboardPreference `json:"obj"`
	}
	if err:=json.Unmarshal(saved.Body.Bytes(),&savedEnvelope);err!=nil || saved.Code!=http.StatusOK || !savedEnvelope.Success {
		t.Fatalf("owner preference save failed: status=%d body=%s err=%v",saved.Code,saved.Body.String(),err)
	}
	if savedEnvelope.Obj.Summary || savedEnvelope.Obj.Consumption || savedEnvelope.Obj.ClientCapacity ||
		savedEnvelope.Obj.LimitsSpeed || savedEnvelope.Obj.History || savedEnvelope.Obj.AutoRenew {
		t.Fatalf("disabled preferences were not persisted as false: %+v",savedEnvelope.Obj)
	}
	readBack:=request(rep,http.MethodGet,fmt.Sprintf("/panel/api/quota/dashboard/preferences/%d",rep.Id),"")
	var readBackEnvelope struct { Success bool `json:"success"`; Obj model.QuotaDashboardPreference `json:"obj"` }
	if err:=json.Unmarshal(readBack.Body.Bytes(),&readBackEnvelope);err!=nil || !readBackEnvelope.Success ||
		readBackEnvelope.Obj.Summary || readBackEnvelope.Obj.ClientCapacity || readBackEnvelope.Obj.History {
		t.Fatalf("saved preferences did not round-trip: status=%d body=%s err=%v",readBack.Code,readBack.Body.String(),err)
	}
	// The browser uses HttpUtil.post, which sends URL-encoded form data rather
	// than JSON. Verify explicit false values survive that real request format.
	formSaved:=requestForm(owner,http.MethodPost,fmt.Sprintf("/panel/api/quota/dashboard/preferences/%d",rep.Id),
		"summary=false&consumption=true&clientCapacity=false&limitsSpeed=true&history=false&autoRenew=true")
	var formEnvelope struct { Success bool `json:"success"`; Obj model.QuotaDashboardPreference `json:"obj"` }
	if err:=json.Unmarshal(formSaved.Body.Bytes(),&formEnvelope);err!=nil || !formEnvelope.Success ||
		formEnvelope.Obj.Summary || !formEnvelope.Obj.Consumption || formEnvelope.Obj.ClientCapacity ||
		!formEnvelope.Obj.LimitsSpeed || formEnvelope.Obj.History || !formEnvelope.Obj.AutoRenew {
		t.Fatalf("URL-encoded preference save failed: status=%d body=%s err=%v",formSaved.Code,formSaved.Body.String(),err)
	}
	formReadBack:=request(rep,http.MethodGet,fmt.Sprintf("/panel/api/quota/dashboard/preferences/%d",rep.Id),"")
	var formReadBackEnvelope struct { Success bool `json:"success"`; Obj model.QuotaDashboardPreference `json:"obj"` }
	if err:=json.Unmarshal(formReadBack.Body.Bytes(),&formReadBackEnvelope);err!=nil || !formReadBackEnvelope.Success ||
		formReadBackEnvelope.Obj.Summary || !formReadBackEnvelope.Obj.Consumption || formReadBackEnvelope.Obj.ClientCapacity ||
		!formReadBackEnvelope.Obj.LimitsSpeed || formReadBackEnvelope.Obj.History || !formReadBackEnvelope.Obj.AutoRenew {
		t.Fatalf("URL-encoded preferences did not round-trip: status=%d body=%s err=%v",formReadBack.Code,formReadBack.Body.String(),err)
	}
	filtered:=request(rep,http.MethodGet,"/panel/api/quota/dashboard?history=true","")
	var got struct { Obj database.QuotaDashboardResponse `json:"obj"` }
	if err:=json.Unmarshal(filtered.Body.Bytes(),&got);err!=nil {t.Fatal(err)}
	row:=got.Obj.Quotas[0]
	if row.InitialCreditBytes!=0 || row.ConsumedBytes!=0 || row.MaxClients!=0 || row.DailyLimitBytes!=0 || len(row.RecentEntries)!=0 {t.Fatalf("hidden dashboard fields leaked: %+v",row)}
	assertDenied(request(rep,http.MethodGet,fmt.Sprintf("/panel/api/quota/dashboard/%d/ledger",q.Id),""), "hidden ledger access")
	assertDenied(request(rep,http.MethodPost,fmt.Sprintf("/panel/api/quota/dashboard/%d/allocations/1/auto-renew",q.Id),"{}"), "hidden auto-renew action")
	details:=request(rep,http.MethodGet,fmt.Sprintf("/panel/api/quota/dashboard/%d/details",q.Id),"")
	var detail struct { Obj database.QuotaDetailsResponse `json:"obj"` }
	if err:=json.Unmarshal(details.Body.Bytes(),&detail);err!=nil {t.Fatal(err)}
	if detail.Obj.Quota.InitialCreditBytes!=0 || detail.Obj.Allocations!=nil || detail.Obj.Lots!=nil || detail.Obj.Operations!=nil || detail.Obj.Ledger!=nil {t.Fatalf("hidden details leaked: %+v",detail.Obj)}
	// Main Admin is never restricted by another account's preference.
	adminDash:=request(owner,http.MethodGet,"/panel/api/quota/dashboard","")
	var full struct { Obj database.QuotaDashboardResponse `json:"obj"` }
	if err:=json.Unmarshal(adminDash.Body.Bytes(),&full);err!=nil {t.Fatal(err)}
	if len(full.Obj.Quotas)!=1 || full.Obj.Quotas[0].InitialCreditBytes!=5000 {t.Fatalf("Main Admin view was restricted: %+v",full.Obj)}
}
