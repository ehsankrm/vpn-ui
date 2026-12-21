package controller

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"gorm.io/gorm"
)

var allowedQuotaLedgerCategories = map[string]bool{
	"all":         true,
	"allocations": true,
	"reductions":  true,
	"deletions":   true,
	"consumption": true,
	"unmapped":    true,
	"refunds":     true,
	"adjustments": true,
	"grants":      true,
}

func registerQuotaDashboardRoutes(api *gin.RouterGroup) {
	g := api.Group("/quota/dashboard", requireQuotaDashboardCaller())
	g.GET("", getQuotaDashboard)
	g.GET("/:id/details", getQuotaDashboardDetails)
	g.GET("/:id/ledger", listQuotaDashboardLedger)
	g.POST("/:id/allocations/:allocationId/auto-renew", configureQuotaAllocationAutoRenew)

	mig := api.Group("/quota/migration", requirePanelOwner())
	mig.POST("/stage-g", runStageGMigrationController)

	alerts := api.Group("/quota/alerts", requireQuotaDashboardCaller())
	alerts.GET("/settings", getQuotaAlertSettings)
	alerts.POST("/settings", requirePanelOwner(), saveQuotaAlertSetting)
	alerts.GET("", listQuotaNotifications)
	alerts.POST("/evaluate", requirePanelOwner(), evaluateQuotaAlerts)
	alerts.POST("/send", requirePanelOwner(), sendManualQuotaNotification)
	alerts.POST("/:id/retry", retryQuotaNotification)
}

func requireQuotaDashboardCaller() gin.HandlerFunc {
	return func(c *gin.Context) {
		user := session.GetLoginUser(c)
		if user == nil || (!user.IsSuperAdmin && !user.IsReseller && !user.Can(model.PermManageResellers)) {
			deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
			return
		}
		c.Next()
	}
}

func getQuotaDashboard(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)

	ownerID := 0
	if raw := strings.TrimSpace(c.Query("ownerId")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			jsonObj(c, nil, errors.New("invalid ownerId"))
			return
		}
		ownerID = n
	}

	includeHistory := strings.EqualFold(strings.TrimSpace(c.Query("history")), "true") || strings.TrimSpace(c.Query("history")) == "1"
	historyLimit := 20
	if raw := strings.TrimSpace(c.Query("historyLimit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			jsonObj(c, nil, errors.New("invalid historyLimit"))
			return
		}
		historyLimit = n
	}

	resp, err := database.GetQuotaDashboard(db, caller, ownerID, includeHistory, historyLimit)
	if errors.Is(err, database.ErrQuotaDashboardAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	jsonObj(c, resp, err)
}

func listQuotaDashboardLedger(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)

	quotaID, err := strconv.Atoi(c.Param("id"))
	if err != nil || quotaID <= 0 {
		jsonObj(c, nil, errors.New("invalid quotaId"))
		return
	}

	category := strings.ToLower(strings.TrimSpace(c.Query("category")))
	if category == "" {
		category = "all"
	}
	if !allowedQuotaLedgerCategories[category] {
		jsonObj(c, nil, errors.New("invalid category"))
		return
	}

	limit, before, ok := parseQuotaRetirementPagination(c)
	if !ok {
		return
	}

	resp, err := database.ListQuotaLedgerEntries(db, caller, quotaID, category, limit, before)
	if errors.Is(err, database.ErrQuotaDashboardAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "msg": "quota not found"})
		return
	}
	jsonObj(c, resp, err)
}

func getQuotaDashboardDetails(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	quotaID, err := strconv.Atoi(c.Param("id"))
	if err != nil || quotaID <= 0 {
		jsonObj(c, nil, errors.New("invalid quotaId"))
		return
	}
	resp, err := database.GetQuotaDetails(db, caller, quotaID)
	if errors.Is(err, database.ErrQuotaDashboardAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "msg": "quota not found"})
		return
	}
	jsonObj(c, resp, err)
}

func getQuotaAlertSettings(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	rows, err := database.GetQuotaAlertSettings(db, caller)
	if errors.Is(err, database.ErrQuotaNotificationAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	jsonObj(c, rows, err)
}

func saveQuotaAlertSetting(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	var in database.QuotaAlertSettingInput
	if err := c.ShouldBindJSON(&in); err != nil {
		jsonObj(c, nil, err)
		return
	}
	row, err := database.UpsertQuotaAlertSetting(db, caller, in)
	if errors.Is(err, database.ErrQuotaNotificationAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	jsonObj(c, row, err)
}

func listQuotaNotifications(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	ownerID := 0
	if raw := strings.TrimSpace(c.Query("ownerId")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			jsonObj(c, nil, errors.New("invalid ownerId"))
			return
		}
		ownerID = n
	}
	limit, before, ok := parseQuotaRetirementPagination(c)
	if !ok {
		return
	}
	rows, err := database.ListQuotaNotifications(db, caller, ownerID, c.Query("state"), limit, before)
	if errors.Is(err, database.ErrQuotaNotificationAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	jsonObj(c, rows, err)
}

func evaluateQuotaAlerts(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	enqueued, err := database.EvaluateQuotaThresholdAlerts(db, time.Now().Unix())
	if err != nil {
		jsonObj(c, nil, err)
		return
	}
	var tg service.Tgbot
	sent, failed, dispatchErr := tg.SendQuotaNotifications()
	jsonObj(c, gin.H{
		"enqueued":    enqueued,
		"sent":        sent,
		"failed":      failed,
		"dispatchErr": errString(dispatchErr),
	}, nil)
}

func sendManualQuotaNotification(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	var req struct {
		EventType   string `json:"eventType"`
		QuotaID     int    `json:"quotaId"`
		QuotaName   string `json:"quotaName"`
		OwnerUserID int    `json:"ownerUserId"`
		Title       string `json:"title"`
		Message     string `json:"message"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	if strings.TrimSpace(req.EventType) == "" {
		req.EventType = model.QuotaAlertEventLimitsChanged
	}
	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Message) == "" {
		jsonObj(c, nil, errors.New("title and message are required"))
		return
	}
	inserted, err := database.EnqueueQuotaEventNotification(
		db, req.EventType, req.QuotaID, req.QuotaName, req.OwnerUserID,
		fmt.Sprintf("manual-%d", time.Now().UnixNano()), req.Title, req.Message,
	)
	if err != nil {
		jsonObj(c, nil, err)
		return
	}
	var tg service.Tgbot
	sent, failed, dispatchErr := tg.SendQuotaNotifications()
	jsonObj(c, gin.H{
		"enqueued":    inserted,
		"sent":        sent,
		"failed":      failed,
		"dispatchErr": errString(dispatchErr),
	}, nil)
}

func retryQuotaNotification(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, errors.New("invalid notification id"))
		return
	}
	err = database.RetryQuotaNotification(db, caller, id)
	if errors.Is(err, database.ErrQuotaNotificationAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "msg": "notification not found"})
		return
	}
	if err != nil {
		jsonObj(c, nil, err)
		return
	}
	var tg service.Tgbot
	sent, failed, dispatchErr := tg.SendQuotaNotifications()
	jsonObj(c, gin.H{
		"retried":     true,
		"sent":        sent,
		"failed":      failed,
		"dispatchErr": errString(dispatchErr),
	}, nil)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func runStageGMigrationController(c *gin.Context) {
	caller := session.GetLoginUser(c)
	if caller == nil || !caller.IsSuperAdmin {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	var req struct {
		OperationKey string `json:"operationKey"`
		DryRun       *bool  `json:"dryRun"`
		ConfirmApply bool   `json:"confirmApply"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}
	if !dryRun && !req.ConfirmApply {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"msg":     "confirmApply=true is required to apply Stage G migration",
		})
		return
	}
	opKey := strings.TrimSpace(req.OperationKey)
	if !dryRun && opKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"msg":     "operationKey is required when dryRun=false",
		})
		return
	}
	if opKey == "" {
		opKey = "stage-g-dryrun"
	}
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	if !dryRun {
		defer database.LockQuotaMutation()()
	}
	res, err := database.MigrateLegacyQuotasToStageG(db, database.StageGMigrationOptions{
		OperationKey: opKey,
		ActorUserID:  caller.Id,
		DryRun:       dryRun,
	})
	jsonObj(c, res, err)
}


// configureQuotaAllocationAutoRenew configures one allocation without exposing
// another owner's quota or allowing the client to choose an allocation by email.
func configureQuotaAllocationAutoRenew(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	quotaID, err := strconv.Atoi(c.Param("id"))
	if err != nil || quotaID <= 0 {
		jsonObj(c, nil, errors.New("invalid quotaId"))
		return
	}
	allocationID, err := strconv.Atoi(c.Param("allocationId"))
	if err != nil || allocationID <= 0 {
		jsonObj(c, nil, errors.New("invalid allocationId"))
		return
	}
	var req struct {
		Enabled              bool   `json:"enabled"`
		Limit                *int   `json:"limit"`
		QuotaBytes           *int64 `json:"quotaBytes"`
		Duration             *int64 `json:"duration"`
		ClearPackageOverride bool   `json:"clearPackageOverride"`
		ResetCount           bool   `json:"resetCount"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	err = database.ConfigureQuotaAllocationAutoRenew(db, session.GetLoginUser(c),
		quotaID, allocationID, req.Enabled, req.Limit, req.QuotaBytes, req.Duration,
		req.ClearPackageOverride, req.ResetCount)
	if errors.Is(err, database.ErrQuotaDashboardAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
		return
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "msg": "quota allocation not found"})
		return
	}
	jsonObj(c, gin.H{"updated": err == nil}, err)
}
