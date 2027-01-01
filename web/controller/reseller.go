package controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"

	"github.com/gin-gonic/gin"
)

// errRechargeRange refuses an amount that cannot be turned into bytes without
// wrapping. See maxRechargeGB.
var errRechargeRange = errors.New("that recharge amount is out of range")

// maxRechargeGB bounds one recharge. The conversion to bytes overflows int64
// somewhere above 8.5e9 GB, and a wrapped top-up reads as a huge deduction that
// clamps the allowance to zero, so an absurd number is rejected rather than
// quietly emptying a reseller's balance.
const maxRechargeGB = int64(1) << 30

// resellerForm is the add/edit payload. Bound by `form` tag through ShouldBind for
// the same reason adminForm is: axios Qs.stringify's every body, so none of this
// ever arrives as JSON.
type resellerForm struct {
	Username string `json:"username" form:"username"`
	// Password empty on update means "keep the existing one", which is what lets the
	// edit modal open without the panel ever shipping a hash to the browser.
	Password             string `json:"password" form:"password"`
	Nickname             string `json:"nickname" form:"nickname"`
	Enable               bool   `json:"enable" form:"enable"`
	RepresentativeRoleID int    `json:"representativeRoleId" form:"representativeRoleId"`
	TwoFactorRequired    *bool  `json:"twoFactorRequired" form:"twoFactorRequired"`

	Unlimited bool `json:"unlimited" form:"unlimited"`
	// AllowanceGB seeds the balance on create and is ignored on update, where
	// Recharge is the only way to move it. The field is still bound on both paths so
	// one modal can post one shape.
	AllowanceGB int `json:"allowanceGb" form:"allowanceGb"`

	DaysPerGB   int `json:"daysPerGb" form:"daysPerGb"`
	MinCreateGB int `json:"minCreateGb" form:"minCreateGb"`
	MinAddGB    int `json:"minAddGb" form:"minAddGb"`
	// AllowOverview hands this reseller the panel overview, which is off by
	// default because it is a host dashboard and none of it is theirs to act on.
	AllowOverview bool `json:"allowOverview" form:"allowOverview"`
	// AllowOverviewManage turns that overview from a showcase into a page that can
	// act. No effect unless AllowOverview is on.
	AllowOverviewManage   bool  `json:"allowOverviewManage" form:"allowOverviewManage"`
	CanCreateResellers    *bool `json:"canCreateResellers" form:"canCreateResellers"`
	AllowTrustedDevice    *bool `json:"allowTrustedDevice" form:"allowTrustedDevice"`
	TelegramAllowed       *bool `json:"telegramAllowed" form:"telegramAllowed"`
	AllowActivity         *bool `json:"allowActivity" form:"allowActivity"`
	AllowResellerActivity *bool `json:"allowResellerActivity" form:"allowResellerActivity"`
	AllowResellerMenu     *bool `json:"allowResellerMenu" form:"allowResellerMenu"`
	AllowFreezeClient     *bool `json:"allowFreezeClient" form:"allowFreezeClient"`
	AllowClientActivity   *bool `json:"allowClientActivity" form:"allowClientActivity"`
	AllowServerResources  *bool `json:"allowServerResources" form:"allowServerResources"`

	// InboundIds arrives as repeated `inboundIds` keys (Qs arrayFormat:'repeat').
	// A blank entry is how the UI sends "none": an omitted field would bind as nil
	// and could not be told apart from "leave alone".
	InboundIds []string `json:"inboundIds" form:"inboundIds"`
	GroupIDs   []string `json:"groupIds" form:"groupIds"`
}

// inboundIds parses the wire form's ids, dropping blanks and unparseable entries
// rather than failing the whole save over one bad value.
func (f *resellerForm) inboundIds() []int {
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

func (f *resellerForm) groupIDs() *[]int {
	if f.GroupIDs == nil {
		return nil
	}
	ids := []int{}
	for _, raw := range f.GroupIDs {
		if raw == "" {
			continue
		}
		id, err := strconv.Atoi(raw)
		if err != nil || id <= 0 {
			id = -1
		}
		ids = append(ids, id)
	}
	return &ids
}

// spec maps the wire form onto the service's shape.
func (f *resellerForm) spec() service.ResellerSpec {
	return service.ResellerSpec{
		Username:             f.Username,
		Password:             f.Password,
		Nickname:             f.Nickname,
		Enable:               f.Enable,
		ConsumptionBased:     true,
		RepresentativeRoleID: f.RepresentativeRoleID,
		TwoFactorRequired:    f.TwoFactorRequired,
		AllowanceGB:          f.AllowanceGB,
		Unlimited:            f.Unlimited,
		DaysPerGB:            f.DaysPerGB,
		MinCreateGB:          f.MinCreateGB,
		MinAddGB:             f.MinAddGB,
		AllowOverview:        f.AllowOverview,
		AllowOverviewManage:  f.AllowOverviewManage,
		AllowFreezeClient:    f.AllowFreezeClient,
		AllowClientActivity:  f.AllowClientActivity,
		AllowServerResources: f.AllowServerResources,
		InboundIds:           f.inboundIds(),
		GroupIDs:             f.groupIDs(),
	}
}

// rechargeForm moves a reseller's allowance by whole GB. Signed on purpose: an
// admin takes balance back with a negative number, and the service clamps the
// resulting allowance at zero.
type rechargeForm struct {
	GB int64 `json:"gb" form:"gb"`
}

// deltaBytes converts to the unit every balance in the ledger is kept in.
func (f *rechargeForm) deltaBytes() (int64, error) {
	if f.GB > maxRechargeGB || f.GB < -maxRechargeGB {
		return 0, errRechargeRange
	}
	return f.GB * 1024 * 1024 * 1024, nil
}

// quotaCreditRenewalForm is intentionally distinct from the legacy GB-based recharge form.
type quotaCreditRenewalForm struct {
	OperationKey       string `json:"operationKey" form:"operationKey"`
	SourceQuotaID      int    `json:"sourceQuotaId" form:"sourceQuotaId"`
	DestinationQuotaID int    `json:"destinationQuotaId" form:"destinationQuotaId"`
	SourceCreditLotID  int    `json:"sourceCreditLotId" form:"sourceCreditLotId"`
	AmountBytes        int64  `json:"amountBytes" form:"amountBytes"`
}

func (f quotaCreditRenewalForm) validate() error {
	if strings.TrimSpace(f.OperationKey) == "" || f.SourceQuotaID <= 0 ||
		f.DestinationQuotaID <= 0 || f.SourceCreditLotID <= 0 ||
		f.AmountBytes <= 0 || f.SourceQuotaID == f.DestinationQuotaID {
		return errors.New("invalid quota credit renewal request")
	}
	return nil
}

// ResellerController serves the Resellers CRUD. Every route is gated on
// PermManageResellers by the group below, not by the handlers.
//
// Unlike admin.go there is no self-demote or self-delete guard, and none is
// possible: resellerPerms (database/model/permission.go) excludes
// PermManageResellers and a reseller's mask is DERIVED from the role, so a
// reseller can never hold the bit that reaches these routes. The caller is always
// someone else.
//
// What does need guarding is the caller's reach across other admins, and that
// lives one layer down in the service: AssignableInbounds and assertAssignable
// intersect with the caller's own grants, and manageable() scopes every :id to the
// resellers they created. The middleware here only proves they may open the page.
type ResellerController struct {
	BaseController

	resellerService service.ResellerService
}

// NewResellerController creates a ResellerController and initializes its routes.
func NewResellerController(g *gin.RouterGroup) *ResellerController {
	a := &ResellerController{}
	a.initRouter(g)
	return a
}

func (a *ResellerController) initRouter(g *gin.RouterGroup) {
	g = g.Group("/resellers")
	g.Use(requirePerm(model.PermManageResellers))

	g.GET("/list", a.list)
	g.GET("/roles", a.roles)
	g.POST("/roles/add", requireSuperAdmin(), a.saveRole)
	g.POST("/roles/update/:id", requireSuperAdmin(), a.saveRole)
	g.POST("/roles/delete/:id", requireSuperAdmin(), a.deleteRole)
	g.GET("/inbounds", a.inbounds)
	g.GET("/groups", a.groups)
	g.GET("/transfer-targets", a.transferTargets)
	g.POST("/add", a.add)
	g.POST("/update/:id", a.update)
	g.POST("/del/:id", a.del)
	g.POST("/recharge/:id", a.recharge)
	g.GET("/quota-credit/renew/:id/options", a.quotaCreditRenewalOptions)
	g.POST("/quota-credit/renew/:id", a.renewQuotaCredit)
}

func (a *ResellerController) list(c *gin.Context) {
	resellers, err := a.resellerService.GetResellers(session.GetLoginUser(c))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.title"), err)
		return
	}
	jsonObj(c, resellers, nil)
}

// inbounds is the checklist a reseller may be given access to. NOT the panel-wide
// list the Admins page serves: this route is reachable by a non-super admin, so
// the set is intersected with what the caller holds themselves. Rendering the
// intersection is only half of it, the save re-checks (see assertAssignable).
func (a *ResellerController) inbounds(c *gin.Context) {
	list, err := a.resellerService.AssignableInbounds(session.GetLoginUser(c))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.title"), err)
		return
	}
	jsonObj(c, list, nil)
}

func (a *ResellerController) groups(c *gin.Context) {
	rows, err := (&service.GroupService{}).List(session.GetLoginUser(c), false)
	jsonObj(c, rows, err)
}

func (a *ResellerController) transferTargets(c *gin.Context) {
	excludeID, _ := strconv.Atoi(c.Query("excludeId"))
	caller := session.GetLoginUser(c)
	type targetItem struct {
		ID           int    `json:"id"`
		Username     string `json:"username"`
		Nickname     string `json:"nickname"`
		IsPanelOwner bool   `json:"isPanelOwner"`
		Role         string `json:"role"`
	}
	out := make([]targetItem, 0)
	seen := map[int]bool{}
	db := database.GetDB()
	isOwnerOrSuper := caller != nil && (caller.IsPanelOwner || caller.IsSuperAdmin)
	if isOwnerOrSuper {
		if db != nil {
			var owners []model.User
			if err := db.Where("is_panel_owner = ? AND enable = ?", true, true).Order("id ASC").Find(&owners).Error; err == nil {
				for _, u := range owners {
					if u.Id == excludeID || seen[u.Id] {
						continue
					}
					seen[u.Id] = true
					out = append(out, targetItem{
						ID:           u.Id,
						Username:     u.Username,
						Nickname:     u.Nickname,
						IsPanelOwner: true,
						Role:         "Panel owner",
					})
				}
			}
		}
		resellers, err := a.resellerService.GetResellers(caller)
		if err == nil {
			for _, r := range resellers {
				if r.Id == excludeID || seen[r.Id] {
					continue
				}
				seen[r.Id] = true
				out = append(out, targetItem{
					ID:       r.Id,
					Username: r.Username,
					Nickname: r.Nickname,
					Role:     "Reseller",
				})
			}
		}
		if db != nil && db.Migrator().HasTable(&model.OwnerWallet{}) {
			var wallets []model.OwnerWallet
			if err := db.Model(&model.OwnerWallet{}).Order("owner_user_id ASC").Find(&wallets).Error; err == nil {
				ids := make([]int, 0, len(wallets))
				for _, w := range wallets {
					if w.OwnerUserID != excludeID && !seen[w.OwnerUserID] {
						ids = append(ids, w.OwnerUserID)
					}
				}
				if len(ids) > 0 {
					var users []model.User
					if err := db.Where("id IN ?", ids).Order("id ASC").Find(&users).Error; err == nil {
						for _, u := range users {
							if u.Id == excludeID || seen[u.Id] {
								continue
							}
							seen[u.Id] = true
							role := "Sub-reseller"
							if u.IsPanelOwner {
								role = "Panel owner"
							}
							out = append(out, targetItem{
								ID:           u.Id,
								Username:     u.Username,
								Nickname:     u.Nickname,
								IsPanelOwner: u.IsPanelOwner,
								Role:         role,
							})
						}
					}
				}
			}
		}
		jsonObj(c, out, nil)
		return
	}

	// Non-owner rule: may ONLY transfer to themselves or descendants in their own branch.
	if caller != nil && caller.Id != excludeID && !seen[caller.Id] {
		seen[caller.Id] = true
		out = append(out, targetItem{
			ID:           caller.Id,
			Username:     caller.Username,
			Nickname:     caller.Nickname,
			IsPanelOwner: caller.IsPanelOwner,
			Role:         "You",
		})
	}
	if db != nil && caller != nil && db.Migrator().HasTable(&model.OwnerWallet{}) {
		var allWallets []model.OwnerWallet
		if err := db.Select("owner_user_id, parent_user_id").Find(&allWallets).Error; err == nil {
			childrenByParent := map[int][]int{}
			for _, w := range allWallets {
				if w.ParentUserID > 0 {
					childrenByParent[w.ParentUserID] = append(childrenByParent[w.ParentUserID], w.OwnerUserID)
				}
			}
			// BFS walk of caller's own branch.
			trashedIDs := map[int]bool{}
			if db.Migrator().HasTable(&model.PanelTrash{}) {
				var tNames []string
				_ = db.Model(&model.PanelTrash{}).Where("kind = ?", model.TrashKindSubReseller).Pluck("name", &tNames).Error
				for _, tn := range tNames {
					if strings.HasPrefix(tn, "sub-reseller-") {
						if tid, pErr := strconv.Atoi(strings.TrimPrefix(tn, "sub-reseller-")); pErr == nil && tid > 0 {
							trashedIDs[tid] = true
						}
					}
				}
			}
			queue := []int{caller.Id}
			visited := map[int]bool{caller.Id: true}
			descIDs := []int{}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				for _, ch := range childrenByParent[cur] {
					if visited[ch] {
						continue
					}
					visited[ch] = true
					queue = append(queue, ch)
					if ch != excludeID && !trashedIDs[ch] && !seen[ch] {
						descIDs = append(descIDs, ch)
					}
				}
			}
			if len(descIDs) > 0 {
				var users []model.User
				if err := db.Where("id IN ? AND enable = ?", descIDs, true).Order("id ASC").Find(&users).Error; err == nil {
					for _, u := range users {
						if u.Id == excludeID || seen[u.Id] {
							continue
						}
						seen[u.Id] = true
						out = append(out, targetItem{
							ID:       u.Id,
							Username: u.Username,
							Nickname: u.Nickname,
							Role:     "Sub-reseller",
						})
					}
				}
			}
		}
	}
	jsonObj(c, out, nil)
}

func applyResellerDelegationFlags(caller *model.User, targetUserID int, form *resellerForm) {
	if caller == nil || !caller.IsPanelOwner || targetUserID <= 0 || form == nil {
		return
	}
	db := database.GetDB()
	if db == nil {
		return
	}
	updates := map[string]any{}
	if form.AllowTrustedDevice != nil {
		updates["allow_trusted_device"] = *form.AllowTrustedDevice
	}
	if form.AllowActivity != nil {
		updates["allow_activity"] = *form.AllowActivity
	}
	if form.AllowResellerActivity != nil {
		updates["allow_reseller_activity"] = *form.AllowResellerActivity
	}
	if form.AllowResellerMenu != nil {
		updates["allow_reseller_menu"] = *form.AllowResellerMenu
	}
	if len(updates) > 0 {
		_ = db.Model(&model.User{}).Where("id = ?", targetUserID).Updates(updates).Error
	}
	if form.CanCreateResellers != nil {
		if w, err := database.GetOrCreateOwnerWalletTx(db, targetUserID); err == nil && w != nil {
			_ = db.Model(&model.OwnerWallet{}).Where("id = ?", w.ID).Update("can_create_resellers", *form.CanCreateResellers).Error
		}
	}
	if form.TelegramAllowed != nil {
		_ = applySubResellerTelegram(db, caller, targetUserID, *form.TelegramAllowed)
	}
}

func (a *ResellerController) add(c *gin.Context) {
	form := &resellerForm{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.add"), err)
		return
	}
	caller := session.GetLoginUser(c)
	if form.RepresentativeRoleID <= 0 && caller != nil && (caller.IsPanelOwner || caller.IsSuperAdmin) {
		if db := database.GetDB(); db != nil {
			var roles []model.RepresentativeRole
			if err := db.Where("is_owner = ?", false).Order("id ASC").Find(&roles).Error; err == nil && len(roles) > 0 {
				for _, r := range roles {
					raw := strings.TrimSpace(r.Access)
					if raw == "" || raw == "{}" {
						form.RepresentativeRoleID = r.ID
						break
					}
					var access struct {
						Allowed         *[]int `json:"allowed_group_ids"`
						RequireTemplate bool   `json:"require_template"`
					}
					if err := json.Unmarshal([]byte(raw), &access); err == nil && access.Allowed == nil && !access.RequireTemplate {
						form.RepresentativeRoleID = r.ID
						break
					}
				}
			}
		}
	}
	created, err := a.resellerService.AddReseller(caller, form.spec())
	if errors.Is(err, service.ErrResellerFreezeOwnerOnly) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.add"), err)
		return
	}
	if created != nil {
		applyResellerDelegationFlags(caller, created.Id, form)
	}
	jsonMsg(c, I18nWeb(c, "pages.resellers.add"), nil)
}

func (a *ResellerController) update(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.edit"), err)
		return
	}
	form := &resellerForm{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.edit"), err)
		return
	}
	caller := session.GetLoginUser(c)
	err = a.resellerService.UpdateReseller(caller, id, form.spec())
	if errors.Is(err, service.ErrResellerFreezeOwnerOnly) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.edit"), err)
		return
	}
	applyResellerDelegationFlags(caller, id, form)
	jsonMsg(c, I18nWeb(c, "pages.resellers.edit"), nil)
}

// delResellerForm carries the UI's choice when the reseller still owns accounts:
// "keep" hands them to the house, "cascade" deletes them. Empty still refuses, so
// the destructive path is never the default.
type delResellerForm struct {
	Mode             string `json:"mode" form:"mode"`
	TransferToUserID int    `json:"transferToUserId" form:"transferToUserId"`
}

func (a *ResellerController) del(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.del"), err)
		return
	}
	form := &delResellerForm{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.del"), err)
		return
	}
	res, err := a.resellerService.DeleteResellerWithTransfer(session.GetLoginUser(c), id, form.Mode, form.TransferToUserID)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.del"), err)
		return
	}
	reconfigureAfterCascade(res)
	jsonMsg(c, I18nWeb(c, "pages.resellers.del"), nil)
}

// reconfigureAfterCascade regenerates and restarts the daemons whose clients a
// cascade delete removed, reusing InboundController's per-protocol change hooks so
// the reconfigure sequence lives in one place (and matches the single-client
// delete route exactly). A zero-value InboundController is how NewInboundController
// builds it too: every service field it uses is a stateless value type.
func reconfigureAfterCascade(res service.DeleteResult) {
	if len(res.Protocols) == 0 && !res.NeedXrayRestart {
		return
	}
	ic := &InboundController{}
	for proto := range res.Protocols {
		switch proto {
		case model.L2TP:
			ic.onL2tpChanged()
		case model.PPTP:
			ic.onPptpChanged()
		case model.OPENVPN:
			ic.onOpenVpnChanged()
		case model.OPENCONNECT:
			ic.onOcservChanged()
		case model.SSTP:
			ic.onSstpChanged()
		case model.IKEV2:
			ic.onIkev2Changed()
		case model.WGC:
			ic.onWgcChanged()
		case model.AWG:
			ic.onAwgChanged()
		case model.GRE:
			ic.onGreChanged()
		case model.MTPROTO:
			ic.onMtprotoChanged()
		case model.SSH:
			ic.onSshChanged()
			// Native Xray protocols (vmess/vless/trojan/shadowsocks/wireguard) have no
			// daemon; the live RemoveUser already ran, so NeedXrayRestart covers them.
		}
	}
	if res.NeedXrayRestart {
		ic.xrayService.SetToNeedRestart()
	}
}

// recharge is its own route rather than a field on the edit form because the
// allowance is a running total: an admin typing over it would rewrite history and
// either free or strand every account already sold against it.
func (a *ResellerController) recharge(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), err)
		return
	}
	form := &rechargeForm{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), err)
		return
	}
	delta, err := form.deltaBytes()
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), err)
		return
	}
	if err := a.resellerService.Recharge(session.GetLoginUser(c), id, delta); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), err)
		return
	}
	jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), nil)
}

// quotaCreditRenewalOptions returns the manager's eligible source lots and
// the selected reseller's existing quotas with exactly matching group scopes.
func (a *ResellerController) quotaCreditRenewalOptions(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), errors.New("invalid reseller id"))
		return
	}
	options, err := a.resellerService.QuotaCreditRenewalOptions(session.GetLoginUser(c), id)
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), err)
		return
	}
	jsonObj(c, options, nil)
}

// renewQuotaCredit adds credit to an existing quota without changing its identity or group scope.
func (a *ResellerController) renewQuotaCredit(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), errors.New("invalid reseller id"))
		return
	}
	form := &quotaCreditRenewalForm{}
	if err := c.ShouldBind(form); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), err)
		return
	}
	if err := form.validate(); err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), err)
		return
	}
	result, err := a.resellerService.RenewQuotaCredit(session.GetLoginUser(c), id, service.QuotaCreditRenewalSpec{
		OperationKey: form.OperationKey, SourceQuotaID: form.SourceQuotaID,
		DestinationQuotaID: form.DestinationQuotaID, SourceCreditLotID: form.SourceCreditLotID,
		AmountBytes: form.AmountBytes,
	})
	if err != nil {
		jsonMsg(c, I18nWeb(c, "pages.resellers.recharge"), err)
		return
	}
	jsonObj(c, result, nil)
}
