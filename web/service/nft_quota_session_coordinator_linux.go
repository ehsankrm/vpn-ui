//go:build linux

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

// NftQuotaSessionCoordinator is the only supported bridge from an authenticated
// tunnel session to durable NFT desired state. Callers must supply the identity
// resolved by the protocol's authentication/session layer; packet IP is never
// used to infer the account.
type NftQuotaSessionCoordinator struct {
	db             *gorm.DB
	generation     string
	lockPath       string
	reconciler     *NftQuotaRuleReconciler
	snapshotReader NftQuotaSnapshotReader
}

// BindingSessionKey returns a stable, generation-scoped key for one accounting
// identity. Multiple devices sharing one account CIDR intentionally receive the
// same key; a protocol, group, client, CIDR or kernel-generation change receives
// a different key. The key contains no raw account identifier or address.
func (c *NftQuotaSessionCoordinator) BindingSessionKey(protocol, matchIP, clientIdentity string, groupID int) (string, error) {
	if c == nil || strings.TrimSpace(c.generation) == "" || groupID <= 0 {
		return "", errors.New("nft quota session coordinator: invalid binding identity")
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	clientIdentity = strings.TrimSpace(clientIdentity)
	if protocol == "" || clientIdentity == "" {
		return "", errors.New("nft quota session coordinator: invalid binding identity")
	}
	var canonicalIP string
	if addr, err := netip.ParseAddr(strings.TrimSpace(matchIP)); err == nil {
		if !addr.Is4() {
			return "", errors.New("nft quota session coordinator: IPv4 binding required")
		}
		canonicalIP = addr.String()
	} else if prefix, err := netip.ParsePrefix(strings.TrimSpace(matchIP)); err == nil && prefix.Addr().Is4() {
		canonicalIP = prefix.Masked().String()
	} else {
		return "", errors.New("nft quota session coordinator: invalid IPv4 binding")
	}
	identity := strings.Join([]string{c.generation, protocol, clientIdentity, strconv.Itoa(groupID), canonicalIP}, "\x00")
	sum := sha256.Sum256([]byte(identity))
	return "nq-" + hex.EncodeToString(sum[:16]), nil
}

func NewNftQuotaSessionCoordinator(db *gorm.DB, generationKey, lockPath string, manager NftQuotaRuleManager) (*NftQuotaSessionCoordinator, error) {
	if db == nil || strings.TrimSpace(generationKey) == "" || manager == nil {
		return nil, errors.New("nft quota session coordinator: database, generation and rule manager are required")
	}
	reconciler, err := NewNftQuotaRuleReconciler(db, manager, lockPath)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(lockPath) == "" {
		lockPath = defaultNftQuotaReconcileLockPath
	}
	return &NftQuotaSessionCoordinator{db: db, generation: strings.TrimSpace(generationKey), lockPath: lockPath, reconciler: reconciler}, nil
}

// withLifecycleLock serializes authenticated session changes with the initial
// counter snapshot. Lock ordering is lifecycle then nft.
func (c *NftQuotaSessionCoordinator) withLifecycleLock(ctx context.Context, fn func() error) error {
	if c == nil || c.lockPath == "" {
		return errors.New("nft quota session coordinator: lifecycle lock is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return withNftQuotaReconcileLock(ctx, c.lockPath+".lifecycle", fn)
}

// Attach persists the authenticated session first, then converges nftables to
// the database's desired state. A reconcile error leaves durable pending intent
// for a later retry; it never falls back to destructive legacy counter resets.
func (c *NftQuotaSessionCoordinator) Attach(ctx context.Context, protocol, matchIP, clientIdentity string, groupID int, sessionKey string) (model.NftQuotaBinding, error) {
	if c == nil || c.db == nil || c.reconciler == nil {
		return model.NftQuotaBinding{}, errors.New("nft quota session coordinator: not initialized")
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	up, down, err := nftQuotaCounterNames(protocol, c.generation, strings.TrimSpace(clientIdentity), groupID)
	if err != nil {
		return model.NftQuotaBinding{}, err
	}
	var binding model.NftQuotaBinding
	err = c.withLifecycleLock(ctx, func() error {
		var attachErr error
		binding, _, attachErr = database.AttachNftQuotaBindingSession(c.db, database.NftQuotaBindingInput{
			GenerationKey: c.generation, Protocol: protocol, MatchIP: matchIP,
			ClientIdentity: strings.TrimSpace(clientIdentity), GroupID: groupID,
			UpCounterName: up, DownCounterName: down, SessionKey: sessionKey,
		}, time.Now())
		if attachErr != nil {
			return attachErr
		}
		if err := c.captureOrExtendGenerationBaseline(ctx); err != nil {
			return err
		}
		return c.reconciler.Reconcile(ctx)
	})
	if err != nil {
		return binding, err
	}
	return binding, nil
}

// ReplaceBinding atomically transfers an accounting IP/CIDR from its previous
// authenticated owner to the newly resolved identity. The caller must provide
// the identity and group from the protocol/session layer, never from the IP.
// The stable session key makes retries idempotent and scopes the binding to
// this kernel generation.
func (c *NftQuotaSessionCoordinator) ReplaceBinding(ctx context.Context, previousSessionKey, protocol, matchIP, clientIdentity string, groupID int) (model.NftQuotaBinding, error) {
	if c == nil || c.db == nil || c.reconciler == nil {
		return model.NftQuotaBinding{}, errors.New("nft quota session coordinator: not initialized")
	}
	var binding model.NftQuotaBinding
	err := c.withLifecycleLock(ctx, func() error {
		var replaceErr error
		binding, replaceErr = c.replaceBindingLocked(ctx, previousSessionKey, protocol, matchIP, clientIdentity, groupID)
		return replaceErr
	})
	if err != nil {
		return binding, err
	}
	return binding, nil
}

// replaceBindingLocked performs ReplaceBinding assuming the caller already holds
// the host-wide .lifecycle lock. Never acquires .lifecycle again (flock is non-reentrant).
func (c *NftQuotaSessionCoordinator) replaceBindingLocked(ctx context.Context, previousSessionKey, protocol, matchIP, clientIdentity string, groupID int) (model.NftQuotaBinding, error) {
	if c == nil || c.db == nil || c.reconciler == nil {
		return model.NftQuotaBinding{}, errors.New("nft quota session coordinator: not initialized")
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	clientIdentity = strings.TrimSpace(clientIdentity)
	sessionKey, err := c.BindingSessionKey(protocol, matchIP, clientIdentity, groupID)
	if err != nil {
		return model.NftQuotaBinding{}, err
	}
	up, down, err := nftQuotaCounterNames(protocol, c.generation, clientIdentity, groupID)
	if err != nil {
		return model.NftQuotaBinding{}, err
	}
	input := database.NftQuotaBindingInput{
		GenerationKey: c.generation, Protocol: protocol, MatchIP: matchIP,
		ClientIdentity: clientIdentity, GroupID: groupID,
		UpCounterName: up, DownCounterName: down, SessionKey: sessionKey,
	}
	binding, err := database.ReplaceNftQuotaBindingSession(c.db, previousSessionKey, input, time.Now())
	if err != nil {
		return binding, err
	}
	if err := c.captureOrExtendGenerationBaseline(ctx); err != nil {
		return binding, err
	}
	if err := c.reconciler.Reconcile(ctx); err != nil {
		return binding, err
	}
	return binding, nil
}

// AttachAuthenticated persists the durable panel-auth lifetime and its NFT
// binding atomically, then reconciles the kernel to that desired state. The caller
// must provide identity resolved by the protocol authentication layer; this method
// never derives an account from an IP address.
func (c *NftQuotaSessionCoordinator) AttachAuthenticated(ctx context.Context, auth database.NftQuotaAuthSessionInput) (model.NftQuotaBinding, error) {
	if c == nil || c.db == nil || c.reconciler == nil {
		return model.NftQuotaBinding{}, errors.New("nft quota session coordinator: not initialized")
	}
	var attached model.NftQuotaBinding
	err := c.withLifecycleLock(ctx, func() error {
		var attachErr error
		attached, attachErr = c.attachAuthenticatedLocked(ctx, auth)
		return attachErr
	})
	if err != nil {
		return attached, err
	}
	return attached, nil
}

// attachAuthenticatedLocked performs AttachAuthenticated assuming the caller
// already holds the host-wide .lifecycle lock. Never acquires .lifecycle again.
func (c *NftQuotaSessionCoordinator) attachAuthenticatedLocked(ctx context.Context, auth database.NftQuotaAuthSessionInput) (model.NftQuotaBinding, error) {
	if c == nil || c.db == nil || c.reconciler == nil {
		return model.NftQuotaBinding{}, errors.New("nft quota session coordinator: not initialized")
	}
	protocol := strings.ToLower(strings.TrimSpace(auth.Protocol))
	clientIdentity := strings.TrimSpace(auth.ClientIdentity)
	up, down, err := nftQuotaCounterNames(protocol, c.generation, clientIdentity, auth.GroupID)
	if err != nil {
		return model.NftQuotaBinding{}, err
	}
	binding := database.NftQuotaBindingInput{
		GenerationKey: c.generation, Protocol: protocol, MatchIP: auth.MatchIP,
		ClientIdentity: clientIdentity, GroupID: auth.GroupID,
		UpCounterName: up, DownCounterName: down, SessionKey: auth.SessionKey,
	}
	attached, _, err := database.AttachNftQuotaAuthenticatedSession(c.db, auth, binding, time.Now())
	if err != nil {
		return attached, err
	}
	if err := c.captureOrExtendGenerationBaseline(ctx); err != nil {
		return attached, err
	}
	if err := c.reconciler.Reconcile(ctx); err != nil {
		return attached, err
	}
	return attached, nil
}

// Release is idempotent and removes packet matches only after the final live
// session for the binding has ended. Named cumulative counters remain intact.
func (c *NftQuotaSessionCoordinator) Release(ctx context.Context, sessionKey string) error {
	if c == nil || c.db == nil || c.reconciler == nil {
		return errors.New("nft quota session coordinator: not initialized")
	}
	return c.withLifecycleLock(ctx, func() error {
		if _, err := database.ReleaseNftQuotaBindingSession(c.db, sessionKey, time.Now()); err != nil {
			return err
		}
		return c.reconciler.Reconcile(ctx)
	})
}

// ReleaseAuthenticated retires the exact authenticated lifetime, its binding
// session and daemon aliases atomically before converging nftables. Repeated and
// delayed Stop events are safe because release is keyed by immutable session key.
func (c *NftQuotaSessionCoordinator) ReleaseAuthenticated(ctx context.Context, sessionKey string) error {
	if c == nil || c.db == nil || c.reconciler == nil {
		return errors.New("nft quota session coordinator: not initialized")
	}
	return c.withLifecycleLock(ctx, func() error {
		return c.releaseAuthenticatedLocked(ctx, sessionKey)
	})
}

// releaseAuthenticatedLocked performs ReleaseAuthenticated assuming the caller
// already holds the host-wide .lifecycle lock. Never acquires .lifecycle again.
func (c *NftQuotaSessionCoordinator) releaseAuthenticatedLocked(ctx context.Context, sessionKey string) error {
	if c == nil || c.db == nil || c.reconciler == nil {
		return errors.New("nft quota session coordinator: not initialized")
	}
	if _, err := database.ReleaseNftQuotaAuthenticatedSession(c.db, sessionKey, time.Now()); err != nil {
		return err
	}
	return c.reconciler.Reconcile(ctx)
}

// Reconcile retries any durable desired-state changes left pending by an earlier
// process interruption or a transient nft command failure.
// captureOrExtendGenerationBaseline runs under the lifecycle lock after a
// durable binding is attached. The first session in a prepared generation must
// establish its zero-charge baseline before the reconciler can install rules;
// later sessions extend the open checkpoint without resetting existing clients.
func (c *NftQuotaSessionCoordinator) captureOrExtendGenerationBaseline(ctx context.Context) error {
	var source model.CollectorSource
	if err := c.db.WithContext(ctx).Where("source_key = ?", nftQuotaSourceKey).First(&source).Error; err != nil {
		return err
	}
	var generation model.CollectorGeneration
	if err := c.db.WithContext(ctx).Where("source_id = ? AND generation_key = ?", source.Id, c.generation).First(&generation).Error; err != nil {
		return err
	}

	switch generation.State {
	case model.CollectorGenerationReadyToActivate:
		if err := c.PrepareCounters(ctx); err != nil {
			return err
		}
		reader := c.snapshotReader
		if reader == nil {
			reader = &LinuxNftQuotaSnapshotReader{
				Registry: &GormNftQuotaBindingRegistry{DB: c.db, GenerationKey: c.generation, IncludePending: true},
			}
		}
		snapshots, err := reader.ReadQuotaSnapshots(ctx)
		if err != nil {
			return err
		}
		cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: generation.Id, StreamKey: nftQuotaStreamKey}
		return InitializeNftQuotaBaseline(ctx, c.db, cursor, snapshots, time.Now())
	case model.CollectorGenerationOpen:
		return c.extendOpenGenerationBaseline(ctx)
	default:
		return errors.New("nft quota session coordinator: generation is not ready for session activation")
	}
}

// extendOpenGenerationBaseline runs under the lifecycle lock after the
// durable binding is attached and before rules are reconciled. Existing client
// baselines are preserved; only newly observed client/group pairs are added.
func (c *NftQuotaSessionCoordinator) extendOpenGenerationBaseline(ctx context.Context) error {
	var source model.CollectorSource
	if err := c.db.WithContext(ctx).Where("source_key = ?", nftQuotaSourceKey).First(&source).Error; err != nil {
		return err
	}
	var generation model.CollectorGeneration
	if err := c.db.WithContext(ctx).Where("source_id = ? AND generation_key = ?", source.Id, c.generation).First(&generation).Error; err != nil {
		return err
	}
	if generation.State != model.CollectorGenerationOpen {
		return nil
	}
	if err := c.PrepareCounters(ctx); err != nil {
		return err
	}
	reader := c.snapshotReader
	if reader == nil {
		reader = &LinuxNftQuotaSnapshotReader{
			Registry: &GormNftQuotaBindingRegistry{DB: c.db, GenerationKey: c.generation, IncludePending: true},
		}
	}
	snapshots, err := reader.ReadQuotaSnapshots(ctx)
	if err != nil {
		return err
	}
	cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: generation.Id, StreamKey: nftQuotaStreamKey}
	return ExtendOpenNftQuotaBaseline(ctx, c.db, cursor, snapshots, time.Now())
}

// CommitNoTrafficRetirementCheckpoint performs the final, zero-delta retirement
// transition while holding the same lifecycle lock used by collector ingestion
// and authenticated binding changes. The database transaction updates the
// checkpoint and traffic_fold marker together.
func (c *NftQuotaSessionCoordinator) CommitNoTrafficRetirementCheckpoint(
	ctx context.Context,
	intentID int,
	sampleID, workerID, claimToken string,
	now time.Time,
) error {
	if c == nil || c.db == nil || c.reconciler == nil || intentID <= 0 {
		return errors.New("nft quota session coordinator: retirement dependencies are required")
	}
	if now.IsZero() {
		now = time.Now()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.withLifecycleLock(ctx, func() error {
		intent, sample, err := database.LoadRadiusAllocationFoldSample(c.db, intentID, sampleID, workerID, claimToken, now)
		if err != nil {
			return err
		}
		if intent.CounterGeneration != c.generation {
			return ErrNftQuotaCounterIdentity
		}
		var source model.CollectorSource
		if err := c.db.WithContext(ctx).Where("source_key = ?", nftQuotaSourceKey).First(&source).Error; err != nil {
			return err
		}
		var generation model.CollectorGeneration
		if err := c.db.WithContext(ctx).Where("source_id = ? AND generation_key = ?", source.Id, c.generation).First(&generation).Error; err != nil {
			return err
		}
		if generation.State != model.CollectorGenerationOpen {
			return ErrNftQuotaCounterIdentity
		}
		var checkpoint model.CollectorCheckpoint
		if err := c.db.WithContext(ctx).Where("source_id = ? AND generation_id = ? AND stream_key = ?",
			source.Id, generation.Id, nftQuotaStreamKey).First(&checkpoint).Error; err != nil {
			return err
		}
		var previous nftQuotaCheckpoint
		if err := json.Unmarshal([]byte(checkpoint.SnapshotJSON), &previous); err != nil || previous.Version != 1 {
			return ErrNftQuotaCounterIdentity
		}
		reader := c.snapshotReader
		if reader == nil {
			reader = &LinuxNftQuotaSnapshotReader{
				Registry: &GormNftQuotaBindingRegistry{DB: c.db, GenerationKey: c.generation, IncludePending: true},
			}
		}
		current, err := reader.ReadQuotaSnapshots(ctx)
		if err != nil {
			return err
		}
		// A cumulative counter is shared by every live session for this client/group.
		// If another session remains, leave the checkpoint untouched so its next
		// collector batch accounts for the shared counter delta exactly once.
		if err := database.CommitRadiusRetirementSharedCounterFold(c.db, database.RadiusRetirementNoTrafficCheckpointInput{
			IntentID: intentID, WorkerID: workerID, ClaimToken: claimToken,
			ExpectedCheckpoint: checkpoint, Now: now,
		}); err == nil {
			return nil
		} else if !errors.Is(err, database.ErrRadiusAllocationNoSharedCounterSession) {
			return err
		}
		final, err := nftQuotaRetirementFinalSampleFromStored(intent, sample)
		if err != nil {
			return err
		}
		cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: generation.Id, StreamKey: nftQuotaStreamKey, LastSequence: checkpoint.LastSequence}
		next, err := buildNftQuotaRetirementCheckpoint(cursor, previous.Clients, current, final, now)
		if err != nil {
			return err
		}
		return database.CommitRadiusRetirementNoTrafficCheckpoint(c.db, database.RadiusRetirementNoTrafficCheckpointInput{
			IntentID: intentID, WorkerID: workerID, ClaimToken: claimToken,
			ExpectedCheckpoint: checkpoint, NextCheckpoint: next, Now: now,
		})
	})
}

func (c *NftQuotaSessionCoordinator) Reconcile(ctx context.Context) error {
	if c == nil || c.reconciler == nil {
		return errors.New("nft quota session coordinator: not initialized")
	}
	return c.reconciler.Reconcile(ctx)
}

// CaptureBaseline provisions every desired client/group counter, reads one
// generation-fenced snapshot, commits the zero-charge checkpoint, then activates
// packet rules. Session Attach/Release operations share the lifecycle lock, so
// the desired binding set cannot change between provisioning and checkpoint.
func (c *NftQuotaSessionCoordinator) CaptureBaseline(ctx context.Context) error {
	reader := &LinuxNftQuotaSnapshotReader{
		Registry: &GormNftQuotaBindingRegistry{DB: c.db, GenerationKey: c.generation, IncludePending: true},
	}
	return c.CaptureBaselineWithReader(ctx, reader)
}

// CaptureBaselineWithReader exposes the same serialized baseline protocol with
// an injected read-only source for deterministic tests.
func (c *NftQuotaSessionCoordinator) CaptureBaselineWithReader(ctx context.Context, reader NftQuotaSnapshotReader) error {
	if c == nil || c.db == nil || c.reconciler == nil || reader == nil {
		return errors.New("nft quota session coordinator: baseline dependencies are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.withLifecycleLock(ctx, func() error {
		var source model.CollectorSource
		if err := c.db.WithContext(ctx).Where("source_key = ?", nftQuotaSourceKey).First(&source).Error; err != nil {
			return err
		}
		var generation model.CollectorGeneration
		if err := c.db.WithContext(ctx).Where("source_id = ? AND generation_key = ?", source.Id, c.generation).First(&generation).Error; err != nil {
			return err
		}
		if generation.State != model.CollectorGenerationReadyToActivate {
			return errors.New("nft quota session coordinator: baseline can only be captured for a ready_to_activate generation")
		}
		if err := c.PrepareCounters(ctx); err != nil {
			return err
		}
		snapshots, err := reader.ReadQuotaSnapshots(ctx)
		if err != nil {
			return err
		}
		cursor := database.CollectorCursor{SourceID: source.Id, GenerationID: generation.Id, StreamKey: nftQuotaStreamKey}
		if err := InitializeNftQuotaBaseline(ctx, c.db, cursor, snapshots, time.Now()); err != nil {
			return err
		}
		return c.reconciler.Reconcile(ctx)
	})
}
