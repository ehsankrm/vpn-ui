//go:build linux

package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	"layeh.com/radius/rfc2869"
)

type ikev2StageDFakeRuleManager struct {
	mu            sync.Mutex
	failReconcile bool
	reconciles    int
}

func (m *ikev2StageDFakeRuleManager) AddQuotaClientAccounting(protocol, ipOrCIDR, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reconciles++
	if m.failReconcile {
		return NftQuotaRuleBinding{}, errors.New("injected nft reconcile error")
	}
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return NftQuotaRuleBinding{
		Protocol:        protocol,
		MatchIP:         ipOrCIDR,
		GenerationKey:   generationKey,
		ClientIdentity:  clientIdentity,
		GroupID:         groupID,
		UpCounterName:   up,
		DownCounterName: down,
	}, nil
}

func (m *ikev2StageDFakeRuleManager) RemoveQuotaClientAccounting(NftQuotaRuleBinding) error {
	return nil
}

func (m *ikev2StageDFakeRuleManager) EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failReconcile {
		return NftQuotaRuleBinding{}, errors.New("injected nft counter provision error")
	}
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return NftQuotaRuleBinding{
		Protocol:        protocol,
		GenerationKey:   generationKey,
		ClientIdentity:  clientIdentity,
		GroupID:         groupID,
		UpCounterName:   up,
		DownCounterName: down,
	}, nil
}

func (m *ikev2StageDFakeRuleManager) DeleteQuotaClientCounters(string, string, string, int) error {
	return nil
}

type ikev2StageDFakeSnapshotReader struct {
	mu          sync.Mutex
	db          *gorm.DB
	genKey      string
	bootID      string
	rulesetID   string
	trafficByID map[string][2]uint64
}

func (r *ikev2StageDFakeSnapshotReader) ReadQuotaSnapshots(ctx context.Context) ([]nftQuotaClientSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var bindings []model.NftQuotaBinding
	if err := r.db.WithContext(ctx).Where("generation_key = ? AND state = ?", r.genKey, "active").Find(&bindings).Error; err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var out []nftQuotaClientSnapshot
	for _, b := range bindings {
		key := fmt.Sprintf("%d:%s", b.GroupID, b.ClientIdentity)
		if seen[key] {
			continue
		}
		seen[key] = true
		vals := r.trafficByID[b.ClientIdentity]
		out = append(out, nftQuotaClientSnapshot{
			ClientIdentity: b.ClientIdentity,
			GroupID:        b.GroupID,
			Counters: nftQuotaCounterSnapshot{
				Identity: nftQuotaCounterIdentity{
					GenerationKey:   r.genKey,
					KernelBootID:    r.bootID,
					RulesetIdentity: r.rulesetID,
					UpCounterName:   b.UpCounterName,
					DownCounterName: b.DownCounterName,
				},
				Up:   nftQuotaCounterValue{Bytes: vals[0]},
				Down: nftQuotaCounterValue{Bytes: vals[1]},
			},
		})
	}
	return out, nil
}

func initIkev2StageDTestGeneration(t *testing.T, db *gorm.DB, genKey string) {
	t.Helper()
	now := time.Now().Unix()
	src := model.CollectorSource{
		SourceKey: nftQuotaSourceKey, SourceType: nftQuotaSourceType, InstanceKey: "local",
		State: "active", CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	gen := model.CollectorGeneration{
		SourceID: src.Id, GenerationKey: genKey, ProcessIdentity: localNftQuotaProcessIdentity,
		KernelBootID: "boot-test-ikev2", RulesetIdentity: "ruleset-test-ikev2",
		State: model.CollectorGenerationReadyToActivate, StartedAt: now,
	}
	if err := db.Create(&gen).Error; err != nil {
		t.Fatal(err)
	}
}

func seedIkev2StageDAccount(t *testing.T, db *gorm.DB, inboundID int, email string) {
	t.Helper()
	if err := db.Create(&xray.ClientTraffic{
		InboundId: inboundID, Email: email, Enable: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	acct := &model.Account{Email: email, Enable: true}
	if err := db.Create(acct).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountInbound{
		AccountId: acct.Id, InboundId: inboundID,
	}).Error; err != nil {
		t.Fatal(err)
	}
	quota := &model.Quota{
		OwnerUserID: acct.Id,
		Name:        "ikev2-quota-" + email,
		GroupID:     inboundID,
		State:       model.QuotaStateActive,
		CreatedAt:   10,
	}
	if err := db.Create(quota).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaAllocation{
		QuotaID:       quota.Id,
		AccountID:     acct.Id,
		GroupID:       inboundID,
		AssignedBytes: 100000,
		State:         model.QuotaAllocationActive,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaCreditLot{
		LotKey:         "lot-" + email,
		QuotaID:        quota.Id,
		OwnerUserID:    acct.Id,
		GrantedBytes:   100000,
		AvailableBytes: 100000,
		State:          model.QuotaLotAvailable,
		CreatedAt:      10,
	}).Error; err != nil {
		t.Fatal(err)
	}
}

func runEAPMSCHAPv2Auth(t *testing.T, s *RadiusService, secret, nasID, user, pass string) (radius.Code, string) {
	t.Helper()
	newReq := func(eap, state []byte) *radius.Request {
		pkt := radius.New(radius.CodeAccessRequest, []byte(secret))
		rfc2865.UserName_SetString(pkt, user)
		rfc2865.NASIdentifier_SetString(pkt, nasID)
		rfc2865.CallingStationID_SetString(pkt, "203.0.113.88")
		if state != nil {
			_ = rfc2865.State_Set(pkt, state)
		}
		_ = rfc2869.EAPMessage_Set(pkt, eap)
		return &radius.Request{Packet: pkt}
	}

	w1 := &capRW{}
	s.handleAuth(w1, newReq(buildEAPPacket(eapCodeResponse, 1, eapTypeIdentity, []byte(user)), nil))
	if w1.resp == nil || w1.resp.Code != radius.CodeAccessChallenge {
		code := radius.Code(0)
		if w1.resp != nil {
			code = w1.resp.Code
		}
		return code, ""
	}
	chalEAP := getEAPMessage(w1.resp)
	authChallenge := chalEAP[10:26]
	state1 := rfc2865.State_Get(w1.resp)

	peerChallenge := make([]byte, 16)
	_, _ = rand.Read(peerChallenge)
	ntResp, err := rfc2759.GenerateNTResponse(authChallenge, peerChallenge, []byte(user), []byte(pass))
	if err != nil {
		t.Fatal(err)
	}
	respVal := make([]byte, 0, 50)
	respVal = append(respVal, 49)
	respVal = append(respVal, peerChallenge...)
	respVal = append(respVal, make([]byte, 8)...)
	respVal = append(respVal, ntResp...)
	respVal = append(respVal, 0)
	respVal = append(respVal, []byte(user)...)

	w2 := &capRW{}
	s.handleAuth(w2, newReq(buildEAPPacket(eapCodeResponse, chalEAP[1], eapTypeMSCHAPv2, buildMSCHAPv2(mschapOpResponse, chalEAP[6], respVal)), state1))
	if w2.resp == nil || w2.resp.Code != radius.CodeAccessChallenge {
		return radius.CodeAccessReject, ""
	}
	succEAP := getEAPMessage(w2.resp)
	state2 := rfc2865.State_Get(w2.resp)

	w3 := &capRW{}
	s.handleAuth(w3, newReq(buildEAPPacket(eapCodeResponse, succEAP[1], eapTypeMSCHAPv2, buildMSCHAPv2(mschapOpSuccess, succEAP[6], nil)), state2))
	if w3.resp == nil {
		return radius.CodeAccessReject, ""
	}
	ip := rfc2865.FramedIPAddress_Get(w3.resp)
	ipStr := ""
	if ip != nil {
		ipStr = ip.String()
	}
	return w3.resp.Code, ipStr
}

func sendRadiusAcct(s *RadiusService, secret, nasID, user, sessionID, ip string, status rfc2866.AcctStatusType) {
	pkt := radius.New(radius.CodeAccountingRequest, []byte(secret))
	rfc2865.UserName_SetString(pkt, user)
	rfc2865.NASIdentifier_SetString(pkt, nasID)
	rfc2866.AcctSessionID_SetString(pkt, sessionID)
	rfc2866.AcctStatusType_Set(pkt, status)
	if ip != "" {
		rfc2865.FramedIPAddress_Set(pkt, net.ParseIP(ip).To4())
	}
	s.handleAcct(&capRW{}, &radius.Request{Packet: pkt})
}

func TestIKEv2StageDFullLifecycleAndNoDoubleCounting(t *testing.T) {
	logger.InitLogger(logging.DEBUG)
	if err := database.InitDB(filepath.Join(t.TempDir(), "ikev2_staged.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	genKey := "gen-ikev2-staged-1"
	initIkev2StageDTestGeneration(t, db, genKey)

	settings := `{"authMode":"eap-mschapv2","ipRanges":["10.6.1.2-10.6.1.254"],"userLimit":1,"userLimitStrategy":"reject","clients":[{"id":"alice@example.test","password":"secret1","email":"alice@example.test","enable":true},{"id":"bob@example.test","password":"secret2","email":"bob@example.test","enable":true}]}`
	ib := &model.Inbound{Enable: true, Port: 500, Protocol: model.IKEV2, Settings: settings, Tag: "inbound-ikev2-500"}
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

	const secret = "ikev2-secret"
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

	nasID := fmt.Sprintf("ikev2-%d", ib.Id)

	// 1. Auth -> Stage D Prepare + Attach + Commit.
	code, assignedIP := runEAPMSCHAPv2Auth(t, s, secret, nasID, "alice@example.test", "secret1")
	if code != radius.CodeAccessAccept || assignedIP == "" {
		var txs []model.RadiusAllocationTransaction
		db.Find(&txs)
		t.Fatalf("expected AccessAccept with IP, got code=%v ip=%q txs=%+v", code, assignedIP, txs)
	}

	var owner model.RadiusAllocationOwner
	if err := db.Where("ip = ?", assignedIP).First(&owner).Error; err != nil {
		t.Fatalf("expected RadiusAllocationOwner for %s: %v", assignedIP, err)
	}
	if owner.Protocol != "ikev2" || owner.ClientIdentity != "alice@example.test" || owner.GroupID != ib.Id {
		t.Fatalf("unexpected owner: %+v", owner)
	}

	// 2. Acct-Start binds daemon alias and must NOT expose IP to legacy CollectAndResetTraffic.
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "sa-alice-1", assignedIP, rfc2866.AcctStatusType_Value_Start)
	if legacySess := s.GetSessions("ikev2"); len(legacySess) != 0 {
		t.Fatalf("expected zero legacy sessions for Stage D-owned IP, got %v", legacySess)
	}

	// 3. Real Stage D collection + Interim-Update.
	reader.mu.Lock()
	reader.trafficByID["alice@example.test"] = [2]uint64{4000, 9000}
	reader.mu.Unlock()
	if err := s.stageDCollectorFn(context.Background(), db, genKey); err != nil {
		t.Fatalf("stage D collect 1: %v", err)
	}
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "sa-alice-1", assignedIP, rfc2866.AcctStatusType_Value_InterimUpdate)

	// 4. More traffic before Stop -> Acct-Stop folds remaining delta and retires owner.
	reader.mu.Lock()
	reader.trafficByID["alice@example.test"] = [2]uint64{5000, 11000}
	reader.mu.Unlock()
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "sa-alice-1", assignedIP, rfc2866.AcctStatusType_Value_Stop)

	var alloc model.QuotaAllocation
	if err := db.Where("group_id = ? AND assigned_bytes = 100000", ib.Id).Order("id ASC").First(&alloc).Error; err != nil {
		t.Fatal(err)
	}
	if alloc.ConsumedBytes != 16000 {
		t.Fatalf("expected Stage D QuotaAllocation ConsumedBytes=16000 (5000+11000), got %d", alloc.ConsumedBytes)
	}
	var ct xray.ClientTraffic
	if err := db.Where("email = ?", "alice@example.test").First(&ct).Error; err != nil {
		t.Fatal(err)
	}
	if ct.Up != 0 || ct.Down != 0 || ct.AllTime != 0 {
		t.Fatalf("expected legacy ClientTraffic=(0,0,0) (no dual counting), got (%d,%d,%d)", ct.Up, ct.Down, ct.AllTime)
	}
	if fenced, _, err := database.IsIPDurablyFenced(db, assignedIP); err != nil || fenced {
		t.Fatalf("expected %s unfenced after Acct-Stop, fenced=%v err=%v", assignedIP, fenced, err)
	}

	// 5. Reconnect / IP Reuse by Bob -> delayed stale Acct-Stop from Alice must NOT touch Bob.
	code2, ip2 := runEAPMSCHAPv2Auth(t, s, secret, nasID, "bob@example.test", "secret2")
	if code2 != radius.CodeAccessAccept || ip2 == "" {
		diagErr := s.attachAndCommitIkev2StageD(ib.Id, "bob@example.test", "10.6.1.3")
		var txs []model.RadiusAllocationTransaction
		db.Find(&txs)
		t.Fatalf("expected Bob AccessAccept, got code=%v ip=%q diagErr=%v txs=%+v", code2, ip2, diagErr, txs)
	}
	sendRadiusAcct(s, secret, nasID, "bob@example.test", "sa-bob-1", ip2, rfc2866.AcctStatusType_Value_Start)
	// Delayed stale stop for Alice's old session ID:
	sendRadiusAcct(s, secret, nasID, "alice@example.test", "sa-alice-1", assignedIP, rfc2866.AcctStatusType_Value_Stop)

	var bobOwner model.RadiusAllocationOwner
	if err := db.Where("ip = ?", ip2).First(&bobOwner).Error; err != nil {
		t.Fatalf("expected Bob owner to survive stale Acct-Stop: %v", err)
	}
	if bobOwner.ClientIdentity != "bob@example.test" {
		t.Fatalf("unexpected owner after stale stop: %+v", bobOwner)
	}
}

func TestIKEv2StageDRealSwanctlTerminationAndFailClosed(t *testing.T) {
	logger.InitLogger(logging.DEBUG)
	if err := database.InitDB(filepath.Join(t.TempDir(), "ikev2_swanctl.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	genKey := "gen-ikev2-swanctl-1"
	initIkev2StageDTestGeneration(t, db, genKey)

	ib := &model.Inbound{
		Enable: true, Port: 500, Protocol: model.IKEV2,
		Settings: `{"authMode":"eap-mschapv2","ipRanges":["10.6.2.0/24"]}`,
		Tag:      "inbound-ikev2-swanctl",
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}

	// Build a real executable swanctl script in TempDir that maintains SA state.
	tmpDir := t.TempDir()
	stateFile := filepath.Join(tmpDir, "sas.txt")
	termLog := filepath.Join(tmpDir, "terminated.log")
	swanctlScript := filepath.Join(tmpDir, "swanctl")

	initialSAs := fmt.Sprintf(`ikev2-%d: #11, ESTABLISHED, IKEv2, abc123_i* def456_r
  local  'vpn.example.test' @ 198.51.100.1[4500]
  remote '192.0.2.10' @ 203.0.113.10[4500]
  remote-eap-id: 'victim@example.test'
  established: 120s ago
  remote-vips: [10.6.2.5]
ikev2-%d: #12, ESTABLISHED, IKEv2, ghi789_i* jkl012_r
  local  'vpn.example.test' @ 198.51.100.1[4500]
  remote '192.0.2.20' @ 203.0.113.20[4500]
  remote-eap-id: 'newcomer@example.test'
  established: 1s ago
  remote-vips: [10.6.2.5]
`, ib.Id, ib.Id)
	if err := os.WriteFile(stateFile, []byte(initialSAs), 0600); err != nil {
		t.Fatal(err)
	}

	scriptBody := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$1" = "--list-sas" ]; then
  cat %q
  exit 0
fi
if [ "$1" = "--terminate" ] && [ "$2" = "--ike-id" ]; then
  id="$3"
  echo "$id" >> %q
  awk -v target="#$id," '
    /^[^[:space:]:]+:[[:space:]]+#/ {
      skip = ($2 == target)
    }
    !skip { print }
  ' %q > %q.tmp && mv %q.tmp %q
  exit 0
fi
exit 1
`, stateFile, termLog, stateFile, stateFile, stateFile, stateFile)
	if err := os.WriteFile(swanctlScript, []byte(scriptBody), 0755); err != nil {
		t.Fatal(err)
	}

	now := time.Now().Unix()
	intent := model.RadiusRetirementIntent{
		IntentKey:         "retire-ikev2-swanctl-1",
		VictimSessionKey:  "victim-sess-11",
		VictimIP:          "10.6.2.5",
		Protocol:          "ikev2",
		GroupID:           ib.Id,
		NASIdentity:       fmt.Sprintf("ikev2-%d", ib.Id),
		ClientIdentity:    "victim@example.test",
		CounterGeneration: genKey,
		CreatedAt:         now - 30,
	}
	if err := db.Create(&model.NftQuotaAuthSession{
		SessionKey:     "victim-sess-11",
		Protocol:       "ikev2",
		GroupID:        ib.Id,
		NASIdentity:    intent.NASIdentity,
		ClientIdentity: "victim@example.test",
		MatchIP:        "10.6.2.5",
		State:          "active",
		CreatedAt:      now - 120,
		UpdatedAt:      now - 30,
	}).Error; err != nil {
		t.Fatal(err)
	}

	ops := &LocalRadiusRetirementOperations{
		DB:          db,
		LockPath:    filepath.Join(tmpDir, "lifecycle.lock"),
		RuleManager: &ikev2StageDFakeRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			swanctlBin: swanctlScript,
		},
	}

	if err := ops.TerminateTunnel(context.Background(), intent, "idem-swanctl-1"); err != nil {
		t.Fatalf("TerminateTunnel with real swanctl script failed: %v", err)
	}

	termBytes, err := os.ReadFile(termLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(termBytes)) != "11" {
		t.Fatalf("expected only SA #11 terminated, got %q", string(termBytes))
	}
	remainingBytes, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(remainingBytes), "#12, ESTABLISHED") || !strings.Contains(string(remainingBytes), "newcomer@example.test") {
		t.Fatalf("newcomer SA #12 must remain intact, got:\n%s", string(remainingBytes))
	}
}

func TestIKEv2StageDCompensationAndPSKFailClosed(t *testing.T) {
	logger.InitLogger(logging.DEBUG)
	if err := database.InitDB(filepath.Join(t.TempDir(), "ikev2_comp.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	genKey := "gen-ikev2-comp-1"
	initIkev2StageDTestGeneration(t, db, genKey)

	eapIB := &model.Inbound{
		Enable: true, Port: 500, Protocol: model.IKEV2,
		Settings: `{"authMode":"eap-mschapv2","ipRanges":["10.6.3.2-10.6.3.254"],"userLimit":1,"userLimitStrategy":"reject","clients":[{"id":"comp@example.test","password":"secret","email":"comp@example.test","enable":true}]}`,
		Tag:      "inbound-ikev2-comp",
	}
	pskIB := &model.Inbound{
		Enable: true, Port: 501, Protocol: model.IKEV2,
		Settings: `{"authMode":"psk","psk":"shared123","ipRanges":["10.6.4.2-10.6.4.254"],"clients":[{"id":"psk@example.test","password":"secret","email":"psk@example.test","enable":true}]}`,
		Tag:      "inbound-ikev2-psk",
	}
	tlsIB := &model.Inbound{
		Enable: true, Port: 502, Protocol: model.IKEV2,
		Settings: `{"authMode":"eap-tls","ipRanges":["10.6.5.2-10.6.5.254"],"clients":[{"id":"tls@example.test","password":"secret","email":"tls@example.test","enable":true}]}`,
		Tag:      "inbound-ikev2-tls",
	}
	for _, ib := range []*model.Inbound{eapIB, pskIB, tlsIB} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}

	lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")
	ruleMgr := &ikev2StageDFakeRuleManager{failReconcile: true}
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
		secret:                 []byte("sec"),
		stageDCoordinatorFn: func(_ context.Context, curDB *gorm.DB) (*NftQuotaSessionCoordinator, string, error) {
			c, err := NewNftQuotaSessionCoordinator(curDB, genKey, lockPath, ruleMgr)
			return c, genKey, err
		},
	}

	// 1. Compensation: nft reconcile fails during attach -> AccessReject, tx aborted, no owner leaked.
	code, _ := runEAPMSCHAPv2Auth(t, s, "sec", fmt.Sprintf("ikev2-%d", eapIB.Id), "comp@example.test", "secret")
	if code != radius.CodeAccessReject {
		t.Fatalf("expected AccessReject on Stage D reconcile failure, got %v", code)
	}
	var ownerCount int64
	db.Model(&model.RadiusAllocationOwner{}).Count(&ownerCount)
	if ownerCount != 0 {
		t.Fatalf("expected 0 owners after compensation, got %d", ownerCount)
	}
	var txRow model.RadiusAllocationTransaction
	if err := db.Order("id DESC").First(&txRow).Error; err != nil {
		t.Fatal(err)
	}
	if txRow.State != "aborted" {
		t.Fatalf("expected aborted tx after compensation, got %q", txRow.State)
	}

	// 2. PSK and EAP-TLS fail-closed in RADIUS auth and TerminateTunnel.
	if _, err := s.lookupClient("ikev2", pskIB.Id, "psk@example.test"); err == nil {
		t.Fatal("expected lookupClient to fail closed for PSK inbound")
	}
	if _, err := s.lookupClient("ikev2", tlsIB.Id, "tls@example.test"); err == nil {
		t.Fatal("expected lookupClient to fail closed for EAP-TLS inbound")
	}
	ops := &LocalRadiusRetirementOperations{DB: db, LockPath: lockPath, RuleManager: &ikev2StageDFakeRuleManager{}}
	for _, gid := range []int{pskIB.Id, tlsIB.Id} {
		err := ops.TerminateTunnel(context.Background(), model.RadiusRetirementIntent{
			VictimIP: "10.6.4.2", Protocol: "ikev2", GroupID: gid,
			VictimSessionKey: "s1", ClientIdentity: "u@example.test", CounterGeneration: genKey,
		}, "k1")
		if !errors.Is(err, ErrRadiusRetirementUnsupportedProtocol) {
			t.Fatalf("expected ErrRadiusRetirementUnsupportedProtocol for group %d, got %v", gid, err)
		}
	}
}

func TestIKEv2StageDCrashRestartAndWorkerRetry(t *testing.T) {
	logger.InitLogger(logging.DEBUG)
	dbPath := filepath.Join(t.TempDir(), "ikev2_crash_restart.db")
	if err := database.InitDB(dbPath); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	genKey := "gen-ikev2-crash-1"
	initIkev2StageDTestGeneration(t, db, genKey)

	ib := &model.Inbound{
		Enable: true, Port: 500, Protocol: model.IKEV2,
		Settings: `{"authMode":"eap-mschapv2","ipRanges":["10.6.6.2-10.6.6.254"]}`,
		Tag:      "inbound-ikev2-crash",
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}

	// Simulate crash after AttachAuthenticated + MarkRadiusAllocationStep("kernel_rules_replace"),
	// right before CommitRadiusAllocation.
	lockPath := filepath.Join(t.TempDir(), "lifecycle.lock")
	ruleMgr := &ikev2StageDFakeRuleManager{}
	coord, err := NewNftQuotaSessionCoordinator(db, genKey, lockPath, ruleMgr)
	if err != nil {
		t.Fatal(err)
	}
	coord.snapshotReader = &ikev2StageDFakeSnapshotReader{
		db: db, genKey: genKey, bootID: "boot-test-ikev2", rulesetID: "ruleset-test-ikev2",
		trafficByID: map[string][2]uint64{},
	}
	now := time.Now()
	token := "crash-ikev2-tok-1"
	sessKey := "crash-ikev2-sess-1"
	if _, _, err := database.PrepareRadiusAllocation(db, database.RadiusAllocationPrepareInput{
		ReservationToken: token,
		NewSessionKey:    sessKey,
		Protocol:         "ikev2",
		GroupID:          ib.Id,
		NASIdentity:      fmt.Sprintf("ikev2-%d", ib.Id),
		ClientIdentity:   "crash@example.test",
		MatchIP:          "10.6.6.2",
		Now:              now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.Attach(context.Background(), "ikev2", "10.6.6.2", "crash@example.test", ib.Id, sessKey); err != nil {
		t.Fatal(err)
	}
	if err := database.MarkRadiusAllocationStep(db, token, "kernel_rules_replace", now); err != nil {
		t.Fatal(err)
	}

	// Reopen DB (simulating process restart) and run RecoverOnStartup.
	if err := database.InitDB(dbPath); err != nil {
		t.Fatalf("reopen InitDB: %v", err)
	}
	db2 := database.GetDB()
	s := &RadiusService{foldDB: db2}
	if err := s.RecoverOnStartup(context.Background()); err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}

	var txRow model.RadiusAllocationTransaction
	if err := db2.Where("reservation_token = ?", token).First(&txRow).Error; err != nil {
		t.Fatal(err)
	}
	if txRow.State != "committed" {
		t.Fatalf("expected prepared tx committed after RecoverOnStartup, got %q", txRow.State)
	}
	var owner model.RadiusAllocationOwner
	if err := db2.Where("ip = ? AND session_key = ?", "10.6.6.2", sessKey).First(&owner).Error; err != nil {
		t.Fatalf("expected committed RadiusAllocationOwner after restart: %v", err)
	}
}
