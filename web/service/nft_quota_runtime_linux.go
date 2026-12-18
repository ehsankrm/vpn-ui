//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

// RunLocalNftQuotaCollectorOnce performs one guarded local NFT accounting cycle.
// It is intentionally dormant until the prepared generation has an open,
// zero-charge baseline and at least one durable active binding.
func RunLocalNftQuotaCollectorOnce(ctx context.Context, db *gorm.DB, generationKey string) error {
	if db == nil || generationKey == "" {
		return errors.New("nft quota runtime: database and generation are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var source model.CollectorSource
	if err := db.WithContext(ctx).Where("source_key = ?", nftQuotaSourceKey).First(&source).Error; err != nil {
		return fmt.Errorf("nft quota runtime: load source: %w", err)
	}
	var generation model.CollectorGeneration
	if err := db.WithContext(ctx).
		Where("source_id = ? AND generation_key = ?", source.Id, generationKey).
		First(&generation).Error; err != nil {
		return fmt.Errorf("nft quota runtime: load generation: %w", err)
	}
	if generation.State != model.CollectorGenerationOpen || generation.BaselineCapturedAt <= 0 {
		return nil
	}

	var checkpoint model.CollectorCheckpoint
	if err := db.WithContext(ctx).
		Where("source_id = ? AND generation_id = ? AND stream_key = ?", source.Id, generation.Id, nftQuotaStreamKey).
		First(&checkpoint).Error; err != nil {
		return fmt.Errorf("nft quota runtime: load baseline checkpoint: %w", err)
	}
	if checkpoint.SnapshotJSON == "" {
		return ErrNftQuotaBaselineRequired
	}

	var activeBindings int64
	if err := db.WithContext(ctx).Model(&model.NftQuotaBinding{}).
		Where("generation_key = ? AND state = ?", generationKey, "active").
		Count(&activeBindings).Error; err != nil {
		return fmt.Errorf("nft quota runtime: count active bindings: %w", err)
	}
	if activeBindings == 0 {
		return nil
	}

	reader := &LinuxNftQuotaSnapshotReader{
		Registry: &GormNftQuotaBindingRegistry{DB: db, GenerationKey: generationKey},
	}
	descriptor := database.CollectorSourceDescriptor{
		SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType,
		NodeID: source.NodeID, InstanceKey: source.InstanceKey,
		GenerationKey: generationKey, ProcessIdentity: localNftQuotaProcessIdentity,
		StreamKey: nftQuotaStreamKey,
	}
	adapter, err := NewNftQuotaAdapter(db, descriptor, reader)
	if err != nil {
		return err
	}
	engine := &database.CollectorEngine{
		DB: db, Adapter: adapter, Mapper: &database.NftQuotaEventMapper{DB: db},
	}
	coordinator, err := NewNftQuotaSessionCoordinator(db, generationKey, "", &NftService{})
	if err != nil {
		return err
	}
	err = coordinator.IngestCollectorOnce(ctx, engine)
	if errors.Is(err, ErrNftQuotaNoTraffic) {
		return nil
	}
	return err
}
