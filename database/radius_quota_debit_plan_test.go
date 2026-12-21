package database

import (
	"errors"
	"testing"
)

func TestPlanRadiusQuotaUsageDebitsSplitsAcrossOldestSameGroupQuotas(t *testing.T) {
	const mb = int64(1024 * 1024)
	candidates := []RadiusQuotaDebitCandidate{
		{AllocationID: 20, AccountID: 9, QuotaID: 200, OwnerUserID: 7, GroupID: 4, QuotaCreatedAt: 20,
			AvailableBytes: 2 * 1024 * mb, Lots: []RadiusQuotaDebitLot{{ID: 22, QuotaID: 200, AvailableBytes: 2 * 1024 * mb, CreatedAt: 20}}},
		{AllocationID: 10, AccountID: 9, QuotaID: 100, OwnerUserID: 7, GroupID: 4, QuotaCreatedAt: 10,
			AvailableBytes: 500 * mb, Lots: []RadiusQuotaDebitLot{{ID: 12, QuotaID: 100, AvailableBytes: 500 * mb, CreatedAt: 10}}},
	}
	effects, err := PlanRadiusQuotaUsageDebits(4, 2*1024*mb, candidates)
	if err != nil {
		t.Fatal(err)
	}
	if len(effects) != 2 {
		t.Fatalf("effects=%d want 2: %+v", len(effects), effects)
	}
	if effects[0].AllocationID != 10 || effects[0].CreditLotID != 12 || effects[0].Bytes != 500*mb {
		t.Fatalf("first effect did not exhaust oldest quota: %+v", effects[0])
	}
	if effects[1].AllocationID != 20 || effects[1].CreditLotID != 22 || effects[1].Bytes != (2*1024-500)*mb {
		t.Fatalf("second effect did not receive remainder: %+v", effects[1])
	}
}

func TestPlanRadiusQuotaUsageDebitsUsesOldestLotsAndNeverBorrowsAcrossGroups(t *testing.T) {
	const mb = int64(1024 * 1024)
	candidate := RadiusQuotaDebitCandidate{AllocationID: 1, AccountID: 2, QuotaID: 3, OwnerUserID: 4,
		GroupID: 8, QuotaCreatedAt: 1, AvailableBytes: 1000 * mb,
		Lots: []RadiusQuotaDebitLot{
			{ID: 2, QuotaID: 3, AvailableBytes: 600 * mb, CreatedAt: 20},
			{ID: 1, QuotaID: 3, AvailableBytes: 400 * mb, CreatedAt: 10},
		}}
	effects, err := PlanRadiusQuotaUsageDebits(8, 700*mb, []RadiusQuotaDebitCandidate{candidate})
	if err != nil {
		t.Fatal(err)
	}
	if len(effects) != 2 || effects[0].CreditLotID != 1 || effects[0].Bytes != 400*mb ||
		effects[1].CreditLotID != 2 || effects[1].Bytes != 300*mb {
		t.Fatalf("oldest-lot order incorrect: %+v", effects)
	}
	candidate.GroupID = 9
	if _, err := PlanRadiusQuotaUsageDebits(8, 1, []RadiusQuotaDebitCandidate{candidate}); !errors.Is(err, ErrRadiusQuotaDebitPlan) {
		t.Fatalf("cross-group candidate error=%v", err)
	}
}

func TestPlanRadiusQuotaUsageDebitsRejectsInsufficientCreditWithoutPartialPlan(t *testing.T) {
	candidate := RadiusQuotaDebitCandidate{AllocationID: 1, AccountID: 2, QuotaID: 3, OwnerUserID: 4,
		GroupID: 8, AvailableBytes: 50, Lots: []RadiusQuotaDebitLot{{ID: 1, QuotaID: 3, AvailableBytes: 50}}}
	if effects, err := PlanRadiusQuotaUsageDebits(8, 51, []RadiusQuotaDebitCandidate{candidate}); !errors.Is(err, ErrRadiusQuotaDebitPlan) || effects != nil {
		t.Fatalf("partial/invalid plan returned effects=%+v err=%v", effects, err)
	}
}

func TestPlanRadiusQuotaUsageDebitsAllowsSameLotToFundDifferentAllocations(t *testing.T) {
	candidates := []RadiusQuotaDebitCandidate{
		{AllocationID:1,AccountID:9,QuotaID:3,OwnerUserID:7,GroupID:4,AvailableBytes:40,Lots:[]RadiusQuotaDebitLot{{ID:5,QuotaID:3,AvailableBytes:40}}},
		{AllocationID:2,AccountID:9,QuotaID:3,OwnerUserID:7,GroupID:4,AvailableBytes:40,Lots:[]RadiusQuotaDebitLot{{ID:5,QuotaID:3,AvailableBytes:40}}},
	}
	effects,err:=PlanRadiusQuotaUsageDebits(4,70,candidates)
	if err!=nil { t.Fatal(err) }
	if len(effects)!=2 || effects[0].CreditLotID!=5 || effects[1].CreditLotID!=5 || effects[0].Bytes+effects[1].Bytes!=70 {
		t.Fatalf("shared lot provenance not split across allocations: %+v",effects)
	}
}
