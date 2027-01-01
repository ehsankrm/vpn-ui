package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"gorm.io/gorm"

	"github.com/gin-gonic/gin"
)

// adminForm is the add/edit payload. Bodies arrive form-urlencoded (axios
// Qs.stringify's everything), so these bind by `form` tag via ShouldBind, never
// ShouldBindJSON. Permissions arrive as repeated `permissions` keys, which is what
// Qs's arrayFormat:'repeat' emits for an array.
type adminForm struct {
	AdminRoleID         *int     `json:"adminRoleId" form:"adminRoleId"`
	Id                  int      `json:"id" form:"id"`
	Username            string   `json:"username" form:"username"`
	Password            string   `json:"password" form:"password"`
	Nickname            string   `json:"nickname" form:"nickname"`
	Enable              bool     `json:"enable" form:"enable"`
	IsSuperAdmin        bool     `json:"isSuperAdmin" form:"isSuperAdmin"`
	Permissions         []string `json:"permissions" form:"permissions"`
	AllowFreezeClient   *bool    `json:"allowFreezeClient" form:"allowFreezeClient"`
	AllowClientActivity *bool    `json:"allowClientActivity" form:"allowClientActivity"`
	TwoFactorRequired   *bool    `json:"twoFactorRequired" form:"twoFactorRequired"`
	AllowTrustedDevice  *bool    `json:"allowTrustedDevice" form:"allowTrustedDevice"`
	TelegramAllowed     *bool    `json:"telegramAllowed" form:"telegramAllowed"`
	// InboundIds is retained for legacy callers before the V3 group migration.
	// GroupIDs uses a blank entry to revoke all; omission preserves existing grants.
	InboundIds []string `json:"inboundIds" form:"inboundIds"`
	GroupIDs   []string `json:"groupIds" form:"groupIds"`
}

// inboundIds parses the wire form's ids, dropping blanks and unparseable entries
// rather than failing the whole save over one bad value.
func (f *adminForm) inboundIds() []int {
	out := make([]int, 0, len(f.InboundIds))
	for _, raw := range f.InboundIds {
		if raw == "" {
			continue
		}
		if id, err := strconv.Atoi(raw); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// spec maps the wire form onto the service's shape.
func (f *adminForm) spec() service.AdminSpec {
	return service.AdminSpec{
		AdminRoleID:         f.AdminRoleID,
		Username:            f.Username,
		Password:            f.Password,
		Nickname:            f.Nickname,
		Permissions:         model.PermissionsFromSlugs(f.Permissions),
		AllowFreezeClient:   f.AllowFreezeClient,
		AllowClientActivity: f.AllowClientActivity,
		TwoFactorRequired:   f.TwoFactorRequired,
		AllowTrustedDevice:  f.AllowTrustedDevice,
		Enable:              f.Enable,
		IsSuperAdmin:        f.IsSuperAdmin,
		InboundIds:          f.inboundIds(),
		GroupIDs:            (&resellerForm{GroupIDs: f.GroupIDs}).groupIDs(),
	}
}

// AdminController serves admin and role CRUD for super admins and the protected owner; the
// gating lives on the group below, not in the handlers.
type AdminController struct {
	BaseController

	adminService service.AdminService
}

// NewAdminController creates an AdminController and initializes its routes.
func NewAdminController(g *gin.RouterGroup) *AdminController {
	a := &AdminController{}
	a.initRouter(g)
	return a
}

func (a *AdminController) initRouter(g *gin.RouterGroup) {
	g = g.Group("/admins")
	g.Use(requireAdminManagement())

	g.GET("/list", a.list)
	g.GET("/roles", a.roles)
	g.POST("/roles/add", a.saveRole)
	g.POST("/roles/update/:id", a.saveRole)
	g.POST("/roles/delete/:id", a.deleteRole)
	g.GET("/permissions", a.permissions)
	g.GET("/inbounds", a.inbounds)
	g.GET("/groups", a.groups)
	g.POST("/add", a.add)
	g.POST("/update/:id", a.update)
	g.POST("/del/:id", a.del)
	g.POST("/reassign/:from/:to", a.reassign)
	g.GET("/convert-preview/:id", requirePanelOwner(), a.convertPreview)
	g.POST("/convert-to-reseller/:id", requirePanelOwner(), a.convertToReseller)
}

func (a *AdminController) list(c *gin.Context) {
	admins, err := a.adminService.GetAdmins()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.title"), err)
		return
	}
	jsonObj(c, admins, nil)
}

// permissions returns the canonical slug list so the UI renders exactly the
// permissions this build enforces, rather than a hard-coded copy that can drift.
func (a *AdminController) permissions(c *gin.Context) {
	jsonObj(c, model.AllPermissions, nil)
}

// inbounds retains the legacy read endpoint for administrator-management clients.
// The current grant checklist uses groups instead.
func (a *AdminController) inbounds(c *gin.Context) {
	list, err := a.adminService.AllInboundsBrief()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.title"), err)
		return
	}
	jsonObj(c, list, nil)
}

func (a *AdminController) groups(c *gin.Context) {
	rows, err := a.adminService.AssignableGroups(session.GetLoginUser(c))
	jsonObj(c, rows, err)
}

func (a *AdminController) add(c *gin.Context) {
	form := &adminForm{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.add"), err)
		return
	}
	if (form.AllowFreezeClient != nil || form.AllowClientActivity != nil || form.TwoFactorRequired != nil || form.AllowTrustedDevice != nil || form.TelegramAllowed != nil) && !session.GetLoginUser(c).IsPanelOwner {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	user, err := a.adminService.AddAdmin(form.spec())
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.add"), err)
		return
	}
	if form.TelegramAllowed != nil && user != nil {
		_ = applySubResellerTelegram(database.GetDB(), session.GetLoginUser(c), user.Id, *form.TelegramAllowed)
	}
	jsonMsg(c, I18nWeb(c, "pages.admins.add"), nil)
}

func (a *AdminController) update(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.edit"), err)
		return
	}
	form := &adminForm{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.edit"), err)
		return
	}
	if (form.AllowFreezeClient != nil || form.AllowClientActivity != nil || form.TwoFactorRequired != nil || form.AllowTrustedDevice != nil || form.TelegramAllowed != nil) && !session.GetLoginUser(c).IsPanelOwner {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	// Protect the permanent owner and prevent disabling the current login.
	// Self-demotion remains possible while administrator recovery is preserved.
	if err := a.adminService.GuardAdminTarget(session.GetLoginUser(c), id); err != nil {
		adminRoleResult(c, err)
		return
	}
	if me := session.GetLoginUser(c); me != nil && me.Id == id && !form.Enable {
		jsonMsg(c, I18nWeb(c, "pages.admins.edit"), errSelfDemote)
		return
	}
	spec := form.spec()
	spec.ResetTwoFactorOnPasswordChange = session.GetLoginUser(c).IsPanelOwner
	err = a.adminService.UpdateAdmin(id, spec)
	if err != nil {
		adminRoleResult(c, err)
		return
	}
	if form.TelegramAllowed != nil {
		_ = applySubResellerTelegram(database.GetDB(), session.GetLoginUser(c), id, *form.TelegramAllowed)
	}
	jsonMsg(c, I18nWeb(c, "pages.admins.edit"), nil)
}

func (a *AdminController) del(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.del"), err)
		return
	}
	if err := a.adminService.GuardAdminTarget(session.GetLoginUser(c), id); err != nil {
		adminRoleResult(c, err)
		return
	}
	if me := session.GetLoginUser(c); me != nil && me.Id == id {
		jsonMsg(c, I18nWeb(c, "pages.admins.del"), errSelfDelete)
		return
	}
	if user := session.GetLoginUser(c); user != nil && user.IsPanelOwner {
		mode := c.PostForm("mode")
		if mode == "keep" {
			transferID, _ := strconv.Atoi(c.PostForm("transferToUserId"))
			ids, _, err := (service.TrashService{}).DeleteManagerWithTransfer(user, id, false, service.DeleteModeKeep, transferID)
			if err == nil && len(ids) != 0 {
				(&InboundController{}).reconcileForInbounds(ids, true)
			}
			jsonMsg(c, I18nWeb(c, "pages.admins.del"), err)
			return
		}
		if mode == "trash" || mode == "cascade" {
			ids, _, err := (service.TrashService{}).DeleteManager(user, id, false, service.DeleteModeCascade)
			if err == nil && len(ids) != 0 {
				(&InboundController{}).reconcileForInbounds(ids, true)
			}
			jsonMsg(c, I18nWeb(c, "pages.admins.del"), err)
			return
		}
	}
	if err := a.adminService.DeleteAdmin(id); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.del"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.admins.del"), nil)
}

func (a *AdminController) reassign(c *gin.Context) {
	from, err := strconv.Atoi(c.Param("from"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.reassign"), err)
		return
	}
	to, err := strconv.Atoi(c.Param("to"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.reassign"), err)
		return
	}
	moved, err := a.adminService.ReassignInbounds(from, to)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.admins.reassign"), err)
		return
	}
	jsonObj(c, gin.H{"moved": moved}, nil)
}

func (a *AdminController) roles(c *gin.Context) {
	rows, err := a.adminService.AdminRoles()
	jsonObj(c, rows, err)
}
func (a *AdminController) saveRole(c *gin.Context) {
	var body struct {
		Name        string   `json:"name" form:"name"`
		Permissions []string `json:"permissions" form:"permissions"`
	}
	if err := c.ShouldBind(&body); err != nil {
		jsonMsg(c, "", err)
		return
	}
	id := 0
	var err error
	if c.Param("id") != "" {
		id, err = strconv.Atoi(c.Param("id"))
		if err != nil || id <= 0 {
			jsonMsg(c, "", service.ErrAdminNotFound)
			return
		}
	}
	err = a.adminService.SaveAdminRole(session.GetLoginUser(c), id, body.Name, model.PermissionsFromSlugs(body.Permissions))
	adminRoleResult(c, err)
}
func (a *AdminController) deleteRole(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err == nil && id > 0 {
		err = a.adminService.DeleteAdminRole(session.GetLoginUser(c), id)
	} else {
		err = service.ErrAdminNotFound
	}
	adminRoleResult(c, err)
}
func adminRoleResult(c *gin.Context, err error) {
	key := ""
	switch err {
	case service.ErrProtectedAdmin:
		key = "pages.admins.ownerProtected"
	case service.ErrAdminRoleAssigned:
		key = "pages.admins.roleAssigned"
	case service.ErrAdminRoleName:
		key = "pages.admins.roleNameRequired"
	case service.ErrAdminRoleDuplicate:
		key = "pages.admins.roleDuplicate"
	}
	if key != "" {
		pureJsonMsg(c, 200, false, I18nWeb(c, key))
		return
	}
	jsonMsg(c, "", err)
}

func (a *AdminController) convertPreview(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, service.ErrAdminNotFound)
		return
	}
	var u model.User
	if err := db.First(&u, id).Error; err != nil {
		jsonObj(c, nil, service.ErrAdminNotFound)
		return
	}

	// 1. Existing admin group grants (AdminGroupAccess).
	var groupIDs []int
	if db.Migrator().HasTable(&model.AdminGroupAccess{}) {
		_ = db.Model(&model.AdminGroupAccess{}).Where("user_id = ?", id).Pluck("group_id", &groupIDs).Error
	}

	// 2. Panel currency & existing wallet (if any).
	panelCur := "IRT"
	var curSetting model.Setting
	if err := db.Where("key = ?", "panelWalletCurrency").First(&curSetting).Error; err == nil {
		cand := strings.ToUpper(strings.TrimSpace(curSetting.Value))
		if isSupportedCurrency(cand) {
			panelCur = cand
		}
	}
	existingCur := panelCur
	var existingBalance int64
	if db.Migrator().HasTable(&model.OwnerWallet{}) {
		var w model.OwnerWallet
		if err := db.Where("owner_user_id = ?", id).First(&w).Error; err == nil {
			if cur := strings.ToUpper(strings.TrimSpace(w.Currency)); isSupportedCurrency(cur) {
				existingCur = cur
			}
			existingBalance = w.AvailableBalance
		}
	}

	// 3. Existing accounts owned by this admin + their assigned groups & tiers.
	var accounts []model.Account
	_ = db.Select("id", "total_gb").Where("owner_admin_id = ?", id).Find(&accounts).Error
	accountIDs := make([]int, 0, len(accounts))
	var totalBytes int64
	for _, acc := range accounts {
		accountIDs = append(accountIDs, acc.Id)
		if acc.TotalGB > 0 {
			totalBytes += acc.TotalGB
		}
	}

	// Load groups & tiers.
	groupTierID := make(map[int]int)
	if db.Migrator().HasTable(&model.ClientGroup{}) {
		var groups []model.ClientGroup
		_ = db.Select("id", "tier_id").Find(&groups).Error
		for _, g := range groups {
			if g.TierID != nil && *g.TierID > 0 {
				groupTierID[g.ID] = *g.TierID
			}
		}
	}
	tiersByID := make(map[int]model.GroupTier)
	if db.Migrator().HasTable(&model.GroupTier{}) {
		var tiers []model.GroupTier
		_ = db.Find(&tiers).Error
		for _, t := range tiers {
			tiersByID[t.ID] = t
		}
	}

	accGroupMap := make(map[int][]int)
	seenGroups := make(map[int]bool, len(groupIDs))
	for _, gid := range groupIDs {
		seenGroups[gid] = true
	}
	if len(accountIDs) > 0 && db.Migrator().HasTable(&model.AccountGroup{}) {
		var ags []model.AccountGroup
		_ = db.Where("account_id IN ?", accountIDs).Find(&ags).Error
		for _, ag := range ags {
			accGroupMap[ag.AccountID] = append(accGroupMap[ag.AccountID], ag.GroupID)
			if len(groupIDs) == 0 && !seenGroups[ag.GroupID] {
				seenGroups[ag.GroupID] = true
				groupIDs = append(groupIDs, ag.GroupID)
			}
		}
	}

	type tierEstimate struct {
		TierID      int     `json:"tierId"`
		Name        string  `json:"name"`
		BadgeKey    string  `json:"badgeKey"`
		ColorHex    string  `json:"colorHex"`
		Currency    string  `json:"currency"`
		PricePerGiB int64   `json:"pricePerGib"`
		TotalBytes  int64   `json:"totalBytes"`
		GiB         float64 `json:"gib"`
		CostMinor   int64   `json:"costMinor"`
	}
	tierBytes := make(map[int]int64)
	var estimatedWallet int64
	var untieredBytes int64

	for _, acc := range accounts {
		if acc.TotalGB <= 0 {
			continue
		}
		// Pick highest-priced tier among the account's groups (Max-Tier Hold rule).
		var bestTier *model.GroupTier
		for _, gid := range accGroupMap[acc.Id] {
			tid := groupTierID[gid]
			if tid <= 0 {
				continue
			}
			t, ok := tiersByID[tid]
			if !ok {
				continue
			}
			if bestTier == nil || t.PricePerGiB > bestTier.PricePerGiB {
				tc := t
				bestTier = &tc
			}
		}
		if bestTier == nil {
			untieredBytes += acc.TotalGB
			continue
		}
		tierBytes[bestTier.ID] += acc.TotalGB
	}

	breakdown := make([]tierEstimate, 0, len(tierBytes))
	for tid, b := range tierBytes {
		t := tiersByID[tid]
		gib := float64(b) / float64(model.BytesPerGiB)
		cost := int64(math.Ceil(gib * float64(t.PricePerGiB)))
		breakdown = append(breakdown, tierEstimate{
			TierID:      t.ID,
			Name:        t.Name,
			BadgeKey:    t.BadgeKey,
			ColorHex:    t.ColorHex,
			Currency:    strings.ToUpper(strings.TrimSpace(t.Currency)),
			PricePerGiB: t.PricePerGiB,
			TotalBytes:  b,
			GiB:         math.Round(gib*100) / 100,
			CostMinor:   cost,
		})
		if strings.EqualFold(t.Currency, existingCur) || strings.TrimSpace(t.Currency) == "" {
			estimatedWallet += cost
		}
	}

	suggestedGiB := int(math.Ceil(float64(totalBytes) / float64(model.BytesPerGiB)))
	jsonObj(c, gin.H{
		"userId":                id,
		"username":              u.Username,
		"groupIds":              groupIDs,
		"clientCount":           len(accounts),
		"totalAllocatedBytes":   totalBytes,
		"totalAllocatedGiB":     math.Round((float64(totalBytes)/float64(model.BytesPerGiB))*100) / 100,
		"suggestedCreditGiB":    suggestedGiB,
		"untieredGiB":           math.Round((float64(untieredBytes)/float64(model.BytesPerGiB))*100) / 100,
		"panelCurrency":         panelCur,
		"existingCurrency":      existingCur,
		"existingBalance":       existingBalance,
		"estimatedWalletAmount": estimatedWallet,
		"tierBreakdown":         breakdown,
		"supportedCurrencies":   supportedWalletCurrencies,
	}, nil)
}

func (a *AdminController) convertToReseller(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonMsg(c, "", errors.New("database unavailable"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, "", service.ErrAdminNotFound)
		return
	}
	var req struct {
		Mode                  string  `json:"mode"` // "quota" | "wallet"
		TwoFactorRequired     bool    `json:"twoFactorRequired"`
		AllowOverview         bool    `json:"allowOverview"`
		AllowOverviewManage   bool    `json:"allowOverviewManage"`
		CanCreateResellers    bool    `json:"canCreateResellers"`
		AllowTrustedDevice    bool    `json:"allowTrustedDevice"`
		TelegramAllowed       bool    `json:"telegramAllowed"`
		AllowActivity         bool    `json:"allowActivity"`
		AllowResellerActivity bool    `json:"allowResellerActivity"`
		AllowResellerMenu     bool    `json:"allowResellerMenu"`
		AllowFreezeClient     bool    `json:"allowFreezeClient"`
		AllowClientActivity   bool    `json:"allowClientActivity"`
		AllowServerResources  bool    `json:"allowServerResources"`
		Unlimited             bool    `json:"unlimited"`
		DaysPerGB             int     `json:"daysPerGb"`
		MinCreateGB           int     `json:"minCreateGb"`
		MinAddGB              int     `json:"minAddGb"`
		MaxClients            int     `json:"maxClients"`
		CreditGiB             float64 `json:"creditGiB"`
		GroupIDs              []int   `json:"groupIds"`
		Currency              string  `json:"currency"` // "IRT" | "USD"
		WalletAmount          int64   `json:"walletAmount"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonMsg(c, "", err)
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "quota" && mode != "wallet" {
		jsonMsg(c, "", errors.New("mode must be 'quota' or 'wallet'"))
		return
	}
	if req.CreditGiB < 0 || req.WalletAmount < 0 || req.MaxClients < 0 {
		jsonMsg(c, "", errors.New("numeric values must be non-negative"))
		return
	}
	if !req.AllowOverview {
		req.AllowOverviewManage = false
	}
	caller := session.GetLoginUser(c)
	now := time.Now().Unix()

	err = db.Transaction(func(tx *gorm.DB) error {
		var u model.User
		if err := tx.First(&u, id).Error; err != nil {
			return err
		}
		if u.IsPanelOwner || u.IsSuperAdmin {
			return service.ErrProtectedAdmin
		}
		if u.IsReseller {
			return errors.New("user is already a reseller")
		}
		// Convert user role cleanly: strip admin role mask and mark as reseller.
		updates := map[string]any{
			"is_reseller":             true,
			"is_super_admin":          false,
			"admin_role_id":           nil,
			"permissions":             0,
			"two_factor_required":     req.TwoFactorRequired,
			"allow_trusted_device":    req.AllowTrustedDevice,
			"allow_activity":          req.AllowActivity,
			"allow_reseller_activity": req.AllowResellerActivity,
			"allow_reseller_menu":     req.AllowResellerMenu,
			"allow_freeze_client":     req.AllowFreezeClient,
			"allow_client_activity":   req.AllowClientActivity,
			"allow_server_resources":  req.AllowServerResources,
		}
		if err := tx.Model(&model.User{}).Where("id = ?", u.Id).Updates(updates).Error; err != nil {
			return err
		}

		allowanceBytes := int64(0)
		if mode == "quota" && !req.Unlimited {
			allowanceBytes = int64(req.CreditGiB * float64(1<<30))
		}
		prof := model.ResellerProfile{
			UserId:              u.Id,
			AllowanceBytes:      allowanceBytes,
			SpentBytes:          0,
			Unlimited:           req.Unlimited,
			DaysPerGB:           req.DaysPerGB,
			MinCreateGB:         req.MinCreateGB,
			MinAddGB:            req.MinAddGB,
			AllowOverview:       req.AllowOverview,
			AllowOverviewManage: req.AllowOverviewManage,
			CreatedBy:           caller.Id,
		}
		var existingProf model.ResellerProfile
		if pErr := tx.Where("user_id = ?", u.Id).First(&existingProf).Error; pErr == nil {
			if err := tx.Model(&model.ResellerProfile{}).Where("user_id = ?", u.Id).Updates(map[string]any{
				"allowance_bytes":       allowanceBytes,
				"unlimited":             req.Unlimited,
				"days_per_gb":           req.DaysPerGB,
				"min_create_gb":         req.MinCreateGB,
				"min_add_gb":            req.MinAddGB,
				"allow_overview":        req.AllowOverview,
				"allow_overview_manage": req.AllowOverviewManage,
				"created_by":            caller.Id,
			}).Error; err != nil {
				return err
			}
		} else if errors.Is(pErr, gorm.ErrRecordNotFound) {
			if err := tx.Create(&prof).Error; err != nil {
				return err
			}
		} else {
			return pErr
		}

		// Sync group grants on user_groups if provided.
		seen := map[int]bool{}
		cleanGroups := make([]int, 0, len(req.GroupIDs))
		for _, gid := range req.GroupIDs {
			if gid <= 0 || seen[gid] {
				continue
			}
			seen[gid] = true
			cleanGroups = append(cleanGroups, gid)
		}

		// Persist RepresentativeGroupAccess so the converted reseller keeps access to all selected groups.
		if tx.Migrator().HasTable(&model.RepresentativeGroupAccess{}) {
			_ = tx.Where("user_id = ?", u.Id).Delete(&model.RepresentativeGroupAccess{}).Error
			for _, gid := range cleanGroups {
				if err := tx.Create(&model.RepresentativeGroupAccess{
					UserID:  u.Id,
					GroupID: gid,
				}).Error; err != nil {
					return err
				}
			}
		}

		if mode == "quota" {
			primaryGroupID := 0
			if len(cleanGroups) > 0 {
				primaryGroupID = cleanGroups[0]
			}
			q := model.Quota{
				OwnerUserID: u.Id,
				Name:        fmt.Sprintf("reseller-%s-initial", u.Username),
				GroupID:     primaryGroupID,
				MaxClients:  req.MaxClients,
				State:       "active",
				CreatedBy:   caller.Id,
				CreatedAt:   now,
				UpdatedAt:   now,
			}
			if err := tx.Create(&q).Error; err != nil {
				return err
			}
			for _, gid := range cleanGroups {
				if err := tx.Create(&model.QuotaGroupScope{
					QuotaID:   q.Id,
					GroupID:   gid,
					CreatedAt: now,
				}).Error; err != nil {
					return err
				}
			}
			if allowanceBytes > 0 {
				lot := model.QuotaCreditLot{
					LotKey:          fmt.Sprintf("convert-admin-%d-%d", u.Id, time.Now().UnixNano()),
					QuotaID:         q.Id,
					OwnerUserID:     u.Id,
					GrantedByUserID: caller.Id,
					GrantedBytes:    allowanceBytes,
					AvailableBytes:  allowanceBytes,
					State:           "available",
					CreatedAt:       now,
				}
				if err := tx.Create(&lot).Error; err != nil {
					return err
				}
				if err := tx.Create(&model.QuotaLedgerEntry{
					IdempotencyKey: fmt.Sprintf("convert-admin-grant:%d:%d", u.Id, lot.Id),
					OwnerUserID:    u.Id,
					QuotaID:        q.Id,
					CreditLotID:    lot.Id,
					EntryType:      "lot_grant",
					DeltaBytes:     allowanceBytes,
					MetadataJSON:   fmt.Sprintf(`{"source":"admin_to_reseller","by":%d}`, caller.Id),
					CreatedAt:      now,
				}).Error; err != nil {
					return err
				}
			}
		} else {
			cur := strings.ToUpper(strings.TrimSpace(req.Currency))
			if !isSupportedCurrency(cur) {
				cur = "IRT"
			}
			groupsJSON, _ := json.Marshal(cleanGroups)
			var w model.OwnerWallet
			findErr := tx.Where("owner_user_id = ?", u.Id).First(&w).Error
			if errors.Is(findErr, gorm.ErrRecordNotFound) {
				w = model.OwnerWallet{
					OwnerUserID:         u.Id,
					Currency:            cur,
					AvailableBalance:    req.WalletAmount,
					MaxClients:          req.MaxClients,
					CanCreateResellers:  req.CanCreateResellers,
					AllowedGroupIDsJSON: string(groupsJSON),
				}
				if err := tx.Create(&w).Error; err != nil {
					return err
				}
			} else if findErr != nil {
				return findErr
			} else {
				w.Currency = cur
				w.MaxClients = req.MaxClients
				w.CanCreateResellers = req.CanCreateResellers
				w.AllowedGroupIDsJSON = string(groupsJSON)
				w.AvailableBalance += req.WalletAmount
				if err := tx.Save(&w).Error; err != nil {
					return err
				}
			}
			if req.WalletAmount > 0 {
				tNow := time.Now().UTC()
				batch := model.WalletCreditBatch{
					OwnerUserID:     u.Id,
					Amount:          req.WalletAmount,
					RemainingAmount: req.WalletAmount,
					DurationDays:    0,
					State:           model.WalletBatchStateActive,
					ActivatedAt:     &tNow,
					Note:            "Initial balance on admin-to-reseller conversion",
					CreatedBy:       caller.Id,
					CreatedAt:       tNow,
					UpdatedAt:       tNow,
				}
				if err := tx.Create(&batch).Error; err != nil {
					return err
				}
				if err := tx.Create(&model.WalletLedger{
					IdempotencyKey: fmt.Sprintf("convert-admin-wallet:%d:%d", u.Id, tNow.UnixNano()),
					OwnerUserID:    u.Id,
					EventType:      model.WalletLedgerTopup,
					Amount:         req.WalletAmount,
					BalanceAfter:   w.AvailableBalance,
					HeldAfter:      w.HeldBalance,
					BatchID:        batch.ID,
					ActorUserID:    caller.Id,
					Note:           "Initial balance on admin-to-reseller conversion",
					CreatedAt:      tNow,
				}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		adminRoleResult(c, err)
		return
	}
	_ = applySubResellerTelegram(db, caller, id, req.TelegramAllowed)
	jsonObj(c, gin.H{"converted": true, "userId": id, "mode": mode}, nil)
}

