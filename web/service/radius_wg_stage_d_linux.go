//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/service/rbridge"
)

func isWgStageDProtocol(protocol string) bool {
	return protocol == "wg-c" || protocol == "awg"
}

func canonicalWgMatchIP(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if addr, err := netip.ParseAddr(value); err == nil && addr.Is4() {
		return addr.String(), true
	}
	if prefix, err := netip.ParsePrefix(value); err == nil && prefix.Addr().Is4() {
		return prefix.Masked().String(), true
	}
	return "", false
}

func validWgDeviceKey(deviceKey string) bool {
	iface, pk, ok := strings.Cut(strings.TrimSpace(deviceKey), "|")
	return ok && strings.TrimSpace(iface) != "" && strings.TrimSpace(pk) != ""
}

// reconcileWgStageDSessions synchronizes live WireGuard ("wg-c") and AmneziaWG
// ("awg") peers against Stage D (Prepare -> Attach -> Commit -> Collect ->
// Release). Peer identity is anchored to DeviceKey ("<iface>|<pubkey>") via
// NftQuotaSessionAlias so IP reuse, peer replacement, IP change, or group
// change never mixes lifetimes or double-counts traffic.
func (s *RadiusService) reconcileWgStageDSessions(protocol string, desired map[string]rbridge.Reconciled) bool {
	if !isWgStageDProtocol(protocol) {
		return false
	}
	db := s.effectiveDB()
	if db == nil || !db.Migrator().HasTable(&model.RadiusAllocationOwner{}) {
		return false
	}

	s.localReconcileMu.Lock()
	defer s.localReconcileMu.Unlock()

	// 1. Drain any leftover legacy "cp:<proto>:" sessions durably before Stage D
	// takes over, preventing dual counting during Legacy -> Stage D migration.
	legacyDrainFailed := s.drainLegacySessionsDurably(protocol, "", "cp:"+protocol+":")

	// Canonicalize desired map by MatchIP and validate Peer PublicKey (DeviceKey).
	canonDesired := make(map[string]rbridge.Reconciled, len(desired))
	for rawIP, want := range desired {
		ip, ok := canonicalWgMatchIP(rawIP)
		if !ok || want.Email == "" || want.InboundID <= 0 {
			continue
		}
		if !validWgDeviceKey(want.DeviceKey) {
			logger.Warningf("RADIUS(%s Stage D): skipping peer on %s without valid PublicKey DeviceKey=%q", protocol, ip, want.DeviceKey)
			continue
		}
		canonDesired[ip] = want
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var owners []model.RadiusAllocationOwner
	if err := db.WithContext(ctx).Where("protocol = ?", protocol).Find(&owners).Error; err != nil {
		logger.Warningf("RADIUS(%s Stage D): load owners: %v", protocol, err)
		return true
	}

	alreadyActive := make(map[string]bool)
	retireFailed := make(map[string]bool)
	var toRetire []model.RadiusAllocationOwner

	for _, owner := range owners {
		var alias model.NftQuotaSessionAlias
		aliasFound := false
		if db.Migrator().HasTable(&model.NftQuotaSessionAlias{}) {
			if err := db.WithContext(ctx).
				Where("protocol = ? AND group_id = ? AND nas_identity = ? AND session_key = ? AND state = ?",
					protocol, owner.GroupID, owner.NASIdentity, owner.SessionKey, "active").
				Order("id DESC").First(&alias).Error; err == nil {
				aliasFound = true
			}
		}

		want, ok := canonDesired[owner.IP]
		sameLifetime := ok &&
			strings.EqualFold(owner.ClientIdentity, want.Email) &&
			owner.GroupID == want.InboundID &&
			(!aliasFound || alias.DaemonSessionID == want.DeviceKey)

		if sameLifetime {
			if !aliasFound {
				if _, _, err := database.BindNftQuotaAuthSessionAlias(
					db, protocol, owner.GroupID, owner.NASIdentity, want.DeviceKey, owner.SessionKey, time.Now(),
				); err != nil {
					logger.Warningf("RADIUS(%s Stage D): bind missing alias key=%s: %v", protocol, owner.SessionKey, err)
				}
			}
			alreadyActive[owner.IP] = true
			continue
		}
		toRetire = append(toRetire, owner)
	}

	if len(toRetire) > 0 {
		if _, generationKey, err := s.stageDCoordinator(ctx, db); err != nil {
			logger.Warningf("RADIUS(%s Stage D): coordinator for retire failed (fenced): %v", protocol, err)
			for _, owner := range toRetire {
				retireFailed[owner.IP] = true
			}
		} else if err := s.runStageDCollector(ctx, db, generationKey); err != nil && !errors.Is(err, ErrNftQuotaNoTraffic) {
			logger.Warningf("RADIUS(%s Stage D): final collect before retire failed (fenced): %v", protocol, err)
			for _, owner := range toRetire {
				retireFailed[owner.IP] = true
			}
		} else {
			for _, owner := range toRetire {
				if err := s.releaseWgStageDOwner(ctx, owner); err != nil {
					logger.Warningf("RADIUS(%s Stage D): release owner ip=%s key=%s failed (fenced): %v", protocol, owner.IP, owner.SessionKey, err)
					retireFailed[owner.IP] = true
				}
			}
		}
	}

	for ip, want := range canonDesired {
		if alreadyActive[ip] || retireFailed[ip] || legacyDrainFailed[ip] != nil {
			continue
		}
		fenced, reason, err := database.IsIPDurablyFenced(db, ip)
		if err != nil || fenced {
			logger.Warningf("RADIUS(%s Stage D): ip=%s durably fenced (%s, err=%v), skipping attach", protocol, ip, reason, err)
			continue
		}
		if err := s.attachAndCommitWgStageD(ctx, protocol, want.InboundID, want.Email, ip, want.DeviceKey); err != nil {
			logger.Warningf("RADIUS(%s Stage D): attach/commit ip=%s peer=%s failed: %v", protocol, ip, want.DeviceKey, err)
		}
	}

	return true
}

func (s *RadiusService) attachAndCommitWgStageD(
	ctx context.Context,
	protocol string,
	inboundID int,
	clientIdentity string,
	matchIP string,
	deviceKey string,
) error {
	db := s.effectiveDB()
	if db == nil {
		return errors.New("wg stage D: database unavailable")
	}
	coord, _, err := s.stageDCoordinator(ctx, db)
	if err != nil {
		return fmt.Errorf("wg stage D coordinator: %w", err)
	}

	prefix := strings.ReplaceAll(protocol, "-", "")
	token, err := randomStageDToken(prefix + "tok")
	if err != nil {
		return err
	}
	newSessionKey, err := randomStageDToken(prefix + "sess")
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
		MatchIP:          matchIP,
		Now:              now,
	}); err != nil {
		return err
	}

	attached := false
	compensate := func(origErr error) error {
		return compensateStageDAllocation(db, coord, token, newSessionKey, attached, false, origErr)
	}

	if _, err := coord.Attach(ctx, protocol, matchIP, clientIdentity, inboundID, newSessionKey); err != nil {
		attached = true
		return compensate(fmt.Errorf("wg stage D attach: %w", err))
	}
	attached = true

	if err := database.MarkRadiusAllocationStep(db, token, "kernel_rules_replace", time.Now()); err != nil {
		return compensate(err)
	}
	if _, err := database.CommitRadiusAllocation(db, token, time.Now()); err != nil {
		return compensate(err)
	}
	if _, _, err := database.BindNftQuotaAuthSessionAlias(
		db, protocol, inboundID, nasIdentity, deviceKey, newSessionKey, time.Now(),
	); err != nil {
		// Commit succeeded; log warning and let next reconcile retry alias binding.
		logger.Warningf("RADIUS(%s Stage D): post-commit bind alias failed key=%s: %v", protocol, newSessionKey, err)
	}
	return nil
}

func (s *RadiusService) releaseWgStageDOwner(ctx context.Context, owner model.RadiusAllocationOwner) error {
	db := s.effectiveDB()
	if db == nil {
		return errors.New("wg stage D release: database unavailable")
	}
	coord, _, err := s.stageDCoordinator(ctx, db)
	if err != nil {
		return err
	}
	if err := coord.ReleaseAuthenticated(ctx, owner.SessionKey); err != nil {
		return fmt.Errorf("wg stage D release: %w", err)
	}
	return db.WithContext(ctx).
		Where("ip = ? AND session_key = ? AND version = ?", owner.IP, owner.SessionKey, owner.Version).
		Delete(&model.RadiusAllocationOwner{}).Error
}
