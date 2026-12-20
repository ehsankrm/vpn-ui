//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func seedOpenCoordinatorTestGeneration(t *testing.T, db *gorm.DB, generationKey string) {
	t.Helper()
	var source model.CollectorSource
	err := db.Where("source_key = ?", nftQuotaSourceKey).First(&source).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		source = model.CollectorSource{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local", State: model.CollectorSourceActive}
		if err := db.Create(&source).Error; err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	generation := model.CollectorGeneration{SourceID: source.Id, GenerationKey: generationKey,
		State: model.CollectorGenerationOpen, BaselineCapturedAt: 50, KernelBootID: "boot-test", RulesetIdentity: "rules-test"}
	if err := db.Create(&generation).Error; err != nil {
		t.Fatal(err)
	}
	checkpoint := model.CollectorCheckpoint{SourceID: source.Id, GenerationID: generation.Id,
		StreamKey: nftQuotaStreamKey, LastSequence: 0, SnapshotJSON: `{"version":1,"clients":[]}`, UpdatedAt: 50}
	if err := db.Create(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
}

type databaseNftQuotaSnapshotReader struct {
	db            *gorm.DB
	generationKey string
}

func (r *databaseNftQuotaSnapshotReader) ReadQuotaSnapshots(ctx context.Context) ([]nftQuotaClientSnapshot, error) {
	var generation model.CollectorGeneration
	if err := r.db.WithContext(ctx).Where("generation_key = ?", r.generationKey).First(&generation).Error; err != nil {
		return nil, err
	}
	var bindings []model.NftQuotaBinding
	if err := r.db.WithContext(ctx).Where("generation_key = ? AND state = ?", r.generationKey, "active").Order("id asc").Find(&bindings).Error; err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	snapshots := make([]nftQuotaClientSnapshot, 0, len(bindings))
	for _, binding := range bindings {
		key := binding.ClientIdentity + "|" + fmt.Sprint(binding.GroupID)
		if seen[key] {
			continue
		}
		seen[key] = true
		snapshots = append(snapshots, nftQuotaClientSnapshot{
			ClientIdentity: binding.ClientIdentity, GroupID: binding.GroupID,
			Counters: nftQuotaCounterSnapshot{
				Identity: nftQuotaCounterIdentity{KernelBootID: generation.KernelBootID, RulesetIdentity: generation.RulesetIdentity,
					GenerationKey: r.generationKey, UpCounterName: binding.UpCounterName, DownCounterName: binding.DownCounterName},
			},
		})
	}
	return snapshots, nil
}
func configureCoordinatorTestDependencies(t *testing.T, db *gorm.DB, coordinator *NftQuotaSessionCoordinator, manager NftQuotaRuleManager) {
	t.Helper()
	coordinator.snapshotReader = &databaseNftQuotaSnapshotReader{db: db, generationKey: coordinator.generation}
	if _, ok := manager.(NftQuotaCounterProvisioner); !ok {
		t.Fatal("test rule manager must implement counter provisioner")
	}
}

func TestNftQuotaBindingSessionKeyIsStableAndIdentityScoped(t *testing.T) {
	coordinator := &NftQuotaSessionCoordinator{generation: "generation-a"}
	key, err := coordinator.BindingSessionKey("WG-C", "10.77.0.0/24", "alice@example.test", 12)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := coordinator.BindingSessionKey("wg-c", "10.77.0.0/24", "alice@example.test", 12)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := coordinator.BindingSessionKey("wg-c", "10.77.0.7/24", "alice@example.test", 12)
	if err != nil {
		t.Fatal(err)
	}
	if key != retry || key != canonical {
		t.Fatalf("same account/group/CIDR must have stable key: %q %q %q", key, retry, canonical)
	}
	for name, input := range map[string]struct {
		protocol, ip, client string
		group                int
	}{
		"protocol": {"awg", "10.77.0.0/24", "alice@example.test", 12},
		"group":    {"wg-c", "10.77.0.0/24", "alice@example.test", 13},
		"client":   {"wg-c", "10.77.0.0/24", "bob@example.test", 12},
		"address":  {"wg-c", "10.78.0.0/24", "alice@example.test", 12},
	} {
		t.Run(name, func(t *testing.T) {
			other, err := coordinator.BindingSessionKey(input.protocol, input.ip, input.client, input.group)
			if err != nil {
				t.Fatal(err)
			}
			if other == key {
				t.Fatalf("different %s must have a different key", name)
			}
		})
	}
	otherGeneration := &NftQuotaSessionCoordinator{generation: "generation-b"}
	other, err := otherGeneration.BindingSessionKey("wg-c", "10.77.0.0/24", "alice@example.test", 12)
	if err != nil {
		t.Fatal(err)
	}
	if other == key {
		t.Fatal("different kernel generation must have a different key")
	}
}

func TestNftQuotaBindingSessionKeyRejectsInvalidIdentity(t *testing.T) {
	coordinator := &NftQuotaSessionCoordinator{generation: "generation-a"}
	cases := []struct {
		protocol, ip, client string
		group                int
	}{
		{"wg-c", "2001:db8::1", "alice@example.test", 12},
		{"wg-c", "not-an-ip", "alice@example.test", 12},
		{"wg-c", "10.77.0.1", "", 12},
		{"wg-c", "10.77.0.1", "alice@example.test", 0},
	}
	for _, input := range cases {
		if _, err := coordinator.BindingSessionKey(input.protocol, input.ip, input.client, input.group); err == nil {
			t.Fatalf("expected invalid identity to fail: %+v", input)
		}
	}
}

func TestNftQuotaSessionCoordinatorFirstAttachCapturesBaselineBeforeRules(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	source := model.CollectorSource{SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local", State: model.CollectorSourceActive}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	generation := model.CollectorGeneration{SourceID: source.Id, GenerationKey: "first-attach-generation",
		State: model.CollectorGenerationReadyToActivate, KernelBootID: "boot-first", RulesetIdentity: "rules-first"}
	if err := db.Create(&generation).Error; err != nil {
		t.Fatal(err)
	}

	ruleManager := &fakeNftQuotaRuleManager{}
	provisioner := &fakeNftQuotaCounterProvisioner{}
	combined := &combinedNftQuotaTestManager{fakeNftQuotaRuleManager: ruleManager, fakeNftQuotaCounterProvisioner: provisioner}
	coordinator, err := NewNftQuotaSessionCoordinator(db, generation.GenerationKey, filepath.Join(t.TempDir(), "first-attach.lock"), combined)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.snapshotReader = &databaseNftQuotaSnapshotReader{db: db, generationKey: generation.GenerationKey}

	binding, err := coordinator.Attach(context.Background(), "l2tp", "10.44.0.21", "email:first@example.test", 9, "first-session")
	if err != nil {
		t.Fatal(err)
	}
	if binding.Id == 0 {
		t.Fatal("first attach did not persist its binding")
	}
	if provisioner.calls != 1 {
		t.Fatalf("counter provisions=%d, want 1", provisioner.calls)
	}
	if ruleManager.addCalls != 1 || ruleManager.removeCalls != 0 {
		t.Fatalf("first attach should install exactly one rule after baseline: add/remove=%d/%d", ruleManager.addCalls, ruleManager.removeCalls)
	}
	var stored model.CollectorGeneration
	if err := db.First(&stored, generation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.State != model.CollectorGenerationOpen || stored.BaselineCapturedAt <= 0 ||
		stored.KernelBootID != "boot-first" || stored.RulesetIdentity != "rules-first" {
		t.Fatalf("first attach did not open a fenced generation baseline: %+v", stored)
	}
	var checkpoint model.CollectorCheckpoint
	if err := db.Where("generation_id = ?", generation.Id).First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.LastSequence != 0 || checkpoint.SnapshotJSON == "" {
		t.Fatalf("first attach must commit a zero-sequence checkpoint: %+v", checkpoint)
	}
	var persisted model.NftQuotaBinding
	if err := db.First(&persisted, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.RuleAppliedRevision != persisted.RuleDesiredRevision {
		t.Fatalf("first attach rules not reconciled after baseline: %+v", persisted)
	}
}

func TestNftQuotaSessionCoordinatorAttachesAndReleasesAuthenticatedSessions(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "radius-generation-a")
	manager := &fakeNftQuotaRuleManager{}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "radius-generation-a", filepath.Join(t.TempDir(), "coordinator.lock"), manager)
	if err != nil {
		t.Fatal(err)
	}
	configureCoordinatorTestDependencies(t, db, coordinator, manager)

	first, err := coordinator.Attach(context.Background(), "l2tp", "10.44.0.2", "email:alice@example.test", 9, "radius:l2tp:session-a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := coordinator.Attach(context.Background(), "l2tp", "10.44.0.3", "email:alice@example.test", 9, "radius:l2tp:session-b")
	if err != nil {
		t.Fatal(err)
	}
	if first.UpCounterName != second.UpCounterName || first.DownCounterName != second.DownCounterName {
		t.Fatalf("same client/group must share cumulative counters: first=%+v second=%+v", first, second)
	}
	if manager.addCalls != 2 || manager.removeCalls != 0 {
		t.Fatalf("two IP matches should be installed with shared counters; add/remove=%d/%d", manager.addCalls, manager.removeCalls)
	}

	if err := coordinator.Release(context.Background(), "radius:l2tp:session-a"); err != nil {
		t.Fatal(err)
	}
	if manager.removeCalls != 1 {
		t.Fatalf("first session release should remove only its IP match; removes=%d", manager.removeCalls)
	}
	if err := coordinator.Release(context.Background(), "radius:l2tp:session-b"); err != nil {
		t.Fatal(err)
	}
	if manager.removeCalls != 2 {
		t.Fatalf("last session release should remove its IP match; removes=%d", manager.removeCalls)
	}
	if err := coordinator.Release(context.Background(), "radius:l2tp:session-b"); err != nil {
		t.Fatal(err)
	}
	if manager.removeCalls != 2 {
		t.Fatalf("duplicate release must not repeat nft removal; removes=%d", manager.removeCalls)
	}

	var bindings []model.NftQuotaBinding
	if err := db.Order("match_ip asc").Find(&bindings).Error; err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 2 {
		t.Fatalf("got %d binding rows, want 2", len(bindings))
	}
	for _, binding := range bindings {
		if binding.State != "inactive" || binding.RuleDesiredRevision != 2 || binding.RuleAppliedRevision != 2 {
			t.Fatalf("binding did not converge to inactive state: %+v", binding)
		}
	}
}

func TestNftQuotaSessionCoordinatorKeepsPendingIntentWhenNFTApplyFails(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "radius-generation-a")
	manager := &failingNftQuotaRuleManager{fail: true}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "radius-generation-a", filepath.Join(t.TempDir(), "coordinator.lock"), manager)
	if err != nil {
		t.Fatal(err)
	}
	configureCoordinatorTestDependencies(t, db, coordinator, manager)

	binding, err := coordinator.Attach(context.Background(), "l2tp", "10.44.0.8", "email:bob@example.test", 9, "radius:l2tp:session-c")
	if err == nil {
		t.Fatal("attach must report failed nft convergence")
	}
	if binding.Id == 0 {
		t.Fatal("durable desired binding should remain available for retry")
	}
	var stored model.NftQuotaBinding
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.State != "active" || stored.RuleDesiredRevision != 1 || stored.RuleAppliedRevision != 0 {
		t.Fatalf("failed apply must retain pending desired revision: %+v", stored)
	}
	manager.fail = false
	if err := coordinator.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RuleAppliedRevision != 1 {
		t.Fatalf("retry did not acknowledge desired revision: %+v", stored)
	}
}

type failingNftQuotaRuleManager struct{ fail bool }

func (m *failingNftQuotaRuleManager) EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return NftQuotaRuleBinding{Protocol: protocol, GenerationKey: generationKey, ClientIdentity: clientIdentity, GroupID: groupID, UpCounterName: up, DownCounterName: down}, nil
}
func (m *failingNftQuotaRuleManager) AddQuotaClientAccounting(protocol, ipOrCIDR, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	if m.fail {
		return NftQuotaRuleBinding{}, errTestNftApply
	}
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return NftQuotaRuleBinding{Protocol: protocol, MatchIP: ipOrCIDR, GenerationKey: generationKey, ClientIdentity: clientIdentity, GroupID: groupID, UpCounterName: up, DownCounterName: down}, nil
}
func (m *failingNftQuotaRuleManager) RemoveQuotaClientAccounting(NftQuotaRuleBinding) error {
	if m.fail {
		return errTestNftApply
	}
	return nil
}

var errTestNftApply = testNftApplyError("injected nft command failure")

type testNftApplyError string

func (e testNftApplyError) Error() string { return string(e) }

func TestNftQuotaSessionCoordinatorRequiresGeneration(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	if _, err := NewNftQuotaSessionCoordinator(db, " ", filepath.Join(t.TempDir(), "lock"), &fakeNftQuotaRuleManager{}); err == nil {
		t.Fatal("coordinator must require an explicit generation")
	}
}

func TestNftQuotaSessionCoordinatorRetainsPendingDetachOnNFTFailure(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "radius-generation-b")
	manager := &failingNftQuotaRuleManager{}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "radius-generation-b", filepath.Join(t.TempDir(), "coordinator.lock"), manager)
	if err != nil {
		t.Fatal(err)
	}
	configureCoordinatorTestDependencies(t, db, coordinator, manager)
	binding, err := coordinator.Attach(context.Background(), "l2tp", "10.44.0.9", "email:carol@example.test", 9, "radius:l2tp:session-d")
	if err != nil {
		t.Fatal(err)
	}

	manager.fail = true
	if err := coordinator.Release(context.Background(), "radius:l2tp:session-d"); err == nil {
		t.Fatal("release must report failed nft detach")
	}
	var stored model.NftQuotaBinding
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.State != "inactive" || stored.RuleDesiredRevision != 2 || stored.RuleAppliedRevision != 1 {
		t.Fatalf("failed detach must retain pending inactive revision: %+v", stored)
	}

	manager.fail = false
	if err := coordinator.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&stored, binding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RuleAppliedRevision != 2 {
		t.Fatalf("retry did not acknowledge inactive revision: %+v", stored)
	}
}

func TestNftQuotaSessionCoordinatorReassignsReleasedIPWithoutSharingCounters(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "radius-generation-c")
	manager := &fakeNftQuotaRuleManager{}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "radius-generation-c", filepath.Join(t.TempDir(), "coordinator.lock"), manager)
	if err != nil {
		t.Fatal(err)
	}
	configureCoordinatorTestDependencies(t, db, coordinator, manager)

	oldBinding, err := coordinator.Attach(context.Background(), "l2tp", "10.44.0.10", "email:old@example.test", 9, "radius:l2tp:old")
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.Release(context.Background(), "radius:l2tp:old"); err != nil {
		t.Fatal(err)
	}

	newBinding, err := coordinator.Attach(context.Background(), "l2tp", "10.44.0.10", "email:new@example.test", 9, "radius:l2tp:new")
	if err != nil {
		t.Fatal(err)
	}
	if oldBinding.UpCounterName == newBinding.UpCounterName || oldBinding.DownCounterName == newBinding.DownCounterName {
		t.Fatal("reassigned IP must not inherit the previous client's cumulative counters")
	}
	if newBinding.ClientIdentity != "email:new@example.test" || newBinding.MatchIP != oldBinding.MatchIP {
		t.Fatalf("new IP owner was not bound independently: old=%+v new=%+v", oldBinding, newBinding)
	}
	var oldStored, newStored model.NftQuotaBinding
	if err := db.First(&oldStored, oldBinding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&newStored, newBinding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if oldStored.State != "inactive" || oldStored.RuleAppliedRevision != oldStored.RuleDesiredRevision {
		t.Fatalf("previous owner was not fully detached before reassignment: %+v", oldStored)
	}
	if newStored.State != "active" || newStored.RuleAppliedRevision != newStored.RuleDesiredRevision {
		t.Fatalf("new owner was not fully attached: %+v", newStored)
	}
}

func TestNftQuotaSessionCoordinatorAttachesDurableAuthenticatedLifetime(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "radius-generation-auth")
	if err := db.AutoMigrate(&model.NftQuotaAuthSession{}); err != nil {
		t.Fatal(err)
	}
	manager := &fakeNftQuotaRuleManager{}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "radius-generation-auth", filepath.Join(t.TempDir(), "auth-coordinator.lock"), manager)
	if err != nil {
		t.Fatal(err)
	}
	configureCoordinatorTestDependencies(t, db, coordinator, manager)
	auth := database.NftQuotaAuthSessionInput{
		SessionKey: "oc-auth-coordinator-01", Protocol: "openconnect", GroupID: 51,
		NASIdentity: "openconnect-51", ClientIdentity: "email:coordinator@example.test", MatchIP: "10.88.0.2",
	}
	binding, err := coordinator.AttachAuthenticated(context.Background(), auth)
	if err != nil {
		t.Fatalf("attach authenticated session: %v", err)
	}
	if binding.State != "active" || binding.ClientIdentity != auth.ClientIdentity || binding.MatchIP != auth.MatchIP {
		t.Fatalf("unexpected attached binding: %+v", binding)
	}
	var stored model.NftQuotaAuthSession
	if err := db.Where("session_key = ?", auth.SessionKey).First(&stored).Error; err != nil {
		t.Fatalf("durable auth lifetime missing after attach: %v", err)
	}
	if stored.State != "active" || stored.NASIdentity != auth.NASIdentity || stored.GroupID != auth.GroupID {
		t.Fatalf("durable auth identity mismatch: %+v", stored)
	}
	if manager.addCalls != 1 {
		t.Fatalf("expected one nft rule apply after durable attach, got %d", manager.addCalls)
	}
	if _, err := coordinator.AttachAuthenticated(context.Background(), auth); err != nil {
		t.Fatalf("idempotent authenticated retry: %v", err)
	}
	if manager.addCalls != 1 {
		t.Fatalf("idempotent retry unexpectedly re-applied nft rule: %d", manager.addCalls)
	}
}

func TestNftQuotaSessionCoordinatorRejectsAuthenticatedIdentityMismatch(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "radius-generation-auth")
	if err := db.AutoMigrate(&model.NftQuotaAuthSession{}); err != nil {
		t.Fatal(err)
	}
	manager := &fakeNftQuotaRuleManager{}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "radius-generation-auth", filepath.Join(t.TempDir(), "auth-reject.lock"), manager)
	if err != nil {
		t.Fatal(err)
	}
	configureCoordinatorTestDependencies(t, db, coordinator, manager)
	auth := database.NftQuotaAuthSessionInput{
		SessionKey: "oc-auth-coordinator-reject", Protocol: "openconnect", GroupID: 52,
		NASIdentity: "openconnect-52", ClientIdentity: "email:owner@example.test", MatchIP: "10.89.0.2",
	}
	if _, err := coordinator.AttachAuthenticated(context.Background(), auth); err != nil {
		t.Fatalf("initial authenticated attach: %v", err)
	}
	mismatch := auth
	mismatch.ClientIdentity = "email:other@example.test"
	if _, err := coordinator.AttachAuthenticated(context.Background(), mismatch); !errors.Is(err, database.ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("mismatched authenticated identity accepted: %v", err)
	}
	if manager.addCalls != 1 {
		t.Fatalf("mismatched retry changed kernel state: addCalls=%d", manager.addCalls)
	}
}

func TestNftQuotaSessionCoordinatorReleasesAuthenticatedLifetimeAndAlias(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "radius-generation-release")
	if err := db.AutoMigrate(&model.NftQuotaAuthSession{}); err != nil {
		t.Fatal(err)
	}
	manager := &fakeNftQuotaRuleManager{}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "radius-generation-release", filepath.Join(t.TempDir(), "release-coordinator.lock"), manager)
	if err != nil {
		t.Fatal(err)
	}
	configureCoordinatorTestDependencies(t, db, coordinator, manager)
	auth := database.NftQuotaAuthSessionInput{
		SessionKey: "oc-auth-release-01", Protocol: "openconnect", GroupID: 61,
		NASIdentity: "openconnect-61", ClientIdentity: "email:release@example.test", MatchIP: "10.90.0.2",
	}
	if _, err := coordinator.AttachAuthenticated(context.Background(), auth); err != nil {
		t.Fatalf("attach authenticated session: %v", err)
	}
	if _, _, err := database.BindNftQuotaAuthSessionAlias(db, auth.Protocol, auth.GroupID, auth.NASIdentity, "daemon-release-01", auth.SessionKey, time.Now()); err != nil {
		t.Fatalf("bind daemon alias: %v", err)
	}
	if err := coordinator.ReleaseAuthenticated(context.Background(), auth.SessionKey); err != nil {
		t.Fatalf("release authenticated session: %v", err)
	}
	var storedAuth model.NftQuotaAuthSession
	if err := db.Where("session_key = ?", auth.SessionKey).First(&storedAuth).Error; err != nil {
		t.Fatal(err)
	}
	if storedAuth.State != "released" || storedAuth.EndedAt == 0 {
		t.Fatalf("auth lifetime not retired: %+v", storedAuth)
	}
	var alias model.NftQuotaSessionAlias
	if err := db.Where("daemon_session_id = ?", "daemon-release-01").First(&alias).Error; err != nil {
		t.Fatal(err)
	}
	if alias.State != "released" {
		t.Fatalf("daemon alias not retired with lifetime: %+v", alias)
	}
	var binding model.NftQuotaBinding
	if err := db.Where("match_ip = ?", auth.MatchIP).First(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if binding.State != "inactive" || binding.RuleDesiredRevision != binding.RuleAppliedRevision || manager.removeCalls != 1 {
		t.Fatalf("binding/kernel state not detached: binding=%+v removeCalls=%d", binding, manager.removeCalls)
	}
	if err := coordinator.ReleaseAuthenticated(context.Background(), auth.SessionKey); err != nil {
		t.Fatalf("duplicate Stop must be idempotent: %v", err)
	}
	if manager.removeCalls != 1 {
		t.Fatalf("duplicate Stop repeated nft removal: %d", manager.removeCalls)
	}
}

func TestNftQuotaSessionCoordinatorAtomicallyReplacesIPOwner(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "replace-generation")
	ruleManager := &fakeNftQuotaRuleManager{}
	provisioner := &fakeNftQuotaCounterProvisioner{}
	combined := &combinedNftQuotaTestManager{fakeNftQuotaRuleManager: ruleManager, fakeNftQuotaCounterProvisioner: provisioner}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "replace-generation", filepath.Join(t.TempDir(), "replace.lock"), combined)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.snapshotReader = &databaseNftQuotaSnapshotReader{db: db, generationKey: coordinator.generation}

	oldBinding, err := coordinator.Attach(context.Background(), "wg-c", "10.77.0.8/32", "email:old@example.test", 77, "legacy-old-session")
	if err != nil {
		t.Fatal(err)
	}
	newBinding, err := coordinator.ReplaceBinding(context.Background(), "legacy-old-session", "wg-c", "10.77.0.8/32", "email:new@example.test", 77)
	if err != nil {
		t.Fatalf("replace owner: %v", err)
	}
	if oldBinding.Id == newBinding.Id {
		t.Fatal("ownership change must create a distinct binding history row")
	}
	if oldBinding.UpCounterName == newBinding.UpCounterName || oldBinding.DownCounterName == newBinding.DownCounterName {
		t.Fatal("new owner must not inherit previous owner's cumulative counters")
	}
	if newBinding.ClientIdentity != "email:new@example.test" || newBinding.GroupID != 77 {
		t.Fatalf("new binding identity mismatch: %+v", newBinding)
	}
	var oldStored, newStored model.NftQuotaBinding
	if err := db.First(&oldStored, oldBinding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&newStored, newBinding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if oldStored.State != "inactive" || oldStored.RuleAppliedRevision != oldStored.RuleDesiredRevision {
		t.Fatalf("old binding did not converge to inactive: %+v", oldStored)
	}
	if newStored.State != "active" || newStored.RuleAppliedRevision != newStored.RuleDesiredRevision {
		t.Fatalf("new binding did not converge to active: %+v", newStored)
	}
	if ruleManager.addCalls != 2 || ruleManager.removeCalls != 1 {
		t.Fatalf("expected old attach + old detach + new attach, got add/remove=%d/%d", ruleManager.addCalls, ruleManager.removeCalls)
	}
	if provisioner.calls != 2 {
		t.Fatalf("counter provisioning should run for both client identities, got %d", provisioner.calls)
	}
	replayed, err := coordinator.ReplaceBinding(context.Background(), "legacy-old-session", "wg-c", "10.77.0.8/32", "email:new@example.test", 77)
	if err != nil {
		t.Fatalf("idempotent replacement replay: %v", err)
	}
	if replayed.Id != newBinding.Id || ruleManager.addCalls != 2 || ruleManager.removeCalls != 1 {
		t.Fatalf("replacement replay changed state: replay=%+v add/remove=%d/%d", replayed, ruleManager.addCalls, ruleManager.removeCalls)
	}
}

func TestNftQuotaSessionCoordinatorLockedMethodsUnderOuterLifecycleLock(t *testing.T) {
	db := openNftQuotaReconcilerTestDB(t)
	seedOpenCoordinatorTestGeneration(t, db, "locked-methods-gen")
	if err := db.AutoMigrate(&model.NftQuotaAuthSession{}); err != nil {
		t.Fatal(err)
	}
	ruleManager := &fakeNftQuotaRuleManager{}
	provisioner := &fakeNftQuotaCounterProvisioner{}
	combined := &combinedNftQuotaTestManager{
		fakeNftQuotaRuleManager:        ruleManager,
		fakeNftQuotaCounterProvisioner: provisioner,
	}
	coordinator, err := NewNftQuotaSessionCoordinator(db, "locked-methods-gen", filepath.Join(t.TempDir(), "locked.lock"), combined)
	if err != nil {
		t.Fatal(err)
	}
	configureCoordinatorTestDependencies(t, db, coordinator, combined)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	auth := database.NftQuotaAuthSessionInput{
		SessionKey:     "oc-locked-01",
		Protocol:       "openconnect",
		GroupID:        77,
		NASIdentity:    "ocserv",
		ClientIdentity: "email:old@example.test",
		MatchIP:        "10.77.0.9/32",
	}

	err = coordinator.withLifecycleLock(ctx, func() error {
		attached, err := coordinator.attachAuthenticatedLocked(ctx, auth)
		if err != nil {
			return err
		}
		if attached.MatchIP != auth.MatchIP || attached.State != "active" {
			t.Fatalf("unexpected attached binding: %+v", attached)
		}

		replaced, err := coordinator.replaceBindingLocked(ctx, auth.SessionKey, "openconnect", auth.MatchIP, "email:new@example.test", 77)
		if err != nil {
			return err
		}
		if replaced.Id == attached.Id || replaced.ClientIdentity != "email:new@example.test" {
			t.Fatalf("unexpected replaced binding: %+v", replaced)
		}

		return coordinator.releaseAuthenticatedLocked(ctx, auth.SessionKey)
	})
	if err != nil {
		t.Fatalf("locked methods under outer lifecycle lock failed (possible nested flock deadlock): %v", err)
	}

	var storedAuth model.NftQuotaAuthSession
	if err := db.Where("session_key = ?", auth.SessionKey).First(&storedAuth).Error; err != nil {
		t.Fatal(err)
	}
	if storedAuth.State != "released" {
		t.Fatalf("expected auth session released, got %+v", storedAuth)
	}
}
