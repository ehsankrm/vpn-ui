//go:build linux

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var (
	// ErrRadiusRetirementUnsupportedProtocol indicates a protocol whose exact
	// per-session tunnel termination and liveness proof are not implemented.
	ErrRadiusRetirementUnsupportedProtocol = errors.New("radius retirement: unsupported protocol for tunnel termination")
	// ErrRadiusRetirementGenerationUnavailable indicates the counter generation is
	// missing or not open, so final traffic cannot be folded safely.
	ErrRadiusRetirementGenerationUnavailable = errors.New("radius retirement: counter generation unavailable or not open")
	// ErrRadiusRetirementAmbiguousSession indicates daemon state could not
	// unambiguously identify the victim session without risking a newcomer tunnel.
	ErrRadiusRetirementAmbiguousSession = errors.New("radius retirement: ambiguous tunnel session identity")
)

// RadiusTunnelTerminator disconnects one retired tunnel and proves it can no
// longer emit packets for intent.VictimIP before returning nil.
type RadiusTunnelTerminator interface {
	TerminateTunnel(ctx context.Context, intent model.RadiusRetirementIntent, idempotencyKey string) error
}

// LocalRadiusRetirementOperations implements RadiusRetirementOperations against
// SQLite, LinuxNftQuotaSnapshotReader, NftQuotaSessionCoordinator, and provable
// protocol tunnel-termination adapters.
type LocalRadiusRetirementOperations struct {
	DB          *gorm.DB
	LockPath    string
	Reader      NftQuotaSnapshotReader
	Mapper      database.CollectorEventMapper
	RuleManager NftQuotaRuleManager
	Terminator  RadiusTunnelTerminator
	Now         func() time.Time
}

const (
	localRadiusRetirementWorkerID         = "panel-local-retirement"
	localRadiusRetirementLease            = 60 * time.Second
	localRadiusRetirementRetryDelay       = 30 * time.Second
	localRadiusRetirementMaxRetryDelay    = 30 * time.Minute
	localRadiusRetirementMaxCycleFailures = 20
)

// NewLocalRadiusRetirementWorker constructs the production local retirement
// worker sharing the default host lifecycle/reconcile lock path.
func NewLocalRadiusRetirementWorker(db *gorm.DB) (*RadiusRetirementWorker, error) {
	return NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB:               db,
		WorkerID:         localRadiusRetirementWorkerID,
		Lease:            localRadiusRetirementLease,
		RetryDelay:       localRadiusRetirementRetryDelay,
		MaxRetryDelay:    localRadiusRetirementMaxRetryDelay,
		MaxCycleFailures: localRadiusRetirementMaxCycleFailures,
		Operations:       &LocalRadiusRetirementOperations{DB: db},
	})
}

func (o *LocalRadiusRetirementOperations) now() time.Time {
	if o != nil && o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o *LocalRadiusRetirementOperations) validateBase(ctx context.Context) error {
	if o == nil || o.DB == nil {
		return errors.New("radius retirement operations: database is required")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (o *LocalRadiusRetirementOperations) coordinatorForGeneration(generationKey string) (*NftQuotaSessionCoordinator, NftQuotaSnapshotReader, error) {
	generationKey = strings.TrimSpace(generationKey)
	if generationKey == "" {
		return nil, nil, ErrRadiusRetirementGenerationUnavailable
	}
	ruleManager := o.RuleManager
	if ruleManager == nil {
		ruleManager = &NftService{}
	}
	coordinator, err := NewNftQuotaSessionCoordinator(o.DB, generationKey, o.LockPath, ruleManager)
	if err != nil {
		return nil, nil, err
	}
	reader := o.Reader
	if reader == nil {
		reader = &LinuxNftQuotaSnapshotReader{
			Registry: &GormNftQuotaBindingRegistry{
				DB:             o.DB,
				GenerationKey:  generationKey,
				IncludePending: true,
			},
		}
	}
	coordinator.snapshotReader = reader
	return coordinator, reader, nil
}

// TerminateTunnel verifies intent ownership state in SQLite, disconnects only
// the unambiguously matched victim session for supported protocols, and verifies
// that exact session is gone. Protocols without exact per-session identity and
// liveness proof (L2TP, PPTP, SSTP, OpenVPN, WireGuard, AmneziaWG) fail closed.
func (o *LocalRadiusRetirementOperations) TerminateTunnel(
	ctx context.Context,
	intent model.RadiusRetirementIntent,
	idempotencyKey string,
) error {
	if err := o.validateBase(ctx); err != nil {
		return err
	}
	if intent.TunnelTerminationState == "completed" {
		return nil
	}
	if intent.Id > 0 {
		var currentIntent model.RadiusRetirementIntent
		if err := o.DB.WithContext(ctx).Where("id = ?", intent.Id).First(&currentIntent).Error; err != nil {
			return err
		}
		if currentIntent.TunnelTerminationState == "completed" {
			return nil
		}
		intent = currentIntent
	}
	if strings.TrimSpace(intent.VictimIP) == "" || strings.TrimSpace(intent.Protocol) == "" ||
		strings.TrimSpace(intent.VictimSessionKey) == "" || strings.TrimSpace(intent.ClientIdentity) == "" {
		return database.ErrRadiusAllocationInput
	}
	if strings.TrimSpace(intent.CounterGeneration) == "" {
		return ErrRadiusRetirementGenerationUnavailable
	}
	if strings.EqualFold(strings.TrimSpace(intent.Protocol), "ikev2") && intent.GroupID > 0 && o.DB.Migrator().HasTable(&model.Inbound{}) {
		var inbound model.Inbound
		if err := o.DB.WithContext(ctx).First(&inbound, intent.GroupID).Error; err == nil && string(inbound.Protocol) == "ikev2" {
			if mode := ikev2AuthMode(&inbound); mode != "eap-mschapv2" {
				return fmt.Errorf("%w: ikev2 inbound %d authMode %s", ErrRadiusRetirementUnsupportedProtocol, intent.GroupID, mode)
			}
		}
	}

	coordinator, _, err := o.coordinatorForGeneration(intent.CounterGeneration)
	if err != nil {
		return err
	}
	return coordinator.withLifecycleLock(ctx, func() error {
		ipOwnedByNewer, sameClientReconnected, victimReleased, victimActive, err := o.inspectIPOwnershipTransition(ctx, intent)
		if err != nil {
			return err
		}
		// If DB already recorded the victim session as released and a new owner
		// holds the IP, never issue a daemon disconnect.
		if victimReleased && ipOwnedByNewer {
			return nil
		}
		// If a newer owner holds the IP in DB and we have no active DB record of
		// the victim session (nor a released record), ownership state is ambiguous.
		if ipOwnedByNewer && !victimReleased && !victimActive {
			return fmt.Errorf("%w: IP %s owned by newer session while victim %q has no DB session record",
				ErrRadiusRetirementAmbiguousSession, intent.VictimIP, intent.VictimSessionKey)
		}

		terminator := o.Terminator
		if terminator == nil {
			terminator = &productionRadiusTunnelTerminator{
				now:                   o.now,
				ipOwnedByNewer:        ipOwnedByNewer,
				sameClientReconnected: sameClientReconnected,
			}
		} else if pt, ok := terminator.(*productionRadiusTunnelTerminator); ok {
			pt.ipOwnedByNewer = ipOwnedByNewer
			pt.sameClientReconnected = sameClientReconnected
			if pt.now == nil {
				pt.now = o.now
			}
		}
		return terminator.TerminateTunnel(ctx, intent, idempotencyKey)
	})
}

func (o *LocalRadiusRetirementOperations) inspectIPOwnershipTransition(
	ctx context.Context,
	intent model.RadiusRetirementIntent,
) (ipOwnedByNewer bool, sameClientReconnected bool, victimReleased bool, victimActive bool, err error) {
	if strings.TrimSpace(intent.CounterGeneration) == "" {
		return false, false, false, false, ErrRadiusRetirementGenerationUnavailable
	}

	// 1. Check generation-scoped binding session for VictimSessionKey.
	type bindingSessionRow struct {
		SessionState   string
		ClientIdentity string
		GroupID        int
		MatchIP        string
		Protocol       string
	}
	var bsRows []bindingSessionRow
	var bsRow bindingSessionRow
	bsFound := false
	bsErr := o.DB.WithContext(ctx).
		Table("nft_quota_binding_sessions AS s").
		Select("s.state AS session_state, b.client_identity, b.group_id, b.match_ip, b.protocol").
		Joins("JOIN nft_quota_bindings AS b ON b.id = s.binding_id").
		Where("b.generation_key = ? AND s.session_key = ?", intent.CounterGeneration, intent.VictimSessionKey).
		Find(&bsRows).Error
	if bsErr != nil {
		return false, false, false, false, fmt.Errorf("radius retirement: inspect binding session %q: %w", intent.VictimSessionKey, bsErr)
	}
	if len(bsRows) > 1 {
		return false, false, false, false, fmt.Errorf("%w: %d binding sessions match %q in generation %q",
			ErrRadiusRetirementAmbiguousSession, len(bsRows), intent.VictimSessionKey, intent.CounterGeneration)
	}
	if len(bsRows) == 1 {
		bsFound = true
		bsRow = bsRows[0]
		if !strings.EqualFold(bsRow.ClientIdentity, intent.ClientIdentity) ||
			bsRow.GroupID != intent.GroupID ||
			bsRow.MatchIP != intent.VictimIP ||
			!strings.EqualFold(bsRow.Protocol, intent.Protocol) {
			return false, false, false, false, fmt.Errorf("%w: binding session %q metadata mismatches intent",
				ErrRadiusRetirementAmbiguousSession, intent.VictimSessionKey)
		}
	}

	// 2. Check authenticated session for VictimSessionKey and verify metadata.
	var victimAuths []model.NftQuotaAuthSession
	var victimAuth model.NftQuotaAuthSession
	authFound := false
	if authErr := o.DB.WithContext(ctx).
		Where("session_key = ?", intent.VictimSessionKey).
		Find(&victimAuths).Error; authErr != nil {
		return false, false, false, false, fmt.Errorf("radius retirement: inspect victim auth session %q: %w", intent.VictimSessionKey, authErr)
	}
	if len(victimAuths) > 1 {
		return false, false, false, false, fmt.Errorf("%w: %d auth sessions match %q",
			ErrRadiusRetirementAmbiguousSession, len(victimAuths), intent.VictimSessionKey)
	}
	if len(victimAuths) == 1 {
		authFound = true
		victimAuth = victimAuths[0]
		if !strings.EqualFold(victimAuth.ClientIdentity, intent.ClientIdentity) ||
			victimAuth.GroupID != intent.GroupID ||
			victimAuth.MatchIP != intent.VictimIP ||
			!strings.EqualFold(victimAuth.Protocol, intent.Protocol) {
			return false, false, false, false, fmt.Errorf("%w: auth session %q metadata mismatches intent",
				ErrRadiusRetirementAmbiguousSession, intent.VictimSessionKey)
		}
	}

	// Reconcile state across both tables: only "active" and "released" are valid.
	if bsFound && bsRow.SessionState != "active" && bsRow.SessionState != "released" {
		return false, false, false, false, fmt.Errorf("%w: unsupported binding session state %q", ErrRadiusRetirementAmbiguousSession, bsRow.SessionState)
	}
	if authFound && victimAuth.State != "active" && victimAuth.State != "released" {
		return false, false, false, false, fmt.Errorf("%w: unsupported auth session state %q", ErrRadiusRetirementAmbiguousSession, victimAuth.State)
	}
	if bsFound && bsRow.SessionState == "active" && authFound && victimAuth.State == "released" {
		return false, false, false, false, fmt.Errorf("%w: inconsistent active binding session with released auth session", ErrRadiusRetirementAmbiguousSession)
	}

	if bsFound {
		if bsRow.SessionState == "released" && (!authFound || victimAuth.State == "released") {
			victimReleased = true
		} else if bsRow.SessionState == "active" || (authFound && victimAuth.State == "active") {
			victimActive = true
		}
	} else if authFound {
		if victimAuth.State == "released" {
			victimReleased = true
		} else if victimAuth.State == "active" {
			victimActive = true
		}
	}

	var activeBindings []model.NftQuotaBinding
	if err := o.DB.WithContext(ctx).
		Where("generation_key = ? AND match_ip = ? AND state = ?", intent.CounterGeneration, intent.VictimIP, "active").
		Find(&activeBindings).Error; err != nil {
		return false, false, false, false, fmt.Errorf("radius retirement: inspect active bindings for %s: %w", intent.VictimIP, err)
	}
	for _, b := range activeBindings {
		var activeSess []model.NftQuotaBindingSession
		if err := o.DB.WithContext(ctx).
			Where("binding_id = ? AND state = ?", b.Id, "active").
			Find(&activeSess).Error; err != nil {
			return false, false, false, false, fmt.Errorf("radius retirement: inspect binding sessions for %s: %w", intent.VictimIP, err)
		}
		for _, s := range activeSess {
			if s.SessionKey != intent.VictimSessionKey {
				ipOwnedByNewer = true
				if strings.EqualFold(b.ClientIdentity, intent.ClientIdentity) {
					sameClientReconnected = true
				}
			}
		}
	}
	var activeAuths []model.NftQuotaAuthSession
	if err := o.DB.WithContext(ctx).
		Where("match_ip = ? AND state = ?", intent.VictimIP, "active").
		Find(&activeAuths).Error; err != nil {
		return false, false, false, false, fmt.Errorf("radius retirement: inspect active auth sessions for %s: %w", intent.VictimIP, err)
	}
	for _, a := range activeAuths {
		if a.SessionKey != intent.VictimSessionKey {
			ipOwnedByNewer = true
			if strings.EqualFold(a.ClientIdentity, intent.ClientIdentity) {
				sameClientReconnected = true
			}
		}
	}
	return ipOwnedByNewer, sameClientReconnected, victimReleased, victimActive, nil
}

// FoldTraffic samples the final cumulative NFT counters for intent.CounterGeneration
// under the coordinator lifecycle lock, stages an immutable hashed sample, and
// atomically folds any delta (or commits a no-traffic / shared-counter fold).
// Missing, closed, or lost generations fail closed without guessing usage.
func (o *LocalRadiusRetirementOperations) FoldTraffic(
	ctx context.Context,
	intent model.RadiusRetirementIntent,
	idempotencyKey string,
) error {
	if err := o.validateBase(ctx); err != nil {
		return err
	}
	if intent.TrafficFoldState == "completed" {
		return nil
	}
	var currentIntent model.RadiusRetirementIntent
	if err := o.DB.WithContext(ctx).Where("id = ?", intent.Id).First(&currentIntent).Error; err != nil {
		return err
	}
	if currentIntent.TrafficFoldState == "completed" {
		return nil
	}
	if currentIntent.TunnelTerminationState != "completed" || currentIntent.TunnelTerminatedAt <= 0 {
		return database.ErrRadiusAllocationState
	}
	if strings.TrimSpace(currentIntent.CounterGeneration) == "" {
		return ErrRadiusRetirementGenerationUnavailable
	}

	coordinator, reader, err := o.coordinatorForGeneration(currentIntent.CounterGeneration)
	if err != nil {
		return err
	}

	return coordinator.withLifecycleLock(ctx, func() error {
		if err := o.DB.WithContext(ctx).Where("id = ?", currentIntent.Id).First(&currentIntent).Error; err != nil {
			return err
		}
		if currentIntent.TrafficFoldState == "completed" {
			return nil
		}

		var source model.CollectorSource
		if err := o.DB.WithContext(ctx).Where("source_key = ?", nftQuotaSourceKey).First(&source).Error; err != nil {
			return fmt.Errorf("%w: load source: %v", ErrRadiusRetirementGenerationUnavailable, err)
		}
		var generation model.CollectorGeneration
		if err := o.DB.WithContext(ctx).
			Where("source_id = ? AND generation_key = ?", source.Id, currentIntent.CounterGeneration).
			First(&generation).Error; err != nil {
			return fmt.Errorf("%w: load generation %q: %v", ErrRadiusRetirementGenerationUnavailable, currentIntent.CounterGeneration, err)
		}
		if generation.State != model.CollectorGenerationOpen || generation.BaselineCapturedAt <= 0 {
			return fmt.Errorf("%w: generation %q state=%q", ErrRadiusRetirementGenerationUnavailable, currentIntent.CounterGeneration, generation.State)
		}

		var checkpoint model.CollectorCheckpoint
		if err := o.DB.WithContext(ctx).
			Where("source_id = ? AND generation_id = ? AND stream_key = ?", source.Id, generation.Id, nftQuotaStreamKey).
			First(&checkpoint).Error; err != nil {
			return fmt.Errorf("radius retirement fold: load checkpoint: %w", err)
		}
		var previous nftQuotaCheckpoint
		if err := json.Unmarshal([]byte(checkpoint.SnapshotJSON), &previous); err != nil || previous.Version != 1 {
			return fmt.Errorf("%w: invalid checkpoint snapshot", ErrNftQuotaCounterIdentity)
		}

		currentSnapshots, err := reader.ReadQuotaSnapshots(ctx)
		if err != nil {
			return fmt.Errorf("radius retirement fold: read nft snapshots: %w", err)
		}

		now := o.now()
		if now.Unix() < currentIntent.TunnelTerminatedAt {
			return database.ErrRadiusAllocationState
		}

		sampleID := strings.TrimSpace(currentIntent.CounterSampleID)
		if sampleID == "" {
			sampleID = radiusRetirementSampleID(idempotencyKey, currentIntent.IntentKey)
			snap, found, matchErr := findUniqueClientSnapshot(currentSnapshots, currentIntent.ClientIdentity, currentIntent.GroupID)
			if matchErr != nil {
				return matchErr
			}
			if !found {
				return fmt.Errorf("%w: missing live counter snapshot for client %q group %d", ErrNftQuotaCounterIdentity, currentIntent.ClientIdentity, currentIntent.GroupID)
			}
			if snap.Counters.Identity.GenerationKey != currentIntent.CounterGeneration {
				return fmt.Errorf("%w: snapshot generation %q != intent generation %q", ErrNftQuotaCounterIdentity, snap.Counters.Identity.GenerationKey, currentIntent.CounterGeneration)
			}
			if err := database.StageRadiusAllocationFoldSample(o.DB, database.RadiusAllocationFoldSampleInput{
				IntentID:           currentIntent.Id,
				WorkerID:           currentIntent.ClaimedBy,
				ClaimToken:         currentIntent.ClaimToken,
				SampleID:           sampleID,
				VictimSessionKey:   currentIntent.VictimSessionKey,
				VictimOwnerVersion: currentIntent.VictimOwnerVersion,
				CounterGeneration:  currentIntent.CounterGeneration,
				KernelBootID:       snap.Counters.Identity.KernelBootID,
				RulesetIdentity:    snap.Counters.Identity.RulesetIdentity,
				UpCounterName:      snap.Counters.Identity.UpCounterName,
				DownCounterName:    snap.Counters.Identity.DownCounterName,
				UpBytes:            int64(snap.Counters.Up.Bytes),
				DownBytes:          int64(snap.Counters.Down.Bytes),
				SampledAt:          now,
				Now:                now,
			}); err != nil {
				return err
			}
		}

		loadedIntent, sample, err := database.LoadRadiusAllocationFoldSample(
			o.DB, currentIntent.Id, sampleID, currentIntent.ClaimedBy, currentIntent.ClaimToken, now,
		)
		if err != nil {
			return err
		}

		// If another authenticated session still shares this client/group counter,
		// complete the fold without moving the shared checkpoint.
		err = database.CommitRadiusRetirementSharedCounterFold(o.DB, database.RadiusRetirementNoTrafficCheckpointInput{
			IntentID:           loadedIntent.Id,
			WorkerID:           loadedIntent.ClaimedBy,
			ClaimToken:         loadedIntent.ClaimToken,
			ExpectedCheckpoint: checkpoint,
			Now:                now,
		})
		if err == nil {
			return nil
		}
		if !errors.Is(err, database.ErrRadiusAllocationNoSharedCounterSession) {
			return err
		}

		final, err := nftQuotaRetirementFinalSampleFromStored(loadedIntent, sample)
		if err != nil {
			return err
		}
		cursor := database.CollectorCursor{
			SourceID:     source.Id,
			GenerationID: generation.Id,
			StreamKey:    nftQuotaStreamKey,
			LastSequence: checkpoint.LastSequence,
		}
		batch, err := buildNftQuotaRetirementSourceBatch(cursor, previous.Clients, currentSnapshots, final, sampleID+"-batch", now)
		if errors.Is(err, ErrNftQuotaNoTraffic) {
			nextCheckpoint, cpErr := buildNftQuotaRetirementCheckpoint(cursor, previous.Clients, currentSnapshots, final, now)
			if cpErr != nil {
				return cpErr
			}
			return database.CommitRadiusRetirementNoTrafficCheckpoint(o.DB, database.RadiusRetirementNoTrafficCheckpointInput{
				IntentID:           loadedIntent.Id,
				WorkerID:           loadedIntent.ClaimedBy,
				ClaimToken:         loadedIntent.ClaimToken,
				ExpectedCheckpoint: checkpoint,
				NextCheckpoint:     nextCheckpoint,
				Now:                now,
			})
		}
		if err != nil {
			return err
		}

		mapper := o.Mapper
		if mapper == nil {
			mapper = &database.NftQuotaEventMapper{DB: o.DB}
		}
		descriptor := database.CollectorSourceDescriptor{
			SourceKey:       nftQuotaSourceKey,
			SourceType:      nftQuotaSourceType,
			NodeID:          source.NodeID,
			InstanceKey:     source.InstanceKey,
			GenerationKey:   currentIntent.CounterGeneration,
			ProcessIdentity: localNftQuotaProcessIdentity,
			StreamKey:       nftQuotaStreamKey,
		}
		commit, err := mapper.MapBatch(ctx, descriptor, batch)
		if err != nil {
			return err
		}
		var expectedUp, expectedDown int64
		for _, ev := range commit.Events {
			if ev.Journal.ClientIdentity != loadedIntent.ClientIdentity || ev.Journal.GroupID != loadedIntent.GroupID {
				continue
			}
			switch strings.ToLower(ev.Journal.Direction) {
			case "up":
				expectedUp += ev.Journal.Bytes
			case "down":
				expectedDown += ev.Journal.Bytes
			}
		}
		commit.RetirementFold = &database.RadiusRetirementBatchFold{
			IntentID:          loadedIntent.Id,
			WorkerID:          loadedIntent.ClaimedBy,
			ClaimToken:        loadedIntent.ClaimToken,
			SampleID:          sample.SampleID,
			ExpectedUpBytes:   expectedUp,
			ExpectedDownBytes: expectedDown,
			Now:               now,
		}
		return database.CommitQuotaBatch(o.DB, commit)
	})
}

// DetachAccounting releases the retired victim session by VictimSessionKey (never
// by raw VictimIP) and converges nftables rules only after traffic_fold has completed.
func (o *LocalRadiusRetirementOperations) DetachAccounting(
	ctx context.Context,
	intent model.RadiusRetirementIntent,
	idempotencyKey string,
) error {
	if err := o.validateBase(ctx); err != nil {
		return err
	}
	if intent.AccountingDetachState == "completed" {
		return nil
	}
	var currentIntent model.RadiusRetirementIntent
	if err := o.DB.WithContext(ctx).Where("id = ?", intent.Id).First(&currentIntent).Error; err != nil {
		return err
	}
	if currentIntent.AccountingDetachState == "completed" {
		return nil
	}
	if currentIntent.TrafficFoldState != "completed" {
		return database.ErrRadiusAllocationState
	}
	if strings.TrimSpace(currentIntent.VictimSessionKey) == "" || currentIntent.VictimOwnerVersion == 0 {
		return database.ErrRadiusAllocationInput
	}
	if strings.TrimSpace(currentIntent.CounterGeneration) == "" {
		return ErrRadiusRetirementGenerationUnavailable
	}

	coordinator, _, err := o.coordinatorForGeneration(currentIntent.CounterGeneration)
	if err != nil {
		return err
	}

	return coordinator.withLifecycleLock(ctx, func() error {
		if _, err := database.ReleaseNftQuotaAuthenticatedSession(o.DB, currentIntent.VictimSessionKey, o.now()); err != nil {
			return err
		}
		return coordinator.reconciler.Reconcile(ctx)
	})
}

func radiusRetirementSampleID(idempotencyKey, intentKey string) string {
	seed := strings.TrimSpace(idempotencyKey)
	if seed == "" {
		seed = strings.TrimSpace(intentKey) + ":traffic_fold"
	}
	sum := sha256.Sum256([]byte(seed))
	return "fold-" + hex.EncodeToString(sum[:])[:24]
}

func findUniqueClientSnapshot(snapshots []nftQuotaClientSnapshot, clientIdentity string, groupID int) (nftQuotaClientSnapshot, bool, error) {
	var matched nftQuotaClientSnapshot
	count := 0
	for _, snap := range snapshots {
		if snap.ClientIdentity == clientIdentity && snap.GroupID == groupID {
			matched = snap
			count++
		}
	}
	if count > 1 {
		return nftQuotaClientSnapshot{}, false, fmt.Errorf("%w: duplicate counter snapshot for client %q group %d", ErrNftQuotaCounterIdentity, clientIdentity, groupID)
	}
	return matched, count == 1, nil
}

type ocservSessionEntry struct {
	ID             json.Number `json:"ID"`
	Username       string      `json:"Username"`
	IPv4           string      `json:"IPv4"`
	RawConnectedAt int64       `json:"raw_connected_at"`
}

type productionRadiusTunnelTerminator struct {
	now                   func() time.Time
	runCmd                func(ctx context.Context, name string, args ...string) ([]byte, error)
	occtlBin              string
	occtlSock             func(inboundID int) string
	swanctlBin            string
	ipOwnedByNewer        bool
	sameClientReconnected bool
}

func (t *productionRadiusTunnelTerminator) execCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	if t.runCmd != nil {
		return t.runCmd(ctx, name, args...)
	}
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func (t *productionRadiusTunnelTerminator) TerminateTunnel(
	ctx context.Context,
	intent model.RadiusRetirementIntent,
	_ string,
) error {
	proto := strings.ToLower(strings.TrimSpace(intent.Protocol))
	if !IsSupportedRadiusRetirementProtocol(proto) {
		// L2TP/PPTP (raw-IP ppp interface without daemon session identity),
		// SSTP (raw-IP accel-cmd without verified session-identity/liveness),
		// OpenVPN (username-only kill), WireGuard, AmneziaWG, and unknown
		// protocols remain fail-closed until exact per-session identity and
		// liveness verification are supported.
		return fmt.Errorf("%w: %s", ErrRadiusRetirementUnsupportedProtocol, proto)
	}
	switch proto {
	case "openconnect":
		return t.terminateOcservVictim(ctx, intent)
	case "ikev2":
		return t.terminateIkev2Victim(ctx, intent)
	default:
		return fmt.Errorf("%w: %s", ErrRadiusRetirementUnsupportedProtocol, proto)
	}
}

func (t *productionRadiusTunnelTerminator) terminateOcservVictim(ctx context.Context, intent model.RadiusRetirementIntent) error {
	sock := fmt.Sprintf("/var/run/ocserv/occtl-%d.sock", intent.GroupID)
	if t.occtlSock != nil {
		sock = t.occtlSock(intent.GroupID)
	} else if _, err := os.Stat(sock); err != nil {
		return fmt.Errorf("radius retirement: occtl socket %s unavailable: %w", sock, err)
	}
	bin := t.occtlBin
	if bin == "" {
		bin = (&OcservService{}).occtlBinaryPath()
	}

	out, err := t.execCmd(ctx, bin, "-s", sock, "-j", "show", "users")
	if err != nil {
		return fmt.Errorf("radius retirement: occtl show users failed: %w", err)
	}
	var users []ocservSessionEntry
	if err := json.Unmarshal(out, &users); err != nil {
		return fmt.Errorf("radius retirement: unreadable occtl show users output: %w", err)
	}

	if intent.CreatedAt <= 0 {
		return fmt.Errorf("%w: intent missing CreatedAt timestamp", ErrRadiusRetirementAmbiguousSession)
	}
	ip := strings.TrimSpace(intent.VictimIP)
	var candidates []ocservSessionEntry
	for _, u := range users {
		if strings.TrimSpace(u.IPv4) != ip {
			continue
		}
		if strings.TrimSpace(u.Username) == "" {
			return fmt.Errorf("%w: ocserv session %s on %s has empty username", ErrRadiusRetirementAmbiguousSession, u.ID.String(), ip)
		}
		if !strings.EqualFold(strings.TrimSpace(u.Username), strings.TrimSpace(intent.ClientIdentity)) {
			// Belongs to a different user (new owner); never terminate it.
			continue
		}
		if u.RawConnectedAt <= 0 {
			return fmt.Errorf("%w: ocserv session %s on %s lacks valid connection timestamp", ErrRadiusRetirementAmbiguousSession, u.ID.String(), ip)
		}
		if u.RawConnectedAt > intent.CreatedAt {
			// Established after retirement intent creation -> newcomer session.
			continue
		}
		if u.RawConnectedAt == intent.CreatedAt {
			return fmt.Errorf("%w: ocserv session %s on %s shares exact creation second with intent", ErrRadiusRetirementAmbiguousSession, u.ID.String(), ip)
		}
		candidates = append(candidates, u)
	}
	if len(candidates) == 0 {
		// Victim session is already gone (or only a newcomer holds the IP).
		return nil
	}
	if len(candidates) > 1 {
		return fmt.Errorf("%w: %d ocserv sessions match %q on %s", ErrRadiusRetirementAmbiguousSession, len(candidates), intent.ClientIdentity, ip)
	}
	if t.sameClientReconnected {
		return fmt.Errorf("%w: same client %q reconnected on %s and ocserv cannot prove VictimSessionKey %q",
			ErrRadiusRetirementAmbiguousSession, intent.ClientIdentity, ip, intent.VictimSessionKey)
	}
	victim := candidates[0]
	if strings.TrimSpace(victim.ID.String()) == "" {
		return fmt.Errorf("%w: ocserv session on %s has empty ID", ErrRadiusRetirementAmbiguousSession, ip)
	}

	if _, err := t.execCmd(ctx, bin, "-s", sock, "disconnect", "id", victim.ID.String()); err != nil {
		return fmt.Errorf("radius retirement: occtl disconnect id %s failed: %w", victim.ID.String(), err)
	}

	verifyOut, err := t.execCmd(ctx, bin, "-s", sock, "-j", "show", "users")
	if err != nil {
		return fmt.Errorf("radius retirement: occtl post-disconnect check failed: %w", err)
	}
	var after []ocservSessionEntry
	if err := json.Unmarshal(verifyOut, &after); err != nil {
		return fmt.Errorf("radius retirement: unreadable post-disconnect occtl output: %w", err)
	}
	for _, u := range after {
		if u.ID.String() == victim.ID.String() {
			return fmt.Errorf("radius retirement: ocserv session id %s still present after disconnect", victim.ID.String())
		}
	}
	return nil
}

type ikev2RetiredCandidate struct {
	id                 int
	conn               string
	vip                string
	remoteIdentity     string
	eapIdentity        string
	establishedSeconds int
	hasEstablished     bool
}

var (
	ikev2EstablishedRe    = regexp.MustCompile(`established:\s*(\d+)s\s+ago`)
	ikev2RemoteIdentityRe = regexp.MustCompile(`^remote\s+'([^']+)'\s*@`)
	ikev2RemoteEAPIDRe    = regexp.MustCompile(`^(?:remote-)?eap-id:\s*'([^']+)'`)
)

func parseIkev2SAsForTermination(output string) []ikev2RetiredCandidate {
	var out []ikev2RetiredCandidate
	cur := -1
	for _, ln := range strings.Split(output, "\n") {
		if m := ikeSAConnHeaderRe.FindStringSubmatch(ln); m != nil {
			id, err := strconv.Atoi(m[2])
			if err == nil {
				out = append(out, ikev2RetiredCandidate{id: id, conn: m[1]})
				cur = len(out) - 1
			} else {
				cur = -1
			}
			continue
		}
		if cur < 0 {
			continue
		}
		trimmed := strings.TrimSpace(ln)
		if out[cur].vip == "" {
			if m := ikev2VipRe.FindStringSubmatch(ln); m != nil {
				out[cur].vip = m[1]
			}
		}
		if !out[cur].hasEstablished {
			if m := ikev2EstablishedRe.FindStringSubmatch(ln); m != nil {
				if secs, err := strconv.Atoi(m[1]); err == nil {
					out[cur].establishedSeconds = secs
					out[cur].hasEstablished = true
				}
			}
		}
		if out[cur].remoteIdentity == "" {
			if m := ikev2RemoteIdentityRe.FindStringSubmatch(trimmed); m != nil {
				out[cur].remoteIdentity = strings.TrimSpace(m[1])
			}
		}
		if out[cur].eapIdentity == "" {
			if m := ikev2RemoteEAPIDRe.FindStringSubmatch(trimmed); m != nil {
				out[cur].eapIdentity = strings.TrimSpace(m[1])
			}
		}
	}
	return out
}

// selectIkev2VictimSAID selects the victim SA only when VIP, group connection,
// remote identity, and establishment age unambiguously identify it. Using both
// nowBefore and nowAfter around `swanctl --list-sas` ensures the integer-second
// start interval [nowBefore - Ns - 1, nowAfter - Ns + 1] never overlaps
// intent.CreatedAt despite command execution delay or 1s rounding.
func selectIkev2VictimSAID(sas []ikev2RetiredCandidate, intent model.RadiusRetirementIntent, nowBefore, nowAfter int64) (id int, found bool, err error) {
	if intent.CreatedAt <= 0 {
		return 0, false, fmt.Errorf("%w: intent missing CreatedAt timestamp", ErrRadiusRetirementAmbiguousSession)
	}
	if intent.GroupID <= 0 {
		return 0, false, fmt.Errorf("%w: ikev2 intent missing valid GroupID (%d)", ErrRadiusRetirementAmbiguousSession, intent.GroupID)
	}
	if nowAfter < nowBefore {
		return 0, false, fmt.Errorf("%w: clock moved backward during swanctl --list-sas (%d < %d)", ErrRadiusRetirementAmbiguousSession, nowAfter, nowBefore)
	}
	ip := strings.TrimSpace(intent.VictimIP)
	expectedConn := fmt.Sprintf("ikev2-%d", intent.GroupID)

	var candidates []ikev2RetiredCandidate
	for _, sa := range sas {
		if sa.vip != ip {
			continue
		}
		if sa.conn == "" {
			return 0, false, fmt.Errorf("%w: ikev2 SA #%d on %s lacks connection name", ErrRadiusRetirementAmbiguousSession, sa.id, ip)
		}
		if sa.conn != expectedConn {
			continue
		}
		saIdentity := sa.eapIdentity
		if saIdentity == "" {
			saIdentity = sa.remoteIdentity
		}
		if saIdentity == "" {
			return 0, false, fmt.Errorf("%w: ikev2 SA #%d on %s lacks remote identity", ErrRadiusRetirementAmbiguousSession, sa.id, ip)
		}
		if !strings.EqualFold(saIdentity, strings.TrimSpace(intent.ClientIdentity)) {
			// Belongs to a different user (new owner); never terminate it.
			continue
		}
		if !sa.hasEstablished {
			return 0, false, fmt.Errorf("%w: ikev2 SA #%d on %s lacks establishment age", ErrRadiusRetirementAmbiguousSession, sa.id, ip)
		}
		minEstablishedAt := nowBefore - int64(sa.establishedSeconds) - 1
		maxEstablishedAt := nowAfter - int64(sa.establishedSeconds) + 1
		if minEstablishedAt > intent.CreatedAt {
			// Strictly newer than intent creation even accounting for 1s rounding and command delay -> newcomer SA.
			continue
		}
		if maxEstablishedAt >= intent.CreatedAt {
			// Possible start interval [minEstablishedAt, maxEstablishedAt] overlaps intent.CreatedAt.
			return 0, false, fmt.Errorf("%w: ikev2 SA #%d on %s start interval [%d,%d] overlaps intent creation %d",
				ErrRadiusRetirementAmbiguousSession, sa.id, ip, minEstablishedAt, maxEstablishedAt, intent.CreatedAt)
		}
		candidates = append(candidates, sa)
	}
	if len(candidates) == 0 {
		return 0, false, nil
	}
	if len(candidates) > 1 {
		return 0, false, fmt.Errorf("%w: %d ikev2 SAs match %q on %s", ErrRadiusRetirementAmbiguousSession, len(candidates), intent.ClientIdentity, ip)
	}
	return candidates[0].id, true, nil
}

func (t *productionRadiusTunnelTerminator) terminateIkev2Victim(ctx context.Context, intent model.RadiusRetirementIntent) error {
	swanctl := t.swanctlBin
	if swanctl == "" {
		swanctl = (&Ikev2Service{}).swanctlBin()
	}
	nowFn := time.Now
	if t.now != nil {
		nowFn = t.now
	}
	nowBefore := nowFn().Unix()
	out, err := t.execCmd(ctx, swanctl, "--list-sas")
	if err != nil {
		return fmt.Errorf("radius retirement: swanctl --list-sas failed: %w", err)
	}
	nowAfter := nowFn().Unix()
	victimID, found, err := selectIkev2VictimSAID(parseIkev2SAsForTermination(string(out)), intent, nowBefore, nowAfter)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if t.sameClientReconnected {
		return fmt.Errorf("%w: same client %q reconnected on %s and swanctl cannot prove VictimSessionKey %q",
			ErrRadiusRetirementAmbiguousSession, intent.ClientIdentity, intent.VictimIP, intent.VictimSessionKey)
	}
	if _, err := t.execCmd(ctx, swanctl, "--terminate", "--ike-id", strconv.Itoa(victimID)); err != nil {
		return fmt.Errorf("radius retirement: swanctl --terminate --ike-id %d failed: %w", victimID, err)
	}
	verifyOut, err := t.execCmd(ctx, swanctl, "--list-sas")
	if err != nil {
		return fmt.Errorf("radius retirement: swanctl post-terminate check failed: %w", err)
	}
	for _, sa := range parseIkev2SAsForTermination(string(verifyOut)) {
		if sa.id == victimID {
			return fmt.Errorf("radius retirement: ikev2 SA #%d still present after terminate", victimID)
		}
	}
	return nil
}
