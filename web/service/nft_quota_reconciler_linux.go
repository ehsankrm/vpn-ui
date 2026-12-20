//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

// NftQuotaRuleManager applies or removes one generation-scoped packet match.
// Implementations must preserve named counters when removing a match.
type NftQuotaRuleManager interface {
	AddQuotaClientAccounting(protocol, ipOrCIDR, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error)
	RemoveQuotaClientAccounting(binding NftQuotaRuleBinding) error
}

// NftQuotaRuleReconciler converges durable database intent to nftables while
// holding the host-wide advisory lock. It never uses Attach/Release return
// booleans to decide commands; the durable desired state is authoritative.
type NftQuotaRuleReconciler struct {
	db        *gorm.DB
	manager   NftQuotaRuleManager
	lockPath  string
	batchSize int
}

func NewNftQuotaRuleReconciler(db *gorm.DB, manager NftQuotaRuleManager, lockPath string) (*NftQuotaRuleReconciler, error) {
	if db == nil || manager == nil {
		return nil, errors.New("nft quota reconciler: database and rule manager are required")
	}
	if lockPath == "" {
		lockPath = defaultNftQuotaReconcileLockPath
	}
	return &NftQuotaRuleReconciler{db: db, manager: manager, lockPath: lockPath, batchSize: 100}, nil
}

// requireOpenNftQuotaGenerationBaseline prevents the first packet rule from being
// attached until a zero-charge checkpoint has been committed for this generation.
func (r *NftQuotaRuleReconciler) requireOpenNftQuotaGenerationBaseline(ctx context.Context, generationKey string) error {
	var generation model.CollectorGeneration
	err := r.db.WithContext(ctx).
		Joins("JOIN collector_sources ON collector_sources.id = collector_generations.source_id").
		Where("collector_sources.source_key = ? AND collector_generations.generation_key = ?", nftQuotaSourceKey, generationKey).
		First(&generation).Error
	if err != nil {
		return fmt.Errorf("nft quota reconciler: load generation baseline fence: %w", err)
	}
	if generation.State != model.CollectorGenerationOpen || generation.BaselineCapturedAt <= 0 {
		return fmt.Errorf("%w: generation %s has no committed baseline", ErrNftQuotaBaselineRequired, generationKey)
	}
	var checkpoint model.CollectorCheckpoint
	if err := r.db.WithContext(ctx).
		Where("source_id = ? AND generation_id = ? AND stream_key = ?", generation.SourceID, generation.Id, nftQuotaStreamKey).
		First(&checkpoint).Error; err != nil {
		return fmt.Errorf("%w: generation %s checkpoint is missing: %v", ErrNftQuotaBaselineRequired, generationKey, err)
	}
	if checkpoint.LastSequence < 0 || checkpoint.SnapshotJSON == "" {
		return fmt.Errorf("%w: generation %s checkpoint is not a zero-charge baseline", ErrNftQuotaBaselineRequired, generationKey)
	}
	return nil
}

// Reconcile applies every currently pending revision, then rereads the queue.
// Active rules are fenced by a durable zero-charge baseline.
// If a session transition commits while nft is being changed, the compare-and-swap
// acknowledgement fails and the newer desired revision is applied before return.
func (r *NftQuotaRuleReconciler) Reconcile(ctx context.Context) error {
	if r == nil || r.db == nil || r.manager == nil {
		return errors.New("nft quota reconciler: not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return withNftQuotaReconcileLock(ctx, r.lockPath, func() error {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			pending, err := database.ListPendingNftQuotaRuleReconciliations(r.db.WithContext(ctx), r.batchSize)
			if err != nil {
				return fmt.Errorf("nft quota reconciler: load pending desired state: %w", err)
			}
			if len(pending) == 0 {
				return nil
			}
			for _, row := range pending {
				if err := ctx.Err(); err != nil {
					return err
				}
				if row.RuleDesiredRevision <= row.RuleAppliedRevision {
					continue
				}
				rule := nftQuotaRuleBindingFromModel(row)
				switch row.State {
				case "active":
					if err := r.requireOpenNftQuotaGenerationBaseline(ctx, row.GenerationKey); err != nil {
						return err
					}
					applied, err := r.manager.AddQuotaClientAccounting(
						row.Protocol, row.MatchIP, row.GenerationKey, row.ClientIdentity, row.GroupID,
					)
					if err != nil {
						return fmt.Errorf("nft quota reconciler: apply binding %d revision %d: %w", row.Id, row.RuleDesiredRevision, err)
					}
					if applied.UpCounterName != row.UpCounterName || applied.DownCounterName != row.DownCounterName ||
						applied.MatchIP != row.MatchIP || applied.GenerationKey != row.GenerationKey ||
						applied.ClientIdentity != row.ClientIdentity || applied.GroupID != row.GroupID ||
						applied.Protocol != row.Protocol {
						return fmt.Errorf("nft quota reconciler: rule manager identity mismatch for binding %d", row.Id)
					}
				case "inactive":
					if err := r.manager.RemoveQuotaClientAccounting(rule); err != nil {
						return fmt.Errorf("nft quota reconciler: remove binding %d revision %d: %w", row.Id, row.RuleDesiredRevision, err)
					}
				default:
					return fmt.Errorf("nft quota reconciler: binding %d has unsupported desired state %q", row.Id, row.State)
				}
				_, err = database.MarkNftQuotaRuleRevisionApplied(
					r.db.WithContext(ctx), row.Id, row.RuleDesiredRevision, time.Now(),
				)
				if err != nil {
					return fmt.Errorf("nft quota reconciler: acknowledge binding %d revision %d: %w", row.Id, row.RuleDesiredRevision, err)
				}
				// A false compare-and-swap means a newer desired revision won the
				// race. The next queue read will apply it; never acknowledge stale work.
			}
		}
	})
}

func nftQuotaRuleBindingFromModel(row model.NftQuotaBinding) NftQuotaRuleBinding {
	return NftQuotaRuleBinding{
		ClientIdentity:  row.ClientIdentity,
		GroupID:         row.GroupID,
		GenerationKey:   row.GenerationKey,
		Protocol:        row.Protocol,
		MatchIP:         row.MatchIP,
		UpCounterName:   row.UpCounterName,
		DownCounterName: row.DownCounterName,
	}
}
