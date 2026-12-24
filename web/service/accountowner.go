package service

import (
	"errors"
	"fmt"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type AccountOwnerChoice struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
}

func (s *AccountService) OwnershipChoices(actor *model.User) ([]AccountOwnerChoice, error) {
	if actor == nil || !actor.IsSuperAdmin {
		return nil, errors.New("only the panel owner can transfer accounts")
	}
	var rows []AccountOwnerChoice
	err := database.GetDB().Model(&model.User{}).Select("id,username").Where("enable").Order("username").Scan(&rows).Error
	return rows, err
}
func (s *AccountService) TransferOwnership(actor *model.User, accountID, newOwnerID int) error {
	return s.TransferOwnershipBatch(actor, []int{accountID}, newOwnerID)
}

// TransferOwnershipBatch moves every requested client in one audited transaction.
// A validation or ledger failure for any client rolls back the entire batch.
func (s *AccountService) TransferOwnershipBatch(actor *model.User, accountIDs []int, newOwnerID int) error {
	if actor == nil || !actor.IsSuperAdmin {
		return errors.New("only the panel owner can transfer accounts")
	}
	if len(accountIDs) == 0 || len(accountIDs) > 500 {
		return errors.New("select between 1 and 500 clients")
	}
	seen := make(map[int]struct{}, len(accountIDs))
	for _, id := range accountIDs {
		if id <= 0 {
			return errors.New("invalid account id")
		}
		if _, ok := seen[id]; ok {
			return errors.New("duplicate account id")
		}
		seen[id] = struct{}{}
	}
	return database.AccountAuditTransaction(database.GetDB(), func(tx *gorm.DB) error {
		for _, id := range accountIDs {
			if err := s.transferOwnershipTx(tx, actor, id, newOwnerID); err != nil {
				return err
			}
		}
		return nil
	}, database.AccountAudit{ActorID: actor.Id})
}

func (s *AccountService) transferOwnershipTx(tx *gorm.DB, actor *model.User, accountID, newOwnerID int) error {
		var a model.Account
		if err := tx.First(&a, accountID).Error; err != nil {
			return err
		}
		var target model.User
		if err := tx.First(&target, newOwnerID).Error; err != nil {
			return err
		}
		if !target.Enable {
			return errors.New("the selected owner is disabled")
		}
		var old model.ResellerClient
		err := tx.Where("LOWER(TRIM(email)) = ?", accountKey(a.Email)).First(&old).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && old.UserId == newOwnerID {
			return nil
		}
		var panelOwnerID int
		if err := tx.Model(&model.User{}).Where("is_panel_owner").Select("id").Scan(&panelOwnerID).Error; err != nil {
			return err
		}
		unattributed := old.Id == 0 && !a.OwnerConfirmed && a.InferredOwnerID == 0 && (a.OwnerAdminID == 0 || a.OwnerAdminID == panelOwnerID)
		if target.IsRepresentativeAccount() && target.RepresentativeRoleID == 0 && !unattributed {
			return errors.New("legacy prepaid ownership transfer is unsupported")
		}
		// Admin-to-admin transfers change only ownership. Do not touch a disabled
		// account, its usage, credentials, memberships or running core.
		assignWithoutLedger := !target.IsRepresentativeAccount() || target.RepresentativeRoleID == 0
		if assignWithoutLedger && !target.IsSuperAdmin && !target.IsPanelOwner {
			if target.AdminRoleID > 0 && !target.IsRepresentativeAccount() {
				var role model.AdminRole
				if err := tx.First(&role, target.AdminRoleID).Error; err != nil {
					return err
				}
				target.AdminRole = &role
			}
			if !target.Can(model.PermAccessInbounds) {
				return errors.New("the selected owner cannot access clients")
			}
			var ids []int
			if err := tx.Model(&model.AccountInbound{}).Where("account_id=?", accountID).Pluck("inbound_id", &ids).Error; err != nil {
				return err
			}
			if err := checkTrashInboundAccess(tx, &target, ids); err != nil {
				return errors.New("the selected owner needs access to the client's inbounds")
			}
		}
		if old.Id == 0 && assignWithoutLedger {
			if err := tx.Model(&a).Updates(map[string]any{"owner_admin_id": newOwnerID, "owner_confirmed": true}).Error; err != nil {
				return err
			}
			if unattributed {
				return database.RepairLegacyOwnerEvents(tx, accountID, target.Id, target.Username)
			}
			return nil
		}
		var ct xray.ClientTraffic
		if err := tx.Where("email = ?", a.Email).First(&ct).Error; err != nil {
			return err
		}
		if old.Id > 0 {
			var p model.ResellerProfile
			if err := tx.First(&p, "user_id = ?", old.UserId).Error; err != nil {
				return err
			}
			if !p.ConsumptionBased {
				return errors.New("legacy prepaid ownership transfer is unsupported")
			}
			delta := ct.AllTime - old.AllTimeBase
			if delta > 0 {
				if err := tx.Model(&p).Update("usage_base", gorm.Expr("usage_base + ?", delta)).Error; err != nil {
					return err
				}
			}
			if err := tx.Delete(&old).Error; err != nil {
				return err
			}
		}
		ownerID := 0
		if assignWithoutLedger {
			ownerID = target.Id
		}
		ledgerOnlyTransfer := a.OwnerAdminID == ownerID
		if err := tx.Model(&a).Updates(map[string]any{"owner_admin_id": ownerID, "owner_confirmed": true}).Error; err != nil {
			return err
		}
		if !assignWithoutLedger {
			if err := enforceRepresentativeUserCount(tx, newOwnerID); err != nil {
				return err
			}
			var p model.ResellerProfile
			if err := tx.First(&p, "user_id = ?", newOwnerID).Error; err != nil {
				return err
			}
			if !p.ConsumptionBased {
				return errors.New("target must use consumption-based accounting")
			}
			var home model.AccountInbound
			tx.Where("account_id = ?", a.Id).Order("inbound_id").First(&home)
			var memberships []model.AccountInbound
			if err := tx.Where("account_id = ?", a.Id).Find(&memberships).Error; err != nil {
				return err
			}
			if target.GroupAccess {
				ids := []int{}
				if err := tx.Model(&model.AccountGroup{}).Where("account_id = ?", a.Id).Pluck("group_id", &ids).Error; err != nil {
					return err
				}
				for _, gid := range ids {
					if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.RepresentativeGroupAccess{UserID: newOwnerID, GroupID: gid}).Error; err != nil {
						return err
					}
				}
			} else {
				for _, membership := range memberships {
					grant := model.InboundAccess{UserId: newOwnerID, InboundId: membership.InboundId}
					if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&grant).Error; err != nil {
						return err
					}
				}
			}
			row := model.ResellerClient{Email: a.Email, UserId: newOwnerID, InboundId: home.InboundId, AllTimeBase: ct.AllTime}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		}
		if ledgerOnlyTransfer {
			if err := tx.Create(&model.AccountEvent{AccountID: a.Id, At: time.Now().UnixMilli(),
				Kind: "updated", Changes: "owner", ActorID: actor.Id}).Error; err != nil {
				return err
			}
		}
		eligible := a.Enable && (ct.Total == 0 || ct.Up+ct.Down < ct.Total) && (ct.ExpiryTime <= 0 || ct.ExpiryTime > time.Now().UnixMilli())
		if err := tx.Model(&a).Updates(map[string]any{"representative_blocked": false, "enable": eligible}).Error; err != nil {
			return err
		}
		if _, err := s.ProjectAccount(tx, a.Id); err != nil {
			return err
		}
		if err := tx.Model(&ct).Update("enable", eligible).Error; err != nil {
			return err
		}
		if _, err := reconcileRepresentatives(tx); err != nil {
			return err
		}
		if unattributed {
			return database.RepairLegacyOwnerEvents(tx, accountID, target.Id, target.Username)
		}
		return nil
}


// ConvertAdminToRepresentative converts an administrator in place. The user ID,
// username, credentials and existing quota ownership remain stable; all client
// ownership and Group grants are migrated atomically.
func (s *AccountService) ConvertAdminToRepresentative(actor *model.User, adminID, roleID int) error {
	if actor == nil || !actor.IsPanelOwner {
		return errors.New("only the panel owner can convert an administrator")
	}
	if adminID <= 0 || roleID <= 0 || adminID == actor.Id {
		return errors.New("invalid administrator or representative role")
	}
	return database.AccountAuditTransaction(database.GetDB(), func(tx *gorm.DB) error {
		var admin model.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&admin, adminID).Error; err != nil {
			return err
		}
		if admin.IsPanelOwner || admin.IsSuperAdmin || admin.IsReseller || admin.RepresentativeRoleID != 0 {
			return errors.New("selected user is not a convertible administrator")
		}
		var role model.RepresentativeRole
		if err := tx.First(&role, roleID).Error; err != nil {
			return err
		}
		if role.IsOwner {
			return errors.New("the owner role cannot be assigned to a representative")
		}
		var profileCount int64
		if err := tx.Model(&model.ResellerProfile{}).Where("user_id = ?", adminID).Count(&profileCount).Error; err != nil {
			return err
		}
		if profileCount != 0 {
			return errors.New("administrator already has a representative profile")
		}

		// Ownership must be explicitly confirmed. Inferred/legacy ownership is
		// deliberately not silently converted into a representative sale.
		var ambiguous int64
		if err := tx.Model(&model.Account{}).
			Where("owner_admin_id = ? AND owner_confirmed = ?", adminID, false).
			Count(&ambiguous).Error; err != nil {
			return err
		}
		if ambiguous > 0 {
			return fmt.Errorf("%d client account(s) still have unconfirmed ownership", ambiguous)
		}
		var inferred int64
		if err := tx.Model(&model.Account{}).
			Where("inferred_owner_id = ? AND owner_confirmed = ?", adminID, false).
			Count(&inferred).Error; err != nil {
			return err
		}
		if inferred > 0 {
			return fmt.Errorf("%d client account(s) have inferred-only ownership", inferred)
		}

		var accounts []model.Account
		if err := tx.Where("owner_admin_id = ? AND owner_confirmed = ?", adminID, true).
			Order("id ASC").Find(&accounts).Error; err != nil {
			return err
		}
		accountIDs := make([]int, 0, len(accounts))
		for _, account := range accounts {
			accountIDs = append(accountIDs, account.Id)
		}

		// Stage G's one initial owner quota is the source of truth for the
		// existing accounts. Refuse conversion if any current client is missing
		// its migrated allocation; never mint a replacement balance here.
		if len(accountIDs) > 0 {
			var legacyQuota model.Quota
			quotaName := fmt.Sprintf("legacy-owner-%d", adminID)
			if err := tx.Where("owner_user_id = ? AND name = ? AND state = ?", adminID, quotaName, model.QuotaStateActive).
				First(&legacyQuota).Error; err != nil {
				return fmt.Errorf("initial legacy owner quota is not ready: %w", err)
			}
			var allocated int64
			if err := tx.Model(&model.QuotaAllocation{}).
				Where("quota_id = ? AND account_id IN ?", legacyQuota.Id, accountIDs).
				Distinct("account_id").Count(&allocated).Error; err != nil {
				return err
			}
			if allocated != int64(len(accountIDs)) {
				return fmt.Errorf("legacy owner quota covers %d of %d client accounts", allocated, len(accountIDs))
			}
		}

		// Convert the administrator's existing access into Group grants only.
		// Every inbound must resolve to exactly one business Group.
		groupSet := map[int]bool{}
		if admin.GroupAccess {
			var ids []int
			if err := tx.Model(&model.AdminGroupAccess{}).Where("user_id = ?", adminID).Order("group_id").Pluck("group_id", &ids).Error; err != nil {
				return err
			}
			for _, id := range ids {
				groupSet[id] = true
			}
		} else {
			var grants []model.InboundAccess
			if err := tx.Where("user_id = ? AND pending_group = ?", adminID, false).Order("inbound_id").Find(&grants).Error; err != nil {
				return err
			}
			for _, grant := range grants {
				var mappings []model.GroupInbound
				if err := tx.Where("inbound_id = ?", grant.InboundId).Find(&mappings).Error; err != nil {
					return err
				}
				if len(mappings) != 1 {
					return fmt.Errorf("inbound %d does not map to exactly one Group", grant.InboundId)
				}
				groupSet[mappings[0].GroupID] = true
			}
			var pending int64
			if err := tx.Model(&model.InboundAccess{}).
				Where("user_id = ? AND pending_group = ?", adminID, true).Count(&pending).Error; err != nil {
				return err
			}
			if pending > 0 {
				return errors.New("administrator has ungrouped pending inbound access")
			}
		}

		accountGroups := make(map[int]map[int]bool, len(accounts))
		for _, account := range accounts {
			var memberships []model.AccountInbound
			if err := tx.Where("account_id = ?", account.Id).Order("inbound_id").Find(&memberships).Error; err != nil {
				return err
			}
			if len(memberships) == 0 {
				return fmt.Errorf("client %s has no inbound membership", account.Email)
			}
			for _, membership := range memberships {
				var mappings []model.GroupInbound
				if err := tx.Where("inbound_id = ?", membership.InboundId).Find(&mappings).Error; err != nil {
					return err
				}
				if len(mappings) != 1 {
					return fmt.Errorf("client %s has an inbound without exactly one Group", account.Email)
				}
				gid := mappings[0].GroupID
				if !groupSet[gid] {
					return fmt.Errorf("administrator does not have Group access required by client %s", account.Email)
				}
				if accountGroups[account.Id] == nil {
					accountGroups[account.Id] = map[int]bool{}
				}
				accountGroups[account.Id][gid] = true
			}
			// Preserve any explicit client Group assignment in addition to the
			// Groups inferred from its active inbound memberships.
			var existing []model.AccountGroup
			if err := tx.Where("account_id = ?", account.Id).Find(&existing).Error; err != nil {
				return err
			}
			for _, membership := range existing {
				if !groupSet[membership.GroupID] {
					return fmt.Errorf("administrator lacks access to client %s Group %d", account.Email, membership.GroupID)
				}
				accountGroups[account.Id][membership.GroupID] = true
			}
		}

		groupIDs := make([]int, 0, len(groupSet))
		for id := range groupSet {
			if id <= 0 {
				return errors.New("invalid Group grant")
			}
			groupIDs = append(groupIDs, id)
		}
		inboundIDs, err := groupInboundIDs(tx, groupIDs)
		if err != nil {
			return err
		}
		if len(groupIDs) > 0 {
			var roleGroups []model.ClientGroup
			if err := tx.Where("id IN ?", groupIDs).Find(&roleGroups).Error; err != nil {
				return err
			}
			if len(roleGroups) != len(groupIDs) {
				return errors.New("one or more assigned Groups no longer exist")
			}
			for _, group := range roleGroups {
				if group.Disabled {
					return fmt.Errorf("Group %d is disabled and cannot be assigned to a representative", group.ID)
				}
			}
			if err := enforceRoleInboundAccess(&role, inboundIDs); err != nil {
				return err
			}
		}

		// Preserve all existing quota/lot/allocation/ledger rows by keeping the
		// exact same User ID. Only the compatibility reseller profile and client
		// ownership baselines are introduced.
		if err := tx.Create(&model.ResellerProfile{
			UserId:           adminID,
			ConsumptionBased: true,
			Unlimited:        false,
			CreatedBy:        actor.Id,
		}).Error; err != nil {
			return err
		}
		for _, account := range accounts {
			var traffic xray.ClientTraffic
			if err := tx.Where("LOWER(TRIM(email)) = ?", accountKey(account.Email)).First(&traffic).Error; err != nil {
				return fmt.Errorf("load current traffic for %s: %w", account.Email, err)
			}
			var membership model.AccountInbound
			if err := tx.Where("account_id = ?", account.Id).Order("inbound_id ASC").First(&membership).Error; err != nil {
				return err
			}
			var existingOwner int64
			if err := tx.Model(&model.ResellerClient{}).
				Where("LOWER(TRIM(email)) = ?", accountKey(account.Email)).Count(&existingOwner).Error; err != nil {
				return err
			}
			if existingOwner > 0 {
				return fmt.Errorf("client %s already has a reseller owner record", account.Email)
			}
			if err := tx.Create(&model.ResellerClient{
				Email: account.Email, UserId: adminID, InboundId: membership.InboundId,
				AllTimeBase: traffic.AllTime,
			}).Error; err != nil {
				return err
			}
			for gid := range accountGroups[account.Id] {
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.AccountGroup{
					AccountID: account.Id, GroupID: gid,
				}).Error; err != nil {
					return err
				}
			}
		}
		for _, gid := range groupIDs {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.RepresentativeGroupAccess{
				UserID: adminID, GroupID: gid,
			}).Error; err != nil {
				return err
			}
		}
		if err := tx.Where("user_id = ?", adminID).Delete(&model.AdminGroupAccess{}).Error; err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", adminID).Delete(&model.InboundAccess{}).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.User{}).Where("id = ?", adminID).Updates(map[string]any{
			"is_reseller": true,
			"is_super_admin": false,
			"permissions": model.Permission(0),
			"admin_role_id": 0,
			"representative_role_id": roleID,
			"group_access": true,
			"representative_overrides": "",
			"session_version": gorm.Expr("session_version + 1"),
		}).Error; err != nil {
			return err
		}
		_, err = reconcileRepresentatives(tx)
		return err
	}, database.AccountAudit{ActorID: actor.Id})
}
