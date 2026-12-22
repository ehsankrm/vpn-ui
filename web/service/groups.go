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
type GroupView struct {
	model.ClientGroup
	InboundIDs []int `json:"inboundIds"`
	Members    int64 `json:"members"`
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
	if err := s.normalizeGroupInboundOwnership(); err != nil {
		return err
	}
	// Enforce the one-group-per-inbound invariant before migrating admin grants.
	// This prevents a partial permission migration if legacy group links are ambiguous.
	if err := ensureSingleGroupPerInbound(database.GetDB()); err != nil {
		return err
	}
	if err := database.MigrateQuotaInboundScopesToGroups(database.GetDB()); err != nil {
		return err
	}
	return s.migrateAdminGroups()
}


// ensureSingleGroupPerInbound installs the database-level invariant after the
// legacy/imported group migrations. Existing ambiguous mappings are never
// silently reassigned: startup fails with the offending Inbound so an owner can
// resolve the conflict deliberately before quota enforcement is enabled.
func ensureSingleGroupPerInbound(tx *gorm.DB) error {
	if tx == nil || !tx.Migrator().HasTable(&model.GroupInbound{}) {
		return nil
	}
	var duplicate struct {
		InboundID int
		GroupCount int
	}
	err := tx.Table("group_inbounds").
		Select("inbound_id, COUNT(DISTINCT group_id) AS group_count").
		Group("inbound_id").
		Having("COUNT(DISTINCT group_id) > 1").
		Order("inbound_id ASC").
		Take(&duplicate).Error
	if err == nil {
		return fmt.Errorf("inbound %d is linked to %d groups; resolve the duplicate group assignment before starting the panel", duplicate.InboundID, duplicate.GroupCount)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("validate one-group-per-inbound constraint: %w", err)
	}
	if err := tx.Exec("CREATE UNIQUE INDEX IF NOT EXISTS ux_group_inbounds_inbound_id ON group_inbounds(inbound_id)").Error; err != nil {
		return fmt.Errorf("enforce one-group-per-inbound constraint: %w", err)
	}
	return nil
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
			name := strings.TrimSpace(ib.Remark)
			if name == "" {
				name = ib.Tag
			}
			if name == "" {
				name = "Inbound"
			}
			group := model.ClientGroup{Name: fmt.Sprintf("%s (#%d)", name, ib.Id)}
			if err := tx.Create(&group).Error; err != nil {
				return err
			}
			if err := tx.Create(&model.GroupInbound{GroupID: group.ID, InboundID: ib.Id}).Error; err != nil {
				return err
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

// removedGroupIDs computes commercial membership removals, not technical inbound removals.
func removedGroupIDs(before, after []int) []int {
	remaining := make(map[int]bool, len(after))
	for _, id := range after { remaining[id] = true }
	removed := make([]int, 0)
	for _, id := range before {
		if !remaining[id] { removed = append(removed, id) }
	}
	sort.Ints(removed)
	return uniqueGroupIDs(removed)
}

func refundRemovedGroupQuotaMembershipsTx(tx *gorm.DB, account *model.Account, removed []int, reason string) error {
	if tx == nil || account == nil || account.Id <= 0 || len(removed) == 0 { return nil }
	for _, groupID := range uniqueGroupIDs(removed) {
		operationKey := fmt.Sprintf("membership-remove:%d:%d:%d", account.Id, groupID, time.Now().UnixNano())
		if _, err := database.RefundQuotaClientByEmailTx(tx, groupID, account.Email, reason, operationKey); err != nil {
			return err
		}
	}
	return nil
}

func enforceAccountInboundQuotaCoverageTx(tx *gorm.DB, account *model.Account, inboundIDs []int) ([]int, error) {
	if tx == nil || account == nil || len(inboundIDs) == 0 {
		return nil, nil
	}

	// Quota entitlement is resolved from the account's commercial group
	// memberships, never by treating an Inbound ID as a Group ID.
	groupIDs := []int{}
	if err := tx.Model(&model.AccountGroup{}).Where("account_id = ?", account.Id).
		Order("group_id ASC").Pluck("group_id", &groupIDs).Error; err != nil {
		return nil, err
	}
	groupIDs = uniqueGroupIDs(groupIDs)
	if len(groupIDs) == 0 {
		var remaining int64
		if tx.Migrator().HasTable(&model.AccountInbound{}) {
			if err := tx.Model(&model.AccountInbound{}).Where("account_id = ?", account.Id).Count(&remaining).Error; err != nil {
				return nil, err
			}
		}
		if remaining == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("account %d has inbound memberships but no group memberships", account.Id)
	}
	// Empty groups may retain account membership for administrative continuity,
	// but they have no technical service and therefore no quota coverage to enforce.
	servedGroups := []int{}
	if err := tx.Model(&model.GroupInbound{}).
		Joins("JOIN client_groups cg ON cg.id = group_inbounds.group_id AND cg.disabled = ?", false).
		Where("group_inbounds.group_id IN ?", groupIDs).
		Distinct().Order("group_id ASC").Pluck("group_inbounds.group_id", &servedGroups).Error; err != nil {
		return nil, err
	}
	groupIDs = servedGroups
	if len(groupIDs) == 0 {
		return nil, nil
	}

	ownerID, err := database.QuotaOwnerUserIDTx(tx, account)
	if err != nil {
		return nil, err
	}
	// An account with no proven administrative or representative owner is a
	// legacy/unowned account. Never bill the actor merely because they can see it.
	if ownerID <= 0 {
		return nil, nil
	}

	// No quota records means this owner is still on the legacy path. Once an
	// owner has quota records, every inbound currently serving this account must
	// be covered, including the anchor inbound used when a new account is created.
	var quotaCount int64
	if err := tx.Model(&model.Quota{}).Where("owner_user_id = ?", ownerID).Count(&quotaCount).Error; err != nil {
		return nil, err
	}
	if quotaCount == 0 {
		return nil, nil
	}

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
		// Each quota can lower the account-level speed cap. Carry the updated
		// value forward so a later, looser quota cannot overwrite a stricter cap.
		var refreshed model.Account
		if err := tx.First(&refreshed, account.Id).Error; err != nil {
			return nil, err
		}
		account.SpeedLimitDown = refreshed.SpeedLimitDown
		account.SpeedLimitUp = refreshed.SpeedLimitUp
		client.SpeedLimitDown = refreshed.SpeedLimitDown
		client.SpeedLimitUp = refreshed.SpeedLimitUp
	}
	// Quota enforcement may clamp account-level speed overrides. Re-project so
	// every inbound receives the same authoritative account values before reload.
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
	rows, err := s.List(user, true)
	if err != nil {
		return nil, nil, err
	}
	editableGroups := make(map[int]bool, len(rows))
	for _, g := range rows { editableGroups[g.ID] = true }
	if id > 0 && !editableGroups[id] {
		return nil, nil, errors.New("not found")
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
		wantedInboundIDs := uniqueGroupIDs(inboundIDs)
		var previous []int
		if err := tx.Model(&model.GroupInbound{}).Where("group_id = ?", group.ID).Pluck("inbound_id", &previous).Error; err != nil {
			return err
		}
		same := len(previous) == len(wantedInboundIDs)
		previousSet := make(map[int]bool, len(previous))
		for _, inboundID := range previous { previousSet[inboundID] = true }
		for _, inboundID := range wantedInboundIDs { if !previousSet[inboundID] { same = false } }
		if same && oldDisabled == group.Disabled {
			return nil // Renaming does not rewrite customer settings.
		}

		// Moving an Inbound between groups is the normal way to build a multi-Inbound
		// group after the safe singleton-group bootstrap. The source group must also
		// be editable by this caller; no implicit cross-owner reassignment is allowed.
		var existingLinks []model.GroupInbound
		if len(wantedInboundIDs) > 0 {
			if err := tx.Where("inbound_id IN ?", wantedInboundIDs).Order("inbound_id ASC").Find(&existingLinks).Error; err != nil { return err }
		}
		affectedGroupIDs := []int{group.ID}
		for _, link := range existingLinks {
			if link.GroupID == group.ID { continue }
			if !editableGroups[link.GroupID] { return errors.New("not found") }
			if !user.Can(model.PermEditGroup) { return errors.New("not allowed") }
			affectedGroupIDs = append(affectedGroupIDs, link.GroupID)
		}
		affectedGroupIDs = uniqueGroupIDs(affectedGroupIDs)
		if len(wantedInboundIDs) > 0 {
			if err := tx.Where("inbound_id IN ? AND group_id <> ?", wantedInboundIDs, group.ID).Delete(&model.GroupInbound{}).Error; err != nil { return err }
		}
		if err := tx.Where("group_id = ?", group.ID).Delete(&model.GroupInbound{}).Error; err != nil { return err }
		for _, inboundID := range wantedInboundIDs {
			if err := tx.Create(&model.GroupInbound{GroupID: group.ID, InboundID: inboundID}).Error; err != nil { return err }
		}
		if len(inboundIDs) > 0 {
			if err := tx.Where("pending_group = ? AND inbound_id IN ?", true, inboundIDs).Delete(&model.InboundAccess{}).Error; err != nil {
				return err
			}
		}
		ids := []int{}
		if err := tx.Model(&model.AccountGroup{}).Where("group_id IN ?", affectedGroupIDs).Distinct().Order("account_id").Pluck("account_id", &ids).Error; err != nil {
			return err
		}
		touched = unionGroupIDs(touched, uniqueGroupIDs(append(previous, wantedInboundIDs...)))
		// Project sequentially in the transaction, so capacity checks see earlier
		// members and a full pool rolls back the definition and every affected user.
		for _, aid := range ids {
			var account model.Account
			if err := tx.First(&account, aid).Error; err != nil {
				return err
			}

			changed, err := projectGroups(tx, aid)
			if err != nil { return err }
			quotaTouched, err := enforceAccountInboundQuotaCoverageTx(tx, &account, changed)
			if err != nil {
				return err
			}
			touched = unionGroupIDs(touched, changed)
			touched = unionGroupIDs(touched, quotaTouched)
		}
		return nil
	}, database.GroupDefinitionAudit(user.Id))
	return &GroupView{ClientGroup: group, InboundIDs: uniqueGroupIDs(inboundIDs)}, touched, err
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
		// Quota scopes and accounting journals retain Group IDs as durable
		// financial provenance. Never delete a group while any such record refers
		// to it; owners can disable it instead, preserving historical attribution.
		for _, tableModel := range []any{
			&model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaAllocation{},
			&model.CollectorJournal{}, &model.QuotaPendingUsage{},
		} {
			if !tx.Migrator().HasTable(tableModel) {
				continue
			}
			if err := tx.Model(tableModel).Where("group_id = ?", id).Count(&count).Error; err != nil {
				return err
			}
			if count > 0 {
				return errors.New("group is referenced by quota or accounting records; disable it instead of deleting it")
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

// Reproject refreshes the technical AccountInbound/settings.clients projection
// for an existing group-managed account without changing AccountGroup membership.
// It is used by ordinary client edits that did not submit a new group selection.
func (s *GroupService) Reproject(user *model.User, email string, anchor int, operation ...database.AccountAudit) ([]int, error) {
	defer database.LockQuotaMutation()()
	if user == nil || strings.TrimSpace(email) == "" {
		return nil, errors.New("invalid group-managed account")
	}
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
				for _, inbound := range visible {
					if inbound.InboundId == id {
						hasAccess = true
						break
					}
				}
			}
			if !hasAccess && anchor > 0 {
				for _, inbound := range visible {
					if inbound.InboundId != anchor {
						continue
					}
					var row model.Inbound
					if err := database.GetDB().First(&row, anchor).Error; err != nil {
						return nil, err
					}
					clients, err := (&InboundService{}).GetClients(&row)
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
	var touched []int
	err := database.AccountAuditTransaction(database.GetDB(), func(tx *gorm.DB) error {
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
		touched, err = projectGroups(tx, account.Id)
		if err != nil {
			return err
		}
		quotaTouched, err := enforceAccountInboundQuotaCoverageTx(tx, account, touched)
		if err != nil {
			return err
		}
		touched = unionGroupIDs(touched, quotaTouched)
		return nil
	}, operation...)
	return touched, err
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
		quotaTouched, err := enforceAccountInboundQuotaCoverageTx(tx, account, touched)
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
			quotaTouched, err := enforceAccountInboundQuotaCoverageTx(tx, &account, changed)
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
