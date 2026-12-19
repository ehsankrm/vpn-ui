package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
)

func setupQuotaRetirementRouter(actor *model.User) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if actor != nil {
			c.Set("LOGIN_USER_ROW", actor)
		}
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	registerQuotaRetirementRoutes(r.Group("/panel/api"))
	return r
}

func TestQuotaRetirementRoutesAccessControl(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newIdorFixture(t)

	// 1. Unauthenticated caller through checkAPIAuth gets 404 (route existence hidden).
	unauth := gin.New()
	unauth.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("test-secret"))))
	api := unauth.Group("/panel/api", (&APIController{}).checkAPIAuth)
	registerQuotaRetirementRoutes(api)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/panel/api/quota/retirements/summary"},
		{http.MethodGet, "/panel/api/quota/retirements"},
		{http.MethodGet, "/panel/api/quota/retirements/1/audits"},
		{http.MethodPost, "/panel/api/quota/retirements/1/requeue"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"reason":"test"}`))
		w := httptest.NewRecorder()
		unauth.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("unauthenticated %s %s: expected 404, got %d", tc.method, tc.path, w.Code)
		}
	}

	// 2. Reseller, regular admin, and non-owner super-admin must all be rejected.
	for _, tc := range []struct {
		name string
		user *model.User
	}{
		{name: "reseller", user: &model.User{Id: 10, Enable: true, IsReseller: true}},
		{name: "regular_admin", user: &model.User{Id: 11, Enable: true, Permissions: model.PermAccessInbounds | model.PermPanelSettings}},
		{name: "non_owner_super_admin", user: &model.User{Id: 12, Enable: true, IsSuperAdmin: true, IsPanelOwner: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := setupQuotaRetirementRouter(tc.user)
			for _, ep := range []struct{ method, path string }{
				{http.MethodGet, "/panel/api/quota/retirements/summary"},
				{http.MethodGet, "/panel/api/quota/retirements"},
				{http.MethodGet, "/panel/api/quota/retirements/1/audits"},
				{http.MethodPost, "/panel/api/quota/retirements/1/requeue"},
			} {
				req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(`{"reason":"test"}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json")
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				body := w.Body.String()
				if !strings.Contains(body, `"success":false`) || !strings.Contains(body, "pages.admins.ownerOnly") {
					t.Fatalf("%s %s %s: expected ownerOnly rejection, got status=%d body=%s", tc.name, ep.method, ep.path, w.Code, body)
				}
			}
		})
	}
}

func TestQuotaRetirementOwnerFlowSecurityRedactionAndPagination(t *testing.T) {
	newIdorFixture(t)
	db := database.GetDB()

	owner := &model.User{Username: "retire-owner", Password: "x", Enable: true, IsSuperAdmin: true, IsPanelOwner: true}
	if err := db.Create(owner).Error; err != nil {
		t.Fatalf("create owner: %v", err)
	}

	// Seed:
	// - unsupported wireguard quarantined
	// - supported openconnect quarantined (with sensitive fields and raw LastError)
	// - pending high-failure + repeated-crash (overlap test for AttentionCount)
	unsup := model.RadiusRetirementIntent{
		IntentKey: "ctrl-unsup", VictimSessionKey: "ctrl-v1", VictimOwnerVersion: 1,
		VictimIP: "198.51.100.1", Protocol: "wireguard", GroupID: 1, NASIdentity: "nas-secret", ClientIdentity: "alice",
		State: "quarantined", QuarantineReason: "unsupported_protocol", QuarantinedAt: 1000,
		FailureCount: 1, LastError: "raw wireguard error", CreatedAt: 900, UpdatedAt: 1000,
	}
	supp := model.RadiusRetirementIntent{
		IntentKey: "ctrl-supp", VictimSessionKey: "secret-sess-99", VictimOwnerVersion: 1,
		VictimIP: "198.51.100.2", Protocol: "openconnect", GroupID: 17, NASIdentity: "secret-nas-99", ClientIdentity: "secret-client-99",
		ClaimToken: "secret-claim-tok", ClaimedBy: "secret-worker",
		State: "quarantined", QuarantineReason: "max_cycle_failures", QuarantinedAt: 1010,
		FailureCount: 20, LastError: "raw sensitive error for 198.51.100.2 secret-sess-99", CreatedAt: 901, UpdatedAt: 1010,
	}
	overlap := model.RadiusRetirementIntent{
		IntentKey: "ctrl-overlap", VictimSessionKey: "ctrl-v3", VictimOwnerVersion: 1,
		VictimIP: "198.51.100.3", Protocol: "ikev2", GroupID: 2, NASIdentity: "nas3", ClientIdentity: "c3",
		State: "pending", FailureCount: 6, RequeueFailureBaseline: 0, LeaseReclaimCount: 4,
		CreatedAt: 902, UpdatedAt: 1020,
	}
	for _, item := range []*model.RadiusRetirementIntent{&unsup, &supp, &overlap} {
		if err := db.Create(item).Error; err != nil {
			t.Fatalf("seed intent: %v", err)
		}
	}

	r := setupQuotaRetirementRouter(owner)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// 1. Summary: AttentionCount must be 3 (unique), not inflated by overlap.
	sumResp := call(http.MethodGet, "/panel/api/quota/retirements/summary", "")
	if !strings.Contains(sumResp.Body.String(), `"success":true`) {
		t.Fatalf("summary failed: %s", sumResp.Body.String())
	}
	var sumMsg struct {
		Success bool                                      `json:"success"`
		Obj     database.RadiusRetirementAttentionSummary `json:"obj"`
	}
	if err := json.Unmarshal(sumResp.Body.Bytes(), &sumMsg); err != nil {
		t.Fatal(err)
	}
	if sumMsg.Obj.AttentionCount != 3 || sumMsg.Obj.QuarantinedCount != 2 || sumMsg.Obj.HighFailurePendingCount != 1 || sumMsg.Obj.RepeatedCrashCount != 1 {
		t.Fatalf("unexpected summary counts: %+v", sumMsg.Obj)
	}

	// 2. List with pagination + sensitive field redaction.
	list1 := call(http.MethodGet, "/panel/api/quota/retirements?filter=attention&limit=2", "")
	listBody := list1.Body.String()
	if !strings.Contains(listBody, `"success":true`) || !strings.Contains(listBody, `"more":true`) {
		t.Fatalf("expected paginated list1 with more=true, got %s", listBody)
	}
	for _, forbidden := range []string{"secret-sess-99", "198.51.100.2", "secret-nas-99", "secret-client-99", "secret-claim-tok", "secret-worker", "raw sensitive error"} {
		if strings.Contains(listBody, forbidden) {
			t.Fatalf("list endpoint leaked %q: %s", forbidden, listBody)
		}
	}

	// 3. Invalid inputs & IDOR-style nonexistent/negative IDs.
	for _, badPath := range []string{
		"/panel/api/quota/retirements?limit=999",
		"/panel/api/quota/retirements?filter=bogus",
		"/panel/api/quota/retirements/0/audits",
		"/panel/api/quota/retirements/-5/audits",
		"/panel/api/quota/retirements/999999/audits",
	} {
		w := call(http.MethodGet, badPath, "")
		if !strings.Contains(w.Body.String(), `"success":false`) {
			t.Fatalf("expected failure for %s, got %s", badPath, w.Body.String())
		}
	}

	// 4. Unsupported protocol requeue must fail and create zero audit logs.
	unsupResp := call(http.MethodPost, fmt.Sprintf("/panel/api/quota/retirements/%d/requeue", unsup.Id), `{"reason":"force"}`)
	if !strings.Contains(unsupResp.Body.String(), `"success":false`) {
		t.Fatalf("unsupported protocol requeue succeeded: %s", unsupResp.Body.String())
	}
	var auditCount int64
	if err := db.Model(&model.RadiusRetirementAuditLog{}).Where("intent_id = ?", unsup.Id).Count(&auditCount).Error; err != nil || auditCount != 0 {
		t.Fatalf("expected 0 audit rows for unsupported protocol, got %d", auditCount)
	}

	// 5. Requeue on non-quarantined intent must fail.
	nonQResp := call(http.MethodPost, fmt.Sprintf("/panel/api/quota/retirements/%d/requeue", overlap.Id), `{"reason":"not quarantined"}`)
	if !strings.Contains(nonQResp.Body.String(), `"success":false`) {
		t.Fatalf("non-quarantined requeue succeeded: %s", nonQResp.Body.String())
	}

	// 6. Actor spoofing in JSON + query must be ignored; session owner Id & Username recorded.
	spoofBody := `{"actor":"spoofed-admin","actorId":99999,"reason":"ocserv socket recovered"}`
	rqResp := call(http.MethodPost, fmt.Sprintf("/panel/api/quota/retirements/%d/requeue?actor=evil&actorId=888", supp.Id), spoofBody)
	if !strings.Contains(rqResp.Body.String(), `"success":true`) {
		t.Fatalf("valid requeue failed: %s", rqResp.Body.String())
	}

	// 7. Verify Audit API returns session owner ActorID & Actor, and does not leak raw LastError.
	auditsResp := call(http.MethodGet, fmt.Sprintf("/panel/api/quota/retirements/%d/audits?limit=10", supp.Id), "")
	auditsBody := auditsResp.Body.String()
	if !strings.Contains(auditsBody, `"success":true`) || !strings.Contains(auditsBody, fmt.Sprintf(`"actorId":%d`, owner.Id)) || !strings.Contains(auditsBody, `"actor":"retire-owner"`) {
		t.Fatalf("audit response missing real session actor: %s", auditsBody)
	}
	if strings.Contains(auditsBody, "spoofed-admin") || strings.Contains(auditsBody, "99999") || strings.Contains(auditsBody, "raw sensitive error") {
		t.Fatalf("audit response leaked spoofed actor or raw error: %s", auditsBody)
	}
}
