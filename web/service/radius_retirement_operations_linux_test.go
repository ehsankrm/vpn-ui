//go:build linux

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

type retirementOpsTestEnv struct {
	runtimeTestFixture
	now time.Time
}

func setupRetirementOpsTestEnv(t *testing.T, upBytes, downBytes uint64) *retirementOpsTestEnv {
	t.Helper()
	f := seedNftQuotaRuntimeFixture(t, "gen-retire-ops-1", true, false)
	for _, item := range []any{
		&model.NftQuotaBindingSession{},
		&model.NftQuotaSessionAlias{},
		&model.NftQuotaAuthSession{},
		&model.RadiusAllocationTransaction{},
		&model.RadiusRetirementIntent{},
		&model.RadiusAllocationFoldSample{},
	} {
		if err := f.db.AutoMigrate(item); err != nil {
			t.Fatalf("migrate %T: %v", item, err)
		}
	}
	now := time.Unix(1_700_000_000, 0)

	// Make generation open with baseline checkpoint containing alice@example.test
	if err := f.db.Model(&model.CollectorGeneration{}).Where("id = ?", f.generation.Id).
		Updates(map[string]any{"state": model.CollectorGenerationOpen, "baseline_captured_at": now.Unix() - 60}).Error; err != nil {
		t.Fatal(err)
	}
	f.generation.State = model.CollectorGenerationOpen
	f.generation.BaselineCapturedAt = now.Unix() - 60

	// Increase quota & lot to 50_000_000 for clean positive-delta tests
	if err := f.db.Model(&model.QuotaAllocation{}).Where("id = ?", f.allocation.Id).Update("assigned_bytes", 50_000_000).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.QuotaCreditLot{}).Where("id = ?", f.lot.Id).
		Updates(map[string]any{"granted_bytes": 50_000_000, "available_bytes": 50_000_000}).Error; err != nil {
		t.Fatal(err)
	}

	cpBytes, err := json.Marshal(nftQuotaCheckpoint{
		Version: 1,
		Clients: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(f.genKey, f.account.Email, f.groupID, upBytes, downBytes)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&model.CollectorCheckpoint{}).
		Where("source_id = ? AND generation_id = ? AND stream_key = ?", f.source.Id, f.generation.Id, nftQuotaStreamKey).
		Update("snapshot_json", string(cpBytes)).Error; err != nil {
		t.Fatal(err)
	}

	return &retirementOpsTestEnv{runtimeTestFixture: f, now: now}
}

func (e *retirementOpsTestEnv) createClaimedIntent(t *testing.T, key, victimSessionKey string, ownerVer uint64, ip, proto string) model.RadiusRetirementIntent {
	t.Helper()
	intent := model.RadiusRetirementIntent{
		IntentKey:              key,
		VictimSessionKey:       victimSessionKey,
		VictimOwnerVersion:     ownerVer,
		VictimIP:               ip,
		Protocol:               proto,
		GroupID:                e.groupID,
		NASIdentity:            proto + "-17",
		ClientIdentity:         e.account.Email,
		CounterGeneration:      e.genKey,
		TrafficFoldState:       "pending",
		AccountingDetachState:  "pending",
		TunnelTerminationState: "completed",
		TunnelTerminatedAt:     e.now.Unix() - 5,
		State:                  "processing",
		ClaimedBy:              "worker-1",
		ClaimToken:             "claim-tok-1",
		LeaseExpiresAt:         e.now.Unix() + 60,
		CreatedAt:              e.now.Unix() - 10,
		UpdatedAt:              e.now.Unix() - 5,
	}
	if err := e.db.Create(&intent).Error; err != nil {
		t.Fatalf("create intent: %v", err)
	}
	return intent
}

func (e *retirementOpsTestEnv) attachTestAuthSession(t *testing.T, sessionKey, clientIdentity, ip string, at time.Time) {
	t.Helper()
	safeClient := strings.NewReplacer("@", "_", ".", "_").Replace(clientIdentity)
	upName := "q_l2tp_up_" + safeClient
	downName := "q_l2tp_down_" + safeClient
	auth := database.NftQuotaAuthSessionInput{
		SessionKey: sessionKey, Protocol: "openconnect", GroupID: e.groupID,
		NASIdentity: "openconnect-17", ClientIdentity: clientIdentity, MatchIP: ip,
	}
	binding := database.NftQuotaBindingInput{
		GenerationKey: e.genKey, Protocol: "openconnect", MatchIP: ip,
		ClientIdentity: clientIdentity, GroupID: e.groupID,
		UpCounterName: upName, DownCounterName: downName, SessionKey: sessionKey,
	}
	if _, _, err := database.AttachNftQuotaAuthenticatedSession(e.db, auth, binding, at); err != nil {
		t.Fatalf("attach session %s: %v", sessionKey, err)
	}
}

type staticSnapshotReader struct {
	mu    sync.Mutex
	snaps []nftQuotaClientSnapshot
	err   error
	calls int
}

func (r *staticSnapshotReader) ReadQuotaSnapshots(context.Context) ([]nftQuotaClientSnapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return append([]nftQuotaClientSnapshot(nil), r.snaps...), nil
}

func TestLocalRadiusRetirementFoldTrafficPositiveDeltaAndReplay(t *testing.T) {
	env := setupRetirementOpsTestEnv(t, 1000, 2000)
	intent := env.createClaimedIntent(t, "intent-pos-1", "victim-sess-1", 1, "10.10.1.5", "openconnect")
	reader := &staticSnapshotReader{
		snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env.genKey, env.account.Email, env.groupID, 1400, 2600)}, // +400 up, +600 down = 1000 bytes
	}
	ops := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, Reader: reader,
		RuleManager: &fakeNftQuotaRuleManager{}, Now: func() time.Time { return env.now },
	}

	if err := ops.FoldTraffic(context.Background(), intent, intent.IntentKey+":traffic_fold"); err != nil {
		t.Fatalf("FoldTraffic failed: %v", err)
	}

	var updatedIntent model.RadiusRetirementIntent
	if err := env.db.First(&updatedIntent, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if updatedIntent.TrafficFoldState != "completed" || updatedIntent.CounterSampleID == "" {
		t.Fatalf("expected completed traffic_fold with sample id, got %+v", updatedIntent)
	}

	var lot model.QuotaCreditLot
	if err := env.db.First(&lot, env.lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != 50_000_000-1000 {
		t.Fatalf("expected lot AvailableBytes=%d, got %d", 50_000_000-1000, lot.AvailableBytes)
	}

	var cp model.CollectorCheckpoint
	if err := env.db.Where("generation_id = ?", env.generation.Id).First(&cp).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cp.SnapshotJSON, env.account.Email) {
		t.Fatalf("expected retired client to be removed from checkpoint, got %s", cp.SnapshotJSON)
	}

	// Replay must be idempotent and never double-debit.
	if err := ops.FoldTraffic(context.Background(), intent, intent.IntentKey+":traffic_fold"); err != nil {
		t.Fatalf("FoldTraffic replay failed: %v", err)
	}
	if err := env.db.First(&lot, env.lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != 50_000_000-1000 {
		t.Fatalf("replay double-debited lot: AvailableBytes=%d", lot.AvailableBytes)
	}
}

func TestLocalRadiusRetirementFoldTrafficNoTrafficAndSharedCounter(t *testing.T) {
	// Case 1: Zero delta -> NoTrafficCheckpoint
	env1 := setupRetirementOpsTestEnv(t, 500, 700)
	intent1 := env1.createClaimedIntent(t, "intent-zero-1", "victim-zero-1", 1, "10.10.1.6", "openconnect")
	ops1 := &LocalRadiusRetirementOperations{
		DB: env1.db, LockPath: env1.lockPath,
		Reader:      &staticSnapshotReader{snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env1.genKey, env1.account.Email, env1.groupID, 500, 700)}},
		RuleManager: &fakeNftQuotaRuleManager{}, Now: func() time.Time { return env1.now },
	}
	if err := ops1.FoldTraffic(context.Background(), intent1, intent1.IntentKey+":traffic_fold"); err != nil {
		t.Fatalf("zero-delta FoldTraffic failed: %v", err)
	}
	var got1 model.RadiusRetirementIntent
	if err := env1.db.First(&got1, intent1.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got1.TrafficFoldState != "completed" {
		t.Fatalf("expected completed traffic_fold, got %q", got1.TrafficFoldState)
	}
	var lot1 model.QuotaCreditLot
	if err := env1.db.First(&lot1, env1.lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if lot1.AvailableBytes != 50_000_000 {
		t.Fatalf("expected 0 debited bytes (AvailableBytes=50000000), got %d", lot1.AvailableBytes)
	}

	// Case 2: Another active session shares the same counter -> SharedCounterFold keeps checkpoint intact
	env2 := setupRetirementOpsTestEnv(t, 500, 700)
	env2.attachTestAuthSession(t, "victim-shared-1", env2.account.Email, "10.10.1.7", env2.now)
	env2.attachTestAuthSession(t, "other-active-sess", env2.account.Email, "10.10.1.99", env2.now)
	intent2 := env2.createClaimedIntent(t, "intent-shared-1", "victim-shared-1", 1, "10.10.1.7", "openconnect")
	sharedSnap := runtimeTestClientSnapshot(env2.genKey, env2.account.Email, env2.groupID, 800, 900)
	safeClient := strings.NewReplacer("@", "_", ".", "_").Replace(env2.account.Email)
	sharedSnap.Counters.Identity.UpCounterName = "q_l2tp_up_" + safeClient
	sharedSnap.Counters.Identity.DownCounterName = "q_l2tp_down_" + safeClient
	ops2 := &LocalRadiusRetirementOperations{
		DB: env2.db, LockPath: env2.lockPath,
		Reader:      &staticSnapshotReader{snaps: []nftQuotaClientSnapshot{sharedSnap}},
		RuleManager: &fakeNftQuotaRuleManager{}, Now: func() time.Time { return env2.now },
	}
	if err := ops2.FoldTraffic(context.Background(), intent2, intent2.IntentKey+":traffic_fold"); err != nil {
		t.Fatalf("shared-counter FoldTraffic failed: %v", err)
	}
	var cp2 model.CollectorCheckpoint
	if err := env2.db.Where("generation_id = ?", env2.generation.Id).First(&cp2).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cp2.SnapshotJSON, env2.account.Email) {
		t.Fatalf("shared counter checkpoint should keep client, got %s", cp2.SnapshotJSON)
	}
}

func TestLocalRadiusRetirementFoldTrafficFailsClosedWhenGenerationMissingOrLost(t *testing.T) {
	env := setupRetirementOpsTestEnv(t, 100, 100)
	ops := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath,
		Reader:      &staticSnapshotReader{snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env.genKey, env.account.Email, env.groupID, 500, 500)}},
		RuleManager: &fakeNftQuotaRuleManager{}, Now: func() time.Time { return env.now },
	}

	// Empty generation
	intentEmpty := env.createClaimedIntent(t, "intent-empty-gen", "victim-empty-gen", 1, "10.10.1.8", "openconnect")
	if err := env.db.Model(&intentEmpty).Update("counter_generation", "").Error; err != nil {
		t.Fatal(err)
	}
	intentEmpty.CounterGeneration = ""
	if err := ops.FoldTraffic(context.Background(), intentEmpty, intentEmpty.IntentKey+":traffic_fold"); !errors.Is(err, ErrRadiusRetirementGenerationUnavailable) {
		t.Fatalf("expected ErrRadiusRetirementGenerationUnavailable for empty gen, got %v", err)
	}

	// Lost generation
	intentLost := env.createClaimedIntent(t, "intent-lost-gen", "victim-lost-gen", 1, "10.10.1.9", "openconnect")
	if err := env.db.Model(&env.generation).Update("state", model.CollectorGenerationLost).Error; err != nil {
		t.Fatal(err)
	}
	if err := ops.FoldTraffic(context.Background(), intentLost, intentLost.IntentKey+":traffic_fold"); !errors.Is(err, ErrRadiusRetirementGenerationUnavailable) {
		t.Fatalf("expected ErrRadiusRetirementGenerationUnavailable for lost gen, got %v", err)
	}

	var lot model.QuotaCreditLot
	if err := env.db.First(&lot, env.lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != 50_000_000 {
		t.Fatalf("fail-closed fold must not debit lot, got AvailableBytes=%d", lot.AvailableBytes)
	}
}

func TestLocalRadiusRetirementDetachAccountingPreservesNewOwnerAndIsIdempotent(t *testing.T) {
	env := setupRetirementOpsTestEnv(t, 0, 0)
	ruleMgr := &fakeNftQuotaRuleManager{}
	coord, err := NewNftQuotaSessionCoordinator(env.db, env.genKey, env.lockPath, ruleMgr)
	if err != nil {
		t.Fatal(err)
	}
	coord.snapshotReader = &staticSnapshotReader{
		snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env.genKey, env.account.Email, env.groupID, 0, 0)},
	}

	// Victim session attached on 10.10.1.50
	env.attachTestAuthSession(t, "victim-sess-50", env.account.Email, "10.10.1.50", env.now)

	// New owner ("bob@example.test") replaces ownership on the SAME IP 10.10.1.50
	newBinding, err := coord.ReplaceBinding(context.Background(), "victim-sess-50", "openconnect", "10.10.1.50", "bob@example.test", env.groupID)
	if err != nil {
		t.Fatalf("replace binding on 10.10.1.50: %v", err)
	}

	intent := env.createClaimedIntent(t, "intent-detach-50", "victim-sess-50", 1, "10.10.1.50", "openconnect")
	ops := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: ruleMgr, Now: func() time.Time { return env.now },
	}

	// Must fail closed before traffic_fold is completed
	if err := ops.DetachAccounting(context.Background(), intent, intent.IntentKey+":accounting_detach"); !errors.Is(err, database.ErrRadiusAllocationState) {
		t.Fatalf("expected ErrRadiusAllocationState before fold, got %v", err)
	}

	// Mark fold completed, then detach
	if err := env.db.Model(&intent).Update("traffic_fold_state", "completed").Error; err != nil {
		t.Fatal(err)
	}
	intent.TrafficFoldState = "completed"
	if err := ops.DetachAccounting(context.Background(), intent, intent.IntentKey+":accounting_detach"); err != nil {
		t.Fatalf("DetachAccounting failed: %v", err)
	}

	// Victim auth session must be released; new owner binding on the SAME IP must stay active!
	var victimSess model.NftQuotaAuthSession
	if err := env.db.Where("session_key = ?", "victim-sess-50").First(&victimSess).Error; err != nil {
		t.Fatal(err)
	}
	if victimSess.State != "released" {
		t.Fatalf("expected victim session released, got %q", victimSess.State)
	}
	var refreshedNewBinding model.NftQuotaBinding
	if err := env.db.First(&refreshedNewBinding, newBinding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if refreshedNewBinding.State != "active" || refreshedNewBinding.ClientIdentity != "bob@example.test" {
		t.Fatalf("new owner binding on same IP was wrongly touched: %+v", refreshedNewBinding)
	}

	// Replay after crash before MarkRadiusRetirementStep must remain idempotent
	if err := ops.DetachAccounting(context.Background(), intent, intent.IntentKey+":accounting_detach"); err != nil {
		t.Fatalf("DetachAccounting replay failed: %v", err)
	}
}

func TestLocalRadiusRetirementTerminateTunnelProtocolsAndIkev2Safety(t *testing.T) {
	env := setupRetirementOpsTestEnv(t, 0, 0)

	// 1. Protocols without provable per-session identity/liveness remain fail-closed
	// even when IP is reassigned to a new owner or replayed.
	for _, proto := range []string{"l2tp", "pptp", "sstp", "openvpn", "wireguard", "awg", "unknown"} {
		ops := &LocalRadiusRetirementOperations{
			DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		}
		intent := model.RadiusRetirementIntent{
			VictimSessionKey: "sess-" + proto, VictimOwnerVersion: 1,
			CounterGeneration: env.genKey,
			ClientIdentity:    env.account.Email, VictimIP: "10.10.1.10",
			Protocol: proto, TunnelTerminationState: "pending",
		}
		if err := ops.TerminateTunnel(context.Background(), intent, "k:"+proto); !errors.Is(err, ErrRadiusRetirementUnsupportedProtocol) {
			t.Fatalf("protocol %q expected ErrRadiusRetirementUnsupportedProtocol, got %v", proto, err)
		}
		if err := ops.TerminateTunnel(context.Background(), intent, "k:"+proto+":replay"); !errors.Is(err, ErrRadiusRetirementUnsupportedProtocol) {
			t.Fatalf("protocol %q replay expected ErrRadiusRetirementUnsupportedProtocol, got %v", proto, err)
		}
	}

	// 2. OpenConnect: disconnects ONLY victim session ID matching ClientIdentity, preserves newcomer on same IP
	var ocDisconnectedID string
	ocUsers := `[{"ID":42,"Username":"alice@example.test","IPv4":"10.10.1.11","raw_connected_at":1699999900},{"ID":99,"Username":"bob@example.test","IPv4":"10.10.1.11","raw_connected_at":1700000005}]`
	ocAfter := `[{"ID":99,"Username":"bob@example.test","IPv4":"10.10.1.11","raw_connected_at":1700000005}]`
	ocCalls := 0
	ocOps := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			occtlBin:  "occtl",
			occtlSock: func(int) string { return "/tmp/test-occtl.sock" },
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) >= 4 && args[2] == "-j" && args[3] == "show" {
					ocCalls++
					if ocCalls == 1 {
						return []byte(ocUsers), nil
					}
					return []byte(ocAfter), nil
				}
				if len(args) >= 4 && args[2] == "disconnect" && args[3] == "id" {
					ocDisconnectedID = args[4]
					return nil, nil
				}
				return nil, nil
			},
		},
	}
	ocIntent := model.RadiusRetirementIntent{
		VictimSessionKey: "oc-victim-11", VictimOwnerVersion: 1,
		CounterGeneration: env.genKey,
		ClientIdentity:    "alice@example.test", VictimIP: "10.10.1.11",
		Protocol: "openconnect", GroupID: env.groupID,
		CreatedAt: 1_700_000_000, TunnelTerminationState: "pending",
	}
	if err := ocOps.TerminateTunnel(context.Background(), ocIntent, "k:oc"); err != nil {
		t.Fatalf("openconnect terminate failed: %v", err)
	}
	if ocDisconnectedID != "42" {
		t.Fatalf("expected ocserv victim ID 42 to be disconnected, got %q", ocDisconnectedID)
	}
	// Replay on already-gone victim (only bob holds 10.10.1.11) must NOT disconnect bob
	ocDisconnectedID = ""
	if err := ocOps.TerminateTunnel(context.Background(), ocIntent, "k:oc-replay"); err != nil {
		t.Fatalf("openconnect replay failed: %v", err)
	}
	if ocDisconnectedID != "" {
		t.Fatalf("openconnect replay wrongly disconnected %q", ocDisconnectedID)
	}

	// OpenConnect: missing CounterGeneration must fail closed (never bypass DB ownership check)
	noGenIntent := ocIntent
	noGenIntent.CounterGeneration = ""
	if err := ocOps.TerminateTunnel(context.Background(), noGenIntent, "k:oc-nogen"); !errors.Is(err, ErrRadiusRetirementGenerationUnavailable) {
		t.Fatalf("expected ErrRadiusRetirementGenerationUnavailable, got %v", err)
	}

	// OpenConnect ambiguity: zero timestamp and same-second boundary (RawConnectedAt == CreatedAt) fail closed
	for _, tc := range []struct {
		name    string
		jsonOut string
	}{
		{name: "zero_timestamp", jsonOut: `[{"ID":55,"Username":"alice@example.test","IPv4":"10.10.1.12","raw_connected_at":0}]`},
		{name: "same_second_boundary", jsonOut: `[{"ID":56,"Username":"alice@example.test","IPv4":"10.10.1.12","raw_connected_at":1700000000}]`},
	} {
		ocAmbigOps := &LocalRadiusRetirementOperations{
			DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
			Terminator: &productionRadiusTunnelTerminator{
				occtlBin:  "occtl",
				occtlSock: func(int) string { return "/tmp/test-occtl.sock" },
				runCmd:    func(context.Context, string, ...string) ([]byte, error) { return []byte(tc.jsonOut), nil },
			},
		}
		if err := ocAmbigOps.TerminateTunnel(context.Background(), model.RadiusRetirementIntent{
			VictimSessionKey: "oc-victim-12", VictimOwnerVersion: 1, CounterGeneration: env.genKey,
			ClientIdentity: "alice@example.test", VictimIP: "10.10.1.12",
			Protocol: "openconnect", GroupID: env.groupID, CreatedAt: 1_700_000_000, TunnelTerminationState: "pending",
		}, "k:"+tc.name); !errors.Is(err, ErrRadiusRetirementAmbiguousSession) {
			t.Fatalf("%s: expected ErrRadiusRetirementAmbiguousSession, got %v", tc.name, err)
		}
	}
	ocErrOps := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			occtlBin:  "occtl",
			occtlSock: func(int) string { return "/tmp/test-occtl.sock" },
			runCmd:    func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("occtl unavailable") },
		},
	}
	if err := ocErrOps.TerminateTunnel(context.Background(), ocIntent, "k:oc-err"); err == nil {
		t.Fatal("expected error when occtl fails")
	}

	// 3. IKEv2: terminates ONLY victim SA matching VIP + conn + remote identity + age, preserves newcomer
	const twoSAs = `ikev2-17: #7, ESTABLISHED, IKEv2, abc
  established: 120s ago, auth
  remote 'alice@example.test' @ 198.51.100.10[4500]
  remote-vips: [10.6.0.5]
ikev2-17: #12, ESTABLISHED, IKEv2, def
  established: 2s ago, auth
  remote 'bob@example.test' @ 198.51.100.20[4500]
  remote-vips: [10.6.0.5]
`
	const oneNewSA = `ikev2-17: #12, ESTABLISHED, IKEv2, def
  established: 2s ago, auth
  remote 'bob@example.test' @ 198.51.100.20[4500]
  remote-vips: [10.6.0.5]
`
	var terminatedID string
	listed := 0
	ikeOps := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			now:        func() time.Time { return time.Unix(1_700_000_100, 0) },
			swanctlBin: "swanctl",
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "--list-sas" {
					listed++
					if listed == 1 {
						return []byte(twoSAs), nil
					}
					return []byte(oneNewSA), nil
				}
				if len(args) >= 3 && args[0] == "--terminate" && args[1] == "--ike-id" {
					terminatedID = args[2]
					return nil, nil
				}
				return nil, nil
			},
		},
	}
	ikeIntent := model.RadiusRetirementIntent{
		VictimSessionKey: "ike-victim-5", VictimOwnerVersion: 1,
		CounterGeneration: env.genKey,
		ClientIdentity:    "alice@example.test", GroupID: env.groupID,
		VictimIP: "10.6.0.5", Protocol: "ikev2", CreatedAt: 1_700_000_090, TunnelTerminationState: "pending",
	}
	if err := ikeOps.TerminateTunnel(context.Background(), ikeIntent, "k:ike2"); err != nil {
		t.Fatalf("ikev2 terminate failed: %v", err)
	}
	if terminatedID != "7" {
		t.Fatalf("expected victim SA #7 to be terminated, got %q", terminatedID)
	}

	// 4. IKEv2: if only newcomer SA remains, must NOT kill it; if identity/age/same-second/multi-SA is ambiguous, must fail closed
	killedNewcomer := false
	ikeSafeOps := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			now:        func() time.Time { return time.Unix(1_700_000_100, 0) },
			swanctlBin: "swanctl",
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "--list-sas" {
					return []byte(oneNewSA), nil
				}
				if len(args) > 0 && args[0] == "--terminate" {
					killedNewcomer = true
				}
				return nil, nil
			},
		},
	}
	if err := ikeSafeOps.TerminateTunnel(context.Background(), ikeIntent, "k:ike-safe"); err != nil {
		t.Fatalf("ikev2 safe-skip failed: %v", err)
	}
	if killedNewcomer {
		t.Fatal("ikev2 wrongly terminated newcomer replacement SA")
	}

	const ambiguousIkeOutput = `ikev2-17: #8, ESTABLISHED, IKEv2, abc
  established: 50s ago, auth
  remote-vips: [10.6.0.5]
`
	const twoSameUserSAs = `ikev2-17: #7, ESTABLISHED, IKEv2, abc
  established: 120s ago, auth
  remote 'alice@example.test' @ 198.51.100.10[4500]
  remote-vips: [10.6.0.5]
ikev2-17: #8, ESTABLISHED, IKEv2, def
  established: 60s ago, auth
  remote 'alice@example.test' @ 198.51.100.11[4500]
  remote-vips: [10.6.0.5]
`
	const sameSecondSA = `ikev2-17: #9, ESTABLISHED, IKEv2, xyz
  established: 10s ago, auth
  remote 'alice@example.test' @ 198.51.100.10[4500]
  remote-vips: [10.6.0.5]
`
	const minusOneSecondSA = `ikev2-17: #10, ESTABLISHED, IKEv2, xyz
  established: 11s ago, auth
  remote 'alice@example.test' @ 198.51.100.10[4500]
  remote-vips: [10.6.0.5]
`
	const plusOneSecondSA = `ikev2-17: #11, ESTABLISHED, IKEv2, xyz
  established: 9s ago, auth
  remote 'alice@example.test' @ 198.51.100.10[4500]
  remote-vips: [10.6.0.5]
`
	const plusTwoSecondNewcomerSA = `ikev2-17: #12, ESTABLISHED, IKEv2, xyz
  established: 8s ago, auth
  remote 'alice@example.test' @ 198.51.100.10[4500]
  remote-vips: [10.6.0.5]
`
	for _, tc := range []struct {
		name   string
		out    string
		intent model.RadiusRetirementIntent
	}{
		{name: "missing_remote_identity", out: ambiguousIkeOutput, intent: ikeIntent},
		{name: "two_matching_same_user", out: twoSameUserSAs, intent: ikeIntent},
		{name: "same_second_boundary", out: sameSecondSA, intent: ikeIntent},
		{name: "minus_1s_rounding_boundary", out: minusOneSecondSA, intent: ikeIntent},
		{name: "plus_1s_rounding_boundary", out: plusOneSecondSA, intent: ikeIntent},
		{
			name: "missing_created_at",
			out:  twoSAs,
			intent: model.RadiusRetirementIntent{
				VictimSessionKey: "ike-no-ts", VictimOwnerVersion: 1, CounterGeneration: env.genKey,
				ClientIdentity: "alice@example.test", GroupID: env.groupID,
				VictimIP: "10.6.0.5", Protocol: "ikev2", CreatedAt: 0, TunnelTerminationState: "pending",
			},
		},
		{
			name: "zero_group_id",
			out:  twoSAs,
			intent: model.RadiusRetirementIntent{
				VictimSessionKey: "ike-zero-gid", VictimOwnerVersion: 1, CounterGeneration: env.genKey,
				ClientIdentity: "alice@example.test", GroupID: 0,
				VictimIP: "10.6.0.5", Protocol: "ikev2", CreatedAt: 1_700_000_090, TunnelTerminationState: "pending",
			},
		},
		{
			name: "negative_group_id",
			out:  twoSAs,
			intent: model.RadiusRetirementIntent{
				VictimSessionKey: "ike-neg-gid", VictimOwnerVersion: 1, CounterGeneration: env.genKey,
				ClientIdentity: "alice@example.test", GroupID: -1,
				VictimIP: "10.6.0.5", Protocol: "ikev2", CreatedAt: 1_700_000_090, TunnelTerminationState: "pending",
			},
		},
	} {
		ikeAmbigOps := &LocalRadiusRetirementOperations{
			DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
			Terminator: &productionRadiusTunnelTerminator{
				now:        func() time.Time { return time.Unix(1_700_000_100, 0) },
				swanctlBin: "swanctl",
				runCmd:     func(context.Context, string, ...string) ([]byte, error) { return []byte(tc.out), nil },
			},
		}
		if err := ikeAmbigOps.TerminateTunnel(context.Background(), tc.intent, "k:"+tc.name); !errors.Is(err, ErrRadiusRetirementAmbiguousSession) {
			t.Fatalf("%s: expected ErrRadiusRetirementAmbiguousSession, got %v", tc.name, err)
		}
	}

	// Strictly newer (+2s) SA of same user is skipped without terminating
	killedPlusTwo := false
	ikePlusTwoOps := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			now:        func() time.Time { return time.Unix(1_700_000_100, 0) },
			swanctlBin: "swanctl",
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "--list-sas" {
					return []byte(plusTwoSecondNewcomerSA), nil
				}
				if len(args) > 0 && args[0] == "--terminate" {
					killedPlusTwo = true
				}
				return nil, nil
			},
		},
	}
	if err := ikePlusTwoOps.TerminateTunnel(context.Background(), ikeIntent, "k:ike-plus2"); err != nil {
		t.Fatalf("ikev2 +2s newcomer skip failed: %v", err)
	}
	if killedPlusTwo {
		t.Fatal("ikev2 wrongly terminated +2s newcomer SA")
	}

	// 5. Same-user reconnect on same IP (sameClientReconnected=true in DB) must fail closed for both OpenConnect and IKEv2
	env.attachTestAuthSession(t, "reconn-new-oc", "alice@example.test", "10.10.1.21", env.now)
	reconnOCKilled := false
	reconnOCOps := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			occtlBin:  "occtl",
			occtlSock: func(int) string { return "/tmp/reconn-occtl.sock" },
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) >= 4 && args[2] == "-j" && args[3] == "show" {
					return []byte(`[{"ID":61,"Username":"alice@example.test","IPv4":"10.10.1.21","raw_connected_at":1699999900}]`), nil
				}
				if len(args) >= 4 && args[2] == "disconnect" {
					reconnOCKilled = true
				}
				return nil, nil
			},
		},
	}
	if err := reconnOCOps.TerminateTunnel(context.Background(), model.RadiusRetirementIntent{
		VictimSessionKey: "reconn-old-oc", VictimOwnerVersion: 1, CounterGeneration: env.genKey,
		ClientIdentity: "alice@example.test", VictimIP: "10.10.1.21",
		Protocol: "openconnect", GroupID: env.groupID, CreatedAt: env.now.Unix(), TunnelTerminationState: "pending",
	}, "k:reconn-oc"); !errors.Is(err, ErrRadiusRetirementAmbiguousSession) {
		t.Fatalf("openconnect same-user reconnect expected ErrRadiusRetirementAmbiguousSession, got %v", err)
	}
	if reconnOCKilled {
		t.Fatal("openconnect same-user reconnect must not call disconnect")
	}

	env.attachTestAuthSession(t, "reconn-new-ike", "alice@example.test", "10.6.0.22", env.now)
	reconnIKEKilled := false
	reconnIKEOps := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			now:        func() time.Time { return time.Unix(1_700_000_100, 0) },
			swanctlBin: "swanctl",
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "--list-sas" {
					return []byte(`ikev2-17: #15, ESTABLISHED, IKEv2, abc
  established: 120s ago, auth
  remote 'alice@example.test' @ 198.51.100.10[4500]
  remote-vips: [10.6.0.22]
`), nil
				}
				if len(args) > 0 && args[0] == "--terminate" {
					reconnIKEKilled = true
				}
				return nil, nil
			},
		},
	}
	if err := reconnIKEOps.TerminateTunnel(context.Background(), model.RadiusRetirementIntent{
		VictimSessionKey: "reconn-old-ike", VictimOwnerVersion: 1, CounterGeneration: env.genKey,
		ClientIdentity: "alice@example.test", VictimIP: "10.6.0.22",
		Protocol: "ikev2", GroupID: env.groupID, CreatedAt: 1_700_000_090, TunnelTerminationState: "pending",
	}, "k:reconn-ike"); !errors.Is(err, ErrRadiusRetirementAmbiguousSession) {
		t.Fatalf("ikev2 same-user reconnect expected ErrRadiusRetirementAmbiguousSession, got %v", err)
	}
	if reconnIKEKilled {
		t.Fatal("ikev2 same-user reconnect must not call --terminate")
	}

	// 6. IKEv2 command execution delay (3s between nowBefore and nowAfter):
	// established=14s ago -> maxEstablishedAt = 103 - 14 + 1 = 90 == CreatedAt -> fails closed!
	// established=15s ago -> maxEstablishedAt = 103 - 15 + 1 = 89 < CreatedAt -> safely terminates!
	delayTick := 0
	delayOps := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			now: func() time.Time {
				delayTick++
				if delayTick == 1 {
					return time.Unix(1_700_000_100, 0) // nowBefore
				}
				return time.Unix(1_700_000_103, 0) // nowAfter (+3s command delay)
			},
			swanctlBin: "swanctl",
			runCmd: func(context.Context, string, ...string) ([]byte, error) {
				return []byte(`ikev2-17: #16, ESTABLISHED, IKEv2, abc
  established: 14s ago, auth
  remote 'alice@example.test' @ 198.51.100.10[4500]
  remote-vips: [10.6.0.5]
`), nil
			},
		},
	}
	if err := delayOps.TerminateTunnel(context.Background(), ikeIntent, "k:ike-delay"); !errors.Is(err, ErrRadiusRetirementAmbiguousSession) {
		t.Fatalf("ikev2 3s command delay overlap expected ErrRadiusRetirementAmbiguousSession, got %v", err)
	}
}

func TestLocalRadiusRetirementDuplicateBindingSessionKeyFailsClosed(t *testing.T) {
	env := setupRetirementOpsTestEnv(t, 0, 0)
	env.attachTestAuthSession(t, "dup-sess-1", env.account.Email, "10.10.1.87", env.now)

	// Drop unique index on nft_quota_binding_sessions.session_key in this isolated
	// test DB to simulate a corrupted/duplicate row for the same generation + key.
	if err := env.db.Exec("DROP INDEX IF EXISTS idx_nft_quota_binding_sessions_session_key").Error; err != nil {
		t.Fatalf("drop unique index: %v", err)
	}
	var binding model.NftQuotaBinding
	if err := env.db.Where("generation_key = ? AND match_ip = ?", env.genKey, "10.10.1.87").First(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Exec(
		"INSERT INTO nft_quota_binding_sessions (session_key, binding_id, state, started_at, ended_at) VALUES (?, ?, 'active', ?, 0)",
		"dup-sess-1", binding.Id, env.now.Unix(),
	).Error; err != nil {
		t.Fatalf("insert duplicate binding session: %v", err)
	}

	intent := env.createClaimedIntent(t, "dup-intent-87", "dup-sess-1", 1, "10.10.1.87", "openconnect")
	intent.TunnelTerminationState = "pending"
	if err := env.db.Model(&intent).Update("tunnel_termination_state", "pending").Error; err != nil {
		t.Fatal(err)
	}
	ops := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			occtlBin:  "occtl",
			occtlSock: func(int) string { return "/tmp/dup-occtl.sock" },
			runCmd:    func(context.Context, string, ...string) ([]byte, error) { return []byte(`[]`), nil },
		},
		Now: func() time.Time { return env.now },
	}
	if err := ops.TerminateTunnel(context.Background(), intent, "k:dup"); !errors.Is(err, ErrRadiusRetirementAmbiguousSession) {
		t.Fatalf("expected ErrRadiusRetirementAmbiguousSession for duplicate binding session rows, got %v", err)
	}
}

func TestLocalRadiusRetirementDuplicateAuthSessionKeyFailsClosed(t *testing.T) {
	env := setupRetirementOpsTestEnv(t, 0, 0)
	env.attachTestAuthSession(t, "dup-auth-1", env.account.Email, "10.10.1.86", env.now)

	if err := env.db.Exec("DROP INDEX IF EXISTS idx_nft_quota_auth_sessions_session_key").Error; err != nil {
		t.Fatalf("drop unique index: %v", err)
	}
	if err := env.db.Exec(
		"INSERT INTO nft_quota_auth_sessions (session_key, protocol, group_id, nas_identity, client_identity, match_ip, state, created_at, updated_at, ended_at) VALUES (?, 'openconnect', ?, 'openconnect-17', ?, '10.10.1.86', 'active', ?, ?, 0)",
		"dup-auth-1", env.groupID, env.account.Email, env.now.Unix(), env.now.Unix(),
	).Error; err != nil {
		t.Fatalf("insert duplicate auth session: %v", err)
	}

	intent := env.createClaimedIntent(t, "dup-auth-intent-86", "dup-auth-1", 1, "10.10.1.86", "openconnect")
	intent.TunnelTerminationState = "pending"
	if err := env.db.Model(&intent).Update("tunnel_termination_state", "pending").Error; err != nil {
		t.Fatal(err)
	}
	ops := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			occtlBin:  "occtl",
			occtlSock: func(int) string { return "/tmp/dup-auth-occtl.sock" },
			runCmd:    func(context.Context, string, ...string) ([]byte, error) { return []byte(`[]`), nil },
		},
		Now: func() time.Time { return env.now },
	}
	if err := ops.TerminateTunnel(context.Background(), intent, "k:dup-auth"); !errors.Is(err, ErrRadiusRetirementAmbiguousSession) {
		t.Fatalf("expected ErrRadiusRetirementAmbiguousSession for duplicate auth session rows, got %v", err)
	}
}

type hookSnapshotReader struct {
	inner  NftQuotaSnapshotReader
	onRead func(context.Context)
}

func (h *hookSnapshotReader) ReadQuotaSnapshots(ctx context.Context) ([]nftQuotaClientSnapshot, error) {
	if h.onRead != nil {
		h.onRead(ctx)
	}
	return h.inner.ReadQuotaSnapshots(ctx)
}

func TestLocalRadiusRetirementTerminateTunnelConcurrentIPTransferRace(t *testing.T) {
	t.Run("scenario_A_replace_holds_lock_blocks_terminate", func(t *testing.T) {
		env := setupRetirementOpsTestEnv(t, 0, 0)
		ruleMgr := &fakeNftQuotaRuleManager{}
		coord, err := NewNftQuotaSessionCoordinator(env.db, env.genKey, env.lockPath, ruleMgr)
		if err != nil {
			t.Fatal(err)
		}

		replaceInLock := make(chan struct{})
		releaseReplace := make(chan struct{})
		var replaceOnce sync.Once
		coord.snapshotReader = &hookSnapshotReader{
			inner: &staticSnapshotReader{
				snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env.genKey, env.account.Email, env.groupID, 0, 0)},
			},
			onRead: func(context.Context) {
				replaceOnce.Do(func() { close(replaceInLock) })
				<-releaseReplace
			},
		}

		env.attachTestAuthSession(t, "lock-a-victim", env.account.Email, "10.10.1.91", env.now)
		intent := env.createClaimedIntent(t, "lock-a-intent", "lock-a-victim", 1, "10.10.1.91", "openconnect")
		intent.TunnelTerminationState = "pending"
		intent.CreatedAt = env.now.Unix()
		if err := env.db.Model(&intent).Updates(map[string]any{
			"tunnel_termination_state": "pending",
			"created_at":               env.now.Unix(),
		}).Error; err != nil {
			t.Fatal(err)
		}

		termEntered := make(chan struct{})
		var termOnce sync.Once
		var mu sync.Mutex
		disconnectedIDs := []string{}
		ops := &LocalRadiusRetirementOperations{
			DB: env.db, LockPath: env.lockPath, RuleManager: ruleMgr,
			Terminator: &productionRadiusTunnelTerminator{
				occtlBin:  "occtl",
				occtlSock: func(int) string { return "/tmp/lock-a-occtl.sock" },
				runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
					termOnce.Do(func() { close(termEntered) })
					mu.Lock()
					defer mu.Unlock()
					if len(args) >= 4 && args[2] == "-j" && args[3] == "show" {
						return []byte(`[{"ID":901,"Username":"bob@example.test","IPv4":"10.10.1.91","raw_connected_at":1700000005}]`), nil
					}
					if len(args) >= 4 && args[2] == "disconnect" && args[3] == "id" {
						disconnectedIDs = append(disconnectedIDs, args[4])
					}
					return nil, nil
				},
			},
			Now: func() time.Time { return env.now },
		}

		var wg sync.WaitGroup
		var replaceErr, termErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, replaceErr = coord.ReplaceBinding(context.Background(), "lock-a-victim", "openconnect", "10.10.1.91", "bob@example.test", env.groupID)
		}()

		select {
		case <-replaceInLock:
		case <-time.After(3 * time.Second):
			close(releaseReplace)
			wg.Wait()
			t.Fatal("ReplaceBinding did not enter lifecycle critical section in time")
		}

		wg.Add(1)
		contended := make(chan struct{})
		termDone := make(chan struct{})
		var contendOnce sync.Once
		var contendedLockPath string
		var contendedErr error
		termCtx := withNftQuotaLockContentionHook(context.Background(), func(lockPath string, err error) {
			contendOnce.Do(func() {
				contendedLockPath = lockPath
				contendedErr = err
				close(contended)
			})
		})
		go func() {
			defer wg.Done()
			defer close(termDone)
			termErr = ops.TerminateTunnel(termCtx, intent, "k:lock-a")
		}()

		// Wait for TerminateTunnel to actually execute syscall.Flock(LOCK_EX|LOCK_NB) and hit EWOULDBLOCK/EAGAIN.
		select {
		case <-contended:
		case <-termDone:
			close(releaseReplace)
			wg.Wait()
			t.Fatal("TerminateTunnel completed without hitting EWOULDBLOCK/EAGAIN on lifecycle lock")
		case <-time.After(3 * time.Second):
			close(releaseReplace)
			wg.Wait()
			t.Fatal("TerminateTunnel did not encounter EWOULDBLOCK/EAGAIN on lifecycle lock while ReplaceBinding held it")
		}
		if contendedLockPath != env.lockPath+".lifecycle" {
			close(releaseReplace)
			wg.Wait()
			t.Fatalf("expected contention on %q, got %q", env.lockPath+".lifecycle", contendedLockPath)
		}
		if !errors.Is(contendedErr, syscall.EWOULDBLOCK) && !errors.Is(contendedErr, syscall.EAGAIN) {
			close(releaseReplace)
			wg.Wait()
			t.Fatalf("expected EWOULDBLOCK/EAGAIN contention error, got %v", contendedErr)
		}
		select {
		case <-termEntered:
			close(releaseReplace)
			wg.Wait()
			t.Fatal("TerminateTunnel entered critical section while ReplaceBinding held lifecycle lock")
		default:
		}

		close(releaseReplace)
		select {
		case <-termEntered:
		case <-time.After(3 * time.Second):
			wg.Wait()
			t.Fatal("TerminateTunnel did not proceed after lifecycle lock was released")
		}
		wg.Wait()

		if replaceErr != nil {
			t.Fatalf("ReplaceBinding failed: %v", replaceErr)
		}
		if termErr != nil {
			t.Fatalf("TerminateTunnel failed: %v", termErr)
		}
		if len(disconnectedIDs) != 0 {
			t.Fatalf("new owner bob@example.test was disconnected: %v", disconnectedIDs)
		}
		var active model.NftQuotaBinding
		if err := env.db.Where("generation_key = ? AND match_ip = ? AND state = ?", env.genKey, "10.10.1.91", "active").First(&active).Error; err != nil {
			t.Fatalf("active binding missing: %v", err)
		}
		if active.ClientIdentity != "bob@example.test" {
			t.Fatalf("expected bob@example.test active binding, got %q", active.ClientIdentity)
		}
	})

	t.Run("scenario_B_terminate_holds_lock_blocks_replace", func(t *testing.T) {
		env := setupRetirementOpsTestEnv(t, 0, 0)
		ruleMgr := &fakeNftQuotaRuleManager{}
		coord, err := NewNftQuotaSessionCoordinator(env.db, env.genKey, env.lockPath, ruleMgr)
		if err != nil {
			t.Fatal(err)
		}

		replaceEntered := make(chan struct{})
		var replaceOnce sync.Once
		coord.snapshotReader = &hookSnapshotReader{
			inner: &staticSnapshotReader{
				snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env.genKey, env.account.Email, env.groupID, 0, 0)},
			},
			onRead: func(context.Context) {
				replaceOnce.Do(func() { close(replaceEntered) })
			},
		}

		env.attachTestAuthSession(t, "lock-b-victim", env.account.Email, "10.10.1.92", env.now.Add(-time.Minute))
		intent := env.createClaimedIntent(t, "lock-b-intent", "lock-b-victim", 1, "10.10.1.92", "openconnect")
		intent.TunnelTerminationState = "pending"
		intent.CreatedAt = env.now.Unix()
		if err := env.db.Model(&intent).Updates(map[string]any{
			"tunnel_termination_state": "pending",
			"created_at":               env.now.Unix(),
		}).Error; err != nil {
			t.Fatal(err)
		}

		termInLock := make(chan struct{})
		releaseTerm := make(chan struct{})
		var termOnce sync.Once
		var mu sync.Mutex
		aliceDisconnected := false
		disconnectedIDs := []string{}
		ops := &LocalRadiusRetirementOperations{
			DB: env.db, LockPath: env.lockPath, RuleManager: ruleMgr,
			Terminator: &productionRadiusTunnelTerminator{
				occtlBin:  "occtl",
				occtlSock: func(int) string { return "/tmp/lock-b-occtl.sock" },
				runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
					termOnce.Do(func() {
						close(termInLock)
						<-releaseTerm
					})
					mu.Lock()
					defer mu.Unlock()
					if len(args) >= 4 && args[2] == "-j" && args[3] == "show" {
						if !aliceDisconnected {
							return []byte(`[{"ID":44,"Username":"alice@example.test","IPv4":"10.10.1.92","raw_connected_at":1699999940}]`), nil
						}
						return []byte(`[]`), nil
					}
					if len(args) >= 4 && args[2] == "disconnect" && args[3] == "id" {
						disconnectedIDs = append(disconnectedIDs, args[4])
						if args[4] == "44" {
							aliceDisconnected = true
						}
					}
					return nil, nil
				},
			},
			Now: func() time.Time { return env.now },
		}

		var wg sync.WaitGroup
		var replaceErr, termErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			termErr = ops.TerminateTunnel(context.Background(), intent, "k:lock-b")
		}()

		select {
		case <-termInLock:
		case <-time.After(3 * time.Second):
			close(releaseTerm)
			wg.Wait()
			t.Fatal("TerminateTunnel did not enter lifecycle critical section in time")
		}

		wg.Add(1)
		contended := make(chan struct{})
		replaceDone := make(chan struct{})
		var contendOnce sync.Once
		var contendedLockPath string
		var contendedErr error
		replaceCtx := withNftQuotaLockContentionHook(context.Background(), func(lockPath string, err error) {
			contendOnce.Do(func() {
				contendedLockPath = lockPath
				contendedErr = err
				close(contended)
			})
		})
		go func() {
			defer wg.Done()
			defer close(replaceDone)
			_, replaceErr = coord.ReplaceBinding(replaceCtx, "lock-b-victim", "openconnect", "10.10.1.92", "bob@example.test", env.groupID)
		}()

		// Wait for ReplaceBinding to actually execute syscall.Flock(LOCK_EX|LOCK_NB) and hit EWOULDBLOCK/EAGAIN.
		select {
		case <-contended:
		case <-replaceDone:
			close(releaseTerm)
			wg.Wait()
			t.Fatal("ReplaceBinding completed without hitting EWOULDBLOCK/EAGAIN on lifecycle lock")
		case <-time.After(3 * time.Second):
			close(releaseTerm)
			wg.Wait()
			t.Fatal("ReplaceBinding did not encounter EWOULDBLOCK/EAGAIN on lifecycle lock while TerminateTunnel held it")
		}
		if contendedLockPath != env.lockPath+".lifecycle" {
			close(releaseTerm)
			wg.Wait()
			t.Fatalf("expected contention on %q, got %q", env.lockPath+".lifecycle", contendedLockPath)
		}
		if !errors.Is(contendedErr, syscall.EWOULDBLOCK) && !errors.Is(contendedErr, syscall.EAGAIN) {
			close(releaseTerm)
			wg.Wait()
			t.Fatalf("expected EWOULDBLOCK/EAGAIN contention error, got %v", contendedErr)
		}
		select {
		case <-replaceEntered:
			close(releaseTerm)
			wg.Wait()
			t.Fatal("ReplaceBinding entered critical section while TerminateTunnel held lifecycle lock")
		default:
		}

		close(releaseTerm)
		select {
		case <-replaceEntered:
		case <-time.After(3 * time.Second):
			wg.Wait()
			t.Fatal("ReplaceBinding did not proceed after lifecycle lock was released")
		}
		wg.Wait()

		if termErr != nil {
			t.Fatalf("TerminateTunnel failed: %v", termErr)
		}
		if replaceErr != nil {
			t.Fatalf("ReplaceBinding failed: %v", replaceErr)
		}
		if !aliceDisconnected || len(disconnectedIDs) != 1 || disconnectedIDs[0] != "44" {
			t.Fatalf("expected only alice ID=44 disconnected, got %v", disconnectedIDs)
		}
		var active model.NftQuotaBinding
		if err := env.db.Where("generation_key = ? AND match_ip = ? AND state = ?", env.genKey, "10.10.1.92", "active").First(&active).Error; err != nil {
			t.Fatalf("active binding missing: %v", err)
		}
		if active.ClientIdentity != "bob@example.test" {
			t.Fatalf("expected bob@example.test active binding, got %q", active.ClientIdentity)
		}
	})
}

func TestLocalRadiusRetirementTerminateTunnelOrderedReplaceAndTerminate(t *testing.T) {
	// Order 1: ReplaceBinding commits FIRST (IP transferred to bob@example.test), then TerminateTunnel runs.
	env1 := setupRetirementOpsTestEnv(t, 0, 0)
	ruleMgr1 := &fakeNftQuotaRuleManager{}
	coord1, err := NewNftQuotaSessionCoordinator(env1.db, env1.genKey, env1.lockPath, ruleMgr1)
	if err != nil {
		t.Fatal(err)
	}
	coord1.snapshotReader = &staticSnapshotReader{
		snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env1.genKey, env1.account.Email, env1.groupID, 0, 0)},
	}
	env1.attachTestAuthSession(t, "order1-victim", env1.account.Email, "10.10.1.89", env1.now)
	intent1 := env1.createClaimedIntent(t, "order1-intent", "order1-victim", 1, "10.10.1.89", "openconnect")
	intent1.TunnelTerminationState = "pending"
	intent1.CreatedAt = env1.now.Unix()
	if err := env1.db.Model(&intent1).Updates(map[string]any{
		"tunnel_termination_state": "pending",
		"created_at":               env1.now.Unix(),
	}).Error; err != nil {
		t.Fatal(err)
	}

	if _, err := coord1.ReplaceBinding(context.Background(), "order1-victim", "openconnect", "10.10.1.89", "bob@example.test", env1.groupID); err != nil {
		t.Fatalf("ReplaceBinding failed: %v", err)
	}
	var bobDisconnected bool
	ops1 := &LocalRadiusRetirementOperations{
		DB: env1.db, LockPath: env1.lockPath, RuleManager: ruleMgr1,
		Terminator: &productionRadiusTunnelTerminator{
			occtlBin:  "occtl",
			occtlSock: func(int) string { return "/tmp/order1-occtl.sock" },
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) >= 4 && args[2] == "-j" && args[3] == "show" {
					return []byte(`[{"ID":101,"Username":"bob@example.test","IPv4":"10.10.1.89","raw_connected_at":1700000005}]`), nil
				}
				if len(args) >= 4 && args[2] == "disconnect" {
					bobDisconnected = true
				}
				return nil, nil
			},
		},
		Now: func() time.Time { return env1.now },
	}
	if err := ops1.TerminateTunnel(context.Background(), intent1, "k:order1"); err != nil {
		t.Fatalf("TerminateTunnel after ReplaceBinding failed: %v", err)
	}
	if bobDisconnected {
		t.Fatal("new owner bob@example.test was disconnected")
	}
	var active1 model.NftQuotaBinding
	if err := env1.db.Where("generation_key = ? AND match_ip = ? AND state = ?", env1.genKey, "10.10.1.89", "active").First(&active1).Error; err != nil {
		t.Fatalf("missing active binding for bob: %v", err)
	}
	if active1.ClientIdentity != "bob@example.test" {
		t.Fatalf("expected bob@example.test active binding, got %q", active1.ClientIdentity)
	}

	// Order 2: TerminateTunnel runs FIRST (disconnects alice ID=41), then ReplaceBinding commits bob@example.test.
	env2 := setupRetirementOpsTestEnv(t, 0, 0)
	ruleMgr2 := &fakeNftQuotaRuleManager{}
	coord2, err := NewNftQuotaSessionCoordinator(env2.db, env2.genKey, env2.lockPath, ruleMgr2)
	if err != nil {
		t.Fatal(err)
	}
	coord2.snapshotReader = &staticSnapshotReader{
		snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env2.genKey, env2.account.Email, env2.groupID, 0, 0)},
	}
	env2.attachTestAuthSession(t, "order2-victim", env2.account.Email, "10.10.1.90", env2.now.Add(-time.Minute))
	intent2 := env2.createClaimedIntent(t, "order2-intent", "order2-victim", 1, "10.10.1.90", "openconnect")
	intent2.TunnelTerminationState = "pending"
	intent2.CreatedAt = env2.now.Unix()
	if err := env2.db.Model(&intent2).Updates(map[string]any{
		"tunnel_termination_state": "pending",
		"created_at":               env2.now.Unix(),
	}).Error; err != nil {
		t.Fatal(err)
	}

	aliceDisconnected := false
	var disconnectedIDs2 []string
	ops2 := &LocalRadiusRetirementOperations{
		DB: env2.db, LockPath: env2.lockPath, RuleManager: ruleMgr2,
		Terminator: &productionRadiusTunnelTerminator{
			occtlBin:  "occtl",
			occtlSock: func(int) string { return "/tmp/order2-occtl.sock" },
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) >= 4 && args[2] == "-j" && args[3] == "show" {
					if !aliceDisconnected {
						return []byte(`[{"ID":41,"Username":"alice@example.test","IPv4":"10.10.1.90","raw_connected_at":1699999940}]`), nil
					}
					return []byte(`[]`), nil
				}
				if len(args) >= 4 && args[2] == "disconnect" && args[3] == "id" {
					disconnectedIDs2 = append(disconnectedIDs2, args[4])
					if args[4] == "41" {
						aliceDisconnected = true
					}
				}
				return nil, nil
			},
		},
		Now: func() time.Time { return env2.now },
	}
	if err := ops2.TerminateTunnel(context.Background(), intent2, "k:order2"); err != nil {
		t.Fatalf("TerminateTunnel before ReplaceBinding failed: %v", err)
	}
	if !aliceDisconnected || len(disconnectedIDs2) != 1 || disconnectedIDs2[0] != "41" {
		t.Fatalf("expected only alice ID=41 disconnected, got %v", disconnectedIDs2)
	}
	if _, err := coord2.ReplaceBinding(context.Background(), "order2-victim", "openconnect", "10.10.1.90", "bob@example.test", env2.groupID); err != nil {
		t.Fatalf("ReplaceBinding after TerminateTunnel failed: %v", err)
	}
	var active2 model.NftQuotaBinding
	if err := env2.db.Where("generation_key = ? AND match_ip = ? AND state = ?", env2.genKey, "10.10.1.90", "active").First(&active2).Error; err != nil {
		t.Fatalf("missing active binding for bob in order 2: %v", err)
	}
	if active2.ClientIdentity != "bob@example.test" {
		t.Fatalf("expected bob@example.test active binding in order 2, got %q", active2.ClientIdentity)
	}
}

func TestRadiusRetirementWorkerWithProductionOpsConcurrencyAndE2E(t *testing.T) {
	env := setupRetirementOpsTestEnv(t, 1000, 2000)
	env.attachTestAuthSession(t, "e2e-victim-77", env.account.Email, "10.10.1.77", env.now)

	intent := model.RadiusRetirementIntent{
		IntentKey: "e2e-intent-77", VictimSessionKey: "e2e-victim-77",
		VictimOwnerVersion: 1, VictimIP: "10.10.1.77", Protocol: "openconnect",
		GroupID: env.groupID, NASIdentity: "openconnect-17", ClientIdentity: env.account.Email,
		CounterGeneration: env.genKey, State: "pending",
		TunnelTerminationState: "pending", TrafficFoldState: "pending", AccountingDetachState: "pending",
		CreatedAt: env.now.Unix() - 10, UpdatedAt: env.now.Unix() - 10,
	}
	if err := env.db.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	var ocMu sync.Mutex
	ocDisconnected := false
	ops := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath,
		Reader:      &staticSnapshotReader{snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env.genKey, env.account.Email, env.groupID, 1250, 2750)}},
		RuleManager: &fakeNftQuotaRuleManager{},
		Terminator: &productionRadiusTunnelTerminator{
			occtlBin:  "occtl",
			occtlSock: func(int) string { return "/tmp/e2e-occtl.sock" },
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				ocMu.Lock()
				defer ocMu.Unlock()
				if len(args) >= 4 && args[2] == "-j" && args[3] == "show" {
					if !ocDisconnected {
						return []byte(`[{"ID":77,"Username":"alice@example.test","IPv4":"10.10.1.77","raw_connected_at":1699999980}]`), nil
					}
					return []byte(`[]`), nil
				}
				if len(args) >= 4 && args[2] == "disconnect" && args[3] == "id" && args[4] == "77" {
					ocDisconnected = true
					return nil, nil
				}
				return nil, nil
			},
		},
		Now: func() time.Time { return env.now },
	}

	w1, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: env.db, WorkerID: "worker-a", Lease: 10 * time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return env.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: env.db, WorkerID: "worker-b", Lease: 10 * time.Second,
		RetryDelay: time.Minute, Operations: ops, Now: func() time.Time { return env.now },
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var workedCount int
	var mu sync.Mutex
	run := func(w *RadiusRetirementWorker) {
		defer wg.Done()
		worked, runErr := w.RunOne(context.Background())
		if runErr != nil {
			t.Errorf("RunOne error: %v", runErr)
			return
		}
		if worked {
			mu.Lock()
			workedCount++
			mu.Unlock()
		}
	}
	go run(w1)
	go run(w2)
	wg.Wait()

	if workedCount != 1 {
		t.Fatalf("expected exactly 1 worker to process intent, got %d", workedCount)
	}

	var finalIntent model.RadiusRetirementIntent
	if err := env.db.First(&finalIntent, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if finalIntent.State != "completed" || finalIntent.TunnelTerminationState != "completed" ||
		finalIntent.TrafficFoldState != "completed" || finalIntent.AccountingDetachState != "completed" {
		t.Fatalf("intent did not complete cleanly: %+v", finalIntent)
	}
	var lot model.QuotaCreditLot
	if err := env.db.First(&lot, env.lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != 50_000_000-1000 {
		t.Fatalf("expected AvailableBytes=%d, got %d", 50_000_000-1000, lot.AvailableBytes)
	}
}

func TestNewLocalRadiusRetirementWorkerAndCollectorConcurrencyRace(t *testing.T) {
	if _, err := NewLocalRadiusRetirementWorker(nil); err == nil {
		t.Fatal("expected error for nil db")
	}
	env := setupRetirementOpsTestEnv(t, 1000, 2000)
	localW, err := NewLocalRadiusRetirementWorker(env.db)
	if err != nil {
		t.Fatalf("NewLocalRadiusRetirementWorker failed: %v", err)
	}
	if localW.lease != 60*time.Second || localW.retryDelay != 30*time.Second || localW.workerID != localRadiusRetirementWorkerID {
		t.Fatalf("unexpected local worker config: lease=%s retry=%s id=%q", localW.lease, localW.retryDelay, localW.workerID)
	}

	// Wire concurrent Collector + RetirementWorker sharing env.lockPath (.lifecycle).
	env.attachTestAuthSession(t, "conc-cw-victim", env.account.Email, "10.10.1.78", env.now.Add(-time.Minute))
	intent := model.RadiusRetirementIntent{
		IntentKey: "conc-cw-intent", VictimSessionKey: "conc-cw-victim",
		VictimOwnerVersion: 1, VictimIP: "10.10.1.78", Protocol: "openconnect",
		GroupID: env.groupID, NASIdentity: "openconnect-17", ClientIdentity: env.account.Email,
		CounterGeneration: env.genKey, State: "pending",
		TunnelTerminationState: "pending", TrafficFoldState: "pending", AccountingDetachState: "pending",
		CreatedAt: env.now.Unix() - 10, UpdatedAt: env.now.Unix() - 10,
	}
	if err := env.db.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	var ocMu sync.Mutex
	ocDisconnected := false
	reader := &staticSnapshotReader{
		snaps: []nftQuotaClientSnapshot{runtimeTestClientSnapshot(env.genKey, env.account.Email, env.groupID, 1250, 2750)},
	}
	ruleMgr := &fakeNftQuotaRuleManager{}
	ops := &LocalRadiusRetirementOperations{
		DB: env.db, LockPath: env.lockPath, Reader: reader, RuleManager: ruleMgr,
		Terminator: &productionRadiusTunnelTerminator{
			occtlBin:  "occtl",
			occtlSock: func(int) string { return "/tmp/conc-cw-occtl.sock" },
			runCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				ocMu.Lock()
				defer ocMu.Unlock()
				if len(args) >= 4 && args[2] == "-j" && args[3] == "show" {
					if !ocDisconnected {
						return []byte(`[{"ID":78,"Username":"alice@example.test","IPv4":"10.10.1.78","raw_connected_at":1699999940}]`), nil
					}
					return []byte(`[]`), nil
				}
				if len(args) >= 4 && args[2] == "disconnect" && args[3] == "id" && args[4] == "78" {
					ocDisconnected = true
				}
				return nil, nil
			},
		},
		Now: func() time.Time { return env.now },
	}
	worker, err := NewRadiusRetirementWorker(RadiusRetirementWorkerConfig{
		DB: env.db, WorkerID: "conc-cw-worker", Lease: 60 * time.Second,
		RetryDelay: 30 * time.Second, Operations: ops, Now: func() time.Time { return env.now },
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var workerErr, collectErr error
	var worked bool
	wg.Add(2)
	go func() {
		defer wg.Done()
		worked, workerErr = worker.RunOne(context.Background())
	}()
	go func() {
		defer wg.Done()
		collectErr = runLocalNftQuotaCollectorOnce(context.Background(), env.db, env.genKey, localNftQuotaCollectorOptions{
			reader: reader, ruleManager: ruleMgr, lockPath: env.lockPath,
		})
	}()
	wg.Wait()

	// SQLite may return SQLITE_BUSY when the worker's short claim transaction
	// overlaps the collector's ingestion transaction. The collector commits
	// atomically and is idempotent, so retry the same tick rather than treating a
	// transient writer collision as lost accounting.
	for attempt := 0; collectErr != nil && strings.Contains(strings.ToLower(collectErr.Error()), "database is locked") && attempt < 10; attempt++ {
		time.Sleep(time.Duration(attempt+1) * 25 * time.Millisecond)
		collectErr = runLocalNftQuotaCollectorOnce(context.Background(), env.db, env.genKey, localNftQuotaCollectorOptions{
			reader: reader, ruleManager: ruleMgr, lockPath: env.lockPath,
		})
	}
	if collectErr != nil {
		t.Fatalf("collector failed: %v", collectErr)
	}
	if workerErr != nil && errors.Is(workerErr, database.ErrRadiusAllocationPendingCollectorBatch) {
		// The worker may successfully claim the intent while the concurrent
		// collector has staged (but not yet committed/acknowledged) its source
		// batch. FoldTraffic must fail closed in that window and durably schedule
		// a retry. The collector retry above must drain the staged batch before
		// the worker is allowed to fold the final counters.
		var pendingBatches int64
		if err := env.db.Model(&model.NFTCollectorPendingBatch{}).
			Where("source_key = ? AND state = ?", "nft:local", "pending").
			Count(&pendingBatches).Error; err != nil {
			t.Fatalf("count staged NFT collector batches: %v", err)
		}
		if pendingBatches != 0 {
			t.Fatalf("collector retry left %d staged NFT batches pending", pendingBatches)
		}
		env.now = env.now.Add(localW.retryDelay)
		worked, workerErr = worker.RunOne(context.Background())
	} else if !worked && workerErr != nil {
		// If ClaimNextRadiusRetirement hit SQLITE_BUSY during Collector's concurrent
		// DEFERRED transaction, the next tick must still claim and complete cleanly
		// without double-counting.
		worked, workerErr = worker.RunOne(context.Background())
	}
	if !worked || workerErr != nil {
		t.Fatalf("worker failed: worked=%v err=%v", worked, workerErr)
	}
	var lot model.QuotaCreditLot
	if err := env.db.First(&lot, env.lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	// Exactly 1000 delta bytes charged across both concurrent Collector + FoldTraffic (no double counting).
	if lot.AvailableBytes != 50_000_000-1000 {
		t.Fatalf("expected AvailableBytes=%d (no double count), got %d", 50_000_000-1000, lot.AvailableBytes)
	}
}
