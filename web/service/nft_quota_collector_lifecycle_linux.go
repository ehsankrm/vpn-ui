//go:build linux

package service

import (
	"context"
	"errors"

	"github.com/mhsanaei/3x-ui/v2/database"
)

// IngestCollectorOnce serializes source collection/commit with authenticated
// session lifecycle and open-generation baseline extension. All NFT collector
// workers must use this entry point rather than invoking CollectorEngine directly.
func (c *NftQuotaSessionCoordinator) IngestCollectorOnce(ctx context.Context, engine *database.CollectorEngine) error {
	if c == nil || c.db == nil || c.reconciler == nil || engine == nil || engine.Adapter == nil {
		return errors.New("nft quota collector lifecycle: coordinator and collector engine are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	descriptor := engine.Adapter.Descriptor()
	if descriptor.SourceKey != nftQuotaSourceKey || descriptor.SourceType != nftQuotaSourceType ||
		descriptor.GenerationKey != c.generation || descriptor.StreamKey != nftQuotaStreamKey {
		return errors.New("nft quota collector lifecycle: adapter identity does not match coordinator generation")
	}
	return c.withLifecycleLock(ctx, func() error {
		return engine.IngestOnce(ctx)
	})
}
