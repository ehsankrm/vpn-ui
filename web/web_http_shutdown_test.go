package web

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func startHTTPShutdownTestServer(t *testing.T, s *Server, h http.HandlerFunc) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.listener = ln
	s.httpServer = &http.Server{Handler: h}
	go func() { _ = s.httpServer.Serve(ln) }()
	return "http://" + ln.Addr().String()
}

func TestServerHTTPShutdownDrainsInFlightRequestAfterContextCanceled(t *testing.T) {
	s := newShutdownTestServer(t, 3*time.Second)
	s.httpShutdownTimeout = 5 * time.Second
	started := make(chan struct{})
	url := startHTTPShutdownTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
	type res struct {
		code int
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			ch <- res{err: err}
			return
		}
		resp.Body.Close()
		ch <- res{code: resp.StatusCode}
	}()
	<-started
	if err := s.Stop(); err != nil && !errors.Is(err, net.ErrClosed) && !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Stop returned error: %v", err)
	}
	if s.ctx.Err() == nil {
		t.Fatal("server context should be canceled")
	}
	r := <-ch
	if r.err != nil || r.code != http.StatusOK {
		t.Fatalf("in-flight request not drained: code=%d err=%v", r.code, r.err)
	}
}

func TestServerHTTPShutdownTimeoutIsBounded(t *testing.T) {
	s := newShutdownTestServer(t, 3*time.Second)
	s.httpShutdownTimeout = 150 * time.Millisecond
	started := make(chan struct{})
	release := make(chan struct{})
	url := startHTTPShutdownTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})
	defer close(release)
	go func() {
		if resp, err := http.Get(url); err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	begin := time.Now()
	err := s.Stop()
	elapsed := time.Since(begin)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("shutdown used canceled context: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Stop not bounded: %v", elapsed)
	}
}
