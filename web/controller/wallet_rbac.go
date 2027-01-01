package controller

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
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

func hasOwnWallet(userID int) bool {
	if userID <= 0 {
		return false
	}
	db := database.GetDB()
	if db == nil || !db.Migrator().HasTable(&model.OwnerWallet{}) {
		return false
	}
	var cnt int64
	if err := db.Model(&model.OwnerWallet{}).Where("owner_user_id = ?", userID).Count(&cnt).Error; err != nil {
		return false
	}
	return cnt > 0
}

// canAccessWallet reports whether the user may open the Wallet page and read their
// scoped wallet endpoints.
func canAccessWallet(user *model.User) bool {
	if user == nil || !user.Enable {
		return false
	}
	return isWalletSuperAdmin(user) ||
		user.IsReseller ||
		user.IsSuperAdmin ||
		user.Can(model.PermAccessWallet) ||
		user.Can(model.PermManageResellers) ||
		user.Can(model.PermManageCredits) ||
		user.Can(model.PermViewResellerActivity) ||
		hasOwnWallet(user.Id)
}

// requireWalletViewer allows the Panel Owner, an active Reseller/Admin with
// wallet access (or related delegated wallet permissions), or any enabled user
// who owns a wallet row to read their own wallet summary/ledger.
// Owner isolation is enforced inside every handler.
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
		if !canAccessWallet(user) {
			c.AbortWithStatusJSON(http.StatusForbidden, entity.Msg{
				Success: false,
				Msg:     I18nWeb(c, "pages.admins.ownerOnly"),
			})
			return
		}
		c.Next()
	}
}
