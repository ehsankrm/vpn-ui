package service

import (
	"errors"
	"testing"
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
