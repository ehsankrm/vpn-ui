package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const groupsMigrationKey = "clientGroupsMigrationV1"

type GroupService struct{}
type GroupTierBadge struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	BadgeKey string `json:"badgeKey"`
	ColorHex string `json:"colorHex"`
}

type GroupView struct {
	model.ClientGroup
	InboundIDs     []int            `json:"inboundIds"`
	Members        int64            `json:"members"`
	Tiers          []GroupTierBadge `json:"tiers,omitempty"`
	WalletEnforced bool             `json:"walletEnforced,omitempty"`
}

func GroupsMigrated(tx *gorm.DB) bool {
	if tx == nil {
		return false
	}
	var marker model.Setting
	return tx.Where("key = ?", groupsMigrationKey).First(&marker).Error == nil && marker.Value == "1"
}

// Migrate applies the versioned compatibility and imported-group migrations.
// Existing customer memberships and credentials are never rewritten.
// Each migration commits with its marker; later inbounds stay ungrouped.
func (s *GroupService) Migrate() error {
	if err := s.migrateV1(); err != nil {
		return err
	}
	if err := s.migrateImportedGroupsAndGrants(); err != nil {
		return err
	}
	return s.migrateAdminGroups()
}

func (s *GroupService) migrateV1() error {
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		if GroupsMigrated(tx) {
			return nil
		}
		if !(&AccountService{}).AccountsMigrated() {
			return errors.New("accounts migration must complete before groups migration")
		}
		var inbounds []model.Inbound
		if err := tx.Order("id").Find(&inbounds).Error; err != nil {
			return err
		}
		byInbound := map[int]int{}
		byTag := map[string]int{}
		for _, ib := range inbounds {
			// A partially prepared database or a test fixture may already carry the
			// canonical mapping. Reuse exactly one existing Group instead of creating
			// a second mapping that would make quota scope ambiguous. Multiple mappings
			// are not repaired heuristically: they are unsafe and must fail closed.
			var links []model.GroupInbound
			if err := tx.Where("inbound_id = ?", ib.Id).Order("group_id").Find(&links).Error; err != nil {
				return err
			}
			if len(links) > 1 {
				return fmt.Errorf("inbound %d already belongs to %d groups before migration", ib.Id, len(links))
			}
			var group model.ClientGroup
			if len(links) == 1 {
				if err := tx.First(&group, links[0].GroupID).Error; err != nil {
					return fmt.Errorf("inbound %d has a dangling Group mapping: %w", ib.Id, err)
				}
			} else {
				name := strings.TrimSpace(ib.Remark)
				if name == "" {
					name = ib.Tag
				}
				if name == "" {
					name = "Inbound"
				}
				group = model.ClientGroup{Name: fmt.Sprintf("%s (#%d)", name, ib.Id)}
				if err := tx.Create(&group).Error; err != nil {
					return err
				}
				if err := tx.Create(&model.GroupInbound{GroupID: group.ID, InboundID: ib.Id}).Error; err != nil {
					return err
				}
			}
			byInbound[ib.Id] = group.ID
			byTag[ib.Tag] = group.ID
		}
		var memberships []model.AccountInbound
		if err := tx.Find(&memberships).Error; err != nil {
			return err
		}
		for _, m := range memberships {
			if gid := byInbound[m.InboundId]; gid > 0 {
				var existing model.AccountGroup
				err := tx.Where("account_id = ? AND group_id = ?", m.AccountId, gid).First(&existing).Error
				if err == nil {
					continue
				}
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				if err := tx.Create(&model.AccountGroup{AccountID: m.AccountId, GroupID: gid}).Error; err != nil {
					return err
				}
			}
		}
		// Translate imported role IDs to the new per-inbound groups. Preserve every
		// other access-policy field and the distinction between null and an empty set.
		var resources []model.PasarGuardResource
		if err := tx.Where("kind IN ?", []string{"inbounds", "inbounds_groups_association"}).Find(&resources).Error; err != nil {
			return err
		}
		tags := map[string]string{}
		associations := map[int][]string{}
		for _, res := range resources {
			var row map[string]string
			if err := json.Unmarshal([]byte(res.Data), &row); err != nil {
				return err
			}
			if res.Kind == "inbounds" {
				tags[row["id"]] = row["tag"]
			} else {
				gid, _ := strconv.Atoi(row["group_id"])
				associations[gid] = append(associations[gid], row["inbound_id"])
			}
		}
		var roles []model.RepresentativeRole
		if err := tx.Find(&roles).Error; err != nil {
			return err
		}
		for _, role := range roles {
			var access map[string]json.RawMessage
			if role.Access == "" {
				role.Access = "{}"
			}
			if err := json.Unmarshal([]byte(role.Access), &access); err != nil {
				return err
			}
			var allowed *[]int
			if err := json.Unmarshal(access["allowed_group_ids"], &allowed); err != nil && len(access["allowed_group_ids"]) > 0 {
				return err
			}
			if allowed == nil {
				continue
			}
			translated := []int{}
			seen := map[int]bool{}
			for _, gid := range *allowed {
				for _, sid := range associations[gid] {
					if id := byTag[tags[sid]]; id > 0 && !seen[id] {
						translated = append(translated, id)
						seen[id] = true
					}
				}
			}
			if access == nil {
				access = map[string]json.RawMessage{}
			}
			encoded, _ := json.Marshal(translated)
			access["allowed_group_ids"] = encoded
			encoded, _ = json.Marshal(access)
			if err := tx.Model(&role).Update("access", string(encoded)).Error; err != nil {
				return err
			}
		}
		return tx.Create(&model.Setting{Key: groupsMigrationKey, Value: "1"}).Error
	})
}

func roleGroupIDs(tx *gorm.DB, user *model.User) (*[]int, error) {
	if user == nil {
		return nil, errors.New("not found")
	}
	if !user.IsRepresentativeAccount() || user.RepresentativeRoleID <= 0 {
		return nil, nil
	}
	var role model.RepresentativeRole
	if err := tx.First(&role, user.RepresentativeRoleID).Error; err != nil {
		return nil, err
	}
	var access struct {
		Allowed *[]int `json:"allowed_group_ids"`
	}
	if role.Access == "" {
		role.Access = "{}"
	}
	if err := json.Unmarshal([]byte(role.Access), &access); err != nil {
		return nil, err
	}
	return access.Allowed, nil
}
func (s *GroupService) List(user *model.User, management bool) ([]GroupView, error) {
	return s.list(database.GetDB(), user, management)
}

func (s *GroupService) list(tx *gorm.DB, user *model.User, management bool) ([]GroupView, error) {
	rows := []GroupView{}
	if user == nil || !user.Enable {
		return rows, errors.New("not found")
	}
	if management && (user.IsRepresentativeAccount() || !user.Can(model.PermAccessGroups)) {
		return rows, errors.New("not allowed")
	}
	visible, err := (&AccountService{}).assignableInboundsFor(tx, user)
	if err != nil {
		return nil, err
	}
	scope := map[int]bool{}
	for _, ib := range visible {
		scope[ib.InboundId] = true
	}
	var groups []model.ClientGroup
	if err := tx.Order("id").Find(&groups).Error; err != nil {
		return nil, err
	}
	var links []model.GroupInbound
	if err := tx.Order("inbound_id").Find(&links).Error; err != nil {
		return nil, err
	}
	groupInbounds := make(map[int][]int, len(groups))
	for _, link := range links {
		groupInbounds[link.GroupID] = append(groupInbounds[link.GroupID], link.InboundID)
	}
	allowed, err := roleGroupIDs(tx, user)
	if err != nil {
		return nil, err
	}
	representative := user.IsRepresentativeAccount()
	var grantedIDs []int
	if user.GroupAccess {
		switch {
		case representative:
			err = tx.Model(&model.RepresentativeGroupAccess{}).Where("user_id = ?", user.Id).Pluck("group_id", &grantedIDs).Error
		case !user.IsSuperAdmin:
			err = tx.Model(&model.AdminGroupAccess{}).Where("user_id = ?", user.Id).Pluck("group_id", &grantedIDs).Error
		}
		if err != nil {
			return nil, err
		}
	}
	granted := make(map[int]bool, len(grantedIDs))
	for _, id := range grantedIDs {
		granted[id] = true
	}
	for _, g := range groups {
		ids := groupInbounds[g.ID]
		if ids == nil {
			ids = []int{}
		}
		ok := user.IsSuperAdmin || len(ids) > 0
		for _, id := range ids {
			if !scope[id] {
				ok = false
			}
		}
		if !management && allowed != nil {
			found := false
			for _, id := range *allowed {
				if id == g.ID {
					found = true
				}
			}
			ok = ok && found
		}
		if !representative && user.GroupAccess && !user.IsSuperAdmin {
			ok = granted[g.ID] // Explicit group grants also cover empty and disabled groups.
		}
		if !management && (g.Disabled || (len(ids) == 0 && !user.IsSuperAdmin)) {
			ok = false
		}
		if representative && user.GroupAccess {
			ok = ok && granted[g.ID]
		}
		if !ok {
			continue
		}
		count := int64(0)
		// Representatives must not learn other sellers' customer counts.
		if management {
			if err := tx.Model(&model.AccountGroup{}).Where("group_id = ?", g.ID).Count(&count).Error; err != nil {
				return nil, err
			}
		}
		rows = append(rows, GroupView{ClientGroup: g, InboundIDs: ids, Members: count})
	}
	return rows, nil
}
func (s *GroupService) Resolve(user *model.User, groupIDs []int) ([]int, error) {
	return s.resolve(database.GetDB(), user, groupIDs)
}

func (s *GroupService) resolve(tx *gorm.DB, user *model.User, groupIDs []int) ([]int, error) {
	groups, err := s.list(tx, user, false)
	if err != nil {
		return nil, err
	}
	byID := map[int]GroupView{}
	for _, g := range groups {
		byID[g.ID] = g
	}
	seen := map[int]bool{}
	ids := []int{}
	for _, id := range groupIDs {
		g, ok := byID[id]
		if !ok {
			return nil, errors.New("group is outside your allowed groups or inbound access")
		}
		for _, ib := range g.InboundIDs {
			if !seen[ib] {
				ids = append(ids, ib)
				seen[ib] = true
			}
		}
	}
	sort.Ints(ids)
	return ids, nil
}
func groupUnion(tx *gorm.DB, accountID int) ([]int, error) {
	ids := []int{}
	err := tx.Model(&model.GroupInbound{}).Select("DISTINCT group_inbounds.inbound_id").Joins("JOIN account_groups ag ON ag.group_id = group_inbounds.group_id").Joins("JOIN client_groups cg ON cg.id = group_inbounds.group_id AND cg.disabled = 0").Where("ag.account_id = ?", accountID).Order("group_inbounds.inbound_id").Pluck("group_inbounds.inbound_id", &ids).Error
	return ids, err
}

// projectGroups preserves existing AccountInbound rows (including disabled flags,
// per-protocol credentials, slots and traffic). Only new memberships are admitted.
func projectGroups(tx *gorm.DB, accountID int) ([]int, error) {
	ids, err := groupUnion(tx, accountID)
	if err != nil {
		return nil, err
	}
	var account model.Account
	if err := tx.First(&account, accountID).Error; err != nil {
		return nil, err
	}
	var inbounds []*model.Inbound
	if len(ids) > 0 {
		if err := tx.Where("id IN ?", ids).Find(&inbounds).Error; err != nil {
			return nil, err
		}
	}
	if err := (&AccountService{}).ValidateMembershipSet(inbounds); err != nil {
		return nil, err
	}
	for _, ib := range inbounds {
		if err := admitAccountOnInbound(ib, account.Email); err != nil {
			return nil, err
		}
	}
	accounts := &AccountService{}
	if err := accounts.SetMemberships(tx, accountID, ids); err != nil {
		return nil, err
	}
	return accounts.ProjectAccount(tx, accountID)
}

// enforceNewGroupQuotaMembershipsTx makes group membership changes participate in
// the quota ledger. One allocation is created per matching quota/account pair;
// additional inbound memberships covered by the same quota reuse that allocation.
func accountGroupIDsTx(tx *gorm.DB, accountID int) ([]int, error) {
	var ids []int
	if tx == nil || accountID <= 0 {
		return ids, nil
	}
	err := tx.Model(&model.AccountGroup{}).Where("account_id = ?", accountID).
		Order("group_id ASC").Pluck("group_id", &ids).Error
	return ids, err
}

func removedGroupIDs(before, after []int) []int {
	remaining := make(map[int]bool, len(after))
	for _, id := range after {
		remaining[id] = true
	}
	removed := make([]int, 0)
	for _, id := range before {
		if !remaining[id] {
			removed = append(removed, id)
		}
	}
	sort.Ints(removed)
	return uniqueGroupIDs(removed)
}

func refundRemovedGroupQuotaMembershipsTx(tx *gorm.DB, account *model.Account, removed []int, reason string) error {
	if tx == nil || account == nil || account.Id <= 0 || len(removed) == 0 {
		return nil
	}
	for _, groupID := range uniqueGroupIDs(removed) {
		operationKey := fmt.Sprintf("membership-remove:%d:%d:%d", account.Id, groupID, time.Now().UnixNano())
		if _, err := database.RefundQuotaClientByEmailForGroupTx(tx, groupID, account.Email, reason, operationKey); err != nil {
			return err
		}
	}
	remaining, err := accountGroupIDsTx(tx, account.Id)
	if err != nil {
		return err
	}
	walletKey := fmt.Sprintf("wallet-group-remove:%d:%d", account.Id, time.Now().UnixNano())
	if _, err := database.ReleaseOrShrinkAccountGroupsTx(tx, account.Id, remaining, 0, walletKey, reason, time.Now().UTC()); err != nil {
		return err
	}
	return nil
}

// enforceAccountGroupQuotaCoverageTx treats AccountGroup as the source of truth.
// Inbound membership rows are derived serving projections and never determine quota scope.
func enforceAccountGroupQuotaCoverageTx(tx *gorm.DB, account *model.Account, groupIDs []int) ([]int, error) {
	if tx == nil || account == nil || len(groupIDs) == 0 {
		return nil, nil
	}
	ownerID, err := database.QuotaOwnerUserIDTx(tx, account)
	if err != nil {
		return nil, err
	}
	// Never bill the actor merely because they can see an unowned legacy account.
	if ownerID <= 0 {
		return nil, nil
	}
	sortedForKey := uniqueGroupIDs(groupIDs)
	sort.Ints(sortedForKey)

	// New rule: if a non-owner reseller/sub-reseller/admin selects a group that has NO tier/plan
	// assigned to it (neither globally on client_groups.tier_id nor in ResellerTierPrice.GroupIDsJSON),
	// deny client creation with a clear localized error.
	if tx.Migrator().HasTable(&model.User{}) && tx.Migrator().HasTable(&model.ClientGroup{}) && tx.Migrator().HasTable(&model.OwnerWallet{}) {
		var ownerUser model.User
		if err := tx.Select("id, is_panel_owner, is_reseller").Where("id = ?", ownerID).First(&ownerUser).Error; err == nil && !ownerUser.IsPanelOwner {
			var walletCount int64
			_ = tx.Model(&model.OwnerWallet{}).Where("owner_user_id = ?", ownerID).Count(&walletCount).Error
			if walletCount > 0 {
				var globalTiered int64
				_ = tx.Model(&model.ClientGroup{}).
					Where("id IN ? AND tier_id IS NOT NULL AND tier_id > 0", sortedForKey).
					Count(&globalTiered).Error
				if globalTiered == 0 && len(database.GroupTierIDsFromResellerPricesTx(tx, ownerID, sortedForKey)) == 0 {
					return nil, database.ErrWalletGroupAccessDenied
				}
			}
		}
	}

	// v1.1.6 Tiered Credit Wallet wiring: fail-closed Max-Tier Hold / delta update
	// when owner has a wallet and any assigned group is linked to a GroupTier.
	// Strictly a no-op for legacy owners without a wallet or untiered groups.
	var holdGen int64
	if tx.Migrator().HasTable(&model.WalletLedger{}) {
		_ = tx.Model(&model.WalletLedger{}).Where("account_id = ? AND event_type = ?", account.Id, model.WalletLedgerHoldRelease).Count(&holdGen).Error
	}
	walletKey := fmt.Sprintf("wallet-group-assign:%d:g%d:%v:%d", account.Id, holdGen, sortedForKey, account.TotalGB)
	if hold, err := database.HoldOrUpdateAccountGroupsTx(tx, account.Id, ownerID, sortedForKey, account.TotalGB, ownerID, walletKey, "account group wallet hold", time.Now().UTC()); err != nil {
		return nil, err
	} else if hold != nil {
		speedUpdates := map[string]any{}
		if hold.MaxDownloadKbps > 0 {
			limitKBs := float64(hold.MaxDownloadKbps) / 8.0
			if account.SpeedLimitDown == nil || *account.SpeedLimitDown == 0 || limitKBs < *account.SpeedLimitDown {
				account.SpeedLimitDown = &limitKBs
				speedUpdates["speed_limit_down"] = limitKBs
			}
		}
		if hold.MaxUploadKbps > 0 {
			limitKBs := float64(hold.MaxUploadKbps) / 8.0
			if account.SpeedLimitUp == nil || *account.SpeedLimitUp == 0 || limitKBs < *account.SpeedLimitUp {
				account.SpeedLimitUp = &limitKBs
				speedUpdates["speed_limit_up"] = limitKBs
			}
		}
		if len(speedUpdates) > 0 {
			if err := tx.Model(&model.Account{}).Where("id = ?", account.Id).Updates(speedUpdates).Error; err != nil {
				return nil, err
			}
		}
	}
	var quotaCount int64
	if err := tx.Model(&model.Quota{}).Where("owner_user_id = ?", ownerID).Count(&quotaCount).Error; err != nil {
		return nil, err
	}
	if quotaCount == 0 {
		return nil, nil
	}

	groupIDs = uniqueGroupIDs(groupIDs)
	sort.Ints(groupIDs)
	client := model.Client{
		Email: account.Email, TotalGB: account.TotalGB, ExpiryTime: account.ExpiryTime,
		RenewalDuration: account.RenewalDuration, Enable: account.Enable,
		LimitIP: account.LimitIP, SpeedLimitDown: account.SpeedLimitDown,
		SpeedLimitUp: account.SpeedLimitUp, FairUse: account.FairUse,
		UserLimitOverride: account.UserLimitOverride, WgConfigCount: account.WgConfigCount,
		AwgConfigCount: account.AwgConfigCount, GreConfigCount: account.GreConfigCount,
	}
	for _, groupID := range groupIDs {
		quota, err := database.FindOwnerQuotaForGroupTx(tx, ownerID, groupID)
		if err != nil {
			return nil, err
		}
		if quota == nil {
			return nil, fmt.Errorf("group %d is not covered by an active quota for owner %d", groupID, ownerID)
		}
		if err := database.EnforceQuotaClientCreateForGroupTx(tx, ownerID, groupID, []model.Client{client}, ""); err != nil {
			return nil, err
		}
		var refreshed model.Account
		if err := tx.First(&refreshed, account.Id).Error; err != nil {
			return nil, err
		}
		account.SpeedLimitDown = refreshed.SpeedLimitDown
		account.SpeedLimitUp = refreshed.SpeedLimitUp
		client.SpeedLimitDown = refreshed.SpeedLimitDown
		client.SpeedLimitUp = refreshed.SpeedLimitUp
	}
	return (&AccountService{}).ProjectAccount(tx, account.Id)
}

// Compatibility helpers for older account write paths. Once Group migration is
// active, AccountInbound is only a serving projection: quota/refund decisions
// must use AccountGroup and must never treat an Inbound ID as a Group ID.
func accountInboundIDsTx(tx *gorm.DB, accountID int) ([]int, error) {
	var ids []int
	if tx == nil || accountID <= 0 {
		return ids, nil
	}
	err := tx.Model(&model.AccountInbound{}).Where("account_id = ?", accountID).
		Order("inbound_id ASC").Pluck("inbound_id", &ids).Error
	return ids, err
}

func removedInboundIDs(before, after []int) []int {
	remaining := make(map[int]bool, len(after))
	for _, id := range after { remaining[id] = true }
	removed := make([]int, 0)
	for _, id := range before {
		if !remaining[id] { removed = append(removed, id) }
	}
	sort.Ints(removed)
	return uniqueGroupIDs(removed)
}

func refundRemovedInboundQuotaMembershipsTx(tx *gorm.DB, account *model.Account, removed []int, reason string) error {
	if tx == nil || account == nil || account.Id <= 0 || len(removed) == 0 {
		return nil
	}
	if GroupsMigrated(tx) {
		// Inbound projection changes do not remove a Client's Group assignment.
		// GroupService owns all Group membership refunds.
		return nil
	}
	// Pre-migration compatibility only. This branch is never used once the
	// authoritative Group membership schema is active.
	for _, inboundID := range uniqueGroupIDs(removed) {
		operationKey := fmt.Sprintf("legacy-membership-remove:%d:%d:%d", account.Id, inboundID, time.Now().UnixNano())
		if _, err := database.RefundQuotaClientByEmailTx(tx, inboundID, account.Email, reason, operationKey); err != nil {
			return err
		}
	}
	return nil
}

func enforceAccountInboundQuotaCoverageTx(tx *gorm.DB, account *model.Account, inboundIDs []int) ([]int, error) {
	if tx == nil || account == nil || len(inboundIDs) == 0 {
		return nil, nil
	}
	if GroupsMigrated(tx) {
		groupIDs, err := accountGroupIDsTx(tx, account.Id)
		if err != nil { return nil, err }
		return enforceAccountGroupQuotaCoverageTx(tx, account, groupIDs)
	}

	// Legacy pre-Group schema compatibility only.
	ownerID, err := database.QuotaOwnerUserIDTx(tx, account)
	if err != nil { return nil, err }
	if ownerID <= 0 { return nil, nil }
	var quotaCount int64
	if err := tx.Model(&model.Quota{}).Where("owner_user_id = ?", ownerID).Count(&quotaCount).Error; err != nil { return nil, err }
	if quotaCount == 0 { return nil, nil }
	inboundIDs = uniqueGroupIDs(inboundIDs)
	sort.Ints(inboundIDs)
	client := model.Client{
		Email: account.Email, TotalGB: account.TotalGB, ExpiryTime: account.ExpiryTime,
		RenewalDuration: account.RenewalDuration, Enable: account.Enable,
		LimitIP: account.LimitIP, SpeedLimitDown: account.SpeedLimitDown,
		SpeedLimitUp: account.SpeedLimitUp, FairUse: account.FairUse,
		UserLimitOverride: account.UserLimitOverride, WgConfigCount: account.WgConfigCount,
		AwgConfigCount: account.AwgConfigCount, GreConfigCount: account.GreConfigCount,
	}
	for _, inboundID := range inboundIDs {
		quota, err := database.FindOwnerQuotaForInboundTx(tx, ownerID, inboundID)
		if err != nil { return nil, err }
		if quota == nil { return nil, fmt.Errorf("inbound %d is not covered by an active legacy quota for owner %d", inboundID, ownerID) }
		if err := database.EnforceQuotaClientCreateTx(tx, ownerID, inboundID, []model.Client{client}, ""); err != nil { return nil, err }
		var refreshed model.Account
		if err := tx.First(&refreshed, account.Id).Error; err != nil { return nil, err }
		account.SpeedLimitDown, account.SpeedLimitUp = refreshed.SpeedLimitDown, refreshed.SpeedLimitUp
		client.SpeedLimitDown, client.SpeedLimitUp = refreshed.SpeedLimitDown, refreshed.SpeedLimitUp
	}
	return (&AccountService{}).ProjectAccount(tx, account.Id)
}

func (s *GroupService) Save(user *model.User, id int, name string, inboundIDs []int, disabled ...bool) (*GroupView, []int, error) {
	defer database.LockQuotaMutation()()
	action := model.PermCreateGroup
	if id > 0 {
		action = model.PermEditGroup
	}
	if !user.Can(action) {
		return nil, nil, errors.New("not allowed")
	}
	if user == nil || user.IsRepresentativeAccount() || !user.Can(model.PermAccessGroups) {
		return nil, nil, errors.New("not allowed")
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return nil, nil, errors.New("group name is required (maximum 200 bytes)")
	}
	visible, err := (&AccountService{}).AssignableInboundsFor(user)
	if err != nil {
		return nil, nil, err
	}
	scope := map[int]bool{}
	for _, ib := range visible {
		scope[ib.InboundId] = true
	}
	for _, ib := range inboundIDs {
		if !scope[ib] {
			return nil, nil, errors.New("not found")
		}
	}
	if id > 0 {
		rows, err := s.List(user, true)
		if err != nil {
			return nil, nil, err
		}
		found := false
		for _, g := range rows {
			if g.ID == id {
				found = true
			}
		}
		if !found {
			return nil, nil, errors.New("not found")
		}
	}
	if len(inboundIDs) == 0 && !user.IsSuperAdmin && !user.GroupAccess {
		return nil, nil, errors.New("only a super administrator can create or empty an unserved group")
	}
	group := model.ClientGroup{ID: id, Name: name}
	touched := []int{}
	err = database.AccountAuditTransaction(database.GetDB(), func(tx *gorm.DB) error {
		oldDisabled := false
		if id > 0 {
			if err := tx.First(&group, id).Error; err != nil {
				return err
			}
			oldDisabled = group.Disabled
			group.Name = name
		}
		if len(disabled) > 0 {
			group.Disabled = disabled[0]
		}
		if id == 0 {
			if err := tx.Create(&group).Error; err != nil {
				return err
			}
			if user.GroupAccess && !user.IsSuperAdmin {
				if err := tx.Create(&model.AdminGroupAccess{UserID: user.Id, GroupID: group.ID}).Error; err != nil {
					return err
				}
			}
		} else {
			if err := tx.Model(&group).Updates(map[string]any{"name": name, "disabled": group.Disabled}).Error; err != nil {
				return err
			}
		}
		if id > 0 {
			previous := []int{}
			if err := tx.Model(&model.GroupInbound{}).Where("group_id = ?", group.ID).Pluck("inbound_id", &previous).Error; err != nil {
				return err
			}
			wanted := map[int]bool{}
			for _, ib := range inboundIDs {
				wanted[ib] = true
			}
			same := len(previous) == len(wanted)
			for _, ib := range previous {
				if !wanted[ib] {
					same = false
				}
			}
			if same && oldDisabled == group.Disabled {
				return nil
			} // Renaming does not rewrite customer settings.
		}
		if err := tx.Where("group_id = ?", group.ID).Delete(&model.GroupInbound{}).Error; err != nil {
			return err
		}
		seen := map[int]bool{}
		for _, ib := range inboundIDs {
			if seen[ib] {
				continue
			}
			seen[ib] = true
			if err := tx.Create(&model.GroupInbound{GroupID: group.ID, InboundID: ib}).Error; err != nil {
				return err
			}
		}
		if len(inboundIDs) > 0 {
			if err := tx.Where("pending_group = ? AND inbound_id IN ?", true, inboundIDs).Delete(&model.InboundAccess{}).Error; err != nil {
				return err
			}
		}
		ids := []int{}
		if err := tx.Model(&model.AccountGroup{}).Where("group_id = ?", group.ID).Order("account_id").Pluck("account_id", &ids).Error; err != nil {
			return err
		}
		// Project sequentially in the transaction, so capacity checks see earlier
		// members and a full pool rolls back the definition and every affected user.
		for _, aid := range ids {
			var account model.Account
			if err := tx.First(&account, aid).Error; err != nil {
				return err
			}

			changed, err := projectGroups(tx, aid)
			if err != nil { return err }
			accountGroupIDs, err := accountGroupIDsTx(tx, aid)
			if err != nil { return err }
			// Editing a Group's Inbound set does not remove the account's Group
			// assignment, so the existing Group allocation remains authoritative.
			quotaTouched, err := enforceAccountGroupQuotaCoverageTx(tx, &account, accountGroupIDs)
			if err != nil {
				return err
			}
			touched = unionGroupIDs(touched, changed)
			touched = unionGroupIDs(touched, quotaTouched)
		}
		return nil
	}, database.GroupDefinitionAudit(user.Id))
	return &GroupView{ClientGroup: group, InboundIDs: inboundIDs}, touched, err
}
func unionGroupIDs(a, b []int) []int {
	seen := map[int]bool{}
	out := []int{}
	for _, ids := range [][]int{a, b} {
		for _, id := range ids {
			if !seen[id] {
				out = append(out, id)
				seen[id] = true
			}
		}
	}
	return out
}
func (s *GroupService) Delete(user *model.User, id int) error {
	if !user.Can(model.PermDeleteGroup) {
		return errors.New("not allowed")
	}
	groups, err := s.List(user, true)
	if err != nil {
		return err
	}
	found := false
	for _, g := range groups {
		if g.ID == id {
			found = true
		}
	}
	if !found {
		return errors.New("not found")
	}
	return database.AccountAuditTransaction(database.GetDB(), func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&model.AccountGroup{}).Where("group_id = ?", id).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return errors.New("group has users; reassign them before deleting it")
		}
		if err := tx.Model(&model.RepresentativeGroupAccess{}).Where("group_id = ?", id).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return errors.New("group is assigned to representatives; reassign them before deleting it")
		}
		if err := tx.Model(&model.AdminGroupAccess{}).Where("group_id = ? AND user_id != ?", id, user.Id).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return errors.New("group is assigned to administrators; reassign them before deleting it")
		}
		var roles []model.RepresentativeRole
		if err := tx.Find(&roles).Error; err != nil {
			return err
		}
		for _, r := range roles {
			var p struct {
				IDs []int `json:"allowed_group_ids"`
			}
			if r.Access == "" {
				r.Access = "{}"
			}
			if err := json.Unmarshal([]byte(r.Access), &p); err != nil {
				return err
			}
			for _, gid := range p.IDs {
				if gid == id {
					return errors.New("group is used by a representative role")
				}
			}
		}
		if err := tx.Where("group_id = ?", id).Delete(&model.AdminGroupAccess{}).Error; err != nil {
			return err
		}
		if err := tx.Where("group_id = ?", id).Delete(&model.GroupInbound{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.ClientGroup{}, id).Error
	}, database.AccountAudit{ActorID: user.Id})
}

// Apply writes account-to-group links and their inbound union in one transaction.
// Invisible existing groups are retained for delegated editors.
func (s *GroupService) Apply(user *model.User, email string, anchor int, groupIDs []int, operation ...database.AccountAudit) ([]int, error) {
	defer database.LockQuotaMutation()()
	choices, err := s.List(user, false)
	if err != nil {
		return nil, err
	}
	editable := map[int]bool{}
	for _, g := range choices {
		editable[g.ID] = true
	}
	for _, id := range groupIDs {
		if !editable[id] {
			return nil, errors.New("group is outside your allowed groups or inbound access")
		}
	}
	// The email is an account identifier, not proof of ownership. Check it before
	// touching the anchor or accepting any new group associations.
	if !user.IsSuperAdmin {
		if user.IsRepresentativeAccount() {
			owns, err := (&ResellerService{}).OwnsClientEmail(email, user.Id)
			if err != nil {
				return nil, err
			}
			if !owns {
				return nil, errors.New("not found")
			}
		} else {
			current, err := (&AccountService{}).InboundIdsForEmail(email)
			if err != nil {
				return nil, err
			}
			visible, err := (&AccountService{}).AssignableInboundsFor(user)
			if err != nil {
				return nil, err
			}
			hasAccess := false
			for _, id := range current {
				for _, ib := range visible {
					if ib.InboundId == id {
						hasAccess = true
					}
				}
			}
			if !hasAccess && anchor > 0 {
				for _, ib := range visible {
					if ib.InboundId != anchor {
						continue
					}
					var inbound model.Inbound
					if err := database.GetDB().First(&inbound, anchor).Error; err != nil {
						return nil, err
					}
					clients, err := (&InboundService{}).GetClients(&inbound)
					if err != nil {
						return nil, err
					}
					for _, client := range clients {
						if sameEmail(client.Email, email) {
							hasAccess = true
						}
					}
				}
			}
			if !hasAccess {
				return nil, errors.New("not found")
			}
		}
	}
	if len(operation) == 0 {
		operation = []database.AccountAudit{{ActorID: user.Id}}
	}
	touched := []int{}
	err = database.AccountAuditTransaction(database.GetDB(), func(tx *gorm.DB) error {
		accounts := &AccountService{}
		if anchor > 0 {
			if err := accounts.syncClientOnInbound(tx, anchor, email, 0); err != nil {
				return err
			}
		}
		account, err := accounts.GetAccountByEmailTx(tx, email)
		if err != nil {
			return err
		}
		if account == nil {
			return errors.New("account not found")
		}
		beforeGroupIDs, err := accountGroupIDsTx(tx, account.Id)
		if err != nil { return err }
		var existing []model.AccountGroup
		if err := tx.Where("account_id = ?", account.Id).Find(&existing).Error; err != nil {
			return err
		}
		keep := map[int]bool{}
		for _, id := range groupIDs {
			keep[id] = true
		}
		var remove []int
		for _, g := range existing {
			if !keep[g.GroupID] && editable[g.GroupID] {
				remove = append(remove, g.GroupID)
			}
			delete(keep, g.GroupID)
		}
		if len(remove) > 0 {
			if err := tx.Where("account_id = ? AND group_id IN ?", account.Id, remove).Delete(&model.AccountGroup{}).Error; err != nil {
				return err
			}
		}
		addedGroupIDs := make([]int, 0, len(keep))
		for id := range keep {
			addedGroupIDs = append(addedGroupIDs, id)
		}
		sort.Ints(addedGroupIDs)
		for _, id := range addedGroupIDs {
			if err := tx.Create(&model.AccountGroup{AccountID: account.Id, GroupID: id}).Error; err != nil {
				return err
			}
		}
		touched, err = projectGroups(tx, account.Id)
		if err != nil {
			return err
		}
		afterGroupIDs, err := accountGroupIDsTx(tx, account.Id)
		if err != nil { return err }
		if err := refundRemovedGroupQuotaMembershipsTx(tx, account, removedGroupIDs(beforeGroupIDs, afterGroupIDs), "group_membership_removed"); err != nil { return err }
		quotaTouched, err := enforceAccountGroupQuotaCoverageTx(tx, account, afterGroupIDs)
		if err != nil {
			return err
		}
		touched = unionGroupIDs(touched, quotaTouched)
		return nil
	}, operation...)
	return touched, err
}

// MoveMembers replaces the source association for every account in the group.
func (s *GroupService) MoveMembers(user *model.User, source, destination int) (int, []int, error) {
	defer database.LockQuotaMutation()()
	if user == nil || user.IsRepresentativeAccount() || user.IsReseller || !user.Can(model.PermBulkOperation) {
		return 0, nil, ErrBulkNoMembership
	}
	if source <= 0 || destination <= 0 || source == destination {
		return 0, nil, errors.New("select two different groups")
	}
	var members []int
	var touched []int
	err := database.AccountAuditTransaction(database.GetDB(), func(tx *gorm.DB) error {
		if _, err := s.resolve(tx, user, []int{source, destination}); err != nil {
			return err
		}
		if err := tx.Model(&model.AccountGroup{}).Where("group_id = ?", source).
			Order("account_id").Pluck("account_id", &members).Error; err != nil {
			return err
		}
		for _, id := range members {
			var account model.Account
			if err := tx.First(&account, id).Error; err != nil { return err }
			beforeGroupIDs, err := accountGroupIDsTx(tx, id)
			if err != nil { return err }
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
				Create(&model.AccountGroup{AccountID: id, GroupID: destination}).Error; err != nil {
				return err
			}
			if err := tx.Delete(&model.AccountGroup{}, "account_id = ? AND group_id = ?", id, source).Error; err != nil {
				return err
			}
			changed, err := projectGroups(tx, id)
			if err != nil {
				return err
			}
			afterGroupIDs, err := accountGroupIDsTx(tx, id)
			if err != nil { return err }
			if err := refundRemovedGroupQuotaMembershipsTx(tx, &account, removedGroupIDs(beforeGroupIDs, afterGroupIDs), "bulk_group_move"); err != nil { return err }
			quotaTouched, err := enforceAccountGroupQuotaCoverageTx(tx, &account, afterGroupIDs)
			if err != nil {
				return err
			}
			touched = append(touched, changed...)
			touched = append(touched, quotaTouched...)
		}
		return nil
	}, database.AccountAudit{ActorID: user.Id})
	if err != nil {
		return 0, nil, err
	}
	slices.Sort(touched)
	return len(members), slices.Compact(touched), nil
}

// PreflightCreate checks the entire batch against every selected inbound before
// the anchor write or representative billing. In-memory slots account for all
// users in the request, including single-account IKEv2 and sparse IP pools.
func (s *GroupService) PreflightCreate(inboundIDs []int, emails []string) error {
	for _, id := range inboundIDs {
		var inbound model.Inbound
		if err := database.GetDB().First(&inbound, id).Error; err != nil {
			return err
		}
		var settings map[string]json.RawMessage
		if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
			return err
		}
		clients, err := (&InboundService{}).GetClients(&inbound)
		if err != nil {
			return err
		}
		for i, email := range emails {
			if err := admitAccountWithClients(&inbound, email, clients); err != nil {
				return err
			}
			if i == len(emails)-1 {
				break
			}
			found := false
			for _, c := range clients {
				if sameEmail(c.Email, email) {
					found = true
				}
			}
			if found {
				continue
			}
			slot := slotsForNewAccounts(clients, 1)[0]
			clients = append(clients, model.Client{Email: email, Slot: &slot})
		}
	}
	return nil
}
