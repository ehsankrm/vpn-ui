package controller

import (
	"encoding/json"
	"strconv"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"

	"github.com/gin-gonic/gin"
)

// The Clients page: the account-centric view of who exists, as opposed to the
// Inbounds page's view of what serves them.
//
// READ ONLY. Every mutation the page performs goes back through the existing
// client routes on /panel/api/inbounds (addClient, updateClient,
// delClientByEmail, bulkUpdateClients) carrying an inboundIds set. That is
// deliberate: those paths already carry the reseller pricing, the ownership
// assertions over every id, the same-protocol refusal and the projection, and a
// second write path would be a second place for all of that to drift out of step.
//
// The one account state those routes cannot express - an account NO inbound serves,
// which has no settings blob to be spliced into and no protocol to be addressed by -
// has two routes of its own, saveAccount and delAccount. They live on the same
// /panel/api/inbounds group and behind the same permission bits for exactly the
// reason above: the guards belong together, not on either side of a page boundary.
type ClientsController struct {
	BaseController
}

func NewClientsController(g *gin.RouterGroup) *ClientsController {
	a := &ClientsController{}
	a.initRouter(g)
	return a
}

func (a *ClientsController) initRouter(g *gin.RouterGroup) {
	// accessInbounds, the same claim the Inbounds page takes: this shows the same
	// accounts from the other side, so a caller who may see one may see the other.
	// The rows are then narrowed per caller inside ListAccounts.
	g.GET("/list", a.list)
	g.GET("/edit/:email", requirePerm(model.PermEditClient), requireClientAccess(), func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		row, err := accountService.AccountForEdit(session.GetLoginUser(c), c.Param("email"))
		jsonObj(c, row, err)
	})
	g.GET("/history/:email", a.history)
	g.GET("/assignable", a.assignable)
	g.GET("/groups", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		rows, err := (&service.GroupService{}).List(user, false)
		if err == nil {
			enrichClientGroupTiers(user, rows)
		}
		jsonObj(c, rows, err)
	})
	g.GET("/inbounds", a.inbounds)
	g.GET("/balance", (&InboundController{}).resellerBalance)
	g.GET("/owners", requireSuperAdmin(), a.owners)
	g.POST("/transferOwner", requireSuperAdmin(), a.transferOwner)
}

// list returns one page of accounts the caller may see.
//
// The scoping lives in the service and is the whole security surface here: the
// accounts and memberships tables are panel-wide, so an unscoped read would hand
// every admin every other admin's customers and every reseller every other
// seller's. Passing the login user rather than a flag keeps that decision in one
// place.
// The sort is a query parameter and not a body field because this is a GET, and it
// is validated in the service rather than here: an unknown key falls back to
// "newest" there, so there is nothing for this handler to reject. There is no
// direction parameter on purpose - each ordering the page offers already says which
// way it runs. The result echoes back the ordering that was actually applied.
func (a *ClientsController) list(c *gin.Context) {
	page, _ := strconv.Atoi(c.Query("page"))
	size, _ := strconv.Atoi(c.Query("size"))
	if c.Query("view") == "updates" {
		result, err := accountService.ListAccountUpdates(session.GetLoginUser(c), page, size,
			c.Query("search"), c.Query("sort"), c.Query("scope") == "expired-own")
		jsonObj(c, result, err)
		return
	}
	list := accountService.ListAccounts
	if c.Query("scope") == "expired-own" {
		list = accountService.ListExpiredOwnedAccounts
	}
	result, err := list(session.GetLoginUser(c), page, size,
		c.Query("search"), c.Query("sort"))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, result, nil)
}

// assignable lists the inbounds the caller may put an account on, for the page's
// inbound picker.
//
// Filtered by the same grant the write path enforces, so the picker cannot offer
// an inbound the save would then refuse: an operator ticking a box and getting
// "not found" back with no explanation is the worst version of this.
func (a *ClientsController) assignable(c *gin.Context) {
	rows, err := accountService.AssignableInboundsFor(session.GetLoginUser(c))
	if err != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
		return
	}
	jsonObj(c, rows, nil)
}

func (a *ClientsController) owners(c *gin.Context) {
	rows, err := accountService.OwnershipChoices(session.GetLoginUser(c))
	jsonObj(c, rows, err)
}
func (a *ClientsController) transferOwner(c *gin.Context) {
	var input struct {
		AccountID int `json:"accountId" form:"accountId" binding:"required,gt=0"`
		OwnerID   int `json:"ownerId" form:"ownerId" binding:"required,gt=0"`
	}
	if err := c.ShouldBind(&input); err != nil {
		jsonMsg(c, "Invalid account or owner", err)
		return
	}
	err := accountService.TransferOwnership(session.GetLoginUser(c), input.AccountID, input.OwnerID)
	if err == nil {
		(&service.XrayService{}).SetToNeedRestart()
	}
	jsonMsg(c, "", err)
}

// Client cards need transport endpoints and their own credentials, not server
// private keys or TLS certificate paths. This read model cannot edit inbounds.
func (a *ClientsController) inbounds(c *gin.Context) {
	user := session.GetLoginUser(c)
	rows, err := (&service.InboundService{}).GetInboundsFor(user)
	if err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, rows, nil)
}

func (a *ClientsController) history(c *gin.Context) {
	before, _ := strconv.ParseInt(c.Query("before"), 10, 64)
	result, err := accountService.AccountHistory(session.GetLoginUser(c), c.Param("email"), before)
	jsonObj(c, result, err)
}

// enrichClientGroupTiers attaches each group's resolved plan badge(s) and walletEnforced
// flag strictly read-only (never creating an owner_wallets row for legacy non-wallet accounts).
func enrichClientGroupTiers(user *model.User, rows []service.GroupView) {
	if user == nil || len(rows) == 0 {
		return
	}
	db := database.GetDB()
	if db == nil || !db.Migrator().HasTable(&model.GroupTier{}) {
		return
	}

	var allTiers []model.GroupTier
	if err := db.Order("sort_order ASC, id ASC").Find(&allTiers).Error; err != nil {
		return
	}
	database.SortGroupTiersCanonical(allTiers)
	tierByID := make(map[int]service.GroupTierBadge, len(allTiers))
	for _, t := range allTiers {
		tierByID[t.ID] = service.GroupTierBadge{
			ID:       t.ID,
			Name:     t.Name,
			BadgeKey: t.BadgeKey,
			ColorHex: t.ColorHex,
		}
	}

	isPanelOwner := !user.IsReseller && user.IsPanelOwner
	walletEnforced := false
	parentUserID := 0
	if !isPanelOwner && db.Migrator().HasTable(&model.OwnerWallet{}) {
		var w model.OwnerWallet
		if err := db.Select("id, parent_user_id").Where("owner_user_id = ?", user.Id).First(&w).Error; err == nil && w.ID > 0 {
			walletEnforced = true
			parentUserID = w.ParentUserID
		}
	}

	ownGroupTiers := map[int][]int{}
	parentGroupTiers := map[int][]int{}
	if !isPanelOwner && db.Migrator().HasTable(&model.ResellerTierPrice{}) {
		parseIDs := func(raw string) []int {
			var ids []int
			if raw != "" {
				_ = json.Unmarshal([]byte(raw), &ids)
			}
			return ids
		}
		var ownRows []model.ResellerTierPrice
		if err := db.Select("tier_id, group_ids_json").Where("reseller_user_id = ?", user.Id).Order("updated_at DESC, id DESC").Find(&ownRows).Error; err == nil {
			for _, sr := range ownRows {
				for _, gid := range parseIDs(sr.GroupIDsJSON) {
					if gid > 0 {
						ownGroupTiers[gid] = append(ownGroupTiers[gid], sr.TierID)
					}
				}
			}
		}
		if parentUserID > 0 {
			var pRows []model.ResellerTierPrice
			if err := db.Select("tier_id, group_ids_json").Where("reseller_user_id = ?", parentUserID).Order("updated_at DESC, id DESC").Find(&pRows).Error; err == nil {
				for _, pr := range pRows {
					for _, gid := range parseIDs(pr.GroupIDsJSON) {
						if gid > 0 {
							parentGroupTiers[gid] = append(parentGroupTiers[gid], pr.TierID)
						}
					}
				}
			}
		}
	}

	for i := range rows {
		rows[i].WalletEnforced = walletEnforced
		addSingleBadge := func(tid int) bool {
			if b, ok := tierByID[tid]; ok {
				rows[i].Tiers = []service.GroupTierBadge{b}
				return true
			}
			return false
		}
		if isPanelOwner {
			if rows[i].TierID != nil && *rows[i].TierID > 0 {
				addSingleBadge(*rows[i].TierID)
			}
			continue
		}
		// Strictly show a single tier per group: owner override (most recent first),
		// then parent override (most recent first), then global ClientGroup.TierID.
		matched := false
		for _, tid := range ownGroupTiers[rows[i].ID] {
			if addSingleBadge(tid) {
				matched = true
				break
			}
		}
		if !matched {
			for _, tid := range parentGroupTiers[rows[i].ID] {
				if addSingleBadge(tid) {
					matched = true
					break
				}
			}
		}
		if !matched && rows[i].TierID != nil && *rows[i].TierID > 0 {
			addSingleBadge(*rows[i].TierID)
		}
	}
}

