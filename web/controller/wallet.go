package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/entity"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"gorm.io/gorm"
)

// registerWalletRoutes registers all v1.1.6 Tiered Group Wallet Billing routes.
// ALL write/pricing/tier/topup/queued-batch/limit/adjustment endpoints are strictly
// guarded by requireWalletSuperAdmin() returning HTTP 403 Forbidden for Admin/Reseller.
func registerWalletRoutes(api *gin.RouterGroup) {
	w := api.Group("/wallet")

	// Read / self-service routes (viewer + owner isolation inside handlers).
	viewer := w.Group("", requireWalletViewer())
	viewer.GET("/dashboard", getWalletDashboardHandler)
	viewer.GET("/ledger", listWalletLedgerHandler)
	viewer.GET("/ledger/export.csv", exportWalletLedgerCSVHandler)
	viewer.GET("/tiers", listWalletTiersHandler)
	viewer.GET("/topup-requests", listWalletTopupRequestsHandler)
	viewer.POST("/topup-requests", createWalletTopupRequestHandler)
	viewer.POST("/topup-requests/:id/approve", approveTopupRequestHandler)
	viewer.POST("/topup-requests/:id/reject", rejectTopupRequestHandler)
	viewer.POST("/owners/:ownerId/adjust", adjustOwnerWalletHandler)
	viewer.POST("/owners/:ownerId/limits", updateOwnerWalletLimitsHandler)
	viewer.POST("/topup", topupWalletBatchHandler)
	viewer.POST("/preview-hold", previewWalletHoldHandler)
	viewer.GET("/currency", getWalletCurrencyHandler)
	viewer.GET("/owners", listWalletOwnersHandler)
	viewer.GET("/groups", listWalletGroupsHandler)
	viewer.GET("/owner-tier-prices", listOwnerTierPricesHandler)
	viewer.POST("/owner-tier-prices", setOwnerTierPriceHandler)
	viewer.GET("/reseller-tier-prices", listResellerTierPricesHandler)
	viewer.POST("/reseller-tier-prices", setResellerTierPriceHandler)

	// Super Admin / Panel Owner ONLY routes (explicit HTTP 403 Forbidden on negative tests).
	admin := w.Group("", requireWalletSuperAdmin())
	admin.POST("/currency", setWalletCurrencyHandler)
	admin.POST("/tiers", createWalletTierHandler)
	admin.PUT("/tiers/:id", updateWalletTierHandler)
	admin.DELETE("/tiers/:id", deleteWalletTierHandler)
	admin.POST("/groups/:groupId/tier", assignGroupTierHandler)
	admin.POST("/batches/:id/cancel", cancelQueuedBatchHandler)
	registerSubResellerRoutes(w)
}

func resolveTargetOwnerID(c *gin.Context, caller *model.User, raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return caller.Id, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		c.JSON(http.StatusBadRequest, entity.Msg{Success: false, Msg: "invalid ownerId"})
		return 0, false
	}
	if n != caller.Id && !isWalletSuperAdmin(caller) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
		return 0, false
	}
	return n, true
}

func getWalletDashboardHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	ownerID, ok := resolveTargetOwnerID(c, caller, c.Query("ownerId"))
	if !ok {
		return
	}
	dto, err := database.GetWalletDashboard(db, ownerID, time.Now().UTC())
	jsonObj(c, dto, err)
}

func sortGroupTiersCanonical(tiers []model.GroupTier) {
	database.SortGroupTiersCanonical(tiers)
}

func listWalletTiersHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	var tiers []model.GroupTier
	if err := db.Order("sort_order ASC, id ASC").Find(&tiers).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	sortGroupTiersCanonical(tiers)
	jsonObj(c, tiers, nil)
}

func listWalletLedgerHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	ownerID, ok := resolveTargetOwnerID(c, caller, c.Query("ownerId"))
	if !ok {
		return
	}
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("pageSize", "25"))
	f := database.WalletLedgerFilter{
		OwnerUserID: ownerID,
		EventType:   c.Query("eventType"),
		Page:        page,
		PageSize:    pageSize,
	}
	if raw := strings.TrimSpace(c.Query("from")); raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			f.From = &t
		}
	}
	if raw := strings.TrimSpace(c.Query("to")); raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			f.To = &t
		}
	}
	rows, total, err := database.QueryWalletLedger(db, f)
	if err != nil {
		jsonObj(c, nil, err)
		return
	}
	accountIDs := make([]int, 0, len(rows))
	actorIDs := make([]int, 0, len(rows))
	seenAcc := map[int]bool{}
	seenAct := map[int]bool{}
	for _, r := range rows {
		if r.AccountID > 0 && !seenAcc[r.AccountID] {
			seenAcc[r.AccountID] = true
			accountIDs = append(accountIDs, r.AccountID)
		}
		if r.ActorUserID > 0 && !seenAct[r.ActorUserID] {
			seenAct[r.ActorUserID] = true
			actorIDs = append(actorIDs, r.ActorUserID)
		}
	}
	clientNames := map[int]string{}
	if len(accountIDs) > 0 {
		var accs []struct {
			Id    int
			Email string
		}
		_ = db.Model(&model.Account{}).Select("id, email").Where("id IN ?", accountIDs).Find(&accs).Error
		for _, a := range accs {
			clientNames[a.Id] = a.Email
		}
	}
	actorNames := map[int]string{}
	if len(actorIDs) > 0 {
		var users []struct {
			Id       int
			Username string
		}
		_ = db.Model(&model.User{}).Select("id, username").Where("id IN ?", actorIDs).Find(&users).Error
		for _, u := range users {
			actorNames[u.Id] = u.Username
		}
	}
	type ledgerRowView struct {
		model.WalletLedger
		ClientName string `json:"clientName"`
		ActorName  string `json:"actorName"`
	}
	out := make([]ledgerRowView, 0, len(rows))
	for _, r := range rows {
		cn := clientNames[r.AccountID]
		if cn == "" && r.AccountID > 0 {
			cn = fmt.Sprintf("#%d", r.AccountID)
		}
		an := actorNames[r.ActorUserID]
		if an == "" && r.ActorUserID > 0 {
			an = fmt.Sprintf("#%d", r.ActorUserID)
		}
		out = append(out, ledgerRowView{
			WalletLedger: r,
			ClientName:   cn,
			ActorName:    an,
		})
	}
	jsonObj(c, gin.H{"rows": out, "total": total, "page": f.Page, "pageSize": f.PageSize}, nil)
}

func exportWalletLedgerCSVHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		c.JSON(http.StatusInternalServerError, entity.Msg{Success: false, Msg: "database unavailable"})
		return
	}
	caller := session.GetLoginUser(c)
	ownerID, ok := resolveTargetOwnerID(c, caller, c.Query("ownerId"))
	if !ok {
		return
	}
	rows, _, err := database.QueryWalletLedger(db, database.WalletLedgerFilter{
		OwnerUserID: ownerID,
		EventType:   c.Query("eventType"),
		Page:        1,
		PageSize:    200,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, entity.Msg{Success: false, Msg: err.Error()})
		return
	}
	data, err := database.ExportWalletLedgerCSV(rows)
	if err != nil {
		c.JSON(http.StatusInternalServerError, entity.Msg{Success: false, Msg: err.Error()})
		return
	}
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=\"wallet-ledger-%d.csv\"", ownerID))
	c.Data(http.StatusOK, "text/csv; charset=utf-8", data)
}

type walletTierForm struct {
	Name            string `json:"name" form:"name"`
	BadgeKey        string `json:"badgeKey" form:"badgeKey"`
	ColorHex        string `json:"colorHex" form:"colorHex"`
	SortOrder       int    `json:"sortOrder" form:"sortOrder"`
	Enabled         *bool  `json:"enabled" form:"enabled"`
	PricePerGiB     int64  `json:"pricePerGib" form:"pricePerGib"`
	Currency        string `json:"currency" form:"currency"`
	MaxDownloadKbps int64  `json:"maxDownloadKbps" form:"maxDownloadKbps"`
	MaxUploadKbps   int64  `json:"maxUploadKbps" form:"maxUploadKbps"`
	MaxClients      int    `json:"maxClients" form:"maxClients"`
	GroupIDs        []int  `json:"groupIds" form:"groupIds"`
	SyncGroups      bool   `json:"syncGroups" form:"syncGroups"`
}

func checkTierGroupConflicts(db *gorm.DB, tierID int, groupIDs []int) error {
	if len(groupIDs) == 0 {
		return nil
	}
	want := make([]int, 0, len(groupIDs))
	seen := make(map[int]bool, len(groupIDs))
	for _, gid := range groupIDs {
		if gid > 0 && !seen[gid] {
			seen[gid] = true
			want = append(want, gid)
		}
	}
	if len(want) == 0 {
		return nil
	}
	var conflicts []model.ClientGroup
	if err := db.Select("id, name, tier_id").Where("id IN ? AND tier_id IS NOT NULL AND tier_id <> ?", want, tierID).Find(&conflicts).Error; err != nil {
		return err
	}
	if len(conflicts) == 0 {
		return nil
	}
	g := conflicts[0]
	tierName := fmt.Sprintf("#%d", *g.TierID)
	var otherTier model.GroupTier
	if err := db.Select("name").Where("id = ?", *g.TierID).First(&otherTier).Error; err == nil && strings.TrimSpace(otherTier.Name) != "" {
		tierName = otherTier.Name
	}
	return fmt.Errorf("group %q is already assigned to tier %q", g.Name, tierName)
}

func syncTierGroups(db *gorm.DB, tierID int, groupIDs []int) error {
	if tierID <= 0 {
		return nil
	}
	if err := checkTierGroupConflicts(db, tierID, groupIDs); err != nil {
		return err
	}
	want := make(map[int]bool, len(groupIDs))
	for _, gid := range groupIDs {
		if gid > 0 {
			want[gid] = true
		}
	}
	var current []model.ClientGroup
	if err := db.Select("id, tier_id").Where("tier_id = ?", tierID).Find(&current).Error; err != nil {
		return err
	}
	for _, g := range current {
		if !want[g.ID] {
			if err := database.AssignGroupToTier(db, g.ID, nil); err != nil {
				return err
			}
		}
	}
	tid := tierID
	for gid := range want {
		if err := database.AssignGroupToTier(db, gid, &tid); err != nil {
			return err
		}
	}
	return nil
}

func createWalletTierHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	var f walletTierForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	if len(f.GroupIDs) > 0 {
		if err := checkTierGroupConflicts(db, 0, f.GroupIDs); err != nil {
			c.JSON(http.StatusBadRequest, entity.Msg{Success: false, Msg: err.Error()})
			return
		}
	}
	enabled := true
	if f.Enabled != nil {
		enabled = *f.Enabled
	}
	tier := &model.GroupTier{
		Name:            f.Name,
		BadgeKey:        f.BadgeKey,
		ColorHex:        f.ColorHex,
		SortOrder:       f.SortOrder,
		Enabled:         enabled,
		PricePerGiB:     f.PricePerGiB,
		Currency:        f.Currency,
		MaxDownloadKbps: f.MaxDownloadKbps,
		MaxUploadKbps:   f.MaxUploadKbps,
		MaxClients:      f.MaxClients,
	}
	err := database.CreateGroupTier(db, tier)
	if err == nil && (len(f.GroupIDs) > 0 || f.SyncGroups) {
		err = syncTierGroups(db, tier.ID, f.GroupIDs)
	}
	jsonObj(c, tier, err)
}

func updateWalletTierHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var f walletTierForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	if len(f.GroupIDs) > 0 || f.SyncGroups {
		if err := checkTierGroupConflicts(db, id, f.GroupIDs); err != nil {
			c.JSON(http.StatusBadRequest, entity.Msg{Success: false, Msg: err.Error()})
			return
		}
	}
	patch := map[string]any{
		"name":              f.Name,
		"badge_key":         f.BadgeKey,
		"color_hex":         f.ColorHex,
		"sort_order":        f.SortOrder,
		"price_per_gib":     f.PricePerGiB,
		"currency":          f.Currency,
		"max_download_kbps": f.MaxDownloadKbps,
		"max_upload_kbps":   f.MaxUploadKbps,
		"max_clients":       f.MaxClients,
	}
	if f.Enabled != nil {
		patch["enabled"] = *f.Enabled
	}
	updated, err := database.UpdateGroupTier(db, id, patch)
	if err == nil && (len(f.GroupIDs) > 0 || f.SyncGroups) {
		err = syncTierGroups(db, id, f.GroupIDs)
	}
	jsonObj(c, updated, err)
}

func listWalletGroupsHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	var groups []model.ClientGroup
	q := db.Select("id, name, tier_id").Order("id ASC")
	if !isWalletSuperAdmin(caller) {
		rawAllowed := ""
		var w model.OwnerWallet
		if err := db.Select("allowed_group_ids_json").Where("owner_user_id = ?", caller.Id).First(&w).Error; err == nil {
			rawAllowed = w.AllowedGroupIDsJSON
		}
		allowed := database.ResolveWalletAllowedGroupIDs(db, caller.Id, rawAllowed)
		if len(allowed) > 0 {
			q = q.Where("id IN ?", allowed)
		} else {
			// Reseller with no explicitly allowed groups sees none.
			jsonObj(c, []model.ClientGroup{}, nil)
			return
		}
	}
	if err := q.Find(&groups).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, groups, nil)
}

func deleteWalletTierHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	err = database.DeleteGroupTier(db, id)
	jsonMsg(c, "", err)
}

type assignGroupTierForm struct {
	TierID *int `json:"tierId" form:"tierId"`
}

func assignGroupTierHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	groupID, err := strconv.Atoi(c.Param("groupId"))
	if err != nil || groupID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var f assignGroupTierForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	err = database.AssignGroupToTier(db, groupID, f.TierID)
	jsonMsg(c, "", err)
}

type topupWalletForm struct {
	OwnerUserID    int    `json:"ownerUserId" form:"ownerUserId"`
	Amount         int64  `json:"amount" form:"amount"`
	DurationDays   int    `json:"durationDays" form:"durationDays"`
	Mode           string `json:"mode" form:"mode"` // active | queued
	Priority       int    `json:"priority" form:"priority"`
	Note           string `json:"note" form:"note"`
	IdempotencyKey string `json:"idempotencyKey" form:"idempotencyKey"`
}

func topupWalletBatchHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	var f topupWalletForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	if strings.TrimSpace(f.IdempotencyKey) == "" {
		f.IdempotencyKey = fmt.Sprintf("topup:%d:%d:%d", f.OwnerUserID, f.Amount, time.Now().UnixNano())
	}
	caller := session.GetLoginUser(c)
	if !isWalletSuperAdmin(caller) {
		if !canManageOwnerTierPrice(db, caller, f.OwnerUserID) {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
			return
		}
		err := database.TransferWalletCredit(db, database.TransferWalletCreditInput{
			ParentUserID:   caller.Id,
			ChildUserID:    f.OwnerUserID,
			Amount:         f.Amount,
			DurationDays:   f.DurationDays,
			Note:           f.Note,
			ActorUserID:    caller.Id,
			ActorIsOwner:   false,
			IdempotencyKey: f.IdempotencyKey,
		})
		jsonObj(c, gin.H{"transferred": err == nil}, err)
		return
	}
	batch, activated, err := database.TopupWalletBatch(db, database.TopupWalletBatchInput{
		OwnerUserID:    f.OwnerUserID,
		Amount:         f.Amount,
		DurationDays:   f.DurationDays,
		Mode:           f.Mode,
		Priority:       f.Priority,
		Note:           f.Note,
		ActorUserID:    caller.Id,
		IdempotencyKey: f.IdempotencyKey,
	})
	jsonObj(c, gin.H{"batch": batch, "autoActivated": activated}, err)
}

type cancelBatchForm struct {
	Note           string `json:"note" form:"note"`
	IdempotencyKey string `json:"idempotencyKey" form:"idempotencyKey"`
}

func cancelQueuedBatchHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var f cancelBatchForm
	_ = c.ShouldBind(&f)
	if strings.TrimSpace(f.IdempotencyKey) == "" {
		f.IdempotencyKey = fmt.Sprintf("cancel-batch:%d:%d", id, time.Now().UnixNano())
	}
	caller := session.GetLoginUser(c)
	b, err := database.CancelQueuedBatch(db, id, caller.Id, f.IdempotencyKey, f.Note, time.Now().UTC())
	jsonObj(c, b, err)
}

type ownerLimitsForm struct {
	MaxClients      int   `json:"maxClients" form:"maxClients"`
	DailySpendCap   int64 `json:"dailySpendCap" form:"dailySpendCap"`
	MonthlySpendCap int64 `json:"monthlySpendCap" form:"monthlySpendCap"`
}

func updateOwnerWalletLimitsHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	ownerID, err := strconv.Atoi(c.Param("ownerId"))
	if err != nil || ownerID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	caller := session.GetLoginUser(c)
	if !canManageOwnerTierPrice(db, caller, ownerID) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
		return
	}
	var f ownerLimitsForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	w, err := database.UpdateOwnerWalletLimits(db, ownerID, f.MaxClients, f.DailySpendCap, f.MonthlySpendCap)
	jsonObj(c, w, err)
}

type adjustWalletForm struct {
	Delta          int64  `json:"delta" form:"delta"`
	Note           string `json:"note" form:"note"`
	IdempotencyKey string `json:"idempotencyKey" form:"idempotencyKey"`
}

func canManageAllCredits(caller *model.User) bool {
	if caller == nil || !caller.Enable {
		return false
	}
	return isWalletSuperAdmin(caller) || (!caller.IsReseller && !caller.IsSuperAdmin && caller.EffectivePermissions().Has(model.PermManageCredits))
}

func adjustOwnerWalletHandler(c *gin.Context) {
	caller := session.GetLoginUser(c)
	canAll := canManageAllCredits(caller)
	db := database.GetDB()
	if !canAll && (caller == nil || !caller.IsReseller || db == nil) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "Super Admin only: wallet mutation forbidden"})
		return
	}
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	ownerID, err := strconv.Atoi(c.Param("ownerId"))
	if err != nil || ownerID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var f adjustWalletForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	if strings.TrimSpace(f.IdempotencyKey) == "" {
		f.IdempotencyKey = fmt.Sprintf("adjust:%d:%d:%d", ownerID, f.Delta, time.Now().UnixNano())
	}
	if canAll {
		w, err := database.AdjustOwnerWallet(db, ownerID, f.Delta, caller.Id, f.IdempotencyKey, f.Note, time.Now().UTC())
		jsonObj(c, w, err)
		return
	}
	if ownerID == caller.Id {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "forbidden"})
		return
	}
	w, err := database.AdjustSubResellerWalletByParent(db, caller.Id, ownerID, f.Delta, f.IdempotencyKey, f.Note, time.Now().UTC())
	if errors.Is(err, database.ErrSubResellerAccessDenied) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "forbidden"})
		return
	}
	jsonObj(c, w, err)
}

type topupRequestForm struct {
	Amount       int64  `json:"amount" form:"amount"`
	DurationDays int    `json:"durationDays" form:"durationDays"`
	TrackingCode string `json:"trackingCode" form:"trackingCode"`
	Note         string `json:"note" form:"note"`
	ReceiptName  string `json:"receiptName" form:"receiptName"`
	ReceiptData  string `json:"receiptData" form:"receiptData"`
}

func isAllowedReceiptDataURL(data string) bool {
	if data == "" {
		return true
	}
	if len(data) > 2*1024*1024+1024 { // ~2 MB max encoded
		return false
	}
	for _, prefix := range []string{
		"data:image/png;base64,",
		"data:image/jpeg;base64,",
		"data:image/jpg;base64,",
		"data:image/webp;base64,",
		"data:application/pdf;base64,",
	} {
		if strings.HasPrefix(data, prefix) {
			return true
		}
	}
	return false
}

func createWalletTopupRequestHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	var f topupRequestForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	if !isAllowedReceiptDataURL(f.ReceiptData) {
		jsonObj(c, nil, errors.New("invalid receipt file: allowed PNG/JPEG/WEBP/PDF up to 1.5 MB"))
		return
	}
	caller := session.GetLoginUser(c)
	req, err := database.CreateTopupRequest(db, caller.Id, f.Amount, f.DurationDays, f.TrackingCode, f.Note)
	if err != nil {
		jsonObj(c, nil, err)
		return
	}
	if f.ReceiptData != "" {
		name := strings.TrimSpace(f.ReceiptName)
		if name == "" {
			name = "receipt"
		}
		if len(name) > 200 {
			name = name[:200]
		}
		_ = db.Model(req).Updates(map[string]any{
			"receipt_name": name,
			"receipt_data": f.ReceiptData,
		}).Error
		req.ReceiptName = name
		req.ReceiptData = f.ReceiptData
	}
	jsonObj(c, req, nil)
}

func canReviewAllTopupRequests(caller *model.User) bool {
	if caller == nil || !caller.Enable {
		return false
	}
	return isWalletSuperAdmin(caller) || (!caller.IsReseller && !caller.IsSuperAdmin && caller.EffectivePermissions().Has(model.PermViewResellerActivity))
}

func listWalletTopupRequestsHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	canReviewAll := canReviewAllTopupRequests(caller)
	q := db.Model(&model.WalletTopupRequest{}).Order("id DESC")
	if !canReviewAll {
		allowedIDs := []int{caller.Id}
		if caller.IsReseller && db.Migrator().HasTable(&model.OwnerWallet{}) {
			var childIDs []int
			if err := db.Model(&model.OwnerWallet{}).Where("parent_user_id = ?", caller.Id).Pluck("owner_user_id", &childIDs).Error; err == nil {
				allowedIDs = append(allowedIDs, childIDs...)
			}
		}
		q = q.Where("owner_user_id IN ?", allowedIDs)
	}
	var reqs []model.WalletTopupRequest
	if err := q.Limit(100).Find(&reqs).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	defaultCur := "IRT"
	var curSetting model.Setting
	if err := db.Where("key = ?", "panelWalletCurrency").First(&curSetting).Error; err == nil {
		if v := strings.ToUpper(strings.TrimSpace(curSetting.Value)); v != "" {
			defaultCur = v
		}
	}
	userNames := make(map[int]string)
	walletCurs := make(map[int]string)
	if len(reqs) > 0 {
		ids := make([]int, 0, len(reqs))
		seen := make(map[int]struct{}, len(reqs))
		for _, r := range reqs {
			if _, ok := seen[r.OwnerUserID]; !ok {
				seen[r.OwnerUserID] = struct{}{}
				ids = append(ids, r.OwnerUserID)
			}
		}
		var users []model.User
		if err := db.Select("id", "username").Where("id IN ?", ids).Find(&users).Error; err == nil {
			for _, u := range users {
				userNames[u.Id] = u.Username
			}
		}
		if db.Migrator().HasTable(&model.OwnerWallet{}) {
			var wallets []model.OwnerWallet
			if err := db.Select("owner_user_id", "currency").Where("owner_user_id IN ?", ids).Find(&wallets).Error; err == nil {
				for _, w := range wallets {
					if cur := strings.ToUpper(strings.TrimSpace(w.Currency)); cur != "" {
						walletCurs[w.OwnerUserID] = cur
					}
				}
			}
		}
	}
	type topupRequestDTO struct {
		model.WalletTopupRequest
		OwnerUsername string `json:"ownerUsername,omitempty"`
		Currency      string `json:"currency,omitempty"`
		IsIncoming    bool   `json:"isIncoming"`
	}
	out := make([]topupRequestDTO, 0, len(reqs))
	for _, r := range reqs {
		cur := walletCurs[r.OwnerUserID]
		if cur == "" {
			cur = defaultCur
		}
		out = append(out, topupRequestDTO{
			WalletTopupRequest: r,
			OwnerUsername:      userNames[r.OwnerUserID],
			Currency:           cur,
			IsIncoming:         canReviewAll || r.OwnerUserID != caller.Id,
		})
	}
	jsonObj(c, out, nil)
}

type approveTopupForm struct {
	Mode string `json:"mode" form:"mode"` // active | queued
}

func approveTopupRequestHandler(c *gin.Context) {
	caller := session.GetLoginUser(c)
	canReviewAll := canReviewAllTopupRequests(caller)
	db := database.GetDB()
	if !canReviewAll && (caller == nil || !caller.IsReseller || db == nil) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "Super Admin only: wallet mutation forbidden"})
		return
	}
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var f approveTopupForm
	_ = c.ShouldBind(&f)
	if canReviewAll {
		req, batch, err := database.ApproveTopupRequest(db, id, caller.Id, f.Mode, time.Now().UTC())
		jsonObj(c, gin.H{"request": req, "batch": batch}, err)
		return
	}
	req, batch, err := database.ApproveTopupRequestByParent(db, id, caller.Id, f.Mode, time.Now().UTC())
	if errors.Is(err, database.ErrSubResellerAccessDenied) || errors.Is(err, database.ErrWalletTopupReqNotFound) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "forbidden"})
		return
	}
	jsonObj(c, gin.H{"request": req, "batch": batch}, err)
}

type rejectTopupForm struct {
	Note string `json:"note" form:"note"`
}

func rejectTopupRequestHandler(c *gin.Context) {
	caller := session.GetLoginUser(c)
	canReviewAll := canReviewAllTopupRequests(caller)
	db := database.GetDB()
	if !canReviewAll && (caller == nil || !caller.IsReseller || db == nil) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "Super Admin only: wallet mutation forbidden"})
		return
	}
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	if !canReviewAll {
		var req model.WalletTopupRequest
		if err := db.Select("id", "owner_user_id").First(&req, id).Error; err != nil {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "forbidden"})
			return
		}
		var child model.OwnerWallet
		if err := db.Select("owner_user_id", "parent_user_id").Where("owner_user_id = ?", req.OwnerUserID).First(&child).Error; err != nil || req.OwnerUserID == caller.Id || child.ParentUserID != caller.Id {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "forbidden"})
			return
		}
	}
	var f rejectTopupForm
	_ = c.ShouldBind(&f)
	req, err := database.RejectTopupRequest(db, id, caller.Id, f.Note, time.Now().UTC())
	jsonObj(c, req, err)
}

type previewHoldForm struct {
	GroupIDs       []int `json:"groupIds" form:"groupIds"`
	AllocatedBytes int64 `json:"allocatedBytes" form:"allocatedBytes"`
	OwnerUserID    int   `json:"ownerUserId" form:"ownerUserId"`
}

func previewWalletHoldHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	var f previewHoldForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	caller := session.GetLoginUser(c)
	ownerID := caller.Id
	if f.OwnerUserID > 0 && isWalletSuperAdmin(caller) {
		ownerID = f.OwnerUserID
	}
	var groups []model.ClientGroup
	if len(f.GroupIDs) > 0 {
		_ = db.Where("id IN ?", f.GroupIDs).Find(&groups).Error
	}
	tierIDs := []int{}
	seen := map[int]bool{}
	for _, g := range groups {
		if g.TierID != nil && *g.TierID > 0 && !seen[*g.TierID] {
			seen[*g.TierID] = true
			tierIDs = append(tierIDs, *g.TierID)
		}
	}
	var tiers []model.GroupTier
	if len(tierIDs) > 0 {
		_ = db.Where("id IN ?", tierIDs).Find(&tiers).Error
	}
	var maxTier *model.GroupTier
	var effDown, effUp int64
	for i := range tiers {
		t := &tiers[i]
		if maxTier == nil || t.PricePerGiB > maxTier.PricePerGiB {
			maxTier = t
		}
		if t.MaxDownloadKbps > 0 && (effDown == 0 || t.MaxDownloadKbps < effDown) {
			effDown = t.MaxDownloadKbps
		}
		if t.MaxUploadKbps > 0 && (effUp == 0 || t.MaxUploadKbps < effUp) {
			effUp = t.MaxUploadKbps
		}
	}
	var w model.OwnerWallet
	_ = db.Where("owner_user_id = ?", ownerID).First(&w).Error
	var holdAmount int64
	if maxTier != nil && f.AllocatedBytes > 0 {
		holdAmount = (f.AllocatedBytes * maxTier.PricePerGiB) / model.BytesPerGiB
	}
	canAfford := w.AvailableBalance >= holdAmount
	rawTierSnap, _ := json.Marshal(tiers)
	jsonObj(c, gin.H{
		"maxTier":          maxTier,
		"holdAmount":       holdAmount,
		"availableBalance": w.AvailableBalance,
		"balanceAfter":     w.AvailableBalance - holdAmount,
		"effectiveDownKbps": effDown,
		"effectiveUpKbps":   effUp,
		"canAfford":         canAfford,
		"tiersJson":         string(rawTierSnap),
	}, nil)
}

var supportedWalletCurrencies = []string{
	"USD", "IRT", "RUB", "TRY", "EUR", "GBP", "AED", "CNY", "JPY", "BRL", "UAH", "IDR", "VND", "EGP",
}

func defaultCurrencyForLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "fa-ir", "fa_ir", "fa":
		return "IRT"
	case "ru-ru", "ru_ru", "ru":
		return "RUB"
	case "tr-tr", "tr_tr", "tr":
		return "TRY"
	case "ar-eg", "ar_eg", "ar":
		return "EGP"
	case "ja-jp", "ja_jp", "ja":
		return "JPY"
	case "pt-br", "pt_br", "pt":
		return "BRL"
	case "uk-ua", "uk_ua", "uk":
		return "UAH"
	case "id-id", "id_id", "id":
		return "IDR"
	case "vi-vn", "vi_vn", "vi":
		return "VND"
	case "zh-cn", "zh_cn", "zh-tw", "zh_tw", "zh":
		return "CNY"
	case "es-es", "es_es", "es":
		return "EUR"
	default:
		return "USD"
	}
}

func isSupportedCurrency(cur string) bool {
	for _, s := range supportedWalletCurrencies {
		if s == cur {
			return true
		}
	}
	return false
}

func getWalletCurrencyHandler(c *gin.Context) {
	db := database.GetDB()
	cur := defaultCurrencyForLang(c.GetString("lang"))
	var txCount int64
	if db != nil {
		var s model.Setting
		if err := db.Where("key = ?", "panelWalletCurrency").First(&s).Error; err == nil {
			cand := strings.ToUpper(strings.TrimSpace(s.Value))
			if isSupportedCurrency(cand) {
				cur = cand
			}
		}
		if db.Migrator().HasTable(&model.WalletLedger{}) {
			_ = db.Model(&model.WalletLedger{}).Count(&txCount).Error
		}
	}
	jsonObj(c, gin.H{
		"currency":        cur,
		"supported":       supportedWalletCurrencies,
		"defaultForLang":  defaultCurrencyForLang(c.GetString("lang")),
		"hasTransactions": txCount > 0,
	}, nil)
}

func setWalletCurrencyHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	var req struct {
		Currency      string `json:"currency" form:"currency"`
		ConfirmUnlock bool   `json:"confirmUnlock" form:"confirmUnlock"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	cur := strings.ToUpper(strings.TrimSpace(req.Currency))
	if !isSupportedCurrency(cur) {
		jsonObj(c, nil, errors.New("unsupported currency"))
		return
	}
	if db.Migrator().HasTable(&model.WalletLedger{}) {
		var txCount int64
		if err := db.Model(&model.WalletLedger{}).Count(&txCount).Error; err == nil && txCount > 0 && !req.ConfirmUnlock {
			jsonObj(c, nil, errors.New("currency is soft-locked after existing ledger transactions; confirm unlock explicitly"))
			return
		}
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		var s model.Setting
		if findErr := tx.Where("key = ?", "panelWalletCurrency").First(&s).Error; findErr == nil {
			if err := tx.Model(&model.Setting{}).Where("id = ?", s.Id).Update("value", cur).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Create(&model.Setting{Key: "panelWalletCurrency", Value: cur}).Error; err != nil {
				return err
			}
		}
		// Only update the panel default currency setting; preserve currencies
		// already configured on existing plans and reseller wallets.
		return nil
	})
	jsonObj(c, gin.H{"currency": cur}, err)
}

func canManageOwnerTierPrice(db *gorm.DB, caller *model.User, targetOwnerID int) bool {
	if caller == nil || targetOwnerID <= 0 {
		return false
	}
	if isWalletSuperAdmin(caller) {
		return true
	}
	if db == nil {
		return false
	}
	var w model.OwnerWallet
	if err := db.Select("parent_user_id").Where("owner_user_id = ?", targetOwnerID).First(&w).Error; err != nil {
		return false
	}
	return w.ParentUserID == caller.Id
}

func listOwnerTierPricesHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	ownerID, _ := strconv.Atoi(strings.TrimSpace(c.Query("ownerUserId")))
	if ownerID <= 0 {
		ownerID = caller.Id
	}
	if ownerID != caller.Id && !canManageOwnerTierPrice(db, caller, ownerID) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "forbidden"})
		return
	}
	var rows []model.OwnerTierPrice
	if err := db.Where("owner_user_id = ?", ownerID).Order("tier_id ASC").Find(&rows).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, rows, nil)
}

func setOwnerTierPriceHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	var req struct {
		OwnerUserID int   `json:"ownerUserId" form:"ownerUserId"`
		TierID      int   `json:"tierId" form:"tierId"`
		PricePerGiB int64 `json:"pricePerGib" form:"pricePerGib"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	if req.OwnerUserID <= 0 || req.TierID <= 0 || req.PricePerGiB < 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	if !canManageOwnerTierPrice(db, caller, req.OwnerUserID) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "only panel owner or direct parent reseller can set custom tier pricing"})
		return
	}
	var row model.OwnerTierPrice
	err := db.Where("owner_user_id = ? AND tier_id = ?", req.OwnerUserID, req.TierID).First(&row).Error
	if err == nil {
		err = db.Model(&model.OwnerTierPrice{}).Where("id = ?", row.ID).Updates(map[string]any{
			"price_per_gib":  req.PricePerGiB,
			"set_by_user_id": caller.Id,
			"updated_at":     time.Now(),
		}).Error
		row.PricePerGiB = req.PricePerGiB
	} else if errors.Is(err, gorm.ErrRecordNotFound) {
		row = model.OwnerTierPrice{
			OwnerUserID: req.OwnerUserID,
			TierID:      req.TierID,
			PricePerGiB: req.PricePerGiB,
			SetByUserID: caller.Id,
			UpdatedAt:   time.Now(),
		}
		err = db.Create(&row).Error
	}
	jsonObj(c, row, err)
}

func listResellerTierPricesHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	targetID := caller.Id
	if raw := strings.TrimSpace(c.Query("resellerUserId")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			c.JSON(http.StatusBadRequest, entity.Msg{Success: false, Msg: "invalid resellerUserId"})
			return
		}
		if n != caller.Id && !isWalletSuperAdmin(caller) {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "forbidden"})
			return
		}
		targetID = n
	}
	var rows []model.ResellerTierPrice
	if db.Migrator().HasTable(&model.ResellerTierPrice{}) {
		if err := db.Where("reseller_user_id = ?", targetID).Order("tier_id ASC").Find(&rows).Error; err != nil {
			jsonObj(c, nil, err)
			return
		}
	}
	if rows == nil {
		rows = []model.ResellerTierPrice{}
	}
	jsonObj(c, rows, nil)
}

func setResellerTierPriceHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	if !isWalletSuperAdmin(caller) && !caller.AllowResellerMenu {
		// Check OwnerWallet.CanCreateResellers for callers whose flag lives on wallet policy.
		var w model.OwnerWallet
		if err := db.Select("can_create_resellers").Where("owner_user_id = ?", caller.Id).First(&w).Error; err != nil || !w.CanCreateResellers {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
			return
		}
	}
	var req struct {
		ResellerUserID  int   `json:"resellerUserId" form:"resellerUserId"`
		TierID          int   `json:"tierId" form:"tierId"`
		PricePerGiB     int64 `json:"pricePerGib" form:"pricePerGib"`
		MaxDownloadKbps int64 `json:"maxDownloadKbps" form:"maxDownloadKbps"`
		MaxUploadKbps   int64 `json:"maxUploadKbps" form:"maxUploadKbps"`
		MaxClients      int   `json:"maxClients" form:"maxClients"`
		GroupIDs        []int `json:"groupIds" form:"groupIds"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	targetID := caller.Id
	if req.ResellerUserID > 0 && req.ResellerUserID != caller.Id {
		if !isWalletSuperAdmin(caller) {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "forbidden"})
			return
		}
		targetID = req.ResellerUserID
	}
	if req.TierID <= 0 || req.PricePerGiB < 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var tier model.GroupTier
	if err := db.Where("id = ?", req.TierID).First(&tier).Error; err != nil {
		jsonObj(c, nil, database.ErrWalletTierNotFound)
		return
	}
	// Filter groupIds strictly to groups assigned to the reseller (non-owners).
	cleanGroups := []int{}
	if len(req.GroupIDs) > 0 {
		allowedSet := map[int]bool{}
		if !isWalletSuperAdmin(caller) {
			rawAllowed := ""
			var w model.OwnerWallet
			if err := db.Select("allowed_group_ids_json").Where("owner_user_id = ?", targetID).First(&w).Error; err == nil {
				rawAllowed = w.AllowedGroupIDsJSON
			}
			for _, gid := range database.ResolveWalletAllowedGroupIDs(db, targetID, rawAllowed) {
				allowedSet[gid] = true
			}
		}
		seen := map[int]bool{}
		for _, gid := range req.GroupIDs {
			if gid <= 0 || seen[gid] {
				continue
			}
			if !isWalletSuperAdmin(caller) && !allowedSet[gid] {
				continue
			}
			seen[gid] = true
			cleanGroups = append(cleanGroups, gid)
		}
	}
	// Ensure no group is linked to more than one tier for this owner/reseller/sub-reseller.
	if len(cleanGroups) > 0 && db.Migrator().HasTable(&model.ResellerTierPrice{}) {
		wantSet := make(map[int]bool, len(cleanGroups))
		for _, gid := range cleanGroups {
			wantSet[gid] = true
		}
		var otherRows []model.ResellerTierPrice
		if err := db.Select("tier_id, group_ids_json").
			Where("reseller_user_id = ? AND tier_id <> ?", targetID, req.TierID).
			Find(&otherRows).Error; err != nil {
			jsonObj(c, nil, err)
			return
		}
		for _, other := range otherRows {
			raw := strings.TrimSpace(other.GroupIDsJSON)
			if raw == "" || raw == "[]" {
				continue
			}
			var otherGroups []int
			if json.Unmarshal([]byte(raw), &otherGroups) != nil {
				continue
			}
			for _, gid := range otherGroups {
				if wantSet[gid] {
					groupName := fmt.Sprintf("#%d", gid)
					var cg model.ClientGroup
					if err := db.Select("name").Where("id = ?", gid).First(&cg).Error; err == nil && strings.TrimSpace(cg.Name) != "" {
						groupName = cg.Name
					}
					otherTierName := fmt.Sprintf("#%d", other.TierID)
					var ot model.GroupTier
					if err := db.Select("name").Where("id = ?", other.TierID).First(&ot).Error; err == nil && strings.TrimSpace(ot.Name) != "" {
						otherTierName = ot.Name
					}
					c.JSON(http.StatusBadRequest, entity.Msg{
						Success: false,
						Msg:     fmt.Sprintf("group %q is already assigned to tier %q", groupName, otherTierName),
					})
					return
				}
			}
		}
	}
	groupsJSON, _ := json.Marshal(cleanGroups)
	maxDown := req.MaxDownloadKbps
	if maxDown < 0 {
		maxDown = 0
	}
	maxUp := req.MaxUploadKbps
	if maxUp < 0 {
		maxUp = 0
	}
	maxClients := req.MaxClients
	if maxClients < 0 {
		maxClients = 0
	}
	var row model.ResellerTierPrice
	err := db.Where("reseller_user_id = ? AND tier_id = ?", targetID, req.TierID).First(&row).Error
	if err == nil {
		err = db.Model(&model.ResellerTierPrice{}).Where("id = ?", row.ID).Updates(map[string]any{
			"price_per_gib":     req.PricePerGiB,
			"max_download_kbps": maxDown,
			"max_upload_kbps":   maxUp,
			"max_clients":       maxClients,
			"group_ids_json":    string(groupsJSON),
			"updated_at":        time.Now(),
		}).Error
		row.PricePerGiB = req.PricePerGiB
		row.MaxDownloadKbps = maxDown
		row.MaxUploadKbps = maxUp
		row.MaxClients = maxClients
		row.GroupIDsJSON = string(groupsJSON)
	} else if errors.Is(err, gorm.ErrRecordNotFound) {
		row = model.ResellerTierPrice{
			ResellerUserID:  targetID,
			TierID:          req.TierID,
			PricePerGiB:     req.PricePerGiB,
			MaxDownloadKbps: maxDown,
			MaxUploadKbps:   maxUp,
			MaxClients:      maxClients,
			GroupIDsJSON:    string(groupsJSON),
			UpdatedAt:       time.Now(),
		}
		err = db.Create(&row).Error
	}
	jsonObj(c, row, err)
}

func listWalletOwnersHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	type ownerTierPower struct {
		TierID      int     `json:"tierId"`
		Name        string  `json:"name"`
		BadgeKey    string  `json:"badgeKey"`
		ColorHex    string  `json:"colorHex"`
		PricePerGib int64   `json:"pricePerGib"`
		MaxGib      float64 `json:"maxGib"`
	}
	type ownerOption struct {
		ID                 int              `json:"id"`
		Username           string           `json:"username"`
		IsReseller         bool             `json:"isReseller"`
		IsSuperAdmin       bool             `json:"isSuperAdmin"`
		Currency           string           `json:"currency"`
		AvailableBalance   int64            `json:"availableBalance"`
		HeldBalance        int64            `json:"heldBalance"`
		TotalSpent         int64            `json:"totalSpent"`
		QueuedAmount       int64            `json:"queuedAmount"`
		MaxClients         int              `json:"maxClients"`
		ActiveClients      int64            `json:"activeClients"`
		ParentUserID       int              `json:"parentUserId"`
		ResellerDepth      int              `json:"resellerDepth"`
		CanCreateResellers bool             `json:"canCreateResellers"`
		MaxSubResellers    int              `json:"maxSubResellers"`
		MaxResellerDepth   int              `json:"maxResellerDepth"`
		MaxDownloadKbps    int64            `json:"maxDownloadKbps"`
		MaxUploadKbps      int64            `json:"maxUploadKbps"`
		AllowedGroupIDs    []int            `json:"allowedGroupIds"`
		MaxTransferDays    int              `json:"maxTransferDays"`
		TierPowers         []ownerTierPower `json:"tierPowers"`
	}
	panelCur := defaultCurrencyForLang(c.GetString("lang"))
	var curSetting model.Setting
	if err := db.Where("key = ?", "panelWalletCurrency").First(&curSetting).Error; err == nil {
		cand := strings.ToUpper(strings.TrimSpace(curSetting.Value))
		if isSupportedCurrency(cand) {
			panelCur = cand
		}
	}
	var allowedIDs []int
	if !canManageAllCredits(caller) {
		var childWallets []model.OwnerWallet
		_ = db.Select("owner_user_id").Where("parent_user_id = ?", caller.Id).Find(&childWallets).Error
		for _, w := range childWallets {
			if w.OwnerUserID > 0 && w.OwnerUserID != caller.Id {
				allowedIDs = append(allowedIDs, w.OwnerUserID)
			}
		}
		if len(allowedIDs) == 0 {
			jsonObj(c, []ownerOption{}, nil)
			return
		}
	}
	q := db.Model(&model.User{}).Select("id, username, is_reseller, is_super_admin").Where("is_super_admin = ?", false).Order("id ASC")
	if len(allowedIDs) > 0 {
		q = q.Where("id IN ?", allowedIDs)
	}
	if db.Migrator().HasTable(&model.PanelTrash{}) {
		var trashedNames []string
		if err := db.Model(&model.PanelTrash{}).Where("kind = ?", model.TrashKindSubReseller).Pluck("name", &trashedNames).Error; err == nil && len(trashedNames) > 0 {
			var trashedIDs []int
			for _, tn := range trashedNames {
				if strings.HasPrefix(tn, "sub-reseller-") {
					if tid, pErr := strconv.Atoi(strings.TrimPrefix(tn, "sub-reseller-")); pErr == nil && tid > 0 {
						trashedIDs = append(trashedIDs, tid)
					}
				}
			}
			if len(trashedIDs) > 0 {
				q = q.Where("id NOT IN ?", trashedIDs)
			}
		}
	}
	var users []model.User
	if err := q.Find(&users).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	walletByOwner := make(map[int]model.OwnerWallet, len(users))
	if db.Migrator().HasTable(&model.OwnerWallet{}) {
		var wallets []model.OwnerWallet
		_ = db.Find(&wallets).Error
		for _, w := range wallets {
			walletByOwner[w.OwnerUserID] = w
		}
	}
	queuedByOwner := make(map[int]int64, len(users))
	earliestExpByOwner := make(map[int]time.Time, len(users))
	now := time.Now().UTC()
	if db.Migrator().HasTable(&model.WalletCreditBatch{}) {
		type qRow struct {
			OwnerUserID int
			Total       int64
		}
		var qRows []qRow
		_ = db.Model(&model.WalletCreditBatch{}).
			Select("owner_user_id, COALESCE(SUM(remaining_amount), 0) AS total").
			Where("state = ?", model.WalletBatchStateQueued).
			Group("owner_user_id").Scan(&qRows).Error
		for _, qr := range qRows {
			queuedByOwner[qr.OwnerUserID] = qr.Total
		}
		var activeBatches []model.WalletCreditBatch
		_ = db.Select("owner_user_id, expires_at").
			Where("state = ? AND expires_at IS NOT NULL", model.WalletBatchStateActive).
			Order("expires_at ASC").Find(&activeBatches).Error
		for _, b := range activeBatches {
			if b.ExpiresAt == nil {
				continue
			}
			if _, exists := earliestExpByOwner[b.OwnerUserID]; !exists {
				earliestExpByOwner[b.OwnerUserID] = *b.ExpiresAt
			}
		}
	}
	var tiers []model.GroupTier
	if db.Migrator().HasTable(&model.GroupTier{}) {
		_ = db.Order("id ASC").Find(&tiers).Error
		sortGroupTiersCanonical(tiers)
	}
	customPriceByOwnerTier := make(map[string]int64)
	if db.Migrator().HasTable(&model.OwnerTierPrice{}) {
		var overrides []model.OwnerTierPrice
		_ = db.Find(&overrides).Error
		for _, ov := range overrides {
			customPriceByOwnerTier[fmt.Sprintf("%d:%d", ov.OwnerUserID, ov.TierID)] = ov.PricePerGiB
		}
	}
	resellerSellingByParentTier := make(map[string]int64)
	if db.Migrator().HasTable(&model.ResellerTierPrice{}) {
		var rPrices []model.ResellerTierPrice
		_ = db.Find(&rPrices).Error
		for _, rp := range rPrices {
			resellerSellingByParentTier[fmt.Sprintf("%d:%d", rp.ResellerUserID, rp.TierID)] = rp.PricePerGiB
		}
	}
	out := make([]ownerOption, 0, len(users))
	for _, u := range users {
		w := walletByOwner[u.Id]
		cur := strings.ToUpper(strings.TrimSpace(w.Currency))
		if cur == "" {
			cur = panelCur
		}
		var activeCnt int64
		if db.Migrator().HasTable(&model.WalletAccountHold{}) {
			_ = db.Model(&model.WalletAccountHold{}).Where("owner_user_id = ? AND state = ?", u.Id, model.WalletHoldStateActive).Count(&activeCnt).Error
		}
		parsedGroups := database.ResolveWalletAllowedGroupIDs(db, w.OwnerUserID, w.AllowedGroupIDsJSON)
		if parsedGroups == nil {
			parsedGroups = []int{}
		}
		maxTransferDays := 0
		if exp, ok := earliestExpByOwner[u.Id]; ok {
			diff := exp.Sub(now)
			if diff > 0 {
				maxTransferDays = int(diff.Hours() / 24)
				if diff%(24*time.Hour) > 0 {
					maxTransferDays++
				}
			}
		}
		powers := make([]ownerTierPower, 0, len(tiers))
		for _, t := range tiers {
			tCur := strings.ToUpper(strings.TrimSpace(t.Currency))
			if tCur == "" {
				tCur = panelCur
			}
			if tCur != panelCur {
				continue
			}
			effPrice := t.PricePerGiB
			if ov, ok := customPriceByOwnerTier[fmt.Sprintf("%d:%d", u.Id, t.ID)]; ok && ov > 0 {
				effPrice = ov
			} else if w.ParentUserID > 0 {
				if sp, ok := resellerSellingByParentTier[fmt.Sprintf("%d:%d", w.ParentUserID, t.ID)]; ok && sp > 0 {
					effPrice = sp
				}
			}
			var maxGib float64
			if effPrice > 0 && w.AvailableBalance > 0 {
				maxGib = float64(w.AvailableBalance) / float64(effPrice)
			}
			powers = append(powers, ownerTierPower{
				TierID:      t.ID,
				Name:        t.Name,
				BadgeKey:    t.BadgeKey,
				ColorHex:    t.ColorHex,
				PricePerGib: effPrice,
				MaxGib:      maxGib,
			})
		}
		out = append(out, ownerOption{
			ID:                 u.Id,
			Username:           u.Username,
			IsReseller:         u.IsReseller,
			IsSuperAdmin:       u.IsSuperAdmin,
			Currency:           cur,
			AvailableBalance:   w.AvailableBalance,
			HeldBalance:        w.HeldBalance,
			TotalSpent:         w.TotalSpent,
			QueuedAmount:       queuedByOwner[u.Id],
			MaxClients:         w.MaxClients,
			ActiveClients:      activeCnt,
			ParentUserID:       w.ParentUserID,
			ResellerDepth:      w.ResellerDepth,
			CanCreateResellers: w.CanCreateResellers,
			MaxSubResellers:    w.MaxSubResellers,
			MaxResellerDepth:   w.MaxResellerDepth,
			MaxDownloadKbps:    w.MaxDownloadKbps,
			MaxUploadKbps:      w.MaxUploadKbps,
			AllowedGroupIDs:    parsedGroups,
			MaxTransferDays:    maxTransferDays,
			TierPowers:         powers,
		})
	}
	jsonObj(c, out, nil)
}


