package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestSubResellerPolicyRouteRequiresSuperAdmin403(t *testing.T) {
	gin.SetMode(gin.TestMode)

	actors := []struct {
		name string
		user *model.User
	}{
		{"reseller", &model.User{Id: 2, Enable: true, IsReseller: true}},
		{"delegated_admin", &model.User{Id: 3, Enable: true, Permissions: model.PermManageResellers}},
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

		req := httptest.NewRequest(http.MethodPost, "/panel/api/wallet/resellers/2/policy", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("actor=%s expected 403 Forbidden, got %d (body: %s)", actor.name, w.Code, w.Body.String())
		}
	}
}
