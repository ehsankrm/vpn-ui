package web

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/op/go-logging"
	"github.com/robfig/cron/v3"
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
