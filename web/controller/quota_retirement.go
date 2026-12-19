package controller

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
)

var allowedQuotaRetirementFilters = map[string]bool{
	"attention":     true,
	"quarantined":   true,
	"high_failure":  true,
	"expired_lease": true,
}

func registerQuotaRetirementRoutes(api *gin.RouterGroup) {
	g := api.Group("/quota/retirements", requirePanelOwner())
	g.GET("/summary", getQuotaRetirementSummary)
	g.GET("", listQuotaRetirementAttention)
	g.GET("/:id/audits", listQuotaRetirementAudits)
	g.POST("/:id/requeue", requeueQuotaRetirement)
}

func parseQuotaRetirementPagination(c *gin.Context) (limit int, before int, ok bool) {
	limit = 50
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			jsonObj(c, nil, errors.New("invalid limit"))
			return 0, 0, false
		}
		limit = n
	}
	if raw := c.Query("before"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			jsonObj(c, nil, errors.New("invalid before cursor"))
			return 0, 0, false
		}
		before = n
	}
	return limit, before, true
}

func getQuotaRetirementSummary(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	summary, err := service.GetRadiusRetirementAdminSummary(db, time.Now())
	if err != nil {
		jsonObj(c, nil, errors.New("could not load retirement summary"))
		return
	}
	jsonObj(c, summary, nil)
}

func listQuotaRetirementAttention(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	filter := strings.TrimSpace(c.Query("filter"))
	if filter == "" {
		filter = "attention"
	}
	if !allowedQuotaRetirementFilters[filter] {
		jsonObj(c, nil, errors.New("invalid filter"))
		return
	}
	limit, before, ok := parseQuotaRetirementPagination(c)
	if !ok {
		return
	}
	rows, more, nextBefore, err := service.ListRadiusRetirementAttentionAdmin(db, filter, before, limit, time.Now())
	if err != nil {
		jsonObj(c, nil, errors.New("could not list retirement intents"))
		return
	}
	jsonObj(c, gin.H{"rows": rows, "more": more, "nextBefore": nextBefore}, nil)
}

func listQuotaRetirementAudits(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, errors.New("invalid retirement intent id"))
		return
	}
	limit, before, ok := parseQuotaRetirementPagination(c)
	if !ok {
		return
	}
	rows, more, nextBefore, err := service.ListRadiusRetirementAuditAdmin(db, id, before, limit)
	if errors.Is(err, database.ErrRadiusAllocationState) {
		jsonMsg(c, "retirement intent not found", errors.New("retirement intent not found"))
		return
	}
	if err != nil {
		jsonObj(c, nil, errors.New("could not load retirement audits"))
		return
	}
	jsonObj(c, gin.H{"rows": rows, "more": more, "nextBefore": nextBefore}, nil)
}

func requeueQuotaRetirement(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	user := session.GetLoginUser(c)
	if user == nil || !user.IsPanelOwner || user.Id <= 0 || strings.TrimSpace(user.Username) == "" {
		jsonObj(c, nil, errors.New("panel owner session required"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, errors.New("invalid retirement intent id"))
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		jsonObj(c, nil, errors.New("invalid request body"))
		return
	}
	input.Reason = strings.TrimSpace(input.Reason)
	if input.Reason == "" || len(input.Reason) > 1024 {
		jsonObj(c, nil, errors.New("reason is required and must be at most 1024 bytes"))
		return
	}
	err = service.RequeueQuarantinedRadiusRetirementAdmin(db, id, user.Id, user.Username, input.Reason, time.Now())
	switch {
	case err == nil:
		jsonObj(c, gin.H{"id": id, "state": "pending"}, nil)
	case errors.Is(err, service.ErrRadiusRetirementRequeueUnsupportedProtocol):
		jsonMsg(c, "cannot requeue unsupported protocol", err)
	case errors.Is(err, database.ErrRadiusAllocationState):
		jsonMsg(c, "retirement intent is not quarantined or not found", err)
	case errors.Is(err, database.ErrRadiusAllocationInput):
		jsonMsg(c, "invalid requeue request", err)
	default:
		jsonMsg(c, "could not requeue retirement intent", errors.New("internal error"))
	}
}
