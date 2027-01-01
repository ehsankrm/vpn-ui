package controller

import (
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"net/http"

	"github.com/gin-gonic/gin"
)

// XUIController is the main controller for the vpn-ui panel, managing sub-controllers.
type XUIController struct {
	BaseController

	settingController     *SettingController
	xraySettingController *XraySettingController
	coreController        *CoreController
	adminController       *AdminController
	resellerController    *ResellerController
}

// NewXUIController creates a new XUIController and initializes its routes.
func NewXUIController(g *gin.RouterGroup) *XUIController {
	a := &XUIController{}
	a.initRouter(g)
	return a
}

// initRouter sets up the main panel routes and initializes sub-controllers.
func (a *XUIController) initRouter(g *gin.RouterGroup) {
	g = g.Group("/panel")
	g.Use(a.checkLogin)

	// Not requirePerm: the overview is the one page whose grant lives in two columns
	// (an admin's PermAccessOverview, a reseller's AllowOverview), and
	// requireOverviewAccess reads both. A denial here goes to landingPath, never
	// blindly back to this route, which is what used to make gating it impossible.
	g.GET("/", requireOverviewAccess(), a.index)
	g.GET("/inbounds", requireNotRepresentative(), requirePerm(model.PermAccessInbounds), a.inbounds)
	// The account-centric view of the same data the Inbounds page shows, so it
	// takes the same claim.
	g.GET("/clients", requirePerm(model.PermAccessInbounds), a.clients)
	g.GET("/settings", requirePerm(model.PermPanelSettings), a.settings)
	g.GET("/settings/telegram", func(c *gin.Context) {
		actor := session.GetLoginUser(c)
		if actor.IsPanelOwner {
			c.Redirect(http.StatusTemporaryRedirect, c.GetString("base_path")+"panel/settings")
			return
		}
		if service.TelegramManagerFeatures(database.GetDB(), actor)&(service.TelegramFeatureBrand|service.TelegramFeatureSupport|service.TelegramFeatureIntroduction) == 0 {
			deny(c, http.StatusForbidden, "pages.admins.forbidden", landingPath(c))
			return
		}
		html(c, "security.html", "pages.settings.TGBotSettings", gin.H{"telegram_brand_page": true})
	})
	g.GET("/security", a.security)
	g.GET("/activity/logins", activityPage("logins"))
	g.GET("/activity/renewals", activityPage("renewals"))
	g.GET("/activity/clientConnections", requireClientActivity, clientActivityPage)
	g.GET("/activity/trash", activityPage("trash"))
	g.GET("/activity/changes", activityPage("changes"))
	g.GET("/activity/reseller-changes", requireResellerActivity, activityPage("reseller-changes"))
	g.GET("/activity/balancers", requirePanelOwner(), activityPage("balancers"))
	g.GET("/activity/payments", requirePerm(model.PermAccessInbounds), activityPage("payments"))
	g.GET("/activity/topups", activityPage("topups"))
	g.GET("/activity/topup-requests", activityPage("topup-requests"))
	g.GET("/activity/lowQuota", requirePerm(model.PermAccessInbounds), activityPage("lowQuota"))
	g.GET("/activity/lowValidity", requirePerm(model.PermAccessInbounds), activityPage("lowValidity"))
	g.GET("/activity/apps", requirePanelOwner(), activityPage("apps"))
	g.GET("/activity/expired", requirePerm(model.PermAccessInbounds), func(c *gin.Context) {
		html(c, "clients.html", "pages.activity.expired", gin.H{"expiredOwned": true})
	})
	g.GET("/xray", requirePerm(model.PermXraySettings), a.xraySettings)
	g.GET("/core", requirePerm(model.PermCoreSettings), a.coreSettings)
	g.GET("/admins", requireAdminManagement(), a.admins)
	// Resellers is a permission and not requireSuperAdmin(), so a delegated admin can
	// run their own resellers. The escalation that opens (assigning someone else's
	// inbound to a reseller you then log in as) is closed in the service.
	g.GET("/resellers", requireResellersAccess(), a.resellers)
	g.GET("/wallet", requireWalletViewer(), func(c *gin.Context) {
		actor := session.GetLoginUser(c)
		html(c, "wallet.html", "pages.wallet.title", gin.H{
			"is_panel_owner": isWalletSuperAdmin(actor),
		})
	})

	a.settingController = NewSettingController(g)
	a.xraySettingController = NewXraySettingController(g)
	a.coreController = NewCoreController(g)
	NewNodeController(g)
	a.adminController = NewAdminController(g)
	a.resellerController = NewResellerController(g)
	registerGroups(g)
}

// index renders the main panel index page.
//
// Who may be here at all is decided by requireOverviewAccess above, for both roles.
// A reseller used to be turned away by a redirect written out here, and the outcome
// is unchanged: their profile's allowOverview still decides, and without it
// landingPath sends them to the accounts page the role exists for. The check moved
// so that one function answers "may this caller open the overview" for the route,
// the landing resolver and the nav entry alike.
func (a *XUIController) index(c *gin.Context) {
	// The two backup-filename components the browser cannot work out for itself,
	// already sanitized, so the picker's preview shows the name /getDb will really
	// send. Resolved here rather than reimplemented in JS so there is one copy of the
	// fallback chains; the cost is that renaming the panel in this same session shows
	// in the preview only after a reload, while the download itself is always current.
	var serverService service.ServerService
	panelName, domain := serverService.BackupNameParts(browserHost(c))

	managerName := ""
	managerIsOwner := false
	if caller := session.GetLoginUser(c); caller != nil && (!caller.IsPanelOwner || caller.IsReseller) {
		if db := database.GetDB(); db != nil {
			parentID := 0
			if db.Migrator().HasTable(&model.OwnerWallet{}) {
				var w model.OwnerWallet
				if err := db.Select("parent_user_id").Where("owner_user_id = ?", caller.Id).First(&w).Error; err == nil {
					parentID = w.ParentUserID
				}
			}
			var mgr model.User
			found := false
			if parentID > 0 {
				if err := db.Select("username, is_panel_owner").Where("id = ?", parentID).First(&mgr).Error; err == nil {
					found = true
				}
			}
			if !found {
				if err := db.Select("username, is_panel_owner").Where("is_panel_owner = ?", true).Order("id ASC").First(&mgr).Error; err == nil {
					found = true
				}
			}
			if found {
				managerName = mgr.Username
				managerIsOwner = mgr.IsPanelOwner
			}
		}
	}

	html(c, "index.html", "pages.index.title", gin.H{
		"backup_panel_name": panelName,
		"backup_domain":     domain,
		"manager_name":      managerName,
		"manager_is_owner":  managerIsOwner,
	})
}

// inbounds renders the inbounds management page.
//
// It carries which inbound dialog to serve, because the two forms are different
// templates and Go picks between them while writing the page (see
// modals/inbound_modal.html). A read failure serves the current form: the panel's
// default, and the wrong thing to fail closed on.
func (a *XUIController) inbounds(c *gin.Context) {
	var settingService service.SettingService
	legacyForm, err := settingService.GetLegacyInboundForm()
	if err != nil {
		legacyForm = false
	}
	html(c, "inbounds.html", "pages.inbounds.title", gin.H{
		"legacyInboundForm": legacyForm,
	})
}

// clients renders the account-centric Clients page.
func (a *XUIController) clients(c *gin.Context) {
	html(c, "clients.html", "pages.clients.title", nil)
}

// settings renders the settings management page.
func (a *XUIController) settings(c *gin.Context) {
	html(c, "settings.html", "pages.settings.title", nil)
}

func (a *XUIController) security(c *gin.Context) {
	html(c, "security.html", "pages.accountSecurity.title", nil)
}

// xraySettings renders the Xray settings page.
func (a *XUIController) xraySettings(c *gin.Context) {
	html(c, "xray.html", "pages.xray.title", nil)
}

// coreSettings renders the Core Settings page (per-core status + provisioning).
func (a *XUIController) coreSettings(c *gin.Context) {
	html(c, "core.html", "pages.core.title", nil)
}

// admins renders the Admins management page (super admin only).
func (a *XUIController) admins(c *gin.Context) {
	html(c, "admins.html", "pages.admins.title", nil)
}

// resellers renders the Resellers management page.
func (a *XUIController) resellers(c *gin.Context) {
	callerCanCreate := false
	callerAllowTrusted := false
	callerAllowTelegram := false
	callerAllowActivity := false
	callerAllowResellerActivity := false
	callerAllowClientActivity := false
	callerAllowResellerMenu := false
	callerAllowOverview := false
	if u := session.GetLoginUser(c); u != nil {
		if u.IsPanelOwner || u.IsSuperAdmin {
			callerCanCreate = true
			callerAllowTrusted = true
			callerAllowTelegram = true
			callerAllowActivity = true
			callerAllowResellerActivity = true
			callerAllowClientActivity = true
			callerAllowResellerMenu = true
			callerAllowOverview = true
		} else {
			callerAllowTrusted = u.AllowTrustedDevice
			callerAllowActivity = u.AllowActivity
			callerAllowResellerActivity = u.AllowResellerActivity
			callerAllowClientActivity = u.AllowClientActivity
			callerAllowResellerMenu = u.AllowResellerMenu
			callerAllowOverview = overviewAccess(u)
			if db := database.GetDB(); db != nil {
				if (service.TelegramManagerFeatures(db, u) & service.TelegramFeatureLink) != 0 {
					callerAllowTelegram = true
				}
				if db.Migrator().HasTable(&model.OwnerWallet{}) {
					var w model.OwnerWallet
					if err := db.Select("can_create_resellers").Where("owner_user_id = ?", u.Id).First(&w).Error; err == nil {
						callerCanCreate = w.CanCreateResellers
					}
				}
			}
		}
	}
	html(c, "resellers.html", "pages.resellers.title", gin.H{
		"caller_can_create_resellers":    callerCanCreate,
		"caller_allow_trusted_device":    callerAllowTrusted,
		"caller_allow_telegram_access":   callerAllowTelegram,
		"caller_allow_activity":          callerAllowActivity,
		"caller_allow_reseller_activity": callerAllowResellerActivity,
		"caller_allow_client_activity":   callerAllowClientActivity,
		"caller_allow_reseller_menu":     callerAllowResellerMenu,
		"caller_allow_overview":          callerAllowOverview,
	})
}
