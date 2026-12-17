package service

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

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
			plan.Token = fmt.Sprintf("reservation-%d", i)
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
