package service

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openLegacyFoldTestDB(t *testing.T, busyTimeoutMs int) (*gorm.DB, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "legacy_fold_test.db")
	dsn := dbPath
	if busyTimeoutMs >= 0 {
		dsn = dbPath + "?_busy_timeout=" + itoa(busyTimeoutMs)
	}
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite test db: %v", err)
	}
	if err := db.AutoMigrate(
		&model.Inbound{},
		&xray.ClientTraffic{},
		&model.Account{},
		&model.AccountInbound{},
		&model.RadiusLegacyFoldLedger{},
		&model.RadiusLegacyIPRetirement{},
	); err != nil {
		t.Fatalf("automigrate legacy fold test db: %v", err)
	}
	return db, dbPath
}

func seedLegacyFoldAccount(t *testing.T, db *gorm.DB, email string, inboundID int) {
	t.Helper()
	if err := db.Create(&model.Inbound{
		Id:       inboundID,
		Protocol: model.Protocol("openconnect"),
		Tag:      "oc-" + itoa(inboundID),
		Settings: `{}`,
	}).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}
	if err := db.Create(&xray.ClientTraffic{
		InboundId: inboundID,
		Enable:    true,
		Email:     email,
	}).Error; err != nil {
		t.Fatalf("seed client traffic: %v", err)
	}
	acc := model.Account{Email: email, Enable: true}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if err := db.Create(&model.AccountInbound{
		AccountId: acc.Id,
		InboundId: inboundID,
	}).Error; err != nil {
		t.Fatalf("seed account_inbound: %v", err)
	}
}

func TestLegacyFoldIdempotentReplaySingleCount(t *testing.T) {
	db, _ := openLegacyFoldTestDB(t, 5000)
	seedLegacyFoldAccount(t, db, "alice@example.test", 11)

	const key = "legacy-retire:openconnect:10.10.0.2:1:alice@example.test:1000"
	if err := foldClientTrafficWithKeyErr(db, key, "alice@example.test", "openconnect", 11, 1000, 2000); err != nil {
		t.Fatalf("first fold failed: %v", err)
	}
	// Replay with exact same key & payload must be idempotent no-op.
	if err := foldClientTrafficWithKeyErr(db, key, "alice@example.test", "openconnect", 11, 1000, 2000); err != nil {
		t.Fatalf("idempotent replay failed: %v", err)
	}
	// Replay with same key but different payload must fail closed.
	if err := foldClientTrafficWithKeyErr(db, key, "alice@example.test", "openconnect", 11, 9999, 2000); err == nil {
		t.Fatal("expected payload conflict error for mismatched payload on same foldKey")
	}

	var ct xray.ClientTraffic
	if err := db.Where("email = ?", "alice@example.test").First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	if ct.Up != 1000 || ct.Down != 2000 || ct.AllTime != 3000 {
		t.Fatalf("client_traffics double-counted or wrong: up=%d down=%d allTime=%d", ct.Up, ct.Down, ct.AllTime)
	}
	var ai model.AccountInbound
	if err := db.Where("inbound_id = ?", 11).First(&ai).Error; err != nil {
		t.Fatal(err)
	}
	if ai.Up != 1000 || ai.Down != 2000 || ai.AllTime != 3000 {
		t.Fatalf("account_inbounds double-counted or wrong: up=%d down=%d allTime=%d", ai.Up, ai.Down, ai.AllTime)
	}
}

func TestLegacyFoldCommitSucceededBeforeInMemoryFoldedTrueRetry(t *testing.T) {
	db, _ := openLegacyFoldTestDB(t, 5000)
	seedLegacyFoldAccount(t, db, "bob@example.test", 12)

	sess := &radiusSession{
		email:     "bob@example.test",
		ip:        "10.10.20.2",
		protocol:  "openconnect",
		inboundId: 12,
		started:   time.Unix(1700000000, 0),
	}
	const epoch = uint64(1)
	foldKey := buildLegacyRetirementFoldKey("openconnect", "10.10.20.2", epoch, sess)

	// Simulate SQLite commit succeeding while process failed before setting folded=true in memory.
	if err := foldClientTrafficWithKeyErr(db, foldKey, sess.email, sess.protocol, sess.inboundId, 400, 600); err != nil {
		t.Fatalf("pre-commit fold failed: %v", err)
	}

	s := &RadiusService{
		foldDB:                 db,
		ipEpoch:                map[string]uint64{"10.10.20.2": epoch},
		ipRetiring:             map[string]uint64{"10.10.20.2": epoch},
		removeClientAccounting: func(string, string) error { return nil },
		killClientFn:           func(string, int, string) error { return nil },
	}
	s.ipPendingRetire = map[string]*pendingIPRetirement{
		"10.10.20.2": {
			ip:           "10.10.20.2",
			protocol:     "openconnect",
			inboundId:    12,
			epoch:        epoch,
			foldKey:      foldKey,
			sess:         sess,
			upReadDone:   true,
			downReadDone: true,
			pendingUp:    400,
			pendingDown:  600,
			folded:       false, // in-memory flag NOT yet set!
		},
	}

	if resolved := s.RetryPendingIPRetirements(); resolved != 1 {
		t.Fatalf("expected 1 resolved retry, got %d", resolved)
	}
	if s.ipRetiring["10.10.20.2"] != 0 || s.ipPendingRetire["10.10.20.2"] != nil {
		t.Fatal("expected fence cleared after idempotent retry")
	}

	var ct xray.ClientTraffic
	if err := db.Where("email = ?", "bob@example.test").First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	if ct.Up != 400 || ct.Down != 600 || ct.AllTime != 1000 {
		t.Fatalf("expected single count (400/600/1000), got up=%d down=%d allTime=%d", ct.Up, ct.Down, ct.AllTime)
	}
	var ai model.AccountInbound
	if err := db.Where("inbound_id = ?", 12).First(&ai).Error; err != nil {
		t.Fatal(err)
	}
	if ai.Up != 400 || ai.Down != 600 || ai.AllTime != 1000 {
		t.Fatalf("expected single membership count (400/600/1000), got up=%d down=%d allTime=%d", ai.Up, ai.Down, ai.AllTime)
	}
}

func TestLegacyFoldTransactionFailurePropagatesAndKeepsFence(t *testing.T) {
	db, _ := openLegacyFoldTestDB(t, 0)
	// Drop radius_legacy_fold_ledgers to force a permanent SQLite error inside transaction.
	if err := db.Exec("DROP TABLE radius_legacy_fold_ledgers").Error; err != nil {
		t.Fatal(err)
	}

	s := &RadiusService{
		foldDB: db,
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.21.2"): {
				ip:        "10.10.21.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "perm@example.test",
				started:   time.Now().Add(-30 * time.Minute),
			},
		},
		ocActiveFn:             func(string) bool { return true },
		readAndResetCounters:   func(string, string) (int64, int64, error) { return 100, 200, nil },
		removeClientAccounting: func(string, string) error { return nil },
		killClientFn:           func(string, int, string) error { return nil },
	}

	ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.21.2"}, "openconnect", "accept", "s1", 1, "new@t")
	if !deny || ip != nil {
		t.Fatalf("expected fail-closed deny on DB error, got ip=%v deny=%v", ip, deny)
	}
	p := s.ipPendingRetire["10.10.21.2"]
	if p == nil || p.folded || !p.permanentErr || s.ipRetiring["10.10.21.2"] == 0 {
		t.Fatalf("expected permanentErr=true, folded=false, ipRetiring!=0; got %+v", p)
	}
	// Permanent error must not spin in RetryPendingIPRetirements.
	if resolved := s.RetryPendingIPRetirements(); resolved != 0 {
		t.Fatalf("expected 0 resolved on permanent error, got %d", resolved)
	}
	if p.foldAttempts != 1 {
		t.Fatalf("expected foldAttempts=1 (no infinite retry on permanent error), got %d", p.foldAttempts)
	}
}

func TestLegacyFoldSQLiteBusyAndRetrySucceeds(t *testing.T) {
	db, dbPath := openLegacyFoldTestDB(t, 0)
	seedLegacyFoldAccount(t, db, "busy@example.test", 13)

	// Hold an exclusive write lock on a second SQLite connection to trigger SQLITE_BUSY.
	locker, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open locker sqlite conn: %v", err)
	}
	defer locker.Close()
	if _, err := locker.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("begin immediate on locker: %v", err)
	}

	s := &RadiusService{
		foldDB: db,
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.22.2"): {
				ip:        "10.10.22.2",
				protocol:  "openconnect",
				inboundId: 13,
				email:     "busy@example.test",
				started:   time.Now().Add(-30 * time.Minute),
			},
		},
		ocActiveFn:             func(string) bool { return true },
		readAndResetCounters:   func(string, string) (int64, int64, error) { return 700, 800, nil },
		removeClientAccounting: func(string, string) error { return nil },
		killClientFn:           func(string, int, string) error { return nil },
	}

	ip, deny := s.allocateBlockIP(13, 0, []string{"10.10.22.2"}, "openconnect", "accept", "s1", 1, "new@t")
	if !deny || ip != nil {
		t.Fatalf("expected fail-closed deny on SQLITE_BUSY, got ip=%v deny=%v", ip, deny)
	}
	if _, exists := s.sessions[ocSessionKey("10.10.22.2")]; !exists {
		t.Fatal("expected session to remain in s.sessions when SQLITE_BUSY blocks intent persist")
	}

	// Release SQLite write lock and retry allocation.
	if _, err := locker.Exec("COMMIT"); err != nil {
		t.Fatalf("commit locker: %v", err)
	}
	ip2, deny2 := s.allocateBlockIP(13, 0, []string{"10.10.22.2"}, "openconnect", "accept", "s2", 2, "new@t")
	if deny2 || ip2 == nil || ip2.String() != "10.10.22.2" {
		t.Fatalf("expected allocation to succeed after SQLITE_BUSY cleared, got ip=%v deny=%v", ip2, deny2)
	}

	var ct xray.ClientTraffic
	if err := db.Where("email = ?", "busy@example.test").First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	if ct.Up != 700 || ct.Down != 800 || ct.AllTime != 1500 {
		t.Fatalf("expected (700/800/1500) after BUSY retry, got up=%d down=%d allTime=%d", ct.Up, ct.Down, ct.AllTime)
	}
}

func TestLegacyFoldConcurrentSameKeySingleCredit(t *testing.T) {
	db, _ := openLegacyFoldTestDB(t, 5000)
	seedLegacyFoldAccount(t, db, "conc@example.test", 14)

	const key = "legacy-retire:openconnect:10.10.23.2:1:conc@example.test:2000"
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := foldClientTrafficWithKeyErr(db, key, "conc@example.test", "openconnect", 14, 150, 250); err != nil {
				t.Errorf("concurrent fold failed: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	var ct xray.ClientTraffic
	if err := db.Where("email = ?", "conc@example.test").First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	if ct.Up != 150 || ct.Down != 250 || ct.AllTime != 400 {
		t.Fatalf("expected single credit (150/250/400), got up=%d down=%d allTime=%d", ct.Up, ct.Down, ct.AllTime)
	}
	var count int64
	if err := db.Model(&model.RadiusLegacyFoldLedger{}).Where("fold_key = ?", key).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 ledger row, got %d", count)
	}
}

func TestLegacyFoldMigrationCompatibilityWithOldDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "old_db.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Migrate old tables WITHOUT RadiusLegacyFoldLedger.
	if err := db.AutoMigrate(&model.Inbound{}, &xray.ClientTraffic{}, &model.Account{}, &model.AccountInbound{}); err != nil {
		t.Fatal(err)
	}
	seedLegacyFoldAccount(t, db, "legacy@example.test", 15)
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "legacy@example.test").Updates(map[string]any{"up": 100, "down": 200, "all_time": 300}).Error; err != nil {
		t.Fatal(err)
	}

	// Now migrate RadiusLegacyFoldLedger on top of the old DB.
	if err := db.AutoMigrate(&model.RadiusLegacyFoldLedger{}); err != nil {
		t.Fatalf("migrate RadiusLegacyFoldLedger on old DB failed: %v", err)
	}
	if err := foldClientTrafficWithKeyErr(db, "legacy-mig-1", "legacy@example.test", "openconnect", 15, 50, 50); err != nil {
		t.Fatalf("fold after migration failed: %v", err)
	}
	var ct xray.ClientTraffic
	if err := db.Where("email = ?", "legacy@example.test").First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	if ct.Up != 150 || ct.Down != 250 || ct.AllTime != 400 {
		t.Fatalf("existing data corrupted or fold failed: up=%d down=%d allTime=%d", ct.Up, ct.Down, ct.AllTime)
	}
}

func TestLegacyFoldLedgerImmutability(t *testing.T) {
	db, _ := openLegacyFoldTestDB(t, 5000)
	row := model.RadiusLegacyFoldLedger{
		FoldKey:     "immut-key-1",
		Email:       "immut@example.test",
		Protocol:    "openconnect",
		InboundID:   1,
		UpBytes:     10,
		DownBytes:   20,
		PayloadHash: "hash",
		CreatedAt:   100,
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&row).Update("up_bytes", 999).Error; err == nil {
		t.Fatal("expected BeforeUpdate to block mutation on RadiusLegacyFoldLedger")
	}
	if err := db.Delete(&row).Error; err == nil {
		t.Fatal("expected BeforeDelete to block deletion on RadiusLegacyFoldLedger")
	}
}
