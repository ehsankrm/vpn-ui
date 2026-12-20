//go:build linux

package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestNftQuotaReconcileLockSerializesWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota.lock")
	entered := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- withNftQuotaReconcileLock(context.Background(), path, func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	var secondEntered atomic.Bool
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- withNftQuotaReconcileLock(context.Background(), path, func() error {
			secondEntered.Store(true)
			return nil
		})
	}()
	select {
	case err := <-secondDone:
		t.Fatalf("second writer bypassed lock: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	if secondEntered.Load() {
		t.Fatal("second writer entered while first writer held the lock")
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("second writer did not enter after lock release")
	}
	if !secondEntered.Load() {
		t.Fatal("second writer callback was not invoked")
	}
}

func TestNftQuotaReconcileLockHonorsContextCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota.lock")
	entered := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- withNftQuotaReconcileLock(context.Background(), path, func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err := withNftQuotaReconcileLock(ctx, path, func() error {
		t.Fatal("callback must not run after cancellation while lock is held")
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}
