//go:build linux

package service

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type fakeNftQuotaRuleManager struct {
	mu               sync.Mutex
	addCalls         int
	removeCalls      int
	protocolOverride string
	onAdd            func() error
}

func (m *fakeNftQuotaRuleManager) EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return NftQuotaRuleBinding{Protocol: protocol, GenerationKey: generationKey, ClientIdentity: clientIdentity, GroupID: groupID, UpCounterName: up, DownCounterName: down}, nil
}

func (m *fakeNftQuotaRuleManager) AddQuotaClientAccounting(protocol, ipOrCIDR, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	m.mu.Lock()
	m.addCalls++
	hook := m.onAdd
	m.onAdd = nil
	m.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return NftQuotaRuleBinding{}, err
		}
	}
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return NftQuotaRuleBinding{
		ClientIdentity: clientIdentity, GroupID: groupID, GenerationKey: generationKey,
		Protocol: func() string {
			if m.protocolOverride != "" {
				return m.protocolOverride
			}
			return protocol
		}(), MatchIP: ipOrCIDR, UpCounterName: up, DownCounterName: down,
	}, nil
}

func (m *fakeNftQuotaRuleManager) RemoveQuotaClientAccounting(_ NftQuotaRuleBinding) error {
	m.mu.Lock()
	m.removeCalls++
	m.mu.Unlock()
	return nil
}

func openNftQuotaReconcilerTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "nft-reconciler.db")+"?_journal_mode=WAL&_busy_timeout=10000"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.NftQuotaBinding{}, &model.NftQuotaBindingSession{}, &model.NftQuotaSessionAlias{}, &model.CollectorSource{}, &model.CollectorGeneration{}, &model.CollectorCheckpoint{}, &model.NFTCollectorPendingBatch{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func attachReconcilerTestSession(t *testing.T, db *gorm.DB) (model.NftQuotaBinding, string) {
	t.Helper()
	source := model.CollectorSource{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local", State: model.CollectorSourceActive}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	generation := model.CollectorGeneration{SourceID: source.Id, GenerationKey: "generation-a", State: model.CollectorGenerationOpen, BaselineCapturedAt: 50}
	if err := db.Create(&generation).Error; err != nil {
		t.Fatal(err)
	}
	checkpoint := model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id, StreamKey: nftQuotaStreamKey, LastSequence: 0, SnapshotJSON: `{"version":1,"clients":[]}`, UpdatedAt: 50}
	if err := db.Create(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	up, down, err := nftQuotaCounterNames("wgc", "generation-a", "account:42", 7)
	if err != nil {
		t.Fatal(err)
	}
	input := database.NftQuotaBindingInput{
		GenerationKey: "generation-a", Protocol: "wgc", MatchIP: "10.7.0.2",
		ClientIdentity: "account:42", GroupID: 7, UpCounterName: up,
		DownCounterName: down, SessionKey: "session-a",
	}
	binding, _, err := database.AttachNftQuotaBindingSession(db, input, time.Unix(100, 0))
	if err != nil {
		t.Fatal(err)
	}
	return binding, input.SessionKey
}

func TestNftQuotaRuleReconcilerAppliesAndRemovesDurableDesiredState(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	binding, sessionKey := attachReconcilerTestSession(t, db)
	manager := &fakeNftQuotaRuleManager{}
	reconciler, err := NewNftQuotaRuleReconciler(db, manager, filepath.Join(t.TempDir(), "reconcile.lock"))
	if err != nil {
		t.Fatal(err)
	}

	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	var stored model.NftQuotaBinding
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RuleDesiredRevision != 1 || stored.RuleAppliedRevision != 1 {
		t.Fatalf("active revision desired/applied=%d/%d, want 1/1", stored.RuleDesiredRevision, stored.RuleAppliedRevision)
	}
	if manager.addCalls != 1 || manager.removeCalls != 0 {
		t.Fatalf("first reconcile calls add/remove=%d/%d, want 1/0", manager.addCalls, manager.removeCalls)
	}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if manager.addCalls != 1 || manager.removeCalls != 0 {
		t.Fatalf("idempotent reconcile repeated nft commands: add/remove=%d/%d", manager.addCalls, manager.removeCalls)
	}

	if _, err := database.ReleaseNftQuotaBindingSession(db, sessionKey, time.Unix(200, 0)); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.State != "inactive" || stored.RuleDesiredRevision != 2 || stored.RuleAppliedRevision != 2 {
		t.Fatalf("inactive revision state=%s desired/applied=%d/%d", stored.State, stored.RuleDesiredRevision, stored.RuleAppliedRevision)
	}
	if manager.addCalls != 1 || manager.removeCalls != 1 {
		t.Fatalf("release reconcile calls add/remove=%d/%d, want 1/1", manager.addCalls, manager.removeCalls)
	}
	if stored.UpCounterName != binding.UpCounterName || stored.DownCounterName != binding.DownCounterName {
		t.Fatal("removing the packet match must preserve named counter identities")
	}
}

func TestNftQuotaRuleReconcilerConvergesWhenDesiredStateChangesDuringApply(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	binding, sessionKey := attachReconcilerTestSession(t, db)
	manager := &fakeNftQuotaRuleManager{}
	manager.onAdd = func() error {
		_, err := database.ReleaseNftQuotaBindingSession(db, sessionKey, time.Unix(300, 0))
		return err
	}
	reconciler, err := NewNftQuotaRuleReconciler(db, manager, filepath.Join(t.TempDir(), "reconcile.lock"))
	if err != nil {
		t.Fatal(err)
	}

	if err := reconciler.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	var stored model.NftQuotaBinding
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.State != "inactive" || stored.RuleDesiredRevision != 2 || stored.RuleAppliedRevision != 2 {
		t.Fatalf("reconciler did not converge to latest desired state: state=%s desired/applied=%d/%d",
			stored.State, stored.RuleDesiredRevision, stored.RuleAppliedRevision)
	}
	if manager.addCalls != 1 || manager.removeCalls != 1 {
		t.Fatalf("stale revision must be followed by latest removal: add/remove=%d/%d", manager.addCalls, manager.removeCalls)
	}
}

func TestNftQuotaRuleReconcilerBlocksActivationUntilBaselineIsCommitted(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	binding, _ := attachReconcilerTestSession(t, db)
	var generation model.CollectorGeneration
	if err := db.Where("generation_key = ?", "generation-a").First(&generation).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&generation).Updates(map[string]any{"state": model.CollectorGenerationReadyToActivate, "baseline_captured_at": 0}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("generation_id = ?", generation.Id).Delete(&model.CollectorCheckpoint{}).Error; err != nil {
		t.Fatal(err)
	}
	manager := &fakeNftQuotaRuleManager{}
	reconciler, err := NewNftQuotaRuleReconciler(db, manager, filepath.Join(t.TempDir(), "reconcile.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Reconcile(context.Background()); err == nil {
		t.Fatal("active packet rule was applied before baseline capture")
	}
	if manager.addCalls != 0 {
		t.Fatalf("packet rules added before baseline: %d", manager.addCalls)
	}
	var stored model.NftQuotaBinding
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RuleAppliedRevision != 0 {
		t.Fatalf("unbaselined rule acknowledged at revision %d", stored.RuleAppliedRevision)
	}
}

func TestNftQuotaRuleReconcilerRejectsProtocolIdentityMismatch(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	binding, _ := attachReconcilerTestSession(t, db)
	manager := &fakeNftQuotaRuleManager{protocolOverride: "pptp"}
	reconciler, err := NewNftQuotaRuleReconciler(db, manager, filepath.Join(t.TempDir(), "reconcile.lock"))
	if err != nil {
		t.Fatal(err)
	}

	if err := reconciler.Reconcile(context.Background()); err == nil {
		t.Fatal("reconciler must reject a rule manager binding with a different protocol")
	}
	var stored model.NftQuotaBinding
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RuleAppliedRevision != 0 {
		t.Fatalf("mismatched protocol must not be acknowledged; applied revision=%d", stored.RuleAppliedRevision)
	}
}

type fakeNftQuotaCounterProvisioner struct {
	calls int
}

func (p *fakeNftQuotaCounterProvisioner) EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	p.calls++
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return NftQuotaRuleBinding{Protocol: protocol, GenerationKey: generationKey, ClientIdentity: clientIdentity,
		GroupID: groupID, UpCounterName: up, DownCounterName: down}, nil
}

func TestNftQuotaSessionCoordinatorPreparesCountersWithoutActivatingRules(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	binding, _ := attachReconcilerTestSession(t, db)
	var generation model.CollectorGeneration
	if err := db.Where("generation_key = ?", "generation-a").First(&generation).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&generation).Updates(map[string]any{"state": model.CollectorGenerationReadyToActivate, "baseline_captured_at": 0}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("generation_id = ?", generation.Id).Delete(&model.CollectorCheckpoint{}).Error; err != nil {
		t.Fatal(err)
	}

	manager := &fakeNftQuotaRuleManager{}
	provisioner := &fakeNftQuotaCounterProvisioner{}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "generation-a", filepath.Join(t.TempDir(), "prepare.lock"), manager)
	if err != nil {
		t.Fatal(err)
	}
	// The production manager implements this optional capability. Wrap the test
	// manager with a combined fake so counter provisioning and rule application
	// remain independently observable.
	combined := &combinedNftQuotaTestManager{fakeNftQuotaRuleManager: manager, fakeNftQuotaCounterProvisioner: provisioner}
	coordinator.reconciler.manager = combined
	if err := coordinator.PrepareCounters(context.Background()); err != nil {
		t.Fatal(err)
	}
	if provisioner.calls != 1 {
		t.Fatalf("counter provisioning calls=%d, want 1", provisioner.calls)
	}
	if manager.addCalls != 0 || manager.removeCalls != 0 {
		t.Fatalf("counter preparation must not attach or remove packet rules: add/remove=%d/%d", manager.addCalls, manager.removeCalls)
	}
	var stored model.NftQuotaBinding
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RuleAppliedRevision != 0 {
		t.Fatalf("counter preparation must not acknowledge rule revision: %+v", stored)
	}
}

type combinedNftQuotaTestManager struct {
	*fakeNftQuotaRuleManager
	*fakeNftQuotaCounterProvisioner
}

// Resolve the duplicate promoted method explicitly: the combined fake keeps
// rule application and counter provisioning independently observable.
func (m *combinedNftQuotaTestManager) EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	return m.fakeNftQuotaCounterProvisioner.EnsureQuotaClientCounters(protocol, generationKey, clientIdentity, groupID)
}

type fakeNftQuotaSnapshotReader struct {
	snapshots []nftQuotaClientSnapshot
	err       error
}

func (r *fakeNftQuotaSnapshotReader) ReadQuotaSnapshots(context.Context) ([]nftQuotaClientSnapshot, error) {
	return append([]nftQuotaClientSnapshot(nil), r.snapshots...), r.err
}

func TestNftQuotaSessionCoordinatorCapturesBaselineBeforeActivatingRules(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	binding, _ := attachReconcilerTestSession(t, db)
	var generation model.CollectorGeneration
	if err := db.Where("generation_key = ?", "generation-a").First(&generation).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&generation).Updates(map[string]any{
		"state": model.CollectorGenerationReadyToActivate, "baseline_captured_at": 0,
		"kernel_boot_id": "boot-a", "ruleset_identity": "rules-a",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("generation_id = ?", generation.Id).Delete(&model.CollectorCheckpoint{}).Error; err != nil {
		t.Fatal(err)
	}

	ruleManager := &fakeNftQuotaRuleManager{}
	provisioner := &fakeNftQuotaCounterProvisioner{}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "generation-a", filepath.Join(t.TempDir(), "baseline.lock"), ruleManager)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.reconciler.manager = &combinedNftQuotaTestManager{
		fakeNftQuotaRuleManager: ruleManager, fakeNftQuotaCounterProvisioner: provisioner,
	}
	reader := &fakeNftQuotaSnapshotReader{snapshots: []nftQuotaClientSnapshot{{
		ClientIdentity: binding.ClientIdentity, GroupID: binding.GroupID,
		Counters: nftQuotaCounterSnapshot{
			Identity: nftQuotaCounterIdentity{KernelBootID: "boot-a", RulesetIdentity: "rules-a",
				GenerationKey: "generation-a", UpCounterName: binding.UpCounterName, DownCounterName: binding.DownCounterName},
			Up: nftQuotaCounterValue{Packets: 2, Bytes: 120}, Down: nftQuotaCounterValue{Packets: 3, Bytes: 340},
		},
	}}}
	if err := coordinator.CaptureBaselineWithReader(context.Background(), reader); err != nil {
		t.Fatal(err)
	}
	if provisioner.calls != 1 {
		t.Fatalf("provision calls=%d, want 1", provisioner.calls)
	}
	if ruleManager.addCalls != 1 || ruleManager.removeCalls != 0 {
		t.Fatalf("packet rules should activate once after baseline: add/remove=%d/%d", ruleManager.addCalls, ruleManager.removeCalls)
	}
	var stored model.CollectorGeneration
	if err := db.First(&stored, generation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.State != model.CollectorGenerationOpen || stored.BaselineCapturedAt <= 0 ||
		stored.BaselineUpBytes != 120 || stored.BaselineDownBytes != 340 {
		t.Fatalf("generation baseline metadata incorrect: %+v", stored)
	}
	var checkpoint model.CollectorCheckpoint
	if err := db.Where("generation_id = ?", generation.Id).First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.LastSequence != 0 || checkpoint.SnapshotJSON == "" {
		t.Fatalf("zero-charge checkpoint missing: %+v", checkpoint)
	}
}
