package controller

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"gorm.io/gorm"
)

var activityService service.ActivityService

func recordPanelLogin(c *gin.Context, user *model.User, kind string) {
	if err := activityService.RecordLogin(user, getRemoteIp(c), loginOS(c.GetHeader("Sec-CH-UA-Platform"), c.Request.UserAgent()), kind); err != nil {
		logger.Warning("Could not record panel login activity:", err)
	}
}

func loginOS(platform, agent string) string {
	switch strings.Trim(strings.TrimSpace(platform), `"`) {
	case "Android", "iOS", "macOS", "Windows", "Linux", "Chrome OS":
		return strings.Trim(strings.TrimSpace(platform), `"`)
	}
	for _, os := range []struct{ token, name string }{
		{"Android", "Android"}, {"iPhone", "iOS"}, {"iPad", "iOS"}, {"iPod", "iOS"}, {"CrOS", "Chrome OS"},
		{"Windows", "Windows"}, {"Mac OS", "macOS"}, {"Linux", "Linux"}, {"FreeBSD", "FreeBSD"},
	} {
		if strings.Contains(agent, os.token) {
			return os.name
		}
	}
	return ""
}

func activityPage(mode string) gin.HandlerFunc {
	return func(c *gin.Context) {
		data := gin.H{"activityMode": mode, "trashDaysPerGB": 0}
		if user := session.GetLoginUser(c); mode == "trash" && user.IsRepresentativeAccount() {
			if profile, err := (&service.ResellerService{}).ProfileFor(user.Id); err == nil && !profile.ConsumptionBased {
				data["trashDaysPerGB"] = profile.DaysPerGB
			}
		}
		titleKey := "pages.activity." + mode
		if mode == "topup-requests" {
			titleKey = "pages.activity.topupRequests"
		} else if mode == "reseller-changes" {
			titleKey = "pages.activity.resellerChanges"
		} else if c.Query("scope") == "reseller" && mode == "expired" {
			titleKey = "pages.activity.resellerExpired"
		} else if c.Query("scope") == "reseller" && mode == "payments" {
			titleKey = "pages.activity.resellerPayments"
		}
		html(c, "activity.html", titleKey, data)
	}
}

func requireResellerActivity(c *gin.Context) {
	user := session.GetLoginUser(c)
	allowed := user != nil && user.Enable && (canReviewAllTopupRequests(user) || (user.IsReseller && user.AllowResellerActivity))
	if !allowed {
		deny(c, http.StatusForbidden, "pages.admins.forbidden", landingPath(c))
		return
	}
	c.Next()
}

func activityRows[T any](c *gin.Context, rows []T, err error) {
	more := len(rows) > service.ActivityPageSize
	if more {
		rows = rows[:service.ActivityPageSize]
	}
	jsonObj(c, gin.H{"rows": rows, "more": more}, err)
}

func registerActivityRoutes(api *gin.RouterGroup) {
	g := api.Group("/activity")
	g.Use(func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Next()
	})
	registerClientActivityRoutes(g)
	g.GET("/logins", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		filter, ok := readActivityHistoryFilter(c, user)
		if !ok {
			return
		}
		rows, err := activityService.LoginEvents(user, c.Query("scope") == "own", activityBefore(c), filter)
		more := len(rows) > service.ActivityPageSize
		if more {
			rows = rows[:service.ActivityPageSize]
		}
		result := gin.H{"rows": rows, "more": more}
		if err == nil && user.IsPanelOwner {
			accounts, loadErr := activityService.LoginHistoryAccounts()
			result["accounts"] = accounts
			err = loadErr
			if err == nil {
				result["historyActors"], err = activityService.HistoryActors(false)
			}
		}
		jsonObj(c, result, err)
	})
	g.POST("/logins/settings", requirePanelOwner(), func(c *gin.Context) {
		var input struct {
			UserID  int `json:"userId"`
			Enabled *bool
		}
		if !bindActivity(c, &input) {
			return
		}
		if input.Enabled == nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("missing login logging preference"))
			return
		}
		jsonMsg(c, "", activityService.SetLoginHistoryVisible(input.UserID, *input.Enabled))
	})
	g.POST("/logins/purge", requirePanelOwner(), purgeActivityHistory(false))
	g.GET("/renewals", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		filter, ok := readActivityHistoryFilter(c, user)
		if !ok {
			return
		}
		rows, err := activityService.RenewalEvents(user, activityBefore(c), filter)
		more := len(rows) > service.ActivityPageSize
		if more {
			rows = rows[:service.ActivityPageSize]
		}
		result := gin.H{"rows": rows, "more": more, "enabled": !user.RenewalNoticesDisabled}
		if err == nil && user.IsPanelOwner {
			result["historyActors"], err = activityService.HistoryActors(true)
		}
		jsonObj(c, result, err)
	})
	g.POST("/renewals/purge", requirePanelOwner(), purgeActivityHistory(true))
	g.POST("/renewals/settings", func(c *gin.Context) {
		var input struct{ Enabled *bool }
		if !bindActivity(c, &input) {
			return
		}
		if input.Enabled == nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("missing notification preference"))
			return
		}
		jsonMsg(c, "", activityService.SetRenewalNotices(session.GetLoginUser(c), *input.Enabled))
	})
	g.GET("/notices", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		expired := service.ActivityNotice{}
		if user.IsPanelOwner || user.Can(model.PermAccessInbounds) {
			var err error
			expired, err = activityService.Notifications(user, "expired")
			if err != nil {
				jsonObj(c, nil, err)
				return
			}
		}
		renewals, err := activityService.Notifications(user, "renewals")
		if err != nil {
			jsonObj(c, nil, err)
			return
		}
		changes, err := activityService.Notifications(user, "changes")
		if err != nil {
			jsonObj(c, nil, err)
			return
		}
		payments, err := activityService.Notifications(user, "payments")
		var lowQuota, lowValidity service.ActivityNotice
		if err == nil && user.Can(model.PermAccessInbounds) && !session.ThresholdNoticeRead(c, "lowQuota") {
			lowQuota, err = activityService.LowQuotaNotice(user)
		}
		if err == nil && user.Can(model.PermAccessInbounds) && !session.ThresholdNoticeRead(c, "lowValidity") {
			lowValidity, err = activityService.LowValidityNotice(user)
		}
		jsonObj(c, gin.H{"expired": expired, "renewals": renewals, "payments": payments, "changes": changes, "lowQuota": lowQuota, "lowValidity": lowValidity}, err)
	})
	g.POST("/notices/dismiss", func(c *gin.Context) {
		var input struct {
			Kind    string
			Through int64
		}
		if !bindActivity(c, &input) {
			return
		}
		user := session.GetLoginUser(c)
		threshold := input.Kind == "lowQuota" || input.Kind == "lowValidity"
		valid := input.Kind == "renewals" || input.Kind == "changes" && user.IsPanelOwner ||
			input.Kind == "expired" && (user.IsPanelOwner || user.Can(model.PermAccessInbounds)) ||
			(input.Kind == "payments" || threshold) && user.Can(model.PermAccessInbounds)
		if input.Through <= 0 || !valid {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("invalid notice"))
			return
		}
		if threshold {
			jsonMsg(c, "", session.MarkThresholdNoticeRead(c, input.Kind))
			return
		}
		jsonMsg(c, "", activityService.DismissNotice(user, input.Kind, input.Through))
	})
	g.GET("/thresholds", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		targetID := user.Id
		if raw := strings.TrimSpace(c.Query("userId")); raw != "" && user.IsPanelOwner {
			if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
				targetID = n
			}
		}
		gb, days := service.GetActivityThresholds(targetID)
		jsonObj(c, gin.H{"userId": targetID, "lowQuotaGB": gb, "lowValidityDays": days}, nil)
	})
	g.POST("/thresholds", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		var input struct {
			UserID          *int    `json:"userId" form:"userId"`
			LowQuotaGB      float64 `json:"lowQuotaGB" form:"lowQuotaGB"`
			LowValidityDays int     `json:"lowValidityDays" form:"lowValidityDays"`
		}
		if err := c.ShouldBind(&input); err != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("invalid activity request"))
			return
		}
		targetID := user.Id
		if input.UserID != nil && *input.UserID != user.Id {
			if !user.IsPanelOwner {
				deny(c, http.StatusForbidden, "pages.admins.ownerOnly", landingPath(c))
				return
			}
			targetID = *input.UserID
		}
		if err := service.SetActivityThresholds(targetID, input.LowQuotaGB, input.LowValidityDays); err != nil {
			jsonMsg(c, err.Error(), err)
			return
		}
		gb, days := service.GetActivityThresholds(targetID)
		jsonObj(c, gin.H{"userId": targetID, "lowQuotaGB": gb, "lowValidityDays": days}, nil)
	})
	registerClientThreshold(g.Group("/lowQuota", requirePerm(model.PermAccessInbounds)), false)
	registerClientThreshold(g.Group("/lowValidity", requirePerm(model.PermAccessInbounds)), true)
	registerPaymentReminderRoutes(g.Group("/payments", requirePerm(model.PermAccessInbounds)))
	registerTrashRoutes(g.Group("/trash"))
	owner := g.Group("", requirePanelOwner())
	owner.GET("/balancers", func(c *gin.Context) {
		status, err := (&service.XrayService{}).BalancerStatuses(c.Request.Context())
		jsonObj(c, status, err)
	})
	owner.GET("/gateway", func(c *gin.Context) {
		status, err := (&service.XrayService{}).GatewayStatus(c.Request.Context())
		jsonObj(c, status, err)
	})
	g.GET("/changes/settings", func(c *gin.Context) {
		enabled, err := activityService.ChangeLogging()
		if err != nil {
			jsonObj(c, nil, err)
			return
		}
		user := session.GetLoginUser(c)
		retentionDays := 0
		if user.IsPanelOwner {
			retentionDays, err = activityService.ChangeRetention()
			if err != nil {
				jsonObj(c, nil, err)
				return
			}
		}
		months, err := activityService.ChangeMonths(user)
		jsonObj(c, gin.H{"enabled": enabled, "months": months, "retentionDays": retentionDays}, err)
	})
	owner.POST("/changes/settings", func(c *gin.Context) {
		var input struct{ Enabled *bool }
		if !bindActivity(c, &input) {
			return
		}
		if input.Enabled == nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("missing activity setting"))
			return
		}
		jsonMsg(c, "", activityService.SetChangeLogging(*input.Enabled))
	})
	g.GET("/changes", func(c *gin.Context) {
		month, err := time.Parse("2006-01", c.Query("month"))
		if err != nil {
			jsonObj(c, nil, errors.New("invalid month"))
			return
		}
		user := session.GetLoginUser(c)
		owners := []string{}
		if user.IsPanelOwner {
			owners, err = activityService.ChangeOwners(month)
			if err != nil {
				jsonObj(c, nil, err)
				return
			}
		}
		rows, err := activityService.ChangeEvents(month, c.Query("owner"), activityBefore(c), user)
		more := len(rows) > service.ActivityPageSize
		if more {
			rows = rows[:service.ActivityPageSize]
		}
		result := gin.H{"rows": rows, "more": more, "owners": owners}
		if err == nil && user.IsPanelOwner {
			result["hiddenBy"], err = activityService.ClientChangeHiddenUsers(user, rows)
		}
		jsonObj(c, result, err)
	})
	g.POST("/changes/hide", func(c *gin.Context) {
		var input struct{ ID int64 }
		if !bindActivity(c, &input) {
			return
		}
		jsonMsg(c, "", activityService.HideClientChange(session.GetLoginUser(c), input.ID))
	})
	owner.POST("/changes/restore", func(c *gin.Context) {
		var input struct {
			ID     int64
			UserID int `json:"userId" form:"userId"`
		}
		if !bindActivity(c, &input) {
			return
		}
		err := activityService.RestoreClientChange(session.GetLoginUser(c), input.ID, input.UserID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "pages.activity.noHiddenChange"))
			return
		}
		jsonMsg(c, "", err)
	})
	owner.POST("/changes/retention", func(c *gin.Context) {
		var input struct{ Days *int }
		if !bindActivity(c, &input) {
			return
		}
		if input.Days == nil || *input.Days < 0 || *input.Days > 3650 {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("invalid activity retention"))
			return
		}
		jsonMsg(c, "", activityService.SetChangeRetention(*input.Days))
	})
	owner.POST("/changes/purge", func(c *gin.Context) {
		var input struct{ Month string }
		if !bindActivity(c, &input) {
			return
		}
		month, err := time.Parse("2006-01", input.Month)
		if err != nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("invalid month"))
			return
		}
		jsonMsg(c, "", activityService.PurgeChangeEvents(month))
	})
	registerSubscriptionAppRoutes(owner)
	registerTopupActivityRoutes(g)
}

func parseActivityHistoryFilter(userID int, date string) (service.ActivityHistoryFilter, error) {
	filter := service.ActivityHistoryFilter{UserID: userID}
	if userID < 0 {
		return filter, errors.New("invalid history account")
	}
	var err error
	if date != "" {
		filter.Through, err = time.Parse(time.DateOnly, date)
	}
	return filter, err
}

func readActivityHistoryFilter(c *gin.Context, user *model.User) (service.ActivityHistoryFilter, bool) {
	if !user.IsPanelOwner {
		return service.ActivityHistoryFilter{}, true
	}
	id, err := strconv.Atoi(c.DefaultQuery("userId", "0"))
	if err == nil {
		var filter service.ActivityHistoryFilter
		filter, err = parseActivityHistoryFilter(id, c.Query("date"))
		if err == nil {
			return filter, true
		}
	}
	jsonMsg(c, I18nWeb(c, "somethingWentWrong"), err)
	return service.ActivityHistoryFilter{}, false
}

func purgeActivityHistory(renewals bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var input struct {
			UserID int `json:"userId"`
			Date   string
			Scope  string
		}
		if !bindActivity(c, &input) {
			return
		}
		if !renewals && input.Scope == "own" {
			input.UserID = session.GetLoginUser(c).Id
		}
		filter, err := parseActivityHistoryFilter(input.UserID, input.Date)
		if err == nil {
			if renewals {
				err = activityService.PurgeRenewalEvents(filter)
			} else {
				err = activityService.PurgeLoginEvents(filter, time.Now())
			}
		}
		jsonMsg(c, "", err)
	}
}

func registerClientThreshold(g *gin.RouterGroup, validity bool) {
	g.GET("", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		load, disabled := activityService.LowQuotaClients, user.LowQuotaNoticesDisabled
		if validity {
			load, disabled = activityService.LowValidityClients, user.LowValidityNoticesDisabled
		}
		rows, err := load(user, activityBefore(c))
		more := len(rows) > service.ActivityPageSize
		if more {
			rows = rows[:service.ActivityPageSize]
		}
		jsonObj(c, gin.H{"rows": rows, "more": more, "enabled": !disabled}, err)
	})
	g.POST("/settings", func(c *gin.Context) {
		var input struct{ Enabled *bool }
		if !bindActivity(c, &input) {
			return
		}
		if input.Enabled == nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("missing notification preference"))
			return
		}
		save := activityService.SetLowQuotaNotices
		if validity {
			save = activityService.SetLowValidityNotices
		}
		jsonMsg(c, "", save(session.GetLoginUser(c), *input.Enabled))
	})
}

func registerPaymentReminderRoutes(g *gin.RouterGroup) {
	g.GET("", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		rows, err := activityService.PendingPayments(user, activityBefore(c))
		more := len(rows) > service.ActivityPageSize
		if more {
			rows = rows[:service.ActivityPageSize]
		}
		jsonObj(c, gin.H{"rows": rows, "more": more, "enabled": user.PaymentReminders}, err)
	})
	g.POST("/settings", func(c *gin.Context) {
		var input struct{ Enabled *bool }
		if !bindActivity(c, &input) {
			return
		}
		if input.Enabled == nil {
			jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("missing payment reminder setting"))
			return
		}
		jsonMsg(c, "", activityService.SetPaymentReminders(session.GetLoginUser(c), *input.Enabled))
	})
	g.POST("/confirm", func(c *gin.Context) {
		var input struct{ ID int64 }
		if !bindActivity(c, &input) {
			return
		}
		err := activityService.ConfirmPayment(session.GetLoginUser(c), input.ID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "pages.activity.paymentUnavailable"))
			return
		}
		if err != nil {
			jsonMsg(c, "", err)
			return
		}
		pureJsonMsg(c, http.StatusOK, true, I18nWeb(c, "pages.activity.paymentRecorded"))
	})
	g.POST("/free", func(c *gin.Context) {
		var input struct{ ID int64 }
		if !bindActivity(c, &input) {
			return
		}
		err := activityService.MarkPaymentFree(session.GetLoginUser(c), input.ID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "pages.activity.paymentUnavailable"))
			return
		}
		if err != nil {
			jsonMsg(c, "", err)
			return
		}
		pureJsonMsg(c, http.StatusOK, true, I18nWeb(c, "pages.activity.paymentRecorded"))
	})
}

func registerTrashRoutes(g *gin.RouterGroup) {
	trash := service.TrashService{}
	for _, kind := range []string{service.TrashClient, service.TrashManager} {
		scope := g.Group("/" + kind)
		if kind == service.TrashManager {
			scope.Use(requirePanelOwner())
		}
		scope.GET("", func(c *gin.Context) {
			rows, err := trash.List(session.GetLoginUser(c), kind, activityBefore(c))
			activityRows(c, rows, err)
		})
		scope.POST("/restore", func(c *gin.Context) {
			var input struct {
				ID int64
				service.TrashClientPlan
			}
			if !bindActivity(c, &input) {
				return
			}
			ids, err := trash.Restore(session.GetLoginUser(c), kind, input.ID, &input.TrashClientPlan)
			if errors.Is(err, service.ErrTrashClientPlan) {
				pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "pages.activity.trashClientNote"))
				return
			}
			if errors.Is(err, service.ErrTrashConflict) || errors.Is(err, gorm.ErrRecordNotFound) {
				pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "pages.activity.trashUnavailable"))
				return
			}
			if err == nil && len(ids) != 0 {
				(&InboundController{}).reconcileForInbounds(ids, true)
			}
			jsonMsg(c, "", err)
		})
		scope.POST("/delete", func(c *gin.Context) {
			var input struct{ ID int64 }
			if !bindActivity(c, &input) {
				return
			}
			if input.ID <= 0 {
				jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("invalid trash entry"))
				return
			}
			err := trash.Purge(session.GetLoginUser(c), kind, input.ID)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "pages.activity.trashUnavailable"))
				return
			}
			jsonMsg(c, "", err)
		})
		scope.POST("/empty", func(c *gin.Context) {
			var input struct{ Confirm bool }
			if !bindActivity(c, &input) {
				return
			}
			if !input.Confirm {
				jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("missing trash confirmation"))
				return
			}
			jsonMsg(c, "", trash.Purge(session.GetLoginUser(c), kind, 0))
		})
	}
}

func activityBefore(c *gin.Context) int64 {
	before, _ := strconv.ParseInt(c.Query("before"), 10, 64)
	return before
}

func bindActivity(c *gin.Context, input any) bool {
	if c.ContentType() != "application/json" || c.ShouldBindJSON(input) != nil {
		jsonMsg(c, I18nWeb(c, "somethingWentWrong"), errors.New("invalid activity request"))
		return false
	}
	return true
}

func registerSubscriptionAppRoutes(g *gin.RouterGroup) {
	settings := &service.SettingService{}
	g.GET("/apps", func(c *gin.Context) {
		apps, err := settings.SubscriptionApps()
		jsonObj(c, apps, err)
	})
	g.POST("/apps", func(c *gin.Context) {
		var input struct{ Apps []service.SubscriptionApp }
		if !bindActivity(c, &input) {
			return
		}
		err := settings.SetSubscriptionApps(input.Apps)
		if errors.Is(err, service.ErrInvalidSubscriptionApps) {
			pureJsonMsg(c, http.StatusOK, false, I18nWeb(c, "pages.activity.invalidApps"))
			return
		}
		jsonMsg(c, "", err)
	})
}

func registerTopupActivityRoutes(g *gin.RouterGroup) {
	topupEvents := []string{
		model.WalletLedgerTopup,
		model.WalletLedgerBatchQueued,
		model.WalletLedgerBatchActivated,
		model.WalletLedgerTransferIn,
		model.WalletLedgerTransferOut,
		model.WalletLedgerAdjustment,
	}
	g.GET("/topups", func(c *gin.Context) {
		db := database.GetDB()
		if db == nil {
			activityRows[struct{}](c, nil, errors.New("database unavailable"))
			return
		}
		if !db.Migrator().HasTable(&model.WalletLedger{}) {
			jsonObj(c, gin.H{"rows": []any{}, "more": false}, nil)
			return
		}
		user := session.GetLoginUser(c)
		q := db.Model(&model.WalletLedger{}).Where("event_type IN ?", topupEvents)
		if !canReviewAllTopupRequests(user) {
			q = q.Where("owner_user_id = ? OR actor_user_id = ?", user.Id, user.Id)
		}
		if before := activityBefore(c); before > 0 {
			q = q.Where("id < ?", before)
		}
		const pageSize = 100
		var entries []model.WalletLedger
		if err := q.Order("id DESC").Limit(pageSize + 1).Find(&entries).Error; err != nil {
			jsonObj(c, nil, err)
			return
		}
		more := len(entries) > pageSize
		if more {
			entries = entries[:pageSize]
		}
		names := loadUsernamesMap(db)
		defaultCur := defaultCurrencyForLang(c.GetString("lang"))
		var curSetting model.Setting
		if err := db.Where("key = ?", "panelWalletCurrency").First(&curSetting).Error; err == nil {
			cand := strings.ToUpper(strings.TrimSpace(curSetting.Value))
			if isSupportedCurrency(cand) {
				defaultCur = cand
			}
		}
		walletCurrencies := make(map[int]string)
		if db.Migrator().HasTable(&model.OwnerWallet{}) {
			var wallets []model.OwnerWallet
			if err := db.Select("owner_user_id", "currency").Find(&wallets).Error; err == nil {
				for _, w := range wallets {
					cur := strings.ToUpper(strings.TrimSpace(w.Currency))
					if cur != "" {
						walletCurrencies[w.OwnerUserID] = cur
					}
				}
			}
		}
		type topupActivityRow struct {
			ID           int64  `json:"id"`
			Owner        string `json:"owner"`
			Actor        string `json:"actor"`
			Kind         string `json:"kind"`
			Amount       int64  `json:"amount"`
			BalanceAfter int64  `json:"balanceAfter"`
			Currency     string `json:"currency"`
			Note         string `json:"note"`
			At           int64  `json:"at"`
		}
		rows := make([]topupActivityRow, 0, len(entries))
		for _, e := range entries {
			cur := walletCurrencies[e.OwnerUserID]
			if cur == "" {
				cur = defaultCur
			}
			actor := names[e.ActorUserID]
			if actor == "" && e.ActorUserID > 0 {
				actor = "—"
			}
			ownerName := names[e.OwnerUserID]
			if ownerName == "" {
				ownerName = "—"
			}
			rows = append(rows, topupActivityRow{
				ID:           e.ID,
				Owner:        ownerName,
				Actor:        actor,
				Kind:         e.EventType,
				Amount:       e.Amount,
				BalanceAfter: e.BalanceAfter,
				Currency:     cur,
				Note:         e.Note,
				At:           e.CreatedAt.UnixMilli(),
			})
		}
		jsonObj(c, gin.H{"rows": rows, "more": more}, nil)
	})

	g.GET("/topup-requests", func(c *gin.Context) {
		db := database.GetDB()
		if db == nil {
			activityRows[struct{}](c, nil, errors.New("database unavailable"))
			return
		}
		if !db.Migrator().HasTable(&model.WalletTopupRequest{}) {
			jsonObj(c, gin.H{"rows": []any{}, "more": false}, nil)
			return
		}
		user := session.GetLoginUser(c)
		canReviewAll := canReviewAllTopupRequests(user)
		q := db.Model(&model.WalletTopupRequest{})
		if !canReviewAll {
			if user == nil || !user.IsReseller || !db.Migrator().HasTable(&model.OwnerWallet{}) {
				jsonObj(c, gin.H{"rows": []any{}, "more": false}, nil)
				return
			}
			var childIDs []int
			if err := db.Model(&model.OwnerWallet{}).Where("parent_user_id = ?", user.Id).Pluck("owner_user_id", &childIDs).Error; err != nil || len(childIDs) == 0 {
				jsonObj(c, gin.H{"rows": []any{}, "more": false}, nil)
				return
			}
			q = q.Where("owner_user_id IN ?", childIDs)
		}
		if before := activityBefore(c); before > 0 {
			q = q.Where("id < ?", before)
		}
		const pageSize = 100
		var reqs []model.WalletTopupRequest
		if err := q.Order("id DESC").Limit(pageSize + 1).Find(&reqs).Error; err != nil {
			jsonObj(c, nil, err)
			return
		}
		more := len(reqs) > pageSize
		if more {
			reqs = reqs[:pageSize]
		}
		names := loadUsernamesMap(db)
		defaultCur := defaultCurrencyForLang(c.GetString("lang"))
		var curSetting model.Setting
		if err := db.Where("key = ?", "panelWalletCurrency").First(&curSetting).Error; err == nil {
			cand := strings.ToUpper(strings.TrimSpace(curSetting.Value))
			if isSupportedCurrency(cand) {
				defaultCur = cand
			}
		}
		walletCurrencies := make(map[int]string)
		if db.Migrator().HasTable(&model.OwnerWallet{}) {
			var wallets []model.OwnerWallet
			if err := db.Select("owner_user_id", "currency").Find(&wallets).Error; err == nil {
				for _, w := range wallets {
					cur := strings.ToUpper(strings.TrimSpace(w.Currency))
					if cur != "" {
						walletCurrencies[w.OwnerUserID] = cur
					}
				}
			}
		}
		type topupReqActivityRow struct {
			ID           int    `json:"id"`
			Owner        string `json:"owner"`
			Actor        string `json:"actor"`
			Kind         string `json:"kind"`
			Amount       int64  `json:"amount"`
			DurationDays int    `json:"durationDays"`
			Currency     string `json:"currency"`
			TrackingCode string `json:"trackingCode"`
			Note         string `json:"note"`
			ReceiptName  string `json:"receiptName"`
			ReceiptData  string `json:"receiptData"`
			ApprovedMode string `json:"approvedMode"`
			IsIncoming   bool   `json:"isIncoming"`
			At           int64  `json:"at"`
		}
		rows := make([]topupReqActivityRow, 0, len(reqs))
		for _, r := range reqs {
			cur := walletCurrencies[r.OwnerUserID]
			if cur == "" {
				cur = defaultCur
			}
			ownerName := names[r.OwnerUserID]
			if ownerName == "" {
				ownerName = "—"
			}
			actor := names[r.ReviewedBy]
			if actor == "" && r.ReviewedBy > 0 {
				actor = "—"
			}
			rows = append(rows, topupReqActivityRow{
				ID:           r.ID,
				Owner:        ownerName,
				Actor:        actor,
				Kind:         r.State,
				Amount:       r.Amount,
				DurationDays: r.DurationDays,
				Currency:     cur,
				TrackingCode: r.TrackingCode,
				Note:         r.Note,
				ReceiptName:  r.ReceiptName,
				ReceiptData:  r.ReceiptData,
				ApprovedMode: r.ApprovedMode,
				IsIncoming:   canReviewAll || r.OwnerUserID != user.Id,
				At:           r.CreatedAt.UnixMilli(),
			})
		}
		jsonObj(c, gin.H{"rows": rows, "more": more}, nil)
	})

	g.GET("/reseller-changes", requireResellerActivity, func(c *gin.Context) {
		db := database.GetDB()
		if db == nil {
			activityRows[struct{}](c, nil, errors.New("database unavailable"))
			return
		}
		if !db.Migrator().HasTable(&model.ResellerAuditEvent{}) {
			jsonObj(c, gin.H{"rows": []any{}, "more": false}, nil)
			return
		}
		user := session.GetLoginUser(c)
		canViewAll := canReviewAllTopupRequests(user)
		q := db.Model(&model.ResellerAuditEvent{})
		if !canViewAll {
			q = q.Where("actor_user_id = ? OR parent_user_id = ? OR target_user_id = ?", user.Id, user.Id, user.Id)
		}
		if before := activityBefore(c); before > 0 {
			q = q.Where("id < ?", before)
		}
		const pageSize = 100
		var events []model.ResellerAuditEvent
		if err := q.Order("id DESC").Limit(pageSize + 1).Find(&events).Error; err != nil {
			jsonObj(c, nil, err)
			return
		}
		more := len(events) > pageSize
		if more {
			events = events[:pageSize]
		}
		names := loadUsernamesMap(db)
		type resellerChangeRow struct {
			ID      int64  `json:"id"`
			Owner   string `json:"owner"`
			Actor   string `json:"actor"`
			Kind    string `json:"kind"`
			Details string `json:"details"`
			At      int64  `json:"at"`
		}
		rows := make([]resellerChangeRow, 0, len(events))
		for _, ev := range events {
			targetName := names[ev.TargetUserID]
			if targetName == "" {
				targetName = "—"
			}
			actorName := names[ev.ActorUserID]
			if actorName == "" {
				actorName = "—"
			}
			details := strings.TrimSpace(ev.DetailsJSON)
			if details == "{}" {
				details = ""
			}
			rows = append(rows, resellerChangeRow{
				ID:      ev.ID,
				Owner:   targetName,
				Actor:   actorName,
				Kind:    ev.EventType,
				Details: details,
				At:      ev.CreatedAt.UnixMilli(),
			})
		}
		jsonObj(c, gin.H{"rows": rows, "more": more}, nil)
	})
}

func pendingTopupRequestsNotice(user *model.User) service.ActivityNotice {
	db := database.GetDB()
	if db == nil || user == nil || !db.Migrator().HasTable(&model.WalletTopupRequest{}) {
		return service.ActivityNotice{}
	}
	canReviewAll := canReviewAllTopupRequests(user)
	q := db.Model(&model.WalletTopupRequest{}).Where("state = ?", model.WalletTopupStatePending)
	if !canReviewAll {
		if !user.IsReseller || !db.Migrator().HasTable(&model.OwnerWallet{}) {
			return service.ActivityNotice{}
		}
		var childIDs []int
		if err := db.Model(&model.OwnerWallet{}).Where("parent_user_id = ?", user.Id).Pluck("owner_user_id", &childIDs).Error; err != nil || len(childIDs) == 0 {
			return service.ActivityNotice{}
		}
		q = q.Where("owner_user_id IN ?", childIDs)
	}
	var reqs []model.WalletTopupRequest
	if err := q.Order("id DESC").Limit(50).Find(&reqs).Error; err != nil || len(reqs) == 0 {
		return service.ActivityNotice{}
	}
	var total int64
	_ = q.Count(&total).Error
	namesMap := loadUsernamesMap(db)
	names := make([]string, 0, len(reqs))
	var through int64
	for _, r := range reqs {
		if ms := r.CreatedAt.UnixMilli(); ms > through {
			through = ms
		}
		if n := namesMap[r.OwnerUserID]; n != "" {
			names = append(names, n)
		}
	}
	return service.ActivityNotice{
		Count:   total,
		Names:   names,
		Through: through,
	}
}

