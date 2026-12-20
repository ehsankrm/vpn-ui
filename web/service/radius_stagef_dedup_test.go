package service

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
)

type mockRadiusResponseWriter struct {
	mu      sync.Mutex
	packets []*radius.Packet
	writeFn func(*radius.Packet) error
}

func (m *mockRadiusResponseWriter) Write(p *radius.Packet) error {
	if m.writeFn != nil {
		if err := m.writeFn(p); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.packets = append(m.packets, p)
	m.mu.Unlock()
	return nil
}

func (m *mockRadiusResponseWriter) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.packets)
}

func (m *mockRadiusResponseWriter) last() *radius.Packet {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.packets) == 0 {
		return nil
	}
	return m.packets[len(m.packets)-1]
}

func makeTestAcctRequest(nasID, username, sessionID, stationID string, framedIP net.IP, status rfc2866.AcctStatusType, id byte, auth [16]byte) *radius.Request {
	pkt := radius.New(radius.CodeAccountingRequest, []byte("test-secret"))
	pkt.Identifier = id
	pkt.Authenticator = auth
	_ = rfc2865.NASIdentifier_SetString(pkt, nasID)
	_ = rfc2865.UserName_SetString(pkt, username)
	_ = rfc2866.AcctSessionID_SetString(pkt, sessionID)
	_ = rfc2865.CallingStationID_SetString(pkt, stationID)
	if framedIP != nil {
		_ = rfc2865.FramedIPAddress_Set(pkt, framedIP)
	}
	_ = rfc2866.AcctStatusType_Set(pkt, status)
	return &radius.Request{Packet: pkt}
}

func openStageFRadiusTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, _ := openLegacyFoldTestDB(t, 5000)
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(&model.RadiusRequestDedup{}); err != nil {
		t.Fatalf("automigrate RadiusRequestDedup: %v", err)
	}
	return db
}

func TestStageFRadiusHandleAcctDedupFailClosedAndReplay(t *testing.T) {
	db := openStageFRadiusTestDB(t)
	seedLegacyFoldAccount(t, db, "alice@example.test", 7)

	var addAcctCalls atomic.Int32
	var foldCalls atomic.Int32
	s := &RadiusService{
		foldDB:          db,
		sessions:        map[string]*radiusSession{},
		pending:         map[string]time.Time{},
		stationIP:       map[string]string{},
		stationSeen:     map[string]time.Time{},
		ipEpoch:         map[string]uint64{},
		ipRetiring:      map[string]uint64{},
		ipPendingRetire: map[string]*pendingIPRetirement{},
		addClientAccounting: func(protocol, ip string) error {
			addAcctCalls.Add(1)
			return nil
		},
		removeClientAccounting: func(protocol, ip string) error {
			return nil
		},
		readAndResetCounters: func(protocol, ip string) (int64, int64, error) {
			return 111, 222, nil
		},
		foldTrafficFn: func(email, protocol string, inboundId int, up, down int64) error {
			foldCalls.Add(1)
			return nil
		},
	}

	var auth1 [16]byte
	copy(auth1[:], []byte("0123456789abcdef"))
	ip := net.ParseIP("10.66.0.10")
	sidKey := ocSessionKey(ip.String())

	// Seed active OpenConnect session for Interim/Stop testing.
	s.sessions[sidKey] = &radiusSession{
		email: "alice@example.test", ip: ip.String(), protocol: "openconnect", inboundId: 7,
		acctID: "sess-1", started: time.Now().Add(-time.Minute),
	}

	// 1. Acct-Start + duplicate Acct-Start -> processed once, both acked.
	w := &mockRadiusResponseWriter{}
	reqStart := makeTestAcctRequest("openconnect-7", "alice@example.test", "sess-1", "198.51.100.2", nil, rfc2866.AcctStatusType_Value_Start, 10, auth1)
	s.handleAcct(w, reqStart)
	s.handleAcct(w, reqStart)
	if w.count() != 2 || w.last().Code != radius.CodeAccountingResponse {
		t.Fatalf("expected 2 Accounting-Response packets, got count=%d", w.count())
	}

	// 2. Acct-Interim + duplicate Acct-Interim -> first updates heard, duplicate does not re-execute.
	var auth2 [16]byte
	copy(auth2[:], []byte("fedcba9876543210"))
	reqInterim := makeTestAcctRequest("openconnect-7", "alice@example.test", "sess-1", "198.51.100.2", ip, rfc2866.AcctStatusType_Value_InterimUpdate, 11, auth2)
	s.handleAcct(w, reqInterim)
	if s.sessions[sidKey].heard.IsZero() {
		t.Fatalf("expected first Acct-Interim to update sess.heard")
	}
	s.sessions[sidKey].heard = time.Time{}
	s.handleAcct(w, reqInterim)
	if !s.sessions[sidKey].heard.IsZero() {
		t.Fatalf("expected duplicate Acct-Interim to be ignored without mutating sess.heard")
	}
	if w.count() != 4 {
		t.Fatalf("expected 4 total Accounting-Response packets, got %d", w.count())
	}

	// 3. Acct-Stop + concurrent duplicate Acct-Stop -> deletes session once; re-seeded session is NOT deleted on duplicate Stop.
	var auth3 [16]byte
	copy(auth3[:], []byte("stopauth12345678"))
	reqStop := makeTestAcctRequest("openconnect-7", "alice@example.test", "sess-1", "198.51.100.2", ip, rfc2866.AcctStatusType_Value_Stop, 12, auth3)
	s.handleAcct(w, reqStop)
	if _, stillExists := s.sessions[sidKey]; stillExists {
		t.Fatalf("expected first Acct-Stop to remove session")
	}
	// Re-insert sentinel session and replay identical Acct-Stop concurrently: dedup MUST ignore it.
	s.mu.Lock()
	s.sessions[sidKey] = &radiusSession{email: "alice@example.test", ip: ip.String(), protocol: "openconnect", inboundId: 7, acctID: "sess-1"}
	s.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.handleAcct(w, reqStop)
		}()
	}
	wg.Wait()
	if _, stillExists := s.sessions[sidKey]; !stillExists {
		t.Fatalf("expected duplicate Acct-Stop not to re-execute and delete sentinel session")
	}
	_ = addAcctCalls
	_ = foldCalls

	// 4. Write failure leaves dedup in 'processing' (NOT 'acked'), so startup reclaim allows retry.
	var auth4 [16]byte
	copy(auth4[:], []byte("writeerr12345678"))
	reqWriteFail := makeTestAcctRequest("l2tp-7", "alice@example.test", "sess-2", "198.51.100.3", net.ParseIP("10.66.0.11"), rfc2866.AcctStatusType_Value_Start, 13, auth4)
	wFail := &mockRadiusResponseWriter{
		writeFn: func(*radius.Packet) error { return errors.New("udp write failed") },
	}
	s.handleAcct(wFail, reqWriteFail)
	if wFail.count() != 0 {
		t.Fatalf("expected 0 written packets on write failure")
	}
	failKey := database.CanonicalRadiusRequestKey("acct", "198.51.100.3", "l2tp-7", 13, auth4[:], uint32(rfc2866.AcctStatusType_Value_Start), "sess-2")
	var rec model.RadiusRequestDedup
	if err := db.Where("request_key = ?", failKey).First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.State != "processing" {
		t.Fatalf("expected dedup state='processing' when write fails, got %q", rec.State)
	}
	// Reclaim on startup (with cutoff > rec.UpdatedAt) allows retry.
	if err := database.ReclaimStaleRadiusRequestDedup(db, time.Now().Unix()+1); err != nil {
		t.Fatal(err)
	}
	s.handleAcct(w, reqWriteFail)
	if err := db.Where("request_key = ?", failKey).First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.State != "acked" {
		t.Fatalf("expected dedup state='acked' after reclaimed retry, got %q", rec.State)
	}

	// 5. Reserve failure must fail-closed: NO accounting execution and NO Accounting-Response.
	if err := db.Exec(`CREATE TRIGGER deny_dedup_insert BEFORE INSERT ON radius_request_dedups BEGIN SELECT RAISE(ABORT, 'dedup_db_err'); END;`).Error; err != nil {
		t.Fatal(err)
	}
	var auth5 [16]byte
	copy(auth5[:], []byte("dberr12345678901"))
	reqDBErr := makeTestAcctRequest("l2tp-7", "alice@example.test", "sess-3", "198.51.100.4", net.ParseIP("10.66.0.12"), rfc2866.AcctStatusType_Value_Start, 14, auth5)
	wErr := &mockRadiusResponseWriter{}
	beforeAdd := addAcctCalls.Load()
	s.handleAcct(wErr, reqDBErr)
	if wErr.count() != 0 {
		t.Fatalf("expected fail-closed 0 packets on Reserve error, got %d", wErr.count())
	}
	if addAcctCalls.Load() != beforeAdd {
		t.Fatalf("expected no accounting execution on Reserve error")
	}
}

func TestStageFRadiusRecoverOnStartupReclaimTimestampScoping(t *testing.T) {
	db := openStageFRadiusTestDB(t)
	now := time.Now().Unix()

	// Pre-crash stale row (updated 100s ago) and post-cutoff active row (updated 10s in future).
	stale := model.RadiusRequestDedup{
		RequestKey: "stale-key-1", PacketType: "auth", Protocol: "openconnect", InboundID: 1,
		Username: "u1", State: "processing", CreatedAt: now - 100, UpdatedAt: now - 100,
	}
	fresh := model.RadiusRequestDedup{
		RequestKey: "fresh-key-2", PacketType: "auth", Protocol: "openconnect", InboundID: 1,
		Username: "u2", State: "processing", CreatedAt: now + 10, UpdatedAt: now + 10,
	}
	if err := db.Create(&stale).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&fresh).Error; err != nil {
		t.Fatal(err)
	}

	s := &RadiusService{foldDB: db, sessions: map[string]*radiusSession{}}
	if err := s.RecoverOnStartup(nil); err != nil {
		t.Fatalf("RecoverOnStartup: %v", err)
	}

	var gotStale, gotFresh model.RadiusRequestDedup
	_ = db.Where("request_key = ?", stale.RequestKey).First(&gotStale).Error
	_ = db.Where("request_key = ?", fresh.RequestKey).First(&gotFresh).Error
	if gotStale.State != "aborted" {
		t.Fatalf("expected stale pre-startup row reclaimed to 'aborted', got %q", gotStale.State)
	}
	if gotFresh.State != "processing" {
		t.Fatalf("expected newer row (> startup cutoff) to remain 'processing', got %q", gotFresh.State)
	}
}
