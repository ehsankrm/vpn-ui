package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

// SQLite transactions start deferred. Concurrent RADIUS allocations can all read
// the same snapshot and then fail while upgrading to writers (SQLITE_BUSY), even
// with busy_timeout configured. Serialize saga state transitions in this process;
// the database unique indexes and compare-and-swap checks remain the cross-process
// correctness boundary.
var radiusAllocationTransitionMu sync.Mutex

var (
	ErrRadiusAllocationInput    = errors.New("radius allocation: invalid input")
	ErrRadiusAllocationConflict = errors.New("radius allocation: owner or reservation conflict")
	ErrRadiusAllocationState    = errors.New("radius allocation: invalid state transition")
)

const (
	radiusAllocationPrepared    = "prepared"
	radiusAllocationCommitted   = "committed"
	radiusAllocationAborted     = "aborted"
	radiusRetirementPending     = "pending"
	radiusRetirementPrepared    = "prepared"
	radiusRetirementProcessing  = "processing"
	radiusRetirementCompleted   = "completed"
	radiusRetirementQuarantined = "quarantined"
)

type RadiusAllocationPrepareInput struct {
	ReservationToken  string
	NewSessionKey     string
	Protocol          string
	GroupID           int
	NASIdentity       string
	ClientIdentity    string
	MatchIP           string
	PriorSessionKey   string
	PriorOwnerVersion uint64
	Now               time.Time
}

func normalizeRadiusAllocationPrepare(in RadiusAllocationPrepareInput) (RadiusAllocationPrepareInput, error) {
	in.ReservationToken = strings.TrimSpace(in.ReservationToken)
	in.NewSessionKey = strings.TrimSpace(in.NewSessionKey)
	in.Protocol = strings.ToLower(strings.TrimSpace(in.Protocol))
	in.NASIdentity = strings.TrimSpace(in.NASIdentity)
	in.ClientIdentity = strings.TrimSpace(in.ClientIdentity)
	in.PriorSessionKey = strings.TrimSpace(in.PriorSessionKey)
	ip, err := canonicalNftQuotaIPv4(in.MatchIP)
	if err != nil {
		return in, err
	}
	in.MatchIP = ip
	if !safeNftQuotaToken(in.ReservationToken) || in.NewSessionKey == "" || !safeNftQuotaToken(in.Protocol) || in.GroupID <= 0 ||
		in.NASIdentity == "" || in.ClientIdentity == "" || ((in.PriorSessionKey == "") != (in.PriorOwnerVersion == 0)) || in.PriorSessionKey == in.NewSessionKey {
		return in, ErrRadiusAllocationInput
	}
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	return in, nil
}
func radiusAllocationInputMatches(row model.RadiusAllocationTransaction, in RadiusAllocationPrepareInput) bool {
	return row.ReservationToken == in.ReservationToken && row.NewSessionKey == in.NewSessionKey && row.IP == in.MatchIP && row.Protocol == in.Protocol && row.GroupID == in.GroupID && row.NASIdentity == in.NASIdentity && row.ClientIdentity == in.ClientIdentity && row.PriorSessionKey == in.PriorSessionKey && row.PriorOwnerVersion == in.PriorOwnerVersion
}

// PrepareRadiusAllocation atomically persists the new authenticated lifetime,
// transaction and dormant retirement intent. It performs no external side effects.
func PrepareRadiusAllocation(gdb *gorm.DB, input RadiusAllocationPrepareInput) (model.RadiusAllocationTransaction, bool, error) {
	var result model.RadiusAllocationTransaction
	if gdb == nil {
		return result, false, ErrRadiusAllocationInput
	}
	in, err := normalizeRadiusAllocationPrepare(input)
	if err != nil {
		return result, false, err
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()
	created := false
	err = gdb.Transaction(func(tx *gorm.DB) error {
		lookup := tx.Where("reservation_token = ?", in.ReservationToken).First(&result).Error
		if lookup == nil {
			if !radiusAllocationInputMatches(result, in) {
				return ErrRadiusAllocationConflict
			}
			return nil
		}
		if !errors.Is(lookup, gorm.ErrRecordNotFound) {
			return lookup
		}
		var owner model.RadiusAllocationOwner
		ownerErr := tx.Where("ip = ?", in.MatchIP).First(&owner).Error
		if ownerErr != nil && !errors.Is(ownerErr, gorm.ErrRecordNotFound) {
			return ownerErr
		}
		if errors.Is(ownerErr, gorm.ErrRecordNotFound) {
			if in.PriorSessionKey != "" {
				return ErrRadiusAllocationConflict
			}
		} else if owner.SessionKey != in.PriorSessionKey || owner.Version != in.PriorOwnerVersion {
			return ErrRadiusAllocationConflict
		}
		if in.PriorSessionKey != "" {
			var victim model.NftQuotaAuthSession
			if err := tx.Where("session_key = ? AND state = ?", in.PriorSessionKey, "active").First(&victim).Error; err != nil {
				return ErrRadiusAllocationConflict
			}
			if victim.Protocol != owner.Protocol || victim.GroupID != owner.GroupID || victim.NASIdentity != owner.NASIdentity ||
				victim.ClientIdentity != owner.ClientIdentity || victim.MatchIP != owner.IP {
				return ErrRadiusAllocationConflict
			}
		}
		var pending int64
		if err := tx.Model(&model.RadiusAllocationTransaction{}).Where("ip = ? AND state = ?", in.MatchIP, radiusAllocationPrepared).Count(&pending).Error; err != nil {
			return err
		}
		if pending != 0 {
			return ErrRadiusAllocationConflict
		}
		var old model.NftQuotaAuthSession
		e := tx.Where("session_key = ?", in.NewSessionKey).First(&old).Error
		if e == nil {
			return ErrRadiusAllocationConflict
		}
		if !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		auth := model.NftQuotaAuthSession{SessionKey: in.NewSessionKey, Protocol: in.Protocol, GroupID: in.GroupID, NASIdentity: in.NASIdentity, ClientIdentity: in.ClientIdentity, MatchIP: in.MatchIP, State: "prepared", CreatedAt: in.Now.Unix(), UpdatedAt: in.Now.Unix()}
		if err := tx.Create(&auth).Error; err != nil {
			return err
		}
		result = model.RadiusAllocationTransaction{ReservationToken: in.ReservationToken, NewSessionKey: in.NewSessionKey, IP: in.MatchIP, Protocol: in.Protocol, GroupID: in.GroupID, NASIdentity: in.NASIdentity, ClientIdentity: in.ClientIdentity, PriorSessionKey: in.PriorSessionKey, PriorOwnerVersion: in.PriorOwnerVersion, State: radiusAllocationPrepared, CreatedAt: in.Now.Unix(), UpdatedAt: in.Now.Unix()}
		if err := tx.Create(&result).Error; err != nil {
			return err
		}
		if in.PriorSessionKey != "" {
			intent := model.RadiusRetirementIntent{IntentKey: in.ReservationToken + "-retire", VictimSessionKey: in.PriorSessionKey, VictimOwnerVersion: in.PriorOwnerVersion, VictimIP: in.MatchIP, Protocol: owner.Protocol, GroupID: owner.GroupID, NASIdentity: owner.NASIdentity, ClientIdentity: owner.ClientIdentity, TrafficFoldState: "pending", AccountingDetachState: "pending", TunnelTerminationState: "pending", State: radiusRetirementPrepared, CreatedAt: in.Now.Unix(), UpdatedAt: in.Now.Unix()}
			if err := tx.Create(&intent).Error; err != nil {
				return err
			}
		}
		created = true
		return nil
	})
	if err != nil {
		return model.RadiusAllocationTransaction{}, false, err
	}
	return result, created, nil
}

// MarkRadiusAllocationStep records an externally completed pre-commit effect.
// The caller must only mark a step after its idempotent external operation succeeds.
// For a reused IP, the old tunnel must be terminated and its final traffic folded
// before the atomic nft rule replacement may be acknowledged.
func MarkRadiusAllocationStep(gdb *gorm.DB, token, step string, now time.Time) error {
	token = strings.TrimSpace(token)
	if gdb == nil || !safeNftQuotaToken(token) {
		return ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	fields := map[string]string{
		"tunnel_termination":   "prior_tunnel_termination_state",
		"traffic_fold":         "prior_traffic_fold_state",
		"kernel_rules_replace": "kernel_rules_state",
	}
	field, ok := fields[step]
	if !ok {
		return ErrRadiusAllocationInput
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()
	return gdb.Transaction(func(tx *gorm.DB) error {
		var row model.RadiusAllocationTransaction
		if err := tx.Where("reservation_token = ?", token).First(&row).Error; err != nil {
			return err
		}
		if row.State != radiusAllocationPrepared {
			return ErrRadiusAllocationState
		}
		query := tx.Model(&model.RadiusAllocationTransaction{}).Where("id = ? AND state = ?", row.Id, radiusAllocationPrepared)
		switch step {
		case "tunnel_termination":
			if row.PriorSessionKey == "" {
				return ErrRadiusAllocationState
			}
			query = query.Where("prior_tunnel_termination_state <> ?", "completed")
		case "traffic_fold":
			if row.PriorSessionKey == "" || row.PriorTunnelTerminationState != "completed" {
				return ErrRadiusAllocationState
			}
			query = query.Where("prior_traffic_fold_state <> ?", "completed")
		case "kernel_rules_replace":
			if row.PriorSessionKey != "" && (row.PriorTunnelTerminationState != "completed" || row.PriorTrafficFoldState != "completed") {
				return ErrRadiusAllocationState
			}
			query = query.Where("kernel_rules_state <> ?", "completed")
		}
		updated := query.Update(field, "completed")
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected == 0 {
			var current model.RadiusAllocationTransaction
			if err := tx.First(&current, row.Id).Error; err != nil {
				return err
			}
			already := current.State == radiusAllocationPrepared
			switch step {
			case "tunnel_termination":
				already = already && current.PriorTunnelTerminationState == "completed"
			case "traffic_fold":
				already = already && current.PriorTrafficFoldState == "completed"
			case "kernel_rules_replace":
				already = already && current.KernelRulesState == "completed"
			}
			if !already {
				return ErrRadiusAllocationState
			}
		}
		// Persist pre-commit effects into the outbox so its worker does not
		// repeat termination or traffic folding with a different idempotency key.
		intentField := map[string]string{"tunnel_termination": "tunnel_termination_state", "traffic_fold": "traffic_fold_state"}[step]
		if intentField != "" && row.PriorSessionKey != "" {
			intent := tx.Model(&model.RadiusRetirementIntent{}).Where("intent_key = ? AND victim_session_key = ? AND state = ?", token+"-retire", row.PriorSessionKey, radiusRetirementPrepared).Update(intentField, "completed")
			if intent.Error != nil {
				return intent.Error
			}
			if intent.RowsAffected == 0 {
				var existing model.RadiusRetirementIntent
				if err := tx.Where("intent_key = ? AND victim_session_key = ?", token+"-retire", row.PriorSessionKey).First(&existing).Error; err != nil {
					return err
				}
				got := existing.TunnelTerminationState
				if step == "traffic_fold" {
					got = existing.TrafficFoldState
				}
				if existing.State != radiusRetirementPrepared || got != "completed" {
					return ErrRadiusAllocationState
				}
			}
		}
		return nil
	})
}

// CommitRadiusAllocation compare-and-swaps the durable IP owner only after the
// caller has terminated/folded the prior session (when reusing an IP) and
// acknowledged the atomic nft rule replacement. Repeated commits are idempotent.
func CommitRadiusAllocation(gdb *gorm.DB, token string, now time.Time) (model.RadiusAllocationTransaction, error) {
	var result model.RadiusAllocationTransaction
	token = strings.TrimSpace(token)
	if gdb == nil || !safeNftQuotaToken(token) {
		return result, ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()
	err := gdb.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("reservation_token = ?", token).First(&result).Error; err != nil {
			return err
		}
		if result.State == radiusAllocationCommitted {
			return nil
		}
		if result.State != radiusAllocationPrepared {
			return ErrRadiusAllocationState
		}
		if result.KernelRulesState != "completed" {
			return ErrRadiusAllocationState
		}
		if result.PriorSessionKey != "" && (result.PriorTunnelTerminationState != "completed" || result.PriorTrafficFoldState != "completed") {
			return ErrRadiusAllocationState
		}
		var owner model.RadiusAllocationOwner
		ownerErr := tx.Where("ip = ?", result.IP).First(&owner).Error
		if ownerErr != nil && !errors.Is(ownerErr, gorm.ErrRecordNotFound) {
			return ownerErr
		}
		if result.PriorSessionKey == "" {
			if ownerErr == nil {
				return ErrRadiusAllocationConflict
			}
			owner = model.RadiusAllocationOwner{IP: result.IP, SessionKey: result.NewSessionKey, Protocol: result.Protocol, GroupID: result.GroupID, NASIdentity: result.NASIdentity, ClientIdentity: result.ClientIdentity, Version: 1, UpdatedAt: now.Unix()}
			if err := tx.Create(&owner).Error; err != nil {
				return err
			}
			result.NewOwnerVersion = 1
		} else {
			if ownerErr != nil || owner.SessionKey != result.PriorSessionKey || owner.Version != result.PriorOwnerVersion {
				return ErrRadiusAllocationConflict
			}
			result.NewOwnerVersion = owner.Version + 1
			updates := map[string]any{"session_key": result.NewSessionKey, "protocol": result.Protocol, "group_id": result.GroupID, "nas_identity": result.NASIdentity, "client_identity": result.ClientIdentity, "version": result.NewOwnerVersion, "updated_at": now.Unix()}
			updated := tx.Model(&model.RadiusAllocationOwner{}).Where("id = ? AND session_key = ? AND version = ?", owner.Id, result.PriorSessionKey, result.PriorOwnerVersion).Updates(updates)
			if updated.Error != nil {
				return updated.Error
			}
			if updated.RowsAffected != 1 {
				return ErrRadiusAllocationConflict
			}
		}
		if result.PriorSessionKey != "" {
			retired := tx.Model(&model.NftQuotaAuthSession{}).Where("session_key = ? AND state = ?", ""+result.PriorSessionKey, "active").Update("state", "retiring")
			if retired.Error != nil {
				return retired.Error
			}
			if retired.RowsAffected != 1 {
				return ErrRadiusAllocationConflict
			}
			intent := tx.Model(&model.RadiusRetirementIntent{}).Where("intent_key = ? AND victim_session_key = ? AND victim_owner_version = ? AND state = ?", token+"-retire", result.PriorSessionKey, result.PriorOwnerVersion, radiusRetirementPrepared).Updates(map[string]any{"state": radiusRetirementPending, "updated_at": now.Unix()})
			if intent.Error != nil {
				return intent.Error
			}
			if intent.RowsAffected != 1 {
				return ErrRadiusAllocationConflict
			}
		}
		activated := tx.Model(&model.NftQuotaAuthSession{}).Where("session_key = ? AND state = ?", result.NewSessionKey, "prepared").Updates(map[string]any{"state": "active", "updated_at": now.Unix()})
		if activated.Error != nil {
			return activated.Error
		}
		if activated.RowsAffected != 1 {
			return ErrRadiusAllocationConflict
		}
		result.State = radiusAllocationCommitted
		result.UpdatedAt = now.Unix()
		return tx.Save(&result).Error
	})
	if err != nil {
		return model.RadiusAllocationTransaction{}, err
	}
	return result, nil
}

func AbortRadiusAllocation(gdb *gorm.DB, token string, now time.Time) error {
	token = strings.TrimSpace(token)
	if gdb == nil || !safeNftQuotaToken(token) {
		return ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()
	return gdb.Transaction(func(tx *gorm.DB) error {
		var row model.RadiusAllocationTransaction
		if err := tx.Where("reservation_token = ?", token).First(&row).Error; err != nil {
			return err
		}
		if row.State == radiusAllocationAborted {
			return nil
		}
		if row.State != radiusAllocationPrepared {
			return ErrRadiusAllocationState
		}
		if err := tx.Model(&model.NftQuotaAuthSession{}).Where("session_key = ? AND state = ?", row.NewSessionKey, "prepared").Updates(map[string]any{"state": "aborted", "ended_at": now.Unix(), "updated_at": now.Unix()}).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.RadiusRetirementIntent{}).Where("intent_key = ? AND state = ?", token+"-retire", radiusRetirementPrepared).Update("state", "cancelled").Error; err != nil {
			return err
		}
		row.State = radiusAllocationAborted
		row.UpdatedAt = now.Unix()
		return tx.Save(&row).Error
	})
}

// ListPreparedRadiusAllocations exposes durable pre-commit reservations after a
// process restart. Recovery code must inspect these rows and explicitly commit or
// abort them; this read-only function performs no external side effects.
func ListPreparedRadiusAllocations(gdb *gorm.DB, limit int) ([]model.RadiusAllocationTransaction, error) {
	if gdb == nil {
		return nil, ErrRadiusAllocationInput
	}
	if limit <= 0 {
		limit = 100
	}
	var rows []model.RadiusAllocationTransaction
	err := gdb.Where("state = ?", radiusAllocationPrepared).Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

func ListPendingRadiusRetirements(gdb *gorm.DB, limit int) ([]model.RadiusRetirementIntent, error) {
	if gdb == nil {
		return nil, ErrRadiusAllocationInput
	}
	if limit <= 0 {
		limit = 100
	}
	var rows []model.RadiusRetirementIntent
	err := gdb.Where("state = ?", radiusRetirementPending).Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// ClaimNextRadiusRetirement atomically leases the oldest due intent. ClaimToken must
// be a fresh, unpredictable fencing token generated by the caller.
func radiusRetirementUnixCeil(value time.Time) int64 {
	seconds := value.Unix()
	if value.Nanosecond() != 0 {
		seconds++
	}
	return seconds
}

func ClaimNextRadiusRetirement(gdb *gorm.DB, workerID, claimToken string, now time.Time, lease time.Duration) (model.RadiusRetirementIntent, bool, error) {
	var result model.RadiusRetirementIntent
	workerID = strings.TrimSpace(workerID)
	claimToken = strings.TrimSpace(claimToken)
	if gdb == nil || !safeNftQuotaToken(workerID) || !safeNftQuotaToken(claimToken) || lease <= 0 {
		return result, false, ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	if lease < time.Second {
		return result, false, ErrRadiusAllocationInput
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()
	err := gdb.Transaction(func(tx *gorm.DB) error {
		e := tx.Where("claim_token = ? AND claimed_by = ? AND state = ? AND lease_expires_at > ?", claimToken, workerID, radiusRetirementProcessing, now.Unix()).First(&result).Error
		if e == nil {
			return nil
		}
		if !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		var candidate model.RadiusRetirementIntent
		e = tx.Where("(state = ? AND next_attempt_at <= ?) OR (state = ? AND lease_expires_at <= ?)", radiusRetirementPending, now.Unix(), radiusRetirementProcessing, now.Unix()).Order("id ASC").First(&candidate).Error
		if errors.Is(e, gorm.ErrRecordNotFound) {
			return gorm.ErrRecordNotFound
		}
		if e != nil {
			return e
		}
		claimUpdates := map[string]any{
			"state":            radiusRetirementProcessing,
			"claim_token":      claimToken,
			"claimed_by":       workerID,
			"lease_expires_at": radiusRetirementUnixCeil(now.Add(lease)),
			"attempts":         gorm.Expr("attempts + 1"),
			"updated_at":       now.Unix(),
		}
		if candidate.State == radiusRetirementProcessing {
			claimUpdates["lease_reclaim_count"] = gorm.Expr("lease_reclaim_count + 1")
		}
		updated := tx.Model(&model.RadiusRetirementIntent{}).
			Where("id = ? AND ((state = ? AND next_attempt_at <= ?) OR (state = ? AND lease_expires_at <= ?))", candidate.Id, radiusRetirementPending, now.Unix(), radiusRetirementProcessing, now.Unix()).
			Updates(claimUpdates)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return tx.First(&result, candidate.Id).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return model.RadiusRetirementIntent{}, false, nil
	}
	if err != nil {
		return model.RadiusRetirementIntent{}, false, err
	}
	return result, true, nil
}

// RenewRadiusRetirementLease extends a live claim; expired or superseded workers cannot renew.
func RenewRadiusRetirementLease(gdb *gorm.DB, intentID int, workerID, claimToken string, now time.Time, lease time.Duration) error {
	if gdb == nil || intentID <= 0 || !safeNftQuotaToken(workerID) || !safeNftQuotaToken(claimToken) || lease < time.Second {
		return ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	updated := gdb.Model(&model.RadiusRetirementIntent{}).Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?", intentID, radiusRetirementProcessing, workerID, claimToken, now.Unix()).
		Updates(map[string]any{"lease_expires_at": radiusRetirementUnixCeil(now.Add(lease)), "updated_at": now.Unix()})
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return ErrRadiusAllocationState
	}
	return nil
}

// MarkRadiusRetirementStep records completion after the caller performs the external
// operation. It does not execute that operation; the eventual handler must make the
// operation itself idempotent across a crash between the effect and this DB update.
func MarkRadiusRetirementStep(gdb *gorm.DB, intentID int, workerID, claimToken, step string, now time.Time) error {
	fields := map[string]string{
		"traffic_fold":       "traffic_fold_state",
		"accounting_detach":  "accounting_detach_state",
		"tunnel_termination": "tunnel_termination_state",
	}
	field, ok := fields[step]
	if gdb == nil || intentID <= 0 || !ok || !safeNftQuotaToken(workerID) || !safeNftQuotaToken(claimToken) {
		return ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()

	return gdb.Transaction(func(tx *gorm.DB) error {
		var intent model.RadiusRetirementIntent
		if err := tx.First(&intent, intentID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrRadiusAllocationState
			}
			return err
		}

		// A completed retirement is immutable. Replaying a step that is already
		// complete is a harmless no-op even though completion cleared its lease
		// and claim token; no state or accounting data is changed.
		if intent.State == radiusRetirementCompleted {
			if intentValue, exists := map[string]string{
				"traffic_fold":       intent.TrafficFoldState,
				"accounting_detach":  intent.AccountingDetachState,
				"tunnel_termination": intent.TunnelTerminationState,
			}[step]; exists && intentValue == "completed" {
				return nil
			}
			return ErrRadiusAllocationState
		}
		if intent.State != radiusRetirementProcessing ||
			intent.ClaimedBy != workerID || intent.ClaimToken != claimToken ||
			intent.LeaseExpiresAt <= now.Unix() {
			return ErrRadiusAllocationState
		}

		// Legacy intents without an NFT generation retain their existing behavior.
		// Quota-aware intents must prove that the exact final sample is durably
		// attached to this retirement before either folding or detaching accounting.
		requireFinalSample := intent.CounterGeneration != ""
		if requireFinalSample && (step == "traffic_fold" || step == "accounting_detach") && (intent.CounterSampleID == "" || intent.TunnelTerminatedAt <= 0) {
			return ErrRadiusAllocationState
		}
		if requireFinalSample && (step == "traffic_fold" || step == "accounting_detach") {
			var sample model.RadiusAllocationFoldSample
			err := tx.Where("intent_id = ? AND sample_id = ? AND counter_generation = ? AND victim_session_key = ? AND victim_owner_version = ? AND sampled_at >= ?",
				intent.Id, intent.CounterSampleID, intent.CounterGeneration, intent.VictimSessionKey, intent.VictimOwnerVersion, intent.TunnelTerminatedAt).
				First(&sample).Error
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrRadiusAllocationState
				}
				return err
			}
		}

		switch step {
		case "tunnel_termination":
			if intent.TunnelTerminationState == "completed" {
				return nil
			}
		case "traffic_fold":
			if intent.TunnelTerminationState != "completed" {
				return ErrRadiusAllocationState
			}
			if intent.TrafficFoldState == "completed" {
				return nil
			}
		case "accounting_detach":
			if intent.TrafficFoldState != "completed" {
				return ErrRadiusAllocationState
			}
			if intent.AccountingDetachState == "completed" {
				return nil
			}
		}

		updates := map[string]any{field: "completed", "updated_at": now.Unix()}
		if step == "tunnel_termination" {
			updates["tunnel_terminated_at"] = now.Unix()
		}
		result := tx.Model(&model.RadiusRetirementIntent{}).
			Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?",
				intentID, radiusRetirementProcessing, workerID, claimToken, now.Unix()).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrRadiusAllocationState
		}
		return nil
	})
}

// CompleteRadiusRetirement requires all persisted substeps and the current live fencing token.
func CompleteRadiusRetirement(gdb *gorm.DB, intentID int, workerID, claimToken string, now time.Time) error {
	if gdb == nil || intentID <= 0 || !safeNftQuotaToken(workerID) || !safeNftQuotaToken(claimToken) {
		return ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()

	return gdb.Transaction(func(tx *gorm.DB) error {
		var intent model.RadiusRetirementIntent
		if err := tx.Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?",
			intentID, radiusRetirementProcessing, workerID, claimToken, now.Unix()).First(&intent).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrRadiusAllocationState
			}
			return err
		}
		if intent.TrafficFoldState != "completed" || intent.AccountingDetachState != "completed" ||
			intent.TunnelTerminationState != "completed" {
			return ErrRadiusAllocationState
		}
		if intent.CounterGeneration != "" {
			if intent.CounterSampleID == "" || intent.TunnelTerminatedAt <= 0 {
				return ErrRadiusAllocationState
			}
			var sample model.RadiusAllocationFoldSample
			err := tx.Where("intent_id = ? AND sample_id = ? AND counter_generation = ? AND victim_session_key = ? AND victim_owner_version = ? AND sampled_at >= ?",
				intent.Id, intent.CounterSampleID, intent.CounterGeneration, intent.VictimSessionKey,
				intent.VictimOwnerVersion, intent.TunnelTerminatedAt).First(&sample).Error
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrRadiusAllocationState
				}
				return err
			}
		}
		updated := tx.Model(&model.RadiusRetirementIntent{}).
			Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?",
				intentID, radiusRetirementProcessing, workerID, claimToken, now.Unix()).
			Updates(map[string]any{"state": radiusRetirementCompleted, "completed_at": now.Unix(),
				"updated_at": now.Unix(), "claim_token": "", "claimed_by": "", "lease_expires_at": 0})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrRadiusAllocationState
		}
		return nil
	})
}

// RetryRadiusRetirement releases the claim and persists a backoff deadline.
func RetryRadiusRetirement(gdb *gorm.DB, intentID int, workerID, claimToken, lastError string, now, nextAttempt time.Time) error {
	if gdb == nil || intentID <= 0 || !safeNftQuotaToken(workerID) || !safeNftQuotaToken(claimToken) || nextAttempt.IsZero() {
		return ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	lastError = strings.TrimSpace(lastError)
	if len(lastError) > 2048 {
		lastError = lastError[:2048]
	}
	if !nextAttempt.After(now) {
		return ErrRadiusAllocationInput
	}
	updated := gdb.Model(&model.RadiusRetirementIntent{}).
		Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?",
			intentID, radiusRetirementProcessing, workerID, claimToken, now.Unix()).
		Updates(map[string]any{
			"state":            radiusRetirementPending,
			"last_error":       lastError,
			"failure_count":    gorm.Expr("failure_count + 1"),
			"next_attempt_at":  radiusRetirementUnixCeil(nextAttempt),
			"claim_token":      "",
			"claimed_by":       "",
			"lease_expires_at": 0,
			"updated_at":       now.Unix(),
		})
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return ErrRadiusAllocationState
	}
	return nil
}

// ReleaseRadiusRetirementForRetry returns a processing intent back to pending
// after a context cancellation, timeout, or infrastructure interruption without
// incrementing failure_count (since the external operation did not fail).
func ReleaseRadiusRetirementForRetry(gdb *gorm.DB, intentID int, workerID, claimToken, lastError string, now, nextAttempt time.Time) error {
	if gdb == nil || intentID <= 0 || !safeNftQuotaToken(workerID) || !safeNftQuotaToken(claimToken) || nextAttempt.IsZero() {
		return ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	lastError = strings.TrimSpace(lastError)
	if len(lastError) > 2048 {
		lastError = lastError[:2048]
	}
	if !nextAttempt.After(now) {
		return ErrRadiusAllocationInput
	}
	updated := gdb.Model(&model.RadiusRetirementIntent{}).
		Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?",
			intentID, radiusRetirementProcessing, workerID, claimToken, now.Unix()).
		Updates(map[string]any{
			"state":            radiusRetirementPending,
			"last_error":       lastError,
			"next_attempt_at":  radiusRetirementUnixCeil(nextAttempt),
			"claim_token":      "",
			"claimed_by":       "",
			"lease_expires_at": 0,
			"updated_at":       now.Unix(),
		})
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return ErrRadiusAllocationState
	}
	return nil
}

// QuarantineRadiusRetirement moves a live-claimed processing intent into
// quarantined state under strict fencing so unrecoverable or exhausted intents
// stop spinning without losing history or accounting state.
func QuarantineRadiusRetirement(gdb *gorm.DB, intentID int, workerID, claimToken, reason, lastError string, now time.Time) error {
	reason = strings.TrimSpace(reason)
	if gdb == nil || intentID <= 0 || !safeNftQuotaToken(workerID) || !safeNftQuotaToken(claimToken) || reason == "" {
		return ErrRadiusAllocationInput
	}
	if len(reason) > 256 {
		reason = reason[:256]
	}
	if now.IsZero() {
		now = time.Now()
	}
	lastError = strings.TrimSpace(lastError)
	if len(lastError) > 2048 {
		lastError = lastError[:2048]
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()

	updated := gdb.Model(&model.RadiusRetirementIntent{}).
		Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?",
			intentID, radiusRetirementProcessing, workerID, claimToken, now.Unix()).
		Updates(map[string]any{
			"state":             radiusRetirementQuarantined,
			"quarantined_at":    now.Unix(),
			"quarantine_reason": reason,
			"last_error":        lastError,
			"failure_count":     gorm.Expr("failure_count + 1"),
			"claim_token":       "",
			"claimed_by":        "",
			"lease_expires_at":  0,
			"updated_at":        now.Unix(),
		})
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return ErrRadiusAllocationState
	}
	return nil
}

const (
	DefaultRadiusRetirementFailureWarnThreshold = 5
	DefaultRadiusRetirementReclaimWarnThreshold = 3
)

// RequeueQuarantinedRadiusRetirement atomically transitions a quarantined intent
// back to pending with a fresh retry-cycle baseline while preserving Attempts,
// FailureCount, LeaseReclaimCount, LastError, completed step states, and appending
// an immutable audit row in radius_retirement_audit_logs.
func RequeueQuarantinedRadiusRetirement(gdb *gorm.DB, intentID int, actor, reason string, now time.Time) error {
	return requeueQuarantinedRadiusRetirement(gdb, intentID, 0, actor, reason, now)
}

// RequeueQuarantinedRadiusRetirementWithActor is the authenticated operator
// requeue path recording both the immutable ActorID and Actor username.
func RequeueQuarantinedRadiusRetirementWithActor(gdb *gorm.DB, intentID, actorID int, actor, reason string, now time.Time) error {
	if actorID <= 0 {
		return ErrRadiusAllocationInput
	}
	return requeueQuarantinedRadiusRetirement(gdb, intentID, actorID, actor, reason, now)
}

func requeueQuarantinedRadiusRetirement(gdb *gorm.DB, intentID, actorID int, actor, reason string, now time.Time) error {
	actor = strings.TrimSpace(actor)
	reason = strings.TrimSpace(reason)
	if gdb == nil || intentID <= 0 || actor == "" || reason == "" {
		return ErrRadiusAllocationInput
	}
	if len(actor) > 256 {
		actor = actor[:256]
	}
	if len(reason) > 1024 {
		reason = reason[:1024]
	}
	if now.IsZero() {
		now = time.Now()
	}
	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()

	return gdb.Transaction(func(tx *gorm.DB) error {
		var intent model.RadiusRetirementIntent
		if err := tx.First(&intent, intentID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrRadiusAllocationState
			}
			return err
		}
		if intent.State != radiusRetirementQuarantined {
			return ErrRadiusAllocationState
		}

		updated := tx.Model(&model.RadiusRetirementIntent{}).
			Where("id = ? AND state = ?", intentID, radiusRetirementQuarantined).
			Updates(map[string]any{
				"state":                    radiusRetirementPending,
				"next_attempt_at":          now.Unix(),
				"requeue_count":            gorm.Expr("requeue_count + 1"),
				"requeue_failure_baseline": intent.FailureCount,
				"quarantined_at":           0,
				"quarantine_reason":        "",
				"claim_token":              "",
				"claimed_by":               "",
				"lease_expires_at":         0,
				"updated_at":               now.Unix(),
			})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrRadiusAllocationState
		}

		audit := model.RadiusRetirementAuditLog{
			IntentID:                  intent.Id,
			IntentKey:                 intent.IntentKey,
			Action:                    "requeue",
			ActorID:                   actorID,
			Actor:                     actor,
			Reason:                    reason,
			PreviousState:             intent.State,
			NewState:                  radiusRetirementPending,
			PreviousQuarantineReason:  intent.QuarantineReason,
			PreviousLastError:         intent.LastError,
			AttemptsSnapshot:          intent.Attempts,
			FailureCountSnapshot:      intent.FailureCount,
			LeaseReclaimCountSnapshot: intent.LeaseReclaimCount,
			CreatedAt:                 now.Unix(),
		}
		if err := tx.Create(&audit).Error; err != nil {
			return err
		}
		return nil
	})
}

type RadiusRetirementQuarantineReasonCount struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// RadiusRetirementAttentionSummary reports queue counts and stuck/crash-looping
// signals without mutating any retirement state.
type RadiusRetirementAttentionSummary struct {
	PendingCount                     int64                                   `json:"pendingCount"`
	ProcessingCount                  int64                                   `json:"processingCount"`
	QuarantinedCount                 int64                                   `json:"quarantinedCount"`
	CompletedCount                   int64                                   `json:"completedCount"`
	HighFailurePendingCount          int64                                   `json:"highFailurePendingCount"`
	RepeatedCrashCount               int64                                   `json:"repeatedCrashCount"`
	ExpiredLeaseCount                int64                                   `json:"expiredLeaseCount"`
	AttentionCount                   int64                                   `json:"attentionCount"`
	QuarantineReasons                []RadiusRetirementQuarantineReasonCount `json:"quarantineReasons"`
	HistoricalTotalFailureCount      int64                                   `json:"historicalTotalFailureCount"`
	HistoricalTotalLeaseReclaimCount int64                                   `json:"historicalTotalLeaseReclaimCount"`
	ActiveFailureCount               int64                                   `json:"activeFailureCount"`
	ActiveLeaseReclaimCount          int64                                   `json:"activeLeaseReclaimCount"`
}

func GetRadiusRetirementAttentionSummary(gdb *gorm.DB, now time.Time, failureWarnThreshold, reclaimWarnThreshold int) (RadiusRetirementAttentionSummary, error) {
	var out RadiusRetirementAttentionSummary
	if gdb == nil {
		return out, ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	if failureWarnThreshold <= 0 {
		failureWarnThreshold = DefaultRadiusRetirementFailureWarnThreshold
	}
	if reclaimWarnThreshold <= 0 {
		reclaimWarnThreshold = DefaultRadiusRetirementReclaimWarnThreshold
	}
	if err := gdb.Model(&model.RadiusRetirementIntent{}).Where("state = ?", radiusRetirementPending).Count(&out.PendingCount).Error; err != nil {
		return out, err
	}
	if err := gdb.Model(&model.RadiusRetirementIntent{}).Where("state = ?", radiusRetirementProcessing).Count(&out.ProcessingCount).Error; err != nil {
		return out, err
	}
	if err := gdb.Model(&model.RadiusRetirementIntent{}).Where("state = ?", radiusRetirementQuarantined).Count(&out.QuarantinedCount).Error; err != nil {
		return out, err
	}
	if err := gdb.Model(&model.RadiusRetirementIntent{}).Where("state = ?", radiusRetirementCompleted).Count(&out.CompletedCount).Error; err != nil {
		return out, err
	}
	if err := gdb.Model(&model.RadiusRetirementIntent{}).
		Where("state = ? AND (failure_count - requeue_failure_baseline) >= ?", radiusRetirementPending, failureWarnThreshold).
		Count(&out.HighFailurePendingCount).Error; err != nil {
		return out, err
	}
	if err := gdb.Model(&model.RadiusRetirementIntent{}).
		Where("state IN ? AND lease_reclaim_count >= ?", []string{radiusRetirementPending, radiusRetirementProcessing}, reclaimWarnThreshold).
		Count(&out.RepeatedCrashCount).Error; err != nil {
		return out, err
	}
	if err := gdb.Model(&model.RadiusRetirementIntent{}).
		Where("state = ? AND lease_expires_at <= ?", radiusRetirementProcessing, now.Unix()).
		Count(&out.ExpiredLeaseCount).Error; err != nil {
		return out, err
	}
	// Unique intents requiring operator attention (avoids double-counting overlaps).
	if err := gdb.Model(&model.RadiusRetirementIntent{}).
		Where("state = ? OR (state = ? AND (failure_count - requeue_failure_baseline) >= ?) OR (state = ? AND lease_expires_at <= ?)",
			radiusRetirementQuarantined,
			radiusRetirementPending, failureWarnThreshold,
			radiusRetirementProcessing, now.Unix()).
		Count(&out.AttentionCount).Error; err != nil {
		return out, err
	}
	var reasons []RadiusRetirementQuarantineReasonCount
	if err := gdb.Model(&model.RadiusRetirementIntent{}).
		Select("quarantine_reason AS reason, COUNT(*) AS count").
		Where("state = ?", radiusRetirementQuarantined).
		Group("quarantine_reason").
		Order("count DESC, quarantine_reason ASC").
		Scan(&reasons).Error; err != nil {
		return out, err
	}
	if reasons == nil {
		reasons = []RadiusRetirementQuarantineReasonCount{}
	}
	out.QuarantineReasons = reasons

	var historical struct {
		Failures int64
		Reclaims int64
	}
	if err := gdb.Model(&model.RadiusRetirementIntent{}).
		Select("COALESCE(SUM(failure_count), 0) AS failures, COALESCE(SUM(lease_reclaim_count), 0) AS reclaims").
		Scan(&historical).Error; err != nil {
		return out, err
	}
	out.HistoricalTotalFailureCount = historical.Failures
	out.HistoricalTotalLeaseReclaimCount = historical.Reclaims

	var active struct {
		Failures int64
		Reclaims int64
	}
	if err := gdb.Model(&model.RadiusRetirementIntent{}).
		Select("COALESCE(SUM(failure_count), 0) AS failures, COALESCE(SUM(lease_reclaim_count), 0) AS reclaims").
		Where("state <> ?", radiusRetirementCompleted).
		Scan(&active).Error; err != nil {
		return out, err
	}
	out.ActiveFailureCount = active.Failures
	out.ActiveLeaseReclaimCount = active.Reclaims
	return out, nil
}

// ListRadiusRetirementAttentionIntents returns intents requiring operator attention
// with cursor-based pagination (id < beforeID, ordered by id DESC).
func ListRadiusRetirementAttentionIntents(gdb *gorm.DB, filter string, beforeID, limit int, now time.Time, failureWarnThreshold int) ([]model.RadiusRetirementIntent, bool, error) {
	if gdb == nil || beforeID < 0 {
		return nil, false, ErrRadiusAllocationInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	if failureWarnThreshold <= 0 {
		failureWarnThreshold = DefaultRadiusRetirementFailureWarnThreshold
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	filter = strings.TrimSpace(filter)
	if filter == "" {
		filter = "attention"
	}
	query := gdb.Model(&model.RadiusRetirementIntent{})
	switch filter {
	case "attention":
		query = query.Where("state = ? OR (state = ? AND (failure_count - requeue_failure_baseline) >= ?) OR (state = ? AND lease_expires_at <= ?)",
			radiusRetirementQuarantined,
			radiusRetirementPending, failureWarnThreshold,
			radiusRetirementProcessing, now.Unix())
	case "quarantined":
		query = query.Where("state = ?", radiusRetirementQuarantined)
	case "high_failure":
		query = query.Where("state = ? AND (failure_count - requeue_failure_baseline) >= ?", radiusRetirementPending, failureWarnThreshold)
	case "expired_lease":
		query = query.Where("state = ? AND lease_expires_at <= ?", radiusRetirementProcessing, now.Unix())
	default:
		return nil, false, ErrRadiusAllocationInput
	}
	if beforeID > 0 {
		query = query.Where("id < ?", beforeID)
	}
	var rows []model.RadiusRetirementIntent
	if err := query.Order("id DESC").Limit(limit + 1).Find(&rows).Error; err != nil {
		return nil, false, err
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	return rows, more, nil
}

func ListRadiusRetirementAuditLogs(gdb *gorm.DB, intentID int, limit int) ([]model.RadiusRetirementAuditLog, error) {
	if gdb == nil || intentID <= 0 {
		return nil, ErrRadiusAllocationInput
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var logs []model.RadiusRetirementAuditLog
	if err := gdb.Where("intent_id = ?", intentID).Order("id ASC").Limit(limit).Find(&logs).Error; err != nil {
		return nil, err
	}
	return logs, nil
}

// ListRadiusRetirementAuditLogsPage returns audit logs for an intent in reverse
// chronological order (id DESC) with cursor-based pagination (id < beforeID).
func ListRadiusRetirementAuditLogsPage(gdb *gorm.DB, intentID, beforeID, limit int) ([]model.RadiusRetirementAuditLog, bool, error) {
	if gdb == nil || intentID <= 0 || beforeID < 0 {
		return nil, false, ErrRadiusAllocationInput
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	query := gdb.Model(&model.RadiusRetirementAuditLog{}).Where("intent_id = ?", intentID)
	if beforeID > 0 {
		query = query.Where("id < ?", beforeID)
	}
	var logs []model.RadiusRetirementAuditLog
	if err := query.Order("id DESC").Limit(limit + 1).Find(&logs).Error; err != nil {
		return nil, false, err
	}
	more := len(logs) > limit
	if more {
		logs = logs[:limit]
	}
	return logs, more, nil
}

func migrateRadiusAllocationIndexes(gdb *gorm.DB) error {
	for _, sql := range []string{
		"CREATE UNIQUE INDEX IF NOT EXISTS ux_radius_allocation_prepared_ip ON radius_allocation_transactions(ip) WHERE state = 'prepared'",
		"CREATE INDEX IF NOT EXISTS idx_radius_retirement_pending ON radius_retirement_intents(state, id)",
		"CREATE INDEX IF NOT EXISTS idx_radius_retirement_claimable ON radius_retirement_intents(state, next_attempt_at, lease_expires_at, id)",
		"CREATE UNIQUE INDEX IF NOT EXISTS ux_radius_retirement_claim_token ON radius_retirement_intents(claim_token) WHERE claim_token <> ''",
		"CREATE INDEX IF NOT EXISTS idx_radius_retirement_quarantined ON radius_retirement_intents(state, quarantined_at, id)",
	} {
		if err := gdb.Exec(sql).Error; err != nil {
			return fmt.Errorf("migrate radius allocation indexes: %w", err)
		}
	}
	if gdb.Migrator().HasTable(&model.RadiusLegacyIPRetirement{}) {
		if err := gdb.Exec("CREATE UNIQUE INDEX IF NOT EXISTS ux_radius_legacy_ip_retire_active_ip ON radius_legacy_ip_retirements(ip) WHERE state = 'retiring'").Error; err != nil {
			return fmt.Errorf("migrate radius legacy ip retirement index: %w", err)
		}
	}
	if gdb.Migrator().HasTable(&model.RadiusRetirementAuditLog{}) {
		for _, sql := range []string{
			"CREATE INDEX IF NOT EXISTS idx_radius_retirement_audit_intent ON radius_retirement_audit_logs(intent_id, created_at, id)",
			"CREATE TRIGGER IF NOT EXISTS trg_radius_retirement_audit_no_update BEFORE UPDATE ON radius_retirement_audit_logs BEGIN SELECT RAISE(ABORT, 'radius_retirement_audit_logs is append-only'); END;",
			"CREATE TRIGGER IF NOT EXISTS trg_radius_retirement_audit_no_delete BEFORE DELETE ON radius_retirement_audit_logs BEGIN SELECT RAISE(ABORT, 'radius_retirement_audit_logs is append-only'); END;",
		} {
			if err := gdb.Exec(sql).Error; err != nil {
				return fmt.Errorf("migrate radius allocation indexes: %w", err)
			}
		}
	}
	return nil
}

// IsIPDurablyFenced reports whether ip is blocked from new allocation by any durable
// Stage D or Legacy retirement/allocation state in SQLite. Fails closed on DB errors.
func IsIPDurablyFenced(gdb *gorm.DB, ip string) (bool, string, error) {
	ip = strings.TrimSpace(ip)
	if gdb == nil || ip == "" {
		return false, "", nil
	}
	if gdb.Migrator().HasTable(&model.RadiusAllocationTransaction{}) {
		var txCount int64
		if err := gdb.Model(&model.RadiusAllocationTransaction{}).
			Where("ip = ? AND state = ?", ip, radiusAllocationPrepared).
			Count(&txCount).Error; err != nil {
			return true, "prepared_tx_check_error", err
		}
		if txCount > 0 {
			return true, "prepared_allocation_tx", nil
		}
	}
	if gdb.Migrator().HasTable(&model.RadiusRetirementIntent{}) {
		var intentCount int64
		if err := gdb.Model(&model.RadiusRetirementIntent{}).
			Where("victim_ip = ? AND state IN ?", ip, []string{radiusRetirementPending, radiusRetirementProcessing, radiusRetirementQuarantined}).
			Count(&intentCount).Error; err != nil {
			return true, "retirement_intent_check_error", err
		}
		if intentCount > 0 {
			return true, "active_retirement_intent", nil
		}
	}
	if gdb.Migrator().HasTable(&model.RadiusLegacyIPRetirement{}) {
		var legacyCount int64
		if err := gdb.Model(&model.RadiusLegacyIPRetirement{}).
			Where("ip = ? AND state = ?", ip, "retiring").
			Count(&legacyCount).Error; err != nil {
			return true, "legacy_retirement_check_error", err
		}
		if legacyCount > 0 {
			return true, "active_legacy_ip_retirement", nil
		}
	}
	return false, "", nil
}

func UpsertRadiusLegacyIPRetirement(gdb *gorm.DB, row model.RadiusLegacyIPRetirement) error {
	if gdb == nil || strings.TrimSpace(row.IP) == "" || strings.TrimSpace(row.FoldKey) == "" {
		return ErrRadiusAllocationInput
	}
	if row.State == "" {
		row.State = "retiring"
	}
	if row.UpdatedAt == 0 {
		row.UpdatedAt = time.Now().Unix()
	}
	return gdb.Transaction(func(tx *gorm.DB) error {
		var existing model.RadiusLegacyIPRetirement
		err := tx.Where("fold_key = ?", row.FoldKey).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return tx.Create(&row).Error
		}
		if err != nil {
			return err
		}
		if existing.State == "completed" {
			return nil
		}
		updates := map[string]any{
			"up_read_done":   row.UpReadDone,
			"down_read_done": row.DownReadDone,
			"pending_up":     row.PendingUp,
			"pending_down":   row.PendingDown,
			"up_read_err":    row.UpReadErr,
			"down_read_err":  row.DownReadErr,
			"folded":         row.Folded,
			"fold_attempts":  row.FoldAttempts,
			"permanent_err":  row.PermanentErr,
			"nft_removed":    row.NftRemoved,
			"killed":         row.Killed,
			"state":          row.State,
			"last_err":       row.LastErr,
			"updated_at":     row.UpdatedAt,
		}
		return tx.Model(&model.RadiusLegacyIPRetirement{}).Where("id = ?", existing.Id).Updates(updates).Error
	})
}

func CompleteRadiusLegacyIPRetirement(gdb *gorm.DB, foldKey string, updatedAt int64) error {
	foldKey = strings.TrimSpace(foldKey)
	if gdb == nil || foldKey == "" {
		return ErrRadiusAllocationInput
	}
	if updatedAt == 0 {
		updatedAt = time.Now().Unix()
	}
	return gdb.Model(&model.RadiusLegacyIPRetirement{}).
		Where("fold_key = ?", foldKey).
		Updates(map[string]any{
			"state":         "completed",
			"folded":        true,
			"nft_removed":   true,
			"killed":        true,
			"permanent_err": false,
			"last_err":      "",
			"updated_at":    updatedAt,
		}).Error
}

func ListActiveRadiusLegacyIPRetirements(gdb *gorm.DB, limit int) ([]model.RadiusLegacyIPRetirement, error) {
	if gdb == nil {
		return nil, ErrRadiusAllocationInput
	}
	if limit <= 0 {
		limit = 500
	}
	var rows []model.RadiusLegacyIPRetirement
	err := gdb.Where("state = ?", "retiring").Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

const (
	legacyCollectorSourceKey     = "radius:legacy"
	legacyCollectorGenerationKey = "legacy:default"
)

type legacyCounterCheckpointSnapshot struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

func legacyCounterStreamKey(protocol, ip string) string {
	return strings.TrimSpace(protocol) + ":" + strings.TrimSpace(ip)
}

func ensureLegacyCollectorCheckpointTx(tx *gorm.DB, protocol, ip string, nowUnix int64) (*model.CollectorCheckpoint, legacyCounterCheckpointSnapshot, error) {
	var snap legacyCounterCheckpointSnapshot
	streamKey := legacyCounterStreamKey(protocol, ip)
	if streamKey == ":" || strings.TrimSpace(protocol) == "" || strings.TrimSpace(ip) == "" {
		return nil, snap, ErrRadiusAllocationInput
	}

	var src model.CollectorSource
	err := tx.Where("source_key = ?", legacyCollectorSourceKey).First(&src).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		src = model.CollectorSource{
			SourceKey:   legacyCollectorSourceKey,
			SourceType:  "radius_legacy",
			InstanceKey: "local",
			State:       "active",
			CreatedAt:   nowUnix,
			UpdatedAt:   nowUnix,
		}
		if err := tx.Create(&src).Error; err != nil {
			return nil, snap, err
		}
	} else if err != nil {
		return nil, snap, err
	}

	var gen model.CollectorGeneration
	err = tx.Where("source_id = ? AND generation_key = ?", src.Id, legacyCollectorGenerationKey).First(&gen).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		gen = model.CollectorGeneration{
			SourceID:      src.Id,
			GenerationKey: legacyCollectorGenerationKey,
			State:         "open",
			StartedAt:     nowUnix,
		}
		if err := tx.Create(&gen).Error; err != nil {
			return nil, snap, err
		}
	} else if err != nil {
		return nil, snap, err
	}

	var cp model.CollectorCheckpoint
	err = tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?", src.Id, gen.Id, streamKey).First(&cp).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		raw, _ := json.Marshal(snap)
		cp = model.CollectorCheckpoint{
			SourceID:     src.Id,
			GenerationID: gen.Id,
			StreamKey:    streamKey,
			LastSequence: 0,
			SnapshotJSON: string(raw),
			UpdatedAt:    nowUnix,
		}
		if err := tx.Create(&cp).Error; err != nil {
			return nil, snap, err
		}
		return &cp, snap, nil
	}
	if err != nil {
		return nil, snap, err
	}
	if strings.TrimSpace(cp.SnapshotJSON) != "" {
		if err := json.Unmarshal([]byte(cp.SnapshotJSON), &snap); err != nil {
			return nil, snap, fmt.Errorf("decode legacy collector checkpoint %s: %w", streamKey, err)
		}
	}
	return &cp, snap, nil
}

// RecordLegacyCounterCheckpointAndRetire atomically computes the delta from the
// last durable CollectorCheckpoint for (protocol, ip), advances the checkpoint
// for each newly read direction, and upserts RadiusLegacyIPRetirement in a
// single SQLite transaction. Because reads use non-destructive `nft list counter`,
// a crash before this commit loses neither kernel bytes nor checkpoint state.
func RecordLegacyCounterCheckpointAndRetire(
	gdb *gorm.DB,
	row model.RadiusLegacyIPRetirement,
	observedUp int64,
	observedDown int64,
	upCompleted bool,
	downCompleted bool,
) (deltaUp int64, deltaDown int64, err error) {
	row.FoldKey = strings.TrimSpace(row.FoldKey)
	row.IP = strings.TrimSpace(row.IP)
	row.Protocol = strings.TrimSpace(row.Protocol)
	if gdb == nil || row.FoldKey == "" || row.IP == "" || row.Protocol == "" {
		return 0, 0, ErrRadiusAllocationInput
	}
	nowUnix := row.UpdatedAt
	if nowUnix == 0 {
		nowUnix = time.Now().Unix()
		row.UpdatedAt = nowUnix
	}
	if row.State == "" {
		row.State = "retiring"
	}

	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()

	err = gdb.Transaction(func(tx *gorm.DB) error {
		hasCollectorTables := tx.Migrator().HasTable(&model.CollectorSource{}) &&
			tx.Migrator().HasTable(&model.CollectorGeneration{}) &&
			tx.Migrator().HasTable(&model.CollectorCheckpoint{})
		if (upCompleted || downCompleted) && hasCollectorTables {
			cp, snap, cpErr := ensureLegacyCollectorCheckpointTx(tx, row.Protocol, row.IP, nowUnix)
			if cpErr != nil {
				return cpErr
			}
			if upCompleted {
				if observedUp >= snap.Up {
					deltaUp = observedUp - snap.Up
				} else {
					deltaUp = observedUp
				}
				snap.Up = observedUp
				row.PendingUp += deltaUp
				row.UpReadDone = true
				row.UpReadErr = ""
			}
			if downCompleted {
				if observedDown >= snap.Down {
					deltaDown = observedDown - snap.Down
				} else {
					deltaDown = observedDown
				}
				snap.Down = observedDown
				row.PendingDown += deltaDown
				row.DownReadDone = true
				row.DownReadErr = ""
			}
			raw, mErr := json.Marshal(snap)
			if mErr != nil {
				return mErr
			}
			if uErr := tx.Model(&model.CollectorCheckpoint{}).
				Where("id = ?", cp.Id).
				Updates(map[string]any{
					"last_sequence": cp.LastSequence + 1,
					"snapshot_json": string(raw),
					"updated_at":    nowUnix,
				}).Error; uErr != nil {
				return uErr
			}
		} else if upCompleted || downCompleted {
			if upCompleted {
				deltaUp = observedUp
				row.PendingUp += deltaUp
				row.UpReadDone = true
				row.UpReadErr = ""
			}
			if downCompleted {
				deltaDown = observedDown
				row.PendingDown += deltaDown
				row.DownReadDone = true
				row.DownReadErr = ""
			}
		}

		var existing model.RadiusLegacyIPRetirement
		fErr := tx.Where("fold_key = ?", row.FoldKey).First(&existing).Error
		if errors.Is(fErr, gorm.ErrRecordNotFound) {
			return tx.Create(&row).Error
		}
		if fErr != nil {
			return fErr
		}
		if existing.State == "completed" {
			return nil
		}
		updates := map[string]any{
			"up_read_done":   row.UpReadDone,
			"down_read_done": row.DownReadDone,
			"pending_up":     row.PendingUp,
			"pending_down":   row.PendingDown,
			"up_read_err":    row.UpReadErr,
			"down_read_err":  row.DownReadErr,
			"folded":         row.Folded,
			"fold_attempts":  row.FoldAttempts,
			"permanent_err":  row.PermanentErr,
			"nft_removed":    row.NftRemoved,
			"killed":         row.Killed,
			"state":          row.State,
			"last_err":       row.LastErr,
			"updated_at":     row.UpdatedAt,
		}
		return tx.Model(&model.RadiusLegacyIPRetirement{}).Where("id = ?", existing.Id).Updates(updates).Error
	})
	return deltaUp, deltaDown, err
}

// CompleteLegacyRetirementWithCheckpointReset atomically resets the legacy
// CollectorCheckpoint baseline to zero (after nft rules/counters were removed)
// and marks the RadiusLegacyIPRetirement record as completed.
func CompleteLegacyRetirementWithCheckpointReset(gdb *gorm.DB, foldKey, protocol, ip string, updatedAt int64) error {
	foldKey = strings.TrimSpace(foldKey)
	protocol = strings.TrimSpace(protocol)
	ip = strings.TrimSpace(ip)
	if gdb == nil || foldKey == "" {
		return ErrRadiusAllocationInput
	}
	if updatedAt == 0 {
		updatedAt = time.Now().Unix()
	}

	radiusAllocationTransitionMu.Lock()
	defer radiusAllocationTransitionMu.Unlock()

	return gdb.Transaction(func(tx *gorm.DB) error {
		hasCollectorTables := tx.Migrator().HasTable(&model.CollectorSource{}) &&
			tx.Migrator().HasTable(&model.CollectorGeneration{}) &&
			tx.Migrator().HasTable(&model.CollectorCheckpoint{})
		if protocol != "" && ip != "" && hasCollectorTables {
			cp, _, cpErr := ensureLegacyCollectorCheckpointTx(tx, protocol, ip, updatedAt)
			if cpErr != nil {
				return cpErr
			}
			zeroJSON, _ := json.Marshal(legacyCounterCheckpointSnapshot{})
			if err := tx.Model(&model.CollectorCheckpoint{}).
				Where("id = ?", cp.Id).
				Updates(map[string]any{
					"last_sequence": cp.LastSequence + 1,
					"snapshot_json": string(zeroJSON),
					"updated_at":    updatedAt,
				}).Error; err != nil {
				return err
			}
		}
		return tx.Model(&model.RadiusLegacyIPRetirement{}).
			Where("fold_key = ?", foldKey).
			Updates(map[string]any{
				"state":         "completed",
				"folded":        true,
				"nft_removed":   true,
				"killed":        true,
				"permanent_err": false,
				"last_err":      "",
				"updated_at":    updatedAt,
			}).Error
	})
}
