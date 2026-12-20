package job

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

func TestQuotaMaintenanceReactivatesPeriodSuspendedAllocationWithoutFrontend(t *testing.T) {
	if err := database.InitDB(t.TempDir() + "/quota-maintenance.db"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()
	if db == nil {
		t.Fatal("database unavailable after initialization")
	}

	now := time.Now().Unix()
	owner := model.User{Id: 9901, Username: "quota-maintenance-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{
		Id: 9902, OwnerUserID: owner.Id, Name: "daily rollover",
		DailyLimitBytes: 100, State: model.QuotaStateActive, CreatedAt: now - 86400,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: 9903,
		AccountEmail: "rollover@example.test", AssignedBytes: 1000,
		ConsumedBytes: 100, State: database.QuotaAllocationPeriodSuspended,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "quota-maintenance-yesterday",
		OwnerUserID: owner.Id, QuotaID: quota.Id, AllocationID: allocation.Id,
		EntryType: "usage_debit", DeltaBytes: -100, CreatedAt: now - 86400,
	}).Error; err != nil {
		t.Fatal(err)
	}

	job := &XrayTrafficJob{radiusService: &service.RadiusService{}}
	// Keep this unit test offline; Telegram dispatch is covered by its own service tests.
	job.lastQuotaNotifyUnix.Store(now)
	job.reconcileQuotaMaintenance(now)

	var refreshed model.QuotaAllocation
	if err := db.First(&refreshed, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if refreshed.State != model.QuotaAllocationActive {
		t.Fatalf("period rollover was not reconciled without a frontend: state=%q", refreshed.State)
	}
}
