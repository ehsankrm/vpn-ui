package service

import (
	"errors"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var ErrRadiusRetirementRequeueUnsupportedProtocol = errors.New("radius retirement: cannot requeue unsupported protocol")

// RadiusRetirementAdminIntentDTO exposes only non-sensitive operational fields.
// ClaimToken, ClaimedBy, VictimIP, VictimSessionKey, NASIdentity,
// ClientIdentity, and raw LastError are intentionally omitted.
type RadiusRetirementAdminIntentDTO struct {
	ID                     int    `json:"id"`
	IntentKey              string `json:"intentKey"`
	Protocol               string `json:"protocol"`
	ProtocolSupported      bool   `json:"protocolSupported"`
	GroupID                int    `json:"groupId"`
	State                  string `json:"state"`
	TunnelTerminationState string `json:"tunnelTerminationState"`
	TrafficFoldState       string `json:"trafficFoldState"`
	AccountingDetachState  string `json:"accountingDetachState"`
	QuarantineReason       string `json:"quarantineReason"`
	QuarantinedAt          int64  `json:"quarantinedAt"`
	Attempts               int    `json:"attempts"`
	FailureCount           int    `json:"failureCount"`
	LeaseReclaimCount      int    `json:"leaseReclaimCount"`
	RequeueCount           int    `json:"requeueCount"`
	RequeueFailureBaseline int    `json:"requeueFailureBaseline"`
	ErrorCode              string `json:"errorCode"`
	NextAttemptAt          int64  `json:"nextAttemptAt"`
	LeaseExpiresAt         int64  `json:"leaseExpiresAt"`
	CreatedAt              int64  `json:"createdAt"`
	UpdatedAt              int64  `json:"updatedAt"`
}

type RadiusRetirementAdminAuditDTO struct {
	ID                        int    `json:"id"`
	IntentID                  int    `json:"intentId"`
	IntentKey                 string `json:"intentKey"`
	Action                    string `json:"action"`
	ActorID                   int    `json:"actorId"`
	Actor                     string `json:"actor"`
	Reason                    string `json:"reason"`
	PreviousState             string `json:"previousState"`
	NewState                  string `json:"newState"`
	PreviousQuarantineReason  string `json:"previousQuarantineReason"`
	PreviousErrorCode         string `json:"previousErrorCode"`
	AttemptsSnapshot          int    `json:"attemptsSnapshot"`
	FailureCountSnapshot      int    `json:"failureCountSnapshot"`
	LeaseReclaimCountSnapshot int    `json:"leaseReclaimCountSnapshot"`
	CreatedAt                 int64  `json:"createdAt"`
}

// ClassifyRadiusRetirementErrorCode maps raw internal error text and quarantine
// reasons to a bounded, non-sensitive error category for operator UI/API.
func ClassifyRadiusRetirementErrorCode(lastError, quarantineReason string) string {
	switch strings.TrimSpace(quarantineReason) {
	case "unsupported_protocol":
		return "unsupported_protocol"
	case "invalid_input":
		return "invalid_input"
	case "max_cycle_failures":
		return "max_cycle_failures"
	}
	lower := strings.ToLower(strings.TrimSpace(lastError))
	if lower == "" {
		return "none"
	}
	switch {
	case strings.Contains(lower, "unsupported protocol"):
		return "unsupported_protocol"
	case strings.Contains(lower, "ambiguous tunnel session"):
		return "ambiguous_session"
	case strings.Contains(lower, "counter generation unavailable"):
		return "generation_unavailable"
	case strings.Contains(lower, "context canceled") || strings.Contains(lower, "deadline exceeded"):
		return "context_interrupted"
	case strings.Contains(lower, "database is locked") || strings.Contains(lower, "sqlite_busy") || strings.Contains(lower, "database table is locked"):
		return "db_busy"
	case strings.Contains(lower, "invalid input"):
		return "invalid_input"
	default:
		return "operational_error"
	}
}

func toRadiusRetirementAdminIntentDTO(row model.RadiusRetirementIntent) RadiusRetirementAdminIntentDTO {
	return RadiusRetirementAdminIntentDTO{
		ID:                     row.Id,
		IntentKey:              row.IntentKey,
		Protocol:               row.Protocol,
		ProtocolSupported:      IsSupportedRadiusRetirementProtocol(row.Protocol),
		GroupID:                row.GroupID,
		State:                  row.State,
		TunnelTerminationState: row.TunnelTerminationState,
		TrafficFoldState:       row.TrafficFoldState,
		AccountingDetachState:  row.AccountingDetachState,
		QuarantineReason:       row.QuarantineReason,
		QuarantinedAt:          row.QuarantinedAt,
		Attempts:               row.Attempts,
		FailureCount:           row.FailureCount,
		LeaseReclaimCount:      row.LeaseReclaimCount,
		RequeueCount:           row.RequeueCount,
		RequeueFailureBaseline: row.RequeueFailureBaseline,
		ErrorCode:              ClassifyRadiusRetirementErrorCode(row.LastError, row.QuarantineReason),
		NextAttemptAt:          row.NextAttemptAt,
		LeaseExpiresAt:         row.LeaseExpiresAt,
		CreatedAt:              row.CreatedAt,
		UpdatedAt:              row.UpdatedAt,
	}
}

func toRadiusRetirementAdminAuditDTO(row model.RadiusRetirementAuditLog) RadiusRetirementAdminAuditDTO {
	return RadiusRetirementAdminAuditDTO{
		ID:                        row.Id,
		IntentID:                  row.IntentID,
		IntentKey:                 row.IntentKey,
		Action:                    row.Action,
		ActorID:                   row.ActorID,
		Actor:                     row.Actor,
		Reason:                    row.Reason,
		PreviousState:             row.PreviousState,
		NewState:                  row.NewState,
		PreviousQuarantineReason:  row.PreviousQuarantineReason,
		PreviousErrorCode:         ClassifyRadiusRetirementErrorCode(row.PreviousLastError, row.PreviousQuarantineReason),
		AttemptsSnapshot:          row.AttemptsSnapshot,
		FailureCountSnapshot:      row.FailureCountSnapshot,
		LeaseReclaimCountSnapshot: row.LeaseReclaimCountSnapshot,
		CreatedAt:                 row.CreatedAt,
	}
}

func GetRadiusRetirementAdminSummary(gdb *gorm.DB, now time.Time) (database.RadiusRetirementAttentionSummary, error) {
	return database.GetRadiusRetirementAttentionSummary(
		gdb,
		now,
		database.DefaultRadiusRetirementFailureWarnThreshold,
		database.DefaultRadiusRetirementReclaimWarnThreshold,
	)
}

func ListRadiusRetirementAttentionAdmin(gdb *gorm.DB, filter string, beforeID, limit int, now time.Time) ([]RadiusRetirementAdminIntentDTO, bool, int, error) {
	rows, more, err := database.ListRadiusRetirementAttentionIntents(
		gdb,
		filter,
		beforeID,
		limit,
		now,
		database.DefaultRadiusRetirementFailureWarnThreshold,
	)
	if err != nil {
		return nil, false, 0, err
	}
	out := make([]RadiusRetirementAdminIntentDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, toRadiusRetirementAdminIntentDTO(row))
	}
	nextBefore := 0
	if len(out) > 0 {
		nextBefore = out[len(out)-1].ID
	}
	return out, more, nextBefore, nil
}

func ListRadiusRetirementAuditAdmin(gdb *gorm.DB, intentID, beforeID, limit int) ([]RadiusRetirementAdminAuditDTO, bool, int, error) {
	if gdb == nil || intentID <= 0 {
		return nil, false, 0, database.ErrRadiusAllocationInput
	}
	var exists int64
	if err := gdb.Model(&model.RadiusRetirementIntent{}).Where("id = ?", intentID).Count(&exists).Error; err != nil {
		return nil, false, 0, err
	}
	if exists == 0 {
		return nil, false, 0, database.ErrRadiusAllocationState
	}
	rows, more, err := database.ListRadiusRetirementAuditLogsPage(gdb, intentID, beforeID, limit)
	if err != nil {
		return nil, false, 0, err
	}
	out := make([]RadiusRetirementAdminAuditDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, toRadiusRetirementAdminAuditDTO(row))
	}
	nextBefore := 0
	if len(out) > 0 {
		nextBefore = out[len(out)-1].ID
	}
	return out, more, nextBefore, nil
}

// RequeueQuarantinedRadiusRetirementAdmin is the single service operation for
// operator-initiated requeue. It enforces protocol support against the shared
// source of truth before delegating to the atomic fenced DB transition.
func RequeueQuarantinedRadiusRetirementAdmin(gdb *gorm.DB, intentID, actorID int, actorUsername, reason string, now time.Time) error {
	actorUsername = strings.TrimSpace(actorUsername)
	reason = strings.TrimSpace(reason)
	if gdb == nil || intentID <= 0 || actorID <= 0 || actorUsername == "" || reason == "" || len(reason) > 1024 {
		return database.ErrRadiusAllocationInput
	}
	var intent model.RadiusRetirementIntent
	if err := gdb.First(&intent, intentID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return database.ErrRadiusAllocationState
		}
		return err
	}
	if intent.State != "quarantined" {
		return database.ErrRadiusAllocationState
	}
	if intent.QuarantineReason == "unsupported_protocol" || !IsSupportedRadiusRetirementProtocol(intent.Protocol) {
		return ErrRadiusRetirementRequeueUnsupportedProtocol
	}
	return database.RequeueQuarantinedRadiusRetirementWithActor(gdb, intentID, actorID, actorUsername, reason, now)
}
