//go:build linux

package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

const (
	defaultRadiusRetirementMaxRetryDelay    = 30 * time.Minute
	defaultRadiusRetirementMaxCycleFailures = 20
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
	DB               *gorm.DB
	WorkerID         string
	Lease            time.Duration
	RetryDelay       time.Duration
	MaxRetryDelay    time.Duration
	MaxCycleFailures int
	Operations       RadiusRetirementOperations
	Now              func() time.Time
}

// RadiusRetirementWorker processes at most one durable retirement intent per call.
type RadiusRetirementWorker struct {
	db               *gorm.DB
	workerID         string
	lease            time.Duration
	retryDelay       time.Duration
	maxRetryDelay    time.Duration
	maxCycleFailures int
	operations       RadiusRetirementOperations
	now              func() time.Time
}

func NewRadiusRetirementWorker(cfg RadiusRetirementWorkerConfig) (*RadiusRetirementWorker, error) {
	cfg.WorkerID = strings.TrimSpace(cfg.WorkerID)
	if cfg.DB == nil || cfg.WorkerID == "" || cfg.Lease < time.Second ||
		cfg.RetryDelay <= 0 || cfg.MaxRetryDelay < 0 || cfg.MaxCycleFailures < 0 || cfg.Operations == nil {
		return nil, errors.New("radius retirement worker: invalid configuration")
	}
	maxRetryDelay := cfg.MaxRetryDelay
	if maxRetryDelay == 0 {
		maxRetryDelay = defaultRadiusRetirementMaxRetryDelay
	}
	if maxRetryDelay < cfg.RetryDelay {
		maxRetryDelay = cfg.RetryDelay
	}
	maxCycleFailures := cfg.MaxCycleFailures
	if maxCycleFailures == 0 {
		maxCycleFailures = defaultRadiusRetirementMaxCycleFailures
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &RadiusRetirementWorker{
		db: cfg.DB, workerID: cfg.WorkerID, lease: cfg.Lease,
		retryDelay: cfg.RetryDelay, maxRetryDelay: maxRetryDelay,
		maxCycleFailures: maxCycleFailures, operations: cfg.Operations, now: cfg.Now,
	}, nil
}

// RunOne claims and processes at most one intent. The stable per-step idempotency
// key is derived from the durable IntentKey, never from a lease or worker token.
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

func (w *RadiusRetirementWorker) backoffDelay(cycleFailures int) time.Duration {
	if cycleFailures <= 1 {
		return w.retryDelay
	}
	delay := w.retryDelay
	for i := 1; i < cycleFailures; i++ {
		if delay >= w.maxRetryDelay {
			return w.maxRetryDelay
		}
		if delay > w.maxRetryDelay/2 {
			return w.maxRetryDelay
		}
		delay *= 2
	}
	if delay > w.maxRetryDelay {
		return w.maxRetryDelay
	}
	return delay
}

func isInfrastructureOrContextError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, sql.ErrTxDone) ||
		errors.Is(err, gorm.ErrInvalidTransaction) ||
		errors.Is(err, gorm.ErrInvalidDB) {
		return true
	}
	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) {
		return sqliteErr.Code == sqlite3.ErrBusy || sqliteErr.Code == sqlite3.ErrLocked
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "database is locked") ||
		strings.Contains(lower, "sqlite_busy") ||
		strings.Contains(lower, "database table is locked")
}

func permanentQuarantineReason(err error) (string, bool) {
	if errors.Is(err, ErrRadiusRetirementUnsupportedProtocol) {
		return "unsupported_protocol", true
	}
	if errors.Is(err, database.ErrRadiusAllocationInput) {
		return "invalid_input", true
	}
	return "", false
}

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
		if isInfrastructureOrContextError(err) {
			releaseAt := w.now().Add(w.retryDelay)
			if releaseErr := database.ReleaseRadiusRetirementForRetry(w.db, intent.Id, w.workerID, claimToken, err.Error(), w.now(), releaseAt); releaseErr != nil {
				return fmt.Errorf("%w: %s interrupted (%v): %w", ErrRadiusRetirementRetryScheduleFailed, step, err, releaseErr)
			}
			return fmt.Errorf("RADIUS retirement %s interrupted; released without failure count: %w", step, err)
		}
		if reason, permanent := permanentQuarantineReason(err); permanent {
			if qErr := database.QuarantineRadiusRetirement(w.db, intent.Id, w.workerID, claimToken, reason, err.Error(), w.now()); qErr != nil {
				return fmt.Errorf("%w: %s permanent failure (%v): %w", ErrRadiusRetirementRetryScheduleFailed, step, err, qErr)
			}
			return fmt.Errorf("RADIUS retirement %s quarantined (%s): %w", step, reason, err)
		}
		cycleFailures := intent.FailureCount - intent.RequeueFailureBaseline
		if cycleFailures < 0 {
			cycleFailures = 0
		}
		nextCycleFailures := cycleFailures + 1
		if nextCycleFailures >= w.maxCycleFailures {
			if qErr := database.QuarantineRadiusRetirement(w.db, intent.Id, w.workerID, claimToken, "max_cycle_failures", err.Error(), w.now()); qErr != nil {
				return fmt.Errorf("%w: %s exhausted (%v): %w", ErrRadiusRetirementRetryScheduleFailed, step, err, qErr)
			}
			return fmt.Errorf("RADIUS retirement %s quarantined after %d failures: %w", step, nextCycleFailures, err)
		}
		delay := w.backoffDelay(nextCycleFailures)
		retryAt := w.now().Add(delay)
		retryErr := database.RetryRadiusRetirement(w.db, intent.Id, w.workerID, claimToken, err.Error(), w.now(), retryAt)
		if retryErr != nil {
			return fmt.Errorf("%w: %s failed (%v): %w", ErrRadiusRetirementRetryScheduleFailed, step, err, retryErr)
		}
		return fmt.Errorf("RADIUS retirement %s failed; retry scheduled in %s: %w", step, delay, err)
	}
	if err := database.MarkRadiusRetirementStep(w.db, intent.Id, w.workerID, claimToken, step, w.now()); err != nil {
		// Leave the lease to expire. A new worker will replay this exact idempotency key.
		return fmt.Errorf("%w: persist RADIUS retirement %s completion: %w", ErrRadiusRetirementStepPersistFailed, step, err)
	}
	return nil
}
