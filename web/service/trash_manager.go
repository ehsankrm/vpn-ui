package service

import (
	"errors"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

// DeleteManager archives the account and its clients in one transaction. Owned
// inbounds stay in service under the panel owner while the administrator is gone.
func (TrashService) DeleteManager(actor *model.User, id int, representative bool, mode string) ([]int, int, error) {
	return (TrashService{}).DeleteManagerWithTransfer(actor, id, representative, mode, 0)
}

// DeleteManagerWithTransfer archives the account and its clients in one transaction.
// In keep mode, when transferToUserID > 0, live accounts and reseller_clients rows are
// reassigned to that user and recorded so restore returns them to the original creator.
func (TrashService) DeleteManagerWithTransfer(actor *model.User, id int, representative bool, mode string, transferToUserID int) ([]int, int, error) {
	if actor == nil || actor.Id == id || (!representative && !actor.IsPanelOwner) {
		return nil, 0, ErrProtectedAdmin
	}
	var touched []int
	deleted := 0
	keepClients := mode == DeleteModeKeep
	err := database.AccountAuditTransaction(database.GetDB(), func(tx *gorm.DB) error {
		touched = nil
		deleted = 0
		var target model.User
		if err := tx.First(&target, id).Error; err != nil {
			return err
		}
		if target.IsPanelOwner || target.IsReseller != representative {
			return ErrProtectedAdmin
		}
		if target.IsSuperAdmin {
			last, err := (&AdminService{}).isLastSuperAdmin(tx, id)
			if err != nil {
				return err
			}
			if last {
				return ErrLastSuperAdmin
			}
		}
		if representative && !actor.IsPanelOwner && !actor.IsSuperAdmin {
			if err := trashRequireRows(tx, "reseller_profiles", "user_id = ? AND created_by = ?", id, actor.Id); err != nil {
				return err
			}
		}
		if representative && mode != DeleteModeKeep && mode != DeleteModeCascade {
			var clients int64
			if err := tx.Model(&model.ResellerClient{}).Where("user_id = ?", id).Count(&clients).Error; err != nil {
				return err
			}
			if clients > 0 {
				return ErrResellerHasClients
			}
		}
		if representative && !keepClients {
			var emails []string
			if err := tx.Model(&model.ResellerClient{}).Where("user_id = ?", id).
				Where("NOT EXISTS (SELECT 1 FROM accounts WHERE LOWER(TRIM(accounts.email)) = LOWER(TRIM(reseller_clients.email)))").
				Pluck("email", &emails).Error; err != nil {
				return err
			}
			ids, err := servingInboundIds(tx, emails...)
			if err != nil {
				return err
			}
			for _, inboundID := range ids {
				if err := (&AccountService{}).SyncInboundAccounts(tx, inboundID); err != nil {
					return err
				}
			}
		}
		var err error
		touched, deleted, err = archiveAndRemoveManager(tx, target, keepClients, transferToUserID)
		return err
	}, database.AccountAudit{ActorID: actor.Id})
	return touched, deleted, err
}

func archiveAndRemoveManager(tx *gorm.DB, target model.User, keepClients bool, transferToUserID int) ([]int, int, error) {
	id := target.Id
	var ownerID int
	if err := tx.Model(&model.User{}).Where("is_panel_owner = ?", true).Select("id").Scan(&ownerID).Error; err != nil {
		return nil, 0, err
	}
	users, err := trashRows(tx, "users", "id = ?", id)
	if err != nil {
		return nil, 0, err
	}
	if len(users) != 1 {
		return nil, 0, gorm.ErrRecordNotFound
	}
	snapshot := trashSnapshot{User: users[0]}
	parts := []struct {
		table string
		rows  *[]trashRow
	}{
		{"inbound_accesses", &snapshot.InboundGrants}, {"admin_group_accesses", &snapshot.AdminGroups},
		{"representative_group_accesses", &snapshot.RepresentativeGroups}, {"reseller_profiles", &snapshot.Profile},
		{"panel_activity_reads", &snapshot.ReadPositions},
	}
	for _, part := range parts {
		*part.rows, err = trashRows(tx, part.table, "user_id = ?", id)
		if err != nil {
			return nil, 0, err
		}
	}
	if err := tx.Table("inbounds").Where("user_id = ?", id).Select("id, protocol").Scan(&snapshot.OwnedInbounds).Error; err != nil {
		return nil, 0, err
	}
	if err := tx.Model(&model.ResellerProfile{}).Where("created_by = ? AND user_id <> ?", id, id).
		Pluck("user_id", &snapshot.ManagedRepresentatives).Error; err != nil {
		return nil, 0, err
	}
	var accounts []model.Account
	if err := tx.Table("accounts a").Where("("+database.ActivityOwnerSQL+") = ?", id).Find(&accounts).Error; err != nil {
		return nil, 0, err
	}
	var transferTarget *model.User
	effectiveTransferID := ownerID
	if keepClients && transferToUserID > 0 {
		if transferToUserID == id {
			return nil, 0, ErrTrashConflict
		}
		var tt model.User
		if err := tx.First(&tt, transferToUserID).Error; err != nil {
			return nil, 0, err
		}
		transferTarget = &tt
		effectiveTransferID = tt.Id
		snapshot.TransferTargetUserID = tt.Id
	}
	if keepClients {
		// Preserve only the assignments in keep mode. The live accounts can continue
		// changing while the reseller is gone and their service data stays live.
		snapshot.HandedOverClients, err = trashRows(tx, "reseller_clients", "user_id = ?", id)
		if err != nil {
			return nil, 0, err
		}
		accountByID := map[int]model.Account{}
		for _, account := range accounts {
			accountByID[account.Id] = account
		}
		recordedAccount := map[int]bool{}
		var confirmedOwned []model.Account
		if err := tx.Model(&model.Account{}).
			Where("owner_admin_id = ? AND owner_confirmed = ?", id, true).
			Order("id ASC").
			Find(&confirmedOwned).Error; err != nil {
			return nil, 0, err
		}
		for _, acc := range confirmedOwned {
			recordedAccount[acc.Id] = true
			snapshot.HandedOverAccounts = append(snapshot.HandedOverAccounts, trashRow{
				"account_id":               int64(acc.Id),
				"email":                    acc.Email,
				"previous_owner_admin_id":  int64(acc.OwnerAdminID),
				"previous_owner_confirmed": acc.OwnerConfirmed,
			})
		}
		for _, row := range snapshot.HandedOverClients {
			row["trash_account_id"] = int64(0)
			for _, account := range accounts {
				if accountKey(row.string("email")) == accountKey(account.Email) {
					row["trash_account_id"] = int64(account.Id)
					if transferTarget != nil && !recordedAccount[account.Id] {
						recordedAccount[account.Id] = true
						snapshot.HandedOverAccounts = append(snapshot.HandedOverAccounts, trashRow{
							"account_id":               int64(account.Id),
							"email":                    account.Email,
							"previous_owner_admin_id":  int64(account.OwnerAdminID),
							"previous_owner_confirmed": account.OwnerConfirmed,
						})
					}
					break
				}
			}
		}
		_ = accountByID
	} else {
		for _, account := range accounts {
			client, err := snapshotTrashClient(tx, account.Id)
			if err != nil {
				return nil, 0, err
			}
			snapshot.Clients = append(snapshot.Clients, client)
		}
	}
	// Record unconfirmed inferred ownership evidence atomically in the trash snapshot
	// and never auto-confirm, transfer, or silently erase inferred_owner_id.
	var inferredRows []struct {
		ID              int
		InferredOwnerID int
		OwnerAdminID    int
		OwnerConfirmed  bool
	}
	if err := tx.Table("accounts").
		Select("id, inferred_owner_id, owner_admin_id, owner_confirmed").
		Where("inferred_owner_id = ? AND NOT owner_confirmed", id).
		Order("id ASC").
		Scan(&inferredRows).Error; err != nil {
		return nil, 0, err
	}
	for _, row := range inferredRows {
		snapshot.UnconfirmedInferredAccounts = append(snapshot.UnconfirmedInferredAccounts, trashRow{
			"account_id":        int64(row.ID),
			"inferred_owner_id": int64(row.InferredOwnerID),
			"owner_admin_id":    int64(row.OwnerAdminID),
			"owner_confirmed":   row.OwnerConfirmed,
			"ownership_status":  "unresolved",
		})
	}
	if err := saveTrash(tx, ownerID, TrashManager, target.Username, snapshot); err != nil {
		return nil, 0, err
	}
	var touched []int
	if !keepClients {
		for _, account := range accounts {
			ids, err := removeTrashClient(tx, account)
			if err != nil {
				return nil, 0, err
			}
			touched = append(touched, ids...)
		}
	}
	// Only transfer explicitly confirmed ownership; unconfirmed accounts must remain fail-closed.
	if err := tx.Model(&model.Account{}).
		Where("owner_admin_id = ? AND owner_confirmed = ?", id, true).
		UpdateColumn("owner_admin_id", effectiveTransferID).Error; err != nil {
		return nil, 0, err
	}
	// Preserve accounts.inferred_owner_id as unresolved historical evidence until
	// explicit human confirmation; do not set owner_admin_id or owner_confirmed=1.
	if err := tx.Model(&model.Inbound{}).Where("user_id = ?", id).UpdateColumn("user_id", ownerID).Error; err != nil {
		return nil, 0, err
	}
	if err := tx.Model(&model.ResellerProfile{}).Where("created_by = ?", id).UpdateColumn("created_by", ownerID).Error; err != nil {
		return nil, 0, err
	}
	if err := tx.Model(&model.OwnerWallet{}).Where("parent_user_id = ?", id).UpdateColumn("parent_user_id", ownerID).Error; err != nil {
		return nil, 0, err
	}
	if keepClients && transferTarget != nil {
		if transferTarget.IsReseller {
			// Reassign existing reseller_clients rows in place so unique email index is preserved.
			if err := tx.Model(&model.ResellerClient{}).Where("user_id = ?", id).UpdateColumn("user_id", transferTarget.Id).Error; err != nil {
				return nil, 0, err
			}
		} else {
			if err := tx.Table("reseller_clients").Where("user_id = ?", id).Delete(map[string]any{}).Error; err != nil {
				return nil, 0, err
			}
		}
		for _, row := range snapshot.HandedOverClients {
			accountID := row.integer("trash_account_id")
			if accountID <= 0 {
				continue
			}
			if err := tx.Model(&model.Account{}).
				Where("id = ?", accountID).
				UpdateColumns(map[string]any{
					"owner_admin_id":  transferTarget.Id,
					"owner_confirmed": true,
				}).Error; err != nil {
				return nil, 0, err
			}
		}
	} else {
		if err := tx.Table("reseller_clients").Where("user_id = ?", id).Delete(map[string]any{}).Error; err != nil {
			return nil, 0, err
		}
	}
	for _, table := range []string{"inbound_accesses", "admin_group_accesses",
		"representative_group_accesses", "reseller_profiles", "panel_activity_reads"} {
		if err := tx.Table(table).Where("user_id = ?", id).Delete(map[string]any{}).Error; err != nil {
			return nil, 0, err
		}
	}
	// A restored manager must establish a new Telegram connection. Keep its
	// branding by panel ID, but invalidate the old identity and invitation.
	if err := tx.Model(&model.TelegramManager{}).Where("user_id=?", id).
		UpdateColumns(map[string]any{"telegram_id": nil, "link_hash": nil, "link_expires": 0}).Error; err != nil {
		return nil, 0, err
	}
	return touched, len(snapshot.Clients), tx.Delete(&target).Error
}

func restoreTrashManager(tx *gorm.DB, actor *model.User, s *trashSnapshot) error {
	id, name := s.User.integer("id"), s.User.string("username")
	if id <= 0 || name == "" || !actor.IsPanelOwner || s.User["is_panel_owner"] == true {
		return ErrTrashConflict
	}
	var count int64
	if err := tx.Model(&model.User{}).Where("id = ? OR LOWER(TRIM(username)) = ?", id, accountKey(name)).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return ErrTrashConflict
	}
	for _, role := range []struct{ key, table string }{
		{"admin_role_id", "admin_roles"}, {"representative_role_id", "representative_roles"},
	} {
		if roleID := s.User.integer(role.key); roleID > 0 {
			if err := trashRequireRows(tx, role.table, "id = ?", roleID); err != nil {
				return err
			}
		}
	}
	for _, grant := range s.InboundGrants {
		if err := trashRequireRows(tx, "inbounds", "id = ?", grant.integer("inbound_id")); err != nil {
			return err
		}
	}
	for _, groups := range [][]trashRow{s.AdminGroups, s.RepresentativeGroups} {
		for _, group := range groups {
			if err := trashRequireRows(tx, "client_groups", "id = ?", group.integer("group_id")); err != nil {
				return err
			}
		}
	}
	for _, profile := range s.Profile {
		if manager := profile.integer("created_by"); manager != 0 {
			if err := trashRequireRows(tx, "users", "id = ? AND NOT is_reseller", manager); err != nil {
				return err
			}
		}
	}
	// Restoring the password and the user ID must not reactivate old cookies.
	s.User["session_version"] = s.User.integer("session_version") + 1
	s.User["is_panel_owner"] = false
	if err := insertTrashRows(tx, "users", s.User); err != nil {
		return err
	}
	for table, rows := range map[string][]trashRow{
		"inbound_accesses": s.InboundGrants, "admin_group_accesses": s.AdminGroups,
		"representative_group_accesses": s.RepresentativeGroups, "reseller_profiles": s.Profile,
		"panel_activity_reads": s.ReadPositions,
	} {
		if err := insertTrashRows(tx, table, rows...); err != nil {
			return err
		}
	}
	for _, ref := range s.OwnedInbounds {
		result := tx.Model(&model.Inbound{}).Where("id = ? AND protocol = ? AND user_id = ?", ref.ID, ref.Protocol, actor.Id).
			UpdateColumn("user_id", id)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrTrashConflict
		}
	}
	for _, representative := range s.ManagedRepresentatives {
		result := tx.Model(&model.ResellerProfile{}).Where("user_id = ? AND created_by = ?", representative, actor.Id).
			UpdateColumn("created_by", id)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrTrashConflict
		}
	}
	allowedOwners := []int{0, actor.Id}
	if s.TransferTargetUserID > 0 && s.TransferTargetUserID != actor.Id {
		allowedOwners = append(allowedOwners, s.TransferTargetUserID)
	}
	for _, row := range s.HandedOverClients {
		accountID := row.integer("trash_account_id")
		if accountID == 0 {
			continue // stale ownership record had no live account at deletion
		}
		email := accountKey(row.string("email"))
		var account model.Account
		err := tx.Where("id = ? AND LOWER(TRIM(email)) = ? AND owner_admin_id IN ?", accountID, email, allowedOwners).First(&account).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrTrashConflict
		}
		if err != nil {
			return err
		}
		if s.TransferTargetUserID > 0 && int64(s.TransferTargetUserID) != id {
			if err := tx.Table("reseller_clients").
				Where("user_id = ? AND LOWER(TRIM(email)) = ?", s.TransferTargetUserID, email).
				Delete(map[string]any{}).Error; err != nil {
				return err
			}
		}
		delete(row, "trash_account_id")
		if err := insertTrashRows(tx, "reseller_clients", row); err != nil {
			return err
		}
	}
	for _, row := range s.HandedOverAccounts {
		accountID := row.integer("account_id")
		if accountID <= 0 {
			continue
		}
		prevOwnerID := row.integer("previous_owner_admin_id")
		prevConfirmed, _ := row["previous_owner_confirmed"].(bool)
		if err := tx.Model(&model.Account{}).
			Where("id = ? AND owner_admin_id IN ?", accountID, allowedOwners).
			UpdateColumns(map[string]any{
				"owner_admin_id":  prevOwnerID,
				"owner_confirmed": prevConfirmed,
			}).Error; err != nil {
			return err
		}
	}
	return nil
}
