package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func radiusQuotaAttributionTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "radius-quota-attribution.db")+sqliteDSNParams), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.Account{}, &model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaAllocation{}, &model.QuotaAllocationSource{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestRadiusQuotaAttributionResolvesAccountAndExactGroup(t *testing.T) {
	db := radiusQuotaAttributionTestDB(t)
	now := time.Unix(2000, 0)
	account := model.Account{Email: "Alice@example.com"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}

	quotas := []model.Quota{
		{OwnerUserID: 10, Name: "silver", GroupID: 7, State: "active"},
		{OwnerUserID: 11, Name: "bronze", GroupID: 7, State: "active"},
		{OwnerUserID: 12, Name: "other-group", GroupID: 8, State: "active"},
		{OwnerUserID: 13, Name: "disabled-quota", GroupID: 7, State: "disabled"},
		{OwnerUserID: 14, Name: "expired-allocation", GroupID: 7, State: "active"},
	}
	for i := range quotas {
		if err := db.Create(&quotas[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	allocations := []model.QuotaAllocation{
		{QuotaID: quotas[0].Id, AccountID: account.Id, AccountEmail: "stale-cache@example.com", GroupID: 7, Priority: 20, AssignedBytes: 1000, State: "active"},
		{QuotaID: quotas[1].Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: 7, Priority: 10, AssignedBytes: 2000, State: "active"},
		{QuotaID: quotas[2].Id, AccountID: account.Id, GroupID: 8, State: "active"},
		{QuotaID: quotas[3].Id, AccountID: account.Id, GroupID: 7, State: "active"},
		{QuotaID: quotas[4].Id, AccountID: account.Id, GroupID: 7, State: "active", ExpiresAt: now.Unix()},
	}
	for i := range allocations {
		if err := db.Create(&allocations[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	// A future expiry on an unrelated account/group must not bypass the account,
	// group, quota-state, or owner predicates through SQL OR precedence.
	foreignAccount := model.Account{Email: "mallory@example.com"}
	if err := db.Create(&foreignAccount).Error; err != nil {
		t.Fatal(err)
	}
	foreignQuota := model.Quota{OwnerUserID: 99, Name: "foreign-group", GroupID: 99, State: "active"}
	if err := db.Create(&foreignQuota).Error; err != nil {
		t.Fatal(err)
	}
	foreignAllocation := model.QuotaAllocation{
		QuotaID: foreignQuota.Id, AccountID: foreignAccount.Id, GroupID: 99,
		State: "active", ExpiresAt: now.Unix() + 3600,
	}
	if err := db.Create(&foreignAllocation).Error; err != nil {
		t.Fatal(err)
	}

	got, err := ListRadiusQuotaCandidates(db, "  ALICE@EXAMPLE.COM ", 7, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("candidate count=%d, want 2: %+v", len(got), got)
	}
	if got[0].QuotaID != quotas[0].Id || got[1].QuotaID != quotas[1].Id {
		t.Fatalf("unexpected quota candidates: %+v", got)
	}
	for _, candidate := range got {
		if candidate.AccountID != account.Id || candidate.AccountEmail != account.Email || candidate.GroupID != 7 || candidate.OwnerUserID == 0 {
			t.Fatalf("candidate identity was not resolved canonically: %+v", candidate)
		}
	}
}

func TestRadiusQuotaAttributionPreservesMultipleQuotaCandidates(t *testing.T) {
	db := radiusQuotaAttributionTestDB(t)
	now := time.Unix(3000, 0)
	account := model.Account{Email: "multi@example.com"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"silver", "bronze"} {
		q := model.Quota{OwnerUserID: 5, Name: name, GroupID: 9, State: "active"}
		if err := db.Create(&q).Error; err != nil {
			t.Fatal(err)
		}
		a := model.QuotaAllocation{QuotaID: q.Id, AccountID: account.Id, GroupID: 9, State: "active"}
		if err := db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
	}
	got, err := ListRadiusQuotaCandidates(db, account.Email, 9, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("multiple quota candidates were not preserved: %+v", got)
	}
	none, err := ListRadiusQuotaCandidates(db, account.Email, 10, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("wrong-group allocations leaked into result: %+v", none)
	}
}

func TestRadiusQuotaAttributionRejectsIncompleteIdentity(t *testing.T) {
	db := radiusQuotaAttributionTestDB(t)
	if _, err := ListRadiusQuotaCandidates(db, "", 7, time.Now()); err != ErrRadiusQuotaAttributionInput {
		t.Fatalf("empty identity error=%v", err)
	}
	if _, err := ListRadiusQuotaCandidates(db, "client@example.com", 0, time.Now()); err != ErrRadiusQuotaAttributionInput {
		t.Fatalf("empty group error=%v", err)
	}
	if _, err := ListRadiusQuotaCandidates(nil, "client@example.com", 7, time.Now()); err != ErrRadiusQuotaAttributionInput {
		t.Fatalf("nil DB error=%v", err)
	}
}

func TestRadiusQuotaAttributionRejectsCaseFoldedDuplicateAccounts(t *testing.T) {
	db := radiusQuotaAttributionTestDB(t)
	first := model.Account{Email: "duplicate@example.com"}
	second := model.Account{Email: "DUPLICATE@example.com"}
	if err := db.Create(&first).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&second).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := ListRadiusQuotaCandidates(db, "duplicate@example.com", 7, time.Unix(4000, 0)); err != ErrRadiusQuotaAttributionAmbiguous {
		t.Fatalf("ambiguous account mapping error=%v", err)
	}
}

func TestRadiusQuotaAttributionSupportsMultipleGroupsPerQuota(t *testing.T) {
	db := radiusQuotaAttributionTestDB(t)
	now := time.Unix(5000, 0)
	account := model.Account{Email: "multi-group@example.com"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{OwnerUserID: 31, Name: "custom-name", GroupID: 0, State: "active", CreatedAt: 10}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{41, 42, 43} {
		if err := db.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: groupID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, GroupID: 41, AssignedBytes: 1000, State: "active"}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{41, 42, 43} {
		got, err := ListRadiusQuotaCandidates(db, account.Email, groupID, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].QuotaID != quota.Id || got[0].GroupID != groupID {
			t.Fatalf("group %d did not resolve: %+v", groupID, got)
		}
	}
	got, err := ListRadiusQuotaCandidates(db, account.Email, 44, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("unassigned group matched: %+v", got)
	}
}

func TestRadiusQuotaAttributionOrdersSameGroupByQuotaAgeNotLabelOrPriority(t *testing.T) {
	db := radiusQuotaAttributionTestDB(t)
	now := time.Unix(6000, 0)
	account := model.Account{Email: "age-order@example.com"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	newer := model.Quota{OwnerUserID: 77, Name: "Bronze2", GroupID: 15, State: "active", CreatedAt: 200}
	older := model.Quota{OwnerUserID: 77, Name: "Custom-Name", GroupID: 15, State: "active", CreatedAt: 100}
	if err := db.Create(&newer).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&older).Error; err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		quota    model.Quota
		priority int
	}{{newer, -100}, {older, 999}} {
		a := model.QuotaAllocation{QuotaID: item.quota.Id, AccountID: account.Id, GroupID: 15, Priority: item.priority, State: "active"}
		if err := db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
	}
	got, err := ListRadiusQuotaCandidates(db, account.Email, 15, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].QuotaID != older.Id || got[1].QuotaID != newer.Id {
		t.Fatalf("same-group quotas must be oldest-first regardless of custom name or allocation priority: %+v", got)
	}
}
