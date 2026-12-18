//go:build linux

package service

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type fakeRadiusRetirementOperations struct {
	applied map[string]bool
	calls map[string]int
	order []string
	failFirstFoldAfterApply bool
	failFirstTerminationAfterApply bool
	failFirstDetachAfterApply bool
	seen map[string]model.RadiusRetirementIntent
}

func (f *fakeRadiusRetirementOperations) apply(step, key string) error {
	if f.calls == nil { f.calls = map[string]int{} }
	if f.applied == nil { f.applied = map[string]bool{} }
	f.calls[step]++
	f.order = append(f.order, step)
	if !f.applied[key] {
		f.applied[key] = true
		if step == "traffic_fold" && f.failFirstFoldAfterApply {
			f.failFirstFoldAfterApply = false
			return errors.New("simulated lost response after effect")
		}
		if step == "tunnel_termination" && f.failFirstTerminationAfterApply {
			f.failFirstTerminationAfterApply = false
			return errors.New("simulated lost tunnel-termination response after effect")
		}
		if step == "accounting_detach" && f.failFirstDetachAfterApply {
			f.failFirstDetachAfterApply = false
			return errors.New("simulated lost accounting-detach response after effect")
		}
	}
	return nil
}
func (f *fakeRadiusRetirementOperations) record(step string, intent model.RadiusRetirementIntent) {
	if f.seen == nil { f.seen = map[string]model.RadiusRetirementIntent{} }
	f.seen[step] = intent
}
func (f *fakeRadiusRetirementOperations) FoldTraffic(_ context.Context, intent model.RadiusRetirementIntent, key string) error {
	f.record("traffic_fold", intent)
	return f.apply("traffic_fold", key)
}
func (f *fakeRadiusRetirementOperations) DetachAccounting(_ context.Context, intent model.RadiusRetirementIntent, key string) error {
	f.record("accounting_detach", intent)
	return f.apply("accounting_detach", key)
}
func (f *fakeRadiusRetirementOperations) TerminateTunnel(_ context.Context, intent model.RadiusRetirementIntent, key string) error {
	f.record("tunnel_termination", intent)
	return f.apply("tunnel_termination", key)
}

func openRadiusRetirementWorkerTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "radius-retirement-worker.db")
	db, err := gorm.Open(sqlite.Open(path+"?_journal_mode=WAL&_busy_timeout=10000"), &gorm.Config{})
	if err != nil { t.Fatal(err) }
	sqlDB, err := db.DB()
	if err != nil { t.Fatal(err) }
	t.Cleanup(func(){ _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.RadiusRetirementIntent{}); err != nil { t.Fatal(err) }
	return db
}

func TestRadiusRetirementWorkerReplaysAmbiguousEffectWithStableKey(t *testing.T) {
	db := openRadiusRetirementWorkerTestDB(t)
	now := time.Unix(1200, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "worker-intent-a", VictimSessionKey: "worker-victim-a",
		VictimOwnerVersion: 1, VictimIP: "10.10.1.20", Protocol: "openconnect",
		GroupID: 12, NASIdentity: "nas-a", ClientIdentity: "client-a",
		State: "pending", TrafficFoldState: "pending",
		AccountingDetachState: "pending", TunnelTerminationState: "pending",
	}
	if err := db.Create(&intent).Error; err != nil { t.Fatal(err) }

	ops := &fakeRadiusRetirementOperations{failFirstFoldAfterApply: true}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-test-a", Lease: 10*time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil { t.Fatal(err) }

	worked, err := worker.RunOne(context.Background())
	if !worked || err == nil { t.Fatalf("first run worked=%v err=%v; want applied-but-ambiguous failure", worked, err) }
	var pending model.RadiusRetirementIntent
	if err := db.First(&pending, intent.Id).Error; err != nil { t.Fatal(err) }
	if pending.State != "pending" || pending.NextAttemptAt != now.Add(time.Minute).Unix() {
		t.Fatalf("retry was not durably scheduled: %+v", pending)
	}
	if want := []string{"tunnel_termination", "traffic_fold"}; !reflect.DeepEqual(ops.order, want) {
		t.Fatalf("first attempt order=%v, want %v", ops.order, want)
	}

	now = now.Add(time.Minute)
	worked, err = worker.RunOne(context.Background())
	if !worked || err != nil { t.Fatalf("second run worked=%v err=%v", worked, err) }
	var completed model.RadiusRetirementIntent
	if err := db.First(&completed, intent.Id).Error; err != nil { t.Fatal(err) }
	if completed.State != "completed" || completed.TrafficFoldState != "completed" ||
		completed.AccountingDetachState != "completed" || completed.TunnelTerminationState != "completed" {
		t.Fatalf("retirement did not complete all steps: %+v", completed)
	}
	if len(ops.applied) != 3 || ops.calls["traffic_fold"] != 2 ||
		ops.calls["accounting_detach"] != 1 || ops.calls["tunnel_termination"] != 1 {
		t.Fatalf("external effects were not deduplicated by stable key: applied=%v calls=%v", ops.applied, ops.calls)
	}
	if want := []string{"tunnel_termination", "traffic_fold", "traffic_fold", "accounting_detach"}; !reflect.DeepEqual(ops.order, want) {
		t.Fatalf("full operation order=%v, want %v", ops.order, want)
	}
}


func TestRadiusRetirementWorkerRecoversAmbiguousTunnelTerminationBeforeFolding(t *testing.T) {
	db := openRadiusRetirementWorkerTestDB(t)
	now := time.Unix(1300, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "worker-intent-termination", VictimSessionKey: "worker-victim-termination",
		VictimOwnerVersion: 2, VictimIP: "10.10.1.21", Protocol: "openconnect",
		GroupID: 13, NASIdentity: "nas-b", ClientIdentity: "client-b",
		State: "pending", TrafficFoldState: "pending",
		AccountingDetachState: "pending", TunnelTerminationState: "pending",
	}
	if err := db.Create(&intent).Error; err != nil { t.Fatal(err) }

	ops := &fakeRadiusRetirementOperations{failFirstTerminationAfterApply: true}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-termination", Lease: 10*time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil { t.Fatal(err) }

	worked, err := worker.RunOne(context.Background())
	if !worked || err == nil { t.Fatalf("first run worked=%v err=%v; want ambiguous termination failure", worked, err) }
	var pending model.RadiusRetirementIntent
	if err := db.First(&pending, intent.Id).Error; err != nil { t.Fatal(err) }
	if pending.State != "pending" || pending.TunnelTerminationState != "pending" ||
		pending.TrafficFoldState != "pending" || pending.AccountingDetachState != "pending" {
		t.Fatalf("ambiguous termination should remain retryable without advancing DB steps: %+v", pending)
	}
	if want := []string{"tunnel_termination"}; !reflect.DeepEqual(ops.order, want) {
		t.Fatalf("first attempt order=%v, want %v", ops.order, want)
	}

	now = now.Add(time.Minute)
	worked, err = worker.RunOne(context.Background())
	if !worked || err != nil { t.Fatalf("recovery run worked=%v err=%v", worked, err) }
	var completed model.RadiusRetirementIntent
	if err := db.First(&completed, intent.Id).Error; err != nil { t.Fatal(err) }
	if completed.State != "completed" { t.Fatalf("retirement state=%s, want completed", completed.State) }
	if ops.calls["tunnel_termination"] != 2 || ops.calls["traffic_fold"] != 1 ||
		ops.calls["accounting_detach"] != 1 || len(ops.applied) != 3 {
		t.Fatalf("ambiguous termination was not safely replayed: calls=%v applied=%v", ops.calls, ops.applied)
	}
	if want := []string{"tunnel_termination", "tunnel_termination", "traffic_fold", "accounting_detach"}; !reflect.DeepEqual(ops.order, want) {
		t.Fatalf("full operation order=%v, want %v", ops.order, want)
	}
}


func TestRadiusRetirementWorkerReplaysAmbiguousAccountingDetachWithoutRefolding(t *testing.T) {
	db := openRadiusRetirementWorkerTestDB(t)
	now := time.Unix(1400, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "worker-intent-detach", VictimSessionKey: "worker-victim-detach",
		VictimOwnerVersion: 3, VictimIP: "10.10.1.22", Protocol: "openconnect",
		GroupID: 14, NASIdentity: "nas-c", ClientIdentity: "client-c",
		State: "pending", TrafficFoldState: "pending",
		AccountingDetachState: "pending", TunnelTerminationState: "pending",
	}
	if err := db.Create(&intent).Error; err != nil { t.Fatal(err) }

	ops := &fakeRadiusRetirementOperations{failFirstDetachAfterApply: true}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-detach", Lease: 10*time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil { t.Fatal(err) }

	worked, err := worker.RunOne(context.Background())
	if !worked || err == nil { t.Fatalf("first run worked=%v err=%v; want ambiguous detach failure", worked, err) }
	var pending model.RadiusRetirementIntent
	if err := db.First(&pending, intent.Id).Error; err != nil { t.Fatal(err) }
	if pending.State != "pending" || pending.TunnelTerminationState != "completed" ||
		pending.TrafficFoldState != "completed" || pending.AccountingDetachState != "pending" {
		t.Fatalf("completed prior steps were not retained: %+v", pending)
	}

	now = now.Add(time.Minute)
	worked, err = worker.RunOne(context.Background())
	if !worked || err != nil { t.Fatalf("recovery run worked=%v err=%v", worked, err) }
	var completed model.RadiusRetirementIntent
	if err := db.First(&completed, intent.Id).Error; err != nil { t.Fatal(err) }
	if completed.State != "completed" { t.Fatalf("retirement state=%s, want completed", completed.State) }
	if ops.calls["tunnel_termination"] != 1 || ops.calls["traffic_fold"] != 1 ||
		ops.calls["accounting_detach"] != 2 || len(ops.applied) != 3 {
		t.Fatalf("retry repeated a completed step or duplicated an effect: calls=%v applied=%v", ops.calls, ops.applied)
	}
	if want := []string{"tunnel_termination", "traffic_fold", "accounting_detach", "accounting_detach"}; !reflect.DeepEqual(ops.order, want) {
		t.Fatalf("full operation order=%v, want %v", ops.order, want)
	}
}

func TestRadiusRetirementWorkerDoesNotClaimWhenQueueIsEmpty(t *testing.T) {
	db := openRadiusRetirementWorkerTestDB(t)
	ops := &fakeRadiusRetirementOperations{}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-empty", Lease: 10*time.Second,
		RetryDelay: time.Minute, Operations: ops,
	})
	if err != nil { t.Fatal(err) }
	worked, err := worker.RunOne(context.Background())
	if err != nil || worked { t.Fatalf("empty queue worked=%v err=%v", worked, err) }
}


func TestRadiusRetirementWorkerPassesFreshStepStateToOperations(t *testing.T) {
	db := openRadiusRetirementWorkerTestDB(t)
	now := time.Unix(1500, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "worker-fresh-state", VictimSessionKey: "worker-victim-fresh",
		VictimOwnerVersion: 4, VictimIP: "10.10.1.23", Protocol: "openconnect",
		GroupID: 15, NASIdentity: "nas-fresh", ClientIdentity: "client-fresh",
		State: "pending", TrafficFoldState: "pending",
		AccountingDetachState: "pending", TunnelTerminationState: "pending",
	}
	if err := db.Create(&intent).Error; err != nil { t.Fatal(err) }
	ops := &fakeRadiusRetirementOperations{}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-fresh-state", Lease: 10*time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil { t.Fatal(err) }
	worked, err := worker.RunOne(context.Background())
	if !worked || err != nil { t.Fatalf("RunOne worked=%v err=%v", worked, err) }
	fold := ops.seen["traffic_fold"]
	if fold.TunnelTerminationState != "completed" || fold.TunnelTerminatedAt != now.Unix() {
		t.Fatalf("FoldTraffic received stale termination state: state=%q terminatedAt=%d", fold.TunnelTerminationState, fold.TunnelTerminatedAt)
	}
	detach := ops.seen["accounting_detach"]
	if detach.TunnelTerminationState != "completed" || detach.TrafficFoldState != "completed" {
		t.Fatalf("DetachAccounting received stale prior-step state: termination=%q fold=%q", detach.TunnelTerminationState, detach.TrafficFoldState)
	}
}
