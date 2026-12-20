//go:build linux

package service

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
)

type lifecycleDescriptorTestAdapter struct {
	descriptor database.CollectorSourceDescriptor
}

func (a lifecycleDescriptorTestAdapter) Descriptor() database.CollectorSourceDescriptor {
	return a.descriptor
}
func (lifecycleDescriptorTestAdapter) FetchBatch(context.Context, database.CollectorCursor) (database.CollectorSourceBatch, error) {
	return database.CollectorSourceBatch{}, nil
}
func (lifecycleDescriptorTestAdapter) Acknowledge(context.Context, string) error { return nil }

func TestNftQuotaSessionCoordinatorRejectsCollectorFromDifferentGeneration(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "generation-lifecycle-a")
	coordinator, err := NewNftQuotaSessionCoordinator(db, "generation-lifecycle-a",
		filepath.Join(t.TempDir(), "lifecycle.lock"), &fakeNftQuotaRuleManager{})
	if err != nil {
		t.Fatal(err)
	}

	engine := &database.CollectorEngine{
		DB: db,
		Adapter: lifecycleDescriptorTestAdapter{descriptor: database.CollectorSourceDescriptor{
			SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType,
			GenerationKey: "generation-lifecycle-b", StreamKey: nftQuotaStreamKey,
		}},
	}
	if err := coordinator.IngestCollectorOnce(context.Background(), engine); err == nil {
		t.Fatal("collector from a different generation must be rejected before ingestion")
	}
}
