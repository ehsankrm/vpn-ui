//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/service/rbridge"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"github.com/op/go-logging"
	"gorm.io/gorm"
)

func TestWgAndAwgStageDFullLifecycleAndNoDoubleCounting(t *testing.T) {
	for _, tc := range []struct {
		proto string
		iface string
	}{
		{proto: "wg-c", iface: "wgc1"},
		{proto: "awg", iface: "awg2"},
	} {
		t.Run(tc.proto, func(t *testing.T) {
			logger.InitLogger(logging.DEBUG)
			if err := database.InitDB(filepath.Join(t.TempDir(), tc.proto+"_staged.db")); err != nil {
				t.Fatalf("InitDB: %v", err)
			}
			db := database.GetDB()
			genKey := "gen-" + tc.proto + "-1"
			initIkev2StageDTestGeneration(t, db, genKey)

			ib := &model.Inbound{
				Enable: true, Port: 51820, Protocol: model.Protocol(tc.proto),
				Settings: `{}`, Tag: "inbound-" + tc.proto,
			}
			if err := db.Create(ib).Error; err != nil {
				t.Fatal(err)
			}
			seedIkev2StageDAccount(t, db, ib.Id, "alice@example.test")
			seedIkev2StageDAccount(t, db, ib.Id, "bob@example.test")

			lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")
			ruleMgr := &ikev2StageDFakeRuleManager{}
			reader := &ikev2StageDFakeSnapshotReader{
				db: db, genKey: genKey, bootID: "boot-test-ikev2", rulesetID: "ruleset-test-ikev2",
				trafficByID: map[string][2]uint64{},
			}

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
				stageDCoordinatorFn: func(_ context.Context, curDB *gorm.DB) (*NftQuotaSessionCoordinator, string, error) {
					c, err := NewNftQuotaSessionCoordinator(curDB, genKey, lockPath, ruleMgr)
					if err != nil {
						return nil, "", err
					}
					c.snapshotReader = reader
					return c, genKey, nil
				},
				stageDCollectorFn: func(ctx context.Context, curDB *gorm.DB, gk string) error {
					return runLocalNftQuotaCollectorOnce(ctx, curDB, gk, localNftQuotaCollectorOptions{
						reader: reader, ruleManager: ruleMgr, lockPath: lockPath,
					})
				},
			}

			alicePK := tc.iface + "|alicePubKeyBase64=="
			bobPK := tc.iface + "|bobPubKeyBase64=="
			aliceIP1 := "10.8.1.2/32"
			bobIP := "10.8.1.3/32"

			// 1. Two peers with distinct identities & PublicKeys connect.
			s.ReconcileLocalSessions(tc.proto, map[string]rbridge.Reconciled{
				aliceIP1: {Email: "alice@example.test", InboundID: ib.Id, DeviceKey: alicePK},
				bobIP:    {Email: "bob@example.test", InboundID: ib.Id, DeviceKey: bobPK},
			})

			if legacy := s.GetSessions(tc.proto); len(legacy) != 0 {
				t.Fatalf("expected zero legacy sessions for Stage D %s peers, got %v", tc.proto, legacy)
			}

			var owners []model.RadiusAllocationOwner
			if err := db.Where("protocol = ?", tc.proto).Order("ip ASC").Find(&owners).Error; err != nil {
				t.Fatal(err)
			}
			if len(owners) != 2 {
				t.Fatalf("expected 2 owners, got %d", len(owners))
			}

			// Verify NftQuotaSessionAlias binds each peer's PublicKey DeviceKey.
			var aliceAlias model.NftQuotaSessionAlias
			if err := db.Where("protocol = ? AND daemon_session_id = ? AND state = ?", tc.proto, alicePK, "active").First(&aliceAlias).Error; err != nil {
				t.Fatalf("expected active alias for %s: %v", alicePK, err)
			}

			// 2. Real cumulative traffic collection for both peers.
			reader.mu.Lock()
			reader.trafficByID["alice@example.test"] = [2]uint64{3000, 7000}
			reader.trafficByID["bob@example.test"] = [2]uint64{1000, 2000}
			reader.mu.Unlock()
			if err := s.stageDCollectorFn(context.Background(), db, genKey); err != nil {
				t.Fatalf("stage D collect 1: %v", err)
			}

			// 3. Alice changes IP (10.8.1.2/32 -> 10.8.1.4/32) with additional traffic before move;
			// Bob stays on 10.8.1.3/32.
			reader.mu.Lock()
			reader.trafficByID["alice@example.test"] = [2]uint64{3500, 7500}
			reader.mu.Unlock()
			aliceIP2 := "10.8.1.4/32"
			s.ReconcileLocalSessions(tc.proto, map[string]rbridge.Reconciled{
				aliceIP2: {Email: "alice@example.test", InboundID: ib.Id, DeviceKey: alicePK},
				bobIP:    {Email: "bob@example.test", InboundID: ib.Id, DeviceKey: bobPK},
			})

			if fenced, _, err := database.IsIPDurablyFenced(db, aliceIP1); err != nil || fenced {
				t.Fatalf("expected old IP %s unfenced after move, fenced=%v err=%v", aliceIP1, fenced, err)
			}
			var aliceNewOwner model.RadiusAllocationOwner
			if err := db.Where("ip = ? AND protocol = ?", aliceIP2, tc.proto).First(&aliceNewOwner).Error; err != nil {
				t.Fatalf("expected new owner on %s: %v", aliceIP2, err)
			}

			// 4. Same IP (10.8.1.3/32) reassigned to a different Peer PublicKey (Bob rotated key).
			bobPK2 := tc.iface + "|bobRotatedPubKeyBase64=="
			s.ReconcileLocalSessions(tc.proto, map[string]rbridge.Reconciled{
				aliceIP2: {Email: "alice@example.test", InboundID: ib.Id, DeviceKey: alicePK},
				bobIP:    {Email: "bob@example.test", InboundID: ib.Id, DeviceKey: bobPK2},
			})
			var bobRotatedAlias model.NftQuotaSessionAlias
			if err := db.Where("protocol = ? AND daemon_session_id = ? AND state = ?", tc.proto, bobPK2, "active").First(&bobRotatedAlias).Error; err != nil {
				t.Fatalf("expected active alias for rotated pubkey %s: %v", bobPK2, err)
			}

			// 5. Remove both peers -> final fold & complete release.
			s.ReconcileLocalSessions(tc.proto, map[string]rbridge.Reconciled{})

			var remOwnersList []model.RadiusAllocationOwner
			db.Where("protocol = ?", tc.proto).Find(&remOwnersList)
			if len(remOwnersList) != 0 {
				t.Fatalf("expected 0 remaining owners after peer removal, got %d: %+v", len(remOwnersList), remOwnersList)
			}

			// Verify exact Stage D QuotaAllocation debit for Alice (3500+7500 = 11000) and zero legacy ClientTraffic.
			var aliceAcct model.Account
			if err := db.Where("email = ?", "alice@example.test").First(&aliceAcct).Error; err != nil {
				t.Fatal(err)
			}
			var aliceAlloc model.QuotaAllocation
			if err := db.Where("account_id = ? AND group_id = ?", aliceAcct.Id, ib.Id).First(&aliceAlloc).Error; err != nil {
				t.Fatal(err)
			}
			if aliceAlloc.ConsumedBytes != 11000 {
				t.Fatalf("expected Alice ConsumedBytes=11000, got %d", aliceAlloc.ConsumedBytes)
			}
			var ct xray.ClientTraffic
			if err := db.Where("email = ?", "alice@example.test").First(&ct).Error; err != nil {
				t.Fatal(err)
			}
			if ct.Up != 0 || ct.Down != 0 || ct.AllTime != 0 {
				t.Fatalf("expected legacy ClientTraffic=(0,0,0) (no dual counting), got (%d,%d,%d)", ct.Up, ct.Down, ct.AllTime)
			}
		})
	}
}

func TestWgAndAwgStageDMigrationCrashRetryCompensation(t *testing.T) {
	logger.InitLogger(logging.DEBUG)
	dbPath := filepath.Join(t.TempDir(), "wg_migration_crash.db")
	if err := database.InitDB(dbPath); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	genKey := "gen-wg-mig-1"
	initIkev2StageDTestGeneration(t, db, genKey)

	ib := &model.Inbound{
		Enable: true, Port: 51820, Protocol: model.WGC,
		Settings: `{}`, Tag: "inbound-wgc-mig",
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	seedIkev2StageDAccount(t, db, ib.Id, "mig@example.test")
	seedIkev2StageDAccount(t, db, ib.Id, "new@example.test")

	lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")
	ruleMgr := &ikev2StageDFakeRuleManager{}
	reader := &ikev2StageDFakeSnapshotReader{
		db: db, genKey: genKey, bootID: "boot-test-ikev2", rulesetID: "ruleset-test-ikev2",
		trafficByID: map[string][2]uint64{},
	}
	collectFail := false

	s := &RadiusService{
		foldDB: db,
		sessions: map[string]*radiusSession{
			localSessionKey("wg-c", "10.8.2.2/32"): {
				email:     "mig@example.test",
				ip:        "10.8.2.2/32",
				protocol:  "wg-c",
				inboundId: ib.Id,
				started:   time.Now().Add(-5 * time.Minute),
			},
		},
		pending:                map[string]time.Time{},
		stationIP:              map[string]string{},
		stationSeen:            map[string]time.Time{},
		allocationReservations: map[string]allocationReservation{},
		ipEpoch:                map[string]uint64{},
		ipRetiring:             map[string]uint64{},
		ipPendingRetire:        map[string]*pendingIPRetirement{},
		readCounterDir:         func(string, string, string) (int64, error) { return 0, nil },
		removeClientAccounting: func(string, string) error { return nil },
		stageDCoordinatorFn: func(_ context.Context, curDB *gorm.DB) (*NftQuotaSessionCoordinator, string, error) {
			c, err := NewNftQuotaSessionCoordinator(curDB, genKey, lockPath, ruleMgr)
			if err != nil {
				return nil, "", err
			}
			c.snapshotReader = reader
			return c, genKey, nil
		},
		stageDCollectorFn: func(ctx context.Context, curDB *gorm.DB, gk string) error {
			if collectFail {
				return errors.New("injected collector failure")
			}
			return runLocalNftQuotaCollectorOnce(ctx, curDB, gk, localNftQuotaCollectorOptions{
				reader: reader, ruleManager: ruleMgr, lockPath: lockPath,
			})
		},
	}

	// 1. Legacy -> Stage D migration: drains legacy session and attaches peer to Stage D.
	// Also verifies peer without valid PublicKey DeviceKey is skipped (fail-closed).
	s.ReconcileLocalSessions("wg-c", map[string]rbridge.Reconciled{
		"10.8.2.2/32": {Email: "mig@example.test", InboundID: ib.Id, DeviceKey: "wgc1|migPubKey=="},
		"10.8.2.9/32": {Email: "new@example.test", InboundID: ib.Id, DeviceKey: ""}, // missing pubkey -> fail closed
	})
	if _, legacyExists := s.sessions[localSessionKey("wg-c", "10.8.2.2/32")]; legacyExists {
		t.Fatal("expected legacy session drained on Stage D migration")
	}
	if fenced, _, err := database.IsIPDurablyFenced(db, "10.8.2.9/32"); err != nil || fenced {
		t.Fatalf("peer without DeviceKey must not be attached, fenced=%v err=%v", fenced, err)
	}

	// 2. Retry + IP Fence: collector fails while retiring mig@example.test -> IP stays fenced,
	// so new@example.test cannot take 10.8.2.2/32 until retry succeeds.
	collectFail = true
	s.ReconcileLocalSessions("wg-c", map[string]rbridge.Reconciled{
		"10.8.2.2/32": {Email: "new@example.test", InboundID: ib.Id, DeviceKey: "wgc1|newPubKey=="},
	})
	var ownerStillOld model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", "10.8.2.2/32", "wg-c").First(&ownerStillOld).Error; err != nil {
		t.Fatal(err)
	}
	if ownerStillOld.ClientIdentity != "mig@example.test" {
		t.Fatalf("expected IP fenced under mig@example.test on retire failure, got %q", ownerStillOld.ClientIdentity)
	}

	// Retry succeeds once collector recovers:
	collectFail = false
	s.ReconcileLocalSessions("wg-c", map[string]rbridge.Reconciled{
		"10.8.2.2/32": {Email: "new@example.test", InboundID: ib.Id, DeviceKey: "wgc1|newPubKey=="},
	})
	var ownerNew model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", "10.8.2.2/32", "wg-c").First(&ownerNew).Error; err != nil {
		t.Fatal(err)
	}
	if ownerNew.ClientIdentity != "new@example.test" {
		t.Fatalf("expected new@example.test after retry, got %q", ownerNew.ClientIdentity)
	}

	// 3. Compensation on attach/reconcile error: no owner leaked, tx aborted.
	ruleMgr.failReconcile = true
	s.ReconcileLocalSessions("wg-c", map[string]rbridge.Reconciled{
		"10.8.2.2/32": {Email: "new@example.test", InboundID: ib.Id, DeviceKey: "wgc1|newPubKey=="},
		"10.8.2.5/32": {Email: "mig@example.test", InboundID: ib.Id, DeviceKey: "wgc1|migPubKey2=="},
	})
	if fenced, _, err := database.IsIPDurablyFenced(db, "10.8.2.5/32"); err != nil || fenced {
		t.Fatalf("expected 10.8.2.5/32 unfenced after compensation, fenced=%v err=%v", fenced, err)
	}
	var compTx model.RadiusAllocationTransaction
	if err := db.Where("ip = ?", "10.8.2.5/32").Order("id DESC").First(&compTx).Error; err != nil {
		t.Fatal(err)
	}
	if compTx.State != "aborted" {
		t.Fatalf("expected aborted tx after compensation, got %q", compTx.State)
	}
	ruleMgr.failReconcile = false

	// 4. Crash + Restart: simulate crash after Attach + kernel_rules_replace before Commit.
	coord, err := NewNftQuotaSessionCoordinator(db, genKey, lockPath, ruleMgr)
	if err != nil {
		t.Fatal(err)
	}
	coord.snapshotReader = reader
	now := time.Now()
	crashTok := "wg-crash-tok-1"
	crashSess := "wg-crash-sess-1"
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: crashTok,
		NewSessionKey:    crashSess,
		Protocol:         "awg",
		GroupID:          ib.Id,
		NASIdentity:      fmt.Sprintf("awg-%d", ib.Id),
		ClientIdentity:   "mig@example.test",
		MatchIP:          "10.8.2.8/32",
		Now:              now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Attach(context.Background(), "awg", "10.8.2.8/32", "mig@example.test", ib.Id, crashSess); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkRadiusAllocationStep(db, crashTok, "kernel_rules_replace", now); err != nil {
		t.Fatal(err)
	}

	if err := database.InitDB(dbPath); err != nil {
		t.Fatalf("reopen InitDB: %v", err)
	}
	db2 := database.GetDB()
	s2 := &RadiusService{foldDB: db2}
	if err := s2.RecoverOnStartup(context.Background()); err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}
	var recoveredTx model.RadiusAllocationTransaction
	if err := db2.Where("reservation_token = ?", crashTok).First(&recoveredTx).Error; err != nil {
		t.Fatal(err)
	}
	if recoveredTx.State != "committed" {
		t.Fatalf("expected committed tx after RecoverOnStartup, got %q", recoveredTx.State)
	}
}
