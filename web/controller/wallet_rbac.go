package controller

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/entity"
	"github.com/mhsanaei/3x-ui/v2/web/session"
)

// isWalletSuperAdmin returns true ONLY for the enabled Panel Owner (non-reseller).
// Delegated admins (even with IsSuperAdmin or PermManageResellers) and resellers
// are strictly denied on all pricing, tier, wallet top-up, queued batch, cap,
// and manual ledger adjustment endpoints.
func isWalletSuperAdmin(user *model.User) bool {
	return user != nil && user.Enable && !user.IsReseller && user.IsPanelOwner
}

// requireWalletSuperAdmin enforces Super Admin / Panel Owner access and always
// returns an explicit HTTP 401 (unauthenticated) or HTTP 403 Forbidden (Admin/Reseller).
func requireWalletSuperAdmin() gin.HandlerFunc {
	return func(c *gin.Context) {
		user := session.GetLoginUser(c)
		if user == nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, entity.Msg{
				Success: false,
				Msg:     I18nWeb(c, "pages.login.loginAgain"),
			})
			return
		}
		if !isWalletSuperAdmin(user) {
			c.AbortWithStatusJSON(http.StatusForbidden, entity.Msg{
				Success: false,
				Msg:     I18nWeb(c, "pages.admins.ownerOnly"),
			})
			return
		}
		c.Next()
	}
}

// requireWalletViewer allows the Panel Owner or an active Reseller/Admin to read
// their own wallet summary/ledger. Owner isolation is enforced inside every handler.
func requireWalletViewer() gin.HandlerFunc {
	return func(c *gin.Context) {
		user := session.GetLoginUser(c)
		if user == nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, entity.Msg{
				Success: false,
				Msg:     I18nWeb(c, "pages.login.loginAgain"),
			})
			return
		}
		if !user.Enable || (!isWalletSuperAdmin(user) && !user.IsReseller && !user.IsSuperAdmin && !user.Can(model.PermManageResellers)) {
			c.AbortWithStatusJSON(http.StatusForbidden, entity.Msg{
				Success: false,
				Msg:     I18nWeb(c, "pages.admins.ownerOnly"),
			})
			return
		}
		c.Next()
	}
}
