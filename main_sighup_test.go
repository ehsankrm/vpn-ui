package main

import (
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/sub"
	"github.com/mhsanaei/3x-ui/v2/web"
	"github.com/op/go-logging"
	"github.com/robfig/cron/v3"
)

func TestRestartWebServerOnSIGHUPWaitsForCronDoneAndAbortsOnUnclosedCronDone(t *testing.T) {
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	logger.InitLogger(logging.CRITICAL)
	if err := database.InitDB(filepath.Join(t.TempDir(), "sighup-test.db")); err != nil {
		t.Fatalf("init test db: %v", err)
	}
	t.Cleanup(func() {
		_ = database.CloseDB()
		logger.CloseLogger()
	})

	t.Run("waits_until_blocked_job_exits_and_CronDone_closes", func(t *testing.T) {
		prev := web.NewServer()
		prev.SetCronStopTimeout(40 * time.Millisecond)
		c := cron.New(cron.WithSeconds())
		c.Start()
		prev.SetCron(c)

		inJob := make(chan struct{})
		releaseJob := make(chan struct{})
		var once sync.Once
		var jobDone atomic.Bool

		if _, err := c.AddFunc("@every 1s", func() {
			once.Do(func() { close(inJob) })
			<-releaseJob
			jobDone.Store(true)
		}); err != nil {
			t.Fatal(err)
		}

		select {
		case <-inJob:
		case <-time.After(3 * time.Second):
			close(releaseJob)
			_ = prev.Stop()
			t.Fatal("blocked job did not start in time")
		}

		newStarted := make(chan struct{})
		var restartErr error
		var restartOut *web.Server
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			restartOut, restartErr = restartWebServerOnSIGHUP(prev, 0, func() (*web.Server, error) {
				close(newStarted)
				return web.NewServer(), nil
			})
		}()

		// Even after prev.Stop() times out (40ms), new server MUST NOT start while CronDone() is open.
		select {
		case <-newStarted:
			close(releaseJob)
			wg.Wait()
			t.Fatal("new server started before previous server CronDone() closed")
		case <-time.After(120 * time.Millisecond):
		}

		close(releaseJob)
		select {
		case <-newStarted:
		case <-time.After(3 * time.Second):
			wg.Wait()
			t.Fatal("new server did not start after CronDone() closed")
		}
		wg.Wait()

		if restartErr != nil {
			t.Fatalf("restartWebServerOnSIGHUP failed: %v", restartErr)
		}
		if restartOut == nil || !jobDone.Load() {
			t.Fatalf("expected non-nil new server and completed old job, out=%v jobDone=%v", restartOut, jobDone.Load())
		}
	})

	t.Run("does_not_start_new_server_if_CronDone_never_closes_within_drainTimeout", func(t *testing.T) {
		prev := web.NewServer()
		prev.SetCronStopTimeout(20 * time.Millisecond)
		c := cron.New(cron.WithSeconds())
		c.Start()
		prev.SetCron(c)

		inJob := make(chan struct{})
		releaseJob := make(chan struct{})
		var once sync.Once
		t.Cleanup(func() {
			close(releaseJob)
			if done := prev.CronDone(); done != nil {
				<-done
			}
		})

		if _, err := c.AddFunc("@every 1s", func() {
			once.Do(func() { close(inJob) })
			<-releaseJob
		}); err != nil {
			t.Fatal(err)
		}

		select {
		case <-inJob:
		case <-time.After(3 * time.Second):
			t.Fatal("blocked job did not start in time")
		}

		var newServerCalled atomic.Bool
		next, err := restartWebServerOnSIGHUP(prev, 40*time.Millisecond, func() (*web.Server, error) {
			newServerCalled.Store(true)
			return web.NewServer(), nil
		})
		if err == nil || next != nil {
			t.Fatalf("expected drain error and nil server, got next=%v err=%v", next, err)
		}
		if newServerCalled.Load() {
			t.Fatal("new server must not be started when CronDone() does not close")
		}
	})

	t.Run("full_sighup_ordering_stops_sub_and_drains_web_before_starting_new_web_and_sub", func(t *testing.T) {
		prevWeb := web.NewServer()
		prevWeb.SetCronStopTimeout(30 * time.Millisecond)
		c := cron.New(cron.WithSeconds())
		c.Start()
		prevWeb.SetCron(c)

		inJob := make(chan struct{})
		releaseJob := make(chan struct{})
		var once sync.Once
		var mu sync.Mutex
		var events []string
		record := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}

		if _, err := c.AddFunc("@every 1s", func() {
			once.Do(func() { close(inJob) })
			<-releaseJob
			record("old_web_job_done")
		}); err != nil {
			t.Fatal(err)
		}

		select {
		case <-inJob:
		case <-time.After(3 * time.Second):
			close(releaseJob)
			_ = prevWeb.Stop()
			t.Fatal("blocked job did not start in time")
		}

		doneCh := make(chan struct{})
		var outWeb *web.Server
		var outSub *sub.Server
		var restartErr error
		go func() {
			defer close(doneCh)
			outWeb, outSub, restartErr = restartServersOnSIGHUP(
				prevWeb,
				0,
				func() error {
					record("sub_stop")
					return nil
				},
				func() (*web.Server, error) {
					record("web_start")
					return web.NewServer(), nil
				},
				func() (*sub.Server, error) {
					record("sub_start")
					return sub.NewServer(), nil
				},
			)
		}()

		// Give SIGHUP enough time to pass sub_stop and prevWeb.Stop() 30ms timeout.
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		midEvents := append([]string(nil), events...)
		mu.Unlock()
		if !reflect.DeepEqual(midEvents, []string{"sub_stop"}) {
			close(releaseJob)
			<-doneCh
			t.Fatalf("unexpected events before CronDone closed: %v", midEvents)
		}

		close(releaseJob)
		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("restartServersOnSIGHUP did not finish after CronDone closed")
		}
		if restartErr != nil || outWeb == nil || outSub == nil {
			t.Fatalf("expected clean full restart, got web=%v sub=%v err=%v", outWeb, outSub, restartErr)
		}
		want := []string{"sub_stop", "old_web_job_done", "web_start", "sub_start"}
		if !reflect.DeepEqual(events, want) {
			t.Fatalf("unexpected SIGHUP event order: got %v, want %v", events, want)
		}
	})

	t.Run("no_partial_sub_start_when_web_CronDone_never_closes", func(t *testing.T) {
		prevWeb := web.NewServer()
		prevWeb.SetCronStopTimeout(20 * time.Millisecond)
		c := cron.New(cron.WithSeconds())
		c.Start()
		prevWeb.SetCron(c)

		inJob := make(chan struct{})
		releaseJob := make(chan struct{})
		var once sync.Once
		t.Cleanup(func() {
			close(releaseJob)
			if done := prevWeb.CronDone(); done != nil {
				<-done
			}
		})

		if _, err := c.AddFunc("@every 1s", func() {
			once.Do(func() { close(inJob) })
			<-releaseJob
		}); err != nil {
			t.Fatal(err)
		}

		select {
		case <-inJob:
		case <-time.After(3 * time.Second):
			t.Fatal("blocked job did not start in time")
		}

		var subStopped, webStarted, subStarted atomic.Bool
		outWeb, outSub, err := restartServersOnSIGHUP(
			prevWeb,
			40*time.Millisecond,
			func() error {
				subStopped.Store(true)
				return nil
			},
			func() (*web.Server, error) {
				webStarted.Store(true)
				return web.NewServer(), nil
			},
			func() (*sub.Server, error) {
				subStarted.Store(true)
				return sub.NewServer(), nil
			},
		)
		if err == nil || outWeb != nil || outSub != nil {
			t.Fatalf("expected drain failure and nil servers, got web=%v sub=%v err=%v", outWeb, outSub, err)
		}
		if !subStopped.Load() || webStarted.Load() || subStarted.Load() {
			t.Fatalf("partial restart occurred: subStopped=%v webStarted=%v subStarted=%v",
				subStopped.Load(), webStarted.Load(), subStarted.Load())
		}
	})

	t.Run("stopSub_failure_aborts_before_starting_web_or_sub", func(t *testing.T) {
		var webStarted, subStarted atomic.Bool
		outWeb, outSub, err := restartServersOnSIGHUP(
			nil,
			0,
			func() error { return errors.New("sub stop failed") },
			func() (*web.Server, error) {
				webStarted.Store(true)
				return web.NewServer(), nil
			},
			func() (*sub.Server, error) {
				subStarted.Store(true)
				return sub.NewServer(), nil
			},
		)
		if err == nil || outWeb != nil || outSub != nil {
			t.Fatalf("expected error and nil servers on stopSub failure, got web=%v sub=%v err=%v", outWeb, outSub, err)
		}
		if webStarted.Load() || subStarted.Load() {
			t.Fatalf("no new servers should start after stopSub failure: webStarted=%v subStarted=%v",
				webStarted.Load(), subStarted.Load())
		}
	})

	t.Run("startSub_failure_rolls_back_new_web_and_waits_for_its_CronDone", func(t *testing.T) {
		nextWeb := web.NewServer()
		nextWeb.SetCronStopTimeout(30 * time.Millisecond)
		c := cron.New(cron.WithSeconds())
		c.Start()
		nextWeb.SetCron(c)

		inJob := make(chan struct{})
		releaseJob := make(chan struct{})
		var once sync.Once
		var jobDone atomic.Bool
		if _, err := c.AddFunc("@every 1s", func() {
			once.Do(func() { close(inJob) })
			<-releaseJob
			jobDone.Store(true)
		}); err != nil {
			t.Fatal(err)
		}

		doneCh := make(chan struct{})
		var outWeb *web.Server
		var outSub *sub.Server
		var restartErr error
		go func() {
			defer close(doneCh)
			outWeb, outSub, restartErr = restartServersOnSIGHUP(
				nil,
				0,
				func() error { return nil },
				func() (*web.Server, error) {
					select {
					case <-inJob:
					case <-time.After(3 * time.Second):
						return nil, errors.New("nextWeb job did not start")
					}
					return nextWeb, nil
				},
				func() (*sub.Server, error) {
					return nil, errors.New("sub start failed")
				},
			)
		}()

		// restartServersOnSIGHUP must NOT return until nextWeb's CronDone() closes.
		select {
		case <-doneCh:
			close(releaseJob)
			t.Fatal("restartServersOnSIGHUP returned before rolled-back nextWeb CronDone() closed")
		case <-time.After(120 * time.Millisecond):
		}

		close(releaseJob)
		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("restartServersOnSIGHUP did not finish rollback after CronDone() closed")
		}
		if restartErr == nil || outWeb != nil || outSub != nil {
			t.Fatalf("expected error and nil servers after startSub rollback, got web=%v sub=%v err=%v", outWeb, outSub, restartErr)
		}
		if !jobDone.Load() {
			t.Fatal("expected rolled-back nextWeb job to finish before returning")
		}
		if done := nextWeb.CronDone(); done == nil {
			t.Fatal("expected non-nil nextWeb.CronDone() after rollback")
		} else {
			select {
			case <-done:
			default:
				t.Fatal("expected nextWeb.CronDone() to be closed after rollback")
			}
		}
	})
}
