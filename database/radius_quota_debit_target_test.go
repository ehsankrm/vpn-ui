package database

import (
	"errors"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func radiusDebitTargetDB(t *testing.T) (*gorm.DB, model.QuotaAllocation, model.QuotaCreditLot) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:radius-debit-target-"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaAllocation{}, &model.QuotaCreditLot{}); err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{OwnerUserID: 71, Name: "silver", GroupID: 8, State: "active"}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: 42, GroupID: 8,
		AssignedBytes: 1000, ReservedBytes: 100, ConsumedBytes: 200, State: "active"}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "lot-1", QuotaID: quota.Id, OwnerUserID: quota.OwnerUserID,
		GrantedBytes: 1000, AvailableBytes: 700, State: "available"}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	return db, allocation, lot
}

func TestInspectRadiusQuotaDebitTargetExactTuple(t *testing.T) {
	db, allocation, lot := radiusDebitTargetDB(t)
	got, err := InspectRadiusQuotaDebitTarget(db, allocation.Id, 42, 8, lot.Id, 500, time.Unix(100, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got.AllocationID != allocation.Id || got.AccountID != 42 || got.GroupID != 8 ||
		got.QuotaID != allocation.QuotaID || got.OwnerUserID != 71 ||
		got.AllocationAvailableBytes != 700 || got.CreditLotID != lot.Id || got.CreditLotAvailableBytes != 700 {
		t.Fatalf("unexpected debit target: %+v", got)
	}
	var afterAllocation model.QuotaAllocation
	var afterLot model.QuotaCreditLot
	if err := db.First(&afterAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&afterLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if afterAllocation.ConsumedBytes != allocation.ConsumedBytes || afterLot.AvailableBytes != lot.AvailableBytes {
		t.Fatal("read-only inspection changed quota balances")
	}
}

func TestInspectRadiusQuotaDebitTargetRejectsMismatchesAndInsufficientBalances(t *testing.T) {
	tests := []struct {
		name               string
		mutate             func(*gorm.DB, model.QuotaAllocation, model.QuotaCreditLot)
		accountID, groupID int
		bytes              int64
		want               error
	}{
		{name: "wrong account", accountID: 99, groupID: 8, bytes: 1, want: ErrRadiusQuotaDebitTargetUnavailable},
		{name: "wrong group", accountID: 42, groupID: 9, bytes: 1, want: ErrRadiusQuotaDebitTargetUnavailable},
		{name: "allocation insufficient", accountID: 42, groupID: 8, bytes: 701, want: ErrRadiusQuotaDebitTargetInsufficient},
		{name: "lot insufficient", accountID: 42, groupID: 8, bytes: 701, mutate: func(db *gorm.DB, allocation model.QuotaAllocation, lot model.QuotaCreditLot) {
			db.Model(&model.QuotaAllocation{}).Where("id = ?", allocation.Id).Update("consumed_bytes", 0)
			db.Model(&model.QuotaCreditLot{}).Where("id = ?", lot.Id).Update("available_bytes", 600)
		}, want: ErrRadiusQuotaDebitTargetInsufficient},
		{name: "expired allocation", accountID: 42, groupID: 8, bytes: 1, mutate: func(db *gorm.DB, a model.QuotaAllocation, _ model.QuotaCreditLot) {
			db.Model(&model.QuotaAllocation{}).Where("id = ?", a.Id).Update("expires_at", int64(100))
		}, want: ErrRadiusQuotaDebitTargetUnavailable},
		{name: "wrong owner lot", accountID: 42, groupID: 8, bytes: 1, mutate: func(db *gorm.DB, _ model.QuotaAllocation, lot model.QuotaCreditLot) {
			db.Model(&model.QuotaCreditLot{}).Where("id = ?", lot.Id).Update("owner_user_id", 72)
		}, want: ErrRadiusQuotaDebitTargetUnavailable},
		{name: "negative granted projection", accountID: 42, groupID: 8, bytes: 1, mutate: func(db *gorm.DB, _ model.QuotaAllocation, lot model.QuotaCreditLot) {
			db.Model(&model.QuotaCreditLot{}).Where("id = ?", lot.Id).Update("granted_bytes", -1)
		}, want: ErrRadiusQuotaDebitTargetUnavailable},
		{name: "negative reserved projection", accountID: 42, groupID: 8, bytes: 1, mutate: func(db *gorm.DB, _ model.QuotaAllocation, lot model.QuotaCreditLot) {
			db.Model(&model.QuotaCreditLot{}).Where("id = ?", lot.Id).Update("reserved_bytes", -1)
		}, want: ErrRadiusQuotaDebitTargetUnavailable},
		{name: "negative consumed projection", accountID: 42, groupID: 8, bytes: 1, mutate: func(db *gorm.DB, _ model.QuotaAllocation, lot model.QuotaCreditLot) {
			db.Model(&model.QuotaCreditLot{}).Where("id = ?", lot.Id).Update("consumed_bytes", -1)
		}, want: ErrRadiusQuotaDebitTargetUnavailable},
		{name: "negative revoked projection", accountID: 42, groupID: 8, bytes: 1, mutate: func(db *gorm.DB, _ model.QuotaAllocation, lot model.QuotaCreditLot) {
			db.Model(&model.QuotaCreditLot{}).Where("id = ?", lot.Id).Update("revoked_bytes", -1)
		}, want: ErrRadiusQuotaDebitTargetUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, allocation, lot := radiusDebitTargetDB(t)
			if tc.mutate != nil {
				tc.mutate(db, allocation, lot)
			}
			_, err := InspectRadiusQuotaDebitTarget(db, allocation.Id, tc.accountID, tc.groupID, lot.Id, tc.bytes, time.Unix(200, 0))
			if !errors.Is(err, tc.want) {
				t.Fatalf("error=%v want %v", err, tc.want)
			}
		})
	}
}

func TestInspectRadiusQuotaDebitTargetRejectsInvalidInput(t *testing.T) {
	if _, err := InspectRadiusQuotaDebitTarget(nil, 1, 1, 1, 1, 1, time.Now()); !errors.Is(err, ErrRadiusQuotaDebitTargetInput) {
		t.Fatalf("error=%v want invalid input", err)
	}
	db, allocation, lot := radiusDebitTargetDB(t)
	if _, err := InspectRadiusQuotaDebitTarget(db, allocation.Id, 42, 8, lot.Id, 0, time.Now()); !errors.Is(err, ErrRadiusQuotaDebitTargetInput) {
		t.Fatalf("error=%v want invalid input", err)
	}
}

func TestInspectRadiusQuotaDebitTargetAcceptsExplicitMultiGroupScope(t *testing.T) {
	db, allocation, lot := radiusDebitTargetDB(t)
	if err := db.Model(&model.Quota{}).Where("id = ?", allocation.QuotaID).Update("group_id", 0).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{8, 9} {
		if err := db.Create(&model.QuotaGroupScope{QuotaID: allocation.QuotaID, GroupID: groupID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&model.QuotaAllocation{}).Where("id = ?", allocation.Id).Update("group_id", 0).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{8, 9} {
		if _, err := InspectRadiusQuotaDebitTarget(db, allocation.Id, 42, groupID, lot.Id, 1, time.Unix(300, 0)); err != nil {
			t.Fatalf("group %d should be allowed: %v", groupID, err)
		}
	}
	if _, err := InspectRadiusQuotaDebitTarget(db, allocation.Id, 42, 10, lot.Id, 1, time.Unix(300, 0)); !errors.Is(err, ErrRadiusQuotaDebitTargetUnavailable) {
		t.Fatalf("unassigned group error=%v", err)
	}
}

func TestInspectRadiusQuotaDebitTargetAcceptsSharedScopeWithAnchorAllocationGroup(t *testing.T) {
	db, allocation, lot := radiusDebitTargetDB(t)
	// The allocation keeps its first group as a legacy anchor while the quota
	// explicitly covers a second group. Both group memberships share one allocation.
	if err := db.Create(&model.QuotaGroupScope{QuotaID: allocation.QuotaID, GroupID: 8}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: allocation.QuotaID, GroupID: 9}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRadiusQuotaDebitTarget(db, allocation.Id, 42, 9, lot.Id, 1, time.Unix(300, 0)); err != nil {
		t.Fatalf("explicit scope must authorize the second group despite the allocation anchor: %v", err)
	}
}

func TestInspectRadiusQuotaDebitTargetReturnsAuthenticatedGroupForSharedScope(t *testing.T) {
	db, allocation, lot := radiusDebitTargetDB(t)
	if err := db.Model(&model.Quota{}).Where("id = ?", allocation.QuotaID).Update("group_id", 0).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: allocation.QuotaID, GroupID: 8}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: allocation.QuotaID, GroupID: 9}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.QuotaAllocation{}).Where("id = ?", allocation.Id).Update("group_id", 0).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{8, 9} {
		got, err := InspectRadiusQuotaDebitTarget(db, allocation.Id, 42, groupID, lot.Id, 1, time.Unix(300, 0))
		if err != nil {
			t.Fatalf("group %d: %v", groupID, err)
		}
		if got.GroupID != groupID {
			t.Fatalf("group identity lost: got %d want %d", got.GroupID, groupID)
		}
	}
}
