package database

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestPrepareNftQuotaGenerationPersistsStableKernelRulesetIdentity(t *testing.T) {
	db := quotaTestDB(t, filepath.Join(t.TempDir(), "nft-generation.db"))
	if err := db.AutoMigrate(&model.CollectorSource{}, &model.CollectorGeneration{}); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	input := NftQuotaGenerationInput{
		SourceKey: "nft:local", SourceType: "nftables", NodeID: 0,
		InstanceKey: "local-panel", ProcessIdentity: "vpn-ui:nft-quota",
		KernelBootID: "boot-a", RulesetIdentity: "ruleset-a",
	}
	source, first, created, err := PrepareNftQuotaGeneration(db, input, now)
	if err != nil || !created {
		t.Fatalf("initial prepare: created=%v err=%v", created, err)
	}
	if source.Id == 0 || first.Id == 0 || first.State != model.CollectorGenerationReadyToActivate {
		t.Fatalf("incomplete persisted generation: source=%+v generation=%+v", source, first)
	}

	sourceAgain, second, created, err := PrepareNftQuotaGeneration(db, input, now.Add(time.Minute))
	if err != nil || created {
		t.Fatalf("same boot/ruleset must reuse generation: created=%v err=%v", created, err)
	}
	if sourceAgain.Id != source.Id || second.Id != first.Id || second.GenerationKey != first.GenerationKey {
		t.Fatalf("generation identity changed across process restart: first=%+v second=%+v", first, second)
	}

	rebooted := input
	rebooted.KernelBootID = "boot-b"
	_, _, _, err = PrepareNftQuotaGeneration(db, rebooted, now.Add(2*time.Minute))
	if !errors.Is(err, ErrNftQuotaGenerationTransition) {
		t.Fatalf("kernel reboot must require explicit prior-generation reconciliation, got %v", err)
	}
	var rows []model.CollectorGeneration
	if err := db.Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].State != model.CollectorGenerationReadyToActivate {
		t.Fatalf("failed transition modified prior generation: %+v", rows)
	}
}

func TestNftQuotaGenerationKeyChangesWithKernelOrRuleset(t *testing.T) {
	base, err := NftQuotaGenerationKey("boot-a", "ruleset-a")
	if err != nil {
		t.Fatal(err)
	}
	if same, _ := NftQuotaGenerationKey("boot-a", "ruleset-a"); same != base {
		t.Fatal("generation key is not deterministic")
	}
	if changed, _ := NftQuotaGenerationKey("boot-b", "ruleset-a"); changed == base {
		t.Fatal("kernel boot change did not change generation key")
	}
	if changed, _ := NftQuotaGenerationKey("boot-a", "ruleset-b"); changed == base {
		t.Fatal("ruleset change did not change generation key")
	}
	if _, err := NftQuotaGenerationKey("", "ruleset-a"); !errors.Is(err, ErrNftQuotaGenerationInput) {
		t.Fatalf("empty boot ID should fail, got %v", err)
	}
}
