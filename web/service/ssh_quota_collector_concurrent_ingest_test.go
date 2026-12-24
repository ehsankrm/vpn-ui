package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestSSHQuotaCollectorConcurrentIngestConvergesOnSingleDurableBatch(t *testing.T) {
	db := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh-concurrent-ingest.db"))
	manager := newSshManager()
	account := manager.acctFor(73, "concurrent-ssh@example.test")
	account.up.Add(1200)
	account.down.Add(3400)
	manager.setQuotaTrackingActive(true)

	adapter := newActiveSSHQuotaCollectorAdapter(db, manager, "boot-concurrent-ingest")
	engine := sshQuotaTestEngine(db, adapter)

	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := engine.IngestOnce(context.Background())
			if err != nil && !errors.Is(err, ErrSSHCollectorNoTraffic) {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent SSH collector ingest failed: %v", err)
	}

	assertSSHQuotaCounts(t, db, 1, 2, 2, 1)
	var pending int64
	if err := db.Model(&model.SSHCollectorPendingBatch{}).Count(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("durable SSH source spool rows=%d want 0 after concurrent ACK", pending)
	}
	var total int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Select("COALESCE(SUM(delta_bytes), 0)").Scan(&total).Error; err != nil {
		t.Fatal(err)
	}
	if total != -4600 {
		t.Fatalf("concurrent ingest ledger debit=%d want -4600", total)
	}
}
