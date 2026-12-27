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
	viewer.POST("/preview-hold", previewWalletHoldHandler)

	// Super Admin / Panel Owner ONLY routes (explicit HTTP 403 Forbidden on negative tests).
	admin := w.Group("", requireWalletSuperAdmin())
	admin.POST("/tiers", createWalletTierHandler)
	admin.PUT("/tiers/:id", updateWalletTierHandler)
	admin.DELETE("/tiers/:id", deleteWalletTierHandler)
	admin.GET("/groups", listWalletGroupsHandler)
	admin.POST("/groups/:groupId/tier", assignGroupTierHandler)
	admin.POST("/topup", topupWalletBatchHandler)
	admin.POST("/batches/:id/cancel", cancelQueuedBatchHandler)
	admin.POST("/owners/:ownerId/limits", updateOwnerWalletLimitsHandler)
	admin.POST("/owners/:ownerId/adjust", adjustOwnerWalletHandler)
	admin.POST("/topup-requests/:id/approve", approveTopupRequestHandler)
	admin.POST("/topup-requests/:id/reject", rejectTopupRequestHandler)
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
	jsonObj(c, gin.H{"rows": rows, "total": total, "page": f.Page, "pageSize": f.PageSize}, nil)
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

func syncTierGroups(db *gorm.DB, tierID int, groupIDs []int) error {
	if tierID <= 0 {
		return nil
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
	var groups []model.ClientGroup
	if err := db.Select("id, name, tier_id").Order("id ASC").Find(&groups).Error; err != nil {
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

func adjustOwnerWalletHandler(c *gin.Context) {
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
	var f adjustWalletForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	if strings.TrimSpace(f.IdempotencyKey) == "" {
		f.IdempotencyKey = fmt.Sprintf("adjust:%d:%d:%d", ownerID, f.Delta, time.Now().UnixNano())
	}
	caller := session.GetLoginUser(c)
	w, err := database.AdjustOwnerWallet(db, ownerID, f.Delta, caller.Id, f.IdempotencyKey, f.Note, time.Now().UTC())
	jsonObj(c, w, err)
}

type topupRequestForm struct {
	Amount       int64  `json:"amount" form:"amount"`
	DurationDays int    `json:"durationDays" form:"durationDays"`
	TrackingCode string `json:"trackingCode" form:"trackingCode"`
	Note         string `json:"note" form:"note"`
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
	caller := session.GetLoginUser(c)
	req, err := database.CreateTopupRequest(db, caller.Id, f.Amount, f.DurationDays, f.TrackingCode, f.Note)
	jsonObj(c, req, err)
}

func listWalletTopupRequestsHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	q := db.Model(&model.WalletTopupRequest{}).Order("id DESC")
	if !isWalletSuperAdmin(caller) {
		q = q.Where("owner_user_id = ?", caller.Id)
	}
	var reqs []model.WalletTopupRequest
	if err := q.Limit(100).Find(&reqs).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, reqs, nil)
}

type approveTopupForm struct {
	Mode string `json:"mode" form:"mode"` // active | queued
}

func approveTopupRequestHandler(c *gin.Context) {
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
	var f approveTopupForm
	_ = c.ShouldBind(&f)
	caller := session.GetLoginUser(c)
	req, batch, err := database.ApproveTopupRequest(db, id, caller.Id, f.Mode, time.Now().UTC())
	jsonObj(c, gin.H{"request": req, "batch": batch}, err)
}

type rejectTopupForm struct {
	Note string `json:"note" form:"note"`
}

func rejectTopupRequestHandler(c *gin.Context) {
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
	var f rejectTopupForm
	_ = c.ShouldBind(&f)
	caller := session.GetLoginUser(c)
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
