package database

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var (
	ErrNftQuotaBindingInput    = errors.New("nft quota binding: invalid input")
	ErrNftQuotaBindingConflict = errors.New("nft quota binding: IP is owned by another active identity")
	ErrNftQuotaSessionConflict = errors.New("nft quota binding: session key is already active for another binding")
)

type NftQuotaBindingInput struct {
	GenerationKey   string
	Protocol        string
	MatchIP         string
	ClientIdentity  string
	GroupID         int
	UpCounterName   string
	DownCounterName string
	SessionKey      string
}

// canonicalNftQuotaIPv4 accepts only IPv4 addresses or IPv4 prefixes. Canonical
// storage is essential because the unique binding key is generation/protocol/IP.
func canonicalNftQuotaIPv4(value string) (string, error) {
	value = strings.TrimSpace(value)
	if addr, err := netip.ParseAddr(value); err == nil {
		if !addr.Is4() {
			return "", ErrNftQuotaBindingInput
		}
		return addr.String(), nil
	}
	prefix, err := netip.ParsePrefix(value)
	if err != nil || !prefix.Addr().Is4() {
		return "", ErrNftQuotaBindingInput
	}
	return prefix.Masked().String(), nil
}

func safeNftQuotaToken(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func normalizeNftQuotaBindingInput(in NftQuotaBindingInput) (NftQuotaBindingInput, error) {
	in.GenerationKey = strings.TrimSpace(in.GenerationKey)
	in.Protocol = strings.ToLower(strings.TrimSpace(in.Protocol))
	in.ClientIdentity = strings.TrimSpace(in.ClientIdentity)
	in.SessionKey = strings.TrimSpace(in.SessionKey)
	in.UpCounterName = strings.TrimSpace(in.UpCounterName)
	in.DownCounterName = strings.TrimSpace(in.DownCounterName)
	ip, err := canonicalNftQuotaIPv4(in.MatchIP)
	if err != nil {
		return in, err
	}
	in.MatchIP = ip
	if in.GenerationKey == "" || !safeNftQuotaToken(in.Protocol) || in.ClientIdentity == "" ||
		in.GroupID <= 0 || !safeNftQuotaToken(in.UpCounterName) ||
		!safeNftQuotaToken(in.DownCounterName) || in.UpCounterName == in.DownCounterName ||
		in.SessionKey == "" {
		return in, ErrNftQuotaBindingInput
	}
	return in, nil
}

// AttachNftQuotaBindingSession persists an authenticated session-to-client binding.
// The bool is retained for compatibility; callers must not use it as an asynchronous
// command decision. Rule changes require a serialized desired-state reconciler.
func AttachNftQuotaBindingSession(gdb *gorm.DB, in NftQuotaBindingInput, now time.Time) (binding model.NftQuotaBinding, attachRule bool, err error) {
	if gdb == nil {
		return binding, false, ErrNftQuotaBindingInput
	}
	in, err = normalizeNftQuotaBindingInput(in)
	if err != nil {
		return binding, false, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var session model.NftQuotaBindingSession
		sessionErr := tx.Where("session_key = ?", in.SessionKey).First(&session).Error
		if sessionErr != nil && !errors.Is(sessionErr, gorm.ErrRecordNotFound) {
			return sessionErr
		}
		if sessionErr == nil {
			if err := tx.First(&binding, session.BindingID).Error; err != nil {
				return err
			}
			if binding.GenerationKey != in.GenerationKey || binding.Protocol != in.Protocol || binding.MatchIP != in.MatchIP ||
				binding.ClientIdentity != in.ClientIdentity || binding.GroupID != in.GroupID ||
				binding.UpCounterName != in.UpCounterName || binding.DownCounterName != in.DownCounterName {
				return ErrNftQuotaSessionConflict
			}
			if session.State == "active" {
				attachRule = false
				return nil
			}
			var active int64
			if err := tx.Model(&model.NftQuotaBindingSession{}).Where("binding_id = ? AND state = ?", binding.Id, "active").Count(&active).Error; err != nil {
				return err
			}
			session.State, session.StartedAt, session.EndedAt = "active", now.Unix(), 0
			binding.UpdatedAt = now.Unix()
			if active == 0 {
				binding.State = "active"
				binding.RuleDesiredRevision++
			}
			if err := tx.Save(&binding).Error; err != nil {
				return err
			}
			if err := tx.Save(&session).Error; err != nil {
				return err
			}
			attachRule = active == 0
			return nil
		}

		// Only an active row owns the IP. Released rows remain immutable history.
		err := tx.Where("generation_key = ? AND protocol = ? AND match_ip = ? AND state = ?",
			in.GenerationKey, in.Protocol, in.MatchIP, "active").First(&binding).Error
		if err == nil {
			if binding.ClientIdentity != in.ClientIdentity || binding.GroupID != in.GroupID ||
				binding.UpCounterName != in.UpCounterName || binding.DownCounterName != in.DownCounterName {
				return ErrNftQuotaBindingConflict
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		} else {
			// Reuse a released row only for the same owner and the same cumulative
			// counter pair. A different owner always receives a new history row.
			err = tx.Where("generation_key = ? AND protocol = ? AND match_ip = ? AND state = ? AND client_identity = ? AND group_id = ? AND up_counter_name = ? AND down_counter_name = ?",
				in.GenerationKey, in.Protocol, in.MatchIP, "inactive", in.ClientIdentity, in.GroupID,
				in.UpCounterName, in.DownCounterName).Order("id DESC").First(&binding).Error
			if err == nil {
				binding.State, binding.UpdatedAt = "active", now.Unix()
				binding.RuleDesiredRevision++
				if err := tx.Save(&binding).Error; err != nil {
					return err
				}
			} else if errors.Is(err, gorm.ErrRecordNotFound) {
				binding = model.NftQuotaBinding{GenerationKey: in.GenerationKey, Protocol: in.Protocol, MatchIP: in.MatchIP,
					ClientIdentity: in.ClientIdentity, GroupID: in.GroupID, UpCounterName: in.UpCounterName,
					DownCounterName: in.DownCounterName, State: "active", RuleDesiredRevision: 1, RuleAppliedRevision: 0,
					CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
				if err := tx.Create(&binding).Error; err != nil {
					return err
				}
			} else {
				return err
			}
		}

		var active int64
		if err := tx.Model(&model.NftQuotaBindingSession{}).Where("binding_id = ? AND state = ?", binding.Id, "active").Count(&active).Error; err != nil {
			return err
		}
		attachRule = active == 0
		return tx.Create(&model.NftQuotaBindingSession{SessionKey: in.SessionKey, BindingID: binding.Id,
			State: "active", StartedAt: now.Unix()}).Error
	})
	return binding, attachRule, err
}

// ReplaceNftQuotaBindingSession atomically retires the previous session and
// attaches its successor. This is used when a tunnel IP/CIDR changes owner or
// group: no intermediate state can leave two active owners or release the old
// owner while failing to persist the new one.
func ReplaceNftQuotaBindingSession(gdb *gorm.DB, previousSessionKey string, in NftQuotaBindingInput, now time.Time) (binding model.NftQuotaBinding, err error) {
	if gdb == nil {
		return binding, ErrNftQuotaBindingInput
	}
	in, err = normalizeNftQuotaBindingInput(in)
	if err != nil {
		return binding, err
	}
	previousSessionKey = strings.TrimSpace(previousSessionKey)
	if now.IsZero() {
		now = time.Now()
	}
	err = gdb.Transaction(func(tx *gorm.DB) error {
		if previousSessionKey != "" && previousSessionKey != in.SessionKey {
			if _, releaseErr := ReleaseNftQuotaBindingSession(tx, previousSessionKey, now); releaseErr != nil {
				return releaseErr
			}
		}
		var attachErr error
		binding, _, attachErr = AttachNftQuotaBindingSession(tx, in, now)
		return attachErr
	})
	return binding, err
}

// ListPendingNftQuotaRuleReconciliations returns durable desired-state changes in
// deterministic order. A caller must hold the process-wide single-writer lock while
// applying these rows to nft; this query alone is not an execution lock.
func ListPendingNftQuotaRuleReconciliations(gdb *gorm.DB, limit int) ([]model.NftQuotaBinding, error) {
	if gdb == nil {
		return nil, ErrNftQuotaBindingInput
	}
	if limit <= 0 {
		limit = 100
	}
	var rows []model.NftQuotaBinding
	err := gdb.Where("rule_desired_revision > rule_applied_revision").
		Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// MarkNftQuotaRuleRevisionApplied acknowledges only the exact desired revision
// observed by the reconciler. If a newer transition committed while the command
// was running, the compare-and-swap fails and the newer revision remains pending.
func MarkNftQuotaRuleRevisionApplied(gdb *gorm.DB, bindingID int, revision int64, now time.Time) (bool, error) {
	if gdb == nil || bindingID <= 0 || revision <= 0 {
		return false, ErrNftQuotaBindingInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	result := gdb.Model(&model.NftQuotaBinding{}).
		Where("id = ? AND rule_desired_revision = ? AND rule_applied_revision < ?", bindingID, revision, revision).
		Updates(map[string]any{"rule_applied_revision": revision, "updated_at": now.Unix()})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// ReleaseNftQuotaBindingSession is idempotent. Its bool is informational only;
// callers must reconcile current desired state under a single serialized writer.
func ReleaseNftQuotaBindingSession(gdb *gorm.DB, sessionKey string, now time.Time) (detachRule bool, err error) {
	if gdb == nil || strings.TrimSpace(sessionKey) == "" {
		return false, ErrNftQuotaBindingInput
	}
	sessionKey = strings.TrimSpace(sessionKey)
	if now.IsZero() {
		now = time.Now()
	}
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var session model.NftQuotaBindingSession
		if err := tx.Where("session_key = ?", strings.TrimSpace(sessionKey)).First(&session).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if session.State != "active" {
			return nil
		}
		session.State, session.EndedAt = "released", now.Unix()
		if err := tx.Save(&session).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.NftQuotaSessionAlias{}).Where("session_key = ? AND state = ?", sessionKey, "active").
			Updates(map[string]any{"state": "released", "updated_at": now.Unix()}).Error; err != nil {
			return err
		}
		var active int64
		if err := tx.Model(&model.NftQuotaBindingSession{}).Where("binding_id = ? AND state = ?", session.BindingID, "active").Count(&active).Error; err != nil {
			return err
		}
		if active != 0 {
			return nil
		}
		if err := tx.Model(&model.NftQuotaBinding{}).Where("id = ?", session.BindingID).
			Updates(map[string]any{"state": "inactive", "updated_at": now.Unix(), "rule_desired_revision": gorm.Expr("rule_desired_revision + 1")}).Error; err != nil {
			return err
		}
		detachRule = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("release nft quota binding session: %w", err)
	}
	return detachRule, nil
}

// ErrNftQuotaSessionAliasConflict means a daemon identity is already bound to
// a different authenticated lifetime, or the requested lifetime is not active.
var ErrNftQuotaSessionAliasConflict = errors.New("nft quota binding: daemon session alias conflict")

// BindNftQuotaSessionAlias durably adopts a daemon session ID into an existing
// authenticated lifetime. Repeated Interim-Updates are idempotent; a daemon ID
// can never be silently rebound to a different lifetime.
func BindNftQuotaSessionAlias(gdb *gorm.DB, protocol string, groupID int, nasIdentity, daemonSessionID, sessionKey string, now time.Time) (alias model.NftQuotaSessionAlias, created bool, err error) {
	if gdb == nil {
		return alias, false, ErrNftQuotaBindingInput
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	nasIdentity = strings.TrimSpace(nasIdentity)
	daemonSessionID = strings.TrimSpace(daemonSessionID)
	sessionKey = strings.TrimSpace(sessionKey)
	if !safeNftQuotaToken(protocol) || groupID <= 0 || nasIdentity == "" || daemonSessionID == "" || sessionKey == "" {
		return alias, false, ErrNftQuotaBindingInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var session model.NftQuotaBindingSession
		if err := tx.Where("session_key = ?", sessionKey).First(&session).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNftQuotaSessionAliasConflict
			}
			return err
		}
		if session.State != "active" {
			return ErrNftQuotaSessionAliasConflict
		}
		var binding model.NftQuotaBinding
		if err := tx.First(&binding, session.BindingID).Error; err != nil {
			return err
		}
		if binding.State != "active" || binding.Protocol != protocol || binding.GroupID != groupID {
			return ErrNftQuotaSessionAliasConflict
		}

		lookup := tx.Where("protocol = ? AND group_id = ? AND nas_identity = ? AND daemon_session_id = ? AND state = ?",
			protocol, groupID, nasIdentity, daemonSessionID, "active")
		err := lookup.First(&alias).Error
		if err == nil {
			if alias.SessionKey != sessionKey {
				return ErrNftQuotaSessionAliasConflict
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		alias = model.NftQuotaSessionAlias{
			Protocol: protocol, GroupID: groupID, NASIdentity: nasIdentity,
			DaemonSessionID: daemonSessionID, SessionKey: sessionKey,
			State: "active", CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
		}
		if err := tx.Create(&alias).Error; err != nil {
			return err
		}
		created = true
		return nil
	})
	return alias, created, err
}

// ResolveNftQuotaSessionAlias returns only active daemon-to-lifetime mappings.
func ResolveNftQuotaSessionAlias(gdb *gorm.DB, protocol string, groupID int, nasIdentity, daemonSessionID string) (model.NftQuotaSessionAlias, error) {
	var alias model.NftQuotaSessionAlias
	if gdb == nil || groupID <= 0 {
		return alias, ErrNftQuotaBindingInput
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	nasIdentity = strings.TrimSpace(nasIdentity)
	daemonSessionID = strings.TrimSpace(daemonSessionID)
	if !safeNftQuotaToken(protocol) || nasIdentity == "" || daemonSessionID == "" {
		return alias, ErrNftQuotaBindingInput
	}
	err := gdb.Where("protocol = ? AND group_id = ? AND nas_identity = ? AND daemon_session_id = ? AND state = ?",
		protocol, groupID, nasIdentity, daemonSessionID, "active").First(&alias).Error
	return alias, err
}
