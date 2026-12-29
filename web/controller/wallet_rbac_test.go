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

func TestCanAccessWalletAndRoleInheritance(t *testing.T) {
	roleWallet := &model.AdminRole{ID: 10, Permissions: model.PermAccessWallet}
	roleCredits := &model.AdminRole{ID: 11, Permissions: model.PermManageCredits}
	roleActivity := &model.AdminRole{ID: 12, Permissions: model.PermViewResellerActivity}

	tests := []struct {
		name         string
		user         *model.User
		wantAccess   bool
		wantCredits  bool
		wantActivity bool
	}{
		{
			name:         "plain admin without wallet permissions denied",
			user:         &model.User{Id: 1001, Enable: true, Permissions: model.PermAccessInbounds},
			wantAccess:   false,
			wantCredits:  false,
			wantActivity: false,
		},
		{
			name:         "admin with direct PermAccessWallet allowed",
			user:         &model.User{Id: 1002, Enable: true, Permissions: model.PermAccessWallet},
			wantAccess:   true,
			wantCredits:  false,
			wantActivity: false,
		},
		{
			name:         "admin inheriting PermAccessWallet from AdminRole allowed",
			user:         &model.User{Id: 1003, Enable: true, AdminRoleID: roleWallet.ID, AdminRole: roleWallet},
			wantAccess:   true,
			wantCredits:  false,
			wantActivity: false,
		},
		{
			name:         "admin inheriting PermManageCredits from AdminRole can manage credits and access wallet",
			user:         &model.User{Id: 1004, Enable: true, AdminRoleID: roleCredits.ID, AdminRole: roleCredits},
			wantAccess:   true,
			wantCredits:  true,
			wantActivity: false,
		},
		{
			name:         "admin inheriting PermViewResellerActivity from AdminRole can review topups and access wallet",
			user:         &model.User{Id: 1005, Enable: true, AdminRoleID: roleActivity.ID, AdminRole: roleActivity},
			wantAccess:   true,
			wantCredits:  false,
			wantActivity: true,
		},
		{
			name:         "reseller can access wallet but not all-credits or all-topups",
			user:         &model.User{Id: 1006, Enable: true, IsReseller: true},
			wantAccess:   true,
			wantCredits:  false,
			wantActivity: false,
		},
		{
			name:         "non-owner super admin can access wallet but stays denied on all-credits and all-topups",
			user:         &model.User{Id: 1007, Enable: true, IsSuperAdmin: true, IsPanelOwner: false},
			wantAccess:   true,
			wantCredits:  false,
			wantActivity: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := canAccessWallet(tc.user); got != tc.wantAccess {
				t.Errorf("canAccessWallet() = %v, want %v", got, tc.wantAccess)
			}
			if got := canManageAllCredits(tc.user); got != tc.wantCredits {
				t.Errorf("canManageAllCredits() = %v, want %v", got, tc.wantCredits)
			}
			if got := canReviewAllTopupRequests(tc.user); got != tc.wantActivity {
				t.Errorf("canReviewAllTopupRequests() = %v, want %v", got, tc.wantActivity)
			}
		})
	}
}
