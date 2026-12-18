//go:build linux

package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestPrepareLocalNftQuotaGenerationPersistsAndReusesStableIdentity(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	if err := db.AutoMigrate(&model.CollectorSource{}, &model.CollectorGeneration{}); err != nil {
		t.Fatal(err)
	}
	bootPath := filepath.Join(t.TempDir(), "boot_id")
	if err := os.WriteFile(bootPath, []byte("boot-test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	table := []byte(`{"nftables":[
		{"table":{"family":"ip","name":"vpn"}},
		{"chain":{"family":"ip","table":"vpn","name":"input","hook":"input","prio":0,"policy":"accept"}}
	]}`)
	runner := &nftQuotaTestRunner{outputs: [][]byte{table, table}}
	now := time.Unix(1700000000, 0)
	_, first, err := PrepareLocalNftQuotaGeneration(context.Background(), db, runner, bootPath, now)
	if err != nil {
		t.Fatal(err)
	}
	_, second, err := PrepareLocalNftQuotaGeneration(context.Background(), db, runner, bootPath, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if first.Id == 0 || first.Id != second.Id || first.GenerationKey != second.GenerationKey {
		t.Fatalf("same kernel/ruleset should reuse generation: first=%+v second=%+v", first, second)
	}
	if first.State != model.CollectorGenerationReadyToActivate {
		t.Fatalf("generation must remain inactive until baseline capture, got %q", first.State)
	}
	var generations int64
	if err := db.Model(&model.CollectorGeneration{}).Count(&generations).Error; err != nil {
		t.Fatal(err)
	}
	if generations != 1 {
		t.Fatalf("expected one durable generation row, got %d", generations)
	}
}

func TestPrepareLocalNftQuotaGenerationDoesNotRotateOnKernelChange(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	if err := db.AutoMigrate(&model.CollectorSource{}, &model.CollectorGeneration{}); err != nil {
		t.Fatal(err)
	}
	bootPath := filepath.Join(t.TempDir(), "boot_id")
	if err := os.WriteFile(bootPath, []byte("boot-a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	table := []byte(`{"nftables":[{"table":{"family":"ip","name":"vpn"}}]}`)
	firstRunner := &nftQuotaTestRunner{outputs: [][]byte{table}}
	_, _, err := PrepareLocalNftQuotaGeneration(context.Background(), db, firstRunner, bootPath, time.Unix(100, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bootPath, []byte("boot-b\n"), 0600); err != nil {
		t.Fatal(err)
	}
	secondRunner := &nftQuotaTestRunner{outputs: [][]byte{table}}
	if _, _, err := PrepareLocalNftQuotaGeneration(context.Background(), db, secondRunner, bootPath, time.Unix(200, 0)); err == nil {
		t.Fatal("kernel change must require explicit prior-generation reconciliation")
	}
	var generations int64
	if err := db.Model(&model.CollectorGeneration{}).Count(&generations).Error; err != nil {
		t.Fatal(err)
	}
	if generations != 1 {
		t.Fatalf("failed transition must not create another generation, got %d", generations)
	}
}
