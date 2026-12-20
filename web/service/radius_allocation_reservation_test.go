package service

import (
	"errors"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func validAllocationPlan() allocationPlan {
	return allocationPlan{
		Token:          "reservation-a",
		Protocol:       "openconnect",
		GroupID:        12,
		ClientIdentity: "alice@example.test",
		IP:             "10.4.1.2",
		StationKey:     "openconnect:12:device-a",
	}
}

func TestValidateAllocationPlan(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*allocationPlan)
		wantErr error
	}{
		{name: "valid free slot"},
		{name: "missing token", mutate: func(p *allocationPlan) { p.Token = "" }, wantErr: errAllocationPlanIncomplete},
		{name: "missing protocol", mutate: func(p *allocationPlan) { p.Protocol = "" }, wantErr: errAllocationPlanIncomplete},
		{name: "negative group", mutate: func(p *allocationPlan) { p.GroupID = -1 }, wantErr: errAllocationPlanIncomplete},
		{name: "missing client", mutate: func(p *allocationPlan) { p.ClientIdentity = "" }, wantErr: errAllocationPlanIncomplete},
		{name: "missing IP", mutate: func(p *allocationPlan) { p.IP = "" }, wantErr: errAllocationPlanIncomplete},
		{
			name: "expected owner must refer to planned IP",
			mutate: func(p *allocationPlan) {
				p.ExpectedOwner = &allocationOwnerSnapshot{IP: "10.4.1.9"}
			},
			wantErr: errAllocationPlanIncomplete,
		},
		{
			name: "victim must have IP",
			mutate: func(p *allocationPlan) {
				p.Victim = &allocationOwnerSnapshot{ClientIdentity: "old@example.test"}
			},
			wantErr: errAllocationPlanIncomplete,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := validAllocationPlan()
			if tt.mutate != nil {
				tt.mutate(&plan)
			}
			err := validateAllocationPlan(plan)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("validateAllocationPlan() error = %v", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("validateAllocationPlan() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateAllocationReserveRejectsDuplicateReservation(t *testing.T) {
	plan := validAllocationPlan()
	if err := validateAllocationReserve(plan, ""); err != nil {
		t.Fatalf("first reservation rejected: %v", err)
	}
	if err := validateAllocationReserve(plan, "reservation-other"); !errors.Is(err, errAllocationAlreadyReserved) {
		t.Fatalf("duplicate reservation error = %v, want %v", err, errAllocationAlreadyReserved)
	}
	if err := validateAllocationReserve(plan, plan.Token); !errors.Is(err, errAllocationAlreadyReserved) {
		t.Fatalf("same-token duplicate reservation error = %v, want %v", err, errAllocationAlreadyReserved)
	}
}

func TestAllocationOwnerSnapshotRequiresExactLifetime(t *testing.T) {
	owner := &allocationOwnerSnapshot{
		SessionKey:       "oc:10.4.1.2",
		ReservationToken: "lifetime-a",
		Protocol:         "openconnect",
		GroupID:          12,
		ClientIdentity:   "alice@example.test",
		IP:               "10.4.1.2",
		Version:          4,
	}
	tests := []struct {
		name    string
		current *allocationOwnerSnapshot
		want    bool
	}{
		{name: "same owner", current: &allocationOwnerSnapshot{
			SessionKey: "oc:10.4.1.2", ReservationToken: "lifetime-a",
			Protocol: "openconnect", GroupID: 12, ClientIdentity: "alice@example.test",
			IP: "10.4.1.2", Version: 4,
		}, want: true},
		{name: "same IP but reused by newer lifetime", current: &allocationOwnerSnapshot{
			SessionKey: "oc:10.4.1.2", ReservationToken: "lifetime-b",
			Protocol: "openconnect", GroupID: 12, ClientIdentity: "bob@example.test",
			IP: "10.4.1.2", Version: 5,
		}},
		{name: "same lifetime but changed version", current: &allocationOwnerSnapshot{
			SessionKey: "oc:10.4.1.2", ReservationToken: "lifetime-a",
			Protocol: "openconnect", GroupID: 12, ClientIdentity: "alice@example.test",
			IP: "10.4.1.2", Version: 5,
		}},
		{name: "missing current owner"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := allocationOwnerMatches(owner, tt.current); got != tt.want {
				t.Fatalf("allocationOwnerMatches() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateAllocationCommitFencesReservationAndOwner(t *testing.T) {
	ownerA := &allocationOwnerSnapshot{
		SessionKey: "oc:10.4.1.2", ReservationToken: "lifetime-a",
		Protocol: "openconnect", GroupID: 12, ClientIdentity: "alice@example.test",
		IP: "10.4.1.2", Version: 1,
	}
	plan := validAllocationPlan()
	plan.ExpectedOwner = ownerA

	if err := validateAllocationCommit(plan, plan.Token, ownerA); err != nil {
		t.Fatalf("unchanged owner should commit: %v", err)
	}
	if err := validateAllocationCommit(plan, "reservation-b", ownerA); !errors.Is(err, errAllocationReservationLost) {
		t.Fatalf("wrong reservation token error = %v, want %v", err, errAllocationReservationLost)
	}

	// The same IP has been reused by B. A's delayed commit must not replace B.
	ownerB := &allocationOwnerSnapshot{
		SessionKey: "oc:10.4.1.2", ReservationToken: "lifetime-b",
		Protocol: "openconnect", GroupID: 12, ClientIdentity: "bob@example.test",
		IP: "10.4.1.2", Version: 2,
	}
	if err := validateAllocationCommit(plan, plan.Token, ownerB); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("reused-IP commit error = %v, want %v", err, errAllocationOwnerChanged)
	}
}

func TestAllocationRollbackCannotRemoveNewerReservation(t *testing.T) {
	if !allocationRollbackOwns("reservation-a", "reservation-a") {
		t.Fatal("rollback should own its current reservation")
	}
	if allocationRollbackOwns("reservation-a", "reservation-b") {
		t.Fatal("rollback for reservation A must not remove reservation B")
	}
	if allocationRollbackOwns("", "") {
		t.Fatal("empty tokens must never authorize rollback")
	}
}

func TestAllocationReservationBookConcurrentFreeIPHasSingleWinner(t *testing.T) {
	book := newAllocationReservationBook()
	const contenders = 32
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			plan := validAllocationPlan()
			plan.Token = "reservation-" + itoa(i)
			if _, err := book.reserve(plan); err == nil {
				wins.Add(1)
			} else if !errors.Is(err, errAllocationAlreadyReserved) {
				t.Errorf("reserve error = %v, want success or already-reserved", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if got := wins.Load(); got != 1 {
		t.Fatalf("successful reservations = %d, want exactly one", got)
	}
}

func TestAllocationReservationBookCommitAndTokenCheckedRollback(t *testing.T) {
	book := newAllocationReservationBook()
	plan := validAllocationPlan()
	if _, err := book.reserve(plan); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if book.rollback("wrong-token", plan.IP) {
		t.Fatal("wrong token rolled back another reservation")
	}
	owner, err := book.commit(plan.Token, plan.IP)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if owner.ClientIdentity != plan.ClientIdentity || owner.ReservationToken != plan.Token || owner.Version != 1 {
		t.Fatalf("committed owner = %+v, unexpected identity/token/version", owner)
	}
	if book.rollback(plan.Token, plan.IP) {
		t.Fatal("rollback must not remove a committed owner")
	}
}

func TestAllocationReservationBookRollbackAllowsNextReservation(t *testing.T) {
	book := newAllocationReservationBook()
	first := validAllocationPlan()
	if _, err := book.reserve(first); err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	if !book.rollback(first.Token, first.IP) {
		t.Fatal("exact reservation token should rollback")
	}
	second := validAllocationPlan()
	second.Token = "reservation-b"
	second.ClientIdentity = "bob@example.test"
	if _, err := book.reserve(second); err != nil {
		t.Fatalf("second reserve after rollback: %v", err)
	}
	if _, err := book.commit(second.Token, second.IP); err != nil {
		t.Fatalf("second commit: %v", err)
	}
}

func TestAllocationReservationBookRejectsStaleOwnerPlanAfterIPReuse(t *testing.T) {
	book := newAllocationReservationBook()
	ownerA := allocationOwnerSnapshot{
		SessionKey: "openconnect:10.4.1.2", ReservationToken: "lifetime-a",
		Protocol: "openconnect", GroupID: 12, ClientIdentity: "alice@example.test",
		IP: "10.4.1.2", Version: 1,
	}
	book.seedOwner(ownerA)

	planA := validAllocationPlan()
	planA.ExpectedOwner = &ownerA
	if _, err := book.reserve(planA); err != nil {
		t.Fatalf("reserve A: %v", err)
	}
	if _, err := book.commit(planA.Token, planA.IP); err != nil {
		t.Fatalf("commit A: %v", err)
	}

	ownerB := allocationOwnerSnapshot{
		SessionKey: "openconnect:10.4.1.2", ReservationToken: "lifetime-b",
		Protocol: "openconnect", GroupID: 12, ClientIdentity: "bob@example.test",
		IP: "10.4.1.2", Version: 2,
	}
	stale := validAllocationPlan()
	stale.Token = "reservation-stale"
	stale.ExpectedOwner = &ownerA
	if _, err := book.reserve(stale); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("stale owner plan error = %v, want %v", err, errAllocationOwnerChanged)
	}
	if err := validateAllocationPlan(stale); err != nil {
		t.Fatalf("stale plan should be structurally valid: %v", err)
	}
	// The committed owner remains A until a fresh plan observes A and reserves
	// the address for B; this book never allows a stale plan to overwrite it.
	_ = ownerB
}

func TestNewAllocationReservationTokenIsUniqueAndOpaque(t *testing.T) {
	first, err := newAllocationReservationToken()
	if err != nil {
		t.Fatalf("newAllocationReservationToken: %v", err)
	}
	second, err := newAllocationReservationToken()
	if err != nil {
		t.Fatalf("newAllocationReservationToken second: %v", err)
	}
	if !regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(first) {
		t.Fatalf("token has unexpected format: %q", first)
	}
	if first == second {
		t.Fatal("independent allocation lifetimes received the same token")
	}
}

func TestAllocationReservationBookSessionKeyIsLifetimeUnique(t *testing.T) {
	book := newAllocationReservationBook()
	first := validAllocationPlan()
	first.Token = "lifetime-token-a"
	if _, err := book.reserve(first); err != nil {
		t.Fatalf("reserve first lifetime: %v", err)
	}
	ownerA, err := book.commit(first.Token, first.IP)
	if err != nil {
		t.Fatalf("commit first lifetime: %v", err)
	}
	if ownerA.SessionKey != first.Protocol+":"+first.IP+":"+first.Token {
		t.Fatalf("first session key = %q, want lifetime-fenced key", ownerA.SessionKey)
	}
}

func TestAllocationSessionKeyIsAvailableBeforeCommitAndLifetimeScoped(t *testing.T) {
	plan := validAllocationPlan()
	plan.Token = "opaque-lifetime-a"
	keyA := allocationSessionKey(plan)
	if keyA == "" || keyA != plan.Protocol+":"+plan.IP+":"+plan.Token {
		t.Fatalf("session key = %q, want protocol/IP/lifetime token key", keyA)
	}
	plan.Token = "opaque-lifetime-b"
	keyB := allocationSessionKey(plan)
	if keyA == keyB {
		t.Fatalf("reused IP received same session key across lifetimes: %q", keyA)
	}
}

func TestValidateAllocationCommitStateFencesStationAndPendingLease(t *testing.T) {
	plan := validAllocationPlan()
	plan.ExpectedStationOwner = "openconnect:12:4:device-a:0"
	plan.ExpectedPendingLeaseUntil = time.Unix(1_800_000_000, 0)
	owner := (*allocationOwnerSnapshot)(nil)

	if err := validateAllocationCommitState(plan, plan.Token, owner,
		plan.ExpectedStationOwner, plan.ExpectedPendingLeaseUntil); err != nil {
		t.Fatalf("unchanged station and pending lease should commit: %v", err)
	}
	if err := validateAllocationCommitState(plan, plan.Token, owner,
		"openconnect:12:4:device-b:0", plan.ExpectedPendingLeaseUntil); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("changed station owner error = %v, want %v", err, errAllocationOwnerChanged)
	}
	if err := validateAllocationCommitState(plan, plan.Token, owner,
		plan.ExpectedStationOwner, plan.ExpectedPendingLeaseUntil.Add(time.Second)); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("changed pending lease error = %v, want %v", err, errAllocationOwnerChanged)
	}
	if err := validateAllocationCommitState(plan, "stale-token", owner,
		plan.ExpectedStationOwner, plan.ExpectedPendingLeaseUntil); !errors.Is(err, errAllocationReservationLost) {
		t.Fatalf("stale reservation error = %v, want %v", err, errAllocationReservationLost)
	}
}

func TestAllocationReservationBookFencesStationAndPendingLeaseAtCommit(t *testing.T) {
	book := newAllocationReservationBook()
	oldPending := time.Unix(1_800_000_000, 0)
	book.seedAllocatorState("10.4.1.2", "station-a", "10.4.1.2", oldPending)

	plan := validAllocationPlan()
	plan.StationKey = "station-a"
	plan.ExpectedStationOwner = "10.4.1.2"
	plan.ExpectedPendingLeaseUntil = oldPending
	plan.NextPendingLeaseUntil = time.Unix(1_800_000_090, 0)
	if _, err := book.reserve(plan); err != nil {
		t.Fatalf("reserve with matching snapshots: %v", err)
	}

	// Another allocator transition changes the station claim and lease after
	// planning. The old reservation must not publish ownership over that state.
	newPending := oldPending.Add(30 * time.Second)
	book.seedAllocatorState("10.4.1.2", "station-a", "10.4.1.9", newPending)
	if _, err := book.commit(plan.Token, plan.IP); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("commit after station/lease change = %v, want %v", err, errAllocationOwnerChanged)
	}
	if !book.rollback(plan.Token, plan.IP) {
		t.Fatal("exact provisional token should still be rollbackable")
	}

	// A fresh plan that observes the new state may reserve and commit.
	fresh := validAllocationPlan()
	fresh.Token = "reservation-fresh"
	fresh.StationKey = "station-a"
	fresh.ExpectedStationOwner = "10.4.1.9"
	fresh.ExpectedPendingLeaseUntil = newPending
	fresh.NextPendingLeaseUntil = time.Time{}
	if _, err := book.reserve(fresh); err != nil {
		t.Fatalf("fresh reserve: %v", err)
	}
	if _, err := book.commit(fresh.Token, fresh.IP); err != nil {
		t.Fatalf("fresh commit: %v", err)
	}

	book.mu.Lock()
	gotStation := book.stationOwners["station-a"]
	gotPending := book.pendingLeases[fresh.IP]
	book.mu.Unlock()
	if gotStation != fresh.IP {
		t.Fatalf("station owner = %q, want %q", gotStation, fresh.IP)
	}
	if !gotPending.IsZero() {
		t.Fatalf("pending lease = %v, want cleared lease", gotPending)
	}
}

func TestAllocationReservationBookReassignmentClearsOldStationClaim(t *testing.T) {
	book := newAllocationReservationBook()
	ip := "10.4.1.2"
	book.seedAllocatorState(ip, "old-station-key", ip, time.Time{})

	oldSeen := time.Unix(1_800_000_010, 0)
	newSeen := time.Unix(1_800_000_020, 0)
	book.seedStationSeen("old-station-key", oldSeen)

	plan := validAllocationPlan()
	plan.StationKey = "new-station-key"
	plan.NextStationSeen = newSeen
	// The destination station key is currently unclaimed. The old key is a
	// separate claim for the same IP and must be cleared during commit.
	if _, err := book.reserve(plan); err != nil {
		t.Fatalf("reserve reassignment: %v", err)
	}
	if _, err := book.commit(plan.Token, ip); err != nil {
		t.Fatalf("commit reassignment: %v", err)
	}

	book.mu.Lock()
	defer book.mu.Unlock()
	if got := book.stationOwners["old-station-key"]; got != "" {
		t.Fatalf("old station claim still points to IP: %q", got)
	}
	if got := book.stationOwners["new-station-key"]; got != ip {
		t.Fatalf("new station claim = %q, want %q", got, ip)
	}
	if _, exists := book.stationSeen["old-station-key"]; exists {
		t.Fatal("old station timestamp survived stale-claim cleanup")
	}
	if got := book.stationSeen["new-station-key"]; !got.Equal(newSeen) {
		t.Fatalf("new station timestamp = %v, want %v", got, newSeen)
	}
	for key, claimedIP := range book.stationOwners {
		if claimedIP == ip && key != "new-station-key" {
			t.Fatalf("stale station claim %q still points to reassigned IP", key)
		}
	}
}

func TestAllocationReservationBookFailedCommitPreservesOldStationClaims(t *testing.T) {
	book := newAllocationReservationBook()
	ip := "10.4.1.2"
	book.seedAllocatorState(ip, "old-station-key", ip, time.Time{})
	book.seedAllocatorState(ip, "new-station-key", "10.4.1.9", time.Time{})

	plan := validAllocationPlan()
	plan.StationKey = "new-station-key"
	plan.ExpectedStationOwner = "10.4.1.9"
	if _, err := book.reserve(plan); err != nil {
		t.Fatalf("reserve reassignment: %v", err)
	}

	// A different station claim appears for the same IP after reserve. The
	// commit must notice that the full claim set changed rather than clearing it.
	book.seedAllocatorState(ip, "late-station-key", ip, time.Time{})
	if _, err := book.commit(plan.Token, ip); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("commit after station claim set changed = %v, want %v", err, errAllocationOwnerChanged)
	}
	if !book.rollback(plan.Token, ip) {
		t.Fatal("exact provisional token should remain rollbackable")
	}

	book.mu.Lock()
	defer book.mu.Unlock()
	if got := book.stationOwners["old-station-key"]; got != ip {
		t.Fatalf("old station claim = %q, want preserved IP %q", got, ip)
	}
	if got := book.stationOwners["new-station-key"]; got != "10.4.1.9" {
		t.Fatalf("destination station claim = %q, want 10.4.1.9", got)
	}
	if got := book.stationOwners["late-station-key"]; got != ip {
		t.Fatalf("concurrent station claim = %q, want preserved IP %q", got, ip)
	}
	if _, exists := book.provisional[ip]; exists {
		t.Fatal("provisional reservation should be removed after rollback")
	}
}

func TestAllocationReservationBookRejectsStaleStationOrPendingPlanAtReserve(t *testing.T) {
	book := newAllocationReservationBook()
	actualPending := time.Unix(1_800_000_100, 0)
	book.seedAllocatorState("10.4.1.2", "station-a", "10.4.1.9", actualPending)

	plan := validAllocationPlan()
	plan.StationKey = "station-a"
	plan.ExpectedStationOwner = "10.4.1.2" // stale station snapshot
	plan.ExpectedPendingLeaseUntil = actualPending
	if _, err := book.reserve(plan); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("stale station reserve error = %v, want %v", err, errAllocationOwnerChanged)
	}

	plan.ExpectedStationOwner = "10.4.1.9"
	plan.ExpectedPendingLeaseUntil = actualPending.Add(-time.Second) // stale lease snapshot
	if _, err := book.reserve(plan); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("stale pending reserve error = %v, want %v", err, errAllocationOwnerChanged)
	}
}

func TestAllocationReservationBookSnapshotsAreDetachedFromCallers(t *testing.T) {
	book := newAllocationReservationBook()
	ip := "10.4.1.2"
	owner := allocationOwnerSnapshot{
		SessionKey:       "openconnect:" + ip + ":lifetime-a",
		ReservationToken: "lifetime-a",
		Protocol:         "openconnect", GroupID: 12, ClientIdentity: "alice@example.test",
		IP: ip, Version: 3,
	}
	book.seedOwner(owner)
	book.seedAllocatorState(ip, "old-station-key", ip, time.Time{})

	plan := validAllocationPlan()
	plan.ExpectedOwner = &owner
	plan.Victim = &allocationOwnerSnapshot{
		SessionKey: "victim-session", Protocol: "openconnect", GroupID: 12,
		ClientIdentity: "victim@example.test", IP: "10.4.1.9", Version: 1,
	}
	reservation, err := book.reserve(plan)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}

	if reservation.PriorSession == nil || reservation.PriorSession.ClientIdentity != owner.ClientIdentity {
		t.Fatalf("prior session snapshot = %+v, want original owner", reservation.PriorSession)
	}

	// Mutating both the caller's inputs and the returned value must not mutate
	// the snapshots held internally by the reservation book.
	owner.ClientIdentity = "mutated-input@example.test"
	plan.Victim.ClientIdentity = "mutated-victim@example.test"
	reservation.Plan.ExpectedOwner.ClientIdentity = "mutated-return@example.test"
	reservation.Plan.Victim.ClientIdentity = "mutated-return-victim@example.test"
	reservation.PriorSession.ClientIdentity = "mutated-prior-session@example.test"
	reservation.PriorStationClaims["old-station-key"] = "10.4.1.99"
	reservation.PriorStationSeen["old-station-key"] = time.Unix(1, 0)
	reservation.PriorStationSeen["injected-key"] = time.Unix(2, 0)
	reservation.PriorStationClaims["injected-key"] = ip

	book.mu.Lock()
	internal := book.provisional[ip]
	book.mu.Unlock()
	if internal.PriorSession == nil || internal.PriorSession.ClientIdentity != "alice@example.test" {
		t.Fatalf("internal prior session snapshot was mutated: %+v", internal.PriorSession)
	}
	if internal.PriorStationClaims["old-station-key"] != ip {
		t.Fatalf("internal prior station claim was mutated: %+v", internal.PriorStationClaims)
	}
	if _, injected := internal.PriorStationClaims["injected-key"]; injected {
		t.Fatalf("caller-injected station claim leaked into internal snapshot: %+v", internal.PriorStationClaims)
	}

	if _, err := book.commit(plan.Token, ip); err != nil {
		t.Fatalf("commit after external snapshot mutation: %v", err)
	}
	book.mu.Lock()
	defer book.mu.Unlock()
	committed := book.owners[ip]
	if committed.ClientIdentity != plan.ClientIdentity {
		t.Fatalf("committed identity = %q, want %q", committed.ClientIdentity, plan.ClientIdentity)
	}
	if got := book.stationOwners["old-station-key"]; got != "" {
		t.Fatalf("old station claim = %q, want cleared", got)
	}
	if _, exists := book.stationOwners["injected-key"]; exists {
		t.Fatal("caller-injected station claim leaked into internal state")
	}
}

func TestAllocationReservationBookReserveAndRollbackPreserveCommittedOwnerAndLeases(t *testing.T) {
	book := newAllocationReservationBook()
	ip := "10.4.1.2"
	pendingUntil := time.Unix(1_800_000_100, 0)
	stationSeen := time.Unix(1_800_000_050, 0)
	owner := allocationOwnerSnapshot{
		SessionKey:       "openconnect:" + ip + ":lifetime-a",
		ReservationToken: "lifetime-a",
		Protocol:         "openconnect", GroupID: 12, ClientIdentity: "alice@example.test",
		IP: ip, Version: 7,
	}
	book.seedOwner(owner)
	book.seedAllocatorState(ip, "old-station-key", ip, pendingUntil)
	book.seedStationSeen("old-station-key", stationSeen)

	plan := validAllocationPlan()
	plan.Token = "lifetime-b"
	plan.ClientIdentity = "bob@example.test"
	plan.StationKey = "new-station-key"
	plan.ExpectedOwner = &owner
	plan.ExpectedPendingLeaseUntil = pendingUntil
	plan.NextPendingLeaseUntil = time.Time{}
	plan.NextStationSeen = time.Unix(1_800_000_200, 0)

	if _, err := book.reserve(plan); err != nil {
		t.Fatalf("reserve replacement lifetime: %v", err)
	}

	// Reserving is only a provisional CAS claim. It must not publish the new
	// owner, transfer station ownership, or clear the previous pending lease.
	book.mu.Lock()
	gotOwner := book.owners[ip]
	gotStation := book.stationOwners["old-station-key"]
	gotSeen := book.stationSeen["old-station-key"]
	gotPending := book.pendingLeases[ip]
	_, newStationPublished := book.stationOwners[plan.StationKey]
	book.mu.Unlock()
	if gotOwner != owner {
		t.Fatalf("owner changed during reserve: got %+v, want %+v", gotOwner, owner)
	}
	if gotStation != ip || !gotSeen.Equal(stationSeen) {
		t.Fatalf("prior station lease changed during reserve: owner=%q seen=%v", gotStation, gotSeen)
	}
	if !gotPending.Equal(pendingUntil) {
		t.Fatalf("pending lease changed during reserve: got %v, want %v", gotPending, pendingUntil)
	}
	if newStationPublished {
		t.Fatal("new station claim was published before commit")
	}

	if !book.rollback(plan.Token, ip) {
		t.Fatal("exact provisional token should rollback")
	}
	book.mu.Lock()
	defer book.mu.Unlock()
	if got := book.owners[ip]; got != owner {
		t.Fatalf("owner changed after rollback: got %+v, want %+v", got, owner)
	}
	if got := book.stationOwners["old-station-key"]; got != ip {
		t.Fatalf("prior station claim after rollback = %q, want %q", got, ip)
	}
	if got := book.stationSeen["old-station-key"]; !got.Equal(stationSeen) {
		t.Fatalf("prior station timestamp after rollback = %v, want %v", got, stationSeen)
	}
	if got := book.pendingLeases[ip]; !got.Equal(pendingUntil) {
		t.Fatalf("pending lease after rollback = %v, want %v", got, pendingUntil)
	}
	if _, exists := book.provisional[ip]; exists {
		t.Fatal("provisional reservation remains after rollback")
	}
}

func TestRadiusServiceReservationFenceAllowsOneConcurrentWinner(t *testing.T) {
	s := &RadiusService{}
	const contenders = 32
	var wins atomic.Int32
	var denied atomic.Int32
	var wg sync.WaitGroup

	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			plan := validAllocationPlan()
			plan.Token = "reservation-" + string(rune('a'+i))
			if err := s.reserveRadiusAllocation(plan); err != nil {
				if !errors.Is(err, errAllocationAlreadyReserved) {
					t.Errorf("reserve error = %v, want already-reserved", err)
					return
				}
				denied.Add(1)
				return
			}
			wins.Add(1)
		}(i)
	}
	wg.Wait()

	if got := wins.Load(); got != 1 {
		t.Fatalf("reservation winners = %d, want 1", got)
	}
	if got := denied.Load(); got != contenders-1 {
		t.Fatalf("denied reservations = %d, want %d", got, contenders-1)
	}
	if got := len(s.allocationReservations); got != 1 {
		t.Fatalf("stored reservations = %d, want 1", got)
	}
}

func TestRadiusServiceReservationRollbackRequiresOwningToken(t *testing.T) {
	s := &RadiusService{}
	plan := validAllocationPlan()
	if err := s.reserveRadiusAllocation(plan); err != nil {
		t.Fatalf("reserve: %v", err)
	}

	if s.releaseRadiusAllocation("another-token", plan.IP) {
		t.Fatal("rollback with a non-owning token unexpectedly succeeded")
	}
	if got := len(s.allocationReservations); got != 1 {
		t.Fatalf("reservation count after rejected rollback = %d, want 1", got)
	}
	if !s.releaseRadiusAllocation(plan.Token, plan.IP) {
		t.Fatal("rollback with the owning token failed")
	}
	if got := len(s.allocationReservations); got != 0 {
		t.Fatalf("reservation count after owner rollback = %d, want 0", got)
	}
}

func TestRadiusServiceReservationFenceSnapshotsCallerPlan(t *testing.T) {
	s := &RadiusService{}
	plan := validAllocationPlan()
	owner := &allocationOwnerSnapshot{
		SessionKey:       "openconnect:" + plan.IP + ":lifetime-a",
		ReservationToken: "lifetime-a",
		Protocol:         plan.Protocol, GroupID: plan.GroupID,
		ClientIdentity: "alice@example.test", IP: plan.IP, Version: 2,
	}
	victim := &allocationOwnerSnapshot{
		SessionKey:       "openconnect:10.4.1.9:lifetime-v",
		ReservationToken: "lifetime-v",
		Protocol:         plan.Protocol, GroupID: plan.GroupID,
		ClientIdentity: "victim@example.test", IP: "10.4.1.9", Version: 1,
	}
	plan.ExpectedOwner = owner
	plan.Victim = victim

	if err := s.reserveRadiusAllocation(plan); err != nil {
		t.Fatalf("reserveRadiusAllocation: %v", err)
	}

	owner.ClientIdentity = "mutated-owner@example.test"
	victim.ClientIdentity = "mutated-victim@example.test"
	plan.ExpectedOwner.ClientIdentity = "mutated-plan-owner@example.test"
	plan.Victim.ClientIdentity = "mutated-plan-victim@example.test"

	s.mu.Lock()
	reservation := s.allocationReservations[plan.IP]
	s.mu.Unlock()
	if reservation.Plan.ExpectedOwner == nil || reservation.Plan.ExpectedOwner.ClientIdentity != "alice@example.test" {
		t.Fatalf("reserved expected owner was mutated by caller: %+v", reservation.Plan.ExpectedOwner)
	}
	if reservation.Plan.Victim == nil || reservation.Plan.Victim.ClientIdentity != "victim@example.test" {
		t.Fatalf("reserved victim was mutated by caller: %+v", reservation.Plan.Victim)
	}
	if !s.releaseRadiusAllocation(plan.Token, plan.IP) {
		t.Fatal("owner token should release its provisional fence")
	}
}

func TestRadiusServiceFreeSlotReservationRejectsStalePendingLease(t *testing.T) {
	s := &RadiusService{pending: map[string]time.Time{
		"10.4.1.2": time.Now().Add(time.Minute),
	}}
	if err := s.reserveRadiusAllocation(validAllocationPlan()); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("reserve with stale pending lease error = %v, want owner changed", err)
	}
	if len(s.allocationReservations) != 0 {
		t.Fatalf("stale plan installed %d reservations, want 0", len(s.allocationReservations))
	}
}

func TestRadiusServiceFreeSlotReservationRejectsExistingSessionOwner(t *testing.T) {
	s := &RadiusService{sessions: map[string]*radiusSession{
		"session-a": {ip: "10.4.1.2"},
	}}
	if err := s.reserveRadiusAllocation(validAllocationPlan()); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("reserve over existing session error = %v, want owner changed", err)
	}
	if len(s.allocationReservations) != 0 {
		t.Fatalf("occupied IP installed %d reservations, want 0", len(s.allocationReservations))
	}
}

func TestRadiusServiceFreeSlotReservationRejectsOtherStationClaim(t *testing.T) {
	s := &RadiusService{stationIP: map[string]string{
		"openconnect:12:other-device": "10.4.1.2",
	}}
	if err := s.reserveRadiusAllocation(validAllocationPlan()); !errors.Is(err, errAllocationOwnerChanged) {
		t.Fatalf("reserve over another station claim error = %v, want owner changed", err)
	}
	if len(s.allocationReservations) != 0 {
		t.Fatalf("claimed IP installed %d reservations, want 0", len(s.allocationReservations))
	}
}

func TestRadiusServiceFreeSlotReservationAllowsUnchangedSnapshot(t *testing.T) {
	s := &RadiusService{
		pending:   map[string]time.Time{},
		stationIP: map[string]string{},
		sessions:  map[string]*radiusSession{},
	}
	plan := validAllocationPlan()
	if err := s.reserveRadiusAllocation(plan); err != nil {
		t.Fatalf("reserve unchanged free-slot snapshot: %v", err)
	}
	if !s.releaseRadiusAllocation(plan.Token, plan.IP) {
		t.Fatal("owning token should release the free-slot reservation")
	}
}

func TestBuildDurableFreeSlotPrepareInput(t *testing.T) {
	plan := validAllocationPlan()
	now := time.Unix(900, 0)
	input, err := buildDurableFreeSlotPrepareInput(plan, "l2tp-12", now)
	if err != nil {
		t.Fatalf("build durable free-slot input: %v", err)
	}
	if input.ReservationToken != plan.Token ||
		input.NewSessionKey != allocationSessionKey(plan) ||
		input.Protocol != plan.Protocol ||
		input.GroupID != plan.GroupID ||
		input.NASIdentity != "l2tp-12" ||
		input.ClientIdentity != plan.ClientIdentity ||
		input.MatchIP != plan.IP ||
		!input.Now.Equal(now) {
		t.Fatalf("durable prepare input = %+v", input)
	}
	if input.PriorSessionKey != "" || input.PriorOwnerVersion != 0 {
		t.Fatalf("free-slot input unexpectedly references a prior owner: %+v", input)
	}
}

func TestBuildDurableFreeSlotPrepareInputRejectsNonFreeOrIncompletePlans(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*allocationPlan)
		nas    string
	}{
		{name: "prior owner", mutate: func(p *allocationPlan) {
			p.ExpectedOwner = &allocationOwnerSnapshot{SessionKey: "old", IP: p.IP, Version: 2}
		}, nas: "l2tp-12"},
		{name: "victim", mutate: func(p *allocationPlan) {
			p.Victim = &allocationOwnerSnapshot{SessionKey: "old", IP: p.IP, Version: 2}
		}, nas: "l2tp-12"},
		{name: "zero group", mutate: func(p *allocationPlan) { p.GroupID = 0 }, nas: "l2tp-12"},
		{name: "missing NAS identity", nas: "  "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := validAllocationPlan()
			if tt.mutate != nil {
				tt.mutate(&plan)
			}
			if _, err := buildDurableFreeSlotPrepareInput(plan, tt.nas, time.Unix(901, 0)); !errors.Is(err, errAllocationPlanIncomplete) {
				t.Fatalf("build durable input err = %v, want %v", err, errAllocationPlanIncomplete)
			}
		})
	}
}
