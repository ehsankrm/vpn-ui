package service

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
)

var (
	errAllocationPlanIncomplete = errors.New("allocation plan is incomplete")
	errAllocationAlreadyReserved = errors.New("allocation IP is already reserved")
	errAllocationReservationLost = errors.New("allocation reservation token no longer owns IP")
	errAllocationOwnerChanged = errors.New("allocation IP owner changed since planning")
)

// allocationOwnerSnapshot is an immutable identity/version of the owner observed
// while planning an allocation. It deliberately contains the existing group ID
// (the technical inbound ID); it does not introduce a second group hierarchy.
type allocationOwnerSnapshot struct {
	SessionKey       string
	ReservationToken string
	Protocol         string
	GroupID          int
	ClientIdentity   string
	IP               string
	Version          uint64
}

// allocationPlan is a read-only proposal. Constructing or validating it has no
// side effects on RadiusService maps, nftables, accounting, or daemons.
type allocationPlan struct {
	Token                     string
	Protocol                  string
	GroupID                   int
	ClientIdentity            string
	IP                        string
	StationKey                string
	ExpectedOwner             *allocationOwnerSnapshot
	ExpectedStationOwner      string
	ExpectedPendingLeaseUntil time.Time
	NextPendingLeaseUntil     time.Time
	NextStationSeen           time.Time
	Victim                    *allocationOwnerSnapshot
}

// allocationReservation records the exact token and prior state needed by a
// future compare-and-swap implementation. Prior values are snapshots, not live
// pointers, so rollback cannot accidentally mutate a newer owner's state.
type allocationReservation struct {
	Token                string
	Plan                 allocationPlan
	PriorStationOwner    string
	// PriorStationSeen is a detached timestamp snapshot for every prior station claim.
	PriorStationSeen     map[string]time.Time
	// PriorStationClaims is a detached snapshot of every station key claiming the IP.
	PriorStationClaims   map[string]string
	PriorPendingLease    time.Time
	PriorSession         *allocationOwnerSnapshot
}

// allocationResult is the explicit outcome returned by the future allocator
// transaction. IP is a canonical textual IPv4 address when successful.
type allocationResult struct {
	IP    string
	Token string
	Kind  allocationResultKind
	Err   error
}

type allocationResultKind uint8

const (
	allocationResultDenied allocationResultKind = iota
	allocationResultReserved
	allocationResultCommitted
)

// validateAllocationPlan is pure: it validates immutable inputs only.
func validateAllocationPlan(plan allocationPlan) error {
	if plan.Token == "" || plan.Protocol == "" || plan.GroupID < 0 ||
		plan.ClientIdentity == "" || plan.IP == "" {
		return errAllocationPlanIncomplete
	}
	if plan.ExpectedOwner != nil && plan.ExpectedOwner.IP != plan.IP {
		return fmt.Errorf("%w: expected owner IP %q differs from planned IP %q",
			errAllocationPlanIncomplete, plan.ExpectedOwner.IP, plan.IP)
	}
	if plan.Victim != nil && plan.Victim.IP == "" {
		return fmt.Errorf("%w: victim has no IP", errAllocationPlanIncomplete)
	}
	return nil
}

// validateAllocationReserve models the compare-and-swap guard before a
// provisional reservation is installed. Any extant token blocks a second writer.
func validateAllocationReserve(plan allocationPlan, currentReservationToken string) error {
	if err := validateAllocationPlan(plan); err != nil {
		return err
	}
	if currentReservationToken != "" {
		return errAllocationAlreadyReserved
	}
	return nil
}

// allocationOwnerMatches compares every field that defines the observed
// lifetime. A reused IP with a different token, client, group, or version is a
// different owner even when the address is identical.
func allocationOwnerMatches(expected, current *allocationOwnerSnapshot) bool {
	if expected == nil || current == nil {
		return expected == nil && current == nil
	}
	return expected.SessionKey == current.SessionKey &&
		expected.ReservationToken == current.ReservationToken &&
		expected.Protocol == current.Protocol &&
		expected.GroupID == current.GroupID &&
		expected.ClientIdentity == current.ClientIdentity &&
		expected.IP == current.IP &&
		expected.Version == current.Version
}

// validateAllocationCommit is the final compare-and-swap fence before publishing
// the new owner. It must run while the caller holds RadiusService.mu.
func validateAllocationCommit(plan allocationPlan, currentReservationToken string, currentOwner *allocationOwnerSnapshot) error {
	if err := validateAllocationPlan(plan); err != nil {
		return err
	}
	if currentReservationToken != plan.Token {
		return errAllocationReservationLost
	}
	if !allocationOwnerMatches(plan.ExpectedOwner, currentOwner) {
		return errAllocationOwnerChanged
	}
	return nil
}


// validateAllocationCommitState extends the IP-owner CAS fence to the other
// mutable allocator inputs captured during planning. The station claim and
// pending lease must still match exactly before the selected IP can be published.
func validateAllocationCommitState(plan allocationPlan, currentReservationToken string, currentOwner *allocationOwnerSnapshot, currentStationOwner string, currentPendingLeaseUntil time.Time) error {
	if err := validateAllocationCommit(plan, currentReservationToken, currentOwner); err != nil {
		return err
	}
	if plan.ExpectedStationOwner != currentStationOwner ||
		!plan.ExpectedPendingLeaseUntil.Equal(currentPendingLeaseUntil) {
		return errAllocationOwnerChanged
	}
	return nil
}

// allocationRollbackOwns reports whether rollback is still allowed to remove a
// provisional reservation. It never authorizes touching a different token.
func allocationRollbackOwns(reservationToken, currentReservationToken string) bool {
	return reservationToken != "" && reservationToken == currentReservationToken
}


// allocationSessionKey is stable for one authenticated lifetime and changes whenever
// the same protocol/IP is assigned a new token. The key can be persisted before the
// in-memory owner commit, allowing DB durability to precede Access-Accept.
func allocationSessionKey(plan allocationPlan) string {
	return plan.Protocol + ":" + plan.IP + ":" + plan.Token
}

// allocationReservationBook is a small in-memory compare-and-swap ledger. It is
// intentionally independent of RadiusService and external effects so its
// concurrency and rollback guarantees can be proven before allocator integration.
type allocationReservationBook struct {
	mu            sync.Mutex
	provisional   map[string]allocationReservation // keyed by IP
	owners        map[string]allocationOwnerSnapshot
	stationOwners map[string]string                // station key -> IP
	stationSeen   map[string]time.Time             // station key -> last authentication
	pendingLeases map[string]time.Time             // IP -> lease deadline
}

// newAllocationReservationToken returns an unpredictable per-auth-lifetime token.
// It is distinct from the stable IP/session alias so a reused address can never
// accidentally reuse the previous lifetime's durable session key.
func newAllocationReservationToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate allocation reservation token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func newAllocationReservationBook() *allocationReservationBook {
	return &allocationReservationBook{
		provisional:   make(map[string]allocationReservation),
		owners:        make(map[string]allocationOwnerSnapshot),
		stationOwners: make(map[string]string),
		stationSeen:   make(map[string]time.Time),
		pendingLeases: make(map[string]time.Time),
}
}

// seedOwner installs a known owner for tests/recovery initialization. Production
// integration will populate this from the authoritative RadiusService state.
func (b *allocationReservationBook) seedOwner(owner allocationOwnerSnapshot) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.owners[owner.IP] = owner
}


 // seedAllocatorState installs the station and pending-lease snapshots observed
 // by a read-only planner. It is intentionally a test/recovery seam, not a live
 // allocator API.
func (b *allocationReservationBook) seedAllocatorState(ip, stationKey, stationOwner string, pendingUntil time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if stationKey != "" && stationOwner != "" {
		b.stationOwners[stationKey] = stationOwner
	}
	if pendingUntil.IsZero() {
		delete(b.pendingLeases, ip)
	} else {
		b.pendingLeases[ip] = pendingUntil
	}
}

// stationClaimsForIP snapshots every station key currently claiming ip. The full
// set is part of the CAS fence because commit may remove stale claims for that IP.
// seedStationSeen installs a timestamp in the test/recovery model.
func (b *allocationReservationBook) seedStationSeen(stationKey string, seen time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stationSeen[stationKey] = seen
}

func stationClaimsForIP(stationOwners map[string]string, ip string) map[string]string {
	claims := make(map[string]string)
	for stationKey, claimedIP := range stationOwners {
		if claimedIP == ip {
			claims[stationKey] = claimedIP
		}
	}
	return claims
}

func stationClaimsMatchSnapshot(current map[string]string, ip string, expected map[string]string) bool {
	actual := stationClaimsForIP(current, ip)
	if len(actual) != len(expected) {
		return false
	}
	for stationKey, claimedIP := range expected {
		if actual[stationKey] != claimedIP {
			return false
		}
	}
	return true
}

func stationSeenForClaims(stationSeen map[string]time.Time, claims map[string]string) map[string]time.Time {
	seen := make(map[string]time.Time)
	for stationKey := range claims {
		if ts, ok := stationSeen[stationKey]; ok {
			seen[stationKey] = ts
		}
	}
	return seen
}

func stationSeenMatchesSnapshot(current map[string]time.Time, claims map[string]string, expected map[string]time.Time) bool {
	for stationKey := range claims {
		actual, actualOK := current[stationKey]
		wanted, wantedOK := expected[stationKey]
		if actualOK != wantedOK || (actualOK && !actual.Equal(wanted)) {
			return false
		}
	}
	return true
}

func cloneStationSeen(seen map[string]time.Time) map[string]time.Time {
	clone := make(map[string]time.Time, len(seen))
	for key, value := range seen {
		clone[key] = value
	}
	return clone
}

// cloneAllocationPlan detaches pointer fields so a caller cannot mutate a
// reservation's captured owner or victim snapshot after reserve returns.
func cloneAllocationPlan(plan allocationPlan) allocationPlan {
	if plan.ExpectedOwner != nil {
		owner := *plan.ExpectedOwner
		plan.ExpectedOwner = &owner
	}
	if plan.Victim != nil {
		victim := *plan.Victim
		plan.Victim = &victim
	}
	return plan
}

func cloneStationClaims(claims map[string]string) map[string]string {
	clone := make(map[string]string, len(claims))
	for key, value := range claims {
		clone[key] = value
	}
	return clone
}

func cloneAllocationReservation(reservation allocationReservation) allocationReservation {
	reservation.Plan = cloneAllocationPlan(reservation.Plan)
	reservation.PriorStationClaims = cloneStationClaims(reservation.PriorStationClaims)
	reservation.PriorStationSeen = cloneStationSeen(reservation.PriorStationSeen)
	if reservation.PriorSession != nil {
		session := *reservation.PriorSession
		reservation.PriorSession = &session
	}
	return reservation
}

// reserve atomically checks the planned owner snapshot and claims the IP with the
// plan token. It performs no database, nftables, route, or daemon operations.
func (b *allocationReservationBook) reserve(plan allocationPlan) (allocationReservation, error) {
	if err := validateAllocationPlan(plan); err != nil {
		return allocationReservation{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, exists := b.provisional[plan.IP]; exists {
		return allocationReservation{}, errAllocationAlreadyReserved
	}
	var current *allocationOwnerSnapshot
	if owner, ok := b.owners[plan.IP]; ok {
		copy := owner
		current = &copy
	}
	if !allocationOwnerMatches(plan.ExpectedOwner, current) {
		return allocationReservation{}, errAllocationOwnerChanged
	}
	currentStationOwner := b.stationOwners[plan.StationKey]
	currentPendingLease := b.pendingLeases[plan.IP]
	if plan.ExpectedStationOwner != currentStationOwner ||
		!plan.ExpectedPendingLeaseUntil.Equal(currentPendingLease) {
		return allocationReservation{}, errAllocationOwnerChanged
	}
	var priorSession *allocationOwnerSnapshot
	if current != nil {
		session := *current
		priorSession = &session
	}
	priorStationClaims := stationClaimsForIP(b.stationOwners, plan.IP)
	reservation := allocationReservation{
		Token: plan.Token, Plan: cloneAllocationPlan(plan),
		PriorStationOwner:  currentStationOwner,
		PriorStationClaims: priorStationClaims,
		PriorStationSeen:   stationSeenForClaims(b.stationSeen, priorStationClaims),
		PriorPendingLease:  currentPendingLease,
		PriorSession:       priorSession,
	}
	b.provisional[plan.IP] = cloneAllocationReservation(reservation)
	// Return a detached copy: callers may inspect it, but cannot mutate the
	// internal CAS fence through shared maps or pointers.
	return cloneAllocationReservation(reservation), nil
}

// commit publishes the new owner only while the same provisional token still
// owns the IP and the prior owner snapshot remains unchanged.
func (b *allocationReservationBook) commit(token string, ip string) (allocationOwnerSnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	reservation, ok := b.provisional[ip]
	if !ok || token == "" || reservation.Token != token {
		return allocationOwnerSnapshot{}, errAllocationReservationLost
	}
	var current *allocationOwnerSnapshot
	if owner, exists := b.owners[ip]; exists {
		copy := owner
		current = &copy
	}
	if err := validateAllocationCommitState(
		reservation.Plan, token, current,
		b.stationOwners[reservation.Plan.StationKey], b.pendingLeases[ip],
	); err != nil {
		return allocationOwnerSnapshot{}, err
	}
	if !stationClaimsMatchSnapshot(b.stationOwners, ip, reservation.PriorStationClaims) ||
		!stationSeenMatchesSnapshot(b.stationSeen, reservation.PriorStationClaims, reservation.PriorStationSeen) {
		return allocationOwnerSnapshot{}, errAllocationOwnerChanged
	}
	version := uint64(1)
	if current != nil {
		version = current.Version + 1
	}
	owner := allocationOwnerSnapshot{
		SessionKey:       allocationSessionKey(reservation.Plan),
		ReservationToken: token,
		Protocol:         reservation.Plan.Protocol,
		GroupID:          reservation.Plan.GroupID,
		ClientIdentity:   reservation.Plan.ClientIdentity,
		IP:               reservation.Plan.IP,
		Version:          version,
	}
	b.owners[ip] = owner
	// A station claim is exclusive for an IP. Reassignment must remove every
	// stale station key that still points at this address before publishing the
	// new claim, matching the live allocator's one-IP/one-station invariant.
	for stationKey, claimedIP := range b.stationOwners {
		if claimedIP == ip && stationKey != reservation.Plan.StationKey {
			delete(b.stationOwners, stationKey)
			delete(b.stationSeen, stationKey)
		}
	}
	if reservation.Plan.StationKey != "" {
		b.stationOwners[reservation.Plan.StationKey] = ip
		b.stationSeen[reservation.Plan.StationKey] = reservation.Plan.NextStationSeen
	}
	if reservation.Plan.NextPendingLeaseUntil.IsZero() {
		delete(b.pendingLeases, ip)
	} else {
		b.pendingLeases[ip] = reservation.Plan.NextPendingLeaseUntil
	}
	delete(b.provisional, ip)
	return owner, nil
}

// rollback removes only the provisional reservation carrying token. It never
// modifies the committed owner, including a newer owner that reused the IP.
func (b *allocationReservationBook) rollback(token string, ip string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	reservation, ok := b.provisional[ip]
	if !ok || !allocationRollbackOwns(token, reservation.Token) {
		return false
	}
	delete(b.provisional, ip)
	return true
}


// buildDurableFreeSlotPrepareInput translates a validated free-slot proposal into
// the SQLite saga's durable prepare request. It is deliberately not called by the
// live RADIUS path yet: callers must first complete the external-effect/recovery
// protocol before allowing an Access-Accept.
func buildDurableFreeSlotPrepareInput(plan allocationPlan, nasIdentity string, now time.Time) (database.RadiusAllocationPrepareInput, error) {
	if err := validateAllocationPlan(plan); err != nil {
		return database.RadiusAllocationPrepareInput{}, err
	}
	if plan.GroupID <= 0 || plan.ExpectedOwner != nil || plan.Victim != nil ||
		strings.TrimSpace(nasIdentity) == "" {
		return database.RadiusAllocationPrepareInput{}, errAllocationPlanIncomplete
	}
	return database.RadiusAllocationPrepareInput{
		ReservationToken: plan.Token,
		NewSessionKey:    allocationSessionKey(plan),
		Protocol:         plan.Protocol,
		GroupID:          plan.GroupID,
		NASIdentity:      strings.TrimSpace(nasIdentity),
		ClientIdentity:   plan.ClientIdentity,
		MatchIP:          plan.IP,
		Now:              now,
	}, nil
}
