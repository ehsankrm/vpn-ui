//go:build linux

package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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

func randomStageDToken(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b[:]), nil
}

func (s *RadiusService) stageDCoordinator(ctx context.Context, db *gorm.DB) (*NftQuotaSessionCoordinator, string, error) {
	if s.stageDCoordinatorFn != nil {
		return s.stageDCoordinatorFn(ctx, db)
	}
	_, gen, err := PrepareLocalNftQuotaGeneration(ctx, db, nil, "", time.Now())
	if err != nil {
		return nil, "", err
	}
	coord, err := NewNftQuotaSessionCoordinator(db, gen.GenerationKey, "", &NftService{})
	if err != nil {
		return nil, "", err
	}
	return coord, gen.GenerationKey, nil
}

func (s *RadiusService) stageDRetirementOps(db *gorm.DB, generationKey string) *LocalRadiusRetirementOperations {
	if s.stageDRetirementOpsFn != nil {
		return s.stageDRetirementOpsFn(db, generationKey)
	}
	return &LocalRadiusRetirementOperations{
		DB:          db,
		RuleManager: &NftService{},
	}
}

func (s *RadiusService) runStageDCollector(ctx context.Context, db *gorm.DB, generationKey string) error {
	if s.stageDCollectorFn != nil {
		return s.stageDCollectorFn(ctx, db, generationKey)
	}
	return RunLocalNftQuotaCollectorOnce(ctx, db, generationKey)
}

func (s *RadiusService) resolveIkev2AuthInboundAndIdentity(db *gorm.DB, inboundId int, username string) (model.Inbound, string, error) {
	var inbound model.Inbound
	if inboundId > 0 {
		if err := db.First(&inbound, inboundId).Error; err != nil {
			return inbound, "", fmt.Errorf("inbound %d not found: %w", inboundId, err)
		}
	} else {
		ib, err := s.findClientInbound("ikev2", username)
		if err != nil {
			return inbound, "", err
		}
		inbound = *ib
	}
	if !inbound.Enable {
		return inbound, "", fmt.Errorf("inbound %d disabled", inbound.Id)
	}
	proto := string(inbound.Protocol)
	if proto != "ikev2" && proto != "ipsec" {
		return inbound, "", fmt.Errorf("inbound %d protocol mismatch: %s", inbound.Id, inbound.Protocol)
	}
	if proto == "ikev2" {
		if mode := ikev2AuthMode(&inbound); mode != "eap-mschapv2" {
			return inbound, "", fmt.Errorf("%w: ikev2 inbound %d authMode %s cannot use RADIUS/Stage D", ErrRadiusRetirementUnsupportedProtocol, inbound.Id, mode)
		}
	} else {
		if st, err := (&IpsecService{}).parseSettings(&inbound); err == nil && st.authMode() == "psk" {
			return inbound, "", fmt.Errorf("%w: ipsec inbound %d authMode %s cannot use RADIUS/Stage D", ErrRadiusRetirementUnsupportedProtocol, inbound.Id, st.authMode())
		}
	}

	var parsed struct {
		Clients []struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"clients"`
	}
	if err := json.Unmarshal([]byte(inbound.Settings), &parsed); err != nil {
		return inbound, "", err
	}
	for _, c := range parsed.Clients {
		if c.ID == username || c.Email == username {
			if strings.TrimSpace(c.Email) != "" {
				return inbound, strings.TrimSpace(c.Email), nil
			}
			return inbound, username, nil
		}
	}
	return inbound, "", fmt.Errorf("client %q not found in ikev2 inbound %d", username, inbound.Id)
}

// attachAndCommitIkev2StageD executes the Stage D allocation saga for an
// authenticated IKEv2 EAP-MSCHAPv2 session. On any failure before Commit, it
// compensates by releasing any attached NftQuota session and aborting the
// prepared transaction (fail-closed).
func (s *RadiusService) attachAndCommitIkev2StageD(inboundId int, username, ip string) error {
	db := s.effectiveDB()
	if db == nil {
		return errors.New("ikev2 stage D: database unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	inbound, clientIdentity, err := s.resolveIkev2AuthInboundAndIdentity(db, inboundId, username)
	if err != nil {
		return err
	}

	coord, generationKey, err := s.stageDCoordinator(ctx, db)
	if err != nil {
		return fmt.Errorf("ikev2 stage D coordinator: %w", err)
	}

	token, err := randomStageDToken("ikev2tok")
	if err != nil {
		return err
	}
	newSessionKey, err := randomStageDToken("ikev2sess")
	if err != nil {
		return err
	}

	var priorSessionKey string
	var priorOwnerVersion uint64
	var existingOwner model.RadiusAllocationOwner
	ownerErr := db.WithContext(ctx).Where("ip = ?", ip).First(&existingOwner).Error
	if ownerErr == nil {
		priorSessionKey = existingOwner.SessionKey
		priorOwnerVersion = existingOwner.Version
	} else if !errors.Is(ownerErr, gorm.ErrRecordNotFound) {
		return ownerErr
	}

	now := time.Now()
	proto := string(inbound.Protocol)
	nasIdentity := fmt.Sprintf("%s-%d", proto, inbound.Id)
	txRow, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken:  token,
		NewSessionKey:     newSessionKey,
		Protocol:          proto,
		GroupID:           inbound.Id,
		NASIdentity:       nasIdentity,
		ClientIdentity:    clientIdentity,
		MatchIP:           ip,
		PriorSessionKey:   priorSessionKey,
		PriorOwnerVersion: priorOwnerVersion,
		Now:               now,
	})
	if err != nil {
		return err
	}

	attached := false
	priorProgressed := false
	compensate := func(origErr error) error {
		return compensateStageDAllocation(db, coord, token, newSessionKey, attached, priorProgressed, origErr)
	}

	if priorSessionKey != "" {
		ops := s.stageDRetirementOps(db, generationKey)
		intent := model.RadiusRetirementIntent{
			IntentKey:          token + "-retire",
			VictimSessionKey:   priorSessionKey,
			VictimOwnerVersion: priorOwnerVersion,
			VictimIP:           ip,
			Protocol:           existingOwner.Protocol,
			GroupID:            existingOwner.GroupID,
			NASIdentity:        existingOwner.NASIdentity,
			ClientIdentity:     existingOwner.ClientIdentity,
			CounterGeneration:  generationKey,
			CreatedAt:          txRow.CreatedAt,
		}
		termCtx, termCancel := context.WithTimeout(ctx, 4*time.Second)
		termErr := ops.TerminateTunnel(termCtx, intent, token+"-term")
		termCancel()
		if termErr != nil {
			return compensate(fmt.Errorf("%s stage D prior terminate: %w", proto, termErr))
		}
		priorProgressed = true
		if err := database.MarkRadiusAllocationStep(db, token, "tunnel_termination", time.Now()); err != nil {
			return compensate(err)
		}
		intent.TunnelTerminationState = "completed"
		intent.TunnelTerminatedAt = time.Now().Unix()

		if err := ops.FoldTraffic(ctx, intent, token+"-fold"); err != nil {
			return compensate(fmt.Errorf("%s stage D prior fold: %w", proto, err))
		}
		if err := database.MarkRadiusAllocationStep(db, token, "traffic_fold", time.Now()); err != nil {
			return compensate(err)
		}
	}

	_, err = coord.Attach(ctx, proto, ip, clientIdentity, inbound.Id, newSessionKey)
	if err != nil {
		// Attach may have persisted the binding session before Reconcile failed; Release is idempotent.
		attached = true
		return compensate(fmt.Errorf("ikev2 stage D attach: %w", err))
	}
	attached = true

	if err := database.MarkRadiusAllocationStep(db, token, "kernel_rules_replace", time.Now()); err != nil {
		return compensate(err)
	}
	if _, err := database.CommitRadiusAllocation(db, token, time.Now()); err != nil {
		return compensate(err)
	}
	return nil
}

// compensateStageDAllocation rolls back a failed pre-commit Stage D allocation
// fail-closed:
//   - If a binding may have been attached, coord.Release (including Reconcile) must
//     succeed before AbortRadiusAllocation is allowed; otherwise the transaction stays
//     'prepared' (keeping IsIPDurablyFenced=true) and both errors are joined.
//   - If prior session retirement already progressed (tunnel terminated or traffic
//     folded), AbortRadiusAllocation is skipped so the prior retirement state is not
//     discarded and the IP stays fenced for recovery.
func compensateStageDAllocation(
	db *gorm.DB,
	coord *NftQuotaSessionCoordinator,
	token string,
	newSessionKey string,
	attached bool,
	priorProgressed bool,
	origErr error,
) error {
	if attached && coord != nil {
		compCtx, compCancel := context.WithTimeout(context.Background(), 10*time.Second)
		relErr := coord.Release(compCtx, newSessionKey)
		compCancel()
		if relErr != nil {
			return errors.Join(origErr, fmt.Errorf("stage D compensation release/reconcile failed (IP remains fenced): %w", relErr))
		}
	}
	if priorProgressed {
		return errors.Join(origErr, errors.New("stage D compensation kept transaction prepared/fenced because prior session retirement already progressed"))
	}
	if abortErr := database.AbortRadiusAllocation(db, token, time.Now()); abortErr != nil {
		return errors.Join(origErr, fmt.Errorf("stage D compensation abort failed (IP remains fenced): %w", abortErr))
	}
	return origErr
}

func (s *RadiusService) handleIkev2StageDAcct(
	statusType rfc2866.AcctStatusType,
	sessionID string,
	username string,
	framedIP net.IP,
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
	case rfc2866.AcctStatusType_Value_Start, rfc2866.AcctStatusType_Value_InterimUpdate:
		if ip == "" {
			return false
		}
		var owner model.RadiusAllocationOwner
		if err := db.Where("ip = ? AND protocol IN ?", ip, []string{"ikev2", "ipsec"}).First(&owner).Error; err != nil {
			return false
		}
		email := s.lookupEmailInInbound(owner.Protocol, owner.GroupID, username)
		if email == "" {
			email = username
		}
		if !strings.EqualFold(email, owner.ClientIdentity) {
			logger.Warningf("RADIUS(IKEv2/IPsec Stage D): acct %v identity mismatch user=%q resolved=%q owner=%q ip=%s (ignored)",
				statusType, username, email, owner.ClientIdentity, ip)
			return true
		}
		if sessionID != "" {
			if _, _, err := database.BindNftQuotaAuthSessionAlias(
				db, owner.Protocol, owner.GroupID, owner.NASIdentity, sessionID, owner.SessionKey, time.Now(),
			); err != nil {
				logger.Warningf("RADIUS(IKEv2/IPsec Stage D): bind alias session=%s key=%s failed: %v", sessionID, owner.SessionKey, err)
			}
		}
		if statusType == rfc2866.AcctStatusType_Value_Start {
			s.mu.Lock()
			if s.sessions == nil {
				s.sessions = make(map[string]*radiusSession)
			}
			if _, exists := s.sessions[sessionID]; !exists && sessionID != "" {
				s.sessions[sessionID] = &radiusSession{
					email:     owner.ClientIdentity,
					ip:        ip,
					protocol:  owner.Protocol,
					inboundId: owner.GroupID,
					started:   time.Now(),
					sourceIP:  sourceIP,
					observed:  true,
				}
			}
			delete(s.pending, ip)
			s.mu.Unlock()
		}
		return true

	case rfc2866.AcctStatusType_Value_Stop:
		// First check daemon alias to see which Stage D session this Acct-Stop belongs to.
		var alias model.NftQuotaSessionAlias
		aliasFound := false
		if sessionID != "" && db.Migrator().HasTable(&model.NftQuotaSessionAlias{}) {
			err := db.Where("protocol IN ? AND daemon_session_id = ?", []string{"ikev2", "ipsec"}, sessionID).
				Order("id DESC").First(&alias).Error
			if err == nil {
				aliasFound = true
			}
		}

		s.mu.Lock()
		sess, ok := s.sessions[sessionID]
		if ok {
			if ip == "" {
				ip = sess.ip
			}
			delete(s.sessions, sessionID)
			sess.activity.invalidateTunnel()
		}
		s.mu.Unlock()

		var owner model.RadiusAllocationOwner
		ownerFound := false
		if ip != "" {
			if err := db.Where("ip = ? AND protocol IN ?", ip, []string{"ikev2", "ipsec"}).First(&owner).Error; err == nil {
				ownerFound = true
			}
		} else if aliasFound {
			if err := db.Where("session_key = ? AND protocol IN ?", alias.SessionKey, []string{"ikev2", "ipsec"}).First(&owner).Error; err == nil {
				ownerFound = true
				ip = owner.IP
			}
		}

		if !aliasFound && !ownerFound {
			return false
		}
		if aliasFound && (!ownerFound || owner.SessionKey != alias.SessionKey) {
			// Stale Acct-Stop for an already-retired or replaced session: never touch the new owner.
			logger.Infof("RADIUS(IKEv2/IPsec Stage D): stale acct-stop ignored session=%s aliasKey=%s", sessionID, alias.SessionKey)
			return true
		}
		if !aliasFound && ownerFound {
			email := s.lookupEmailInInbound(owner.Protocol, owner.GroupID, username)
			if email == "" {
				email = username
			}
			if !strings.EqualFold(email, owner.ClientIdentity) {
				logger.Warningf("RADIUS(IKEv2 Stage D): acct-stop without alias identity mismatch user=%q owner=%q ip=%s (ignored)",
					username, owner.ClientIdentity, ip)
				return true
			}
		}

		if err := s.retireIkev2StageDOwner(context.Background(), owner); err != nil {
			logger.Warningf("RADIUS(IKEv2 Stage D): acct-stop retire failed session=%s key=%s ip=%s: %v", sessionID, owner.SessionKey, owner.IP, err)
		}
		return true
	}

	return false
}

func (s *RadiusService) retireIkev2StageDOwner(ctx context.Context, owner model.RadiusAllocationOwner) error {
	db := s.effectiveDB()
	if db == nil {
		return errors.New("ikev2 stage D retire: database unavailable")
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
		return fmt.Errorf("ikev2 stage D final collect: %w", err)
	}
	if err := coord.ReleaseAuthenticated(ctx, owner.SessionKey); err != nil {
		return fmt.Errorf("ikev2 stage D release: %w", err)
	}
	res := db.WithContext(ctx).
		Where("ip = ? AND session_key = ? AND version = ?", owner.IP, owner.SessionKey, owner.Version).
		Delete(&model.RadiusAllocationOwner{})
	if res.Error != nil {
		return res.Error
	}
	return nil
}

func (s *RadiusService) retireStaleIkev2StageDIP(ip string) error {
	db := s.effectiveDB()
	if db == nil || !db.Migrator().HasTable(&model.RadiusAllocationOwner{}) {
		return nil
	}
	var owner model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", ip, "ikev2").First(&owner).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	return s.retireIkev2StageDOwner(context.Background(), owner)
}
