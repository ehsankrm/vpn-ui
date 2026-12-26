package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestRequireWalletSuperAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name       string
		user       *model.User
		wantStatus int
	}{
		{
			name:       "unauthenticated returns 401",
			user:       nil,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "reseller returns 403",
			user:       &model.User{Id: 2, Enable: true, IsReseller: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "delegated admin returns 403",
			user:       &model.User{Id: 3, Enable: true, Permissions: model.PermManageResellers | model.PermAccessGroups},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "super admin without panel owner flag returns 403",
			user:       &model.User{Id: 4, Enable: true, IsSuperAdmin: true, IsPanelOwner: false},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "disabled panel owner returns 403",
			user:       &model.User{Id: 5, Enable: false, IsSuperAdmin: true, IsPanelOwner: true},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "enabled panel owner allowed",
			user:       &model.User{Id: 1, Enable: true, IsSuperAdmin: true, IsPanelOwner: true},
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			r.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("test-secret"))))
			r.Use(func(c *gin.Context) {
				if tc.user != nil {
					c.Set("LOGIN_USER_ROW", tc.user)
				}
				c.Next()
			})
			r.POST("/admin-only", requireWalletSuperAdmin(), func(c *gin.Context) {
				c.JSON(http.StatusOK, gin.H{"success": true})
			})
			req := httptest.NewRequest(http.MethodPost, "/admin-only", nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Fatalf("got status %d, want %d (body: %s)", w.Code, tc.wantStatus, w.Body.String())
			}
		})
	}
}
