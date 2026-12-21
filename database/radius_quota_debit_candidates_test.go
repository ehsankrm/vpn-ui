package database

import (
	"path/filepath"
	"fmt"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func radiusDebitCandidatesDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "radius-debit-candidates.db")+sqliteDSNParams), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.Quota{}, &model.QuotaCreditLot{}, &model.QuotaAllocationSource{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestLoadRadiusQuotaDebitCandidatesFiltersExpiredAndForeignLots(t *testing.T) {
	db := radiusDebitCandidatesDB(t)
	now := time.Unix(1000, 0)
	quota := model.Quota{OwnerUserID: 7, Name: "custom", GroupID: 8, State: model.QuotaStateActive, CreatedAt: 50}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	lots := []model.QuotaCreditLot{
		{LotKey: "old", QuotaID: quota.Id, OwnerUserID: 7, AvailableBytes: 40, State: model.QuotaLotAvailable, CreatedAt: 10},
		{LotKey: "new", QuotaID: quota.Id, OwnerUserID: 7, AvailableBytes: 60, State: model.QuotaLotAvailable, CreatedAt: 20},
		{LotKey: "expired", QuotaID: quota.Id, OwnerUserID: 7, AvailableBytes: 500, State: model.QuotaLotAvailable, ExpiresAt: 999, CreatedAt: 5},
		{LotKey: "foreign", QuotaID: quota.Id, OwnerUserID: 99, AvailableBytes: 500, State: model.QuotaLotAvailable, CreatedAt: 1},
		{LotKey: "revoked", QuotaID: quota.Id, OwnerUserID: 7, AvailableBytes: 500, State: model.QuotaLotRevoked, CreatedAt: 2},
	}
	for i := range lots {
		if err := db.Create(&lots[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	input := []RadiusQuotaCandidate{{AllocationID: 3, AccountID: 4, QuotaID: quota.Id, OwnerUserID: 7, GroupID: 8,
		AssignedBytes: 150, ReservedBytes: 10, ConsumedBytes: 5, AllocationState: model.QuotaAllocationActive, QuotaState: model.QuotaStateActive}}
	got, err := LoadRadiusQuotaDebitCandidates(db, input, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("candidate count=%d want 1", len(got))
	}
	if got[0].AvailableBytes != 100 || got[0].QuotaCreatedAt != 50 || len(got[0].Lots) != 2 {
		t.Fatalf("unexpected spendable candidate: %+v", got[0])
	}
	if got[0].Lots[0].ID != lots[0].Id || got[0].Lots[1].ID != lots[1].Id {
		t.Fatalf("eligible lots not ordered oldest first: %+v", got[0].Lots)
	}
}

func TestLoadRadiusQuotaDebitCandidatesCapsByAllocationAndRejectsBadBalances(t *testing.T) {
	db := radiusDebitCandidatesDB(t)
	quota := model.Quota{OwnerUserID: 5, Name: "quota", State: model.QuotaStateActive, CreatedAt: 1}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "lot", QuotaID: quota.Id, OwnerUserID: 5, AvailableBytes: 200, State: model.QuotaLotAvailable}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	candidate := RadiusQuotaCandidate{AllocationID: 1, AccountID: 2, QuotaID: quota.Id, OwnerUserID: 5, GroupID: 9,
		AssignedBytes: 100, ReservedBytes: 20, ConsumedBytes: 10, AllocationState: model.QuotaAllocationActive, QuotaState: model.QuotaStateActive}
	got, err := LoadRadiusQuotaDebitCandidates(db, []RadiusQuotaCandidate{candidate}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].AvailableBytes != 70 {
		t.Fatalf("allocation cap not applied: %+v", got)
	}
	candidate.ReservedBytes = 101
	if _, err := LoadRadiusQuotaDebitCandidates(db, []RadiusQuotaCandidate{candidate}, time.Now()); err == nil {
		t.Fatal("inconsistent allocation balance accepted")
	}
}

func TestLoadRadiusQuotaDebitCandidatesReturnsEmptyForNoSpendableLots(t *testing.T) {
	db := radiusDebitCandidatesDB(t)
	quota := model.Quota{OwnerUserID: 5, Name: "quota", State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	candidate := RadiusQuotaCandidate{AllocationID: 1, AccountID: 2, QuotaID: quota.Id, OwnerUserID: 5, GroupID: 9,
		AssignedBytes: 100, AllocationState: model.QuotaAllocationActive, QuotaState: model.QuotaStateActive}
	got, err := LoadRadiusQuotaDebitCandidates(db, []RadiusQuotaCandidate{candidate}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("empty quota produced spendable candidate: %+v", got)
	}
}

func TestLoadRadiusQuotaDebitCandidatesDoesNotGuessPreDeductedLotProvenance(t *testing.T) {
	db := radiusDebitCandidatesDB(t)
	quota := model.Quota{OwnerUserID: 7, Name: "multi-lot", GroupID: 8, State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	for _, lot := range []model.QuotaCreditLot{
		{LotKey: "source-a", QuotaID: quota.Id, OwnerUserID: 7, AvailableBytes: 0, ConsumedBytes: 0, State: model.QuotaLotAvailable, CreatedAt: 10},
		{LotKey: "source-b", QuotaID: quota.Id, OwnerUserID: 7, AvailableBytes: 25, State: model.QuotaLotAvailable, CreatedAt: 20},
	} {
		if err := db.Create(&lot).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AutoMigrate(&model.QuotaLedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "allocation-funded-from-multiple-lots",
		OwnerUserID: 7, QuotaID: quota.Id, AllocationID: 3, AccountID: 4,
		EntryType: "client_allocate", DeltaBytes: 0,
	}).Error; err != nil {
		t.Fatal(err)
	}
	input := []RadiusQuotaCandidate{{
		AllocationID: 3, AccountID: 4, QuotaID: quota.Id, OwnerUserID: 7, GroupID: 8,
		AssignedBytes: 100, ConsumedBytes: 10, AllocationState: model.QuotaAllocationActive,
		QuotaState: model.QuotaStateActive,
	}}
	got, err := LoadRadiusQuotaDebitCandidates(db, input, time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("pre-deducted allocation was assigned guessed lot provenance: %+v", got)
	}
}

func TestLoadRadiusQuotaDebitCandidatesUsesPersistedSlicesAndAllowsSharedQuotaAndLot(t *testing.T) {
	db := radiusDebitCandidatesDB(t)
	if err := db.AutoMigrate(&model.QuotaAllocationSource{}, &model.QuotaLedgerEntry{}); err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: 7, Name: "shared", GroupID: 8, State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{LotKey:"shared-lot",QuotaID:quota.Id,OwnerUserID:7,GrantedBytes:100,AvailableBytes:0,State:model.QuotaLotAvailable,CreatedAt:10}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
	for _, id := range []int{11,12} {
		if err := db.Create(&model.QuotaLedgerEntry{IdempotencyKey:fmt.Sprintf("allocated-%d",id),OwnerUserID:7,QuotaID:quota.Id,AllocationID:id,EntryType:"client_allocate"}).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.QuotaAllocationSource{AllocationID:id,CreditLotID:lot.Id,AssignedBytes:40,CreatedAt:10}).Error; err != nil { t.Fatal(err) }
	}
	candidates := []RadiusQuotaCandidate{
		{AllocationID:11,AccountID:21,QuotaID:quota.Id,OwnerUserID:7,GroupID:8,AssignedBytes:40,AllocationState:model.QuotaAllocationActive,QuotaState:model.QuotaStateActive},
		{AllocationID:12,AccountID:22,QuotaID:quota.Id,OwnerUserID:7,GroupID:8,AssignedBytes:40,AllocationState:model.QuotaAllocationActive,QuotaState:model.QuotaStateActive},
	}
	got, err := LoadRadiusQuotaDebitCandidates(db,candidates,time.Unix(1000,0))
	if err != nil { t.Fatal(err) }
	if len(got)!=2 || len(got[0].Lots)!=1 || len(got[1].Lots)!=1 || got[0].Lots[0].ID!=lot.Id || got[1].Lots[0].ID!=lot.Id {
		t.Fatalf("persisted source slices not loaded for both allocations: %+v",got)
	}
}
