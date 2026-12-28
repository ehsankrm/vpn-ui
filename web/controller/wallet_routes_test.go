package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestWalletWriteRoutesEnforceStrict403ForNonOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)

	writeEndpoints := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/panel/api/wallet/tiers"},
		{http.MethodPut, "/panel/api/wallet/tiers/1"},
		{http.MethodDelete, "/panel/api/wallet/tiers/1"},
		{http.MethodPost, "/panel/api/wallet/groups/1/tier"},
		{http.MethodPost, "/panel/api/wallet/topup"},
		{http.MethodPost, "/panel/api/wallet/batches/1/cancel"},
		{http.MethodPost, "/panel/api/wallet/owners/2/limits"},
		{http.MethodPost, "/panel/api/wallet/owners/2/adjust"},
		{http.MethodPost, "/panel/api/wallet/topup-requests/1/approve"},
		{http.MethodPost, "/panel/api/wallet/topup-requests/1/reject"},
	}

	actors := []struct {
		name string
		user *model.User
	}{
		{"reseller", &model.User{Id: 2, Enable: true, IsReseller: true}},
		{"delegated_admin", &model.User{Id: 3, Enable: true, Permissions: model.PermManageResellers | model.PermAccessGroups}},
		{"non_owner_super_admin", &model.User{Id: 4, Enable: true, IsSuperAdmin: true, IsPanelOwner: false}},
	}

	for _, actor := range actors {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("LOGIN_USER_ROW", actor.user)
			c.Next()
		})
		api := r.Group("/panel/api")
		registerWalletRoutes(api)

		for _, ep := range writeEndpoints {
			// Parent resellers may approve/reject/adjust their own direct sub-resellers;
			// unauthorized/self/cross-reseller 403 enforcement is verified against a real DB.
			if actor.user.IsReseller && (ep.path == "/panel/api/wallet/topup-requests/1/approve" || ep.path == "/panel/api/wallet/topup-requests/1/reject" || ep.path == "/panel/api/wallet/owners/2/adjust") {
				continue
			}
			req := httptest.NewRequest(ep.method, ep.path, nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("actor=%s %s %s: expected 403 Forbidden, got %d (body: %s)", actor.name, ep.method, ep.path, w.Code, w.Body.String())
			}
		}
	}
}
