package database

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var (
	ErrNftQuotaGenerationInput      = errors.New("nft quota generation: invalid identity")
	ErrNftQuotaGenerationTransition = errors.New("nft quota generation: previous generation requires explicit reconciliation")
)

type NftQuotaGenerationInput struct {
	SourceKey       string
	SourceType      string
	NodeID          int
	InstanceKey     string
	ProcessIdentity string
	KernelBootID    string
	RulesetIdentity string
}

// NftQuotaGenerationKey fences cumulative counters to one kernel boot and one
// normalized nft ruleset. It is stable across panel-process restarts, but changes
// whenever volatile kernel counters or the managed ruleset are recreated.
func NftQuotaGenerationKey(kernelBootID, rulesetIdentity string) (string, error) {
	kernelBootID = strings.TrimSpace(kernelBootID)
	rulesetIdentity = strings.TrimSpace(rulesetIdentity)
	if kernelBootID == "" || rulesetIdentity == "" {
		return "", ErrNftQuotaGenerationInput
	}
	sum := sha256.Sum256([]byte(kernelBootID + "\x00" + rulesetIdentity))
	return "nft-" + hex.EncodeToString(sum[:16]), nil
}

// PrepareNftQuotaGeneration creates or reuses the durable source/generation
// identity. It never silently rotates an open generation: the caller must first
// reconcile its last cumulative sample or explicitly mark it LOST.
func PrepareNftQuotaGeneration(gdb *gorm.DB, in NftQuotaGenerationInput, now time.Time) (model.CollectorSource, model.CollectorGeneration, bool, error) {
	var source model.CollectorSource
	var generation model.CollectorGeneration
	if gdb == nil {
		return source, generation, false, ErrNftQuotaGenerationInput
	}
	in.SourceKey = strings.TrimSpace(in.SourceKey)
	in.SourceType = strings.TrimSpace(in.SourceType)
	in.InstanceKey = strings.TrimSpace(in.InstanceKey)
	in.ProcessIdentity = strings.TrimSpace(in.ProcessIdentity)
	in.KernelBootID = strings.TrimSpace(in.KernelBootID)
	in.RulesetIdentity = strings.TrimSpace(in.RulesetIdentity)
	if in.SourceKey == "" || in.SourceType != "nftables" || in.ProcessIdentity == "" ||
		in.KernelBootID == "" || in.RulesetIdentity == "" {
		return source, generation, false, ErrNftQuotaGenerationInput
	}
	key, err := NftQuotaGenerationKey(in.KernelBootID, in.RulesetIdentity)
	if err != nil {
		return source, generation, false, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	created := false
	err = gdb.Transaction(func(tx *gorm.DB) error {
		lookupErr := tx.Where("source_key = ?", in.SourceKey).First(&source).Error
		if errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			source = model.CollectorSource{
				SourceKey: in.SourceKey, SourceType: in.SourceType, NodeID: in.NodeID,
				InstanceKey: in.InstanceKey, State: model.CollectorSourceActive,
				CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
			}
			if err := tx.Create(&source).Error; err != nil {
				return err
			}
		} else if lookupErr != nil {
			return lookupErr
		} else if source.SourceType != in.SourceType || source.NodeID != in.NodeID ||
			source.InstanceKey != in.InstanceKey || source.State != model.CollectorSourceActive {
			return fmt.Errorf("%w: source key is bound to another or inactive source", ErrNftQuotaGenerationInput)
		}

		lookupErr = tx.Where("source_id = ? AND generation_key = ?", source.Id, key).First(&generation).Error
		if lookupErr == nil {
			if generation.ProcessIdentity != in.ProcessIdentity ||
				generation.KernelBootID != in.KernelBootID ||
				generation.RulesetIdentity != in.RulesetIdentity ||
				(generation.State != model.CollectorGenerationReadyToActivate && generation.State != model.CollectorGenerationOpen) {
				return fmt.Errorf("%w: generation key exists with incompatible state or identity", ErrNftQuotaGenerationInput)
			}
			return nil
		}
		if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return lookupErr
		}

		var active model.CollectorGeneration
		err := tx.Where("source_id = ? AND state IN ?", source.Id, []string{
			model.CollectorGenerationPreparing,
			model.CollectorGenerationReadyToActivate,
			model.CollectorGenerationOpen,
		}).Order("id desc").First(&active).Error
		if err == nil {
			return fmt.Errorf("%w: active generation %s must be reconciled before preparing %s",
				ErrNftQuotaGenerationTransition, active.GenerationKey, key)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		generation = model.CollectorGeneration{
			SourceID: source.Id, GenerationKey: key, ProcessIdentity: in.ProcessIdentity,
			KernelBootID: in.KernelBootID, RulesetIdentity: in.RulesetIdentity,
			State: model.CollectorGenerationReadyToActivate, CreatedAt: now.Unix(),
		}
		if err := tx.Create(&generation).Error; err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return model.CollectorSource{}, model.CollectorGeneration{}, false, err
	}
	return source, generation, created, nil
}
