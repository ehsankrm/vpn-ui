package service

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A period-suspended allocation must not disable a group while a separate
// active quota still grants the same account access to that same group.
func TestQuotaPeriodSuspensionKeepsMembershipWithAnotherActiveQuota(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-multiple-same-group.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(
		&model.Account{},
		&model.AccountInbound{},
		&model.AccountGroup{},
		&model.GroupInbound{},
		&model.ClientGroup{},
		&model.Inbound{},
		&model.Quota{},
		&model.QuotaAllocation{},
	); err != nil {
		t.Fatal(err)
	}

	account := model.Account{Id: 31, Email: "multi-quota@test", UUID: "00000000-0000-4000-8000-000000000031", Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	settings, err := json.Marshal(map[string]any{"clients": []map[string]any{{
		"email": account.Email, "id": account.UUID, "enable": true,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	inbound := model.Inbound{
		Id: 41, Tag: "multi-quota-group", Protocol: model.VLESS,
		Settings: string(settings), StreamSettings: `{"network":"tcp","security":"tls"}`,
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	const groupID = 51 // Deliberately differs from inbound ID to catch ID-space confusion.
	group := model.ClientGroup{ID: groupID, Name: "quota group"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.GroupInbound{GroupID: groupID, InboundID: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: groupID}).Error; err != nil {
		t.Fatal(err)
	}
	manualOff := false
	membership := model.AccountInbound{
		AccountId: account.Id, InboundId: inbound.Id,
		Enable: &manualOff, QuotaSuspended: true,
	}
	if err := db.Create(&membership).Error; err != nil {
		t.Fatal(err)
	}

	quotas := []model.Quota{
		{Id: 301, OwnerUserID: 1, Name: "exhausted quota", State: model.QuotaStateActive},
		{Id: 302, OwnerUserID: 1, Name: "remaining quota", State: model.QuotaStateActive},
	}
	if err := db.Create(&quotas).Error; err != nil {
		t.Fatal(err)
	}
	allocations := []model.QuotaAllocation{
		{QuotaID: 301, AccountID: account.Id, AccountEmail: account.Email, GroupID: groupID, State: database.QuotaAllocationPeriodSuspended, AssignedBytes: 100},
		{QuotaID: 302, AccountID: account.Id, AccountEmail: account.Email, GroupID: inbound.Id, State: model.QuotaAllocationActive, AssignedBytes: 100},
	}
	if err := db.Create(&allocations).Error; err != nil {
		t.Fatal(err)
	}

	var suspended map[int]map[string]bool
	var changed bool
	if err := db.Transaction(func(tx *gorm.DB) error {
		var reconcileErr error
		suspended, changed, reconcileErr = (&AccountService{}).ReconcileQuotaPeriodMemberships(tx)
		return reconcileErr
	}); err != nil {
		t.Fatalf("reconcile memberships with multiple quotas: %v", err)
	}
	if !changed {
		t.Fatal("expected stale quota suspension to be cleared")
	}
	if len(suspended) != 0 {
		t.Fatalf("group should not be suspended while another quota is active: %v", suspended)
	}

	var got model.AccountInbound
	if err := db.Where("account_id = ? AND inbound_id = ?", account.Id, inbound.Id).First(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got.QuotaSuspended {
		t.Fatal("membership remained quota-suspended despite another active quota")
	}
	if got.Enable == nil || *got.Enable {
		t.Fatal("manual disable must remain intact while clearing quota suspension")
	}
}
