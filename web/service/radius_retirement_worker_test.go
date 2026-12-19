//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type fakeRadiusRetirementOperations struct {
	applied                        map[string]bool
	calls                          map[string]int
	order                          []string
	failFirstFoldAfterApply        bool
	failFirstTerminationAfterApply bool
	failFirstDetachAfterApply      bool
	seen                           map[string]model.RadiusRetirementIntent
}

func (f *fakeRadiusRetirementOperations) apply(step, key string) error {
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	if f.applied == nil {
		f.applied = map[string]bool{}
	}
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
	if f.seen == nil {
		f.seen = map[string]model.RadiusRetirementIntent{}
	}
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
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.RadiusRetirementIntent{}, &model.RadiusRetirementAuditLog{}); err != nil {
		t.Fatal(err)
	}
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
	if err := db.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	ops := &fakeRadiusRetirementOperations{failFirstFoldAfterApply: true}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-test-a", Lease: 10 * time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	worked, err := worker.RunOne(context.Background())
	if !worked || err == nil {
		t.Fatalf("first run worked=%v err=%v; want applied-but-ambiguous failure", worked, err)
	}
	var pending model.RadiusRetirementIntent
	if err := db.First(&pending, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if pending.State != "pending" || pending.NextAttemptAt != now.Add(time.Minute).Unix() {
		t.Fatalf("retry was not durably scheduled: %+v", pending)
	}
	if want := []string{"tunnel_termination", "traffic_fold"}; !reflect.DeepEqual(ops.order, want) {
		t.Fatalf("first attempt order=%v, want %v", ops.order, want)
	}

	now = now.Add(time.Minute)
	worked, err = worker.RunOne(context.Background())
	if !worked || err != nil {
		t.Fatalf("second run worked=%v err=%v", worked, err)
	}
	var completed model.RadiusRetirementIntent
	if err := db.First(&completed, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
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
	if err := db.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	ops := &fakeRadiusRetirementOperations{failFirstTerminationAfterApply: true}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-termination", Lease: 10 * time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	worked, err := worker.RunOne(context.Background())
	if !worked || err == nil {
		t.Fatalf("first run worked=%v err=%v; want ambiguous termination failure", worked, err)
	}
	var pending model.RadiusRetirementIntent
	if err := db.First(&pending, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if pending.State != "pending" || pending.TunnelTerminationState != "pending" ||
		pending.TrafficFoldState != "pending" || pending.AccountingDetachState != "pending" {
		t.Fatalf("ambiguous termination should remain retryable without advancing DB steps: %+v", pending)
	}
	if want := []string{"tunnel_termination"}; !reflect.DeepEqual(ops.order, want) {
		t.Fatalf("first attempt order=%v, want %v", ops.order, want)
	}

	now = now.Add(time.Minute)
	worked, err = worker.RunOne(context.Background())
	if !worked || err != nil {
		t.Fatalf("recovery run worked=%v err=%v", worked, err)
	}
	var completed model.RadiusRetirementIntent
	if err := db.First(&completed, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if completed.State != "completed" {
		t.Fatalf("retirement state=%s, want completed", completed.State)
	}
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
	if err := db.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	ops := &fakeRadiusRetirementOperations{failFirstDetachAfterApply: true}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-detach", Lease: 10 * time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	worked, err := worker.RunOne(context.Background())
	if !worked || err == nil {
		t.Fatalf("first run worked=%v err=%v; want ambiguous detach failure", worked, err)
	}
	var pending model.RadiusRetirementIntent
	if err := db.First(&pending, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if pending.State != "pending" || pending.TunnelTerminationState != "completed" ||
		pending.TrafficFoldState != "completed" || pending.AccountingDetachState != "pending" {
		t.Fatalf("completed prior steps were not retained: %+v", pending)
	}

	now = now.Add(time.Minute)
	worked, err = worker.RunOne(context.Background())
	if !worked || err != nil {
		t.Fatalf("recovery run worked=%v err=%v", worked, err)
	}
	var completed model.RadiusRetirementIntent
	if err := db.First(&completed, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if completed.State != "completed" {
		t.Fatalf("retirement state=%s, want completed", completed.State)
	}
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
		DB: db, WorkerID: "worker-empty", Lease: 10 * time.Second,
		RetryDelay: time.Minute, Operations: ops,
	})
	if err != nil {
		t.Fatal(err)
	}
	worked, err := worker.RunOne(context.Background())
	if err != nil || worked {
		t.Fatalf("empty queue worked=%v err=%v", worked, err)
	}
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
	if err := db.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	ops := &fakeRadiusRetirementOperations{}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-fresh-state", Lease: 10 * time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	worked, err := worker.RunOne(context.Background())
	if !worked || err != nil {
		t.Fatalf("RunOne worked=%v err=%v", worked, err)
	}
	fold := ops.seen["traffic_fold"]
	if fold.TunnelTerminationState != "completed" || fold.TunnelTerminatedAt != now.Unix() {
		t.Fatalf("FoldTraffic received stale termination state: state=%q terminatedAt=%d", fold.TunnelTerminationState, fold.TunnelTerminatedAt)
	}
	detach := ops.seen["accounting_detach"]
	if detach.TunnelTerminationState != "completed" || detach.TrafficFoldState != "completed" {
		t.Fatalf("DetachAccounting received stale prior-step state: termination=%q fold=%q", detach.TunnelTerminationState, detach.TrafficFoldState)
	}
}

type blockingFoldOperations struct {
	terminateCalls int
	foldCalls      int
	detachCalls    int
	blockFold      bool
}

func (b *blockingFoldOperations) TerminateTunnel(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	b.terminateCalls++
	return nil
}

func (b *blockingFoldOperations) FoldTraffic(ctx context.Context, _ model.RadiusRetirementIntent, _ string) error {
	b.foldCalls++
	if b.blockFold {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (b *blockingFoldOperations) DetachAccounting(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	b.detachCalls++
	return nil
}

func TestRadiusRetirementWorkerTimeoutPreservesCompletedStepsAndResumes(t *testing.T) {
	db := openRadiusRetirementWorkerTestDB(t)
	now := time.Unix(1600, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "worker-timeout-1", VictimSessionKey: "worker-victim-timeout",
		VictimOwnerVersion: 5, VictimIP: "10.10.1.24", Protocol: "openconnect",
		GroupID: 16, NASIdentity: "nas-timeout", ClientIdentity: "client-timeout",
		State: "pending", TrafficFoldState: "pending",
		AccountingDetachState: "pending", TunnelTerminationState: "pending",
	}
	if err := db.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	ops := &blockingFoldOperations{blockFold: true}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-timeout", Lease: 10 * time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	worked, err := worker.RunOne(runCtx)
	if !worked || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected worked=true and DeadlineExceeded, got worked=%v err=%v", worked, err)
	}
	if ops.terminateCalls != 1 || ops.foldCalls != 1 || ops.detachCalls != 0 {
		t.Fatalf("unexpected call counts after fold timeout: %+v", ops)
	}

	var mid model.RadiusRetirementIntent
	if err := db.First(&mid, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if mid.State != "pending" || mid.TunnelTerminationState != "completed" || mid.TrafficFoldState != "pending" {
		t.Fatalf("expected termination preserved and fold pending, got %+v", mid)
	}

	// Advance past RetryDelay and allow FoldTraffic to succeed; TerminateTunnel must not re-run.
	now = now.Add(time.Minute)
	ops.blockFold = false
	worked, err = worker.RunOne(context.Background())
	if !worked || err != nil {
		t.Fatalf("resume RunOne failed: worked=%v err=%v", worked, err)
	}
	if ops.terminateCalls != 1 || ops.foldCalls != 2 || ops.detachCalls != 1 {
		t.Fatalf("expected termination skipped on resume, got %+v", ops)
	}
	var done model.RadiusRetirementIntent
	if err := db.First(&done, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if done.State != "completed" {
		t.Fatalf("expected completed state after resume, got %q", done.State)
	}
}

func TestRadiusRetirementWorkerStructuralErrors(t *testing.T) {
	t.Run("retry_schedule_failed", func(t *testing.T) {
		db := openRadiusRetirementWorkerTestDB(t)
		now := time.Unix(1700, 0)
		intent := model.RadiusRetirementIntent{
			IntentKey: "worker-err-retry", VictimSessionKey: "worker-victim-err-retry",
			VictimOwnerVersion: 1, VictimIP: "10.10.1.25", Protocol: "openconnect",
			GroupID: 17, NASIdentity: "nas-err", ClientIdentity: "client-err",
			State: "pending", TrafficFoldState: "pending",
			AccountingDetachState: "pending", TunnelTerminationState: "pending",
		}
		if err := db.Create(&intent).Error; err != nil {
			t.Fatal(err)
		}

		// Force RetryRadiusRetirement to fail by clearing claim_token during operation.
		ops := &corruptingClaimOps{db: db, intentID: intent.Id, failOp: true}
		worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
			DB: db, WorkerID: "worker-struct-err", Lease: 10 * time.Second,
			RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		worked, err := worker.RunOne(context.Background())
		if !worked || !errors.Is(err, ErrRadiusRetirementRetryScheduleFailed) {
			t.Fatalf("expected worked=true and ErrRadiusRetirementRetryScheduleFailed, got worked=%v err=%v", worked, err)
		}
	})

	t.Run("step_persist_failed", func(t *testing.T) {
		db := openRadiusRetirementWorkerTestDB(t)
		now := time.Unix(1800, 0)
		intent := model.RadiusRetirementIntent{
			IntentKey: "worker-err-persist", VictimSessionKey: "worker-victim-err-persist",
			VictimOwnerVersion: 1, VictimIP: "10.10.1.26", Protocol: "openconnect",
			GroupID: 18, NASIdentity: "nas-err2", ClientIdentity: "client-err2",
			State: "pending", TrafficFoldState: "pending",
			AccountingDetachState: "pending", TunnelTerminationState: "pending",
		}
		if err := db.Create(&intent).Error; err != nil {
			t.Fatal(err)
		}

		// Force MarkRadiusRetirementStep to fail by clearing claim_token during successful operation.
		ops := &corruptingClaimOps{db: db, intentID: intent.Id, failOp: false}
		worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
			DB: db, WorkerID: "worker-struct-err2", Lease: 10 * time.Second,
			RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		worked, err := worker.RunOne(context.Background())
		if !worked || !errors.Is(err, ErrRadiusRetirementStepPersistFailed) {
			t.Fatalf("expected worked=true and ErrRadiusRetirementStepPersistFailed, got worked=%v err=%v", worked, err)
		}
	})
}

type corruptingClaimOps struct {
	db       *gorm.DB
	intentID int
	failOp   bool
}

func (c *corruptingClaimOps) TerminateTunnel(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	_ = c.db.Model(&model.RadiusRetirementIntent{}).Where("id = ?", c.intentID).Update("claim_token", "").Error
	if c.failOp {
		return errors.New("simulated operation failure")
	}
	return nil
}

func (c *corruptingClaimOps) FoldTraffic(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	return nil
}

func (c *corruptingClaimOps) DetachAccounting(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	return nil
}

type scriptableStepOps struct {
	err error
}

func (s *scriptableStepOps) TerminateTunnel(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	return s.err
}
func (s *scriptableStepOps) FoldTraffic(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	return nil
}
func (s *scriptableStepOps) DetachAccounting(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	return nil
}

func TestRadiusRetirementWorkerExponentialBackoffAndQuarantine(t *testing.T) {
	db := openRadiusRetirementWorkerTestDB(t)
	now := time.Unix(2000, 0)
	// Seed an intent with Attempts=5 and LeaseReclaimCount=4 from prior crashes,
	// but FailureCount=0; backoff MUST use FailureCount (0 -> 30s), NOT Attempts!
	intent := model.RadiusRetirementIntent{
		IntentKey: "worker-backoff-1", VictimSessionKey: "worker-victim-backoff",
		VictimOwnerVersion: 1, VictimIP: "10.10.1.30", Protocol: "openconnect",
		GroupID: 17, NASIdentity: "nas-bo", ClientIdentity: "client-bo",
		State: "pending", Attempts: 5, LeaseReclaimCount: 4, FailureCount: 0,
		TrafficFoldState: "pending", AccountingDetachState: "pending", TunnelTerminationState: "pending",
	}
	if err := db.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	ops := &scriptableStepOps{err: ErrRadiusRetirementAmbiguousSession}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: db, WorkerID: "worker-bo", Lease: 60 * time.Second,
		RetryDelay: 30 * time.Second, MaxRetryDelay: 30 * time.Minute, MaxCycleFailures: 4,
		Operations: ops, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify backoff curve directly: 30s, 1m, 2m, 4m, 8m, 16m, 30m (clamped).
	wantCurve := []time.Duration{
		30 * time.Second, 1 * time.Minute, 2 * time.Minute, 4 * time.Minute,
		8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute,
	}
	for i, want := range wantCurve {
		if got := worker.backoffDelay(i + 1); got != want {
			t.Fatalf("backoffDelay(%d) = %s, want %s", i+1, got, want)
		}
	}

	// Failure 1 -> delay 30s (NOT inflated by Attempts=5).
	worked, err := worker.RunOne(context.Background())
	if !worked || err == nil {
		t.Fatalf("expected failure 1, worked=%v err=%v", worked, err)
	}
	var row model.RadiusRetirementIntent
	if err := db.First(&row, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != "pending" || row.FailureCount != 1 || row.NextAttemptAt != now.Add(30*time.Second).Unix() {
		t.Fatalf("after failure 1: %+v", row)
	}

	// Failure 2 -> delay 1m.
	now = now.Add(30 * time.Second)
	if worked, err = worker.RunOne(context.Background()); !worked || err == nil {
		t.Fatalf("expected failure 2, worked=%v err=%v", worked, err)
	}
	if err := db.First(&row, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != "pending" || row.FailureCount != 2 || row.NextAttemptAt != now.Add(1*time.Minute).Unix() {
		t.Fatalf("after failure 2: %+v", row)
	}

	// Failure 3 -> delay 2m.
	now = now.Add(1 * time.Minute)
	if worked, err = worker.RunOne(context.Background()); !worked || err == nil {
		t.Fatalf("expected failure 3, worked=%v err=%v", worked, err)
	}
	if err := db.First(&row, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != "pending" || row.FailureCount != 3 || row.NextAttemptAt != now.Add(2*time.Minute).Unix() {
		t.Fatalf("after failure 3: %+v", row)
	}

	// Failure 4 (== MaxCycleFailures=4) -> quarantined!
	now = now.Add(2 * time.Minute)
	if worked, err = worker.RunOne(context.Background()); !worked || err == nil {
		t.Fatalf("expected failure 4 quarantine, worked=%v err=%v", worked, err)
	}
	if err := db.First(&row, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != "quarantined" || row.QuarantineReason != "max_cycle_failures" || row.FailureCount != 4 {
		t.Fatalf("expected quarantined after max_cycle_failures: %+v", row)
	}

	// Requeue resets cycle budget while preserving FailureCount=4, Attempts=9, LeaseReclaimCount=4.
	now = now.Add(5 * time.Minute)
	if err := database.RequeueQuarantinedRadiusRetirement(db, intent.Id, "admin-bo", "old session cleared", now); err != nil {
		t.Fatalf("requeue failed: %v", err)
	}
	// Next failure in new cycle must start at 30s again, not 4m!
	if worked, err = worker.RunOne(context.Background()); !worked || err == nil {
		t.Fatalf("expected post-requeue failure 1, worked=%v err=%v", worked, err)
	}
	if err := db.First(&row, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != "pending" || row.FailureCount != 5 || row.RequeueFailureBaseline != 4 ||
		row.NextAttemptAt != now.Add(30*time.Second).Unix() {
		t.Fatalf("expected fresh 30s backoff after requeue, got %+v", row)
	}
}

func TestRadiusRetirementWorkerPermanentErrorsQuarantineImmediately(t *testing.T) {
	for _, tc := range []struct {
		name       string
		opErr      error
		wantReason string
	}{
		{name: "unsupported_protocol", opErr: ErrRadiusRetirementUnsupportedProtocol, wantReason: "unsupported_protocol"},
		{name: "invalid_input", opErr: database.ErrRadiusAllocationInput, wantReason: "invalid_input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openRadiusRetirementWorkerTestDB(t)
			now := time.Unix(3000, 0)
			intent := model.RadiusRetirementIntent{
				IntentKey: "worker-perm-" + tc.name, VictimSessionKey: "worker-victim-perm-" + tc.name,
				VictimOwnerVersion: 1, VictimIP: "10.10.1.31", Protocol: "wireguard",
				GroupID: 17, NASIdentity: "nas-perm", ClientIdentity: "client-perm",
				State: "pending", TrafficFoldState: "pending", AccountingDetachState: "pending", TunnelTerminationState: "pending",
			}
			if err := db.Create(&intent).Error; err != nil {
				t.Fatal(err)
			}
			worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
				DB: db, WorkerID: "worker-perm", Lease: 60 * time.Second,
				RetryDelay: 30 * time.Second, MaxRetryDelay: 30 * time.Minute, MaxCycleFailures: 20,
				Operations: &scriptableStepOps{err: tc.opErr}, Now: func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			worked, err := worker.RunOne(context.Background())
			if !worked || !errors.Is(err, tc.opErr) {
				t.Fatalf("expected worked=true and %v, got worked=%v err=%v", tc.opErr, worked, err)
			}
			var row model.RadiusRetirementIntent
			if err := db.First(&row, intent.Id).Error; err != nil {
				t.Fatal(err)
			}
			if row.State != "quarantined" || row.QuarantineReason != tc.wantReason || row.FailureCount != 1 {
				t.Fatalf("expected immediate quarantine (%s), got %+v", tc.wantReason, row)
			}
		})
	}
}

func TestRadiusRetirementWorkerInfrastructureAndContextErrorsDoNotCountAsFailures(t *testing.T) {
	infraErrs := []struct {
		name string
		err  error
	}{
		{name: "context_canceled", err: fmt.Errorf("aborted: %w", context.Canceled)},
		{name: "context_deadline_exceeded", err: fmt.Errorf("timed out: %w", context.DeadlineExceeded)},
		{name: "sqlite_driver_busy", err: fmt.Errorf("query: %w", sqlite3.Error{Code: sqlite3.ErrBusy})},
		{name: "sqlite_driver_locked", err: fmt.Errorf("exec: %w", sqlite3.Error{Code: sqlite3.ErrLocked})},
		{name: "sqlite_busy_text", err: errors.New("database is locked")},
		{name: "gorm_invalid_tx", err: gorm.ErrInvalidTransaction},
	}
	for _, tc := range infraErrs {
		t.Run(tc.name, func(t *testing.T) {
			db := openRadiusRetirementWorkerTestDB(t)
			now := time.Unix(4000, 0)
			intent := model.RadiusRetirementIntent{
				IntentKey: "worker-infra-" + tc.name, VictimSessionKey: "worker-victim-infra-" + tc.name,
				VictimOwnerVersion: 1, VictimIP: "10.10.1.32", Protocol: "openconnect",
				GroupID: 17, NASIdentity: "nas-infra", ClientIdentity: "client-infra",
				State: "pending", TrafficFoldState: "pending", AccountingDetachState: "pending", TunnelTerminationState: "pending",
			}
			if err := db.Create(&intent).Error; err != nil {
				t.Fatal(err)
			}
			worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
				DB: db, WorkerID: "worker-infra", Lease: 60 * time.Second,
				RetryDelay: 30 * time.Second, MaxRetryDelay: 30 * time.Minute, MaxCycleFailures: 1,
				Operations: &scriptableStepOps{err: tc.err}, Now: func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			worked, err := worker.RunOne(context.Background())
			if !worked || err == nil {
				t.Fatalf("expected worked=true and error, got worked=%v err=%v", worked, err)
			}
			var row model.RadiusRetirementIntent
			if err := db.First(&row, intent.Id).Error; err != nil {
				t.Fatal(err)
			}
			// Even with MaxCycleFailures=1, infra/context errors must NOT increment FailureCount and must NOT quarantine.
			if row.State != "pending" || row.FailureCount != 0 {
				t.Fatalf("infra/context error must not increment FailureCount or quarantine: %+v", row)
			}
		})
	}

	// Non-infra state/missing-record errors must count toward FailureCount and
	// eventually quarantine so intents cannot spin forever.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "allocation_state_err", err: database.ErrRadiusAllocationState},
		{name: "record_not_found_err", err: gorm.ErrRecordNotFound},
	} {
		t.Run("counts_failure_"+tc.name, func(t *testing.T) {
			db := openRadiusRetirementWorkerTestDB(t)
			now := time.Unix(4100, 0)
			intent := model.RadiusRetirementIntent{
				IntentKey: "worker-noninfra-" + tc.name, VictimSessionKey: "worker-victim-noninfra-" + tc.name,
				VictimOwnerVersion: 1, VictimIP: "10.10.1.33", Protocol: "openconnect",
				GroupID: 17, NASIdentity: "nas-noninfra", ClientIdentity: "client-noninfra",
				State: "pending", TrafficFoldState: "pending", AccountingDetachState: "pending", TunnelTerminationState: "pending",
			}
			if err := db.Create(&intent).Error; err != nil {
				t.Fatal(err)
			}
			worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
				DB: db, WorkerID: "worker-noninfra", Lease: 60 * time.Second,
				RetryDelay: 30 * time.Second, MaxRetryDelay: 30 * time.Minute, MaxCycleFailures: 1,
				Operations: &scriptableStepOps{err: tc.err}, Now: func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			worked, err := worker.RunOne(context.Background())
			if !worked || err == nil {
				t.Fatalf("expected worked=true and error, got worked=%v err=%v", worked, err)
			}
			var row model.RadiusRetirementIntent
			if err := db.First(&row, intent.Id).Error; err != nil {
				t.Fatal(err)
			}
			if row.State != "quarantined" || row.QuarantineReason != "max_cycle_failures" || row.FailureCount != 1 {
				t.Fatalf("expected quarantine on MaxCycleFailures=1 for %s, got %+v", tc.name, row)
			}
		})
	}
}
