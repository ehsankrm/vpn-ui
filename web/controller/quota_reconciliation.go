package controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maxReconciliationEvidenceBytes = 16 * 1024

var allowedReconciliationDecisions = map[string]bool{
	"accepted": true,
	"rejected": true,
	"needs_followup": true,
}

func registerQuotaReconciliationRoutes(api *gin.RouterGroup) {
	g := api.Group("/quota/reconciliations", requirePanelOwner())
	g.GET("", listQuotaReconciliations)
	g.POST("/:id/resolve", resolveQuotaReconciliation)
}

func listQuotaReconciliations(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	limit := 50
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			jsonObj(c, nil, errors.New("invalid limit"))
			return
		}
		limit = n
	}
	query := db.Model(&model.CollectorReconciliation{})
	if state := c.Query("state"); state != "" {
		if state != "open" && state != "resolved" {
			jsonObj(c, nil, errors.New("invalid state"))
			return
		}
		query = query.Where("state = ?", state)
	}
	if raw := c.Query("before"); raw != "" {
		before, err := strconv.Atoi(raw)
		if err != nil || before <= 0 {
			jsonObj(c, nil, errors.New("invalid before cursor"))
			return
		}
		query = query.Where("id < ?", before)
	}
	var rows []model.CollectorReconciliation
	if err := query.Order("id DESC").Limit(limit + 1).Find(&rows).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	nextBefore := 0
	if len(rows) > 0 {
		nextBefore = rows[len(rows)-1].Id
	}
	jsonObj(c, gin.H{"rows": rows, "more": more, "nextBefore": nextBefore}, nil)
}

func resolveQuotaReconciliation(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		jsonObj(c, nil, errors.New("invalid reconciliation id"))
		return
	}
	var input struct {
		Decision string          `json:"decision"`
		Reason   string          `json:"reason"`
		Evidence json.RawMessage `json:"evidence"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		jsonObj(c, nil, errors.New("invalid request body"))
		return
	}
	input.Decision = strings.TrimSpace(input.Decision)
	input.Reason = strings.TrimSpace(input.Reason)
	if !allowedReconciliationDecisions[input.Decision] {
		jsonObj(c, nil, errors.New("invalid decision"))
		return
	}
	if input.Reason == "" || len(input.Reason) > 4000 {
		jsonObj(c, nil, errors.New("reason is required and must be at most 4000 bytes"))
		return
	}
	evidenceJSON := ""
	if len(input.Evidence) > 0 && string(input.Evidence) != "null" {
		if len(input.Evidence) > maxReconciliationEvidenceBytes || !json.Valid(input.Evidence) {
			jsonObj(c, nil, errors.New("invalid or oversized evidence"))
			return
		}
		evidenceJSON = string(input.Evidence)
	}
	user := session.GetLoginUser(c)
	if user == nil || !user.IsPanelOwner {
		jsonObj(c, nil, errors.New("panel owner session required"))
		return
	}
	now := time.Now().UnixMilli()
	err = db.Transaction(func(tx *gorm.DB) error {
		var reconciliation model.CollectorReconciliation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&reconciliation, id).Error; err != nil {
			return err
		}
		if reconciliation.State != "open" {
			return errors.New("reconciliation is not open")
		}
		decision := model.CollectorReconciliationDecision{
			ReconciliationID: reconciliation.Id,
			ActorID: user.Id,
			ActorUsername: user.Username,
			Decision: input.Decision,
			Reason: input.Reason,
			EvidenceJSON: evidenceJSON,
			CreatedAt: now,
		}
		if err := tx.Create(&decision).Error; err != nil {
			return err
		}
		result := tx.Model(&model.CollectorReconciliation{}).
			Where("id = ? AND state = ?", id, "open").
			Updates(map[string]any{"state": "resolved", "resolved_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("reconciliation state changed concurrently")
		}
		return nil
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		jsonMsg(c, "reconciliation not found", err)
		return
	}
	if err != nil {
		jsonMsg(c, "could not resolve reconciliation", err)
		return
	}
	jsonObj(c, gin.H{"id": id, "state": "resolved", "resolvedAt": now}, nil)
}

var _ = http.StatusOK
