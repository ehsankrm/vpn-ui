package database

import (
	"errors"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestQuotaDashboardNonAdminCannotReadAnotherOwnersQuota(t *testing.T) {
	if err := InitDB(t.TempDir() + "/quota_dashboard_owner_isolation.db"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CloseDB() })
	db := GetDB()

	ownerA := &model.User{Id: 9401, Username: "quota-owner-a"}
	ownerB := &model.User{Id: 9402, Username: "quota-owner-b"}
	for _, user := range []*model.User{ownerA, ownerB} {
		if err := db.Create(user).Error; err != nil {
			t.Fatal(err)
		}
	}
	quotas := []model.Quota{
		{Id: 9411, OwnerUserID: ownerA.Id, Name: "owner-a-quota", State: model.QuotaStateActive, CreatedAt: 1},
		{Id: 9412, OwnerUserID: ownerB.Id, Name: "owner-b-quota", State: model.QuotaStateActive, CreatedAt: 1},
	}
	if err := db.Create(&quotas).Error; err != nil {
		t.Fatal(err)
	}

	dashboard, err := GetQuotaDashboard(db, ownerA, 0, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(dashboard.Quotas) != 1 || dashboard.Quotas[0].OwnerUserID != ownerA.Id {
		t.Fatalf("owner A dashboard leaked or omitted rows: %+v", dashboard.Quotas)
	}
	if _, err := GetQuotaDashboard(db, ownerA, ownerB.Id, false, 0); !errors.Is(err, ErrQuotaDashboardAccessDenied) {
		t.Fatalf("cross-owner filter error=%v, want %v", err, ErrQuotaDashboardAccessDenied)
	}
}
