//go:build linux

package service

import (
	"context"
	"crypto/rand"
	"errors"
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
	"layeh.com/radius/rfc2759"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/vendors/microsoft"
)

func sendPPPMSCHAPv2Auth(t *testing.T, s *RadiusService, secret, nasID, user, pass, station string, nasPort uint32) (radius.Code, string) {
	t.Helper()
	challenge := make([]byte, 16)
	peerChallenge := make([]byte, 16)
	_, _ = rand.Read(challenge)
	_, _ = rand.Read(peerChallenge)
	ntResp, err := rfc2759.GenerateNTResponse(challenge, peerChallenge, []byte(user), []byte(pass))
	if err != nil {
		t.Fatal(err)
	}
	resp := make([]byte, 50)
	resp[0] = 1
	copy(resp[2:18], peerChallenge)
	copy(resp[26:50], ntResp)

	pkt := radius.New(radius.CodeAccessRequest, []byte(secret))
	rfc2865.UserName_SetString(pkt, user)
	rfc2865.NASIdentifier_SetString(pkt, nasID)
	rfc2865.CallingStationID_SetString(pkt, station)
	rfc2865.NASPort_Set(pkt, rfc2865.NASPort(nasPort))
	_ = microsoft.MSCHAPChallenge_Set(pkt, challenge)
	_ = microsoft.MSCHAP2Response_Set(pkt, resp)

	w := &capRW{}
	s.handleAuth(w, &radius.Request{Packet: pkt})
	if w.resp == nil {
		return radius.Code(0), ""
	}
	ip := rfc2865.FramedIPAddress_Get(w.resp)
	ipStr := ""
	if ip != nil {
		ipStr = ip.String()
	}
	return w.resp.Code, ipStr
}

func TestL2TPStageDAndPPTPStageDFullLifecycle(t *testing.T) {
	for _, tc := range []struct {
		proto string
		port  int
		cidr  string
		alice string
		bob   string
	}{
		{proto: "l2tp", port: 1701, cidr: "10.0.1.2-10.0.1.254", alice: "alice-l2tp@example.test", bob: "bob-l2tp@example.test"},
		{proto: "pptp", port: 1723, cidr: "10.7.1.2-10.7.1.254", alice: "alice-pptp@example.test", bob: "bob-pptp@example.test"},
	} {
		t.Run(tc.proto, func(t *testing.T) {
			logger.InitLogger(logging.DEBUG)
			if err := database.InitDB(filepath.Join(t.TempDir(), tc.proto+"_staged.db")); err != nil {
				t.Fatalf("InitDB: %v", err)
			}
			db := database.GetDB()
			genKey := "gen-" + tc.proto + "-staged-1"
			initIkev2StageDTestGeneration(t, db, genKey)

			ib := &model.Inbound{
				Enable: true, Port: tc.port, Protocol: model.Protocol(tc.proto),
				Settings: `{"ipRanges":["` + tc.cidr + `"],"userLimit":2,"userLimitStrategy":"reject","clients":[{"id":"` + tc.alice + `","password":"pw1","email":"` + tc.alice + `","enable":true},{"id":"` + tc.bob + `","password":"pw2","email":"` + tc.bob + `","enable":true}]}`,
				Tag:      "inbound-" + tc.proto,
			}
			if err := db.Create(ib).Error; err != nil {
				t.Fatal(err)
			}
			seedIkev2StageDAccount(t, db, ib.Id, tc.alice)
			seedIkev2StageDAccount(t, db, ib.Id, tc.bob)

			lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")
			ruleMgr := &ikev2StageDFakeRuleManager{}
			reader := &ikev2StageDFakeSnapshotReader{
				db: db, genKey: genKey, bootID: "boot-test-ikev2", rulesetID: "ruleset-test-ikev2",
				trafficByID: map[string][2]uint64{},
			}

			const secret = "ppp-secret"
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
			tc := struct {
				proto string
				ibID  int
				alice string
				bob   string
			}{proto: tc.proto, ibID: ib.Id, alice: tc.alice, bob: tc.bob}
			// 1. Concurrent Auth for two devices of Alice (userLimit=2, bare NAS-Identifier = proto).
			code1, ip1 := sendPPPMSCHAPv2Auth(t, s, secret, tc.proto, tc.alice, "pw1", "203.0.113.1", 1)
			if code1 != radius.CodeAccessAccept || ip1 == "" {
				t.Fatalf("%s dev1 expected AccessAccept with IP, got code=%v ip=%q", tc.proto, code1, ip1)
			}
			code2, ip2 := sendPPPMSCHAPv2Auth(t, s, secret, tc.proto, tc.alice, "pw1", "203.0.113.2", 2)
			if code2 != radius.CodeAccessAccept || ip2 == "" || ip2 == ip1 {
				t.Fatalf("%s dev2 expected distinct AccessAccept IP, got code=%v ip=%q (ip1=%q)", tc.proto, code2, ip2, ip1)
			}

			// 2. Acct-Start binds pppd Acct-Session-Id without exposing to legacy GetSessions.
			sess1 := tc.proto + "-ppp0-1"
			sess2 := tc.proto + "-ppp1-2"
			sendRadiusAcct(s, secret, tc.proto, tc.alice, sess1, ip1, rfc2866.AcctStatusType_Value_Start)
			sendRadiusAcct(s, secret, tc.proto, tc.alice, sess2, ip2, rfc2866.AcctStatusType_Value_Start)
			if legacy := s.GetSessions(tc.proto); len(legacy) != 0 {
				t.Fatalf("%s expected zero legacy sessions for Stage D, got %v", tc.proto, legacy)
			}

			// 3. Real Stage D collection + Interim-Update.
			reader.mu.Lock()
			reader.trafficByID[tc.alice] = [2]uint64{4500, 9500}
			reader.mu.Unlock()
			if err := s.stageDCollectorFn(context.Background(), db, genKey); err != nil {
				t.Fatalf("%s stage D collect 1: %v", tc.proto, err)
			}
			sendRadiusAcct(s, secret, tc.proto, tc.alice, sess1, ip1, rfc2866.AcctStatusType_Value_InterimUpdate)

			// 4. Disconnect ONLY dev1 -> dev2 remains active.
			reader.mu.Lock()
			reader.trafficByID[tc.alice] = [2]uint64{5000, 10000}
			reader.mu.Unlock()
			sendRadiusAcct(s, secret, tc.proto, tc.alice, sess1, ip1, rfc2866.AcctStatusType_Value_Stop)

			if fenced, _, err := database.IsIPDurablyFenced(db, ip1); err != nil || fenced {
				t.Fatalf("%s expected %s unfenced after stop, fenced=%v err=%v", tc.proto, ip1, fenced, err)
			}
			var dev2Owner model.RadiusAllocationOwner
			if err := db.Where("ip = ? AND protocol = ?", ip2, tc.proto).First(&dev2Owner).Error; err != nil {
				t.Fatalf("%s expected dev2 %s to remain active: %v", tc.proto, ip2, err)
			}

			// 5. Reconnect dev1 (new session) + late Acct-Stop from old sess1 must NOT touch new session!
			code3, ip3 := sendPPPMSCHAPv2Auth(t, s, secret, tc.proto, tc.alice, "pw1", "203.0.113.1", 1)
			if code3 != radius.CodeAccessAccept || ip3 == "" {
				t.Fatalf("%s dev1 reconnect expected AccessAccept, got code=%v ip=%q", tc.proto, code3, ip3)
			}
			sess3 := tc.proto + "-ppp0-3"
			sendRadiusAcct(s, secret, tc.proto, tc.alice, sess3, ip3, rfc2866.AcctStatusType_Value_Start)
			sendRadiusAcct(s, secret, tc.proto, tc.alice, sess1, ip1, rfc2866.AcctStatusType_Value_Stop) // late stale stop

			var reconnOwner model.RadiusAllocationOwner
			if err := db.Where("ip = ? AND protocol = ?", ip3, tc.proto).First(&reconnOwner).Error; err != nil {
				t.Fatalf("%s expected reconnected owner on %s to survive late stop: %v", tc.proto, ip3, err)
			}

			// Disconnect remaining sessions -> verify exact Stage D debit (15000) & zero legacy ClientTraffic.
			sendRadiusAcct(s, secret, tc.proto, tc.alice, sess2, ip2, rfc2866.AcctStatusType_Value_Stop)
			sendRadiusAcct(s, secret, tc.proto, tc.alice, sess3, ip3, rfc2866.AcctStatusType_Value_Stop)

			var acct model.Account
			if err := db.Where("email = ?", tc.alice).First(&acct).Error; err != nil {
				t.Fatal(err)
			}
			var alloc model.QuotaAllocation
			if err := db.Where("account_id = ? AND group_id = ?", acct.Id, tc.ibID).First(&alloc).Error; err != nil {
				t.Fatal(err)
			}
			if alloc.ConsumedBytes != 15000 {
				t.Fatalf("%s expected ConsumedBytes=15000 (5000+10000), got %d", tc.proto, alloc.ConsumedBytes)
			}
			var ct xray.ClientTraffic
			if err := db.Where("email = ?", tc.alice).First(&ct).Error; err != nil {
				t.Fatal(err)
			}
			if ct.Up != 0 || ct.Down != 0 || ct.AllTime != 0 {
				t.Fatalf("%s expected legacy ClientTraffic=(0,0,0), got (%d,%d,%d)", tc.proto, ct.Up, ct.Down, ct.AllTime)
			}

			// Verify TerminateTunnel remains explicitly Fail-Closed for generic pppN interfaces.
			ops := &LocalRadiusRetirementOperations{DB: db, LockPath: lockPath, RuleManager: ruleMgr}
			err := ops.TerminateTunnel(context.Background(), model.RadiusRetirementIntent{
				VictimIP: ip1, Protocol: tc.proto, GroupID: tc.ibID,
				VictimSessionKey: "s1", ClientIdentity: tc.alice, CounterGeneration: genKey,
			}, "k-"+tc.proto)
			if !errors.Is(err, ErrRadiusRetirementUnsupportedProtocol) {
				t.Fatalf("%s expected ErrRadiusRetirementUnsupportedProtocol, got %v", tc.proto, err)
			}
		})
	}
}

func TestL2TPAndPPTPStageDMigrationCrashRetryCompensation(t *testing.T) {
	logger.InitLogger(logging.DEBUG)
	dbPath := filepath.Join(t.TempDir(), "ppp_mig_crash.db")
	if err := database.InitDB(dbPath); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	genKey := "gen-ppp-mig-1"
	initIkev2StageDTestGeneration(t, db, genKey)

	l2tpIB := &model.Inbound{
		Enable: true, Port: 1701, Protocol: model.L2TP,
		Settings: `{"ipRanges":["10.0.2.2-10.0.2.254"],"userLimit":1,"userLimitStrategy":"reject","clients":[{"id":"mig-l2tp@example.test","password":"pw","email":"mig-l2tp@example.test","enable":true},{"id":"other-l2tp@example.test","password":"pw2","email":"other-l2tp@example.test","enable":true}]}`,
		Tag:      "inbound-l2tp-mig",
	}
	pptpIB := &model.Inbound{
		Enable: true, Port: 1723, Protocol: model.PPTP,
		Settings: `{"ipRanges":["10.7.2.2-10.7.2.254"],"userLimit":1,"userLimitStrategy":"reject","clients":[{"id":"mig-pptp@example.test","password":"pw","email":"mig-pptp@example.test","enable":true}]}`,
		Tag:      "inbound-pptp-mig",
	}
	for _, ib := range []*model.Inbound{l2tpIB, pptpIB} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	seedIkev2StageDAccount(t, db, l2tpIB.Id, "mig-l2tp@example.test")
	seedIkev2StageDAccount(t, db, l2tpIB.Id, "other-l2tp@example.test")
	seedIkev2StageDAccount(t, db, pptpIB.Id, "mig-pptp@example.test")

	lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")
	ruleMgr := &ikev2StageDFakeRuleManager{}
	reader := &ikev2StageDFakeSnapshotReader{
		db: db, genKey: genKey, bootID: "boot-test-ikev2", rulesetID: "ruleset-test-ikev2",
		trafficByID: map[string][2]uint64{},
	}
	collectFail := false
	const secret = "ppp-mig-sec"

	s := &RadiusService{
		foldDB: db,
		sessions: map[string]*radiusSession{
			"legacy-l2tp-1": {
				email:     "mig-l2tp@example.test",
				ip:        "10.0.2.2",
				protocol:  "l2tp",
				inboundId: l2tpIB.Id,
				started:   time.Now().Add(-5 * time.Minute),
			},
			"legacy-unmigrated-l2tp": {
				email:     "other-l2tp@example.test",
				ip:        "10.0.2.20",
				protocol:  "l2tp",
				inboundId: l2tpIB.Id,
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

	// 1. Legacy -> Stage D migration on Acct-Start for 10.0.2.2.
	sendRadiusAcct(s, secret, "l2tp", "mig-l2tp@example.test", "l2tp-mig-sess-1", "10.0.2.2", rfc2866.AcctStatusType_Value_Start)
	if _, stillLegacy := s.sessions["legacy-l2tp-1"]; stillLegacy {
		t.Fatal("expected legacy-l2tp-1 drained on Stage D migration")
	}
	var migOwner model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", "10.0.2.2", "l2tp").First(&migOwner).Error; err != nil {
		t.Fatalf("expected Stage D owner after migration: %v", err)
	}

	// Un-migrated legacy session on 10.0.2.20 remains compatible with legacy Interim.
	sendRadiusAcct(s, secret, "l2tp", "other-l2tp@example.test", "legacy-unmigrated-l2tp", "10.0.2.20", rfc2866.AcctStatusType_Value_InterimUpdate)
	if _, ok := s.sessions["legacy-unmigrated-l2tp"]; !ok {
		t.Fatal("expected un-migrated legacy session preserved on Interim-Update")
	}

	// 2. Collector error during Acct-Stop -> owner remains fenced, blocks takeover; Retry succeeds after recovery.
	collectFail = true
	sendRadiusAcct(s, secret, "l2tp", "mig-l2tp@example.test", "l2tp-mig-sess-1", "10.0.2.2", rfc2866.AcctStatusType_Value_Stop)
	var ownerAfterFail model.RadiusAllocationOwner
	if err := db.Where("ip = ? AND protocol = ?", "10.0.2.2", "l2tp").First(&ownerAfterFail).Error; err != nil {
		t.Fatalf("expected 10.0.2.2 owner to remain fenced after collector failure: %v", err)
	}
	if code, _ := sendPPPMSCHAPv2Auth(t, s, secret, "l2tp", "mig-l2tp@example.test", "pw", "203.0.113.5", 5); code != radius.CodeAccessReject {
		t.Fatalf("expected AccessReject while IP fenced by active owner, got %v", code)
	}

	collectFail = false
	sendRadiusAcct(s, secret, "l2tp", "mig-l2tp@example.test", "l2tp-mig-sess-1", "10.0.2.2", rfc2866.AcctStatusType_Value_Stop)
	var ownerCount int64
	db.Model(&model.RadiusAllocationOwner{}).Where("ip = ? AND protocol = ?", "10.0.2.2", "l2tp").Count(&ownerCount)
	if ownerCount != 0 {
		t.Fatalf("expected 0 owners on 10.0.2.2 after retry, got %d", ownerCount)
	}

	// 3. Compensation on attach/reconcile error (PPTP): AccessReject, tx aborted, no owner leaked.
	ruleMgr.failReconcile = true
	if code, _ := sendPPPMSCHAPv2Auth(t, s, secret, "pptp", "mig-pptp@example.test", "pw", "203.0.113.9", 9); code != radius.CodeAccessReject {
		t.Fatalf("expected AccessReject on PPTP Stage D reconcile failure, got %v", code)
	}
	var pptpTx model.RadiusAllocationTransaction
	if err := db.Where("protocol = ?", "pptp").Order("id DESC").First(&pptpTx).Error; err != nil {
		t.Fatal(err)
	}
	if pptpTx.State != "aborted" {
		t.Fatalf("expected aborted PPTP tx after compensation, got %q", pptpTx.State)
	}
	ruleMgr.failReconcile = false

	// 4. Crash + Restart: simulate crash after Attach + kernel_rules_replace before Commit for PPTP.
	coord, err := NewNftQuotaSessionCoordinator(db, genKey, lockPath, ruleMgr)
	if err != nil {
		t.Fatal(err)
	}
	coord.snapshotReader = reader
	now := time.Now()
	crashTok := "pptp-crash-tok-1"
	crashSess := "pptp-crash-sess-1"
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: crashTok,
		NewSessionKey:    crashSess,
		Protocol:         "pptp",
		GroupID:          pptpIB.Id,
		NASIdentity:      "pptp-2",
		ClientIdentity:   "mig-pptp@example.test",
		MatchIP:          "10.7.2.8",
		Now:              now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Attach(context.Background(), "pptp", "10.7.2.8", "mig-pptp@example.test", pptpIB.Id, crashSess); err != nil {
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
		t.Fatalf("expected committed PPTP tx after RecoverOnStartup, got %q", recoveredTx.State)
	}
}
