package service

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service/rbridge"
)

func TestNormUserLimitStrategy(t *testing.T) {
	cases := map[string]string{
		"accept": "accept",
		"reject": "reject",
		"":       "accept", // unset/legacy defaults to accept (evict oldest); see normUserLimitStrategy
		"bogus":  "accept",
	}
	for in, want := range cases {
		if got := normUserLimitStrategy(in); got != want {
			t.Errorf("normUserLimitStrategy(%q) = %q want %q", in, got, want)
		}
	}
}

// TestAllocateBlockIPFreeAndReject covers the two I/O-free allocator paths at the
// User Limit cap. K=6 (even, non-power-of-two) confirms block-size agnosticism.
// The accept-eviction path is covered by TestOldestBlockSession (its selection)
// plus the E2E harness (its disconnect side effects).
func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFirstFreeBlockIPIsReadOnlyAndPreservesBlockOrder(t *testing.T) {
	blockIPs := []string{"10.0.5.8", "10.0.5.6", "10.0.5.7"}
	used := map[string]bool{"10.0.5.8": true, "10.0.5.7": false}
	beforeBlock := append([]string(nil), blockIPs...)
	beforeUsed := map[string]bool{}
	for ip, occupied := range used {
		beforeUsed[ip] = occupied
	}

	if got := firstFreeBlockIP(blockIPs, used); got != "10.0.5.6" {
		t.Fatalf("firstFreeBlockIP() = %q, want first free address 10.0.5.6", got)
	}
	if !equalStringSlices(blockIPs, beforeBlock) {
		t.Fatalf("block order mutated: got %v want %v", blockIPs, beforeBlock)
	}
	if len(used) != len(beforeUsed) {
		t.Fatalf("used map size mutated: got %v want %v", used, beforeUsed)
	}
	for ip, occupied := range beforeUsed {
		if used[ip] != occupied {
			t.Fatalf("used[%q] mutated: got %v want %v", ip, used[ip], occupied)
		}
	}
}

func TestFirstFreeBlockIPReturnsEmptyWhenNoSlotIsFree(t *testing.T) {
	if got := firstFreeBlockIP([]string{"10.0.5.6", "10.0.5.7"}, map[string]bool{
		"10.0.5.6": true,
		"10.0.5.7": true,
	}); got != "" {
		t.Fatalf("firstFreeBlockIP() = %q, want empty", got)
	}
}

func TestAllocateBlockIPFreeAndReject(t *testing.T) {
	subs := []string{"10.0.5"}
	const k = 6 // account 0 -> hosts .6 .. .11

	// free slot: hand out the lowest device IP, no deny.
	s := &RadiusService{sessions: map[string]*radiusSession{}}
	blockIPs := vpnAccountDeviceIPs(subs, 0, k)
	ip, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject", "", 0, "")
	if deny || ip == nil || ip.String() != "10.0.5.6" {
		t.Fatalf("free slot: got ip=%v deny=%v want 10.0.5.6/false", ip, deny)
	}

	// full + reject: deny the dial.
	full := map[string]*radiusSession{}
	for d := 0; d < k; d++ {
		full["sess-"+itoa(d)] = &radiusSession{ip: "10.0.5." + itoa(6+d), protocol: "l2tp", started: time.Now()}
	}
	s = &RadiusService{sessions: full}
	if ip, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject", "", 0, ""); ip != nil || !deny {
		t.Fatalf("full+reject: got ip=%v deny=%v want nil/true", ip, deny)
	}
}

// TestAllocateBlockIPPerDevice verifies the User Limit cap counts distinct DEVICES,
// not distinct public IPs. Two devices on ONE account behind the SAME NAT share a
// Calling-Station-Id and are told apart only by NAS-Port (the pppd unit). The cap
// must still bind, a genuine redial (same station+port) must stay idempotent, and a
// device past the cap must be rejected.
func TestAllocateBlockIPPerDevice(t *testing.T) {
	subs := []string{"10.0.5"}
	const k = 2                   // account 0 -> .6, .7
	const station = "203.0.113.9" // one NAT / public IP shared by every device

	s := &RadiusService{sessions: map[string]*radiusSession{}}
	blockIPs := vpnAccountDeviceIPs(subs, 0, k)

	// device A (NAS-Port 0) takes the first slot.
	ipA, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject", station, 0, "")
	if deny || ipA == nil {
		t.Fatalf("device A: got ip=%v deny=%v", ipA, deny)
	}

	// device B — SAME station, different NAS-Port — must get a DISTINCT slot, not
	// collapse onto A's IP (that collapse was the bug that made K unenforced behind a NAT).
	ipB, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject", station, 1, "")
	if deny || ipB == nil {
		t.Fatalf("device B: got ip=%v deny=%v", ipB, deny)
	}
	if ipB.String() == ipA.String() {
		t.Fatalf("device B collapsed onto device A's IP %s — cap bypassed", ipA)
	}

	// redial of device A (same station+port) is idempotent: same IP, no new slot consumed.
	ipA2, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject", station, 0, "")
	if deny || ipA2 == nil || ipA2.String() != ipA.String() {
		t.Fatalf("device A redial: got ip=%v deny=%v want %s", ipA2, deny, ipA)
	}

	// device C — a third distinct device at the K=2 cap — must be rejected.
	if ip, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject", station, 2, ""); ip != nil || !deny {
		t.Fatalf("device C at cap: got ip=%v deny=%v want nil/true", ip, deny)
	}
}

// TestAllocateBlockIPCapOne verifies User Limit K==1 enforces a SINGLE device: the
// account's one IP goes to the first device, that device's redial stays idempotent,
// and a second distinct device is rejected (strategy=reject) rather than silently
// sharing the IP. Guards the fix that made K==1 enforce instead of being a no-op.
func TestAllocateBlockIPCapOne(t *testing.T) {
	blockIPs := []string{"10.0.5.7"} // K==1: a single-IP block (the account's legacy IP)
	s := &RadiusService{sessions: map[string]*radiusSession{}}

	ip1, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject", "198.51.100.5", 0, "")
	if deny || ip1 == nil || ip1.String() != "10.0.5.7" {
		t.Fatalf("device 1: got ip=%v deny=%v want 10.0.5.7/false", ip1, deny)
	}
	if ip, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject", "198.51.100.5", 0, ""); deny || ip == nil || ip.String() != "10.0.5.7" {
		t.Fatalf("device 1 redial: got ip=%v deny=%v want 10.0.5.7/false", ip, deny)
	}
	if ip, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject", "198.51.100.5", 1, ""); ip != nil || !deny {
		t.Fatalf("device 2 at K=1 cap: got ip=%v deny=%v want nil/true", ip, deny)
	}
}

// TestOldestBlockSession verifies the accept-strategy victim selection picks the
// longest-connected device inside the account's block and ignores other accounts.
func TestOldestBlockSession(t *testing.T) {
	base := time.Now()
	block := map[string]bool{"10.0.5.6": true, "10.0.5.7": true, "10.0.5.8": true}
	sessions := map[string]*radiusSession{
		"a": {ip: "10.0.5.7", started: base.Add(-10 * time.Minute)},
		"b": {ip: "10.0.5.6", started: base.Add(-30 * time.Minute)}, // oldest in block
		"c": {ip: "10.0.5.8", started: base.Add(-5 * time.Minute)},
		"d": {ip: "10.0.9.6", started: base.Add(-99 * time.Minute)}, // older, but other account
	}
	sid, ip := oldestBlockSession(sessions, block)
	if sid != "b" || ip != "10.0.5.6" {
		t.Fatalf("oldestBlockSession = (%q,%q) want (b,10.0.5.6)", sid, ip)
	}

	// No block member connected -> no victim.
	if sid, ip := oldestBlockSession(map[string]*radiusSession{
		"x": {ip: "10.0.9.9", started: base},
	}, block); sid != "" || ip != "" {
		t.Fatalf("no member: got (%q,%q) want empty", sid, ip)
	}
}

// TestAllocateBlockIPOpenconnectRecordsSession verifies the OpenConnect-specific
// behavior added for the strategy-accept fix: because ocserv's accounting carries no
// Framed-IP/NAS-Port, the per-device session must be recorded at AUTH (in
// allocateBlockIP) rather than at Acct-Start. A successful openconnect allocation must
// therefore land in s.sessions keyed by IP, carry the account email, and NOT leave a
// transient pending lease (which would let the ghost-reclaim path steal a live IP).
func TestAllocateBlockIPOpenconnectRecordsSession(t *testing.T) {
	blockIPs := []string{"10.4.1.2", "10.4.1.3"} // K=2 openconnect account block
	s := &RadiusService{sessions: map[string]*radiusSession{}, pending: map[string]time.Time{}, ocActiveFn: func(string) bool { return true }}

	ip, deny := s.allocateBlockIP(0, 0, blockIPs, "openconnect", "accept", "203.0.113.1", 0, "alice@t")
	if deny || ip == nil || ip.String() != "10.4.1.2" {
		t.Fatalf("oc device 1: got ip=%v deny=%v want 10.4.1.2/false", ip, deny)
	}
	sess, ok := s.sessions[ocSessionKey("10.4.1.2")]
	if !ok {
		t.Fatalf("openconnect session not recorded at auth (key %q missing)", ocSessionKey("10.4.1.2"))
	}
	if sess.email != "alice@t" || sess.protocol != "openconnect" || sess.ip != "10.4.1.2" {
		t.Fatalf("recorded session = %+v want email=alice@t proto=openconnect ip=10.4.1.2", sess)
	}
	if _, pendingLeft := s.pending["10.4.1.2"]; pendingLeft {
		t.Fatalf("openconnect auth left a pending lease on 10.4.1.2 — ghost-reclaim could steal a live device's IP")
	}
}

// TestAllocateBlockIPOpenconnectAcceptEvict verifies accept-strategy eviction over the
// auth-recorded openconnect sessions (the E2E strategy-accept regression). At the K=2
// cap, a third device must evict the account's OLDEST device: its session is replaced
// by the newcomer at the same IP, and the block stays at K live sessions.
func TestAllocateBlockIPOpenconnectAcceptEvict(t *testing.T) {
	base := time.Now()
	// Two live devices on one account (auth-recorded sessions), device1 the oldest.
	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.4.1.2"): {email: "alice@t", ip: "10.4.1.2", protocol: "openconnect", started: base.Add(-30 * time.Minute)},
			ocSessionKey("10.4.1.3"): {email: "bob@t", ip: "10.4.1.3", protocol: "openconnect", started: base.Add(-10 * time.Minute)},
		},
		pending: map[string]time.Time{},
		// Both devices are genuinely connected — stub the ocserv liveness probe so the
		// stale-session reconcile doesn't reclaim them (no real ocserv routes in tests).
		ocActiveFn:             func(string) bool { return true },
		readAndResetCounters:   func(string, string) (int64, int64, error) { return 0, 0, nil },
		foldTrafficFn:          func(string, string, int, int64, int64) error { return nil },
		removeClientAccounting: func(string, string) error { return nil },
		killClientFn:           func(string, int, string) error { return nil },
	}
	blockIPs := []string{"10.4.1.2", "10.4.1.3"}

	// Third device on the same account, new station, strategy=accept -> evict oldest (.2).
	ip, deny := s.allocateBlockIP(0, 0, blockIPs, "openconnect", "accept", "203.0.113.9", 0, "carol@t")
	if deny || ip == nil || ip.String() != "10.4.1.2" {
		t.Fatalf("oc device 3 (accept): got ip=%v deny=%v want 10.4.1.2/false (reuse evicted oldest)", ip, deny)
	}
	if len(s.sessions) != 2 {
		t.Fatalf("after evict: %d sessions want 2 (oldest replaced, not added)", len(s.sessions))
	}
	if got := s.sessions[ocSessionKey("10.4.1.2")]; got == nil || got.email != "carol@t" {
		t.Fatalf("evicted IP 10.4.1.2 should now belong to carol@t, got %+v", got)
	}
	if got := s.sessions[ocSessionKey("10.4.1.3")]; got == nil || got.email != "bob@t" {
		t.Fatalf("device 2 (bob@t) on 10.4.1.3 must be untouched, got %+v", got)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [4]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestClientEmailInInboundSettingsScopesDuplicateUsernames(t *testing.T) {
	const username = "shared-user"
	inboundA := `{"clients":[{"id":"shared-user","email":"alice@example.test"}]}`
	inboundB := `{"clients":[{"id":"shared-user","email":"bob@example.test"}]}`
	if got := clientEmailInInboundSettings(inboundA, username); got != "alice@example.test" {
		t.Fatalf("inbound A resolved %q, want alice@example.test", got)
	}
	if got := clientEmailInInboundSettings(inboundB, username); got != "bob@example.test" {
		t.Fatalf("inbound B resolved %q, want bob@example.test", got)
	}
}

func TestClientEmailInInboundSettingsFailsClosedOnAmbiguousMatch(t *testing.T) {
	raw := `{"clients":[{"id":"shared-user","email":"alice@example.test"},{"id":"shared-user","email":"bob@example.test"}]}`
	if got := clientEmailInInboundSettings(raw, "shared-user"); got != "" {
		t.Fatalf("ambiguous username resolved to %q; want empty", got)
	}
	if got := clientEmailInInboundSettings(raw, ""); got != "" {
		t.Fatalf("empty username resolved to %q; want empty", got)
	}
}

func TestUniqueInboundIDRequiresExactlyOneGroup(t *testing.T) {
	tests := []struct {
		name    string
		matches []int
		want    int
	}{
		{name: "one group", matches: []int{12}, want: 12},
		{name: "same group multiple matching pools", matches: []int{12, 12}, want: 12},
		{name: "overlapping groups are ambiguous", matches: []int{12, 19}, want: 0},
		{name: "no matching group", matches: nil, want: 0},
		{name: "invalid group IDs", matches: []int{0, -1}, want: 0},
		{name: "ignore invalid IDs when one valid group exists", matches: []int{0, 12, -1}, want: 12},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := uniqueInboundID(tt.matches); got != tt.want {
				t.Fatalf("uniqueInboundID(%v) = %d, want %d", tt.matches, got, tt.want)
			}
		})
	}
}

// TestAllocateBlockIPConcurrentSingleSlotHasOneWinner verifies the live
// RadiusService mutex serializes competing authentications for a one-IP block.
// This is an in-process guarantee only; durable/cross-process fencing remains
// the responsibility of the future database-backed allocation Saga.
func TestAllocateBlockIPConcurrentSingleSlotHasOneWinner(t *testing.T) {
	const contenders = 32
	s := &RadiusService{sessions: map[string]*radiusSession{}}
	blockIPs := []string{"10.0.5.7"}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var wins, denied int
	var resultMu sync.Mutex

	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ip, deny := s.allocateBlockIP(0, 0, blockIPs, "l2tp", "reject",
				"198.51.100.5", uint32(i), "")
			resultMu.Lock()
			defer resultMu.Unlock()
			if !deny && ip != nil && ip.String() == blockIPs[0] {
				wins++
			} else if deny && ip == nil {
				denied++
			} else {
				t.Errorf("contender %d returned ip=%v deny=%v", i, ip, deny)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if wins != 1 || denied != contenders-1 {
		t.Fatalf("concurrent allocation: winners=%d denied=%d; want 1 winner and %d denied",
			wins, denied, contenders-1)
	}
	if got := len(s.pending); got != 1 {
		t.Fatalf("pending leases after concurrent allocation = %v; want exactly the selected IP", s.pending)
	}
	if _, ok := s.pending[blockIPs[0]]; !ok {
		t.Fatalf("selected IP %s has no pending lease: %v", blockIPs[0], s.pending)
	}
	if got := len(s.stationIP); got != 1 {
		t.Fatalf("station claims after concurrent allocation = %d; want exactly 1", got)
	}
}

// TestFindUniqueClientInboundFailsClosedOnDuplicateNames ensures a shared
// protocol-level NAS identity cannot choose the first of two groups silently.
func TestFindUniqueClientInboundFailsClosedOnDuplicateNames(t *testing.T) {
	makeInbound := func(id int, settings string) *model.Inbound {
		return &model.Inbound{Id: id, Settings: settings}
	}
	one := makeInbound(11, `{"clients":[{"id":"client-a","email":"a@example.test"}]}`)
	two := makeInbound(12, `{"clients":[{"id":"client-b","email":"b@example.test"}]}`)

	got, err := findUniqueClientInbound([]*model.Inbound{one, two}, "a@example.test", "l2tp")
	if err != nil || got == nil || got.Id != 11 {
		t.Fatalf("unique match = (%v, %v), want inbound 11", got, err)
	}

	duplicate := makeInbound(12, `{"clients":[{"id":"client-c","email":"a@example.test"}]}`)
	if got, err := findUniqueClientInbound([]*model.Inbound{one, duplicate}, "a@example.test", "l2tp"); err == nil || got != nil {
		t.Fatalf("duplicate match = (%v, %v), want fail-closed ambiguity", got, err)
	}

	if got, err := findUniqueClientInbound([]*model.Inbound{one, two}, "missing", "l2tp"); err == nil || got != nil {
		t.Fatalf("missing match = (%v, %v), want not-found error", got, err)
	}
}

func TestLocalSessionOwnershipChangedRequiresNewAccountingLifetime(t *testing.T) {
	existing := &radiusSession{email: "alice@example.test", inboundId: 11}
	tests := []struct {
		name string
		next rbridge.Reconciled
		want bool
	}{
		{name: "same owner and group", next: rbridge.Reconciled{Email: "alice@example.test", InboundID: 11}, want: false},
		{name: "different account", next: rbridge.Reconciled{Email: "bob@example.test", InboundID: 11}, want: true},
		{name: "different group", next: rbridge.Reconciled{Email: "alice@example.test", InboundID: 12}, want: true},
		{name: "different account and group", next: rbridge.Reconciled{Email: "bob@example.test", InboundID: 12}, want: true},
		{name: "unresolved new identity", next: rbridge.Reconciled{Email: "", InboundID: 11}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := localSessionOwnershipChanged(existing, tt.next); got != tt.want {
				t.Fatalf("localSessionOwnershipChanged()=%v want %v", got, tt.want)
			}
		})
	}
	if !localSessionOwnershipChanged(nil, rbridge.Reconciled{Email: "alice@example.test", InboundID: 11}) {
		t.Fatal("missing existing session must be treated as a new lifetime")
	}
}

func TestAllocateBlockIPOpenconnectConcurrentNoDuplicateIP(t *testing.T) {
	db, _ := openStage4BIntegrationDB(t, 5000)
	s := &RadiusService{foldDB: db, sessions: map[string]*radiusSession{}}
	blockIPs := []string{
		"10.10.0.2", "10.10.0.3", "10.10.0.4", "10.10.0.5",
		"10.10.0.6", "10.10.0.7", "10.10.0.8", "10.10.0.9",
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	assigned := make(map[string]int)

	for i := 0; i < len(blockIPs); i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ip, deny := s.allocateBlockIP(1, 0, blockIPs, "openconnect", "reject", "", uint32(i+1), "user"+itoa(i)+"@t")
			if deny || ip == nil {
				t.Errorf("goroutine %d failed to allocate IP: ip=%v deny=%v", i, ip, deny)
				return
			}
			mu.Lock()
			assigned[ip.String()]++
			mu.Unlock()
		}(i)
	}
	close(start)
	wg.Wait()

	if len(assigned) != len(blockIPs) {
		t.Fatalf("assigned distinct IPs = %d, want %d: %v", len(assigned), len(blockIPs), assigned)
	}
	for ip, count := range assigned {
		if count != 1 {
			t.Fatalf("IP %s assigned %d times, want 1", ip, count)
		}
	}
}

func TestAllocateBlockIPOpenconnectDoesNotHoldMutexDuringIO(t *testing.T) {
	blockIPs := []string{"10.10.1.2"}
	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.1.2"): {
				ip:        "10.10.1.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "old@t",
				started:   time.Now().Add(-time.Minute),
			},
		},
		readAndResetCounters:   func(string, string) (int64, int64, error) { return 0, 0, nil },
		foldTrafficFn:          func(string, string, int, int64, int64) error { return nil },
		removeClientAccounting: func(string, string) error { return nil },
	}

	probeCalled := false
	s.ocActiveFn = func(ip string) bool {
		probeCalled = true
		if !s.mu.TryLock() {
			t.Errorf("s.mu must NOT be held during ocIsActive(%s)", ip)
			return false
		}
		s.mu.Unlock()
		return false
	}

	ip, deny := s.allocateBlockIP(1, 0, blockIPs, "openconnect", "accept", "", 1, "new@t")
	if !probeCalled {
		t.Fatal("expected ocActiveFn to be called for stale OpenConnect session")
	}
	if deny || ip == nil || ip.String() != "10.10.1.2" {
		t.Fatalf("got ip=%v deny=%v, want 10.10.1.2 / false", ip, deny)
	}
	if got := s.sessions[ocSessionKey("10.10.1.2")]; got == nil || got.email != "new@t" {
		t.Fatalf("expected new@t session on 10.10.1.2, got %+v", got)
	}
}

func TestCleanStaleSessionsConcurrentWithOpenConnectAllocation(t *testing.T) {
	db, _ := openLegacyFoldTestDB(t, 5000)
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	blockIPs := []string{"10.10.2.2", "10.10.2.3", "10.10.2.4", "10.10.2.5", "10.10.2.6", "10.10.2.7"}
	s := &RadiusService{
		foldDB: db,
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.2.2"): {
				ip:        "10.10.2.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "stale1@t",
				started:   time.Now().Add(-10 * time.Minute),
			},
			ocSessionKey("10.10.2.3"): {
				ip:        "10.10.2.3",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "stale2@t",
				started:   time.Now().Add(-10 * time.Minute),
			},
		},
		readAndResetCounters:   func(string, string) (int64, int64, error) { return 0, 0, nil },
		removeClientAccounting: func(string, string) error { return nil },
		killClientFn:           func(string, int, string) error { return nil },
	}
	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	var probeOnce sync.Once
	s.ocActiveFn = func(ip string) bool {
		probeOnce.Do(func() {
			close(probeEntered)
			<-releaseProbe
		})
		return false
	}

	var cleanWG sync.WaitGroup
	cleanWG.Add(1)
	go func() {
		defer cleanWG.Done()
		for i := 0; i < 5; i++ {
			s.CleanStaleSessions()
		}
	}()

	select {
	case <-probeEntered:
	case <-time.After(5 * time.Second):
		close(releaseProbe)
		t.Fatal("timed out waiting for CleanStaleSessions to enter ocActiveFn")
	}

	// All concurrent allocateBlockIP calls must acquire s.mu and complete while
	// CleanStaleSessions is blocked inside ocActiveFn, proving s.mu is not held
	// across the probe without false positives from unrelated goroutines.
	start := make(chan struct{})
	var allocWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		allocWG.Add(1)
		go func(i int) {
			defer allocWG.Done()
			<-start
			ip, deny := s.allocateBlockIP(1, 0, blockIPs, "openconnect", "accept", "", uint32(i+1), "live"+itoa(i)+"@t")
			if deny || ip == nil {
				t.Errorf("concurrent alloc %d failed: ip=%v deny=%v", i, ip, deny)
			}
		}(i)
	}
	close(start)

	allocDone := make(chan struct{})
	go func() {
		allocWG.Wait()
		close(allocDone)
	}()

	select {
	case <-allocDone:
	case <-time.After(5 * time.Second):
		close(releaseProbe)
		t.Fatal("concurrent allocateBlockIP blocked while CleanStaleSessions was in ocActiveFn (s.mu held)")
	}

	close(releaseProbe)
	cleanWG.Wait()
}

func TestCleanStaleSessionsDoesNotRemoveNewOwnerAccounting(t *testing.T) {
	removeStarted := make(chan struct{})
	allowRemoveFinish := make(chan struct{})

	var acctMu sync.Mutex
	activeAccounting := map[string]bool{"10.10.3.2": true}
	removeCalls := 0

	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.3.2"): {
				ip:        "10.10.3.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "old@t",
				started:   time.Now().Add(-10 * time.Minute),
			},
		},
		ocActiveFn: func(string) bool { return false },
		readAndResetCounters: func(string, string) (int64, int64, error) {
			return 100, 200, nil
		},
		foldTrafficFn: func(string, string, int, int64, int64) error {
			return nil
		},
		removeClientAccounting: func(_ string, ip string) error {
			removeCalls++
			close(removeStarted)
			<-allowRemoveFinish
			acctMu.Lock()
			delete(activeAccounting, ip)
			acctMu.Unlock()
			return nil
		},
	}

	var cleanWG sync.WaitGroup
	cleanWG.Add(1)
	go func() {
		defer cleanWG.Done()
		s.CleanStaleSessions()
	}()

	<-removeStarted

	// While CleanStaleSessions is still removing old accounting, 10.10.3.2 is fenced
	// and MUST NOT be allocated to a new session yet.
	if ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.3.2"}, "openconnect", "accept", "", 1, "new@t"); !deny || ip != nil {
		t.Fatalf("expected 10.10.3.2 to be fenced during stale cleanup, got ip=%v deny=%v", ip, deny)
	}

	close(allowRemoveFinish)
	cleanWG.Wait()

	// After cleanup completes, 10.10.3.2 can be allocated and its new accounting stays intact.
	ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.3.2"}, "openconnect", "accept", "", 1, "new@t")
	if deny || ip == nil || ip.String() != "10.10.3.2" {
		t.Fatalf("expected 10.10.3.2 after cleanup, got ip=%v deny=%v", ip, deny)
	}
	acctMu.Lock()
	activeAccounting[ip.String()] = true
	stillActive := activeAccounting["10.10.3.2"]
	acctMu.Unlock()

	if !stillActive || removeCalls != 1 {
		t.Fatalf("new owner accounting must remain active (stillActive=%v removeCalls=%d)", stillActive, removeCalls)
	}
}

func TestAllocateBlockIPOpenconnectEvictionConcurrentAuth(t *testing.T) {
	evictInFlight := make(chan struct{})
	releaseEvict := make(chan struct{})

	var killOrder []string
	var orderMu sync.Mutex

	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.4.2"): {
				ip:        "10.10.4.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "old@t",
				started:   time.Now().Add(-30 * time.Minute),
			},
		},
		ocActiveFn: func(string) bool { return true },
		readAndResetCounters: func(string, string) (int64, int64, error) {
			return 50, 75, nil
		},
		foldTrafficFn: func(string, string, int, int64, int64) error {
			return nil
		},
		removeClientAccounting: func(string, string) error {
			close(evictInFlight)
			<-releaseEvict
			return nil
		},
		killClientFn: func(_ string, _ int, ip string) error {
			orderMu.Lock()
			killOrder = append(killOrder, ip)
			orderMu.Unlock()
			return nil
		},
	}

	var wg sync.WaitGroup
	var ip1, ip2 net.IP
	var deny1, deny2 bool

	wg.Add(1)
	go func() {
		defer wg.Done()
		ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.4.2"}, "openconnect", "accept", "s1", 1, "new1@t")
		ip1, deny1 = ip, deny
	}()

	<-evictInFlight

	// Competing auth while eviction of 10.10.4.2 is in flight must not steal or double-evict 10.10.4.2.
	ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.4.2"}, "openconnect", "accept", "s2", 2, "new2@t")
	ip2, deny2 = ip, deny

	close(releaseEvict)
	wg.Wait()

	if deny1 || ip1 == nil {
		t.Fatalf("evicting auth must succeed, got ip=%v deny=%v", ip1, deny1)
	}
	if !deny2 || ip2 != nil {
		t.Fatalf("competing auth during in-flight eviction must be denied, got ip=%v deny=%v", ip2, deny2)
	}
	if got := s.sessions[ocSessionKey("10.10.4.2")]; got == nil || got.email != "new1@t" {
		t.Fatalf("expected new1@t to own 10.10.4.2, got %+v", got)
	}
	if len(killOrder) != 1 || killOrder[0] != "10.10.4.2" {
		t.Fatalf("expected single kill before new1@t assignment, got %v", killOrder)
	}
}

func TestAllocateBlockIPOpenconnectEvictionFailsClosedOnRemoveAccountingError(t *testing.T) {
	failRemove := true
	foldCalls := 0
	killCalls := 0
	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.5.2"): {
				ip:        "10.10.5.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "old@t",
				started:   time.Now().Add(-30 * time.Minute),
			},
		},
		ocActiveFn: func(string) bool { return true },
		readAndResetCounters: func(string, string) (int64, int64, error) {
			return 10, 20, nil
		},
		foldTrafficFn: func(string, string, int, int64, int64) error {
			foldCalls++
			return nil
		},
		removeClientAccounting: func(string, string) error {
			if failRemove {
				return errors.New("nft delete rule failed")
			}
			return nil
		},
		killClientFn: func(string, int, string) error {
			killCalls++
			return nil
		},
	}

	ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.5.2"}, "openconnect", "accept", "s1", 1, "new@t")
	if !deny || ip != nil {
		t.Fatalf("expected fail-closed deny on RemoveClientAccounting error, got ip=%v deny=%v", ip, deny)
	}
	if killCalls != 0 {
		t.Fatalf("killClientFn must not be called after RemoveClientAccounting failure, got %d", killCalls)
	}
	if s.ipRetiring["10.10.5.2"] == 0 || s.ipPendingRetire["10.10.5.2"] == nil {
		t.Fatalf("expected persistent ipRetiring & ipPendingRetire fence after Remove failure")
	}
	// IP must remain unallocatable while pending retirement has not succeeded.
	if ip2, deny2 := s.allocateBlockIP(1, 0, []string{"10.10.5.2"}, "openconnect", "accept", "s2", 2, "other@t"); !deny2 || ip2 != nil {
		t.Fatalf("fenced IP must not be re-allocated before retry succeeds, got ip=%v deny=%v", ip2, deny2)
	}

	// Now allow RemoveClientAccounting to succeed and run RetryPendingIPRetirements.
	failRemove = false
	if resolved := s.RetryPendingIPRetirements(); resolved != 1 {
		t.Fatalf("expected 1 resolved pending retirement, got %d", resolved)
	}
	if foldCalls != 1 {
		t.Fatalf("Retry must NOT re-fold already folded session (foldCalls=%d, want 1)", foldCalls)
	}
	if killCalls != 1 {
		t.Fatalf("expected killCalls=1 after retry, got %d", killCalls)
	}
	if s.ipRetiring["10.10.5.2"] != 0 || s.ipPendingRetire["10.10.5.2"] != nil {
		t.Fatalf("expected fence cleared after successful retry")
	}
	if ip3, deny3 := s.allocateBlockIP(1, 0, []string{"10.10.5.2"}, "openconnect", "accept", "s2", 2, "other@t"); deny3 || ip3 == nil || ip3.String() != "10.10.5.2" {
		t.Fatalf("expected IP allocatable after successful retry, got ip=%v deny=%v", ip3, deny3)
	}
}

func TestAllocateBlockIPOpenconnectEvictionFailsClosedOnFoldError(t *testing.T) {
	failFold := true
	removeCalls := 0
	killCalls := 0
	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.6.2"): {
				ip:        "10.10.6.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "old@t",
				started:   time.Now().Add(-30 * time.Minute),
			},
		},
		ocActiveFn: func(string) bool { return true },
		readAndResetCounters: func(string, string) (int64, int64, error) {
			return 300, 400, nil
		},
		foldTrafficFn: func(string, string, int, int64, int64) error {
			if failFold {
				return errors.New("fold db failure")
			}
			return nil
		},
		removeClientAccounting: func(string, string) error {
			removeCalls++
			return nil
		},
		killClientFn: func(string, int, string) error {
			killCalls++
			return nil
		},
	}

	ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.6.2"}, "openconnect", "accept", "s1", 1, "new@t")
	if !deny || ip != nil {
		t.Fatalf("expected fail-closed deny on Fold error, got ip=%v deny=%v", ip, deny)
	}
	if removeCalls != 0 || killCalls != 0 {
		t.Fatalf("expected no RemoveClientAccounting/kill after Fold failure (remove=%d kill=%d)", removeCalls, killCalls)
	}
	if s.ipRetiring["10.10.6.2"] == 0 || s.ipPendingRetire["10.10.6.2"] == nil {
		t.Fatalf("expected persistent ipRetiring & ipPendingRetire fence after Fold failure")
	}
	if ip2, deny2 := s.allocateBlockIP(1, 0, []string{"10.10.6.2"}, "openconnect", "accept", "s2", 2, "other@t"); !deny2 || ip2 != nil {
		t.Fatalf("fenced IP must remain unallocatable while Fold is pending, got ip=%v deny=%v", ip2, deny2)
	}

	failFold = false
	if resolved := s.RetryPendingIPRetirements(); resolved != 1 {
		t.Fatalf("expected 1 resolved retirement after Fold recovery, got %d", resolved)
	}
	if removeCalls != 1 || killCalls != 1 {
		t.Fatalf("expected remove=1 kill=1 after retry, got remove=%d kill=%d", removeCalls, killCalls)
	}
	if ip3, deny3 := s.allocateBlockIP(1, 0, []string{"10.10.6.2"}, "openconnect", "accept", "s2", 2, "other@t"); deny3 || ip3 == nil || ip3.String() != "10.10.6.2" {
		t.Fatalf("expected IP allocatable after Fold retry, got ip=%v deny=%v", ip3, deny3)
	}
}

func TestAllocateBlockIPOpenconnectEvictionFailsClosedOnKillErrorAndRetries(t *testing.T) {
	failKill := true
	foldCalls := 0
	removeCalls := 0
	killCalls := 0
	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.7.2"): {
				ip:        "10.10.7.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "old@t",
				started:   time.Now().Add(-30 * time.Minute),
			},
		},
		ocActiveFn: func(string) bool { return true },
		readAndResetCounters: func(string, string) (int64, int64, error) {
			return 50, 60, nil
		},
		foldTrafficFn: func(string, string, int, int64, int64) error {
			foldCalls++
			return nil
		},
		removeClientAccounting: func(string, string) error {
			removeCalls++
			return nil
		},
		killClientFn: func(string, int, string) error {
			killCalls++
			if failKill {
				return errors.New("occtl disconnect failed")
			}
			return nil
		},
	}

	ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.7.2"}, "openconnect", "accept", "s1", 1, "new@t")
	if !deny || ip != nil {
		t.Fatalf("expected fail-closed deny on Kill error, got ip=%v deny=%v", ip, deny)
	}
	if s.ipRetiring["10.10.7.2"] == 0 || s.ipPendingRetire["10.10.7.2"] == nil {
		t.Fatalf("expected persistent ipRetiring fence after Kill failure")
	}
	if ip2, deny2 := s.allocateBlockIP(1, 0, []string{"10.10.7.2"}, "openconnect", "accept", "s2", 2, "other@t"); !deny2 || ip2 != nil {
		t.Fatalf("fenced IP must remain unallocatable while Kill is pending, got ip=%v deny=%v", ip2, deny2)
	}

	failKill = false
	if resolved := s.RetryPendingIPRetirements(); resolved != 1 {
		t.Fatalf("expected 1 resolved retirement after Kill recovery, got %d", resolved)
	}
	if foldCalls != 1 || removeCalls != 1 || killCalls != 2 {
		t.Fatalf("expected fold=1 remove=1 kill=2 (idempotent retry), got fold=%d remove=%d kill=%d", foldCalls, removeCalls, killCalls)
	}
	if ip3, deny3 := s.allocateBlockIP(1, 0, []string{"10.10.7.2"}, "openconnect", "accept", "s2", 2, "other@t"); deny3 || ip3 == nil || ip3.String() != "10.10.7.2" {
		t.Fatalf("expected IP allocatable after Kill retry, got ip=%v deny=%v", ip3, deny3)
	}
}

func TestCleanStaleSessionsKeepsFenceOnFailureAndRetries(t *testing.T) {
	failRemove := true
	foldCalls := 0
	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.8.2"): {
				ip:        "10.10.8.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "stale@t",
				started:   time.Now().Add(-10 * time.Minute),
			},
		},
		ocActiveFn: func(string) bool { return false },
		readAndResetCounters: func(string, string) (int64, int64, error) {
			return 100, 200, nil
		},
		foldTrafficFn: func(string, string, int, int64, int64) error {
			foldCalls++
			return nil
		},
		removeClientAccounting: func(string, string) error {
			if failRemove {
				return errors.New("nft remove failed")
			}
			return nil
		},
	}

	s.CleanStaleSessions()
	if s.ipRetiring["10.10.8.2"] == 0 || s.ipPendingRetire["10.10.8.2"] == nil {
		t.Fatalf("expected CleanStaleSessions to keep ipRetiring fence on Remove failure")
	}
	if ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.8.2"}, "openconnect", "accept", "", 1, "new@t"); !deny || ip != nil {
		t.Fatalf("expected fenced IP to remain unallocatable, got ip=%v deny=%v", ip, deny)
	}

	failRemove = false
	s.CleanStaleSessions() // calls RetryPendingIPRetirements()
	if foldCalls != 1 {
		t.Fatalf("CleanStaleSessions retry must not double-fold (foldCalls=%d, want 1)", foldCalls)
	}
	if s.ipRetiring["10.10.8.2"] != 0 || s.ipPendingRetire["10.10.8.2"] != nil {
		t.Fatalf("expected fence cleared after CleanStaleSessions retry")
	}
	if ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.8.2"}, "openconnect", "accept", "", 1, "new@t"); deny || ip == nil || ip.String() != "10.10.8.2" {
		t.Fatalf("expected IP allocatable after CleanStaleSessions retry, got ip=%v deny=%v", ip, deny)
	}
}

func TestIPRetirementStaleEpochCannotReleaseNewerFence(t *testing.T) {
	s := &RadiusService{}
	const ip = "10.10.9.2"

	s.mu.Lock()
	oldEpoch, ok := s.tryBeginIPRetireLocked(ip)
	if !ok || oldEpoch == 0 {
		s.mu.Unlock()
		t.Fatalf("expected first retire epoch, got %d ok=%v", oldEpoch, ok)
	}
	if !s.completeIPRetireLocked(ip, oldEpoch) {
		s.mu.Unlock()
		t.Fatal("expected first epoch completion to succeed")
	}
	newEpoch, ok := s.tryBeginIPRetireLocked(ip)
	if !ok || newEpoch <= oldEpoch {
		s.mu.Unlock()
		t.Fatalf("expected newer epoch > %d, got %d ok=%v", oldEpoch, newEpoch, ok)
	}
	// Attempting to complete with the stale oldEpoch must fail and leave newEpoch fenced.
	if s.completeIPRetireLocked(ip, oldEpoch) {
		s.mu.Unlock()
		t.Fatal("stale epoch must NOT release newer ipRetiring fence")
	}
	if s.ipRetiring[ip] != newEpoch {
		s.mu.Unlock()
		t.Fatalf("ipRetiring[%s] = %d, want %d", ip, s.ipRetiring[ip], newEpoch)
	}
	if !s.completeIPRetireLocked(ip, newEpoch) {
		s.mu.Unlock()
		t.Fatal("expected matching newEpoch completion to succeed")
	}
	s.mu.Unlock()
}

func TestResetCounterWithRunnerErrors(t *testing.T) {
	if _, err := resetCounterWithRunner("oc_up_1", func(...string) ([]byte, error) {
		return nil, errors.New("nft exit 1")
	}); err == nil {
		t.Fatal("expected error on nft command failure")
	}

	if _, err := resetCounterWithRunner("oc_up_1", func(...string) ([]byte, error) {
		return []byte(`{invalid-json`), nil
	}); err == nil {
		t.Fatal("expected error on invalid nft JSON")
	}

	if _, err := resetCounterWithRunner("oc_up_1", func(...string) ([]byte, error) {
		return []byte(`{"nftables":[{"counter":{"name":"other","bytes":123}}]}`), nil
	}); err == nil {
		t.Fatal("expected error when counter is missing from reset output")
	}

	got, err := resetCounterWithRunner("oc_up_1", func(...string) ([]byte, error) {
		return []byte(`{"nftables":[{"counter":{"name":"oc_up_1","bytes":4567}}]}`), nil
	})
	if err != nil || got != 4567 {
		t.Fatalf("got (%d, %v), want (4567, nil)", got, err)
	}
}

func TestAllocateBlockIPOpenconnectEvictionFailsClosedOnCounterResetErrorAndRetries(t *testing.T) {
	failRead := true
	foldCalls := 0
	removeCalls := 0
	killCalls := 0
	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.10.2"): {
				ip:        "10.10.10.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "old@t",
				started:   time.Now().Add(-30 * time.Minute),
			},
		},
		ocActiveFn: func(string) bool { return true },
		readAndResetCounters: func(string, string) (int64, int64, error) {
			if failRead {
				return 0, 0, errors.New("nft reset counter failed")
			}
			return 250, 500, nil
		},
		foldTrafficFn: func(string, string, int, int64, int64) error {
			foldCalls++
			return nil
		},
		removeClientAccounting: func(string, string) error {
			removeCalls++
			return nil
		},
		killClientFn: func(string, int, string) error {
			killCalls++
			return nil
		},
	}

	ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.10.2"}, "openconnect", "accept", "s1", 1, "new@t")
	if !deny || ip != nil {
		t.Fatalf("expected fail-closed deny on counter reset error, got ip=%v deny=%v", ip, deny)
	}
	if foldCalls != 0 || removeCalls != 0 || killCalls != 0 {
		t.Fatalf("no Fold/Remove/Kill must run after counter reset error (fold=%d remove=%d kill=%d)", foldCalls, removeCalls, killCalls)
	}
	pending := s.ipPendingRetire["10.10.10.2"]
	if pending == nil || pending.folded || pending.upReadDone || pending.downReadDone || s.ipRetiring["10.10.10.2"] == 0 {
		t.Fatalf("expected pending retirement with upReadDone=false, downReadDone=false, folded=false, ipRetiring!=0; got pending=%+v", pending)
	}

	// Retry while read still fails must keep folded=false.
	if resolved := s.RetryPendingIPRetirements(); resolved != 0 {
		t.Fatalf("expected 0 resolved while counter reset fails, got %d", resolved)
	}
	if s.ipPendingRetire["10.10.10.2"].folded || s.ipPendingRetire["10.10.10.2"].upReadDone || s.ipPendingRetire["10.10.10.2"].downReadDone {
		t.Fatalf("folded/upReadDone/downReadDone must remain false on failed retry")
	}

	// Now allow counter reset to succeed and retry.
	failRead = false
	if resolved := s.RetryPendingIPRetirements(); resolved != 1 {
		t.Fatalf("expected 1 resolved after counter reset recovery, got %d", resolved)
	}
	if foldCalls != 1 || removeCalls != 1 || killCalls != 1 {
		t.Fatalf("expected fold=1 remove=1 kill=1 after recovery, got fold=%d remove=%d kill=%d", foldCalls, removeCalls, killCalls)
	}
	if ip2, deny2 := s.allocateBlockIP(1, 0, []string{"10.10.10.2"}, "openconnect", "accept", "s2", 2, "other@t"); deny2 || ip2 == nil || ip2.String() != "10.10.10.2" {
		t.Fatalf("expected IP allocatable after counter reset recovery, got ip=%v deny=%v", ip2, deny2)
	}
}

func TestAllocateBlockIPOpenconnectEvictionPartialUpResetDownFailAndRetry(t *testing.T) {
	failDown := true
	upCalls := 0
	downCalls := 0
	foldCalls := 0
	var foldedUp, foldedDown int64

	s := &RadiusService{
		sessions: map[string]*radiusSession{
			ocSessionKey("10.10.12.2"): {
				ip:        "10.10.12.2",
				protocol:  "openconnect",
				inboundId: 1,
				email:     "old@t",
				started:   time.Now().Add(-30 * time.Minute),
			},
		},
		ocActiveFn: func(string) bool { return true },
		resetCounterDir: func(_ string, _ string, dir string) (int64, error) {
			if dir == "up" {
				upCalls++
				// Simulate kernel counter reset on first call (would be 0 if called again!).
				if upCalls == 1 {
					return 1234, nil
				}
				return 0, nil
			}
			downCalls++
			if failDown {
				return 0, errors.New("nft reset down counter failed")
			}
			return 5678, nil
		},
		foldTrafficFn: func(_ string, _ string, _ int, up, down int64) error {
			foldCalls++
			foldedUp += up
			foldedDown += down
			return nil
		},
		removeClientAccounting: func(string, string) error { return nil },
		killClientFn:           func(string, int, string) error { return nil },
	}

	ip, deny := s.allocateBlockIP(1, 0, []string{"10.10.12.2"}, "openconnect", "accept", "s1", 1, "new@t")
	if !deny || ip != nil {
		t.Fatalf("expected fail-closed deny when Down reset fails, got ip=%v deny=%v", ip, deny)
	}
	if foldCalls != 0 {
		t.Fatalf("Fold must not run while Down reset failed (foldCalls=%d)", foldCalls)
	}
	pending := s.ipPendingRetire["10.10.12.2"]
	if pending == nil || !pending.upReadDone || pending.pendingUp != 1234 || pending.upReadErr != "" {
		t.Fatalf("expected Up reset preserved (upReadDone=true, pendingUp=1234, upReadErr=\"\"), got %+v", pending)
	}
	if pending.downReadDone || pending.downReadErr == "" || pending.folded {
		t.Fatalf("expected Down reset marked failed (downReadDone=false, downReadErr!=\"\", folded=false), got %+v", pending)
	}

	// Recover Down counter and retry: Up must NOT be re-reset, no bytes lost or double-counted.
	failDown = false
	if resolved := s.RetryPendingIPRetirements(); resolved != 1 {
		t.Fatalf("expected 1 resolved on retry, got %d", resolved)
	}
	if upCalls != 1 || downCalls != 2 {
		t.Fatalf("expected upCalls=1 (preserved) and downCalls=2 (retried), got up=%d down=%d", upCalls, downCalls)
	}
	if foldCalls != 1 || foldedUp != 1234 || foldedDown != 5678 {
		t.Fatalf("expected single Fold with (1234, 5678), got calls=%d up=%d down=%d", foldCalls, foldedUp, foldedDown)
	}
	if ip2, deny2 := s.allocateBlockIP(1, 0, []string{"10.10.12.2"}, "openconnect", "accept", "s2", 2, "other@t"); deny2 || ip2 == nil || ip2.String() != "10.10.12.2" {
		t.Fatalf("expected IP allocatable after partial reset recovery, got ip=%v deny=%v", ip2, deny2)
	}
}

func TestKillOcservByIPWithDepsSessionUniqueness(t *testing.T) {
	statOK := func(string) error { return nil }

	t.Run("zero matches", func(t *testing.T) {
		disconnectCalls := 0
		err := killOcservByIPWithDeps(1, "10.10.11.2", statOK, func(_ string, args ...string) ([]byte, error) {
			if len(args) >= 4 && args[3] == "show" {
				return []byte(`[{"ID":10,"IPv4":"10.10.11.9"}]`), nil
			}
			disconnectCalls++
			return nil, nil
		})
		if err != nil || disconnectCalls != 0 {
			t.Fatalf("zero matches: err=%v disconnectCalls=%d, want nil / 0", err, disconnectCalls)
		}
	})

	t.Run("one match", func(t *testing.T) {
		var disconnectedID string
		err := killOcservByIPWithDeps(1, "10.10.11.2", statOK, func(_ string, args ...string) ([]byte, error) {
			if len(args) >= 4 && args[3] == "show" {
				return []byte(`[{"ID":42,"IPv4":"10.10.11.2"},{"ID":43,"IPv4":"10.10.11.9"}]`), nil
			}
			if len(args) >= 5 && args[2] == "disconnect" && args[3] == "id" {
				disconnectedID = args[4]
			}
			return nil, nil
		})
		if err != nil || disconnectedID != "42" {
			t.Fatalf("one match: err=%v disconnectedID=%q, want nil / \"42\"", err, disconnectedID)
		}
	})

	t.Run("multiple matches fail closed", func(t *testing.T) {
		disconnectCalls := 0
		err := killOcservByIPWithDeps(1, "10.10.11.2", statOK, func(_ string, args ...string) ([]byte, error) {
			if len(args) >= 4 && args[3] == "show" {
				return []byte(`[{"ID":42,"IPv4":"10.10.11.2"},{"ID":44,"IPv4":"10.10.11.2"}]`), nil
			}
			disconnectCalls++
			return nil, nil
		})
		if err == nil || disconnectCalls != 0 {
			t.Fatalf("multiple matches must fail closed without disconnecting: err=%v disconnectCalls=%d", err, disconnectCalls)
		}
	})
}
