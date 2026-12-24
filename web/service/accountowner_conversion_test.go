package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/gorm/clause"
)

func TestConvertAdminToRepresentativePreservesIdentityQuotaAndGroupOwnership(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner = ?", true).First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "conversion-group-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "convert-admin-in-place", Password: "preserve-hash", Enable: true, Permissions: model.PermAccessInbounds, GroupAccess: true, SessionVersion: 7}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	in, _ := seedTwoInboundAccount(t, svc, "conversion-client")
	account, err := svc.GetAccountByEmail("conversion-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", account.Id).Updates(map[string]any{
		"owner_admin_id": admin.Id, "owner_confirmed": true, "total_gb": 10 * gb,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", in.Id).Update("user_id", admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	group := model.ClientGroup{Name: "conversion-client-group"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	var memberships []model.AccountInbound
	if err := db.Where("account_id = ?", account.Id).Find(&memberships).Error; err != nil {
		t.Fatal(err)
	}
	if len(memberships) == 0 {
		t.Fatal("account has no inbound membership")
	}
	for _, membership := range memberships {
		if err := db.Create(&model.GroupInbound{GroupID: group.ID, InboundID: membership.InboundId}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.AdminGroupAccess{UserID: admin.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	var traffic xray.ClientTraffic
	if err := db.Where("email = ?", account.Email).First(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	traffic.AllTime = 987654
	if err := db.Save(&traffic).Error; err != nil {
		t.Fatal(err)
	}

	quota := model.Quota{
		OwnerUserID: admin.Id, Name: fmt.Sprintf("legacy-owner-%d", admin.Id),
		GroupID: group.ID, MaxClients: 1, State: model.QuotaStateActive,
		CreatedBy: root.Id,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{
		LotKey: fmt.Sprintf("conversion-lot-%d", admin.Id), QuotaID: quota.Id,
		OwnerUserID: admin.Id, GrantedByUserID: root.Id,
		GrantedBytes: 10 * gb, AvailableBytes: 10 * gb, State: model.QuotaLotAvailable,
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: group.ID, AssignedBytes: 10 * gb, State: model.QuotaAllocationActive,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaAllocationSource{
		AllocationID: allocation.Id, CreditLotID: lot.Id, AssignedBytes: 10 * gb,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: fmt.Sprintf("conversion-ledger-%d", admin.Id),
		OwnerUserID: admin.Id, QuotaID: quota.Id, CreditLotID: lot.Id,
		EntryType: "lot_grant", DeltaBytes: 10 * gb,
	}).Error; err != nil {
		t.Fatal(err)
	}

	if err := (&AccountService{}).ConvertAdminToRepresentative(&root, admin.Id, role.ID); err != nil {
		t.Fatal(err)
	}

	var converted model.User
	if err := db.First(&converted, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if converted.Id != admin.Id || converted.Username != admin.Username || converted.Password != admin.Password {
		t.Fatalf("conversion changed stable identity: %+v", converted)
	}
	if !converted.IsReseller || converted.IsSuperAdmin || converted.AdminRoleID != 0 ||
		converted.Permissions != 0 || converted.RepresentativeRoleID != role.ID ||
		!converted.GroupAccess || converted.SessionVersion != admin.SessionVersion+1 {
		t.Fatalf("role transition or session invalidation incorrect: %+v", converted)
	}
	var profile model.ResellerProfile
	if err := db.Where("user_id = ?", admin.Id).First(&profile).Error; err != nil {
		t.Fatal(err)
	}
	if !profile.ConsumptionBased || profile.Unlimited || profile.CreatedBy != root.Id {
		t.Fatalf("unexpected compatibility profile: %+v", profile)
	}
	var resellerClient model.ResellerClient
	if err := db.Where("email = ?", account.Email).First(&resellerClient).Error; err != nil {
		t.Fatal(err)
	}
	if resellerClient.UserId != admin.Id || resellerClient.AllTimeBase != traffic.AllTime {
		t.Fatalf("historical usage baseline not preserved: %+v", resellerClient)
	}
	var representativeGrants, adminGrants, directInboundGrants, accountGroupCount int64
	if err := db.Model(&model.RepresentativeGroupAccess{}).Where("user_id = ? AND group_id = ?", admin.Id, group.ID).Count(&representativeGrants).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.AdminGroupAccess{}).Where("user_id = ?", admin.Id).Count(&adminGrants).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.InboundAccess{}).Where("user_id = ?", admin.Id).Count(&directInboundGrants).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.AccountGroup{}).Where("account_id = ? AND group_id = ?", account.Id, group.ID).Count(&accountGroupCount).Error; err != nil {
		t.Fatal(err)
	}
	if representativeGrants != 1 || adminGrants != 0 || directInboundGrants != 0 || accountGroupCount != 1 {
		t.Fatalf("Group access was not migrated cleanly: representative=%d admin=%d directInbound=%d accountGroup=%d",
			representativeGrants, adminGrants, directInboundGrants, accountGroupCount)
	}
	var quotaCount, lotCount, allocationCount, sourceCount, ledgerCount int64
	for _, item := range []struct {
		model any
		dest  *int64
	}{
		{&model.Quota{}, &quotaCount},
		{&model.QuotaCreditLot{}, &lotCount},
		{&model.QuotaAllocation{}, &allocationCount},
		{&model.QuotaAllocationSource{}, &sourceCount},
		{&model.QuotaLedgerEntry{}, &ledgerCount},
	} {
		if err := db.Model(item.model).Count(item.dest).Error; err != nil {
			t.Fatal(err)
		}
	}
	if quotaCount != 1 || lotCount != 1 || allocationCount != 1 || sourceCount != 1 || ledgerCount != 1 {
		t.Fatalf("existing quota/ledger rows changed during conversion: quotas=%d lots=%d allocations=%d sources=%d ledger=%d",
			quotaCount, lotCount, allocationCount, sourceCount, ledgerCount)
	}
}

func TestConvertAdminToRepresentativeRejectsUnconfirmedOwnershipAtomically(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner = ?", true).First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "conversion-unconfirmed-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "convert-admin-unconfirmed", Password: "keep", Enable: true, SessionVersion: 3}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	_, _ = seedTwoInboundAccount(t, svc, "conversion-unconfirmed-client")
	account, err := svc.GetAccountByEmail("conversion-unconfirmed-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", account.Id).
		Updates(map[string]any{"owner_admin_id": admin.Id, "owner_confirmed": false}).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&AccountService{}).ConvertAdminToRepresentative(&root, admin.Id, role.ID); err == nil {
		t.Fatal("conversion accepted unconfirmed ownership")
	}
	var after model.User
	if err := db.First(&after, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if after.IsReseller || after.RepresentativeRoleID != 0 || after.SessionVersion != admin.SessionVersion {
		t.Fatalf("failed conversion changed admin role/session: %+v", after)
	}
	var profiles, owners int64
	if err := db.Model(&model.ResellerProfile{}).Where("user_id = ?", admin.Id).Count(&profiles).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ResellerClient{}).Where("user_id = ?", admin.Id).Count(&owners).Error; err != nil {
		t.Fatal(err)
	}
	if profiles != 0 || owners != 0 {
		t.Fatalf("failed conversion left partial rows: profiles=%d owners=%d", profiles, owners)
	}
}


func TestConvertAdminToRepresentativeRollsBackPartialClientOwnershipOnLateFailure(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner = ?", true).First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "conversion-rollback-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "convert-admin-rollback", Password: "keep", Enable: true, GroupAccess: true, SessionVersion: 11}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	group := model.ClientGroup{Name: "conversion-rollback-group"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	var accountIDs []int
	var inboundIDs []int
	for _, email := range []string{"conversion-rollback-first", "conversion-rollback-second"} {
		in, _ := seedTwoInboundAccount(t, svc, email)
		var seededInbounds []model.Inbound
		if err := db.Find(&seededInbounds).Error; err != nil {
			t.Fatal(err)
		}
		for _, seededInbound := range seededInbounds {
			if err := db.Model(&model.Inbound{}).Where("id = ?", seededInbound.Id).
				Update("tag", "conversion-"+email+"-"+seededInbound.Tag).Error; err != nil {
				t.Fatal(err)
			}
		}
		account, err := svc.GetAccountByEmail(email)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Account{}).Where("id = ?", account.Id).
			Updates(map[string]any{"owner_admin_id": admin.Id, "owner_confirmed": true, "total_gb": 4 * gb}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", in.Id).Update("user_id", admin.Id).Error; err != nil {
			t.Fatal(err)
		}
		var memberships []model.AccountInbound
		if err := db.Where("account_id = ?", account.Id).Find(&memberships).Error; err != nil {
			t.Fatal(err)
		}
		for _, membership := range memberships {
			if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.GroupInbound{
				GroupID: group.ID, InboundID: membership.InboundId,
			}).Error; err != nil {
				t.Fatal(err)
			}
			inboundIDs = append(inboundIDs, membership.InboundId)
		}
		if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: group.ID}).Error; err != nil {
			t.Fatal(err)
		}
		accountIDs = append(accountIDs, account.Id)
	}
	if err := db.Create(&model.AdminGroupAccess{UserID: admin.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{
		OwnerUserID: admin.Id, Name: fmt.Sprintf("legacy-owner-%d", admin.Id),
		GroupID: group.ID, MaxClients: 2, State: model.QuotaStateActive,
		CreatedBy: root.Id,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{
		LotKey: fmt.Sprintf("conversion-rollback-lot-%d", admin.Id), QuotaID: quota.Id,
		OwnerUserID: admin.Id, GrantedByUserID: root.Id,
		GrantedBytes: 8 * gb, AvailableBytes: 8 * gb, State: model.QuotaLotAvailable,
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	for i, accountID := range accountIDs {
		var account model.Account
		if err := db.First(&account, accountID).Error; err != nil {
			t.Fatal(err)
		}
		allocation := model.QuotaAllocation{
			QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
			GroupID: group.ID, AssignedBytes: 4 * gb, State: model.QuotaAllocationActive,
		}
		if err := db.Create(&allocation).Error; err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if err := db.Where("LOWER(TRIM(email)) = ?", accountKey(account.Email)).
				Delete(&xray.ClientTraffic{}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = inboundIDs

	if err := (&AccountService{}).ConvertAdminToRepresentative(&root, admin.Id, role.ID); err == nil {
		t.Fatal("conversion unexpectedly succeeded without the second client's traffic snapshot")
	}
	var after model.User
	if err := db.First(&after, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if after.IsReseller || after.RepresentativeRoleID != 0 || after.SessionVersion != admin.SessionVersion {
		t.Fatalf("failed conversion changed the administrator role/session: %+v", after)
	}
	var profiles, owners, representativeGrants int64
	if err := db.Model(&model.ResellerProfile{}).Where("user_id = ?", admin.Id).Count(&profiles).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ResellerClient{}).Where("user_id = ?", admin.Id).Count(&owners).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.RepresentativeGroupAccess{}).Where("user_id = ?", admin.Id).Count(&representativeGrants).Error; err != nil {
		t.Fatal(err)
	}
	if profiles != 0 || owners != 0 || representativeGrants != 0 {
		t.Fatalf("late failure left partial conversion rows: profiles=%d owners=%d representativeGroups=%d",
			profiles, owners, representativeGrants)
	}
	var adminGrants int64
	if err := db.Model(&model.AdminGroupAccess{}).Where("user_id = ? AND group_id = ?", admin.Id, group.ID).Count(&adminGrants).Error; err != nil {
		t.Fatal(err)
	}
	if adminGrants != 1 {
		t.Fatalf("admin Group grant was lost after rollback: %d", adminGrants)
	}
}


func TestConvertAdminToRepresentativeRejectsGroupOutsideRepresentativeRoleScope(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner = ?", true).First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{
		Name: "conversion-restricted-role", Permissions: `{}`, Limits: `{}`,
		Access: `{"allowed_group_ids":[]}`,
	}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{
		Username: "conversion-restricted-admin", Enable: true,
		GroupAccess: true, SessionVersion: 5,
	}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	in, _ := seedTwoInboundAccount(t, svc, "conversion-restricted-client")
	account, err := svc.GetAccountByEmail("conversion-restricted-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", account.Id).
		Updates(map[string]any{"owner_admin_id": admin.Id, "owner_confirmed": true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", in.Id).Update("user_id", admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	group := model.ClientGroup{Name: "conversion-restricted-group"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	var memberships []model.AccountInbound
	if err := db.Where("account_id = ?", account.Id).Find(&memberships).Error; err != nil {
		t.Fatal(err)
	}
	for _, membership := range memberships {
		if err := db.Create(&model.GroupInbound{GroupID: group.ID, InboundID: membership.InboundId}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.AdminGroupAccess{UserID: admin.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{
		OwnerUserID: admin.Id, Name: fmt.Sprintf("legacy-owner-%d", admin.Id),
		GroupID: group.ID, State: model.QuotaStateActive, CreatedBy: root.Id,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: group.ID, AssignedBytes: 10 * gb, State: model.QuotaAllocationActive,
	}).Error; err != nil {
		t.Fatal(err)
	}

	if err := (&AccountService{}).ConvertAdminToRepresentative(&root, admin.Id, role.ID); err == nil {
		t.Fatal("conversion granted a Group excluded by the representative role")
	}
	var unchanged model.User
	if err := db.First(&unchanged, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if unchanged.IsReseller || unchanged.RepresentativeRoleID != 0 || unchanged.SessionVersion != admin.SessionVersion {
		t.Fatalf("rejected conversion changed administrator role/session: %+v", unchanged)
	}
	var profiles, owners, representativeGrants, adminGrants int64
	if err := db.Model(&model.ResellerProfile{}).Where("user_id = ?", admin.Id).Count(&profiles).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ResellerClient{}).Where("user_id = ?", admin.Id).Count(&owners).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.RepresentativeGroupAccess{}).Where("user_id = ?", admin.Id).Count(&representativeGrants).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.AdminGroupAccess{}).Where("user_id = ? AND group_id = ?", admin.Id, group.ID).Count(&adminGrants).Error; err != nil {
		t.Fatal(err)
	}
	if profiles != 0 || owners != 0 || representativeGrants != 0 || adminGrants != 1 {
		t.Fatalf("role-scope rejection was not atomic: profiles=%d owners=%d representativeGrants=%d adminGrants=%d",
			profiles, owners, representativeGrants, adminGrants)
	}
}


func TestConvertAdminToRepresentativeConvertsMultipleClientsInOneTransaction(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner = ?", true).First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "conversion-multi-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "convert-admin-multi", Password: "stable", Enable: true, GroupAccess: true, SessionVersion: 5}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	group := model.ClientGroup{Name: "conversion-multi-group"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	var accounts []*model.Account
	for i, email := range []string{"conversion-multi-one", "conversion-multi-two"} {
		_, _ = seedTwoInboundAccount(t, svc, email)
		var seededInbounds []model.Inbound
		if err := db.Find(&seededInbounds).Error; err != nil {
			t.Fatal(err)
		}
		for _, seededInbound := range seededInbounds {
			if err := db.Model(&model.Inbound{}).Where("id = ?", seededInbound.Id).
				Update("tag", fmt.Sprintf("multi-%s-%s", email, seededInbound.Tag)).Error; err != nil {
				t.Fatal(err)
			}
		}
		account, err := svc.GetAccountByEmail(email)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Account{}).Where("id = ?", account.Id).
			Updates(map[string]any{"owner_admin_id": admin.Id, "owner_confirmed": true, "total_gb": 4 * gb}).Error; err != nil {
			t.Fatal(err)
		}
		var memberships []model.AccountInbound
		if err := db.Where("account_id = ?", account.Id).Order("inbound_id").Find(&memberships).Error; err != nil {
			t.Fatal(err)
		}
		if len(memberships) == 0 {
			t.Fatalf("client %s has no inbound membership", email)
		}
		for _, membership := range memberships {
			if err := db.Model(&model.Inbound{}).Where("id = ?", membership.InboundId).Update("user_id", admin.Id).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.GroupInbound{
				GroupID: group.ID, InboundID: membership.InboundId,
			}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: group.ID}).Error; err != nil {
			t.Fatal(err)
		}
		var traffic xray.ClientTraffic
		if err := db.Where("email = ?", account.Email).First(&traffic).Error; err != nil {
			t.Fatal(err)
		}
		traffic.AllTime = int64(i+1) * gb
		if err := db.Save(&traffic).Error; err != nil {
			t.Fatal(err)
		}
		accounts = append(accounts, account)
	}
	if err := db.Create(&model.AdminGroupAccess{UserID: admin.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{
		OwnerUserID: admin.Id, Name: fmt.Sprintf("legacy-owner-%d", admin.Id),
		GroupID: group.ID, MaxClients: 2, State: model.QuotaStateActive, CreatedBy: root.Id,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	for _, account := range accounts {
		if err := db.Create(&model.QuotaAllocation{
			QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
			GroupID: group.ID, AssignedBytes: 4 * gb, State: model.QuotaAllocationActive,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	if err := (&AccountService{}).ConvertAdminToRepresentative(&root, admin.Id, role.ID); err != nil {
		t.Fatal(err)
	}
	var convertedClients []model.ResellerClient
	if err := db.Where("user_id = ?", admin.Id).Order("email").Find(&convertedClients).Error; err != nil {
		t.Fatal(err)
	}
	if len(convertedClients) != 2 {
		t.Fatalf("converted %d clients, want 2: %+v", len(convertedClients), convertedClients)
	}
	for i, account := range accounts {
		if convertedClients[i].Email != account.Email || convertedClients[i].AllTimeBase != int64(i+1)*gb {
			t.Fatalf("client %d conversion baseline mismatch: %+v", i, convertedClients[i])
		}
	}
	var representativeGroups, directInboundGrants, clientGroups int64
	if err := db.Model(&model.RepresentativeGroupAccess{}).Where("user_id = ?", admin.Id).Count(&representativeGroups).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.InboundAccess{}).Where("user_id = ?", admin.Id).Count(&directInboundGrants).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.AccountGroup{}).Where("account_id IN ?", []int{accounts[0].Id, accounts[1].Id}).Count(&clientGroups).Error; err != nil {
		t.Fatal(err)
	}
	if representativeGroups != 1 || directInboundGrants != 0 || clientGroups != 2 {
		t.Fatalf("multi-client Group conversion incomplete: representativeGroups=%d directInbound=%d accountGroups=%d",
			representativeGroups, directInboundGrants, clientGroups)
	}
}

func TestConvertAdminToRepresentativeRejectsExistingPrepaidRepresentativeOwnership(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner = ?", true).First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "conversion-prepaid-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "convert-admin-prepaid", Password: "keep", Enable: true, GroupAccess: true, SessionVersion: 9}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	previousOwner := model.User{Username: "existing-prepaid-owner", Enable: true, IsReseller: true, RepresentativeRoleID: role.ID}
	if err := db.Create(&previousOwner).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerProfile{
		UserId: previousOwner.Id, ConsumptionBased: true, CreatedBy: root.Id,
	}).Error; err != nil {
		t.Fatal(err)
	}
	in, _ := seedTwoInboundAccount(t, svc, "conversion-prepaid-client")
	account, err := svc.GetAccountByEmail("conversion-prepaid-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", account.Id).
		Updates(map[string]any{"owner_admin_id": admin.Id, "owner_confirmed": true, "total_gb": 5 * gb}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", in.Id).Update("user_id", admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	group := model.ClientGroup{Name: "conversion-prepaid-group"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	var memberships []model.AccountInbound
	if err := db.Where("account_id = ?", account.Id).Find(&memberships).Error; err != nil {
		t.Fatal(err)
	}
	for _, membership := range memberships {
		if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.GroupInbound{
			GroupID: group.ID, InboundID: membership.InboundId,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AdminGroupAccess{UserID: admin.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{
		OwnerUserID: admin.Id, Name: fmt.Sprintf("legacy-owner-%d", admin.Id),
		GroupID: group.ID, MaxClients: 1, State: model.QuotaStateActive, CreatedBy: root.Id,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: group.ID, AssignedBytes: 5 * gb, State: model.QuotaAllocationActive,
	}).Error; err != nil {
		t.Fatal(err)
	}
	var traffic xray.ClientTraffic
	if err := db.Where("email = ?", account.Email).First(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerClient{
		Email: account.Email, UserId: previousOwner.Id, InboundId: in.Id, AllTimeBase: traffic.AllTime,
	}).Error; err != nil {
		t.Fatal(err)
	}

	if err := (&AccountService{}).ConvertAdminToRepresentative(&root, admin.Id, role.ID); err == nil {
		t.Fatal("conversion stole a client with an existing prepaid representative ownership record")
	}
	var after model.User
	if err := db.First(&after, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if after.IsReseller || after.RepresentativeRoleID != 0 || after.SessionVersion != admin.SessionVersion {
		t.Fatalf("rejected conversion changed administrator identity/role: %+v", after)
	}
	var adminProfiles, ownerRows int64
	if err := db.Model(&model.ResellerProfile{}).Where("user_id = ?", admin.Id).Count(&adminProfiles).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ResellerClient{}).Where("email = ? AND user_id = ?", account.Email, previousOwner.Id).Count(&ownerRows).Error; err != nil {
		t.Fatal(err)
	}
	if adminProfiles != 0 || ownerRows != 1 {
		t.Fatalf("prepaid ownership rollback failed: newAdminProfiles=%d priorOwnerRows=%d", adminProfiles, ownerRows)
	}
}


// A post-migration admin may have no Stage G legacy quota at all: all current
// clients can be funded by later named quotas. Conversion must preserve those
// allocations instead of requiring a legacy-owner quota by name.
func TestConvertAdminToRepresentativeAcceptsPostMigrationQuotaWithoutLegacyQuota(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner = ?", true).First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "conversion-post-migration-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "convert-admin-post-migration", Password: "stable-hash", Enable: true, GroupAccess: true}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	_, _ = seedTwoInboundAccount(t, svc, "conversion-post-migration-client")
	account, err := svc.GetAccountByEmail("conversion-post-migration-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", account.Id).Updates(map[string]any{
		"owner_admin_id": admin.Id, "owner_confirmed": true, "total_gb": 10 * gb,
	}).Error; err != nil {
		t.Fatal(err)
	}
	group := model.ClientGroup{Name: "conversion-post-migration-group"}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	var memberships []model.AccountInbound
	if err := db.Where("account_id = ?", account.Id).Order("inbound_id").Find(&memberships).Error; err != nil {
		t.Fatal(err)
	}
	if len(memberships) == 0 {
		t.Fatal("account has no inbound membership")
	}
	for _, membership := range memberships {
		if err := db.Create(&model.GroupInbound{GroupID: group.ID, InboundID: membership.InboundId}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.AdminGroupAccess{UserID: admin.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: group.ID}).Error; err != nil {
		t.Fatal(err)
	}
	var traffic xray.ClientTraffic
	if err := db.Where("email = ?", account.Email).First(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	traffic.AllTime = 123456
	if err := db.Save(&traffic).Error; err != nil {
		t.Fatal(err)
	}

	// This is a regular named quota created after the legacy migration window.
	// There deliberately is no "legacy-owner-{adminID}" quota or allocation.
	quota := model.Quota{
		OwnerUserID: admin.Id, Name: "post-stageg-gold", GroupID: group.ID,
		MaxClients: 1, State: model.QuotaStateActive, CreatedBy: root.Id,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{
		LotKey: fmt.Sprintf("conversion-post-stageg-lot-%d", admin.Id),
		QuotaID: quota.Id, OwnerUserID: admin.Id, GrantedByUserID: root.Id,
		GrantedBytes: 10 * gb, State: model.QuotaLotAvailable,
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: group.ID, AssignedBytes: 10 * gb, State: model.QuotaAllocationActive,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaAllocationSource{
		AllocationID: allocation.Id, CreditLotID: lot.Id, AssignedBytes: 10 * gb,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: fmt.Sprintf("conversion-post-stageg-ledger-%d", admin.Id),
		OwnerUserID: admin.Id, QuotaID: quota.Id, CreditLotID: lot.Id,
		EntryType: "lot_grant", DeltaBytes: 10 * gb,
	}).Error; err != nil {
		t.Fatal(err)
	}

	if err := (&AccountService{}).ConvertAdminToRepresentative(&root, admin.Id, role.ID); err != nil {
		t.Fatalf("conversion should preserve the client's later named-quota allocation: %v", err)
	}
	var preserved model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).First(&preserved).Error; err != nil {
		t.Fatal(err)
	}
	if preserved.Id != allocation.Id || preserved.AssignedBytes != 10*gb || preserved.State != model.QuotaAllocationActive {
		t.Fatalf("later named-quota allocation changed during conversion: %+v", preserved)
	}
	var convertedClient model.ResellerClient
	if err := db.Where("email = ? AND user_id = ?", account.Email, admin.Id).First(&convertedClient).Error; err != nil {
		t.Fatal(err)
	}
	if convertedClient.AllTimeBase != traffic.AllTime {
		t.Fatalf("historical traffic baseline changed: got=%d want=%d", convertedClient.AllTimeBase, traffic.AllTime)
	}
}



// A client assigned to multiple Groups needs a separate allocation for every
// Group. An allocation in only one Group must not satisfy conversion coverage.
func TestConvertAdminToRepresentativeRejectsClientMissingAllocationForOneGroup(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner = ?", true).First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "conversion-multigroup-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "convert-admin-multigroup-missing-quota", Password: "stable-hash", Enable: true, GroupAccess: true}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	_, _ = seedTwoInboundAccount(t, svc, "conversion-multigroup-client")
	account, err := svc.GetAccountByEmail("conversion-multigroup-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", account.Id).Updates(map[string]any{
		"owner_admin_id": admin.Id, "owner_confirmed": true, "total_gb": 10 * gb,
	}).Error; err != nil {
		t.Fatal(err)
	}
	var memberships []model.AccountInbound
	if err := db.Where("account_id = ?", account.Id).Order("inbound_id").Find(&memberships).Error; err != nil {
		t.Fatal(err)
	}
	if len(memberships) < 2 {
		t.Fatalf("fixture requires at least two inbound memberships, got %d", len(memberships))
	}
	groups := []model.ClientGroup{{Name: "conversion-multigroup-a"}, {Name: "conversion-multigroup-b"}}
	for i := range groups {
		if err := db.Create(&groups[i]).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.AdminGroupAccess{UserID: admin.Id, GroupID: groups[i].ID}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: groups[i].ID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, membership := range memberships {
		group := groups[i%2]
		if err := db.Create(&model.GroupInbound{GroupID: group.ID, InboundID: membership.InboundId}).Error; err != nil {
			t.Fatal(err)
		}
	}
	quota := model.Quota{
		OwnerUserID: admin.Id, Name: "multigroup-only-first-group", GroupID: groups[0].ID,
		MaxClients: 1, State: model.QuotaStateActive, CreatedBy: root.Id,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: groups[0].ID, AssignedBytes: 10 * gb, State: model.QuotaAllocationActive,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}

	err = (&AccountService{}).ConvertAdminToRepresentative(&root, admin.Id, role.ID)
	if err == nil || !strings.Contains(err.Error(), "Group") {
		t.Fatalf("conversion should reject missing allocation for second Group, got %v", err)
	}
	var unchanged model.User
	if err := db.First(&unchanged, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if unchanged.IsReseller || unchanged.RepresentativeRoleID != 0 {
		t.Fatalf("failed conversion changed admin role: %+v", unchanged)
	}
	var profiles, resellerClients int64
	if err := db.Model(&model.ResellerProfile{}).Where("user_id = ?", admin.Id).Count(&profiles).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ResellerClient{}).Where("email = ?", account.Email).Count(&resellerClients).Error; err != nil {
		t.Fatal(err)
	}
	if profiles != 0 || resellerClients != 0 {
		t.Fatalf("failed conversion left partial owner rows: profiles=%d clients=%d", profiles, resellerClients)
	}
}


// A successful multi-Group conversion must preserve one active allocation
// per client Group and grant only those Group scopes to the new representative.
func TestConvertAdminToRepresentativePreservesAllocationsForEveryClientGroup(t *testing.T) {
	svc := newAccountsDB(t)
	db := database.GetDB()
	var root model.User
	if err := db.Where("is_panel_owner = ?", true).First(&root).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "conversion-multigroup-complete-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "convert-admin-multigroup-complete", Password: "stable-hash", Enable: true, GroupAccess: true}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	_, _ = seedTwoInboundAccount(t, svc, "conversion-multigroup-complete-client")
	account, err := svc.GetAccountByEmail("conversion-multigroup-complete-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Account{}).Where("id = ?", account.Id).Updates(map[string]any{
		"owner_admin_id": admin.Id, "owner_confirmed": true, "total_gb": 10 * gb,
	}).Error; err != nil {
		t.Fatal(err)
	}
	var memberships []model.AccountInbound
	if err := db.Where("account_id = ?", account.Id).Order("inbound_id").Find(&memberships).Error; err != nil {
		t.Fatal(err)
	}
	if len(memberships) < 2 {
		t.Fatalf("fixture requires at least two inbound memberships, got %d", len(memberships))
	}
	groups := []model.ClientGroup{{Name: "conversion-multigroup-complete-a"}, {Name: "conversion-multigroup-complete-b"}}
	for i := range groups {
		if err := db.Create(&groups[i]).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.AdminGroupAccess{UserID: admin.Id, GroupID: groups[i].ID}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: groups[i].ID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, membership := range memberships {
		group := groups[i%2]
		if err := db.Create(&model.GroupInbound{GroupID: group.ID, InboundID: membership.InboundId}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, group := range groups {
		quota := model.Quota{
			OwnerUserID: admin.Id, Name: fmt.Sprintf("multigroup-complete-%d", i), GroupID: group.ID,
			MaxClients: 1, State: model.QuotaStateActive, CreatedBy: root.Id,
		}
		if err := db.Create(&quota).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.QuotaAllocation{
			QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
			GroupID: group.ID, AssignedBytes: 10 * gb, State: model.QuotaAllocationActive,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	if err := (&AccountService{}).ConvertAdminToRepresentative(&root, admin.Id, role.ID); err != nil {
		t.Fatalf("conversion with complete allocation coverage should succeed: %v", err)
	}
	var converted model.User
	if err := db.First(&converted, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !converted.IsReseller || converted.RepresentativeRoleID != role.ID || converted.SessionVersion != admin.SessionVersion+1 {
		t.Fatalf("converted account role/session state mismatch: %+v", converted)
	}
	var ownerRows, representativeGroups, directInboundGrants, clientGroups, activeAllocations int64
	for _, check := range []struct {
		model any
		query string
		dest  *int64
	}{
		{&model.ResellerClient{}, "user_id = ? AND email = ?", &ownerRows},
		{&model.RepresentativeGroupAccess{}, "user_id = ?", &representativeGroups},
		{&model.InboundAccess{}, "user_id = ?", &directInboundGrants},
		{&model.AccountGroup{}, "account_id = ?", &clientGroups},
		{&model.QuotaAllocation{}, "account_id = ? AND state <> ?", &activeAllocations},
	} {
		var err error
		if check.model == (*model.QuotaAllocation)(nil) {
			err = db.Model(check.model).Where(check.query, account.Id, model.QuotaAllocationReleased).Count(check.dest).Error
		} else if check.model == (*model.ResellerClient)(nil) {
			err = db.Model(check.model).Where(check.query, admin.Id, account.Email).Count(check.dest).Error
		} else if check.model == (*model.AccountGroup)(nil) {
			err = db.Model(check.model).Where(check.query, account.Id).Count(check.dest).Error
		} else {
			err = db.Model(check.model).Where(check.query, admin.Id).Count(check.dest).Error
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if ownerRows != 1 || representativeGroups != 2 || directInboundGrants != 0 || clientGroups != 2 || activeAllocations != 2 {
		t.Fatalf("multi-Group conversion mismatch: ownerRows=%d representativeGroups=%d directInboundGrants=%d clientGroups=%d activeAllocations=%d",
			ownerRows, representativeGroups, directInboundGrants, clientGroups, activeAllocations)
	}
}
