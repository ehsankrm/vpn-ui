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

func isPPPStageDProtocol(protocol string) bool {
	return protocol == "l2tp" || protocol == "pptp"
}

func (s *RadiusService) pppStageDReady(db *gorm.DB) bool {
	if db == nil || !db.Migrator().HasTable(&model.RadiusAllocationOwner{}) {
		return false
	}
	if s.stageDCoordinatorFn != nil {
		return true
	}
	if !db.Migrator().HasTable(&model.CollectorSource{}) {
		return false
	}
	var count int64
	if err := db.Model(&model.CollectorSource{}).Where("source_key = ?", nftQuotaSourceKey).Count(&count).Error; err != nil {
		return false
	}
	return count > 0
}

func (s *RadiusService) resolvePPPInboundAndIdentity(db *gorm.DB, protocol string, inboundId int, username string) (model.Inbound, string, error) {
	var inbound model.Inbound
	if !isPPPStageDProtocol(protocol) || strings.TrimSpace(username) == "" {
		return inbound, "", errors.New("ppp stage D: invalid protocol or username")
	}
	if inboundId > 0 {
		if err := db.First(&inbound, inboundId).Error; err != nil {
			return inbound, "", fmt.Errorf("%s stage D: inbound %d not found: %w", protocol, inboundId, err)
		}
	} else {
		ib, err := s.findClientInbound(protocol, username)
		if err != nil {
			return inbound, "", err
		}
		inbound = *ib
	}
	if !inbound.Enable {
		return inbound, "", fmt.Errorf("%s stage D: inbound %d disabled", protocol, inbound.Id)
	}
	if string(inbound.Protocol) != protocol {
		return inbound, "", fmt.Errorf("%s stage D: inbound %d protocol mismatch %s", protocol, inbound.Id, inbound.Protocol)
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
				return inbound, "", fmt.Errorf("%s stage D: client %q disabled in inbound %d", protocol, username, inbound.Id)
			}
			if strings.TrimSpace(c.Email) != "" {
				return inbound, strings.TrimSpace(c.Email), nil
			}
			return inbound, username, nil
		}
	}
	return inbound, "", fmt.Errorf("%s stage D: client %q not found in inbound %d", protocol, username, inbound.Id)
}

func (s *RadiusService) drainLegacyPPPSession(protocol, ip string) error {
	failed := s.drainLegacySessionsDurably(protocol, ip, "")
	return failed[ip]
}

// attachAndCommitPPPStageD executes Prepare -> Attach -> Commit for L2TP/PPTP
// during RADIUS MS-CHAPv2 authentication. Because xl2tpd/pptpd/pppd expose
// generic pppN interfaces without a daemon session ID, an IP still owned by
// an active RadiusAllocationOwner fails closed rather than guessing termination.
func (s *RadiusService) attachAndCommitPPPStageD(protocol string, inboundId int, username, ip string) error {
	if !isPPPStageDProtocol(protocol) {
		return fmt.Errorf("ppp stage D: unsupported protocol %q", protocol)
	}
	db := s.effectiveDB()
	if !s.pppStageDReady(db) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	inbound, clientIdentity, err := s.resolvePPPInboundAndIdentity(db, protocol, inboundId, username)
	if err != nil {
		return err
	}

	// Fail closed if another Stage D owner still holds this IP.
	var existingOwner model.RadiusAllocationOwner
	if err := db.WithContext(ctx).Where("ip = ?", ip).First(&existingOwner).Error; err == nil {
		return fmt.Errorf("%w: %s ip=%s still owned by session %q (%s)",
			ErrRadiusRetirementAmbiguousSession, protocol, ip, existingOwner.SessionKey, existingOwner.Protocol)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	if fenced, reason, fErr := database.IsIPDurablyFenced(db, ip); fErr != nil || fenced {
		return fmt.Errorf("%s stage D: ip=%s durably fenced (%s): %w", protocol, ip, reason, fErr)
	}

	return s.prepareAttachCommitPPPStageD(ctx, db, protocol, inbound.Id, clientIdentity, ip, "")
}

func (s *RadiusService) prepareAttachCommitPPPStageD(
	ctx context.Context,
	db *gorm.DB,
	protocol string,
	inboundID int,
	clientIdentity string,
	ip string,
	sessionID string,
) error {
	coord, _, err := s.stageDCoordinator(ctx, db)
	if err != nil {
		return fmt.Errorf("%s stage D coordinator: %w", protocol, err)
	}

	token, err := randomStageDToken(protocol + "tok")
	if err != nil {
		return err
	}
	newSessionKey, err := randomStageDToken(protocol + "sess")
	if err != nil {
		return err
	}

	now := time.Now()
	nasIdentity := fmt.Sprintf("%s-%d", protocol, inboundID)
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: token,
		NewSessionKey:    newSessionKey,
		Protocol:         protocol,
		GroupID:          inboundID,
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

	if _, err := coord.Attach(ctx, protocol, ip, clientIdentity, inboundID, newSessionKey); err != nil {
		attached = true
		return compensate(fmt.Errorf("%s stage D attach: %w", protocol, err))
	}
	attached = true

	if err := database.MarkRadiusAllocationStep(db, token, "kernel_rules_replace", time.Now()); err != nil {
		return compensate(err)
	}
	if _, err := database.CommitRadiusAllocation(db, token, time.Now()); err != nil {
		return compensate(err)
	}
	if sessionID != "" {
		if _, _, err := database.BindNftQuotaAuthSessionAlias(
			db, protocol, inboundID, nasIdentity, sessionID, newSessionKey, time.Now(),
		); err != nil {
			logger.Warningf("RADIUS(%s Stage D): post-commit bind alias failed key=%s session=%s: %v", protocol, newSessionKey, sessionID, err)
		}
	}
	return nil
}

func (s *RadiusService) retirePPPStageDOwner(ctx context.Context, owner model.RadiusAllocationOwner) error {
	db := s.effectiveDB()
	if db == nil {
		return errors.New("ppp stage D retire: database unavailable")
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
		return fmt.Errorf("%s stage D final collect: %w", owner.Protocol, err)
	}
	if err := coord.ReleaseAuthenticated(ctx, owner.SessionKey); err != nil {
		return fmt.Errorf("%s stage D release: %w", owner.Protocol, err)
	}
	return db.WithContext(ctx).
		Where("ip = ? AND session_key = ? AND version = ?", owner.IP, owner.SessionKey, owner.Version).
		Delete(&model.RadiusAllocationOwner{}).Error
}

func (s *RadiusService) retireStalePPPStageDIP(protocol, ip string) error {
	db := s.effectiveDB()
	if db == nil || !db.Migrator().HasTable(&model.RadiusAllocationOwner{}) {
		return nil
	}
	var owner model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", ip, protocol).First(&owner).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	return s.retirePPPStageDOwner(context.Background(), owner)
}

func (s *RadiusService) handlePPPStageDAcct(
	protocol string,
	statusType rfc2866.AcctStatusType,
	sessionID string,
	username string,
	framedIP net.IP,
	nasInboundId int,
	sourceIP string,
) bool {
	if !isPPPStageDProtocol(protocol) {
		return false
	}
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
		if ip == "" || sessionID == "" || strings.TrimSpace(username) == "" {
			if s.pppStageDReady(db) {
				logger.Warningf("RADIUS(%s Stage D): acct-start missing identity/ip/session (fail-closed) user=%q ip=%q session=%q",
					protocol, username, ip, sessionID)
				return true
			}
			return false
		}

		s.localReconcileMu.Lock()
		defer s.localReconcileMu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var owner model.RadiusAllocationOwner
		ownerErr := db.WithContext(ctx).Where("ip = ? AND protocol = ?", ip, protocol).First(&owner).Error
		if ownerErr == nil {
			email := s.lookupEmailInInbound(protocol, owner.GroupID, username)
			if email == "" {
				email = username
			}
			if !strings.EqualFold(email, owner.ClientIdentity) {
				logger.Warningf("RADIUS(%s Stage D): acct-start identity mismatch user=%q resolved=%q owner=%q ip=%s (ignored)",
					protocol, username, email, owner.ClientIdentity, ip)
				return true
			}
			if _, _, err := database.BindNftQuotaAuthSessionAlias(
				db, protocol, owner.GroupID, owner.NASIdentity, sessionID, owner.SessionKey, time.Now(),
			); err != nil {
				logger.Warningf("RADIUS(%s Stage D): bind alias session=%s key=%s failed: %v", protocol, sessionID, owner.SessionKey, err)
			}
			if err := s.drainLegacyPPPSession(protocol, ip); err != nil {
				logger.Warningf("RADIUS(%s Stage D): durable legacy drain failed ip=%s (fenced): %v", protocol, ip, err)
				return true
			}
			s.mu.Lock()
			if s.sessions == nil {
				s.sessions = make(map[string]*radiusSession)
			}
			if _, exists := s.sessions[sessionID]; !exists {
				s.sessions[sessionID] = &radiusSession{
					email:     owner.ClientIdentity,
					ip:        ip,
					protocol:  protocol,
					inboundId: owner.GroupID,
					started:   time.Now(),
					sourceIP:  sourceIP,
					observed:  true,
				}
			}
			delete(s.pending, ip)
			s.mu.Unlock()
			return true
		}
		if !errors.Is(ownerErr, gorm.ErrRecordNotFound) {
			logger.Warningf("RADIUS(%s Stage D): load owner ip=%s: %v", protocol, ip, ownerErr)
			return true
		}

		// No Stage D owner yet: if Stage D is not initialized in this DB, preserve Legacy.
		if !s.pppStageDReady(db) {
			return false
		}

		// Stage D is ready (e.g. legacy session migrating on Acct-Start or direct Acct-Start):
		inbound, clientIdentity, err := s.resolvePPPInboundAndIdentity(db, protocol, nasInboundId, username)
		if err != nil {
			logger.Warningf("RADIUS(%s Stage D): %v", protocol, err)
			return true
		}
		if err := s.drainLegacyPPPSession(protocol, ip); err != nil {
			logger.Warningf("RADIUS(%s Stage D): durable legacy drain failed ip=%s (fenced): %v", protocol, ip, err)
			return true
		}
		if fenced, reason, fErr := database.IsIPDurablyFenced(db, ip); fErr != nil || fenced {
			logger.Warningf("RADIUS(%s Stage D): ip=%s durably fenced (%s, err=%v)", protocol, ip, reason, fErr)
			return true
		}
		if err := s.prepareAttachCommitPPPStageD(ctx, db, protocol, inbound.Id, clientIdentity, ip, sessionID); err != nil {
			logger.Warningf("RADIUS(%s Stage D): acct-start attach/commit user=%s ip=%s failed: %v", protocol, clientIdentity, ip, err)
			return true
		}
		s.mu.Lock()
		if s.sessions == nil {
			s.sessions = make(map[string]*radiusSession)
		}
		s.sessions[sessionID] = &radiusSession{
			email:     clientIdentity,
			ip:        ip,
			protocol:  protocol,
			inboundId: inbound.Id,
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
		if err := db.Where("ip = ? AND protocol = ?", ip, protocol).First(&owner).Error; err != nil {
			// Preserve legacy interim handling for un-migrated sessions.
			return false
		}
		email := s.lookupEmailInInbound(protocol, owner.GroupID, username)
		if email == "" {
			email = username
		}
		if !strings.EqualFold(email, owner.ClientIdentity) {
			logger.Warningf("RADIUS(%s Stage D): acct-interim identity mismatch user=%q owner=%q ip=%s (ignored)",
				protocol, username, owner.ClientIdentity, ip)
			return true
		}
		if sessionID != "" {
			if _, _, err := database.BindNftQuotaAuthSessionAlias(
				db, protocol, owner.GroupID, owner.NASIdentity, sessionID, owner.SessionKey, time.Now(),
			); err != nil {
				logger.Warningf("RADIUS(%s Stage D): interim bind alias session=%s key=%s failed: %v", protocol, sessionID, owner.SessionKey, err)
			}
		}
		return true

	case rfc2866.AcctStatusType_Value_Stop:
		s.localReconcileMu.Lock()
		defer s.localReconcileMu.Unlock()

		var alias model.NftQuotaSessionAlias
		aliasFound := false
		if sessionID != "" && db.Migrator().HasTable(&model.NftQuotaSessionAlias{}) {
			if err := db.Where("protocol = ? AND daemon_session_id = ?", protocol, sessionID).
				Order("id DESC").First(&alias).Error; err == nil {
				aliasFound = true
			}
		}

		var owner model.RadiusAllocationOwner
		ownerFound := false
		if ip != "" {
			if err := db.Where("ip = ? AND protocol = ?", ip, protocol).First(&owner).Error; err == nil {
				ownerFound = true
			}
		} else if aliasFound {
			if err := db.Where("session_key = ? AND protocol = ?", alias.SessionKey, protocol).First(&owner).Error; err == nil {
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
			logger.Infof("RADIUS(%s Stage D): stale acct-stop ignored session=%s aliasKey=%s", protocol, sessionID, alias.SessionKey)
			return true
		}
		if !aliasFound && ownerFound {
			email := s.lookupEmailInInbound(protocol, owner.GroupID, username)
			if email == "" {
				email = username
			}
			if !strings.EqualFold(email, owner.ClientIdentity) {
				logger.Warningf("RADIUS(%s Stage D): acct-stop without alias identity mismatch user=%q owner=%q ip=%s (ignored)",
					protocol, username, owner.ClientIdentity, ip)
				return true
			}
		}

		if err := s.retirePPPStageDOwner(context.Background(), owner); err != nil {
			logger.Warningf("RADIUS(%s Stage D): acct-stop retire failed session=%s key=%s ip=%s: %v",
				protocol, sessionID, owner.SessionKey, owner.IP, err)
		}
		return true
	}

	return false
}
