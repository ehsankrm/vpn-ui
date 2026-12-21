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


func TestQuotaMaintenanceQueuesThresholdAlertsWhileTelegramOffline(t *testing.T) {
	if err := database.InitDB(t.TempDir() + "/quota-alert-maintenance.db"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	db := database.GetDB()
	if db == nil { t.Fatal("database unavailable after initialization") }
	if err := db.AutoMigrate(&model.QuotaNotification{}, &model.QuotaAlertSetting{}, &model.TelegramManager{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	owner := model.User{Id: 9911, Username: "offline-alert-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{Id: 9912, OwnerUserID: owner.Id, Name: "low-balance", GroupID: 1, State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaCreditLot{LotKey:"offline-alert-lot", QuotaID:quota.Id, OwnerUserID:owner.Id, GrantedBytes:1, AvailableBytes:1, State:model.QuotaLotAvailable, CreatedAt:now}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaLedgerEntry{IdempotencyKey:"offline-alert-grant", OwnerUserID:owner.Id, QuotaID:quota.Id, EntryType:"grant", DeltaBytes:1, CreatedAt:now}).Error; err != nil { t.Fatal(err) }

	job := &XrayTrafficJob{radiusService:&service.RadiusService{}}
	job.reconcileQuotaMaintenance(now)
	var queued model.QuotaNotification
	if err := db.Where("quota_id = ? AND event_type = ?", quota.Id, model.QuotaAlertEventVolumeLow).First(&queued).Error; err != nil {
		t.Fatalf("expected threshold notification to be durably queued while Telegram is offline: %v", err)
	}
	if queued.State != model.QuotaNotificationPending {
		t.Fatalf("expected pending outbox state, got %q", queued.State)
	}
}
