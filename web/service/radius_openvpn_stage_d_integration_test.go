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
	"github.com/mhsanaei/3x-ui/v2/xray"
	"github.com/op/go-logging"
	"gorm.io/gorm"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
)

func sendOpenvpnPAPAuth(s *RadiusService, secret, nasID, user, pass string) radius.Code {
	pkt := radius.New(radius.CodeAccessRequest, []byte(secret))
	rfc2865.UserName_SetString(pkt, user)
	rfc2865.UserPassword_SetString(pkt, pass)
	rfc2865.NASIdentifier_SetString(pkt, nasID)
	w := &capRW{}
	s.handleAuth(w, &radius.Request{Packet: pkt})
	if w.resp == nil {
		return radius.Code(0)
	}
	return w.resp.Code
}

func TestOpenvpnStageDFullLifecycleConcurrentAndNoDoubleCounting(t *testing.T) {
	logger.InitLogger(logging.DEBUG)
	if err := database.InitDB(filepath.Join(t.TempDir(), "openvpn_staged.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	genKey := "gen-openvpn-staged-1"
	initIkev2StageDTestGeneration(t, db, genKey)

	settings := `{"clients":[{"id":"alice@example.test","password":"pw1","email":"alice@example.test","enable":true},{"id":"bob@example.test","password":"pw2","email":"bob@example.test","enable":true}]}`
	ib := &model.Inbound{
		Enable: true, Port: 1194, Protocol: model.OPENVPN,
		Settings: settings, Tag: "inbound-openvpn-1194",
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

	const secret = "ovpn-secret"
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
		secret:                 []byte(secret),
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

	nasID := fmt.Sprintf("openvpn-%d", ib.Id)

	// 1. PAP Auth succeeds.
	if code := sendOpenvpnPAPAuth(s, secret, nasID, "alice@example.test", "pw1"); code != radius.CodeAccessAccept {
		t.Fatalf("expected AccessAccept for alice, got %v", code)
	}

	// 2. Fail-closed on missing sessionID.
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "", "10.2.1.9", rfc2866.AcctStatusType_Value_Start)
	if fenced, _, err := database.IsIPDurablyFenced(db, "10.2.1.9"); err != nil || fenced {
		t.Fatalf("expected missing sessionID fail-closed, fenced=%v err=%v", fenced, err)
	}

	// 3. Two concurrent sessions for SAME ClientIdentity (alice) on two distinct IPs.
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "ovpn-sess-alice-1", "10.2.1.2", rfc2866.AcctStatusType_Value_Start)
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "ovpn-sess-alice-2", "10.2.1.3", rfc2866.AcctStatusType_Value_Start)

	if legacy := s.GetSessions("openvpn"); len(legacy) != 0 {
		t.Fatalf("expected zero legacy sessions for Stage D openvpn, got %v", legacy)
	}

	var aliceOwners []model.RadiusAllocationOwner
	if err := db.Where("protocol = ? AND client_identity = ?", "openvpn", "alice@example.test").Find(&aliceOwners).Error; err != nil {
		t.Fatal(err)
	}
	if len(aliceOwners) != 2 {
		t.Fatalf("expected 2 concurrent owners for alice, got %d", len(aliceOwners))
	}

	// 4. Real Stage D collection + Interim-Update.
	reader.mu.Lock()
	reader.trafficByID["alice@example.test"] = [2]uint64{4000, 8000}
	reader.mu.Unlock()
	if err := s.stageDCollectorFn(context.Background(), db, genKey); err != nil {
		t.Fatalf("stage D collect 1: %v", err)
	}
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "ovpn-sess-alice-1", "10.2.1.2", rfc2866.AcctStatusType_Value_InterimUpdate)

	// 5. Disconnect ONLY session 1 -> session 2 (10.2.1.3) must remain active!
	reader.mu.Lock()
	reader.trafficByID["alice@example.test"] = [2]uint64{5000, 9000}
	reader.mu.Unlock()
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "ovpn-sess-alice-1", "10.2.1.2", rfc2866.AcctStatusType_Value_Stop)

	if fenced, _, err := database.IsIPDurablyFenced(db, "10.2.1.2"); err != nil || fenced {
		t.Fatalf("expected 10.2.1.2 unfenced after sess-1 stop, fenced=%v err=%v", fenced, err)
	}
	var stillActive model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", "10.2.1.3", "openvpn").First(&stillActive).Error; err != nil {
		t.Fatalf("expected sess-2 on 10.2.1.3 to remain active: %v", err)
	}

	// 6. Bob reuses 10.2.1.2; late Acct-Stop from alice's old sess-1 must NOT affect Bob!
	sendRadiusAcct(s, secret, nasID, "bob@example.test", "ovpn-sess-bob-1", "10.2.1.2", rfc2866.AcctStatusType_Value_Start)
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "ovpn-sess-alice-1", "10.2.1.2", rfc2866.AcctStatusType_Value_Stop)

	var bobOwner model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", "10.2.1.2", "openvpn").First(&bobOwner).Error; err != nil {
		t.Fatalf("expected bob owner to survive late alice stop: %v", err)
	}
	if bobOwner.ClientIdentity != "bob@example.test" {
		t.Fatalf("unexpected owner on 10.2.1.2: %+v", bobOwner)
	}

	// 7. Reconnect alice on 10.2.1.4 and disconnect remaining sessions -> verify exact quota debit (14000) & zero legacy ClientTraffic.
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "ovpn-sess-alice-3", "10.2.1.4", rfc2866.AcctStatusType_Value_Start)
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "ovpn-sess-alice-2", "10.2.1.3", rfc2866.AcctStatusType_Value_Stop)
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "ovpn-sess-alice-3", "10.2.1.4", rfc2866.AcctStatusType_Value_Stop)
	sendRadiusAcct(s, secret, nasID, "bob@example.test", "ovpn-sess-bob-1", "10.2.1.2", rfc2866.AcctStatusType_Value_Stop)

	var aliceAcct model.Account
	if err := db.Where("email = ?", "alice@example.test").First(&aliceAcct).Error; err != nil {
		t.Fatal(err)
	}
	var aliceAlloc model.QuotaAllocation
	if err := db.Where("account_id = ? AND group_id = ?", aliceAcct.Id, ib.Id).First(&aliceAlloc).Error; err != nil {
		t.Fatal(err)
	}
	if aliceAlloc.ConsumedBytes != 14000 {
		t.Fatalf("expected Alice ConsumedBytes=14000 (5000+9000), got %d", aliceAlloc.ConsumedBytes)
	}
	var ct xray.ClientTraffic
	if err := db.Where("email = ?", "alice@example.test").First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	if ct.Up != 0 || ct.Down != 0 || ct.AllTime != 0 {
		t.Fatalf("expected legacy ClientTraffic=(0,0,0) (no dual counting), got (%d,%d,%d)", ct.Up, ct.Down, ct.AllTime)
	}
}

func TestOpenvpnStageDMigrationCrashRetryCompensationAndLegacyCompat(t *testing.T) {
	logger.InitLogger(logging.DEBUG)
	dbPath := filepath.Join(t.TempDir(), "openvpn_mig_crash.db")
	if err := database.InitDB(dbPath); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	genKey := "gen-ovpn-mig-1"
	initIkev2StageDTestGeneration(t, db, genKey)

	ib := &model.Inbound{
		Enable: true, Port: 1194, Protocol: model.OPENVPN,
		Settings: `{"clients":[{"id":"mig@example.test","password":"pw","email":"mig@example.test","enable":true},{"id":"other@example.test","password":"pw2","email":"other@example.test","enable":true}]}`,
		Tag:      "inbound-openvpn-mig",
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	seedIkev2StageDAccount(t, db, ib.Id, "mig@example.test")
	seedIkev2StageDAccount(t, db, ib.Id, "other@example.test")

	lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")
	ruleMgr := &ikev2StageDFakeRuleManager{}
	reader := &ikev2StageDFakeSnapshotReader{
		db: db, genKey: genKey, bootID: "boot-test-ikev2", rulesetID: "ruleset-test-ikev2",
		trafficByID: map[string][2]uint64{},
	}
	collectFail := false
	const secret = "ovpn-mig-sec"

	s := &RadiusService{
		foldDB: db,
		sessions: map[string]*radiusSession{
			"legacy-ovpn-sess-1": {
				email:     "mig@example.test",
				ip:        "10.2.2.2",
				protocol:  "openvpn",
				inboundId: ib.Id,
				started:   time.Now().Add(-5 * time.Minute),
			},
			"legacy-unmigrated-sess": {
				email:     "other@example.test",
				ip:        "10.2.2.20",
				protocol:  "openvpn",
				inboundId: ib.Id,
				started:   time.Now().Add(-2 * time.Minute),
			},
		},
		pending:                map[string]time.Time{},
		stationIP:              map[string]string{},
		stationSeen:            map[string]time.Time{},
		allocationReservations: map[string]allocationReservation{},
		ipEpoch:                map[string]uint64{},
		ipRetiring:             map[string]uint64{},
		ipPendingRetire:        map[string]*pendingIPRetirement{},
		secret:                 []byte(secret),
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
				return errors.New("injected collector error")
			}
			return runLocalNftQuotaCollectorOnce(ctx, curDB, gk, localNftQuotaCollectorOptions{
				reader: reader, ruleManager: ruleMgr, lockPath: lockPath,
			})
		},
	}

	nasID := fmt.Sprintf("openvpn-%d", ib.Id)

	// 1. Legacy -> Stage D migration on Acct-Start for 10.2.2.2.
	sendRadiusAcct(s, secret, nasID, "mig@example.test", "ovpn-migrated-1", "10.2.2.2", rfc2866.AcctStatusType_Value_Start)
	if _, stillLegacy := s.sessions["legacy-ovpn-sess-1"]; stillLegacy {
		t.Fatal("expected legacy-ovpn-sess-1 drained on Stage D migration")
	}
	var migOwner model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", "10.2.2.2", "openvpn").First(&migOwner).Error; err != nil {
		t.Fatalf("expected Stage D owner after migration: %v", err)
	}

	// Un-migrated legacy session on 10.2.2.20 remains compatible with legacy Interim/Stop.
	sendRadiusAcct(s, secret, nasID, "other@example.test", "legacy-unmigrated-sess", "10.2.2.20", rfc2866.AcctStatusType_Value_InterimUpdate)
	if _, ok := s.sessions["legacy-unmigrated-sess"]; !ok {
		t.Fatal("expected un-migrated legacy session preserved on Interim-Update")
	}

	// 2. Collector error during Acct-Stop -> RadiusAllocationOwner remains present (fenced) and blocks replacement; Retry succeeds after recovery.
	collectFail = true
	sendRadiusAcct(s, secret, nasID, "mig@example.test", "ovpn-migrated-1", "10.2.2.2", rfc2866.AcctStatusType_Value_Stop)
	var ownerAfterFail model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", "10.2.2.2", "openvpn").First(&ownerAfterFail).Error; err != nil {
		t.Fatalf("expected 10.2.2.2 owner to remain fenced after collector failure: %v", err)
	}
	// Newcomer on 10.2.2.2 while fenced and collector still failing must NOT overwrite mig@example.test.
	sendRadiusAcct(s, secret, nasID, "other@example.test", "ovpn-takeover-1", "10.2.2.2", rfc2866.AcctStatusType_Value_Start)
	var fencedOwner model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", "10.2.2.2", "openvpn").First(&fencedOwner).Error; err != nil {
		t.Fatal(err)
	}
	if fencedOwner.ClientIdentity != "mig@example.test" {
		t.Fatalf("expected fence to protect mig@example.test, got %q", fencedOwner.ClientIdentity)
	}

	// Collector recovers -> retry Acct-Stop succeeds and deletes owner.
	collectFail = false
	sendRadiusAcct(s, secret, nasID, "mig@example.test", "ovpn-migrated-1", "10.2.2.2", rfc2866.AcctStatusType_Value_Stop)
	var ownerCountAfterRetry int64
	db.Model(&model.RadiusAllocationOwner{}).Where("ip = ? AND protocol = ?", "10.2.2.2", "openvpn").Count(&ownerCountAfterRetry)
	if ownerCountAfterRetry != 0 {
		t.Fatalf("expected 0 owners on 10.2.2.2 after retry, got %d", ownerCountAfterRetry)
	}

	// 3. Compensation on attach/reconcile error: no owner leaked, tx aborted.
	ruleMgr.failReconcile = true
	sendRadiusAcct(s, secret, nasID, "mig@example.test", "ovpn-comp-1", "10.2.2.5", rfc2866.AcctStatusType_Value_Start)
	if fenced, _, err := database.IsIPDurablyFenced(db, "10.2.2.5"); err != nil || fenced {
		t.Fatalf("expected 10.2.2.5 unfenced after compensation, fenced=%v err=%v", fenced, err)
	}
	var compTx model.RadiusAllocationTransaction
	if err := db.Where("ip = ?", "10.2.2.5").Order("id DESC").First(&compTx).Error; err != nil {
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
	crashTok := "ovpn-crash-tok-1"
	crashSess := "ovpn-crash-sess-1"
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: crashTok,
		NewSessionKey:    crashSess,
		Protocol:         "openvpn",
		GroupID:          ib.Id,
		NASIdentity:      nasID,
		ClientIdentity:   "mig@example.test",
		MatchIP:          "10.2.2.8",
		Now:              now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Attach(context.Background(), "openvpn", "10.2.2.8", "mig@example.test", ib.Id, crashSess); err != nil {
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
