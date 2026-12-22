package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"golang.org/x/crypto/ssh"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type sshQuotaTestMapper struct{}

func (sshQuotaTestMapper) MapBatch(_ context.Context, _ database.CollectorSourceDescriptor, source database.CollectorSourceBatch) (database.QuotaBatchCommit, error) {
	commit := database.QuotaBatchCommit{Batch: source.Batch, Checkpoint: source.Checkpoint}
	for _, event := range source.Events {
		commit.Events = append(commit.Events, database.QuotaBatchEvent{
			Journal: event,
			Ledger: model.QuotaLedgerEntry{
				IdempotencyKey: "ssh-test:" + event.EventKey,
				OwnerUserID:    1, QuotaID: 1, AccountID: 1,
				EntryType: "usage", DeltaBytes: -event.Bytes,
			},
		})
	}
	return commit, nil
}

func openSSHQuotaTestDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(path+"?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=10000"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	models := []any{
		&model.CollectorSource{}, &model.CollectorGeneration{}, &model.CollectorBatch{},
		&model.CollectorJournal{}, &model.CollectorCheckpoint{}, &model.QuotaLedgerEntry{},
		&model.SSHCollectorPendingBatch{},
		&model.Inbound{}, &model.ClientGroup{}, &model.GroupInbound{},
	}
	for _, item := range models {
		if err := gdb.AutoMigrate(item); err != nil {
			t.Fatalf("migrate %T: %v", item, err)
		}
	}
	return gdb
}

func sshQuotaTestEngine(gdb *gorm.DB, adapter database.CollectorAdapter) *database.CollectorEngine {
	// Test fixtures deliberately use a different ID space for Group and Inbound.
	// This catches accidental attribution of traffic to the technical Inbound ID.
	if ssh, ok := adapter.(*sshQuotaCollectorAdapter); ok && ssh.manager != nil {
		for key := range ssh.manager.snapshotQuotaCounters() {
			groupID := 10000 + key.inboundId
			var existing model.GroupInbound
			err := gdb.Where("inbound_id = ?", key.inboundId).First(&existing).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				var inbound model.Inbound
				inboundErr := gdb.First(&inbound, key.inboundId).Error
				if errors.Is(inboundErr, gorm.ErrRecordNotFound) {
					if err := gdb.Create(&model.Inbound{Id: key.inboundId, Tag: fmt.Sprintf("ssh-test-%d", key.inboundId)}).Error; err != nil { panic(err) }
				} else if inboundErr != nil { panic(inboundErr) }
				if err := gdb.Create(&model.ClientGroup{ID: groupID, Name: fmt.Sprintf("ssh-group-%d", key.inboundId)}).Error; err != nil { panic(err) }
				if err := gdb.Create(&model.GroupInbound{GroupID: groupID, InboundID: key.inboundId}).Error; err != nil { panic(err) }
			} else if err != nil { panic(err) }
		}
	}
	// Test setup explicitly prepares the collector generation before ingestion.
	// The production engine must never silently create an unbaselined generation.
	desc := adapter.Descriptor()
	var source model.CollectorSource
	if err := gdb.Where("source_key = ?", desc.SourceKey).First(&source).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		source = model.CollectorSource{SourceKey: desc.SourceKey, SourceType: desc.SourceType,
			NodeID: desc.NodeID, InstanceKey: desc.InstanceKey, State: model.CollectorSourceActive}
		if err := gdb.Create(&source).Error; err != nil {
			panic(err)
		}
	} else if err != nil {
		panic(err)
	}
	var generation model.CollectorGeneration
	if err := gdb.Where("source_id = ? AND generation_key = ?", source.Id, desc.GenerationKey).First(&generation).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		generation = model.CollectorGeneration{SourceID: source.Id, GenerationKey: desc.GenerationKey,
			ProcessIdentity: desc.ProcessIdentity, State: model.CollectorGenerationOpen, StartedAt: time.Now().Unix()}
		if err := gdb.Create(&generation).Error; err != nil {
			panic(err)
		}
	} else if err != nil {
		panic(err)
	}
	return &database.CollectorEngine{DB: gdb, Adapter: adapter, Mapper: sshQuotaTestMapper{}}
}

func assertSSHQuotaCounts(t *testing.T, gdb *gorm.DB, batches, events, ledgers, checkpoints int64) {
	t.Helper()
	for _, item := range []struct {
		name  string
		model any
		want  int64
	}{
		{"batches", &model.CollectorBatch{}, batches},
		{"events", &model.CollectorJournal{}, events},
		{"ledgers", &model.QuotaLedgerEntry{}, ledgers},
		{"checkpoints", &model.CollectorCheckpoint{}, checkpoints},
	} {
		var got int64
		if err := gdb.Model(item.model).Count(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got != item.want {
			t.Fatalf("%s=%d want %d", item.name, got, item.want)
		}
	}
}

func TestSSHQuotaCollectorStagesSourceFactsAndAcknowledgesAfterCommit(t *testing.T) {
	gdb := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh.db"))
	manager := newSshManager()
	acct := manager.acctFor(17, "alice@example.test")
	acct.up.Add(1200)
	acct.down.Add(3400)
	manager.setQuotaTrackingActive(true)
	adapter := newActiveSSHQuotaCollectorAdapter(gdb, manager, "boot-stage-test")
	// The legacy projection and quota adapter must observe the same bytes independently.
	legacy := manager.collect()
	if len(legacy) != 1 || legacy[0].Up != 1200 || legacy[0].Down != 3400 {
		t.Fatalf("legacy projection lost SSH bytes: %+v", legacy)
	}
	engine := sshQuotaTestEngine(gdb, adapter)

	if err := engine.IngestOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertSSHQuotaCounts(t, gdb, 1, 2, 2, 1)

	var rows []model.CollectorJournal
	if err := gdb.Order("sequence asc").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("journal rows=%d want 2", len(rows))
	}
	if rows[0].Direction != "up" || rows[0].Bytes != 1200 || rows[1].Direction != "down" || rows[1].Bytes != 3400 {
		t.Fatalf("unexpected source facts: %+v", rows)
	}
	for _, row := range rows {
		if row.ClientIdentity != "alice@example.test" || row.GroupID != 10017 || row.PayloadHash == "" || row.PayloadJSON == "" {
			t.Fatalf("incomplete SSH source event: %+v", row)
		}
	}
	var pendingCount int64
	if err := gdb.Model(&model.SSHCollectorPendingBatch{}).Count(&pendingCount).Error; err != nil {
		t.Fatal(err)
	}
	if pendingCount != 0 {
		t.Fatalf("acknowledged source spool rows=%d want 0", pendingCount)
	}

	if err := engine.IngestOnce(context.Background()); !errors.Is(err, ErrSSHCollectorNoTraffic) {
		t.Fatalf("empty poll error=%v want ErrSSHCollectorNoTraffic", err)
	}
	assertSSHQuotaCounts(t, gdb, 1, 2, 2, 1)
}

func TestSSHQuotaCollectorReplaysCommittedBatchAfterAckFailureAndRestart(t *testing.T) {
	gdb := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh-replay.db"))
	firstManager := newSshManager()
	acct := firstManager.acctFor(23, "bob@example.test")
	acct.up.Add(900)
	acct.down.Add(700)
	first := newActiveSSHQuotaCollectorAdapter(gdb, firstManager, "boot-before-restart")
	first.ackFailure = errors.New("simulated ACK transport failure")
	if err := sshQuotaTestEngine(gdb, first).IngestOnce(context.Background()); !errors.Is(err, database.ErrCollectorAckPending) {
		t.Fatalf("first ingest error=%v want ACK pending", err)
	}
	assertSSHQuotaCounts(t, gdb, 1, 2, 2, 1)
	var pendingBeforeRestart int64
	if err := gdb.Model(&model.SSHCollectorPendingBatch{}).Count(&pendingBeforeRestart).Error; err != nil {
		t.Fatal(err)
	}
	if pendingBeforeRestart != 1 {
		t.Fatalf("pending source spool rows=%d want 1 after ACK failure", pendingBeforeRestart)
	}

	// Simulate a fresh process: its live counters are empty, but the old generation's
	// immutable source batch remains in SQLite and Descriptor must select that generation.
	restartedManager := newSshManager()
	restarted := newActiveSSHQuotaCollectorAdapter(gdb, restartedManager, "boot-after-restart")
	if err := sshQuotaTestEngine(gdb, restarted).IngestOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertSSHQuotaCounts(t, gdb, 1, 2, 2, 1)
	var pendingCount int64
	if err := gdb.Model(&model.SSHCollectorPendingBatch{}).Count(&pendingCount).Error; err != nil {
		t.Fatal(err)
	}
	if pendingCount != 0 {
		t.Fatalf("replayed source spool rows=%d want 0", pendingCount)
	}
}

func TestSSHQuotaCollectorCrashHelper(t *testing.T) {
	path := os.Getenv("SSH_QUOTA_CRASH_DB")
	if path == "" {
		return
	}
	gdb := openSSHQuotaTestDB(t, path)
	manager := newSshManager()
	acct := manager.acctFor(31, "crash@example.test")
	acct.up.Add(111)
	acct.down.Add(222)
	adapter := newActiveSSHQuotaCollectorAdapter(gdb, manager, "boot-crash-child")
	adapter.afterStage = func() { os.Exit(77) }
	_ = sshQuotaTestEngine(gdb, adapter).IngestOnce(context.Background())
	t.Fatal("crash injection did not terminate the child")
}

func TestSSHQuotaCollectorProcessCrashRecoveryFromDurableSourceSpool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ssh-crash.db")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSSHQuotaCollectorCrashHelper$")
	cmd.Env = append(os.Environ(), "SSH_QUOTA_CRASH_DB="+path)
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 77 {
		t.Fatalf("child did not exit at the durable source-staging boundary: %v", err)
	}

	// A new connection and a new SSH manager recover the staged source batch. The
	// engine commits Journal/Ledger/Checkpoint and only then ACKs the durable spool.
	reopened := openSSHQuotaTestDB(t, path)
	var staged model.SSHCollectorPendingBatch
	if err := reopened.First(&staged).Error; err != nil {
		t.Fatalf("durable source batch missing after crash: %v", err)
	}
	restarted := newActiveSSHQuotaCollectorAdapter(reopened, newSshManager(), "boot-crash-parent")
	if err := sshQuotaTestEngine(reopened, restarted).IngestOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// ACK is idempotent even if the original successful delete is retried.
	if err := restarted.Acknowledge(context.Background(), staged.AckToken); err != nil {
		t.Fatalf("duplicate ACK failed: %v", err)
	}
	assertSSHQuotaCounts(t, reopened, 1, 2, 2, 1)

	var batch model.CollectorBatch
	if err := reopened.First(&batch).Error; err != nil {
		t.Fatal(err)
	}
	var checkpoint model.CollectorCheckpoint
	if err := reopened.First(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.LastSequence != batch.LastSequence || checkpoint.SnapshotJSON == "" {
		t.Fatalf("recovered checkpoint does not match batch: batch=%+v checkpoint=%+v", batch, checkpoint)
	}
	var journals []model.CollectorJournal
	if err := reopened.Order("sequence asc").Find(&journals).Error; err != nil {
		t.Fatal(err)
	}
	for _, event := range journals {
		if event.BatchID != batch.Id || event.State != model.CollectorEventApplied {
			t.Fatalf("recovered event not linked/applied: %+v", event)
		}
		var ledger model.QuotaLedgerEntry
		if err := reopened.Where("source_event_id = ?", event.Id).First(&ledger).Error; err != nil {
			t.Fatal(err)
		}
		if ledger.DeltaBytes != -event.Bytes {
			t.Fatalf("ledger delta mismatch: event=%+v ledger=%+v", event, ledger)
		}
	}
	var pendingCount int64
	if err := reopened.Model(&model.SSHCollectorPendingBatch{}).Count(&pendingCount).Error; err != nil {
		t.Fatal(err)
	}
	if pendingCount != 0 {
		t.Fatalf("crash-recovered source spool rows=%d want 0", pendingCount)
	}
	var integrity string
	if err := reopened.Raw("PRAGMA integrity_check").Scan(&integrity).Error; err != nil {
		t.Fatal(err)
	}
	if integrity != "ok" {
		t.Fatalf("integrity_check=%q", integrity)
	}
}

func TestSSHQuotaCollectorConcurrentCounterReaders(t *testing.T) {
	manager := newSshManager()
	manager.quotaTracking.Store(true)
	acct := manager.acctFor(41, "race@example.test")
	const workers, iterations = 8, 1000
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				acct.up.Add(1)
				acct.down.Add(2)
			}
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			manager.collect()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_ = manager.snapshotQuotaCounters()
		}
	}()
	wg.Wait()
	if got := acct.up.Load(); got != workers*iterations {
		t.Fatalf("upload total=%d", got)
	}
	if got := acct.down.Load(); got != workers*iterations*2 {
		t.Fatalf("download total=%d", got)
	}
}

func TestSSHQuotaCollectorBatchSequencesContinueAfterAcknowledgement(t *testing.T) {
	gdb := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh-sequence.db"))
	manager := newSshManager()
	acct := manager.acctFor(51, "sequence@example.test")
	adapter := newActiveSSHQuotaCollectorAdapter(gdb, manager, "boot-sequence")
	engine := sshQuotaTestEngine(gdb, adapter)
	acct.up.Add(10)
	if err := engine.IngestOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	acct.down.Add(20)
	if err := engine.IngestOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	var rows []model.CollectorJournal
	if err := gdb.Order("sequence asc").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Sequence != 1 || rows[1].Sequence != 2 {
		t.Fatalf("SSH sequence did not advance monotonically: %+v", rows)
	}
	var batches int64
	if err := gdb.Model(&model.CollectorBatch{}).Count(&batches).Error; err != nil {
		t.Fatal(err)
	}
	if batches != 2 {
		t.Fatalf("batches=%d want 2", batches)
	}
}

func TestSSHQuotaCollectorKeepsSameAccountSeparatedByInbound(t *testing.T) {
	gdb := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh-inbounds.db"))
	manager := newSshManager()
	first := manager.acctFor(61, "shared@example.test")
	second := manager.acctFor(62, "shared@example.test")
	first.up.Add(100)
	second.down.Add(200)
	adapter := newActiveSSHQuotaCollectorAdapter(gdb, manager, "boot-inbounds")
	if err := sshQuotaTestEngine(gdb, adapter).IngestOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	var rows []model.CollectorJournal
	if err := gdb.Order("sequence asc").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].GroupID != 10061 || rows[1].GroupID != 10062 ||
		rows[0].ClientIdentity != rows[1].ClientIdentity {
		t.Fatalf("same account was not split by source inbound: %+v", rows)
	}
}

// newActiveSSHQuotaCollectorAdapter models the explicit worker-start transition in
// tests that exercise an active collector. Production adapter construction is inert.
func newActiveSSHQuotaCollectorAdapter(db *gorm.DB, manager *sshManager, bootID string) *sshQuotaCollectorAdapter {
	manager.setQuotaTrackingActive(true)
	return newSSHQuotaCollectorAdapter(db, manager, bootID)
}

func TestSSHQuotaCollectorAdapterConstructionDoesNotRetainLegacyCounters(t *testing.T) {
	manager := newSshManager()
	acct := manager.acctFor(71, "inactive@example.test")
	acct.up.Add(512)

	// Merely creating an adapter must not pin counters while no worker is polling.
	_ = newSSHQuotaCollectorAdapter(nil, manager, "boot-inactive")
	if manager.quotaTracking.Load() {
		t.Fatal("adapter construction activated quota tracking without a worker")
	}
	first := manager.collect()
	if len(first) != 1 || first[0].Up != 512 {
		t.Fatalf("legacy projection changed while quota worker inactive: %+v", first)
	}
	manager.collect() // the normal next legacy tick prunes the inactive account
	manager.mu.Lock()
	remaining := len(manager.counters)
	manager.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("inactive quota adapter retained %d counters indefinitely", remaining)
	}
}

func TestSSHQuotaCollectorTrackingLifecyclePrunesAfterDurableSnapshot(t *testing.T) {
	gdb := openSSHQuotaTestDB(t, filepath.Join(t.TempDir(), "ssh-lifecycle.db"))
	manager := newSshManager()
	acct := manager.acctFor(72, "active@example.test")
	acct.up.Add(1024)

	// This is the explicit worker-start transition; it is not performed by the
	// adapter constructor and does not launch a worker or enable a financial policy.
	manager.setQuotaTrackingActive(true)
	adapter := newSSHQuotaCollectorAdapter(gdb, manager, "boot-lifecycle")
	manager.collect()
	manager.collect()
	manager.mu.Lock()
	retainedWhileUnstaged := len(manager.counters)
	manager.mu.Unlock()
	if retainedWhileUnstaged != 1 {
		t.Fatalf("active collector counter pruned before durable staging: %d", retainedWhileUnstaged)
	}

	if err := sshQuotaTestEngine(gdb, adapter).IngestOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	manager.collect()
	manager.mu.Lock()
	remaining := len(manager.counters)
	manager.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("durably captured inactive account counter was not pruned: %d", remaining)
	}
}

func TestSSHQuotaCollectorRealSSHUploadDownloadIntegration(t *testing.T) {
	// Isolate the package singleton because the real SSH listener path uses sshMgr.
	previousManager := sshMgr
	sshMgr = newSshManager()
	manager := sshMgr
	t.Cleanup(func() {
		manager.stopAll()
		sshMgr = previousManager
	})

	if err := database.InitDB(filepath.Join(t.TempDir(), "ssh-real-integration.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()

	type testAccount struct {
		inbound  *model.Inbound
		username string
		password string
		email    string
		payload  []byte
	}
	accounts := []testAccount{
		{username: "alice", password: "alice-secret", email: "alice@ssh-test", payload: []byte("upload-from-alice-through-real-ssh")},
		{username: "bob", password: "bob-secret", email: "bob@ssh-test", payload: []byte("upload-from-bob-through-real-ssh-and-a-different-inbound")},
	}
	for i := range accounts {
		account := &accounts[i]
		port := freePort(t)
		settings := fmt.Sprintf(`{"clients":[{"id":%q,"password":%q,"email":%q,"enable":true}]}`,
			account.username, account.password, account.email)
		account.inbound = &model.Inbound{
			UserId: 1, Enable: true, Port: port, Protocol: model.SSH,
			Settings: settings, Tag: fmt.Sprintf("ssh-quota-integration-%d", i+1),
		}
		if err := db.Create(account.inbound).Error; err != nil {
			t.Fatalf("create inbound %d: %v", i, err)
		}
		// The SSH server's normal egress path uses 12300+inboundID. This local
		// SOCKS5 endpoint replaces only Xray's external egress, not SSH itself.
		stopSocks := startMockSocksConnectOnPort(t, 12300+account.inbound.Id, account.email)
		t.Cleanup(stopSocks)
	}

	svc := &SshService{}
	if err := svc.ReconcileHostKeys(); err != nil {
		t.Fatalf("reconcile host keys: %v", err)
	}
	manager.setQuotaTrackingActive(true)
	if err := svc.RestartServices(); err != nil {
		t.Fatalf("start local SSH listeners: %v", err)
	}
	t.Cleanup(func() { _ = svc.StopServices() })

	echoPort := startTCPEcho(t)
	for _, account := range accounts {
		cfg := &ssh.ClientConfig{
			User:            account.username,
			Auth:            []ssh.AuthMethod{ssh.Password(account.password)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		}
		client, err := ssh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", account.inbound.Port), cfg)
		if err != nil {
			t.Fatalf("real SSH authentication for %s: %v", account.email, err)
		}
		channel, err := client.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", echoPort))
		if err != nil {
			client.Close()
			t.Fatalf("real direct-tcpip channel for %s: %v", account.email, err)
		}
		if _, err := channel.Write(account.payload); err != nil {
			channel.Close()
			client.Close()
			t.Fatalf("upload for %s: %v", account.email, err)
		}
		got := make([]byte, len(account.payload))
		readWithTimeout(t, channel, got, 5*time.Second)
		if string(got) != string(account.payload) {
			t.Fatalf("echo payload mismatch for %s: got %q want %q", account.email, got, account.payload)
		}
		channel.Close()
		client.Close()
	}

	// Wait until both real SSH copy directions have completed and their byte counters
	// are visible. The old CollectTraffic path is deliberately not used to sample them.
	deadline := time.Now().Add(5 * time.Second)
	for {
		snapshot := manager.snapshotQuotaCounters()
		complete := true
		for _, account := range accounts {
			value, ok := snapshot[sshAcctKey{inboundId: account.inbound.Id, email: account.email}]
			if !ok || value.Up != int64(len(account.payload)) || value.Down != int64(len(account.payload)) {
				complete = false
				break
			}
		}
		if complete {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SSH counters did not reach expected upload/download totals: %+v", snapshot)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Use only the Stage B engine and the test Mapper; no production financial Mapper,
	// Worker, or quota policy is activated by this integration test.
	adapter := newSSHQuotaCollectorAdapter(db, manager, "boot-real-ssh-integration")
	if err := sshQuotaTestEngine(db, adapter).IngestOnce(context.Background()); err != nil {
		t.Fatalf("ingest real SSH source counters: %v", err)
	}
	var events []model.CollectorJournal
	if err := db.Order("group_id asc, client_identity asc, direction asc").Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != len(accounts)*2 {
		t.Fatalf("raw Collector event count=%d want %d: %+v", len(events), len(accounts)*2, events)
	}
	// Collector journal identity is canonical Group ID, not the technical
	// Inbound ID. Resolve the expected mapping rather than assuming equal IDs.
	groupByInbound := make(map[int]int, len(accounts))
	for _, account := range accounts {
		var link model.GroupInbound
		if err := db.Where("inbound_id = ?", account.inbound.Id).First(&link).Error; err != nil {
			t.Fatalf("resolve group for inbound %d: %v", account.inbound.Id, err)
		}
		groupByInbound[account.inbound.Id] = link.GroupID
	}
	seen := make(map[string]bool)
	for _, event := range events {
		matched := false
		for _, account := range accounts {
			groupID := groupByInbound[account.inbound.Id]
			if event.GroupID != groupID || event.ClientIdentity != account.email {
				continue
			}
			want := int64(len(account.payload))
			if event.Direction != "up" && event.Direction != "down" {
				t.Fatalf("unexpected direction: %+v", event)
			}
			if event.Bytes != want {
				t.Fatalf("raw collector bytes mismatch for %s inbound %d %s: got %d want %d",
					account.email, account.inbound.Id, event.Direction, event.Bytes, want)
			}
			seen[fmt.Sprintf("%d:%s:%s", groupID, event.ClientIdentity, event.Direction)] = true
			matched = true
			break
		}
		if !matched {
			t.Fatalf("collector event lost account/inbound identity: %+v", event)
		}
	}
	for _, account := range accounts {
		for _, direction := range []string{"up", "down"} {
			key := fmt.Sprintf("%d:%s:%s", groupByInbound[account.inbound.Id], account.email, direction)
			if !seen[key] {
				t.Fatalf("missing raw source event %s", key)
			}
		}
	}
}
