//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const defaultNftQuotaReconcileLockPath = "/run/lock/vpn-ui-nft-quota-reconcile.lock"

// withNftQuotaReconcileLock holds an OS-level advisory lock for the entire
// reconciliation callback. The lock is shared by processes on this host and is
// deliberately separate from SQLite's short-lived transaction locks. Every
// process that mutates quota rules must use the same path and this helper.
func withNftQuotaReconcileLock(ctx context.Context, lockPath string, fn func() error) error {
	if ctx == nil || fn == nil {
		return errors.New("nft quota reconciler: context and callback are required")
	}
	if lockPath == "" {
		lockPath = defaultNftQuotaReconcileLockPath
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		return fmt.Errorf("nft quota reconciler: create lock directory: %w", err)
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("nft quota reconciler: open lock file: %w", err)
	}
	defer file.Close()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
			return fn()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("nft quota reconciler: acquire host lock: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
