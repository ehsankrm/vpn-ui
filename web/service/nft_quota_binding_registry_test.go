package service

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openNftQuotaBindingRegistryTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "binding-registry.db")+"?_busy_timeout=10000"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.NftQuotaBinding{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestGormNftQuotaBindingRegistryCollapsesSessionsToOneCounterPair(t *testing.T) {
	db := openNftQuotaBindingRegistryTestDB(t)
	rows := []model.NftQuotaBinding{
		{GenerationKey: "gen-a", Protocol: "l2tp", MatchIP: "10.0.0.2", ClientIdentity: "account:1", GroupID: 7, UpCounterName: "up_a", DownCounterName: "down_a", State: "active", RuleDesiredRevision: 2, RuleAppliedRevision: 2},
		{GenerationKey: "gen-a", Protocol: "l2tp", MatchIP: "10.0.0.3", ClientIdentity: "account:1", GroupID: 7, UpCounterName: "up_a", DownCounterName: "down_a", State: "active", RuleDesiredRevision: 2, RuleAppliedRevision: 2},
		{GenerationKey: "gen-a", Protocol: "l2tp", MatchIP: "10.0.0.4", ClientIdentity: "account:2", GroupID: 7, UpCounterName: "up_b", DownCounterName: "down_b", State: "active", RuleDesiredRevision: 1, RuleAppliedRevision: 1},
		// Active desired binding: its counters are provisioned before the initial baseline,
		// even though packet rules are intentionally not installed yet.
		{GenerationKey: "gen-a", Protocol: "l2tp", MatchIP: "10.0.0.5", ClientIdentity: "account:3", GroupID: 7, UpCounterName: "up_c", DownCounterName: "down_c", State: "active", RuleDesiredRevision: 2, RuleAppliedRevision: 1},
		// Released owner: its packet rule is gone, but its cumulative counters
		// remain available and must be sampled for final settlement.
		{GenerationKey: "gen-a", Protocol: "l2tp", MatchIP: "10.0.0.8", ClientIdentity: "account:6", GroupID: 7, UpCounterName: "up_f", DownCounterName: "down_f", State: "inactive", RuleDesiredRevision: 3, RuleAppliedRevision: 3},
		// A released row with pending kernel removal must remain hidden until settled.
		{GenerationKey: "gen-a", Protocol: "l2tp", MatchIP: "10.0.0.9", ClientIdentity: "account:7", GroupID: 7, UpCounterName: "up_g", DownCounterName: "down_g", State: "inactive", RuleDesiredRevision: 3, RuleAppliedRevision: 2},
		// Another protocol for the same client/group feeds the same shared counter pair.
		{GenerationKey: "gen-a", Protocol: "openvpn", MatchIP: "10.0.0.10", ClientIdentity: "account:1", GroupID: 7, UpCounterName: "up_a", DownCounterName: "down_a", State: "active", RuleDesiredRevision: 2, RuleAppliedRevision: 2},
		// Different protocol and generation belong to other collectors.
		{GenerationKey: "gen-b", Protocol: "l2tp", MatchIP: "10.0.0.6", ClientIdentity: "account:4", GroupID: 7, UpCounterName: "up_d", DownCounterName: "down_d", State: "active", RuleDesiredRevision: 1, RuleAppliedRevision: 1},
		{GenerationKey: "gen-b", Protocol: "pptp", MatchIP: "10.0.0.7", ClientIdentity: "account:5", GroupID: 7, UpCounterName: "up_e", DownCounterName: "down_e", State: "active", RuleDesiredRevision: 1, RuleAppliedRevision: 1},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	registry := &GormNftQuotaBindingRegistry{DB: db, GenerationKey: "gen-a"}
	got, err := registry.QuotaCounterBindings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d bindings, want 3 including settled released owner: %+v", len(got), got)
	}
	if got[0].ClientIdentity != "account:1" || got[0].UpCounterName != "up_a" ||
		got[1].ClientIdentity != "account:2" || got[1].DownCounterName != "down_b" {
		t.Fatalf("unexpected deterministic bindings: %+v", got)
	}
	if got[2].ClientIdentity != "account:6" || got[2].UpCounterName != "up_f" || got[2].DownCounterName != "down_f" {
		t.Fatalf("settled released owner missing from final snapshot: %+v", got)
	}

	registry.IncludePending = true
	pending, err := registry.QuotaCounterBindings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 4 {
		t.Fatalf("baseline registry got %d bindings, want active pending plus settled owners: %+v", len(pending), pending)
	}
	if pending[2].ClientIdentity != "account:3" {
		t.Fatalf("active pending binding missing from baseline snapshot: %+v", pending)
	}
}

func TestGormNftQuotaBindingRegistryRejectsConflictingCounterPairs(t *testing.T) {
	db := openNftQuotaBindingRegistryTestDB(t)
	rows := []model.NftQuotaBinding{
		{GenerationKey: "gen-a", Protocol: "l2tp", MatchIP: "10.0.0.2", ClientIdentity: "account:1", GroupID: 7, UpCounterName: "up_a", DownCounterName: "down_a", State: "active", RuleDesiredRevision: 1, RuleAppliedRevision: 1},
		{GenerationKey: "gen-a", Protocol: "l2tp", MatchIP: "10.0.0.3", ClientIdentity: "account:1", GroupID: 7, UpCounterName: "up_other", DownCounterName: "down_other", State: "active", RuleDesiredRevision: 1, RuleAppliedRevision: 1},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	registry := &GormNftQuotaBindingRegistry{DB: db, GenerationKey: "gen-a", Protocol: "l2tp"}
	if _, err := registry.QuotaCounterBindings(context.Background()); err == nil {
		t.Fatal("registry must reject multiple counter pairs for one client/group")
	}
}

func TestGormNftQuotaBindingRegistryRequiresGeneration(t *testing.T) {
	db := openNftQuotaBindingRegistryTestDB(t)
	registry := &GormNftQuotaBindingRegistry{DB: db}
	if _, err := registry.QuotaCounterBindings(context.Background()); err == nil {
		t.Fatal("registry must require a generation scope")
	}
}
