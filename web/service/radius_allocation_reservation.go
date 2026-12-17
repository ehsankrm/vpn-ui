package service

import (
	"errors"
	"fmt"
	"time"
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
	Token                    string
	Protocol                 string
	GroupID                  int
	ClientIdentity           string
	IP                       string
	StationKey               string
	ExpectedOwner            *allocationOwnerSnapshot
	ExpectedStationOwner     string
	ExpectedPendingLeaseUntil time.Time
	Victim                   *allocationOwnerSnapshot
}

// allocationReservation records the exact token and prior state needed by a
// future compare-and-swap implementation. Prior values are snapshots, not live
// pointers, so rollback cannot accidentally mutate a newer owner's state.
type allocationReservation struct {
	Token                string
	Plan                 allocationPlan
	PriorStationOwner    string
	PriorStationSeen     time.Time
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

// allocationRollbackOwns reports whether rollback is still allowed to remove a
// provisional reservation. It never authorizes touching a different token.
func allocationRollbackOwns(reservationToken, currentReservationToken string) bool {
	return reservationToken != "" && reservationToken == currentReservationToken
}
