package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/global"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/op/go-logging"
	"github.com/robfig/cron/v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func initShutdownTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	logger.InitLogger(logging.CRITICAL)
	if err := database.InitDB(filepath.Join(t.TempDir(), "shutdown-test.db")); err != nil {
		t.Fatalf("init test db: %v", err)
	}
	t.Cleanup(func() {
		_ = database.CloseDB()
		logger.CloseLogger()
	})
}

func newShutdownTestServer(t *testing.T, timeout time.Duration) *Server {
	t.Helper()
	initShutdownTestEnv(t)
	s := NewServer()
	s.cronStopTimeout = timeout
	s.cron = cron.New(cron.WithSeconds())
	s.cron.Start()
	return s
}

func TestServerStopWaitsForRunningCronJobWithoutDeadlock(t *testing.T) {
	s := newShutdownTestServer(t, 3*time.Second)

	started := make(chan struct{})
	var startOnce sync.Once
	var finished atomic.Bool
	var observedCanceled atomic.Bool

	if _, err := s.cron.AddFunc("@every 1s", func() {
		startOnce.Do(func() { close(started) })
		<-s.ctx.Done()
		observedCanceled.Store(true)
		time.Sleep(40 * time.Millisecond)
		finished.Store(true)
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("cron job did not start in time")
	}

	if err := s.Stop(); err != nil {
		t.Fatalf("Server.Stop returned unexpected error: %v", err)
	}
	if !observedCanceled.Load() {
		t.Fatal("running cron job did not observe server context cancellation before shutdown wait")
	}
	if !finished.Load() {
		t.Fatal("Server.Stop returned before running cron job finished")
	}

	// Second Stop must remain idempotent and never deadlock.
	if err := s.Stop(); err != nil {
		t.Fatalf("second Server.Stop returned unexpected error: %v", err)
	}
}

func TestServerStopTimesOutHungCronJobWithoutDeadlock(t *testing.T) {
	s := newShutdownTestServer(t, 120*time.Millisecond)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	t.Cleanup(func() { close(release) })

	if _, err := s.cron.AddFunc("@every 1s", func() {
		startOnce.Do(func() { close(started) })
		<-release
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("hung cron job did not start in time")
	}

	start := time.Now()
	err := s.Stop()
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timed out waiting") {
		t.Fatalf("expected cron shutdown timeout error, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Server.Stop took too long on hung job: %s", elapsed)
	}
}

func TestNftQuotaCollectorCronJobPreventsConcurrentExecution(t *testing.T) {
	initShutdownTestEnv(t)
	ctx := context.Background()

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var collectCalls atomic.Int32

	job := newNftQuotaCollectorCronJob(
		ctx,
		func(context.Context, time.Time) (string, error) {
			return "gen-concurrent", nil
		},
		func(context.Context, string) error {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)
			collectCalls.Add(1)
			enterOnce.Do(func() { close(entered) })
			<-release
			return nil
		},
	)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		job.Run()
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first collector tick did not enter collect")
	}

	// Overlapping ticks while first run is active must be skipped by SkipIfStillRunning.
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			job.Run()
		}()
	}
	time.Sleep(40 * time.Millisecond)
	close(release)
	wg.Wait()

	if maxInFlight.Load() != 1 {
		t.Fatalf("collector ran concurrently: maxInFlight=%d want 1", maxInFlight.Load())
	}
	if collectCalls.Load() != 1 {
		t.Fatalf("overlapping ticks were not skipped: collectCalls=%d want 1", collectCalls.Load())
	}
}

func TestServerStopDrainsRunningNftQuotaCollectorJob(t *testing.T) {
	s := newShutdownTestServer(t, 3*time.Second)

	entered := make(chan struct{})
	var enterOnce sync.Once
	var collectorDrained atomic.Bool
	var collectorRuns atomic.Int32

	collectorJob := newNftQuotaCollectorCronJob(
		s.ctx,
		func(ctx context.Context, _ time.Time) (string, error) {
			return "gen-drain", nil
		},
		func(ctx context.Context, generationKey string) error {
			collectorRuns.Add(1)
			enterOnce.Do(func() { close(entered) })
			<-ctx.Done()
			time.Sleep(40 * time.Millisecond)
			collectorDrained.Store(true)
			return ctx.Err()
		},
	)

	if _, err := s.cron.AddJob("@every 1s", collectorJob); err != nil {
		t.Fatal(err)
	}

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("collector cron job did not start in time")
	}

	if err := s.Stop(); err != nil {
		t.Fatalf("Server.Stop returned error while draining collector: %v", err)
	}
	if !collectorDrained.Load() {
		t.Fatal("Server.Stop exited before in-flight NFT quota collector drained")
	}
	runsAfterStop := collectorRuns.Load()
	time.Sleep(100 * time.Millisecond)
	if collectorRuns.Load() != runsAfterStop {
		t.Fatalf("collector started again after Server.Stop: before=%d after=%d", runsAfterStop, collectorRuns.Load())
	}
}

func TestNftQuotaCollectorCronJobErrorAndRetry(t *testing.T) {
	initShutdownTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var tick int
	var collected []string
	prepareErr := errors.New("ruleset changed; reconciliation required")
	collectErr := errors.New("transient snapshot read failure")

	job := newNftQuotaCollectorCronJob(
		ctx,
		func(_ context.Context, _ time.Time) (string, error) {
			tick++
			switch tick {
			case 1:
				return "", prepareErr
			case 2, 3:
				return "gen-1", nil
			default:
				return "gen-2", nil
			}
		},
		func(_ context.Context, generationKey string) error {
			collected = append(collected, generationKey)
			if len(collected) == 1 {
				return collectErr
			}
			return nil
		},
	)

	// Tick 1: prepare error fails closed and skips collect.
	job.Run()
	if len(collected) != 0 {
		t.Fatalf("collect must not run when prepare fails, got %v", collected)
	}

	// Tick 2: prepare succeeds, collect returns transient error.
	job.Run()
	// Tick 3: retry succeeds on same generation.
	job.Run()
	// Tick 4: generation key rotates cleanly.
	job.Run()

	if len(collected) != 3 || collected[0] != "gen-1" || collected[1] != "gen-1" || collected[2] != "gen-2" {
		t.Fatalf("unexpected collector retry sequence: %v", collected)
	}

	// Tick 5: canceled context prevents starting new prepare/collect pass.
	cancel()
	beforeCancelTick := tick
	job.Run()
	if tick != beforeCancelTick || len(collected) != 3 {
		t.Fatalf("canceled tick must not invoke prepare or collect: tick=%d collected=%v", tick, collected)
	}
}

func TestRadiusRetirementCronJobFiveStatesAndLimits(t *testing.T) {
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	logger.InitLogger(logging.CRITICAL)
	t.Cleanup(logger.CloseLogger)

	t.Run("empty_queue_returns_after_one_call", func(t *testing.T) {
		var calls int
		job := newRadiusRetirementCronJob(context.Background(), 25*time.Second, 20*time.Second, 8, func(context.Context) (bool, error) {
			calls++
			return false, nil
		})
		job.Run()
		if calls != 1 {
			t.Fatalf("expected 1 call on empty queue, got %d", calls)
		}
	})

	t.Run("caps_at_max_intents_per_tick_and_sets_deadlines", func(t *testing.T) {
		var calls int
		job := newRadiusRetirementCronJob(context.Background(), 25*time.Second, 20*time.Second, 8, func(runCtx context.Context) (bool, error) {
			calls++
			if _, ok := runCtx.Deadline(); !ok {
				t.Fatal("expected runCtx to have deadline")
			}
			return true, nil
		})
		job.Run()
		if calls != 8 {
			t.Fatalf("expected 8 calls capped by maxIntentsPerTick, got %d", calls)
		}
	})

	t.Run("claim_failure_stops_tick_immediately", func(t *testing.T) {
		var calls int
		job := newRadiusRetirementCronJob(context.Background(), 25*time.Second, 20*time.Second, 8, func(context.Context) (bool, error) {
			calls++
			return false, errors.New("db claim failed")
		})
		job.Run()
		if calls != 1 {
			t.Fatalf("expected 1 call on claim failure, got %d", calls)
		}
	})

	t.Run("structural_retry_or_persist_error_stops_tick_immediately", func(t *testing.T) {
		for _, structuralErr := range []error{
			fmt.Errorf("%w: db locked", service.ErrRadiusRetirementRetryScheduleFailed),
			fmt.Errorf("%w: lease lost", service.ErrRadiusRetirementStepPersistFailed),
		} {
			var calls int
			job := newRadiusRetirementCronJob(context.Background(), 25*time.Second, 20*time.Second, 8, func(context.Context) (bool, error) {
				calls++
				return true, structuralErr
			})
			job.Run()
			if calls != 1 {
				t.Fatalf("expected 1 call on structural error %v, got %d", structuralErr, calls)
			}
		}
	})

	t.Run("operation_error_with_retry_scheduled_continues_to_next_intent", func(t *testing.T) {
		var calls int
		job := newRadiusRetirementCronJob(context.Background(), 25*time.Second, 20*time.Second, 8, func(context.Context) (bool, error) {
			calls++
			if calls == 1 {
				return true, errors.New("transient ambiguous session")
			}
			if calls == 2 {
				return true, nil
			}
			return false, nil
		})
		job.Run()
		if calls != 3 {
			t.Fatalf("expected 3 calls (fail+retry, succeed, empty), got %d", calls)
		}
	})
}

func TestServerStopWaitsForRadiusRetirementWorkerAndSQLiteLockDelay(t *testing.T) {
	t.Run("normal_shutdown_cancels_worker_and_waits", func(t *testing.T) {
		s := newShutdownTestServer(t, 3*time.Second)

		started := make(chan struct{})
		var startOnce sync.Once
		var exited atomic.Bool
		var runs atomic.Int32

		if _, err := s.cron.AddJob("@every 1s", newRadiusRetirementCronJob(
			s.ctx,
			25*time.Second,
			20*time.Second,
			8,
			func(runCtx context.Context) (bool, error) {
				runs.Add(1)
				startOnce.Do(func() { close(started) })
				<-runCtx.Done()
				exited.Store(true)
				return true, runCtx.Err()
			},
		)); err != nil {
			t.Fatal(err)
		}

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			_ = s.Stop()
			t.Fatal("retirement cron job did not start in time")
		}

		if err := s.Stop(); err != nil {
			t.Fatalf("Server.Stop() failed: %v", err)
		}
		if !exited.Load() {
			t.Fatal("Server.Stop() returned before retirement worker exited")
		}
		if done := s.CronDone(); done == nil {
			t.Fatal("expected non-nil CronDone channel")
		} else {
			select {
			case <-done:
			default:
				t.Fatal("expected CronDone channel to be closed after clean Stop()")
			}
		}
		runsAtStop := runs.Load()
		time.Sleep(120 * time.Millisecond)
		if runs.Load() != runsAtStop {
			t.Fatalf("unexpected tick after Stop(): before=%d after=%d", runsAtStop, runs.Load())
		}
	})

	t.Run("sqlite_real_write_lock_longer_than_cronStopTimeout_blocks_CloseDB_until_CronDone", func(t *testing.T) {
		t.Setenv("XUI_LOG_FOLDER", t.TempDir())
		logger.InitLogger(logging.CRITICAL)
		dbPath := filepath.Join(t.TempDir(), "shutdown-sqlite-lock.db")
		if err := database.InitDB(dbPath); err != nil {
			t.Fatalf("init test db: %v", err)
		}
		defer logger.CloseLogger()

		db := database.GetDB()
		intent := model.RadiusRetirementIntent{
			IntentKey: "shutdown-sqlite-lock-1", VictimSessionKey: "shutdown-victim-lock",
			VictimOwnerVersion: 1, VictimIP: "10.10.1.99", Protocol: "openconnect",
			GroupID: 19, NASIdentity: "nas-lock", ClientIdentity: "client-lock",
			State: "pending", TrafficFoldState: "pending",
			AccountingDetachState: "pending", TunnelTerminationState: "pending",
		}
		if err := db.Create(&intent).Error; err != nil {
			t.Fatal(err)
		}

		// Second SQLite connection on the exact same DB file to hold a real BEGIN IMMEDIATE write lock.
		lockerGorm, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
		if err != nil {
			t.Fatalf("open locker sqlite db: %v", err)
		}
		lockerSQL, err := lockerGorm.DB()
		if err != nil {
			t.Fatal(err)
		}
		defer lockerSQL.Close()
		lockerConn, err := lockerSQL.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer lockerConn.Close()

		readyForLock := make(chan struct{})
		lockHeld := make(chan struct{})
		ops := &sqliteLockTestOps{readyForLock: readyForLock, lockHeld: lockHeld}
		worker, err := service.NewRadiusRetirementWorker(service.RadiusRetirementWorkerConfig{
			DB: db, WorkerID: "shutdown-sqlite-worker", Lease: 60 * time.Second,
			RetryDelay: 30 * time.Second, Operations: ops,
		})
		if err != nil {
			t.Fatal(err)
		}

		s := NewServer()
		s.cronStopTimeout = 50 * time.Millisecond
		s.cron = cron.New(cron.WithSeconds())
		s.cron.Start()

		if _, err := s.cron.AddJob("@every 1s", newRadiusRetirementCronJob(
			s.ctx,
			25*time.Second,
			20*time.Second,
			8,
			worker.RunOne,
		)); err != nil {
			t.Fatal(err)
		}

		// Wait until TerminateTunnel is about to return so MarkRadiusRetirementStep will hit the SQLite write lock.
		select {
		case <-readyForLock:
		case <-time.After(3 * time.Second):
			close(lockHeld)
			_ = s.Stop()
			_ = database.CloseDB()
			t.Fatal("worker did not reach pre-lock point in time")
		}

		if _, err := lockerConn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
			close(lockHeld)
			_ = s.Stop()
			_ = database.CloseDB()
			t.Fatalf("BEGIN IMMEDIATE failed: %v", err)
		}
		if _, err := lockerConn.ExecContext(context.Background(), "UPDATE radius_retirement_intents SET updated_at = updated_at WHERE id = ?", intent.Id); err != nil {
			_, _ = lockerConn.ExecContext(context.Background(), "ROLLBACK")
			close(lockHeld)
			_ = s.Stop()
			_ = database.CloseDB()
			t.Fatalf("acquiring SQLite write lock failed: %v", err)
		}
		close(lockHeld)

		// Give MarkRadiusRetirementStep a moment to enter SQLite busy_timeout wait, then call Server.Stop().
		time.Sleep(30 * time.Millisecond)
		stopErr := s.Stop()
		if stopErr == nil || !strings.Contains(stopErr.Error(), "timed out waiting") {
			_, _ = lockerConn.ExecContext(context.Background(), "ROLLBACK")
			_ = database.CloseDB()
			t.Fatalf("expected cronStopTimeout error while SQLite lock held, got %v", stopErr)
		}

		done := s.CronDone()
		if done == nil {
			_, _ = lockerConn.ExecContext(context.Background(), "ROLLBACK")
			_ = database.CloseDB()
			t.Fatal("expected non-nil CronDone()")
		}
		select {
		case <-done:
			_, _ = lockerConn.ExecContext(context.Background(), "ROLLBACK")
			_ = database.CloseDB()
			t.Fatal("CronDone must remain open while worker is blocked on SQLite write lock")
		default:
		}

		// Guard CloseDB() behind <-CronDone(): CloseDB must NOT run until CronDone closes.
		var dbClosed atomic.Bool
		closeDone := make(chan error, 1)
		go func() {
			<-done
			dbClosed.Store(true)
			closeDone <- database.CloseDB()
		}()

		time.Sleep(40 * time.Millisecond)
		if dbClosed.Load() {
			_, _ = lockerConn.ExecContext(context.Background(), "ROLLBACK")
			t.Fatal("CloseDB() ran before CronDone() closed")
		}

		// Release the real SQLite write lock; worker must complete MarkRadiusRetirementStep + CompleteRadiusRetirement.
		if _, err := lockerConn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			t.Fatalf("ROLLBACK failed: %v", err)
		}

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("CloseDB after CronDone failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("CronDone and CloseDB did not finish after SQLite lock release")
		}

		// Re-open DB read-only to prove RetryRadiusRetirement actually persisted after SQLite lock release.
		verifyDB, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		verifySQL, _ := verifyDB.DB()
		defer verifySQL.Close()
		var final model.RadiusRetirementIntent
		if err := verifyDB.First(&final, intent.Id).Error; err != nil {
			t.Fatal(err)
		}
		if final.State != "pending" || final.LastError != "transient error during sqlite lock" || final.NextAttemptAt <= 0 {
			t.Fatalf("expected intent retry persisted after SQLite lock release, got %+v", final)
		}
	})
}

type sqliteLockTestOps struct {
	readyForLock chan struct{}
	lockHeld     chan struct{}
	once         sync.Once
}

func (o *sqliteLockTestOps) TerminateTunnel(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	o.once.Do(func() { close(o.readyForLock) })
	<-o.lockHeld
	return errors.New("transient error during sqlite lock")
}

func (o *sqliteLockTestOps) FoldTraffic(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	return nil
}

func (o *sqliteLockTestOps) DetachAccounting(_ context.Context, _ model.RadiusRetirementIntent, _ string) error {
	return nil
}

func TestWebServerStartFailureCleansUpActivatedResources(t *testing.T) {
	initShutdownTestEnv(t)

	// Bind an ephemeral TCP port so Server.Start() activates cron & router, then fails at net.Listen.
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	defer occupiedLn.Close()
	port := occupiedLn.Addr().(*net.TCPAddr).Port

	s := NewServer()
	global.SetWebServer(s)
	t.Cleanup(func() { global.SetWebServer(nil) })
	if err := s.settingService.SetListen("127.0.0.1"); err != nil {
		t.Fatalf("SetListen failed: %v", err)
	}
	if err := s.settingService.SetPort(port); err != nil {
		t.Fatalf("SetPort failed: %v", err)
	}

	if err := s.Start(); err == nil {
		_ = s.Stop()
		t.Fatal("expected Start() to fail when port is already bound")
	}

	if s.ctx.Err() == nil {
		t.Fatal("expected Server context to be canceled by Start() cleanup")
	}
	done := s.CronDone()
	if done == nil {
		t.Fatal("expected CronDone() to be populated after Start() activated cron and rolled back")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("expected CronDone() to be closed after Start() rollback")
	}
}
