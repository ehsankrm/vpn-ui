//go:build linux

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"gorm.io/gorm"
	"layeh.com/radius/rfc2866"
)

func (s *RadiusService) resolveOpenvpnClientIdentity(db *gorm.DB, inboundId int, username string) (model.Inbound, string, error) {
	var inbound model.Inbound
	if inboundId <= 0 || strings.TrimSpace(username) == "" {
		return inbound, "", errors.New("openvpn stage D: missing inboundId or username")
	}
	if err := db.First(&inbound, inboundId).Error; err != nil {
		return inbound, "", fmt.Errorf("openvpn stage D: inbound %d not found: %w", inboundId, err)
	}
	if !inbound.Enable {
		return inbound, "", fmt.Errorf("openvpn stage D: inbound %d disabled", inbound.Id)
	}
	if string(inbound.Protocol) != "openvpn" {
		return inbound, "", fmt.Errorf("openvpn stage D: inbound %d protocol mismatch %s", inbound.Id, inbound.Protocol)
	}
	var parsed struct {
		Clients []struct {
			ID     string `json:"id"`
			Email  string `json:"email"`
			Enable bool   `json:"enable"`
		} `json:"clients"`
	}
	if err := json.Unmarshal([]byte(inbound.Settings), &parsed); err != nil {
		return inbound, "", err
	}
	for _, c := range parsed.Clients {
		if c.ID == username || c.Email == username {
			if !c.Enable {
				return inbound, "", fmt.Errorf("openvpn stage D: client %q disabled in inbound %d", username, inbound.Id)
			}
			if strings.TrimSpace(c.Email) != "" {
				return inbound, strings.TrimSpace(c.Email), nil
			}
			return inbound, username, nil
		}
	}
	return inbound, "", fmt.Errorf("openvpn stage D: client %q not found in inbound %d", username, inbound.Id)
}

func (s *RadiusService) drainLegacyOpenvpnSession(ip string) error {
	failed := s.drainLegacySessionsDurably("openvpn", ip, "")
	return failed[ip]
}

func (s *RadiusService) attachAndCommitOpenvpnStageD(
	ctx context.Context,
	inboundId int,
	clientIdentity string,
	ip string,
	sessionID string,
) error {
	db := s.effectiveDB()
	if db == nil {
		return errors.New("openvpn stage D: database unavailable")
	}
	coord, _, err := s.stageDCoordinator(ctx, db)
	if err != nil {
		return fmt.Errorf("openvpn stage D coordinator: %w", err)
	}

	token, err := randomStageDToken("ovpntok")
	if err != nil {
		return err
	}
	newSessionKey, err := randomStageDToken("ovpnsess")
	if err != nil {
		return err
	}

	now := time.Now()
	nasIdentity := fmt.Sprintf("openvpn-%d", inboundId)
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: token,
		NewSessionKey:    newSessionKey,
		Protocol:         "openvpn",
		GroupID:          inboundId,
		NASIdentity:      nasIdentity,
		ClientIdentity:   clientIdentity,
		MatchIP:          ip,
		Now:              now,
	}); err != nil {
		return err
	}

	attached := false
	compensate := func(origErr error) error {
		return compensateStageDAllocation(db, coord, token, newSessionKey, attached, false, origErr)
	}

	if _, err := coord.Attach(ctx, "openvpn", ip, clientIdentity, inboundId, newSessionKey); err != nil {
		attached = true
		return compensate(fmt.Errorf("openvpn stage D attach: %w", err))
	}
	attached = true

	if err := database.MarkRadiusAllocationStep(db, token, "kernel_rules_replace", time.Now()); err != nil {
		return compensate(err)
	}
	if _, err := database.CommitRadiusAllocation(db, token, time.Now()); err != nil {
		return compensate(err)
	}
	if _, _, err := database.BindNftQuotaAuthSessionAlias(
		db, "openvpn", inboundId, nasIdentity, sessionID, newSessionKey, time.Now(),
	); err != nil {
		logger.Warningf("RADIUS(OpenVPN Stage D): post-commit bind alias failed key=%s session=%s: %v", newSessionKey, sessionID, err)
	}
	return nil
}

func (s *RadiusService) retireOpenvpnStageDOwner(ctx context.Context, owner model.RadiusAllocationOwner) error {
	db := s.effectiveDB()
	if db == nil {
		return errors.New("openvpn stage D retire: database unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	coord, generationKey, err := s.stageDCoordinator(ctx, db)
	if err != nil {
		return err
	}
	if err := s.runStageDCollector(ctx, db, generationKey); err != nil && !errors.Is(err, ErrNftQuotaNoTraffic) {
		return fmt.Errorf("openvpn stage D final collect: %w", err)
	}
	if err := coord.ReleaseAuthenticated(ctx, owner.SessionKey); err != nil {
		return fmt.Errorf("openvpn stage D release: %w", err)
	}
	return db.WithContext(ctx).
		Where("ip = ? AND session_key = ? AND version = ?", owner.IP, owner.SessionKey, owner.Version).
		Delete(&model.RadiusAllocationOwner{}).Error
}

func (s *RadiusService) retireStaleOpenvpnStageDIP(ip string) error {
	db := s.effectiveDB()
	if db == nil || !db.Migrator().HasTable(&model.RadiusAllocationOwner{}) {
		return nil
	}
	var owner model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", ip, "openvpn").First(&owner).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	return s.retireOpenvpnStageDOwner(context.Background(), owner)
}

func (s *RadiusService) handleOpenvpnStageDAcct(
	statusType rfc2866.AcctStatusType,
	sessionID string,
	username string,
	framedIP net.IP,
	nasInboundId int,
	sourceIP string,
) bool {
	db := s.effectiveDB()
	if db == nil || !db.Migrator().HasTable(&model.RadiusAllocationOwner{}) {
		return false
	}

	ip := ""
	if framedIP != nil {
		ip = framedIP.String()
		if ip == "<nil>" {
			ip = ""
		}
	}

	switch statusType {
	case rfc2866.AcctStatusType_Value_Start:
		if ip == "" || sessionID == "" || nasInboundId <= 0 || strings.TrimSpace(username) == "" {
			logger.Warningf("RADIUS(OpenVPN Stage D): acct-start missing identity/ip/session (fail-closed) user=%q ip=%q session=%q inbound=%d",
				username, ip, sessionID, nasInboundId)
			return true
		}

		s.localReconcileMu.Lock()
		defer s.localReconcileMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		_, clientIdentity, err := s.resolveOpenvpnClientIdentity(db, nasInboundId, username)
		if err != nil {
			logger.Warningf("RADIUS(OpenVPN Stage D): %v", err)
			return true
		}

		// Idempotent retransmission check via daemon alias.
		var existingAlias model.NftQuotaSessionAlias
		if db.Migrator().HasTable(&model.NftQuotaSessionAlias{}) {
			if err := db.WithContext(ctx).
				Where("protocol = ? AND group_id = ? AND daemon_session_id = ? AND state = ?",
					"openvpn", nasInboundId, sessionID, "active").
				Order("id DESC").First(&existingAlias).Error; err == nil {
				var owner model.RadiusAllocationOwner
				if oErr := db.WithContext(ctx).Where("ip = ? AND session_key = ?", ip, existingAlias.SessionKey).First(&owner).Error; oErr == nil {
					return true
				}
			}
		}

		// Drain any leftover legacy session on this IP durably before Stage D attaches.
		if err := s.drainLegacyOpenvpnSession(ip); err != nil {
			logger.Warningf("RADIUS(OpenVPN Stage D): durable legacy drain failed ip=%s (fenced): %v", ip, err)
			return true
		}

		// If a prior Stage D owner still holds this IP, retire it cleanly first;
		// on any retirement error, keep IP durably fenced (fail-closed).
		var priorOwner model.RadiusAllocationOwner
		if err := db.WithContext(ctx).Where("ip = ?", ip).First(&priorOwner).Error; err == nil {
			if priorOwner.Protocol != "openvpn" {
				logger.Warningf("RADIUS(OpenVPN Stage D): ip=%s owned by %s (fenced)", ip, priorOwner.Protocol)
				return true
			}
			if rErr := s.retireOpenvpnStageDOwner(ctx, priorOwner); rErr != nil {
				logger.Warningf("RADIUS(OpenVPN Stage D): retire prior owner ip=%s key=%s failed (fenced): %v", ip, priorOwner.SessionKey, rErr)
				return true
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			logger.Warningf("RADIUS(OpenVPN Stage D): load owner ip=%s: %v", ip, err)
			return true
		}

		if fenced, reason, fErr := database.IsIPDurablyFenced(db, ip); fErr != nil || fenced {
			logger.Warningf("RADIUS(OpenVPN Stage D): ip=%s durably fenced (%s, err=%v)", ip, reason, fErr)
			return true
		}

		if err := s.attachAndCommitOpenvpnStageD(ctx, nasInboundId, clientIdentity, ip, sessionID); err != nil {
			logger.Warningf("RADIUS(OpenVPN Stage D): attach/commit user=%s ip=%s session=%s failed: %v", clientIdentity, ip, sessionID, err)
			return true
		}

		s.mu.Lock()
		if s.sessions == nil {
			s.sessions = make(map[string]*radiusSession)
		}
		s.sessions[sessionID] = &radiusSession{
			email:     clientIdentity,
			ip:        ip,
			protocol:  "openvpn",
			inboundId: nasInboundId,
			started:   time.Now(),
			sourceIP:  sourceIP,
			observed:  true,
		}
		delete(s.pending, ip)
		s.mu.Unlock()
		return true

	case rfc2866.AcctStatusType_Value_InterimUpdate:
		if ip == "" {
			return false
		}
		var owner model.RadiusAllocationOwner
		if err := db.Where("ip = ? AND protocol = ?", ip, "openvpn").First(&owner).Error; err != nil {
			// Preserve legacy interim handling for un-migrated sessions.
			return false
		}
		email := s.lookupEmailInInbound("openvpn", owner.GroupID, username)
		if email == "" {
			email = username
		}
		if !strings.EqualFold(email, owner.ClientIdentity) {
			logger.Warningf("RADIUS(OpenVPN Stage D): acct-interim identity mismatch user=%q owner=%q ip=%s (ignored)", username, owner.ClientIdentity, ip)
			return true
		}
		if sessionID != "" {
			if _, _, err := database.BindNftQuotaAuthSessionAlias(
				db, "openvpn", owner.GroupID, owner.NASIdentity, sessionID, owner.SessionKey, time.Now(),
			); err != nil {
				logger.Warningf("RADIUS(OpenVPN Stage D): interim bind alias session=%s key=%s failed: %v", sessionID, owner.SessionKey, err)
			}
		}
		return true

	case rfc2866.AcctStatusType_Value_Stop:
		s.localReconcileMu.Lock()
		defer s.localReconcileMu.Unlock()

		var alias model.NftQuotaSessionAlias
		aliasFound := false
		if sessionID != "" && db.Migrator().HasTable(&model.NftQuotaSessionAlias{}) {
			if err := db.Where("protocol = ? AND daemon_session_id = ?", "openvpn", sessionID).
				Order("id DESC").First(&alias).Error; err == nil {
				aliasFound = true
			}
		}

		var owner model.RadiusAllocationOwner
		ownerFound := false
		if ip != "" {
			if err := db.Where("ip = ? AND protocol = ?", ip, "openvpn").First(&owner).Error; err == nil {
				ownerFound = true
			}
		} else if aliasFound {
			if err := db.Where("session_key = ? AND protocol = ?", alias.SessionKey, "openvpn").First(&owner).Error; err == nil {
				ownerFound = true
				ip = owner.IP
			}
		}

		if !aliasFound && !ownerFound {
			// Un-migrated legacy session: fall back to legacy Acct-Stop.
			return false
		}

		s.mu.Lock()
		if sess, ok := s.sessions[sessionID]; ok {
			delete(s.sessions, sessionID)
			sess.activity.invalidateTunnel()
		}
		s.mu.Unlock()

		if aliasFound && (!ownerFound || owner.SessionKey != alias.SessionKey) {
			// Late Acct-Stop for a retired/replaced session: never touch the new owner.
			logger.Infof("RADIUS(OpenVPN Stage D): stale acct-stop ignored session=%s aliasKey=%s", sessionID, alias.SessionKey)
			return true
		}
		if !aliasFound && ownerFound {
			email := s.lookupEmailInInbound("openvpn", owner.GroupID, username)
			if email == "" {
				email = username
			}
			if !strings.EqualFold(email, owner.ClientIdentity) {
				logger.Warningf("RADIUS(OpenVPN Stage D): acct-stop without alias identity mismatch user=%q owner=%q ip=%s (ignored)", username, owner.ClientIdentity, ip)
				return true
			}
		}

		if err := s.retireOpenvpnStageDOwner(context.Background(), owner); err != nil {
			logger.Warningf("RADIUS(OpenVPN Stage D): acct-stop retire failed session=%s key=%s ip=%s: %v", sessionID, owner.SessionKey, owner.IP, err)
		}
		return true
	}

	return false
}
