package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

func TestTransferOwnershipBatchMovesMultipleClientsAtomically(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner").First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "batch-owner", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	oldOwner := model.User{Username: "batch-old-owner", Enable: true, IsReseller: true, RepresentativeRoleID: role.ID}
	newOwner := model.User{Username: "batch-new-owner", Enable: true, IsReseller: true, RepresentativeRoleID: role.ID}
	for _, user := range []*model.User{&oldOwner, &newOwner} {
		if err := db.Create(user).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ResellerProfile{UserId: user.Id, ConsumptionBased: true, Unlimited: true}).Error; err != nil {
			t.Fatal(err)
		}
	}

	var ids []int
	for i, email := range []string{"batch-transfer-one", "batch-transfer-two"} {
		in, _ := seedTwoInboundAccount(t, svc, email)
		var seededInbounds []model.Inbound
		if err := db.Find(&seededInbounds).Error; err != nil {
			t.Fatal(err)
		}
		for _, seededInbound := range seededInbounds {
			if err := db.Model(&model.Inbound{}).Where("id = ?", seededInbound.Id).Update("tag", "batch-"+email+"-"+seededInbound.Tag).Error; err != nil {
				t.Fatal(err)
			}
		}
		a, err := svc.GetAccountByEmail(email)
		if err != nil {
			t.Fatal(err)
		}
		var traffic xray.ClientTraffic
		if err := db.Where("email = ?", email).First(&traffic).Error; err != nil {
			t.Fatal(err)
		}
		traffic.AllTime = int64(i+3) * gb
		if err := db.Save(&traffic).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ResellerClient{Email: email, UserId: oldOwner.Id, InboundId: in.Id, AllTimeBase: gb}).Error; err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.Id)
	}

	if err := svc.TransferOwnershipBatch(&root, ids, newOwner.Id); err != nil {
		t.Fatal(err)
	}
	var moved int64
	if err := db.Model(&model.ResellerClient{}).Where("user_id = ? AND email IN ?", newOwner.Id, []string{"batch-transfer-one", "batch-transfer-two"}).Count(&moved).Error; err != nil {
		t.Fatal(err)
	}
	if moved != 2 {
		t.Fatalf("moved %d of 2 clients", moved)
	}
	var retained int64
	if err := db.Model(&model.ResellerClient{}).Where("user_id = ? AND email IN ?", oldOwner.Id, []string{"batch-transfer-one", "batch-transfer-two"}).Count(&retained).Error; err != nil || retained != 0 {
		t.Fatalf("old owner retained %d clients: %v", retained, err)
	}
	for _, email := range []string{"batch-transfer-one", "batch-transfer-two"} {
		a, err := svc.GetAccountByEmail(email)
		if err != nil || a == nil || !a.OwnerConfirmed {
			t.Fatalf("account ownership not confirmed for %s: %+v %v", email, a, err)
		}
		var access int64
		if err := db.Model(&model.InboundAccess{}).Where("user_id = ? AND inbound_id IN (SELECT inbound_id FROM account_inbounds WHERE account_id = ?)", newOwner.Id, a.Id).Count(&access).Error; err != nil || access == 0 {
			t.Fatalf("target lacks membership access for %s: %d %v", email, access, err)
		}
	}
	oldProfile, err := (&ResellerService{}).ProfileFor(oldOwner.Id)
	if err != nil || oldProfile.SpentBytes != 5*gb {
		t.Fatalf("old owner consumption was not reconciled: %+v %v", oldProfile, err)
	}
	newProfile, err := (&ResellerService{}).ProfileFor(newOwner.Id)
	if err != nil || newProfile.SpentBytes != 0 {
		t.Fatalf("historical usage charged to new owner: %+v %v", newProfile, err)
	}
}

func TestTransferOwnershipBatchRollsBackEarlierClientsOnMidBatchFailure(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner").First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "batch-rollback", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	oldOwner := model.User{Username: "rollback-old-owner", Enable: true, IsReseller: true, RepresentativeRoleID: role.ID}
	newOwner := model.User{Username: "rollback-new-owner", Enable: true, IsReseller: true, RepresentativeRoleID: role.ID}
	for _, user := range []*model.User{&oldOwner, &newOwner} {
		if err := db.Create(user).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ResellerProfile{UserId: user.Id, ConsumptionBased: true, Unlimited: true}).Error; err != nil {
			t.Fatal(err)
		}
	}
	in, _ := seedTwoInboundAccount(t, svc, "batch-rollback-client")
	a, err := svc.GetAccountByEmail("batch-rollback-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerClient{Email: a.Email, UserId: oldOwner.Id, InboundId: in.Id, AllTimeBase: 0}).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.TransferOwnershipBatch(&root, []int{a.Id, 99999999}, newOwner.Id); err == nil {
		t.Fatal("batch with missing second client unexpectedly succeeded")
	}
	var owner model.ResellerClient
	if err := db.Where("email = ?", a.Email).First(&owner).Error; err != nil || owner.UserId != oldOwner.Id {
		t.Fatalf("first transfer was not rolled back: %+v %v", owner, err)
	}
	reloaded, err := svc.GetAccountByEmail(a.Email)
	if err != nil || reloaded.OwnerAdminID == newOwner.Id {
		t.Fatalf("account owner changed despite rollback: %+v %v", reloaded, err)
	}
	var grants int64
	if err := db.Model(&model.InboundAccess{}).Where("user_id = ? AND inbound_id = ?", newOwner.Id, in.Id).Count(&grants).Error; err != nil || grants != 0 {
		t.Fatalf("target access grant survived rollback: %d %v", grants, err)
	}
}

func TestTransferOwnershipBatchRejectsDuplicateAndInvalidIDs(t *testing.T) {
	svc := newAccountsDB(t)
	var root model.User
	if err := database.GetDB().Where("is_panel_owner").First(&root).Error; err != nil {
		t.Fatal(err)
	}
	for _, ids := range [][]int{{1, 1}, {0}, nil} {
		if err := svc.TransferOwnershipBatch(&root, ids, root.Id); err == nil {
			t.Fatalf("accepted invalid batch ids: %v", ids)
		}
	}
}

func TestTransferOwnershipBatchUsesGroupAccessWithoutInboundGrants(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner").First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "group-batch-owner", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	oldOwner := model.User{Username: "group-batch-old", Enable: true, IsReseller: true, RepresentativeRoleID: role.ID}
	newOwner := model.User{Username: "group-batch-new", Enable: true, IsReseller: true, RepresentativeRoleID: role.ID, GroupAccess: true}
	for _, user := range []*model.User{&oldOwner, &newOwner} {
		if err := db.Create(user).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ResellerProfile{UserId: user.Id, ConsumptionBased: true, Unlimited: true}).Error; err != nil {
			t.Fatal(err)
		}
	}
	in, _ := seedTwoInboundAccount(t, svc, "group-batch-client")
	a, err := svc.GetAccountByEmail("group-batch-client")
	if err != nil {
		t.Fatal(err)
	}
	group := model.ClientGroup{Name: "batch-transfer-group"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: a.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	var memberships []model.AccountInbound
	if err := db.Where("account_id = ?", a.Id).Find(&memberships).Error; err != nil {
		t.Fatal(err)
	}
	if len(memberships) == 0 {
		t.Fatal("seeded account has no inbound memberships")
	}
	for _, membership := range memberships {
		if err := db.Create(&model.GroupInbound{GroupID: group.ID, InboundID: membership.InboundId}).Error; err != nil {
			t.Fatal(err)
		}
	}
	var traffic xray.ClientTraffic
	if err := db.Where("email = ?", a.Email).First(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	traffic.AllTime = 3 * gb
	if err := db.Save(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerClient{Email: a.Email, UserId: oldOwner.Id, InboundId: in.Id, AllTimeBase: gb}).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.TransferOwnershipBatch(&root, []int{a.Id}, newOwner.Id); err != nil {
		t.Fatal(err)
	}
	var groupGrants int64
	if err := db.Model(&model.RepresentativeGroupAccess{}).Where("user_id = ? AND group_id = ?", newOwner.Id, group.ID).Count(&groupGrants).Error; err != nil || groupGrants != 1 {
		t.Fatalf("representative Group grant missing: %d %v", groupGrants, err)
	}
	var inboundGrants int64
	if err := db.Model(&model.InboundAccess{}).Where("user_id = ?", newOwner.Id).Count(&inboundGrants).Error; err != nil || inboundGrants != 0 {
		t.Fatalf("Group-scoped transfer also created direct Inbound grants: %d %v", inboundGrants, err)
	}
	var retainedGroupMembership int64
	if err := db.Model(&model.AccountGroup{}).Where("account_id = ? AND group_id = ?", a.Id, group.ID).Count(&retainedGroupMembership).Error; err != nil || retainedGroupMembership != 1 {
		t.Fatalf("client Group membership was not preserved: %d %v", retainedGroupMembership, err)
	}
	oldProfile, err := (&ResellerService{}).ProfileFor(oldOwner.Id)
	if err != nil || oldProfile.SpentBytes != 2*gb {
		t.Fatalf("historical usage was not reconciled to old owner: %+v %v", oldProfile, err)
	}
}


func TestConvertAdminToRepresentativePreservesIdentityAndInvalidatesSessions(t *testing.T) {
	newAccountsDB(t)
	db := database.GetDB()
	var owner model.User
	if err := db.Where("is_panel_owner = ?", true).First(&owner).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{
		Name: "conversion-role", Permissions: `{}`, Limits: `{}`,
		Features: `{}`, Access: `{"allowed_group_ids":[]}`,
	}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{
		Username: "convert-admin-stable", Password: "unchanged-hash",
		Nickname: "Stable identity", Enable: true, SessionVersion: 7,
		Permissions: model.PermAccessInbounds,
	}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	beforeID, beforeName, beforePassword := admin.Id, admin.Username, admin.Password
	if err := (&AccountService{}).ConvertAdminToRepresentative(&owner, admin.Id, role.ID); err != nil {
		t.Fatal(err)
	}
	var converted model.User
	if err := db.First(&converted, beforeID).Error; err != nil {
		t.Fatal(err)
	}
	if converted.Id != beforeID || converted.Username != beforeName || converted.Password != beforePassword {
		t.Fatalf("conversion changed stable identity: before=(%d,%q) after=(%d,%q)", beforeID, beforeName, converted.Id, converted.Username)
	}
	if !converted.IsReseller || converted.IsSuperAdmin || converted.RepresentativeRoleID != role.ID || !converted.GroupAccess {
		t.Fatalf("converted role flags are incorrect: %+v", converted)
	}
	if converted.SessionVersion != 8 {
		t.Fatalf("expected session version 8 after invalidation, got %d", converted.SessionVersion)
	}
	var profile model.ResellerProfile
	if err := db.Where("user_id = ?", beforeID).First(&profile).Error; err != nil {
		t.Fatalf("representative profile missing: %v", err)
	}
	if !profile.ConsumptionBased {
		t.Fatalf("representative profile must use consumption-based accounting: %+v", profile)
	}
}

func TestConvertAdminToRepresentativeRequiresPanelOwner(t *testing.T) {
	newAccountsDB(t)
	db := database.GetDB()
	role := model.RepresentativeRole{
		Name: "conversion-auth-role", Permissions: `{}`, Limits: `{}`,
		Features: `{}`, Access: `{"allowed_group_ids":[]}`,
	}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	actor := model.User{Username: "conversion-not-owner", Enable: true, IsSuperAdmin: true}
	if err := db.Create(&actor).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "conversion-target", Enable: true, Permissions: model.PermAccessInbounds}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&AccountService{}).ConvertAdminToRepresentative(&actor, admin.Id, role.ID); err == nil {
		t.Fatal("non-panel-owner was allowed to convert an administrator")
	}
	var unchanged model.User
	if err := db.First(&unchanged, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if unchanged.IsReseller || unchanged.RepresentativeRoleID != 0 || unchanged.SessionVersion != 0 {
		t.Fatalf("failed conversion partially changed the administrator: %+v", unchanged)
	}
}


func TestConvertAdminToRepresentativeRejectsMissingLegacyQuotaWithoutPartialChanges(t *testing.T) {
	newAccountsDB(t)
	db := database.GetDB()
	var owner model.User
	if err := db.Where("is_panel_owner = ?", true).First(&owner).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{
		Name: "conversion-missing-quota-role", Permissions: `{}`, Limits: `{}`,
		Features: `{}`, Access: `{"allowed_group_ids":[]}`,
	}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "conversion-missing-quota-admin", Enable: true}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	account := model.Account{Email: "conversion-missing-quota-client", OwnerAdminID: admin.Id, OwnerConfirmed: true, Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	err := (&AccountService{}).ConvertAdminToRepresentative(&owner, admin.Id, role.ID)
	if err == nil {
		t.Fatal("conversion accepted confirmed client ownership without the required legacy owner quota")
	}
	var unchanged model.User
	if err := db.First(&unchanged, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if unchanged.IsReseller || unchanged.RepresentativeRoleID != 0 || unchanged.SessionVersion != 0 {
		t.Fatalf("failed conversion partially changed administrator: %+v", unchanged)
	}
	var profiles int64
	if err := db.Model(&model.ResellerProfile{}).Where("user_id = ?", admin.Id).Count(&profiles).Error; err != nil || profiles != 0 {
		t.Fatalf("failed conversion left a reseller profile: count=%d err=%v", profiles, err)
	}
}
