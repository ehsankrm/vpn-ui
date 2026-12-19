//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

// Structural worker errors used by schedulers to classify retry/persistence
// failures via errors.Is without inspecting error text.
var (
	ErrRadiusRetirementRetryScheduleFailed = errors.New("radius retirement: retry scheduling failed")
	ErrRadiusRetirementStepPersistFailed   = errors.New("radius retirement: persist step completion failed")
)

// RadiusRetirementOperations is the idempotent external-effect boundary for a
// retirement. TerminateTunnel MUST return only after the tunnel can no longer
// emit traffic for the retired IP. FoldTraffic then captures the final counters;
// DetachAccounting is allowed only after that final fold. Every operation must
// persist/deduplicate its idempotencyKey and return success when the same
// completed effect is requested again, including after worker takeover.
type RadiusRetirementOperations interface {
	FoldTraffic(ctx context.Context, intent model.RadiusRetirementIntent, idempotencyKey string) error
	DetachAccounting(ctx context.Context, intent model.RadiusRetirementIntent, idempotencyKey string) error
	TerminateTunnel(ctx context.Context, intent model.RadiusRetirementIntent, idempotencyKey string) error
}

// RadiusRetirementWorkerConfig configures one explicitly invoked worker. Creating
// a worker does not start a goroutine, connect to RADIUS, or perform side effects.
type RadiusRetirementWorkerConfig struct {
	DB         *gorm.DB
	WorkerID   string
	Lease      time.Duration
	RetryDelay time.Duration
	Operations RadiusRetirementOperations
	Now        func() time.Time
}

// RadiusRetirementWorker processes at most one durable retirement intent per call.
type RadiusRetirementWorker struct {
	db         *gorm.DB
	workerID   string
	lease      time.Duration
	retryDelay time.Duration
	operations RadiusRetirementOperations
	now        func() time.Time
}

func NewRadiusRetirementWorker(cfg RadiusRetirementWorkerConfig) (*RadiusRetirementWorker, error) {
	cfg.WorkerID = strings.TrimSpace(cfg.WorkerID)
	if cfg.DB == nil || cfg.WorkerID == "" || cfg.Lease < time.Second ||
		cfg.RetryDelay <= 0 || cfg.Operations == nil {
		return nil, errors.New("radius retirement worker: invalid configuration")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &RadiusRetirementWorker{
		db: cfg.DB, workerID: cfg.WorkerID, lease: cfg.Lease,
		retryDelay: cfg.RetryDelay, operations: cfg.Operations, now: cfg.Now,
	}, nil
}

// RunOne claims and processes at most one intent. The stable per-step idempotency
// key is derived from the durable IntentKey, never from a lease or worker token.
// No production operations are wired in this change; callers must supply adapters
// that satisfy RadiusRetirementOperations' replay and completion contracts.
func (w *RadiusRetirementWorker) RunOne(ctx context.Context) (bool, error) {
	if w == nil || w.db == nil || w.operations == nil {
		return false, errors.New("radius retirement worker: not initialized")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	claimToken, err := newAllocationReservationToken()
	if err != nil {
		return false, err
	}
	now := w.now()
	intent, claimed, err := database.ClaimNextRadiusRetirement(w.db, w.workerID, claimToken, now, w.lease)
	if err != nil || !claimed {
		return claimed, err
	}

	// Stop packet production before sampling the final counters. Detaching first
	// creates an unaccounted window while the old tunnel is still alive.
	if err := w.runStep(ctx, intent, claimToken, "tunnel_termination", intent.TunnelTerminationState, w.operations.TerminateTunnel); err != nil {
		return true, err
	}
	if err := w.runStep(ctx, intent, claimToken, "traffic_fold", intent.TrafficFoldState, w.operations.FoldTraffic); err != nil {
		return true, err
	}
	if err := w.runStep(ctx, intent, claimToken, "accounting_detach", intent.AccountingDetachState, w.operations.DetachAccounting); err != nil {
		return true, err
	}
	if err := database.CompleteRadiusRetirement(w.db, intent.Id, w.workerID, claimToken, w.now()); err != nil {
		return true, fmt.Errorf("%w: complete RADIUS retirement %d: %w", ErrRadiusRetirementStepPersistFailed, intent.Id, err)
	}
	return true, nil
}

type radiusRetirementOperation func(context.Context, model.RadiusRetirementIntent, string) error

func (w *RadiusRetirementWorker) runStep(
	ctx context.Context,
	intent model.RadiusRetirementIntent,
	claimToken, step, state string,
	operation radiusRetirementOperation,
) error {
	if state == "completed" {
		return nil
	}
	now := w.now()
	if err := database.RenewRadiusRetirementLease(w.db, intent.Id, w.workerID, claimToken, now, w.lease); err != nil {
		return fmt.Errorf("renew RADIUS retirement lease before %s: %w", step, err)
	}
	// Earlier steps update durable timestamps and completion markers. Reload the
	// intent under the same live claim so the next operation sees those committed
	// values (especially TunnelTerminatedAt before capturing final counters).
	var current model.RadiusRetirementIntent
	if err := w.db.Where("id = ? AND state = ? AND claimed_by = ? AND claim_token = ? AND lease_expires_at > ?",
		intent.Id, "processing", w.workerID, claimToken, now.Unix()).First(&current).Error; err != nil {
		return fmt.Errorf("reload RADIUS retirement before %s: %w", step, err)
	}
	intent = current
	// The operation key is stable across worker takeover and retry. An adapter
	// must make replay a no-op after the first successful external effect.
	effectKey := intent.IntentKey + ":" + step
	if err := operation(ctx, intent, effectKey); err != nil {
		retryAt := w.now().Add(w.retryDelay)
		retryErr := database.RetryRadiusRetirement(w.db, intent.Id, w.workerID, claimToken, err.Error(), w.now(), retryAt)
		if retryErr != nil {
			return fmt.Errorf("%w: %s failed (%v): %w", ErrRadiusRetirementRetryScheduleFailed, step, err, retryErr)
		}
		return fmt.Errorf("RADIUS retirement %s failed; retry scheduled: %w", step, err)
	}
	if err := database.MarkRadiusRetirementStep(w.db, intent.Id, w.workerID, claimToken, step, w.now()); err != nil {
		// Leave the lease to expire. A new worker will replay this exact idempotency key.
		return fmt.Errorf("%w: persist RADIUS retirement %s completion: %w", ErrRadiusRetirementStepPersistFailed, step, err)
	}
	return nil
}
