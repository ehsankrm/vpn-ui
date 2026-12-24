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
	"gorm.io/gorm/clause"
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
	g.GET("/preferences", getQuotaDashboardPreference)
	g.GET("/preferences/:userId", getQuotaDashboardPreference)
	g.PUT("/preferences/:userId", saveQuotaDashboardPreference)
	g.POST("/preferences/:userId", saveQuotaDashboardPreference)
	g.POST("/:id/allocations/:allocationId/auto-renew", configureQuotaAllocationAutoRenew)

	policies := api.Group("/quota/policies", requireQuotaDashboardCaller())
	policies.GET("", listQuotaPolicies)
	policies.GET("/groups", listQuotaPolicyGroups)
	policies.POST("", createQuotaPolicy)
	policies.PUT("/:id", updateQuotaPolicy)
	policies.POST("/:id/update", updateQuotaPolicy)
	policies.POST("/:id/close", closeQuotaPolicy)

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


func defaultQuotaDashboardPreference(userID int) model.QuotaDashboardPreference {
	return model.QuotaDashboardPreference{UserID:userID, Summary:true, Consumption:true, ClientCapacity:true, LimitsSpeed:true, History:true, AutoRenew:true}
}

func loadQuotaDashboardPreference(db *gorm.DB, userID int) (model.QuotaDashboardPreference, error) {
	var pref model.QuotaDashboardPreference
	err := db.Where("user_id = ?", userID).First(&pref).Error
	if errors.Is(err, gorm.ErrRecordNotFound) { return defaultQuotaDashboardPreference(userID), nil }
	return pref, err
}

func getQuotaDashboardPreference(c *gin.Context) {
	caller := session.GetLoginUser(c)
	if caller == nil || database.GetDB() == nil { jsonObj(c,nil,errors.New("database unavailable")); return }
	targetID := caller.Id
	if raw := strings.TrimSpace(c.Param("userId")); raw != "" {
		id, err := strconv.Atoi(raw)
		if err != nil || id <= 0 { jsonObj(c,nil,errors.New("invalid userId")); return }
		targetID = id
	}
	if targetID != caller.Id && !caller.IsSuperAdmin { deny(c,http.StatusForbidden,"pages.admins.ownerOnly",landingPath(c)); return }
	var target model.User
	if err := database.GetDB().Select("id","is_super_admin","is_reseller").First(&target,targetID).Error; err != nil { jsonObj(c,nil,err); return }
	if target.IsSuperAdmin { jsonObj(c,defaultQuotaDashboardPreference(targetID),nil); return }
	pref,err := loadQuotaDashboardPreference(database.GetDB(),targetID)
	jsonObj(c,pref,err)
}

func saveQuotaDashboardPreference(c *gin.Context) {
	caller := session.GetLoginUser(c)
	if caller == nil || !caller.IsSuperAdmin { deny(c,http.StatusForbidden,"pages.admins.ownerOnly",landingPath(c)); return }
	db := database.GetDB()
	if db == nil { jsonObj(c,nil,errors.New("database unavailable")); return }
	targetID,err := strconv.Atoi(c.Param("userId"))
	if err != nil || targetID <= 0 { jsonObj(c,nil,errors.New("invalid userId")); return }
	var target model.User
	if err := db.Select("id","is_super_admin").First(&target,targetID).Error; err != nil { jsonObj(c,nil,err); return }
	if target.IsSuperAdmin { jsonObj(c,nil,errors.New("main admin dashboard visibility is immutable")); return }
	// HttpUtil.post serializes ordinary objects as application/x-www-form-urlencoded,
	// while API clients may send JSON. Bind both formats explicitly: the model's
	// JSON tags alone are not used by Gin's form binder.
	var input struct {
		Summary        bool `json:"summary" form:"summary"`
		Consumption    bool `json:"consumption" form:"consumption"`
		ClientCapacity bool `json:"clientCapacity" form:"clientCapacity"`
		LimitsSpeed    bool `json:"limitsSpeed" form:"limitsSpeed"`
		History        bool `json:"history" form:"history"`
		AutoRenew      bool `json:"autoRenew" form:"autoRenew"`
	}
	if err := c.ShouldBind(&input); err != nil { jsonObj(c,nil,err); return }
	pref := model.QuotaDashboardPreference{
		UserID: targetID,
		Summary: input.Summary,
		Consumption: input.Consumption,
		ClientCapacity: input.ClientCapacity,
		LimitsSpeed: input.LimitsSpeed,
		History: input.History,
		AutoRenew: input.AutoRenew,
	}
	// GORM applies a field's "default:true" tag when Create sees a zero-value bool.
	// A first-time save that disables sections would therefore silently persist them
	// as enabled. Use a map-based upsert so explicit false values reach SQLite.
	values := map[string]any{
		"user_id": targetID,
		"summary": pref.Summary,
		"consumption": pref.Consumption,
		"client_capacity": pref.ClientCapacity,
		"limits_speed": pref.LimitsSpeed,
		"history": pref.History,
		"auto_renew": pref.AutoRenew,
	}
	err = db.Table("quota_dashboard_preferences").Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"summary", "consumption", "client_capacity", "limits_speed", "history", "auto_renew",
		}),
	}).Create(values).Error
	jsonObj(c,pref,err)
}

func applyQuotaDashboardPreference(resp *database.QuotaDashboardResponse, pref model.QuotaDashboardPreference) {
	if resp == nil { return }
	for i := range resp.Quotas {
		q := &resp.Quotas[i]
		if !pref.Summary {
			q.InitialCreditBytes=0; q.AssignedCreditBytes=0; q.TotalBalanceBytes=0; q.UnallocatedBalanceBytes=0; q.AccountingBalanced=false; q.InvariantDeltaBytes=0
		}
		if !pref.Consumption {
			q.ConsumedBytes=0; q.OverageBytes=0; q.UnmappedBytes=0; q.RefundedBytes=0; q.AdjustmentBytes=0
		}
		if !pref.ClientCapacity {
			q.ClientAssignedBytes=0; q.ClientRealRemainingBytes=0; q.ReservedBytes=0; q.ClientCount=0; q.MaxClients=0; q.DefaultAllocationBytes=0; q.RemainingClientCapacity=0
		}
		if !pref.LimitsSpeed {
			q.SpeedLimitUpBytesPerSecond=0; q.SpeedLimitDownBytesPerSecond=0; q.DailyLimitBytes=0; q.MonthlyLimitBytes=0; q.YearlyLimitBytes=0; q.AllowedGroupIDs=[]int{}; q.StartsAt=0; q.ExpiresAt=0
		}
		if !pref.History { q.History=database.QuotaLedgerHistorySummary{}; q.RecentEntries=[]database.QuotaLedgerHistoryEntry{} }
		if !pref.AutoRenew { q.AutoRenewEnabled=false; q.AutoRenewCount=0; q.AutoRenewLimit=0 }
	}
	for i := range resp.Owners {
		o := &resp.Owners[i]
		if !pref.Summary { o.InitialCreditBytes=0; o.TotalBalanceBytes=0; o.UnallocatedBalanceBytes=0; o.AllAccountingBalanced=false }
		if !pref.Consumption { o.ConsumedBytes=0; o.OverageBytes=0; o.UnmappedBytes=0; o.RefundedBytes=0; o.AdjustmentBytes=0 }
		if !pref.ClientCapacity { o.ClientRealRemainingBytes=0; o.ReservedBytes=0; o.ClientCount=0 }
	}
	if !pref.Summary && !pref.Consumption && !pref.ClientCapacity { resp.Owners=[]database.QuotaOwnerSummary{} }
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
	if err == nil && caller != nil && !caller.IsSuperAdmin {
		pref, prefErr := loadQuotaDashboardPreference(db, caller.Id)
		if prefErr != nil { jsonObj(c,nil,prefErr); return }
		applyQuotaDashboardPreference(resp,pref)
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
	if err == nil && caller != nil && !caller.IsSuperAdmin {
		pref, prefErr := loadQuotaDashboardPreference(db, caller.Id)
		if prefErr != nil { jsonObj(c,nil,prefErr); return }
		if !pref.History { deny(c,http.StatusForbidden,"pages.admins.ownerOnly",landingPath(c)); return }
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
	if err == nil && caller != nil && !caller.IsSuperAdmin {
		pref, prefErr := loadQuotaDashboardPreference(db, caller.Id)
		if prefErr != nil { jsonObj(c,nil,prefErr); return }
		if !pref.ClientCapacity { resp.Allocations = nil }
		if !pref.Summary { resp.Lots = nil }
		if !pref.History { resp.Operations = nil; resp.Ledger = nil }
		if !pref.AutoRenew {
			for i := range resp.Allocations {
				resp.Allocations[i].AutoRenewEnabled = false
				resp.Allocations[i].AutoRenewCount = 0
				resp.Allocations[i].AutoRenewLimit = 0
				resp.Allocations[i].AutoRenewQuotaBytes = nil
				resp.Allocations[i].AutoRenewDuration = nil
				resp.Allocations[i].LastRenewedAt = 0
				resp.Allocations[i].LastRenewalAutomatic = false
			}
		}
		tmp := &database.QuotaDashboardResponse{Quotas: []database.QuotaDashboardRow{resp.Quota}}
		applyQuotaDashboardPreference(tmp, pref)
		resp.Quota = tmp.Quotas[0]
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
		DryRun *bool `json:"dryRun"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}
	if !dryRun {
		c.JSON(http.StatusConflict, gin.H{
			"success": false,
			"msg": "Stage G Apply is disabled through the panel API. Use cmd/stageg-migrate against an isolated staging database with a verified backup and reviewed DryRun report.",
		})
		return
	}
	opKey := strings.TrimSpace(req.OperationKey)
	if opKey == "" {
		opKey = "stage-g-dryrun"
	}
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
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
	caller := session.GetLoginUser(c)
	if caller != nil && !caller.IsSuperAdmin {
		pref, prefErr := loadQuotaDashboardPreference(db, caller.Id)
		if prefErr != nil { jsonObj(c, nil, prefErr); return }
		if !pref.AutoRenew { deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c)); return }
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


// quotaPolicyRequest changes policy only. It never grants credit or edits the
// append-only ledger; financial movements use the dedicated grant/transfer flows.
type quotaPolicyRequest struct {
	OwnerUserID                 int    `json:"ownerUserId"`
	Name                        string `json:"name"`
	GroupIDs                    []int  `json:"groupIds"`
	DefaultAllocationBytes      int64  `json:"defaultAllocationBytes"`
	MaxClients                  int    `json:"maxClients"`
	DailyLimitBytes             int64  `json:"dailyLimitBytes"`
	MonthlyLimitBytes           int64  `json:"monthlyLimitBytes"`
	YearlyLimitBytes            int64  `json:"yearlyLimitBytes"`
	SpeedLimitUpBytesPerSecond   int64  `json:"speedLimitUpBytesPerSecond"`
	SpeedLimitDownBytesPerSecond int64  `json:"speedLimitDownBytesPerSecond"`
}

const maxQuotaPolicyNumber int64 = 1<<53 - 1

func validateQuotaPolicyRequest(req *quotaPolicyRequest) error {
	if req == nil { return errors.New("invalid quota policy") }
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 256 { return errors.New("quota name is required and must be at most 256 bytes") }
	if len(req.GroupIDs) == 0 || len(req.GroupIDs) > 100 { return errors.New("at least one and at most 100 groups are required") }
	seen := make(map[int]bool, len(req.GroupIDs))
	for _, id := range req.GroupIDs {
		if id <= 0 || seen[id] { return errors.New("groupIds must contain unique positive IDs") }
		seen[id] = true
	}
	if req.MaxClients < 0 || int64(req.MaxClients) > maxQuotaPolicyNumber { return errors.New("invalid maxClients") }
	for _, value := range []int64{req.DefaultAllocationBytes, req.DailyLimitBytes, req.MonthlyLimitBytes, req.YearlyLimitBytes, req.SpeedLimitUpBytesPerSecond, req.SpeedLimitDownBytesPerSecond} {
		if value < 0 || value > maxQuotaPolicyNumber { return errors.New("quota policy limits must be non-negative safe integers") }
	}
	return nil
}

func quotaPolicyOwner(caller *model.User, ownerID int) (*model.User, error) {
	if caller == nil || caller.Id <= 0 { return nil, database.ErrQuotaDashboardAccessDenied }
	if ownerID <= 0 { ownerID = caller.Id }
	if !caller.IsSuperAdmin && ownerID != caller.Id { return nil, database.ErrQuotaDashboardAccessDenied }
	var owner model.User
	if err := database.GetDB().First(&owner, ownerID).Error; err != nil { return nil, err }
	if !owner.Enable { return nil, errors.New("quota owner is disabled") }
	return &owner, nil
}

func quotaPolicyAllowedGroups(owner *model.User) (map[int]bool, error) {
	groups, err := (&service.GroupService{}).List(owner, false)
	if err != nil { return nil, err }
	allowed := make(map[int]bool, len(groups))
	for _, group := range groups {
		if !group.Disabled { allowed[group.ID] = true }
	}
	return allowed, nil
}

func validateQuotaPolicyGroupAccess(owner *model.User, groupIDs []int) error {
	allowed, err := quotaPolicyAllowedGroups(owner)
	if err != nil { return err }
	for _, id := range groupIDs {
		if !allowed[id] { return fmt.Errorf("owner does not have access to group %d", id) }
	}
	return nil
}

func listQuotaPolicies(c *gin.Context) {
	db := database.GetDB()
	if db == nil { jsonObj(c, nil, errors.New("database unavailable")); return }
	caller := session.GetLoginUser(c)
	ownerID := 0
	if raw := strings.TrimSpace(c.Query("ownerId")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 { jsonObj(c, nil, errors.New("invalid ownerId")); return }
		ownerID = parsed
	}
	resp, err := database.GetQuotaDashboard(db, caller, ownerID, false, 0)
	if errors.Is(err, database.ErrQuotaDashboardAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c)); return
	}
	jsonObj(c, resp, err)
}

func createQuotaPolicy(c *gin.Context) {
	db := database.GetDB()
	if db == nil { jsonObj(c, nil, errors.New("database unavailable")); return }
	caller := session.GetLoginUser(c)
	var req quotaPolicyRequest
	if err := c.ShouldBindJSON(&req); err != nil { jsonObj(c, nil, err); return }
	if err := validateQuotaPolicyRequest(&req); err != nil { jsonObj(c, nil, err); return }
	owner, err := quotaPolicyOwner(caller, req.OwnerUserID)
	if errors.Is(err, database.ErrQuotaDashboardAccessDenied) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c)); return
	}
	if err != nil { jsonObj(c, nil, err); return }
	if err := validateQuotaPolicyGroupAccess(owner, req.GroupIDs); err != nil { jsonObj(c, nil, err); return }
	now := time.Now().Unix()
	quota := model.Quota{
		OwnerUserID: owner.Id, Name: req.Name, GroupID: 0,
		DefaultAllocationBytes: req.DefaultAllocationBytes, MaxClients: req.MaxClients,
		DailyLimitBytes: req.DailyLimitBytes, MonthlyLimitBytes: req.MonthlyLimitBytes,
		YearlyLimitBytes: req.YearlyLimitBytes,
		SpeedLimitUpBytesPerSecond: req.SpeedLimitUpBytesPerSecond,
		SpeedLimitDownBytesPerSecond: req.SpeedLimitDownBytesPerSecond,
		State: model.QuotaStateActive, CreatedBy: caller.Id, CreatedAt: now, UpdatedAt: now,
	}
	if len(req.GroupIDs) == 1 { quota.GroupID = req.GroupIDs[0] }
	err = db.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&model.ClientGroup{}).Where("id IN ? AND disabled = ?", req.GroupIDs, false).Count(&count).Error; err != nil { return err }
		if count != int64(len(req.GroupIDs)) { return errors.New("one or more groups are missing or disabled") }
		if err := tx.Create(&quota).Error; err != nil { return err }
		scopes := make([]model.QuotaGroupScope, 0, len(req.GroupIDs))
		for _, groupID := range req.GroupIDs { scopes = append(scopes, model.QuotaGroupScope{QuotaID: quota.Id, GroupID: groupID, CreatedAt: now}) }
		return tx.Create(&scopes).Error
	})
	if err != nil { jsonObj(c, nil, err); return }
	jsonObj(c, gin.H{"quotaId": quota.Id, "state": quota.State}, nil)
}

func updateQuotaPolicy(c *gin.Context) {
	db := database.GetDB()
	if db == nil { jsonObj(c, nil, errors.New("database unavailable")); return }
	quotaID, err := strconv.Atoi(c.Param("id"))
	if err != nil || quotaID <= 0 { jsonObj(c, nil, errors.New("invalid quotaId")); return }
	var req quotaPolicyRequest
	if err := c.ShouldBindJSON(&req); err != nil { jsonObj(c, nil, err); return }
	if err := validateQuotaPolicyRequest(&req); err != nil { jsonObj(c, nil, err); return }
	caller := session.GetLoginUser(c)
	var current model.Quota
	if err := db.First(&current, quotaID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) { c.JSON(http.StatusNotFound, gin.H{"success": false, "msg": "quota not found"}); return }
		jsonObj(c, nil, err); return
	}
	if caller == nil || (!caller.IsSuperAdmin && current.OwnerUserID != caller.Id) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c)); return
	}
	if current.State != model.QuotaStateActive { jsonObj(c, nil, errors.New("closed or suspended quota policies cannot be edited")); return }
	owner, err := quotaPolicyOwner(caller, current.OwnerUserID)
	if err != nil { jsonObj(c, nil, err); return }
	if err := validateQuotaPolicyGroupAccess(owner, req.GroupIDs); err != nil { jsonObj(c, nil, err); return }
	now := time.Now().Unix()
	err = db.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&model.ClientGroup{}).Where("id IN ? AND disabled = ?", req.GroupIDs, false).Count(&count).Error; err != nil { return err }
		if count != int64(len(req.GroupIDs)) { return errors.New("one or more groups are missing or disabled") }
		var oldGroups []int
		if err := tx.Model(&model.QuotaGroupScope{}).Where("quota_id = ?", quotaID).Pluck("group_id", &oldGroups).Error; err != nil { return err }
		if len(oldGroups) == 0 && current.GroupID > 0 { oldGroups = []int{current.GroupID} }
		oldSet := make(map[int]bool, len(oldGroups))
		newSet := make(map[int]bool, len(req.GroupIDs))
		for _, id := range oldGroups { oldSet[id] = true }
		for _, id := range req.GroupIDs { newSet[id] = true }
		scopeChanged := len(oldSet) != len(newSet)
		if !scopeChanged { for id := range oldSet { if !newSet[id] { scopeChanged = true; break } } }
		var allocatedClients int64
		if err := tx.Model(&model.QuotaAllocation{}).Where("quota_id = ? AND state <> ?", quotaID, model.QuotaAllocationReleased).Count(&allocatedClients).Error; err != nil { return err }
		if req.MaxClients > 0 && allocatedClients > int64(req.MaxClients) {
			return errors.New("maxClients cannot be lower than the number of existing allocations")
		}
		if scopeChanged {
			if err := tx.Model(&model.QuotaAllocation{}).Where("quota_id = ?", quotaID).Count(&count).Error; err != nil { return err }
			if count > 0 { return errors.New("group scope cannot change after client allocations exist") }
		}
		updates := map[string]any{
			"name": req.Name, "group_id": 0, "default_allocation_bytes": req.DefaultAllocationBytes,
			"max_clients": req.MaxClients, "daily_limit_bytes": req.DailyLimitBytes,
			"monthly_limit_bytes": req.MonthlyLimitBytes, "yearly_limit_bytes": req.YearlyLimitBytes,
			"speed_limit_up_bytes_per_second": req.SpeedLimitUpBytesPerSecond,
			"speed_limit_down_bytes_per_second": req.SpeedLimitDownBytesPerSecond, "updated_at": now,
		}
		if len(req.GroupIDs) == 1 { updates["group_id"] = req.GroupIDs[0] }
		if err := tx.Model(&model.Quota{}).Where("id = ? AND owner_user_id = ? AND state = ?", quotaID, current.OwnerUserID, model.QuotaStateActive).Updates(updates).Error; err != nil { return err }
		if scopeChanged {
			if err := tx.Where("quota_id = ?", quotaID).Delete(&model.QuotaGroupScope{}).Error; err != nil { return err }
			scopes := make([]model.QuotaGroupScope, 0, len(req.GroupIDs))
			for _, groupID := range req.GroupIDs { scopes = append(scopes, model.QuotaGroupScope{QuotaID: quotaID, GroupID: groupID, CreatedAt: now}) }
			if err := tx.Create(&scopes).Error; err != nil { return err }
		}
		return nil
	})
	jsonObj(c, gin.H{"quotaId": quotaID, "updated": err == nil}, err)
}

func closeQuotaPolicy(c *gin.Context) {
	db := database.GetDB()
	if db == nil { jsonObj(c, nil, errors.New("database unavailable")); return }
	quotaID, err := strconv.Atoi(c.Param("id"))
	if err != nil || quotaID <= 0 { jsonObj(c, nil, errors.New("invalid quotaId")); return }
	caller := session.GetLoginUser(c)
	var quota model.Quota
	if err := db.First(&quota, quotaID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) { c.JSON(http.StatusNotFound, gin.H{"success": false, "msg": "quota not found"}); return }
		jsonObj(c, nil, err); return
	}
	if caller == nil || (!caller.IsSuperAdmin && quota.OwnerUserID != caller.Id) {
		deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c)); return
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		var active int64
		if err := tx.Model(&model.QuotaAllocation{}).Where("quota_id = ? AND state IN ?", quotaID, []string{model.QuotaAllocationActive, model.QuotaAllocationExhausted}).Count(&active).Error; err != nil { return err }
		if active > 0 { return errors.New("quota policy has live allocations; release or retire them before closing") }
		return tx.Model(&model.Quota{}).Where("id = ? AND owner_user_id = ? AND state = ?", quotaID, quota.OwnerUserID, model.QuotaStateActive).Update("state", model.QuotaStateClosed).Error
	})
	jsonObj(c, gin.H{"quotaId": quotaID, "closed": err == nil}, err)
}

func listQuotaPolicyGroups(c *gin.Context) {
	caller := session.GetLoginUser(c)
	groups, err := (&service.GroupService{}).List(caller, false)
	if err != nil { jsonObj(c, nil, err); return }
	visible := make([]service.GroupView, 0, len(groups))
	for _, group := range groups {
		if !group.Disabled { visible = append(visible, group) }
	}
	jsonObj(c, visible, nil)
}
