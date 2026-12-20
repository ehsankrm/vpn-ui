package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openStage4BIntegrationDB(t *testing.T, busyTimeoutMs int) (*gorm.DB, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "stage4b_integration.db")
	dsn := dbPath
	if busyTimeoutMs >= 0 {
		dsn = dbPath + "?_busy_timeout=" + itoa(busyTimeoutMs)
	}
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open stage4b sqlite db: %v", err)
	}
	if err := db.AutoMigrate(
		&model.Inbound{},
		&xray.ClientTraffic{},
		&model.Account{},
		&model.AccountInbound{},
		&model.NftQuotaAuthSession{},
		&model.RadiusAllocationTransaction{},
		&model.RadiusAllocationOwner{},
		&model.RadiusRetirementIntent{},
		&model.RadiusLegacyFoldLedger{},
		&model.RadiusLegacyIPRetirement{},
		&model.CollectorSource{},
		&model.CollectorGeneration{},
		&model.CollectorCheckpoint{},
	); err != nil {
		t.Fatalf("automigrate stage4b db: %v", err)
	}
	return db, dbPath
}

func reopenStage4BIntegrationDB(t *testing.T, dbPath string, busyTimeoutMs int) *gorm.DB {
	t.Helper()
	dsn := dbPath
	if busyTimeoutMs >= 0 {
		dsn = dbPath + "?_busy_timeout=" + itoa(busyTimeoutMs)
	}
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("reopen stage4b sqlite db: %v", err)
	}
	return db
}

// TestStage4BEndToEndCrashRestartRecoveryAndDurability exercises the complete
// Stage 4B-1A + 4B-1B lifecycle across simulated process crashes and restarts:
//   - Partial Up reset + Down failure persisted durably across restart (no lost bytes)
//   - Committed Fold + failed Remove/Kill across restart (no double counting)
//   - Durable IP fence blocking new allocations until RecoverOnStartup resolves
//   - SQLITE_BUSY recovery on retry
//   - Prepared Stage D RadiusAllocationTransaction commit/abort/ambiguous fail-closed
//   - Stage D vs Legacy dual-counting isolation via RadiusAllocationOwner
func TestStage4BEndToEndCrashRestartRecoveryAndDurability(t *testing.T) {
	t.Run("partial up reset + crash + restart recovers without loss or double count", func(t *testing.T) {
		db, dbPath := openStage4BIntegrationDB(t, 5000)
		seedLegacyFoldAccount(t, db, "crash1@example.test", 21)

		upCalls := 0
		downFail := true
		s1 := &RadiusService{
			foldDB: db,
			sessions: map[string]*radiusSession{
				ocSessionKey("10.20.1.2"): {
					ip:        "10.20.1.2",
					protocol:  "openconnect",
					inboundId: 21,
					email:     "crash1@example.test",
					started:   time.Unix(1700000100, 0),
				},
			},
			ocActiveFn: func(string) bool { return true },
			resetCounterDir: func(_ string, _ string, dir string) (int64, error) {
				if dir == "up" {
					upCalls++
					if upCalls == 1 {
						return 2048, nil
					}
					return 0, nil
				}
				if downFail {
					return 0, errors.New("nft down reset failed before crash")
				}
				return 4096, nil
			},
			removeClientAccounting: func(string, string) error { return nil },
			killClientFn:           func(string, int, string) error { return nil },
		}

		// Eviction fails on Down reset -> durably persisted in SQLite.
		ip, deny := s1.allocateBlockIP(21, 0, []string{"10.20.1.2"}, "openconnect", "accept", "s1", 1, "new@t")
		if !deny || ip != nil {
			t.Fatalf("expected fail-closed deny, got ip=%v deny=%v", ip, deny)
		}

		// Simulate process restart with fresh RadiusService and reopened SQLite DB.
		db2 := reopenStage4BIntegrationDB(t, dbPath, 5000)
		downFail = false
		s2 := &RadiusService{
			foldDB:     db2,
			ocActiveFn: func(string) bool { return true },
			resetCounterDir: func(_ string, _ string, dir string) (int64, error) {
				if dir == "up" {
					t.Fatalf("Up counter must NOT be re-reset after restart!")
				}
				return 4096, nil
			},
			removeClientAccounting: func(string, string) error { return nil },
			killClientFn:           func(string, int, string) error { return nil },
		}

		// Before RecoverOnStartup, durable fence in SQLite MUST still block 10.20.1.2!
		if ipPre, denyPre := s2.allocateBlockIP(21, 0, []string{"10.20.1.2"}, "openconnect", "accept", "s2", 2, "early@t"); !denyPre || ipPre != nil {
			t.Fatalf("expected durable SQLite fence to block 10.20.1.2 before recovery, got ip=%v deny=%v", ipPre, denyPre)
		}

		if err := s2.RecoverOnStartup(context.Background()); err != nil {
			t.Fatalf("RecoverOnStartup failed: %v", err)
		}

		var ct xray.ClientTraffic
		if err := db2.Where("email = ?", "crash1@example.test").First(&ct).Error; err != nil {
			t.Fatal(err)
		}
		if ct.Up != 2048 || ct.Down != 4096 || ct.AllTime != 6144 {
			t.Fatalf("expected (2048/4096/6144) after restart recovery, got up=%d down=%d allTime=%d", ct.Up, ct.Down, ct.AllTime)
		}
		var ai model.AccountInbound
		if err := db2.Where("inbound_id = ?", 21).First(&ai).Error; err != nil {
			t.Fatal(err)
		}
		if ai.Up != 2048 || ai.Down != 4096 || ai.AllTime != 6144 {
			t.Fatalf("expected membership (2048/4096/6144), got up=%d down=%d allTime=%d", ai.Up, ai.Down, ai.AllTime)
		}

		// After recovery completes, 10.20.1.2 is allocatable again.
		if ipPost, denyPost := s2.allocateBlockIP(21, 0, []string{"10.20.1.2"}, "openconnect", "accept", "s2", 2, "after@t"); denyPost || ipPost == nil || ipPost.String() != "10.20.1.2" {
			t.Fatalf("expected 10.20.1.2 allocatable after recovery, got ip=%v deny=%v", ipPost, denyPost)
		}
	})

	t.Run("crash after Fold commit before RemoveClientAccounting + restart without double counting", func(t *testing.T) {
		db, dbPath := openStage4BIntegrationDB(t, 5000)
		seedLegacyFoldAccount(t, db, "crash2@example.test", 22)

		failRemove := true
		s1 := &RadiusService{
			foldDB: db,
			sessions: map[string]*radiusSession{
				ocSessionKey("10.20.2.2"): {
					ip:        "10.20.2.2",
					protocol:  "openconnect",
					inboundId: 22,
					email:     "crash2@example.test",
					started:   time.Unix(1700000200, 0),
				},
			},
			ocActiveFn:           func(string) bool { return true },
			readAndResetCounters: func(string, string) (int64, int64, error) { return 500, 700, nil },
			removeClientAccounting: func(string, string) error {
				if failRemove {
					return errors.New("nft remove failed")
				}
				return nil
			},
			killClientFn: func(string, int, string) error { return nil },
		}

		ip, deny := s1.allocateBlockIP(22, 0, []string{"10.20.2.2"}, "openconnect", "accept", "s1", 1, "new@t")
		if !deny || ip != nil {
			t.Fatalf("expected fail-closed deny on Remove failure, got ip=%v deny=%v", ip, deny)
		}

		// Simulate crash/restart; even if folded were somehow false in a row, ledger prevents double count.
		db2 := reopenStage4BIntegrationDB(t, dbPath, 5000)
		if err := db2.Model(&model.RadiusLegacyIPRetirement{}).Where("ip = ?", "10.20.2.2").Update("folded", false).Error; err != nil {
			t.Fatal(err)
		}
		failRemove = false
		s2 := &RadiusService{
			foldDB:                 db2,
			removeClientAccounting: func(string, string) error { return nil },
			killClientFn:           func(string, int, string) error { return nil },
		}
		if err := s2.RecoverOnStartup(context.Background()); err != nil {
			t.Fatalf("RecoverOnStartup failed: %v", err)
		}

		var ct xray.ClientTraffic
		if err := db2.Where("email = ?", "crash2@example.test").First(&ct).Error; err != nil {
			t.Fatal(err)
		}
		if ct.Up != 500 || ct.Down != 700 || ct.AllTime != 1200 {
			t.Fatalf("expected single count (500/700/1200) after restart, got up=%d down=%d allTime=%d", ct.Up, ct.Down, ct.AllTime)
		}
	})

	t.Run("SQLITE_BUSY during eviction + lock release + recovery", func(t *testing.T) {
		db, dbPath := openStage4BIntegrationDB(t, 0)
		seedLegacyFoldAccount(t, db, "busy4b@example.test", 23)

		locker, err := sql.Open("sqlite3", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer locker.Close()
		if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}

		s1 := &RadiusService{
			foldDB: db,
			sessions: map[string]*radiusSession{
				ocSessionKey("10.20.3.2"): {
					ip:        "10.20.3.2",
					protocol:  "openconnect",
					inboundId: 23,
					email:     "busy4b@example.test",
					started:   time.Unix(1700000300, 0),
				},
			},
			ocActiveFn:             func(string) bool { return true },
			readAndResetCounters:   func(string, string) (int64, int64, error) { return 90, 110, nil },
			removeClientAccounting: func(string, string) error { return nil },
			killClientFn:           func(string, int, string) error { return nil },
		}

		ip, deny := s1.allocateBlockIP(23, 0, []string{"10.20.3.2"}, "openconnect", "accept", "s1", 1, "new@t")
		if !deny || ip != nil {
			t.Fatalf("expected fail-closed deny on SQLITE_BUSY, got ip=%v deny=%v", ip, deny)
		}
		if _, exists := s1.sessions[ocSessionKey("10.20.3.2")]; !exists {
			t.Fatal("expected old session to remain in s1.sessions when SQLite intent persist fails")
		}
		if _, err := locker.Exec("COMMIT"); err != nil {
			t.Fatal(err)
		}

		// RecoverOnStartup sees no orphaned intent, and a subsequent allocateBlockIP after lock release evicts and folds cleanly.
		if err := s1.RecoverOnStartup(context.Background()); err != nil {
			t.Fatalf("RecoverOnStartup after lock release failed: %v", err)
		}
		ip2, deny2 := s1.allocateBlockIP(23, 0, []string{"10.20.3.2"}, "openconnect", "accept", "s2", 2, "new@t")
		if deny2 || ip2 == nil || ip2.String() != "10.20.3.2" {
			t.Fatalf("expected allocation to succeed after lock release, got ip=%v deny=%v", ip2, deny2)
		}
		var ct xray.ClientTraffic
		if err := db.Where("email = ?", "busy4b@example.test").First(&ct).Error; err != nil {
			t.Fatal(err)
		}
		if ct.Up != 90 || ct.Down != 110 || ct.AllTime != 200 {
			t.Fatalf("expected (90/110/200), got up=%d down=%d allTime=%d", ct.Up, ct.Down, ct.AllTime)
		}
	})

	t.Run("Stage D prepared transaction recovery and ambiguous fail-closed fence", func(t *testing.T) {
		db, _ := openStage4BIntegrationDB(t, 5000)
		now := time.Now()

		// 1. Safe-to-abort prepared tx (nothing applied yet) -> aborted on RecoverOnStartup.
		if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
			ReservationToken: "tok-abort-1",
			NewSessionKey:    "sess-abort-1",
			Protocol:         "openconnect",
			GroupID:          1,
			NASIdentity:      "openconnect-1",
			ClientIdentity:   "email:a@example.test",
			MatchIP:          "10.20.4.2",
			Now:              now,
		}); err != nil {
			t.Fatal(err)
		}

		// 2. Ambiguous partial prepared tx (KernelRulesState != completed, but PriorTunnelTerminationState == completed)
		// must remain 'prepared' (fail-closed) and block 10.20.4.3 from allocation!
		if err := db.Create(&model.RadiusAllocationTransaction{
			ReservationToken:            "tok-ambig-1",
			NewSessionKey:               "sess-ambig-1",
			IP:                          "10.20.4.3",
			Protocol:                    "openconnect",
			GroupID:                     1,
			NASIdentity:                 "openconnect-1",
			ClientIdentity:              "email:b@example.test",
			PriorSessionKey:             "prior-ambig-1",
			PriorOwnerVersion:           1,
			PriorTunnelTerminationState: "completed",
			KernelRulesState:            "pending",
			State:                       "prepared",
			CreatedAt:                   now.Unix(),
			UpdatedAt:                   now.Unix(),
		}).Error; err != nil {
			t.Fatal(err)
		}

		s := &RadiusService{foldDB: db}
		_ = s.RecoverOnStartup(context.Background())

		var abortedTx model.RadiusAllocationTransaction
		if err := db.Where("reservation_token = ?", "tok-abort-1").First(&abortedTx).Error; err != nil {
			t.Fatal(err)
		}
		if abortedTx.State != "aborted" {
			t.Fatalf("expected tok-abort-1 aborted, got %q", abortedTx.State)
		}

		var ambigTx model.RadiusAllocationTransaction
		if err := db.Where("reservation_token = ?", "tok-ambig-1").First(&ambigTx).Error; err != nil {
			t.Fatal(err)
		}
		if ambigTx.State != "prepared" {
			t.Fatalf("expected ambiguous tx to remain prepared (fail-closed), got %q", ambigTx.State)
		}
		if ip, deny := s.allocateBlockIP(1, 0, []string{"10.20.4.3"}, "openconnect", "accept", "s1", 1, "c@example.test"); !deny || ip != nil {
			t.Fatalf("expected ambiguous prepared tx to fence 10.20.4.3, got ip=%v deny=%v", ip, deny)
		}
	})

	t.Run("Stage D owned IP is skipped by legacy CleanStaleSessions (no dual counting)", func(t *testing.T) {
		db, _ := openStage4BIntegrationDB(t, 5000)
		seedLegacyFoldAccount(t, db, "staged@example.test", 24)
		if err := db.Create(&model.RadiusAllocationOwner{
			IP:             "10.20.5.2",
			SessionKey:     "stage-d-sess-1",
			Version:        1,
			Protocol:       "openconnect",
			GroupID:        24,
			NASIdentity:    "openconnect-24",
			ClientIdentity: "email:staged@example.test",
		}).Error; err != nil {
			t.Fatal(err)
		}

		legacyResetCalled := false
		s := &RadiusService{
			foldDB: db,
			sessions: map[string]*radiusSession{
				ocSessionKey("10.20.5.2"): {
					ip:        "10.20.5.2",
					protocol:  "openconnect",
					inboundId: 24,
					email:     "staged@example.test",
					started:   time.Now().Add(-10 * time.Minute),
				},
			},
			ocActiveFn: func(string) bool { return false },
			readAndResetCounters: func(string, string) (int64, int64, error) {
				legacyResetCalled = true
				return 100, 200, nil
			},
		}

		s.CleanStaleSessions()
		if legacyResetCalled {
			t.Fatal("legacy CleanStaleSessions must NOT reset/fold a Stage D-owned IP")
		}
	})
}

func TestReadCounterWithRunner(t *testing.T) {
	val, err := readCounterWithRunner("openconnect_up_10_20_6_2", func(args ...string) ([]byte, error) {
		if len(args) != 6 || args[0] != "-j" || args[1] != "list" || args[2] != "counter" {
			return nil, fmt.Errorf("unexpected args: %v", args)
		}
		return []byte(`{"nftables":[{"counter":{"family":"ip","name":"openconnect_up_10_20_6_2","table":"vpn","bytes":4242,"packets":12}}]}`), nil
	})
	if err != nil || val != 4242 {
		t.Fatalf("expected (4242, nil), got (%d, %v)", val, err)
	}

	if _, err := readCounterWithRunner("c1", func(...string) ([]byte, error) {
		return nil, fmt.Errorf("exit status 1")
	}); err == nil {
		t.Fatal("expected error when nft list fails")
	}

	if _, err := readCounterWithRunner("c1", func(...string) ([]byte, error) {
		return []byte(`{invalid-json`), nil
	}); err == nil {
		t.Fatal("expected error on invalid json")
	}

	if _, err := readCounterWithRunner("c1", func(...string) ([]byte, error) {
		return []byte(`{"nftables":[{"counter":{"name":"other","bytes":10}}]}`), nil
	}); err == nil {
		t.Fatal("expected error when target counter is missing")
	}
}

func TestStage4BCrashWindowCumulativeCounterWithCheckpoint(t *testing.T) {
	db, dbPath := openStage4BIntegrationDB(t, 5000)
	seedLegacyFoldAccount(t, db, "crash5@example.test", 25)

	var kernelUp int64 = 3000
	var kernelDown int64 = 7000
	kernelCounterPresent := true

	newService := func(curDB *gorm.DB, crashPoint string) *RadiusService {
		return &RadiusService{
			foldDB:                 curDB,
			sessions:               make(map[string]*radiusSession),
			pending:                make(map[string]time.Time),
			stationIP:              make(map[string]string),
			stationSeen:            make(map[string]time.Time),
			allocationReservations: make(map[string]allocationReservation),
			ipEpoch:                make(map[string]uint64),
			ipRetiring:             make(map[string]uint64),
			ipPendingRetire:        make(map[string]*pendingIPRetirement),
			ocActiveFn:             func(string) bool { return false },
			readCounterDir: func(_ string, _ string, dir string) (int64, error) {
				if !kernelCounterPresent {
					return 0, fmt.Errorf("counter removed")
				}
				// Non-destructive cumulative read: does NOT zero kernelUp/kernelDown.
				if dir == "up" {
					return kernelUp, nil
				}
				return kernelDown, nil
			},
			removeClientAccounting: func(string, string) error {
				kernelCounterPresent = false
				kernelUp = 0
				kernelDown = 0
				return nil
			},
			killClientFn: func(string, int, string) error { return nil },
			crashHook: func(point string) error {
				if crashPoint != "" && point == crashPoint {
					return fmt.Errorf("injected crash at %s", point)
				}
				return nil
			},
		}
	}

	ip := "10.20.6.2"
	protocol := "openconnect"
	inboundID := 25

	// 1. Crash BEFORE reading counter (via CleanStaleSessions).
	s1 := newService(db, "before_read")
	s1.sessions[ocSessionKey(ip)] = &radiusSession{
		ip:        ip,
		protocol:  protocol,
		inboundId: inboundID,
		email:     "crash5@example.test",
		started:   time.Now().Add(-10 * time.Minute),
	}
	s1.CleanStaleSessions()
	if !kernelCounterPresent || kernelUp != 3000 || kernelDown != 7000 {
		t.Fatal("kernel counter must remain intact after before_read crash")
	}

	// 2. Restart DB -> Recover with crash AFTER reading counter and BEFORE CollectorCheckpoint commit.
	db = reopenStage4BIntegrationDB(t, dbPath, 5000)
	s2 := newService(db, "after_read_before_checkpoint")
	if err := s2.RecoverOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fenced, _, err := database.IsIPDurablyFenced(db, ip); err != nil || !fenced {
		t.Fatalf("expected %s to remain durably fenced after after_read_before_checkpoint crash, fenced=%v err=%v", ip, fenced, err)
	}
	if !kernelCounterPresent || kernelUp != 3000 || kernelDown != 7000 {
		t.Fatal("kernel counter must remain intact after after_read_before_checkpoint crash")
	}

	// 3. Restart DB -> Recover with crash AFTER CollectorCheckpoint commit and BEFORE Fold.
	db = reopenStage4BIntegrationDB(t, dbPath, 5000)
	s3 := newService(db, "after_checkpoint_before_fold")
	if err := s3.RecoverOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fenced, _, err := database.IsIPDurablyFenced(db, ip); err != nil || !fenced {
		t.Fatalf("expected %s to remain durably fenced after after_checkpoint_before_fold crash, fenced=%v err=%v", ip, fenced, err)
	}
	var rowAfterCP model.RadiusLegacyIPRetirement
	if err := db.Where("ip = ? AND state = 'retiring'", ip).First(&rowAfterCP).Error; err != nil {
		t.Fatalf("expected retiring row after checkpoint commit: %v", err)
	}
	if !rowAfterCP.UpReadDone || !rowAfterCP.DownReadDone || rowAfterCP.PendingUp != 3000 || rowAfterCP.PendingDown != 7000 || rowAfterCP.Folded {
		t.Fatalf("unexpected retiring row state after checkpoint commit: %+v", rowAfterCP)
	}

	// 4. Restart DB -> Recover with crash AFTER Fold commit and BEFORE Complete/RemoveClientAccounting.
	db = reopenStage4BIntegrationDB(t, dbPath, 5000)
	s4 := newService(db, "after_fold_before_complete")
	if err := s4.RecoverOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fenced, _, err := database.IsIPDurablyFenced(db, ip); err != nil || !fenced {
		t.Fatalf("expected %s to remain durably fenced after after_fold_before_complete crash, fenced=%v err=%v", ip, fenced, err)
	}
	var ctAfterFold xray.ClientTraffic
	if err := db.Where("email = ?", "crash5@example.test").First(&ctAfterFold).Error; err != nil {
		t.Fatal(err)
	}
	if ctAfterFold.Up != 3000 || ctAfterFold.Down != 7000 || ctAfterFold.AllTime != 10000 {
		t.Fatalf("expected folded traffic (3000,7000,10000) after fold commit, got (%d,%d,%d)", ctAfterFold.Up, ctAfterFold.Down, ctAfterFold.AllTime)
	}

	// 5. Restart DB -> Full Recovery without crash (after_restart_recovery).
	db = reopenStage4BIntegrationDB(t, dbPath, 5000)
	s5 := newService(db, "")
	if err := s5.RecoverOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fenced, _, err := database.IsIPDurablyFenced(db, ip); err != nil || fenced {
		t.Fatalf("expected %s to be unfenced after full recovery, fenced=%v err=%v", ip, fenced, err)
	}
	if kernelCounterPresent {
		t.Fatal("expected kernel counter to be removed after full recovery")
	}

	// Verify exact total recorded traffic == real traffic (zero loss, zero double counting).
	var ctFinal xray.ClientTraffic
	if err := db.Where("email = ?", "crash5@example.test").First(&ctFinal).Error; err != nil {
		t.Fatal(err)
	}
	if ctFinal.Up != 3000 || ctFinal.Down != 7000 || ctFinal.AllTime != 10000 {
		t.Fatalf("expected exact (3000,7000,10000) after recovery, got (%d,%d,%d)", ctFinal.Up, ctFinal.Down, ctFinal.AllTime)
	}
	var acctFinal model.AccountInbound
	if err := db.Where("inbound_id = ?", inboundID).First(&acctFinal).Error; err != nil {
		t.Fatal(err)
	}
	if acctFinal.Up != 3000 || acctFinal.Down != 7000 {
		t.Fatalf("expected account_inbound (3000,7000), got (%d,%d)", acctFinal.Up, acctFinal.Down)
	}

	// Verify CollectorCheckpoint was reset to {0,0} so a new session on the same IP
	// counts its fresh traffic (500, 1500) cleanly without losing or duplicating.
	kernelCounterPresent = true
	kernelUp = 500
	kernelDown = 1500
	s5.sessions[ocSessionKey(ip)] = &radiusSession{
		ip:        ip,
		protocol:  protocol,
		inboundId: inboundID,
		email:     "crash5@example.test",
		started:   time.Now().Add(-5 * time.Minute),
	}
	s5.CleanStaleSessions()

	if err := db.Where("email = ?", "crash5@example.test").First(&ctFinal).Error; err != nil {
		t.Fatal(err)
	}
	if ctFinal.Up != 3500 || ctFinal.Down != 8500 || ctFinal.AllTime != 12000 {
		t.Fatalf("expected exact cumulative (3500,8500,12000) after second session, got (%d,%d,%d)", ctFinal.Up, ctFinal.Down, ctFinal.AllTime)
	}
}

type recoveryStageDFakeRuleManager struct {
	mu           sync.Mutex
	activeRules  map[string]NftQuotaRuleBinding
	failNextRem  bool
	removeNotify chan struct{}
	removeResume chan struct{}
}

func (m *recoveryStageDFakeRuleManager) AddQuotaClientAccounting(protocol, ipOrCIDR, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	b := NftQuotaRuleBinding{
		ClientIdentity:  clientIdentity,
		GroupID:         groupID,
		GenerationKey:   generationKey,
		Protocol:        protocol,
		MatchIP:         ipOrCIDR,
		UpCounterName:   up,
		DownCounterName: down,
	}
	keyIP := strings.TrimSuffix(ipOrCIDR, "/32")
	m.mu.Lock()
	if m.activeRules == nil {
		m.activeRules = make(map[string]NftQuotaRuleBinding)
	}
	m.activeRules[keyIP+"|"+clientIdentity] = b
	m.mu.Unlock()
	return b, nil
}

func (m *recoveryStageDFakeRuleManager) RemoveQuotaClientAccounting(b NftQuotaRuleBinding) error {
	if m.removeNotify != nil {
		select {
		case m.removeNotify <- struct{}{}:
		default:
		}
	}
	if m.removeResume != nil {
		<-m.removeResume
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failNextRem {
		m.failNextRem = false
		return errors.New("injected temporary nftables remove failure")
	}
	delete(m.activeRules, strings.TrimSuffix(b.MatchIP, "/32")+"|"+b.ClientIdentity)
	return nil
}

func (m *recoveryStageDFakeRuleManager) EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return NftQuotaRuleBinding{
		ClientIdentity:  clientIdentity,
		GroupID:         groupID,
		GenerationKey:   generationKey,
		Protocol:        protocol,
		UpCounterName:   up,
		DownCounterName: down,
	}, nil
}

func (m *recoveryStageDFakeRuleManager) hasRule(ip, client string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.activeRules[strings.TrimSuffix(ip, "/32")+"|"+client]
	return ok
}

func TestStage4BRecoverOnStartupOrphanRuleAndReconcileScenarios(t *testing.T) {
	db, dbPath := openStage4BIntegrationDB(t, 5000)
	if err := db.AutoMigrate(&model.NftQuotaBinding{}, &model.NftQuotaBindingSession{}, &model.NftQuotaSessionAlias{}, &model.NFTCollectorPendingBatch{}); err != nil {
		t.Fatal(err)
	}
	genKey := "gen-recover-orphan"
	seedOpenCoordinatorTestGeneration(t, db, genKey)
	lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")

	ruleMgr := &recoveryStageDFakeRuleManager{activeRules: make(map[string]NftQuotaRuleBinding)}
	reader := &ikev2StageDFakeSnapshotReader{
		db: db, genKey: genKey, bootID: "boot-test", rulesetID: "rules-test",
		trafficByID: map[string][2]uint64{},
	}

	newRecoveryService := func(curDB *gorm.DB) *RadiusService {
		return &RadiusService{
			foldDB:                 curDB,
			sessions:               map[string]*radiusSession{},
			pending:                map[string]time.Time{},
			stationIP:              map[string]string{},
			stationSeen:            map[string]time.Time{},
			allocationReservations: map[string]allocationReservation{},
			ipEpoch:                map[string]uint64{},
			ipRetiring:             map[string]uint64{},
			ipPendingRetire:        map[string]*pendingIPRetirement{},
			stageDCoordinatorFn: func(_ context.Context, d *gorm.DB) (*NftQuotaSessionCoordinator, string, error) {
				c, err := NewNftQuotaSessionCoordinator(d, genKey, lockPath, ruleMgr)
				if err != nil {
					return nil, "", err
				}
				c.snapshotReader = reader
				return c, genKey, nil
			},
			stageDCollectorFn: func(ctx context.Context, d *gorm.DB, gk string) error {
				return runLocalNftQuotaCollectorOnce(ctx, d, gk, localNftQuotaCollectorOptions{
					reader: reader, ruleManager: ruleMgr, lockPath: lockPath,
				})
			},
		}
	}

	ctx := context.Background()
	coord, err := NewNftQuotaSessionCoordinator(db, genKey, lockPath, ruleMgr)
	if err != nil {
		t.Fatal(err)
	}
	coord.snapshotReader = reader

	// Valid active owner on 10.70.0.10 (must NEVER be deleted by recovery of other IPs).
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: "tok-valid", NewSessionKey: "sess-valid", Protocol: "openvpn",
		GroupID: 1, NASIdentity: "openvpn-1", ClientIdentity: "valid@test", MatchIP: "10.70.0.10", Now: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Attach(ctx, "openvpn", "10.70.0.10", "valid@test", 1, "sess-valid"); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkRadiusAllocationStep(db, "tok-valid", "kernel_rules_replace", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.CommitRadiusAllocation(db, "tok-valid", time.Now()); err != nil {
		t.Fatal(err)
	}

	// Scenario 1: Crash after Attach and BEFORE MarkStep (10.70.0.11).
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: "tok-orphan", NewSessionKey: "sess-orphan", Protocol: "openvpn",
		GroupID: 1, NASIdentity: "openvpn-1", ClientIdentity: "orphan@test", MatchIP: "10.70.0.11", Now: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Attach(ctx, "openvpn", "10.70.0.11", "orphan@test", 1, "sess-orphan"); err != nil {
		t.Fatal(err)
	}
	if !ruleMgr.hasRule("10.70.0.11/32", "orphan@test") {
		t.Fatal("expected orphan rule installed before crash")
	}

	// Scenario 2: Crash after MarkStep and BEFORE Commit (10.70.0.12).
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: "tok-ready", NewSessionKey: "sess-ready", Protocol: "openvpn",
		GroupID: 1, NASIdentity: "openvpn-1", ClientIdentity: "ready@test", MatchIP: "10.70.0.12", Now: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Attach(ctx, "openvpn", "10.70.0.12", "ready@test", 1, "sess-ready"); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkRadiusAllocationStep(db, "tok-ready", "kernel_rules_replace", time.Now()); err != nil {
		t.Fatal(err)
	}

	// Scenario 6: Temporary nftables failure during Reconcile keeps IP fenced; retry succeeds.
	ruleMgr.failNextRem = true
	db = reopenStage4BIntegrationDB(t, dbPath, 5000)
	rsFail := newRecoveryService(db)
	if err := rsFail.RecoverOnStartup(ctx); err == nil {
		t.Fatal("expected RecoverOnStartup to surface nftables Reconcile failure")
	}
	if fenced, reason, err := database.IsIPDurablyFenced(db, "10.70.0.11"); err != nil || !fenced {
		t.Fatalf("expected 10.70.0.11 to stay fenced after failed Reconcile, got fenced=%v reason=%q err=%v", fenced, reason, err)
	}
	if !ruleMgr.hasRule("10.70.0.11/32", "orphan@test") {
		t.Fatal("rule should still be tracked until Reconcile succeeds")
	}

	// Scenario 5: Concurrent allocation check while Recovery is in-flight inside Reconcile.
	ruleMgr.removeNotify = make(chan struct{}, 1)
	ruleMgr.removeResume = make(chan struct{})
	recoverDone := make(chan error, 1)
	rsRec := newRecoveryService(db)
	go func() {
		recoverDone <- rsRec.RecoverOnStartup(ctx)
	}()
	<-ruleMgr.removeNotify

	// While Reconcile is removing the orphan rule, 10.70.0.11 must STILL be durably fenced.
	if fenced, _, err := database.IsIPDurablyFenced(db, "10.70.0.11"); err != nil || !fenced {
		close(ruleMgr.removeResume)
		t.Fatalf("expected 10.70.0.11 fenced during in-flight Reconcile, got fenced=%v err=%v", fenced, err)
	}
	close(ruleMgr.removeResume)
	if err := <-recoverDone; err != nil {
		t.Fatalf("retry RecoverOnStartup failed: %v", err)
	}
	ruleMgr.removeNotify = nil
	ruleMgr.removeResume = nil

	// After recovery:
	// - Orphan rule on 10.70.0.11 removed & fence cleared.
	// - Ready-to-commit 10.70.0.12 committed & rule preserved.
	// - Already-committed 10.70.0.10 rule & owner preserved.
	if ruleMgr.hasRule("10.70.0.11/32", "orphan@test") {
		t.Fatal("orphan rule on 10.70.0.11 was not removed after RecoverOnStartup")
	}
	if fenced, _, err := database.IsIPDurablyFenced(db, "10.70.0.11"); err != nil || fenced {
		t.Fatalf("expected 10.70.0.11 fence cleared after clean abort+reconcile, got fenced=%v err=%v", fenced, err)
	}
	if !ruleMgr.hasRule("10.70.0.12/32", "ready@test") {
		t.Fatal("ready_to_commit rule on 10.70.0.12 should be preserved")
	}
	if !ruleMgr.hasRule("10.70.0.10/32", "valid@test") {
		t.Fatal("committed owner rule on 10.70.0.10 should be preserved")
	}

	// Scenario 4: Repeated Restart & Recovery is idempotent.
	if err := newRecoveryService(db).RecoverOnStartup(ctx); err != nil {
		t.Fatalf("repeated RecoverOnStartup failed: %v", err)
	}
	if !ruleMgr.hasRule("10.70.0.10/32", "valid@test") || !ruleMgr.hasRule("10.70.0.12/32", "ready@test") {
		t.Fatal("repeated RecoverOnStartup altered valid active rules")
	}

	// New allocation on freed 10.70.0.11 succeeds cleanly after recovery.
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: "tok-new-11", NewSessionKey: "sess-new-11", Protocol: "openvpn",
		GroupID: 1, NASIdentity: "openvpn-1", ClientIdentity: "new11@test", MatchIP: "10.70.0.11", Now: time.Now(),
	}); err != nil {
		t.Fatalf("new allocation on recovered IP failed: %v", err)
	}
	coord2, err := NewNftQuotaSessionCoordinator(db, genKey, lockPath, ruleMgr)
	if err != nil {
		t.Fatal(err)
	}
	coord2.snapshotReader = reader
	if _, err := coord2.Attach(ctx, "openvpn", "10.70.0.11", "new11@test", 1, "sess-new-11"); err != nil {
		t.Fatal(err)
	}
	if !ruleMgr.hasRule("10.70.0.11/32", "new11@test") {
		t.Fatal("new owner rule on 10.70.0.11 not installed")
	}
}

func TestStage4BCompensationReleaseFailureKeepsFenceAndRecovers(t *testing.T) {
	db, dbPath := openStage4BIntegrationDB(t, 5000)
	if err := db.AutoMigrate(&model.NftQuotaBinding{}, &model.NftQuotaBindingSession{}, &model.NftQuotaSessionAlias{}, &model.NFTCollectorPendingBatch{}); err != nil {
		t.Fatal(err)
	}
	genKey := "gen-comp-fail"
	seedOpenCoordinatorTestGeneration(t, db, genKey)
	lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")

	ruleMgr := &recoveryStageDFakeRuleManager{activeRules: make(map[string]NftQuotaRuleBinding)}
	reader := &ikev2StageDFakeSnapshotReader{
		db: db, genKey: genKey, bootID: "boot-test", rulesetID: "rules-test",
		trafficByID: map[string][2]uint64{},
	}

	ctx := context.Background()
	coord, err := NewNftQuotaSessionCoordinator(db, genKey, lockPath, ruleMgr)
	if err != nil {
		t.Fatal(err)
	}
	coord.snapshotReader = reader

	// Prepare and Attach (rule IS installed in ruleMgr).
	token := "tok-comp-fail"
	sessKey := "sess-comp-fail"
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: token, NewSessionKey: sessKey, Protocol: "openvpn",
		GroupID: 1, NASIdentity: "openvpn-1", ClientIdentity: "comp@test", MatchIP: "10.71.0.5", Now: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Attach(ctx, "openvpn", "10.71.0.5", "comp@test", 1, sessKey); err != nil {
		t.Fatal(err)
	}
	if !ruleMgr.hasRule("10.71.0.5/32", "comp@test") {
		t.Fatal("expected rule installed before compensation")
	}

	// Simulate failure after Attach while RemoveQuotaClientAccounting ALSO fails.
	ruleMgr.failNextRem = true
	origErr := errors.New("simulated post-attach step failure")
	compErr := compensateStageDAllocation(db, coord, token, sessKey, true, false, origErr)
	if compErr == nil || !errors.Is(compErr, origErr) || !strings.Contains(compErr.Error(), "compensation release/reconcile failed") {
		t.Fatalf("expected joined original + compensation error, got %v", compErr)
	}

	// Transaction must remain 'prepared' and IP must remain durably fenced.
	fenced, reason, err := database.IsIPDurablyFenced(db, "10.71.0.5")
	if err != nil || !fenced {
		t.Fatalf("expected 10.71.0.5 fenced after compensation Reconcile failure, got fenced=%v reason=%q err=%v", fenced, reason, err)
	}
	if !ruleMgr.hasRule("10.71.0.5/32", "comp@test") {
		t.Fatal("rule must still be tracked while RemoveQuotaClientAccounting failed")
	}

	// Simulate restart & RecoverOnStartup now that nftables recovers.
	db = reopenStage4BIntegrationDB(t, dbPath, 5000)
	rs := &RadiusService{
		foldDB:                 db,
		sessions:               map[string]*radiusSession{},
		pending:                map[string]time.Time{},
		stationIP:              map[string]string{},
		stationSeen:            map[string]time.Time{},
		allocationReservations: map[string]allocationReservation{},
		ipEpoch:                map[string]uint64{},
		ipRetiring:             map[string]uint64{},
		ipPendingRetire:        map[string]*pendingIPRetirement{},
		stageDCoordinatorFn: func(_ context.Context, d *gorm.DB) (*NftQuotaSessionCoordinator, string, error) {
			c, err := NewNftQuotaSessionCoordinator(d, genKey, lockPath, ruleMgr)
			if err != nil {
				return nil, "", err
			}
			c.snapshotReader = reader
			return c, genKey, nil
		},
	}
	if err := rs.RecoverOnStartup(ctx); err != nil {
		t.Fatalf("RecoverOnStartup after compensation failure failed: %v", err)
	}
	if ruleMgr.hasRule("10.71.0.5/32", "comp@test") {
		t.Fatal("expected orphaned rule removed by RecoverOnStartup")
	}
	if fenced, _, err := database.IsIPDurablyFenced(db, "10.71.0.5"); err != nil || fenced {
		t.Fatalf("expected fence cleared after RecoverOnStartup, got fenced=%v err=%v", fenced, err)
	}
}

func TestStage4BIkev2CompensationAfterPriorTerminationAndFold(t *testing.T) {
	db, _ := openStage4BIntegrationDB(t, 5000)
	if err := db.AutoMigrate(&model.NftQuotaBinding{}, &model.NftQuotaBindingSession{}, &model.NftQuotaSessionAlias{}, &model.NFTCollectorPendingBatch{}, &model.Quota{}, &model.QuotaAllocation{}, &model.QuotaCreditLot{}); err != nil {
		t.Fatal(err)
	}
	genKey := "gen-ikev2-comp"
	seedOpenCoordinatorTestGeneration(t, db, genKey)
	seedIkev2StageDAccount(t, db, 10, "prior@ikev2")
	seedIkev2StageDAccount(t, db, 10, "next@ikev2")
	if err := db.Create(&model.Inbound{
		Id: 10, UserId: 1, Enable: true, Protocol: model.IKEV2, Tag: "ikev2-10",
		Settings: `{"authMode":"eap-mschapv2","clients":[{"id":"prior@ikev2","email":"prior@ikev2","enable":true},{"id":"next@ikev2","email":"next@ikev2","enable":true}]}`,
	}).Error; err != nil {
		t.Fatal(err)
	}

	lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")
	ruleMgr := &recoveryStageDFakeRuleManager{activeRules: make(map[string]NftQuotaRuleBinding)}
	reader := &ikev2StageDFakeSnapshotReader{
		db: db, genKey: genKey, bootID: "boot-test", rulesetID: "rules-test",
		trafficByID: map[string][2]uint64{},
	}

	ctx := context.Background()
	coord, err := NewNftQuotaSessionCoordinator(db, genKey, lockPath, ruleMgr)
	if err != nil {
		t.Fatal(err)
	}
	coord.snapshotReader = reader

	// Commit prior owner on 10.72.0.2.
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: "tok-prior", NewSessionKey: "sess-prior", Protocol: "ikev2",
		GroupID: 10, NASIdentity: "ikev2-10", ClientIdentity: "prior@ikev2", MatchIP: "10.72.0.2", Now: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Attach(ctx, "ikev2", "10.72.0.2", "prior@ikev2", 10, "sess-prior"); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkRadiusAllocationStep(db, "tok-prior", "kernel_rules_replace", time.Now()); err != nil {
		t.Fatal(err)
	}
	priorOwner, err := database.CommitRadiusAllocation(db, "tok-prior", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	// Prepare new allocation replacing prior owner, advance Termination & Fold, then fail Attach.
	txRow, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: "tok-next", NewSessionKey: "sess-next", Protocol: "ikev2",
		GroupID: 10, NASIdentity: "ikev2-10", ClientIdentity: "next@ikev2", MatchIP: "10.72.0.2",
		PriorSessionKey: priorOwner.NewSessionKey, PriorOwnerVersion: priorOwner.NewOwnerVersion, Now: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.MarkRadiusAllocationStep(db, txRow.ReservationToken, "tunnel_termination", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkRadiusAllocationStep(db, txRow.ReservationToken, "traffic_fold", time.Now()); err != nil {
		t.Fatal(err)
	}

	origErr := errors.New("ikev2 stage D attach failed after prior fold")
	compErr := compensateStageDAllocation(db, coord, txRow.ReservationToken, txRow.NewSessionKey, true, true, origErr)
	if !errors.Is(compErr, origErr) {
		t.Fatalf("expected original error preserved, got %v", compErr)
	}

	// Transaction MUST stay 'prepared' (NOT aborted) and IP MUST stay fenced!
	var gotTx model.RadiusAllocationTransaction
	if err := db.Where("reservation_token = ?", txRow.ReservationToken).First(&gotTx).Error; err != nil {
		t.Fatal(err)
	}
	if gotTx.State != "prepared" {
		t.Fatalf("expected tx state 'prepared' when prior retirement progressed, got %q", gotTx.State)
	}
	if fenced, _, err := database.IsIPDurablyFenced(db, "10.72.0.2"); err != nil || !fenced {
		t.Fatalf("expected 10.72.0.2 fenced, got fenced=%v err=%v", fenced, err)
	}
}

func TestStage4BLegacyDrainFailureKeepsFenceAndRetriesWithoutDoubleCounting(t *testing.T) {
	for _, tc := range []struct {
		protocol string
		ip       string
		sid      string
	}{
		{protocol: "openvpn", ip: "10.73.0.2", sid: "ovpn-leg-1"},
		{protocol: "wg-c", ip: "10.73.0.3", sid: "cp:wg-c:10.73.0.3"},
		{protocol: "l2tp", ip: "10.73.0.4", sid: "l2tp-leg-1"},
		{protocol: "pptp", ip: "10.73.0.5", sid: "pptp-leg-1"},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			db, _ := openStage4BIntegrationDB(t, 5000)
			if err := db.Create(&model.Inbound{Id: 30, UserId: 1, Enable: true, Protocol: model.Protocol(tc.protocol), Tag: tc.protocol + "-30"}).Error; err != nil {
				t.Fatal(err)
			}
			email := "legacy-" + tc.protocol + "@test"
			if err := db.Create(&xray.ClientTraffic{InboundId: 30, Enable: true, Email: email}).Error; err != nil {
				t.Fatal(err)
			}

			nftRemoved := false
			s := &RadiusService{
				foldDB:                 db,
				sessions:               map[string]*radiusSession{},
				pending:                map[string]time.Time{},
				stationIP:              map[string]string{},
				stationSeen:            map[string]time.Time{},
				allocationReservations: map[string]allocationReservation{},
				ipEpoch:                map[string]uint64{},
				ipRetiring:             map[string]uint64{},
				ipPendingRetire:        map[string]*pendingIPRetirement{},
				readCounterDir: func(proto, ip, dir string) (int64, error) {
					if dir == "up" {
						return 1200, nil
					}
					return 2400, nil
				},
				foldTrafficFn: func(em, proto string, inbID int, up, down int64) error {
					return errors.New("database is locked")
				},
				removeClientAccounting: func(string, string) error {
					nftRemoved = true
					return nil
				},
			}
			s.sessions[tc.sid] = &radiusSession{
				email:     email,
				ip:        tc.ip,
				protocol:  tc.protocol,
				inboundId: 30,
				started:   time.Now().Add(-time.Minute),
			}

			failed := s.drainLegacySessionsDurably(tc.protocol, "", "")
			if failed[tc.ip] == nil {
				t.Fatalf("expected legacy drain failure when SQLite fold fails")
			}
			if nftRemoved {
				t.Fatal("nft rule must NOT be removed when fold fails")
			}
			if fenced, _, err := database.IsIPDurablyFenced(db, tc.ip); err != nil || !fenced {
				t.Fatalf("expected %s durably fenced after failed legacy drain, got fenced=%v err=%v", tc.ip, fenced, err)
			}

			// Retry using real foldClientTrafficWithKeyErr now that SQLite succeeds -> exact single count & fence cleared.
			s.foldTrafficFn = nil
			if retried := s.RetryPendingIPRetirements(); retried != 1 {
				t.Fatalf("expected 1 completed retry, got %d", retried)
			}
			// Second retry must be a no-op (zero double counting).
			if retried2 := s.RetryPendingIPRetirements(); retried2 != 0 {
				t.Fatalf("expected 0 retries on second pass, got %d", retried2)
			}
			if !nftRemoved {
				t.Fatal("expected nft rule removed after successful retry")
			}
			if fenced, _, err := database.IsIPDurablyFenced(db, tc.ip); err != nil || fenced {
				t.Fatalf("expected fence cleared after retry, got fenced=%v err=%v", fenced, err)
			}
			var ct xray.ClientTraffic
			if err := db.Where("email = ?", email).First(&ct).Error; err != nil {
				t.Fatal(err)
			}
			if ct.Up != 1200 || ct.Down != 2400 || ct.AllTime != 3600 {
				t.Fatalf("expected exact (1200,2400,3600), got (%d,%d,%d)", ct.Up, ct.Down, ct.AllTime)
			}
		})
	}
}

func TestStage4BDurableIntentPersistFailureKeepsSessionAndSkipsDestructiveOps(t *testing.T) {
	injectIntentInsertFailure := func(t *testing.T, db *gorm.DB) {
		t.Helper()
		if err := db.Exec(`CREATE TRIGGER deny_legacy_retire_insert
BEFORE INSERT ON radius_legacy_ip_retirements
BEGIN
    SELECT RAISE(ABORT, 'inject_intent_persist_fail');
END;`).Error; err != nil {
			t.Fatalf("create trigger: %v", err)
		}
	}

	t.Run("drainLegacySessionsDurably fails closed on SQLite intent persist error", func(t *testing.T) {
		db, _ := openStage4BIntegrationDB(t, 5000)
		seedLegacyFoldAccount(t, db, "failintent-drain@example.test", 41)
		injectIntentInsertFailure(t, db)

		readCalled := false
		removeCalled := false
		foldCalled := false
		s := &RadiusService{
			foldDB: db,
			sessions: map[string]*radiusSession{
				"openvpn-fail-1": {
					email:     "failintent-drain@example.test",
					ip:        "10.22.0.10",
					protocol:  "openvpn",
					inboundId: 41,
					started:   time.Unix(1700001000, 0),
				},
			},
			readAndResetCounters: func(string, string) (int64, int64, error) {
				readCalled = true
				return 100, 200, nil
			},
			removeClientAccounting: func(string, string) error {
				removeCalled = true
				return nil
			},
			foldTrafficFn: func(string, string, int, int64, int64) error {
				foldCalled = true
				return nil
			},
		}

		errs := s.drainLegacySessionsDurably("openvpn", "", "")
		if errs["10.22.0.10"] == nil {
			t.Fatal("expected error from drainLegacySessionsDurably when SQLite intent persist fails")
		}
		if readCalled || removeCalled || foldCalled {
			t.Fatalf("expected zero destructive ops on intent persist failure, got read=%v remove=%v fold=%v", readCalled, removeCalled, foldCalled)
		}
		if _, ok := s.sessions["openvpn-fail-1"]; !ok {
			t.Fatal("expected session to remain in s.sessions when intent persist fails")
		}
		if len(s.ipRetiring) != 0 || len(s.ipPendingRetire) != 0 {
			t.Fatalf("expected no stale retiring/pending state, got retiring=%d pending=%d", len(s.ipRetiring), len(s.ipPendingRetire))
		}
	})

	t.Run("CleanStaleSessions fails closed on SQLite intent persist error", func(t *testing.T) {
		db, _ := openStage4BIntegrationDB(t, 5000)
		seedLegacyFoldAccount(t, db, "failintent-stale@example.test", 42)
		injectIntentInsertFailure(t, db)

		readCalled := false
		removeCalled := false
		s := &RadiusService{
			foldDB: db,
			sessions: map[string]*radiusSession{
				ocSessionKey("10.22.0.20"): {
					email:     "failintent-stale@example.test",
					ip:        "10.22.0.20",
					protocol:  "openconnect",
					inboundId: 42,
					started:   time.Unix(1700001000, 0),
				},
			},
			ocActiveFn: func(string) bool { return false },
			readAndResetCounters: func(string, string) (int64, int64, error) {
				readCalled = true
				return 100, 200, nil
			},
			removeClientAccounting: func(string, string) error {
				removeCalled = true
				return nil
			},
		}

		s.CleanStaleSessions()
		if readCalled || removeCalled {
			t.Fatalf("expected zero destructive ops on CleanStaleSessions intent persist failure, got read=%v remove=%v", readCalled, removeCalled)
		}
		if _, ok := s.sessions[ocSessionKey("10.22.0.20")]; !ok {
			t.Fatal("expected stale session to remain in s.sessions when intent persist fails")
		}
		if len(s.ipRetiring) != 0 || len(s.ipPendingRetire) != 0 {
			t.Fatalf("expected no stale retiring/pending state, got retiring=%d pending=%d", len(s.ipRetiring), len(s.ipPendingRetire))
		}
	})

	t.Run("allocateBlockIP eviction fails closed on SQLite intent persist error", func(t *testing.T) {
		db, _ := openStage4BIntegrationDB(t, 5000)
		seedLegacyFoldAccount(t, db, "failintent-evict@example.test", 43)
		injectIntentInsertFailure(t, db)

		readCalled := false
		removeCalled := false
		killCalled := false
		s := &RadiusService{
			foldDB: db,
			sessions: map[string]*radiusSession{
				ocSessionKey("10.22.0.30"): {
					email:     "failintent-evict@example.test",
					ip:        "10.22.0.30",
					protocol:  "openconnect",
					inboundId: 43,
					started:   time.Unix(1700001000, 0),
				},
			},
			ocActiveFn: func(string) bool { return true },
			readAndResetCounters: func(string, string) (int64, int64, error) {
				readCalled = true
				return 100, 200, nil
			},
			removeClientAccounting: func(string, string) error {
				removeCalled = true
				return nil
			},
			killClientFn: func(string, int, string) error {
				killCalled = true
				return nil
			},
		}

		ip, deny := s.allocateBlockIP(43, 0, []string{"10.22.0.30"}, "openconnect", "accept", "s-new", 1, "new@example.test")
		if !deny || ip != nil {
			t.Fatalf("expected fail-closed deny on SQLite intent persist failure, got ip=%v deny=%v", ip, deny)
		}
		if readCalled || removeCalled || killCalled {
			t.Fatalf("expected zero destructive ops on allocateBlockIP intent persist failure, got read=%v remove=%v kill=%v", readCalled, removeCalled, killCalled)
		}
		if _, ok := s.sessions[ocSessionKey("10.22.0.30")]; !ok {
			t.Fatal("expected evicted session to remain in s.sessions when intent persist fails")
		}
		if len(s.ipRetiring) != 0 || len(s.ipPendingRetire) != 0 {
			t.Fatalf("expected no stale retiring/pending state, got retiring=%d pending=%d", len(s.ipRetiring), len(s.ipPendingRetire))
		}
	})
}

func TestStage4BRealSIGKILLLegacyAndOpenConnectCrashPoints(t *testing.T) {
	if os.Getenv("STAGE4B_CRASH_CHILD") == "1" {
		dbPath := os.Getenv("STAGE4B_CRASH_DB")
		crashPoint := os.Getenv("STAGE4B_CRASH_POINT")
		mode := os.Getenv("STAGE4B_CRASH_MODE")
		proto := os.Getenv("STAGE4B_CRASH_PROTO")
		ip := os.Getenv("STAGE4B_CRASH_IP")
		sid := os.Getenv("STAGE4B_CRASH_SID")
		email := os.Getenv("STAGE4B_CRASH_EMAIL")

		db := reopenStage4BIntegrationDB(t, dbPath, 5000)
		s := &RadiusService{
			foldDB: db,
			sessions: map[string]*radiusSession{
				sid: {
					email:     email,
					ip:        ip,
					protocol:  proto,
					inboundId: 50,
					started:   time.Unix(1700002000, 0),
				},
			},
			ocActiveFn: func(string) bool {
				return mode == "openconnect_evict"
			},
			readCounterDir: func(_ string, _ string, dir string) (int64, error) {
				if dir == "up" {
					return 1200, nil
				}
				return 2400, nil
			},
			removeClientAccounting: func(string, string) error {
				return nil
			},
			killClientFn: func(string, int, string) error {
				return nil
			},
			crashHook: func(point string) error {
				if point == crashPoint {
					_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				}
				return nil
			},
		}

		switch mode {
		case "openconnect_evict":
			_, _ = s.allocateBlockIP(50, 0, []string{ip}, "openconnect", "accept", "new-sid", 1, "new@example.test")
		case "clean_stale":
			s.CleanStaleSessions()
		case "drain_legacy":
			_ = s.drainLegacySessionsDurably(proto, "", "")
		default:
			t.Fatalf("unknown mode %q", mode)
		}
		t.Fatalf("child reached end without SIGKILL at point %q", crashPoint)
		return
	}

	crashPoints := []string{
		"after_intent_before_read",
		"after_read_before_checkpoint",
		"after_checkpoint_before_fold",
		"after_fold_before_remove",
		"after_remove_before_persist",
		"after_remove_before_complete",
	}

	cases := []struct {
		name     string
		mode     string
		proto    string
		ip       string
		sid      string
		email    string
		ruleKind string
	}{
		{name: "openconnect_evict", mode: "openconnect_evict", proto: "openconnect", ip: "10.30.1.10", sid: ocSessionKey("10.30.1.10"), email: "sigkill-oc-evict@example.test"},
		{name: "openconnect_clean_stale", mode: "clean_stale", proto: "openconnect", ip: "10.30.1.11", sid: ocSessionKey("10.30.1.11"), email: "sigkill-oc-stale@example.test"},
		{name: "legacy_openvpn_drain", mode: "drain_legacy", proto: "openvpn", ip: "10.30.1.12", sid: "openvpn-sigkill-1", email: "sigkill-ovpn@example.test"},
		{name: "legacy_wg_drain", mode: "drain_legacy", proto: "wg-c", ip: "10.30.1.13", sid: "wg-sigkill-1", email: "sigkill-wg@example.test"},
		{name: "legacy_l2tp_drain", mode: "drain_legacy", proto: "l2tp", ip: "10.30.1.14", sid: "l2tp-sigkill-1", email: "sigkill-l2tp@example.test"},
		{name: "legacy_pptp_drain", mode: "drain_legacy", proto: "pptp", ip: "10.30.1.15", sid: "pptp-sigkill-1", email: "sigkill-pptp@example.test"},
	}

	for _, tc := range cases {
		for _, cp := range crashPoints {
			tc := tc
			cp := cp
			t.Run(tc.name+"/"+cp, func(t *testing.T) {
				db, dbPath := openStage4BIntegrationDB(t, 5000)
				seedLegacyFoldAccount(t, db, tc.email, 50)
				sqlDB, err := db.DB()
				if err != nil {
					t.Fatal(err)
				}
				_ = sqlDB.Close()

				cmd := exec.Command(os.Args[0], "-test.run=^TestStage4BRealSIGKILLLegacyAndOpenConnectCrashPoints$")
				cmd.Env = append(os.Environ(),
					"STAGE4B_CRASH_CHILD=1",
					"STAGE4B_CRASH_DB="+dbPath,
					"STAGE4B_CRASH_POINT="+cp,
					"STAGE4B_CRASH_MODE="+tc.mode,
					"STAGE4B_CRASH_PROTO="+tc.proto,
					"STAGE4B_CRASH_IP="+tc.ip,
					"STAGE4B_CRASH_SID="+tc.sid,
					"STAGE4B_CRASH_EMAIL="+tc.email,
				)
				out, err := cmd.CombinedOutput()
				if err == nil {
					t.Fatalf("expected child process to die via SIGKILL, exited cleanly: %s", string(out))
				}
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("expected ExitError from SIGKILL, got %v (%s)", err, string(out))
				}
				ws, ok := exitErr.Sys().(syscall.WaitStatus)
				if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
					t.Fatalf("expected SIGKILL signal, got err=%v waitStatus=%+v out=%s", err, ws, string(out))
				}

				db2 := reopenStage4BIntegrationDB(t, dbPath, 5000)
				var retBefore model.RadiusLegacyIPRetirement
				if err := db2.Where("ip = ?", tc.ip).First(&retBefore).Error; err != nil {
					t.Fatalf("expected durable RadiusLegacyIPRetirement row in SQLite after SIGKILL at %s: %v", cp, err)
				}
				if retBefore.FoldKey == "" || retBefore.Protocol != tc.proto || retBefore.Email != tc.email {
					t.Fatalf("unexpected durable retirement row: %+v", retBefore)
				}
				if fenced, _, err := database.IsIPDurablyFenced(db2, tc.ip); err != nil || !fenced {
					t.Fatalf("expected %s durably fenced after SIGKILL at %s, got fenced=%v err=%v", tc.ip, cp, fenced, err)
				}
				if cp == "after_remove_before_persist" {
					if !retBefore.Folded || retBefore.NftRemoved {
						t.Fatalf("expected Folded=true and NftRemoved=false before persist at %s, got %+v", cp, retBefore)
					}
				}

				nftRemoved := false
				readCalls := 0
				s2 := &RadiusService{
					foldDB: db2,
					readCounterDir: func(_ string, _ string, dir string) (int64, error) {
						readCalls++
						if dir == "up" {
							return 1200, nil
						}
						return 2400, nil
					},
					removeClientAccounting: func(string, string) error {
						nftRemoved = true
						return nil
					},
					killClientFn: func(string, int, string) error {
						return nil
					},
				}
				if err := s2.RecoverOnStartup(context.Background()); err != nil {
					t.Fatalf("RecoverOnStartup after SIGKILL at %s failed: %v", cp, err)
				}
				if cp == "after_remove_before_persist" && readCalls != 0 {
					t.Fatalf("expected 0 counter reads during recovery after %s (already folded), got %d", cp, readCalls)
				}
				if cp != "after_remove_before_complete" && !nftRemoved {
					t.Fatalf("expected nft rule removed during recovery after SIGKILL at %s", cp)
				}
				if fenced, _, err := database.IsIPDurablyFenced(db2, tc.ip); err != nil || fenced {
					t.Fatalf("expected fence cleared after recovery at %s, got fenced=%v err=%v", cp, fenced, err)
				}

				// Second retry pass must be a no-op (zero double counting).
				if retried := s2.RetryPendingIPRetirements(); retried != 0 {
					t.Fatalf("expected 0 retries on second pass after %s, got %d", cp, retried)
				}

				var retAfter model.RadiusLegacyIPRetirement
				if err := db2.Where("id = ?", retBefore.Id).First(&retAfter).Error; err != nil {
					t.Fatal(err)
				}
				if retAfter.FoldKey != retBefore.FoldKey || retAfter.State != "completed" {
					t.Fatalf("expected same FoldKey (%s) and completed state, got %+v", retBefore.FoldKey, retAfter)
				}

				var ct xray.ClientTraffic
				if err := db2.Where("email = ?", tc.email).First(&ct).Error; err != nil {
					t.Fatal(err)
				}
				if ct.Up != 1200 || ct.Down != 2400 || ct.AllTime != 3600 {
					t.Fatalf("expected exact single-counted (1200,2400,3600) after SIGKILL at %s, got (%d,%d,%d)", cp, ct.Up, ct.Down, ct.AllTime)
				}
			})
		}
	}
}
