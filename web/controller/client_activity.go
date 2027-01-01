package controller

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"gorm.io/gorm"
)

const clientActivityPreferenceKey = "recordClientActivity"

func requireClientActivity(c *gin.Context) {
	if !service.CanUseClientActivity(session.GetLoginUser(c)) {
		deny(c, http.StatusForbidden, "pages.admins.forbidden", landingPath(c))
		return
	}
	c.Next()
}

func clientActivityPage(c *gin.Context) {
	resellerScope := c.Query("scope") == "reseller"
	titleKey := "pages.activity.clientConnections"
	if resellerScope {
		titleKey = "pages.activity.resellerClientConnections"
	}
	html(c, "client_activity.html", titleKey, gin.H{
		"onlineGeo":     service.ClientActivityOnlineGeoEnabled(),
		"resellerScope": resellerScope,
	})
}

func registerClientActivityRoutes(g *gin.RouterGroup) {
	g = g.Group("/clientConnections", requireClientActivity)
	g.GET("", func(c *gin.Context) {
		before, _ := strconv.Atoi(c.Query("before"))
		search := c.Query("search")
		if len(search) > 400 {
			pureJsonMsg(c, http.StatusBadRequest, false, I18nWeb(c, "somethingWentWrong"))
			return
		}
		rows, err := service.ClientActivityListScoped(session.GetLoginUser(c), before, search, c.Query("scope") == "reseller")
		activityRows(c, rows, err)
	})
	g.GET("/preference/:email", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		if !user.Can(model.PermEditClient) && !user.IsPanelOwner {
			denyNotFound(c)
			return
		}
		enabled, err := service.ClientActivitySetting(user, c.Param("email"))
		jsonObj(c, enabled, err)
	})
	g.POST("/preference/:email", func(c *gin.Context) {
		user := session.GetLoginUser(c)
		if !user.Can(model.PermEditClient) && !user.IsPanelOwner {
			denyNotFound(c)
			return
		}
		var input struct{ Enabled *bool }
		if !bindActivity(c, &input) {
			return
		}
		if input.Enabled == nil {
			pureJsonMsg(c, http.StatusBadRequest, false, I18nWeb(c, "somethingWentWrong"))
			return
		}
		respondClientActivityWrite(c, service.SetClientActivity(user, c.Param("email"), *input.Enabled))
	})
	g.GET("/:id/onlineIPs", func(c *gin.Context) {
		id, _ := strconv.Atoi(c.Param("id"))
		ips, err := service.ClientActivityOnlineIPs(c.Request.Context(), session.GetLoginUser(c), id)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			denyNotFound(c)
			return
		}
		jsonObj(c, ips, err)
	})
	g.GET("/:id", func(c *gin.Context) {
		id, _ := strconv.Atoi(c.Param("id"))
		ipPage, _ := strconv.Atoi(c.Query("ipPage"))
		sitePage, _ := strconv.Atoi(c.Query("sitePage"))
		sessionPage, _ := strconv.Atoi(c.Query("sessionPage"))
		if ipPage > 10000 || sitePage > 10000 || sessionPage > 10000 {
			pureJsonMsg(c, http.StatusBadRequest, false, I18nWeb(c, "somethingWentWrong"))
			return
		}
		details, err := service.ClientActivityDetailsFor(c.Request.Context(), session.GetLoginUser(c), id, max(ipPage, 1), max(sitePage, 1), max(sessionPage, 1), locale.RequestLanguage(c))
		if errors.Is(err, gorm.ErrRecordNotFound) {
			denyNotFound(c)
			return
		}
		jsonObj(c, details, err)
	})
	g.POST("/geo", requirePanelOwner(), func(c *gin.Context) {
		var input struct{ Enabled *bool }
		if !bindActivity(c, &input) {
			return
		}
		if input.Enabled == nil {
			pureJsonMsg(c, http.StatusBadRequest, false, I18nWeb(c, "somethingWentWrong"))
			return
		}
		jsonMsg(c, "", service.SetClientActivityOnlineGeo(*input.Enabled))
	})

	g.POST("/purge", func(c *gin.Context) {
		respondClientActivityWrite(c, service.PurgeClientActivity(session.GetLoginUser(c), 0))
	})
	g.POST("/:id/purge", func(c *gin.Context) {
		id, _ := strconv.Atoi(c.Param("id"))
		if id <= 0 {
			denyNotFound(c)
			return
		}
		var input struct {
			Details  bool
			Sessions bool
			From     string
			Through  string
		}
		if !bindActivity(c, &input) {
			return
		}
		filter := service.ClientActivityPurgeFilter{Details: input.Details, Sessions: input.Sessions}
		input.From, input.Through = strings.TrimSpace(input.From), strings.TrimSpace(input.Through)
		if input.From != "" || input.Through != "" {
			from, fromErr := time.Parse(time.DateOnly, input.From)
			through, throughErr := time.Parse(time.DateOnly, input.Through)
			if fromErr != nil || throughErr != nil || through.Before(from) {
				pureJsonMsg(c, http.StatusBadRequest, false, I18nWeb(c, "pages.activity.invalidPurgeDates"))
				return
			}
			filter.From, filter.Before = from.UnixMilli(), through.AddDate(0, 0, 1).UnixMilli()
		}
		if !filter.Details && !filter.Sessions {
			pureJsonMsg(c, http.StatusBadRequest, false, I18nWeb(c, "pages.activity.selectActivityLogs"))
			return
		}
		respondClientActivityWrite(c, service.PurgeClientActivityFiltered(session.GetLoginUser(c), id, filter))
	})
}

func respondClientActivityWrite(c *gin.Context, err error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		denyNotFound(c)
		return
	}
	jsonMsg(c, I18nWeb(c, "delete"), err)
}

// This option travels outside the inbound JSON, so inbound imports, mirrors,
// bots, or bulk edits cannot toggle collection by posting a client entry.
func readActivityPreference(c *gin.Context) bool {
	raw, present := c.GetQuery(clientActivityPreferenceKey)
	if !present {
		return true
	}
	if !service.CanUseClientActivity(session.GetLoginUser(c)) {
		deny(c, http.StatusForbidden, "pages.admins.forbidden", landingPath(c))
		return false
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		pureJsonMsg(c, http.StatusBadRequest, false, I18nWeb(c, "somethingWentWrong"))
		return false
	}
	c.Set(clientActivityPreferenceKey, enabled)
	return true
}

func checkActivityTarget(c *gin.Context, email string) bool {
	if _, present := c.Get(clientActivityPreferenceKey); !present {
		return true
	}
	value, err := service.ClientActivitySetting(session.GetLoginUser(c), email)
	if err != nil {
		jsonObj(c, nil, err)
		return false
	}
	if value == nil {
		denyNotFound(c)
		return false
	}
	return true
}

func applyActivityPreference(c *gin.Context, email string) error {
	if enabled, present := c.Get(clientActivityPreferenceKey); present {
		return service.SetClientActivity(session.GetLoginUser(c), email, enabled.(bool))
	}
	return nil
}

const (
	unpaidCutoffEnabledKey = "unpaidCutoffEnabled"
	unpaidCutoffGBKey      = "unpaidCutoffGB"
)

func readUnpaidCutoffPreference(c *gin.Context) bool {
	raw, present := c.GetQuery(unpaidCutoffEnabledKey)
	if !present {
		return true
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		pureJsonMsg(c, http.StatusBadRequest, false, I18nWeb(c, "somethingWentWrong"))
		return false
	}
	gb := service.DefaultUnpaidCutoffGB
	if rawGB, ok := c.GetQuery(unpaidCutoffGBKey); ok && strings.TrimSpace(rawGB) != "" {
		parsed, err := strconv.ParseFloat(rawGB, 64)
		if err != nil || parsed <= 0 {
			gb = service.DefaultUnpaidCutoffGB
		} else {
			gb = parsed
		}
	}
	c.Set(unpaidCutoffEnabledKey, enabled)
	c.Set(unpaidCutoffGBKey, gb)
	return true
}

func applyUnpaidCutoffPreference(c *gin.Context, email string) error {
	enabled, present := c.Get(unpaidCutoffEnabledKey)
	if !present {
		return nil
	}
	gb := service.DefaultUnpaidCutoffGB
	if val, ok := c.Get(unpaidCutoffGBKey); ok {
		gb = val.(float64)
	}
	return service.ApplyUnpaidCutoff(email, enabled.(bool), gb, false)
}
