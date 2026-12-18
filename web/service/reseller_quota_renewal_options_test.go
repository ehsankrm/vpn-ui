package service

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// renewalOptionsFixture builds the ownership and ledger rows the options endpoint
// is allowed to expose. The manager owns the source lots; the reseller owns only
// the destination quotas.
func renewalOptionsFixture(t *testing.T) (*ResellerService, *model.User, *model.User, model.Quota, model.Quota) {
	t.Helper()
	newInboundDB(t)
	db := database.GetDB()
	manager := &model.User{Username: "renewal-manager", Password: "x", Enable: true, IsSuperAdmin: true}
	reseller := &model.User{Username: "renewal-reseller", Password: "x", Enable: true, IsReseller: true}
	for _, user := range []*model.User{manager, reseller} {
		if err := db.Create(user).Error; err != nil {
			t.Fatalf("create user: %v", err)
		}
	}
	if err := db.Create(&model.ResellerProfile{UserId: reseller.Id, CreatedBy: manager.Id}).Error; err != nil {
		t.Fatalf("create reseller profile: %v", err)
	}
	source := model.Quota{OwnerUserID: manager.Id, Name: "manager-custom-name", State: model.QuotaStateActive}
	destination := model.Quota{OwnerUserID: reseller.Id, Name: "reseller-custom-name", State: model.QuotaStateActive}
	for _, quota := range []*model.Quota{&source, &destination} {
		if err := db.Create(quota).Error; err != nil {
			t.Fatalf("create quota: %v", err)
		}
	}
	for _, quota := range []*model.Quota{&source, &destination} {
		for _, groupID := range []int{4, 8} {
			if err := db.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: groupID}).Error; err != nil {
				t.Fatalf("create quota group scope: %v", err)
			}
		}
	}
	return &ResellerService{}, manager, reseller, source, destination
}

func seedRenewalOptionsLot(t *testing.T, quota model.Quota, ownerID int, key string, available, expires int64) model.QuotaCreditLot {
	t.Helper()
	lot := model.QuotaCreditLot{
		LotKey: key, QuotaID: quota.Id, OwnerUserID: ownerID, GrantedByUserID: ownerID,
		GrantedBytes: available, AvailableBytes: available, ExpiresAt: expires,
		State: model.QuotaLotAvailable,
	}
	if err := database.GetDB().Create(&lot).Error; err != nil {
		t.Fatalf("create credit lot: %v", err)
	}
	return lot
}

func TestQuotaCreditRenewalOptionsExposeOnlySpendableMatchingManagerLots(t *testing.T) {
	rs, manager, reseller, source, destination := renewalOptionsFixture(t)
	now := time.Now().Unix()
	valid := seedRenewalOptionsLot(t, source, manager.Id, "valid", 900, 0)
	seedRenewalOptionsLot(t, source, manager.Id, "expired", 800, now-1)
	seedRenewalOptionsLot(t, source, manager.Id, "foreign-owner", 700, 0)
	if err := database.GetDB().Model(&model.QuotaCreditLot{}).Where("lot_key = ?", "foreign-owner").
		Update("owner_user_id", reseller.Id).Error; err != nil {
		t.Fatal(err)
	}
	seedRenewalOptionsLot(t, source, manager.Id, "inconsistent", 600, 0)
	if err := database.GetDB().Model(&model.QuotaCreditLot{}).Where("lot_key = ?", "inconsistent").
		Updates(map[string]any{"granted_bytes": 100, "available_bytes": 600}).Error; err != nil {
		t.Fatal(err)
	}

	got, err := rs.QuotaCreditRenewalOptions(manager, reseller.Id)
	if err != nil {
		t.Fatalf("QuotaCreditRenewalOptions: %v", err)
	}
	if len(got.Sources) != 1 || got.Sources[0].ID != source.Id {
		t.Fatalf("sources = %+v; want only manager's eligible source quota", got.Sources)
	}
	if len(got.Sources[0].Lots) != 1 || got.Sources[0].Lots[0].ID != valid.Id ||
		got.Sources[0].Lots[0].AvailableBytes != 900 {
		t.Fatalf("lots = %+v; expired, foreign-owner, and inconsistent lots must be hidden", got.Sources[0].Lots)
	}
	if len(got.Destinations) != 1 || got.Destinations[0].ID != destination.Id {
		t.Fatalf("destinations = %+v; want only the selected reseller's active quota", got.Destinations)
	}
	if len(got.Sources[0].CompatibleDestinationQuotaIDs) != 1 ||
		got.Sources[0].CompatibleDestinationQuotaIDs[0] != destination.Id {
		t.Fatalf("compatible destinations = %v; want the exact-scope reseller quota",
			got.Sources[0].CompatibleDestinationQuotaIDs)
	}
	_ = reseller
}

func TestQuotaCreditRenewalOptionsExcludeMismatchedAndInactiveDestinations(t *testing.T) {
	rs, manager, reseller, source, _ := renewalOptionsFixture(t)
	db := database.GetDB()
	mismatch := model.Quota{OwnerUserID: reseller.Id, Name: "different-groups", State: model.QuotaStateActive}
	inactive := model.Quota{OwnerUserID: reseller.Id, Name: "inactive", State: "disabled"}
	for _, quota := range []*model.Quota{&mismatch, &inactive} {
		if err := db.Create(quota).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Where("quota_id = ?", func() int {
		var original model.Quota
		if err := db.Where("owner_user_id = ?", reseller.Id).First(&original).Error; err != nil {
			t.Fatal(err)
		}
		return original.Id
	}()).Delete(&model.QuotaGroupScope{}).Error; err != nil {
		t.Fatal(err)
	}
	var original model.Quota
	if err := db.Where("owner_user_id = ?", reseller.Id).First(&original).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: original.Id, GroupID: 4}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: mismatch.Id, GroupID: 4}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: inactive.Id, GroupID: 4}).Error; err != nil {
		t.Fatal(err)
	}
	seedRenewalOptionsLot(t, source, manager.Id, "source-credit", 1000, 0)

	got, err := rs.QuotaCreditRenewalOptions(manager, reseller.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Destinations) != 2 {
		t.Fatalf("destinations = %+v; inactive quota must not be listed", got.Destinations)
	}
	if len(got.Sources) != 0 {
		t.Fatalf("sources = %+v; no exact-scope destination exists", got.Sources)
	}
}

func TestQuotaCreditRenewalOptionsUseLegacySingleGroupScope(t *testing.T) {
	rs, manager, reseller, _, _ := renewalOptionsFixture(t)
	db := database.GetDB()
	// Remove the fixture's scoped rows and make both quotas use the legacy GroupID.
	var quotas []model.Quota
	if err := db.Where("owner_user_id IN ?", []int{manager.Id, reseller.Id}).Order("id ASC").Find(&quotas).Error; err != nil {
		t.Fatal(err)
	}
	if len(quotas) != 2 {
		t.Fatalf("quotas = %d; want source and destination", len(quotas))
	}
	if err := db.Where("quota_id IN ?", []int{quotas[0].Id, quotas[1].Id}).Delete(&model.QuotaGroupScope{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Quota{}).Where("id IN ?", []int{quotas[0].Id, quotas[1].Id}).Update("group_id", 17).Error; err != nil {
		t.Fatal(err)
	}
	seedRenewalOptionsLot(t, quotas[0], manager.Id, "legacy-source-credit", 500, 0)

	got, err := rs.QuotaCreditRenewalOptions(manager, reseller.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sources) != 1 || len(got.Destinations) != 1 ||
		len(got.Sources[0].GroupIDs) != 1 || got.Sources[0].GroupIDs[0] != 17 ||
		len(got.Sources[0].CompatibleDestinationQuotaIDs) != 1 ||
		got.Sources[0].CompatibleDestinationQuotaIDs[0] != quotas[1].Id {
		t.Fatalf("legacy GroupID fallback did not preserve matching scope: %+v", got)
	}
}

func TestQuotaCreditRenewalOptionsDoNotExposeAnotherManagersReseller(t *testing.T) {
	rs, manager, reseller, source, _ := renewalOptionsFixture(t)
	if err := database.GetDB().Model(&model.ResellerProfile{}).
		Where("user_id = ?", reseller.Id).Update("created_by", manager.Id+1000).Error; err != nil {
		t.Fatal(err)
	}
	seedRenewalOptionsLot(t, source, manager.Id, "must-not-leak", 500, 0)
	got, err := rs.QuotaCreditRenewalOptions(&model.User{Id: manager.Id + 1000}, reseller.Id)
	if err == nil {
		t.Fatalf("unrelated manager received options for an unowned reseller: %+v", got)
	}
	if len(got.Sources) != 0 || len(got.Destinations) != 0 {
		t.Fatalf("unauthorized options leaked data: %+v", got)
	}
}
