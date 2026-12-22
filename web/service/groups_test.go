package service

import (
	"encoding/json"
	"fmt"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"reflect"
	"testing"
)

func groupRoot(t *testing.T) *model.User {
	t.Helper()
	var u model.User
	if err := database.GetDB().Where("is_super_admin = ?", true).First(&u).Error; err != nil {
		t.Fatal(err)
	}
	return &u
}
func mustGroups(t *testing.T) []GroupView {
	t.Helper()
	rows, err := (&GroupService{}).List(groupRoot(t), true)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}
func groupIDsFor(t *testing.T, accountID int) []int {
	t.Helper()
	ids := []int{}
	if err := database.GetDB().Model(&model.AccountGroup{}).Where("account_id = ?", accountID).Order("group_id").Pluck("group_id", &ids).Error; err != nil {
		t.Fatal(err)
	}
	return ids
}
func TestGroupsMigrationPreservesEveryExistingMembership(t *testing.T) {
	accounts := newAccountsDB(t)
	a := seedInboundWithClients(t, model.VLESS, 43101, []map[string]any{{"email": "a", "id": "11111111-1111-4111-8111-111111111111", "enable": true, "subId": "same-sub", "totalGB": 12345, "expiryTime": 2000000000000}, {"email": "b", "id": "22222222-2222-4222-8222-222222222222", "enable": true}})
	b := seedInboundWithClients(t, model.Trojan, 43102, []map[string]any{{"email": "a", "password": "unchanged-password", "enable": true, "subId": "same-sub", "totalGB": 12345, "expiryTime": 2000000000000}})
	seedInboundWithClients(t, model.VMESS, 43103, []map[string]any{})
	accounts.MigrationAccounts()
	if _, err := accounts.SetMembershipEnable("a", b.Id, false); err != nil {
		t.Fatal(err)
	}
	before := snapshotUntouchedTables(t)
	beforeAccounts := accountsInDB(t)
	beforeMemberships := membershipsInDB(t)
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	assertAdditiveOnly(t, before)
	if !reflect.DeepEqual(beforeAccounts, accountsInDB(t)) || !reflect.DeepEqual(beforeMemberships, membershipsInDB(t)) {
		t.Fatal("migration rewrote an account or membership")
	}
	groups := mustGroups(t)
	if _, _, err := gs.Save(groupRoot(t), groups[0].ID, "Renamed compatibility group", groups[0].InboundIDs); err != nil {
		t.Fatal(err)
	}
	assertAdditiveOnly(t, before)
	if !reflect.DeepEqual(beforeMemberships, membershipsInDB(t)) {
		t.Fatal("renaming group rewrote existing membership")
	}
	if len(groups) != 3 {
		t.Fatal("expected one group per inbound", groups)
	}
	for _, m := range beforeMemberships {
		ids := groupIDsFor(t, m.AccountId)
		found := false
		for _, g := range groups {
			if reflect.DeepEqual(g.InboundIDs, []int{m.InboundId}) {
				for _, id := range ids {
					if id == g.ID {
						found = true
					}
				}
			}
		}
		if !found {
			t.Fatal("existing inbound was not mapped to its matching group", m)
		}
	}
	aa := noInboundAccount(t, accounts, "a")
	bb := noInboundAccount(t, accounts, "b")
	if len(groupIDsFor(t, aa.Id)) != 2 || len(groupIDsFor(t, bb.Id)) != 1 {
		t.Fatal("multi-inbound users did not receive exact groups")
	}
	later := seedInboundWithClients(t, model.Shadowsocks, 43104, []map[string]any{})
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	if len(mustGroups(t)) != 3 {
		t.Fatal("new inbound was automatically grouped on restart")
	}
	for _, g := range mustGroups(t) {
		if reflect.DeepEqual(g.InboundIDs, []int{later.Id}) {
			t.Fatal("new inbound must be manually grouped")
		}
	}
	if _, err := accounts.ApplyMembershipsFrom("b", 0, []int{a.Id, later.Id}, []int{a.Id}, true); err == nil {
		t.Fatal("direct inbound assignment bypassed group authority")
	}
}
func TestGroupInboundUniquenessIsEnforcedInDatabase(t *testing.T) {
	accounts := newAccountsDB(t)
	a := seedInboundWithClients(t, model.VLESS, 43211, []map[string]any{})
	b := seedInboundWithClients(t, model.Trojan, 43212, []map[string]any{})
	accounts.MigrationAccounts()
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	groups := mustGroups(t)
	if len(groups) != 2 {
		t.Fatalf("expected one group per inbound, got %+v", groups)
	}
	var target int
	for _, group := range groups {
		if reflect.DeepEqual(group.InboundIDs, []int{b.Id}) {
			target = group.ID
		}
	}
	if target <= 0 {
		t.Fatalf("group for second inbound not found: %+v", groups)
	}
	if err := database.GetDB().Create(&model.GroupInbound{GroupID: target, InboundID: a.Id}).Error; err == nil {
		t.Fatal("database accepted an inbound linked to a second group")
	}
}

func TestGroupsDynamicUnionAndEmptyGroupPreserveAccounts(t *testing.T) {
	accounts := newAccountsDB(t)
	a := seedInboundWithClients(t, model.VLESS, 43201, []map[string]any{{"email": "a", "id": "11111111-1111-4111-8111-111111111111", "enable": true, "subId": "same-sub"}, {"email": "b", "id": "22222222-2222-4222-8222-222222222222", "enable": true}})
	b := seedInboundWithClients(t, model.Trojan, 43202, []map[string]any{})
	accounts.MigrationAccounts()
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	root := groupRoot(t)
	groups := mustGroups(t)
	var g, other GroupView
	for _, candidate := range groups {
		if reflect.DeepEqual(candidate.InboundIDs, []int{a.Id}) {
			g = candidate
		}
		if reflect.DeepEqual(candidate.InboundIDs, []int{b.Id}) {
			other = candidate
		}
	}
	if g.ID == 0 || other.ID == 0 {
		t.Fatalf("expected one distinct group per inbound: %+v", groups)
	}
	if err := database.GetDB().Model(&model.Account{}).Where("1=1").Update("password", "preserved-password").Error; err != nil {
		t.Fatal(err)
	}
	before := accountsInDB(t)

	// A client may belong to multiple groups, but an Inbound itself may belong
	// to exactly one group. The migrated memberships already cover both groups.
	if _, err := gs.Apply(root, "a", 0, []int{g.ID, other.ID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gs.Save(root, other.ID, "Merged group", []int{a.Id, b.Id}); err != nil {
		t.Fatalf("moving an inbound into an existing group should succeed atomically: %v", err)
	}
	if _, _, err := gs.Save(root, g.ID, "Shared", []int{a.Id}); err != nil {
		t.Fatal(err)
	}
	ids, err := accounts.InboundIdsForEmail("a")
	if err != nil || !reflect.DeepEqual(ids, []int{a.Id, b.Id}) {
		t.Fatal("multi-group account did not retain both distinct inbound services", ids, err)
	}
	if _, _, err := gs.Save(root, g.ID, "Shared", nil); err != nil {
		t.Fatal(err)
	}
	ids, _ = accounts.InboundIdsForEmail("a")
	if !reflect.DeepEqual(ids, []int{b.Id}) {
		t.Fatal("membership from the other group was removed", ids)
	}
	ids, _ = accounts.InboundIdsForEmail("b")
	if len(ids) != 0 {
		t.Fatal("removed group service remained", ids)
	}
	for _, old := range before {
		stored := noInboundAccount(t, accounts, old.Email)
		if old.Email == "a" {
			old.InferredOwnerID = root.Id
		}
		if !reflect.DeepEqual(*stored, old) {
			t.Fatal("group edits changed customer credentials, quota, expiry or subscription")
		}
	}
	if err := gs.Delete(root, g.ID); err == nil {
		t.Fatal("deleted a group with users")
	}
	if _, _, err := gs.Save(root, g.ID, "Shared", []int{a.Id}); err != nil {
		t.Fatal(err)
	}
	ids, _ = accounts.InboundIdsForEmail("b")
	if !reflect.DeepEqual(ids, []int{a.Id}) {
		t.Fatal("empty group lost its existing users", ids)
	}
	if _, _, err := gs.Save(root, g.ID, "Shared", []int{a.Id}, true); err != nil {
		t.Fatal(err)
	}
	ids, _ = accounts.InboundIdsForEmail("b")
	if len(ids) != 0 {
		t.Fatal("disabled group kept serving members", ids)
	}
	ids, _ = accounts.InboundIdsForEmail("a")
	if !reflect.DeepEqual(ids, []int{b.Id}) {
		t.Fatal("disabled group removed access from the other group", ids)
	}
	for _, old := range before {
		stored := noInboundAccount(t, accounts, old.Email)
		if old.Email == "a" {
			old.InferredOwnerID = root.Id
		}
		if !reflect.DeepEqual(*stored, old) {
			t.Fatal("disabled group changed account data")
		}
	}
	if _, _, err := gs.Save(root, g.ID, "Shared", []int{a.Id}, false); err != nil {
		t.Fatal(err)
	}
	ids, _ = accounts.InboundIdsForEmail("b")
	if !reflect.DeepEqual(ids, []int{a.Id}) {
		t.Fatal("re-enabled group lost its members", ids)
	}
}


func TestGroupSaveReassignsInboundAndReprojectsBothGroups(t *testing.T) {
	accounts := newAccountsDB(t)
	inboundA := seedInboundWithClients(t, model.VLESS, 43231, []map[string]any{
		{"email":"move-a", "id":"11111111-1111-4111-8111-111111111131", "enable":true},
	})
	inboundB := seedInboundWithClients(t, model.Trojan, 43232, []map[string]any{
		{"email":"move-b", "password":"move-b-pass", "enable":true},
	})
	accounts.MigrationAccounts()
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil { t.Fatal(err) }
	root := groupRoot(t)
	groups := mustGroups(t)
	var groupA, groupB GroupView
	for _, group := range groups {
		if reflect.DeepEqual(group.InboundIDs, []int{inboundA.Id}) { groupA = group }
		if reflect.DeepEqual(group.InboundIDs, []int{inboundB.Id}) { groupB = group }
	}
	if groupA.ID == 0 || groupB.ID == 0 { t.Fatalf("expected singleton groups: %+v", groups) }
	if _, _, err := gs.Save(root, groupB.ID, "Combined", []int{inboundA.Id, inboundB.Id}); err != nil {
		t.Fatalf("reassign inbound to destination group: %v", err)
	}
	var links []model.GroupInbound
	if err := database.GetDB().Where("inbound_id = ?", inboundA.Id).Find(&links).Error; err != nil { t.Fatal(err) }
	if len(links) != 1 || links[0].GroupID != groupB.ID { t.Fatalf("inbound must have exactly one destination group: %+v", links) }
	idsA, err := accounts.InboundIdsForEmail("move-a")
	if err != nil { t.Fatal(err) }
	if len(idsA) != 0 { t.Fatalf("source-group member must not silently gain destination services: %v", idsA) }
	idsB, err := accounts.InboundIdsForEmail("move-b")
	if err != nil { t.Fatal(err) }
	if !reflect.DeepEqual(idsB, []int{inboundA.Id, inboundB.Id}) { t.Fatalf("destination-group member should receive both inbounds: %v", idsB) }
}

func TestGroupsMutationRollsBackAllUsersOnAdmissionFailure(t *testing.T) {
	accounts := newAccountsDB(t)
	a := seedInboundWithClients(t, model.VLESS, 43301, []map[string]any{{"email": "a", "id": "11111111-1111-4111-8111-111111111111", "enable": true}, {"email": "b", "id": "22222222-2222-4222-8222-222222222222", "enable": true}})
	accounts.MigrationAccounts()
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	b := seedInboundWithClients(t, model.Trojan, 43302, []map[string]any{})
	for _, candidate := range mustGroups(t) {
		if reflect.DeepEqual(candidate.InboundIDs, []int{b.Id}) {
			if _, _, err := gs.Save(groupRoot(t), candidate.ID, candidate.Name, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	before := snapshotUntouchedTables(t)
	links := membershipsInDB(t)
	// Failure after at least one account has been projected exercises rollback of
	// both JSON settings and the membership rows, not merely preflight rejection.
	if err := database.GetDB().Exec(fmt.Sprintf(`CREATE TRIGGER reject_second_group_member BEFORE INSERT ON account_inbounds WHEN NEW.inbound_id=%d AND NEW.account_id=(SELECT id FROM accounts WHERE email='b') BEGIN SELECT RAISE(ABORT,'injected capacity failure'); END`, b.Id)).Error; err != nil {
		t.Fatal(err)
	}
	g := mustGroups(t)[0]
	if _, _, err := gs.Save(groupRoot(t), g.ID, "must rollback", []int{a.Id, b.Id}); err == nil {
		t.Fatal("expected failure")
	}
	assertAdditiveOnly(t, before)
	if !reflect.DeepEqual(links, membershipsInDB(t)) {
		t.Fatal("membership change was not rolled back")
	}
	if got := mustGroups(t)[0]; got.Name != g.Name || !reflect.DeepEqual(got.InboundIDs, g.InboundIDs) {
		t.Fatal("group definition was not rolled back", got)
	}
}
func TestGroupsMigrationRollsBackAndTranslatesImportedRoleAccess(t *testing.T) {
	accounts := newAccountsDB(t)
	a := seedInboundWithClients(t, model.VLESS, 43401, []map[string]any{{"email": "a", "id": "11111111-1111-4111-8111-111111111111", "enable": true}})
	accounts.MigrationAccounts()
	role := model.RepresentativeRole{Name: "Imported", Access: `{"allowed_group_ids":[17],"require_template":false,"allowed_template_ids":[4]}`}
	db := database.GetDB()
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	rows := []model.PasarGuardResource{{Kind: "inbounds", SourceID: 8, Data: fmt.Sprintf(`{"id":"8","tag":%q}`, a.Tag)}, {Kind: "inbounds_groups_association", SourceID: 9, Data: `{"group_id":"17","inbound_id":"8"}`}}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TRIGGER reject_group_migration BEFORE INSERT ON account_groups BEGIN SELECT RAISE(ABORT,'injected failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	gs := &GroupService{}
	if err := gs.Migrate(); err == nil {
		t.Fatal("expected failure")
	}
	if GroupsMigrated(db) || len(mustGroups(t)) != 0 {
		t.Fatal("partial migration committed")
	}
	db.Exec(`DROP TRIGGER reject_group_migration`)
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	var migrated model.RepresentativeRole
	if err := db.First(&migrated, role.ID).Error; err != nil {
		t.Fatal(err)
	}
	var access struct {
		Groups    []int `json:"allowed_group_ids"`
		Templates []int `json:"allowed_template_ids"`
	}
	if err := json.Unmarshal([]byte(migrated.Access), &access); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(access.Groups, []int{mustGroups(t)[0].ID}) || !reflect.DeepEqual(access.Templates, []int{4}) {
		t.Fatal("incorrect native role mapping", migrated.Access)
	}
	if err := enforceRoleInboundAccess(&migrated, []int{a.Id}); err != nil {
		t.Fatal(err)
	}
}
func TestGroupsFreshInstallationAndActualSingleAccountAdmission(t *testing.T) {
	accounts := newAccountsDB(t)
	accounts.MigrationAccounts()
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil {
		t.Fatal("fresh panel cannot start", err)
	}
	if len(mustGroups(t)) != 0 {
		t.Fatal("fresh panel has compatibility groups")
	}
	a := seedInboundWithClients(t, model.VLESS, 43501, []map[string]any{{"email": "a", "id": "11111111-1111-4111-8111-111111111111", "enable": true}, {"email": "b", "id": "22222222-2222-4222-8222-222222222222", "enable": true}})
	if err := accounts.SyncInboundAccounts(database.GetDB(), a.Id); err != nil {
		t.Fatal(err)
	}
	g, _, err := gs.Save(groupRoot(t), 0, "Customers", []int{a.Id})
	if err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"a", "b"} {
		if _, err := gs.Apply(groupRoot(t), email, 0, []int{g.ID}); err != nil {
			t.Fatal(err)
		}
	}
	ike := seedInboundWithClients(t, model.IKEV2, 43502, []map[string]any{})
	if err := database.GetDB().Model(ike).Update("settings", `{"authMode":"psk","psk":"secret","clients":[]}`).Error; err != nil {
		t.Fatal(err)
	}
	before := snapshotUntouchedTables(t)
	members := membershipsInDB(t)
	if err := gs.PreflightCreate([]int{ike.Id}, []string{"new-one", "new-two"}); err == nil {
		t.Fatal("batch preflight accepted two IKEv2 PSK users")
	}
	assertAdditiveOnly(t, before)
	if _, _, err := gs.Save(groupRoot(t), g.ID, "Must fail", []int{a.Id, ike.Id}); err == nil {
		t.Fatal("single-account IKEv2 accepted two group members")
	}
	assertAdditiveOnly(t, before)
	if !reflect.DeepEqual(members, membershipsInDB(t)) {
		t.Fatal("actual admission failure left partial memberships")
	}
}
func TestGroupsRepresentativeSelectionRequiresRoleAndInboundGrants(t *testing.T) {
	accounts := newAccountsDB(t)
	a := seedInboundWithClients(t, model.VLESS, 43601, []map[string]any{})
	b := seedInboundWithClients(t, model.Trojan, 43602, []map[string]any{})
	accounts.MigrationAccounts()
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	groups := mustGroups(t)
	role := model.RepresentativeRole{Name: "Scoped", Access: fmt.Sprintf(`{"allowed_group_ids":[%d]}`, groups[0].ID)}
	db := database.GetDB()
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	rep := model.User{Username: "scoped-rep", Enable: true, IsReseller: true, RepresentativeRoleID: role.ID}
	if err := db.Create(&rep).Error; err != nil {
		t.Fatal(err)
	}
	grants := []model.InboundAccess{{UserId: rep.Id, InboundId: a.Id}, {UserId: rep.Id, InboundId: b.Id}}
	if err := db.Create(&grants).Error; err != nil {
		t.Fatal(err)
	}
	choices, err := gs.List(&rep, false)
	if err != nil || len(choices) != 1 || choices[0].ID != groups[0].ID {
		t.Fatal("role scope ignored", choices, err)
	}
	if _, err := gs.Resolve(&rep, []int{groups[1].ID}); err == nil {
		t.Fatal("inbound grant bypassed group restriction")
	}
	if err := db.Model(&role).Update("access", `{"allowed_group_ids":null}`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("user_id = ? AND inbound_id = ?", rep.Id, b.Id).Delete(&model.InboundAccess{}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := gs.Resolve(&rep, []int{groups[1].ID}); err == nil {
		t.Fatal("unrestricted group policy bypassed inbound grant")
	}
	if _, err := gs.Resolve(&rep, []int{groups[0].ID}); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&role).Update("access", `{"allowed_group_ids":[]}`).Error; err != nil {
		t.Fatal(err)
	}
	if choices, err := gs.List(&rep, false); err != nil || len(choices) != 0 {
		t.Fatal("empty role allowlist should deny every group", choices, err)
	}
	owner := *groupRoot(t)
	owner.RepresentativeRoleID = role.ID
	if choices, err := gs.List(&owner, false); err != nil || len(choices) != 2 {
		t.Fatal("imported role ID restricted the panel owner", choices, err)
	}

}

func TestMoveGroupMembersPreservesOtherGroupsAndRollsBack(t *testing.T) {
	accounts := newAccountsDB(t)
	source := seedInboundWithClients(t, model.VLESS, 43701, []map[string]any{
		{"email": "a", "id": "11111111-1111-4111-8111-111111111111", "enable": true},
		{"email": "b", "id": "22222222-2222-4222-8222-222222222222", "enable": true},
	})
	destination := seedInboundWithClients(t, model.Trojan, 43702, []map[string]any{})
	other := seedInboundWithClients(t, model.VMESS, 43703, []map[string]any{})
	accounts.MigrationAccounts()
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	root := groupRoot(t)
	groups := mustGroups(t)
	sourceGroup, destinationGroup, otherGroup := groups[0].ID, groups[1].ID, groups[2].ID
	if _, err := gs.Apply(root, "a", 0, []int{sourceGroup, destinationGroup, otherGroup}); err != nil {
		t.Fatal(err)
	}
	a, err := accounts.GetAccountByEmail("a")
	if err != nil || a == nil {
		t.Fatalf("expected account a, got %+v, %v", a, err)
	}

	db := database.GetDB()
	operator := model.User{Username: "group-mover", Enable: true, Permissions: model.PermBulkOperation}
	if err := db.Create(&operator).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.InboundAccess{UserId: operator.Id, InboundId: source.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := gs.MoveMembers(&operator, sourceGroup, destinationGroup); err == nil {
		t.Fatal("accepted a destination outside the operator's scope")
	}
	if _, _, err := gs.MoveMembers(root, sourceGroup, sourceGroup); err == nil {
		t.Fatal("accepted the same group twice")
	}

	trigger := fmt.Sprintf(`CREATE TRIGGER reject_group_move BEFORE INSERT ON account_inbounds
		WHEN NEW.inbound_id=%d AND NEW.account_id=(SELECT id FROM accounts WHERE email='b')
		BEGIN SELECT RAISE(ABORT,'admission failed'); END`, destination.Id)
	if err := db.Exec(trigger).Error; err != nil {
		t.Fatal(err)
	}
	before := membershipsInDB(t)
	if moved, touched, err := gs.MoveMembers(root, sourceGroup, destinationGroup); err == nil || moved != 0 || len(touched) != 0 {
		t.Fatalf("expected full rollback, got %d, %v, %v", moved, touched, err)
	}
	if !reflect.DeepEqual(before, membershipsInDB(t)) ||
		!reflect.DeepEqual(groupIDsFor(t, a.Id), []int{sourceGroup, destinationGroup, otherGroup}) {
		t.Fatal("failed transfer changed account links")
	}
	if err := db.Exec("DROP TRIGGER reject_group_move").Error; err != nil {
		t.Fatal(err)
	}

	moved, touched, err := gs.MoveMembers(root, sourceGroup, destinationGroup)
	if err != nil || moved != 2 || !reflect.DeepEqual(touched, []int{source.Id, destination.Id}) {
		t.Fatalf("move result = %d, %v, %v", moved, touched, err)
	}
	if ids := groupIDsFor(t, a.Id); !reflect.DeepEqual(ids, []int{destinationGroup, otherGroup}) {
		t.Fatalf("transfer changed other groups or duplicated the destination: %v", ids)
	}
	for email, want := range map[string][]int{"a": {destination.Id, other.Id}, "b": {destination.Id}} {
		if ids, err := accounts.InboundIdsForEmail(email); err != nil || !reflect.DeepEqual(ids, want) {
			t.Fatalf("inbounds for %s = %v, %v", email, ids, err)
		}
	}
	if moved, _, err := gs.MoveMembers(root, sourceGroup, destinationGroup); err != nil || moved != 0 {
		t.Fatalf("duplicate transfer moved %d accounts: %v", moved, err)
	}
}


func setupQuotaScopedGroupApply(t *testing.T, scopeSecondGroup bool) (*GroupService, *model.User, *model.Account, int, int, int64) {
	t.Helper()
	accounts := newAccountsDB(t)
	a := seedInboundWithClients(t, model.VLESS, 43901, []map[string]any{{"email": "quota-multi", "id": "11111111-1111-4111-8111-111111111111", "enable": true, "totalGB": 12345, "expiryTime": 2000000000000}})
	b := seedInboundWithClients(t, model.VMESS, 43902, []map[string]any{})
	accounts.MigrationAccounts()
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	root := groupRoot(t)
	account := noInboundAccount(t, accounts, "quota-multi")
	if err := database.GetDB().Model(&model.Account{}).Where("id = ?", account.Id).Update("owner_admin_id", root.Id).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{OwnerUserID: root.Id, Name: "multi-group", GroupID: a.Id, State: model.QuotaStateActive, MaxClients: 10, CreatedAt: 1, UpdatedAt: 1}
	if err := database.GetDB().Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	scopedInboundIDs := []int{a.Id}
	if scopeSecondGroup {
		scopedInboundIDs = append(scopedInboundIDs, b.Id)
	}
	for _, inboundID := range scopedInboundIDs {
		if err := database.GetDB().Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: inboundID, CreatedAt: 1}).Error; err != nil {
			t.Fatal(err)
		}
	}
	const grant int64 = 50000
	lot := model.QuotaCreditLot{LotKey: "multi-group-lot", QuotaID: quota.Id, OwnerUserID: root.Id, GrantedByUserID: root.Id, GrantedBytes: grant, AvailableBytes: grant, State: model.QuotaLotAvailable, CreatedAt: 1}
	if err := database.GetDB().Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	groups := mustGroups(t)
	groupFor := func(inboundID int) int {
		for _, group := range groups {
			for _, id := range group.InboundIDs {
				if id == inboundID {
					return group.ID
				}
			}
		}
		t.Fatalf("no group found for inbound %d", inboundID)
		return 0
	}
	return gs, root, account, groupFor(a.Id), groupFor(b.Id), grant
}

func TestGroupApplySharesOneQuotaAllocationAcrossAllScopedGroups(t *testing.T) {
	gs, root, account, groupA, groupB, grant := setupQuotaScopedGroupApply(t, true)
	if _, err := gs.Apply(root, account.Email, 0, []int{groupA, groupB}); err != nil {
		t.Fatal("multi-group assignment within one quota scope failed:", err)
	}
	db := database.GetDB()
	var allocations []model.QuotaAllocation
	if err := db.Find(&allocations).Error; err != nil {
		t.Fatal(err)
	}
	if len(allocations) != 1 || allocations[0].AccountID != account.Id || allocations[0].AssignedBytes != account.TotalGB {
		t.Fatal("multi-group client must have exactly one shared allocation", allocations)
	}
	var memberships int64
	if err := db.Model(&model.AccountInbound{}).Where("account_id = ?", account.Id).Count(&memberships).Error; err != nil || memberships != 2 {
		t.Fatal("client was not projected onto both groups", memberships, err)
	}
	var lot model.QuotaCreditLot
	if err := db.Where("lot_key = ?", "multi-group-lot").First(&lot).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != grant-account.TotalGB {
		t.Fatal("shared group memberships double-charged or failed to reserve the allocation", lot.AvailableBytes)
	}
}

func TestGroupApplyRejectsMembershipOutsideEveryActiveQuotaScope(t *testing.T) {
	gs, root, account, groupA, groupB, grant := setupQuotaScopedGroupApply(t, false)
	if _, err := gs.Apply(root, account.Email, 0, []int{groupA, groupB}); err == nil {
		t.Fatal("group outside the owner's active quota scope was accepted")
	}
	if got := groupIDsFor(t, account.Id); len(got) != 1 || got[0] != groupA {
		t.Fatal("failed quota validation did not roll back group membership", got)
	}
	db := database.GetDB()
	var allocations int64
	if err := db.Model(&model.QuotaAllocation{}).Count(&allocations).Error; err != nil || allocations != 0 {
		t.Fatal("failed multi-group assignment left a quota allocation", allocations, err)
	}
	var lot model.QuotaCreditLot
	if err := db.Where("lot_key = ?", "multi-group-lot").First(&lot).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != grant {
		t.Fatal("failed multi-group assignment consumed quota credit", lot.AvailableBytes)
	}
}


func TestRepresentativeCanAssignClientAcrossMultipleQuotaScopedGroups(t *testing.T) {
	accounts := newAccountsDB(t)
	a := seedInboundWithClients(t, model.VLESS, 43911, []map[string]any{{"email": "rep-multi", "id": "11111111-1111-4111-8111-111111111111", "enable": true, "totalGB": 12345, "expiryTime": 2000000000000}})
	b := seedInboundWithClients(t, model.VMESS, 43912, []map[string]any{})
	accounts.MigrationAccounts()
	gs := &GroupService{}
	if err := gs.Migrate(); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	var rep model.User
	rep = model.User{Username: "multi-group-rep", Password: "test", Enable: true, IsReseller: true, GroupAccess: true}
	if err := db.Create(&rep).Error; err != nil {
		t.Fatal(err)
	}
	account := noInboundAccount(t, accounts, "rep-multi")
	if err := db.Create(&model.ResellerClient{Email: account.Email, InboundId: a.Id, UserId: rep.Id}).Error; err != nil {
		t.Fatal(err)
	}
	groups := mustGroups(t)
	groupFor := func(inboundID int) int {
		for _, group := range groups {
			for _, id := range group.InboundIDs {
				if id == inboundID {
					return group.ID
				}
			}
		}
		t.Fatalf("no group found for inbound %d", inboundID)
		return 0
	}
	groupA, groupB := groupFor(a.Id), groupFor(b.Id)
	for _, groupID := range []int{groupA, groupB} {
		if err := db.Create(&model.RepresentativeGroupAccess{UserID: rep.Id, GroupID: groupID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	quota := model.Quota{OwnerUserID: rep.Id, Name: "rep-multi-group", GroupID: a.Id, State: model.QuotaStateActive, MaxClients: 10, CreatedAt: 1, UpdatedAt: 1}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	for _, inboundID := range []int{a.Id, b.Id} {
		if err := db.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: inboundID, CreatedAt: 1}).Error; err != nil {
			t.Fatal(err)
		}
	}
	const grant int64 = 50000
	if err := db.Create(&model.QuotaCreditLot{LotKey: "rep-multi-group-lot", QuotaID: quota.Id, OwnerUserID: rep.Id, GrantedByUserID: rep.Id, GrantedBytes: grant, AvailableBytes: grant, State: model.QuotaLotAvailable, CreatedAt: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := gs.Apply(&rep, account.Email, 0, []int{groupA, groupB}); err != nil {
		t.Fatal("representative multi-group assignment failed:", err)
	}
	var allocations []model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).Find(&allocations).Error; err != nil {
		t.Fatal(err)
	}
	if len(allocations) != 1 || allocations[0].AssignedBytes != account.TotalGB {
		t.Fatal("representative did not receive one shared quota allocation", allocations)
	}
	var lot model.QuotaCreditLot
	if err := db.Where("lot_key = ?", "rep-multi-group-lot").First(&lot).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != grant-account.TotalGB {
		t.Fatal("representative's group memberships double-charged the quota", lot.AvailableBytes)
	}
}


func TestGroupDefinitionAddingInboundEnforcesQuotaForExistingMembers(t *testing.T) {
	gs, root, account, groupA, _, _ := setupQuotaScopedGroupApply(t, true)
	groups := mustGroups(t)
	var inboundA, inboundB int
	for _, group := range groups {
		if group.ID == groupA {
			inboundA = group.InboundIDs[0]
		}
	}
	for _, group := range groups {
		for _, id := range group.InboundIDs {
			if id != inboundA { inboundB = id }
		}
	}
	if inboundA <= 0 || inboundB <= 0 { t.Fatal("test groups do not map to two inbounds") }
	if _, _, err := gs.Save(root, groupA, "expanded-group", []int{inboundA, inboundB}); err != nil {
		t.Fatalf("adding an inbound to a group with existing clients should enforce quota: %v", err)
	}
	var allocations []model.QuotaAllocation
	if err := database.GetDB().Where("account_id = ?", account.Id).Find(&allocations).Error; err != nil { t.Fatal(err) }
	if len(allocations) != 1 { t.Fatalf("group definition change must create exactly one shared allocation, got %+v", allocations) }
}

func TestBulkMoveMembersEnforcesDestinationGroupQuota(t *testing.T) {
	gs, root, account, groupA, groupB, _ := setupQuotaScopedGroupApply(t, true)
	if moved, _, err := gs.MoveMembers(root, groupA, groupB); err != nil || moved != 1 {
		t.Fatalf("moving account into a quota-scoped destination group failed: moved=%d err=%v", moved, err)
	}
	var allocations []model.QuotaAllocation
	if err := database.GetDB().Where("account_id = ?", account.Id).Find(&allocations).Error; err != nil { t.Fatal(err) }
	if len(allocations) != 1 || allocations[0].AssignedBytes != account.TotalGB {
		t.Fatalf("bulk group move bypassed or duplicated quota allocation: %+v", allocations)
	}
}


func TestGroupApplyDoesNotChargeActorQuotaForUnownedLegacyAccount(t *testing.T) {
	gs, root, account, groupA, groupB, grant := setupQuotaScopedGroupApply(t, true)
	if err := database.GetDB().Model(&model.Account{}).Where("id = ?", account.Id).Update("owner_admin_id", 0).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := gs.Apply(root, account.Email, 0, []int{groupA, groupB}); err != nil {
		t.Fatalf("legacy unowned account should remain manageable without guessing its quota owner: %v", err)
	}
	var allocations int64
	if err := database.GetDB().Model(&model.QuotaAllocation{}).Count(&allocations).Error; err != nil { t.Fatal(err) }
	if allocations != 0 { t.Fatalf("unowned account was charged against the acting administrator's quota: %d allocations", allocations) }
	var lot model.QuotaCreditLot
	if err := database.GetDB().Where("lot_key = ?", "multi-group-lot").First(&lot).Error; err != nil { t.Fatal(err) }
	if lot.AvailableBytes != grant { t.Fatalf("unowned account consumed actor quota: available=%d want=%d", lot.AvailableBytes, grant) }
}


func TestDirectInboundMembershipWriteEnforcesSharedQuotaCoverage(t *testing.T) {
	gs, root, account, groupA, groupB, grant := setupQuotaScopedGroupApply(t, true)
	_ = gs
	_ = groupA
	_ = groupB
	db := database.GetDB()
	if err := db.Where("key = ?", groupsMigrationKey).Delete(&model.Setting{}).Error; err != nil { t.Fatal(err) }
	inboundIDs, err := (&AccountService{}).InboundIdsForEmail(account.Email)
	if err != nil || len(inboundIDs) != 1 { t.Fatalf("unexpected initial inbound set: %v err=%v", inboundIDs, err) }
	var second model.Inbound
	if err := db.Where("id <> ?", inboundIDs[0]).First(&second).Error; err != nil { t.Fatal(err) }
	if _, err := (&AccountService{}).ApplyMembershipsFrom(account.Email, inboundIDs[0], []int{inboundIDs[0], second.Id}, nil, true, database.AccountAudit{ActorID: root.Id}); err != nil {
		t.Fatalf("direct inbound membership write bypassed or failed quota coverage: %v", err)
	}
	var allocations []model.QuotaAllocation
	if err := db.Where("account_id = ?", account.Id).Find(&allocations).Error; err != nil { t.Fatal(err) }
	if len(allocations) != 1 || allocations[0].AssignedBytes != account.TotalGB {
		t.Fatalf("direct inbound write must create one shared allocation, got %+v", allocations)
	}
	var lot model.QuotaCreditLot
	if err := db.Where("lot_key = ?", "multi-group-lot").First(&lot).Error; err != nil { t.Fatal(err) }
	if lot.AvailableBytes != grant-account.TotalGB { t.Fatalf("direct inbound write double charged quota: %d", lot.AvailableBytes) }
}

func TestDirectInboundMembershipWriteRollsBackWhenQuotaScopeIsMissing(t *testing.T) {
	gs, root, account, groupA, groupB, grant := setupQuotaScopedGroupApply(t, false)
	_ = gs
	_ = groupA
	_ = groupB
	db := database.GetDB()
	if err := db.Where("key = ?", groupsMigrationKey).Delete(&model.Setting{}).Error; err != nil { t.Fatal(err) }
	inboundIDs, err := (&AccountService{}).InboundIdsForEmail(account.Email)
	if err != nil || len(inboundIDs) != 1 { t.Fatalf("unexpected initial inbound set: %v err=%v", inboundIDs, err) }
	var second model.Inbound
	if err := db.Where("id <> ?", inboundIDs[0]).First(&second).Error; err != nil { t.Fatal(err) }
	if _, err := (&AccountService{}).ApplyMembershipsFrom(account.Email, inboundIDs[0], []int{inboundIDs[0], second.Id}, nil, true, database.AccountAudit{ActorID: root.Id}); err == nil {
		t.Fatal("direct inbound membership outside quota scope was accepted")
	}
	inboundIDs, err = (&AccountService{}).InboundIdsForEmail(account.Email)
	if err != nil || len(inboundIDs) != 1 { t.Fatalf("failed direct membership did not roll back: %v err=%v", inboundIDs, err) }
	var allocations int64
	if err := db.Model(&model.QuotaAllocation{}).Count(&allocations).Error; err != nil || allocations != 0 {
		t.Fatalf("failed direct membership left allocations: %d err=%v", allocations, err)
	}
	var lot model.QuotaCreditLot
	if err := db.Where("lot_key = ?", "multi-group-lot").First(&lot).Error; err != nil { t.Fatal(err) }
	if lot.AvailableBytes != grant { t.Fatalf("failed direct membership consumed quota: %d", lot.AvailableBytes) }
}


func TestMultiQuotaGroupAssignmentKeepsStrictestSpeedCap(t *testing.T) {
	gs, root, account, groupA, groupB, _ := setupQuotaScopedGroupApply(t, false)
	db := database.GetDB()
	var inboundA, inboundB int
	for _, group := range mustGroups(t) {
		if group.ID == groupA { inboundA = group.InboundIDs[0] }
		if group.ID == groupB { inboundB = group.InboundIDs[0] }
	}
	if inboundA <= 0 || inboundB <= 0 { t.Fatal("missing inbound ids for test groups") }
	if err := db.Model(&model.Quota{}).Where("owner_user_id = ? AND name = ?", root.Id, "multi-group").
		Update("speed_limit_down_bytes_per_second", 1024).Error; err != nil { t.Fatal(err) }
		secondQuota := model.Quota{OwnerUserID: root.Id, Name: "second-group", GroupID: inboundB, State: model.QuotaStateActive, MaxClients: 10, SpeedLimitDownBytesPerSecond: 2048, CreatedAt: 2, UpdatedAt: 2}
	if err := db.Create(&secondQuota).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaGroupScope{QuotaID: secondQuota.Id, GroupID: inboundB, CreatedAt: 2}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaCreditLot{LotKey: "second-group-lot", QuotaID: secondQuota.Id, OwnerUserID: root.Id, GrantedByUserID: root.Id, GrantedBytes: 50000, AvailableBytes: 50000, State: model.QuotaLotAvailable, CreatedAt: 2}).Error; err != nil { t.Fatal(err) }

	if _, err := gs.Apply(root, account.Email, 0, []int{groupA, groupB}); err != nil { t.Fatal(err) }
	var refreshed model.Account
	if err := db.First(&refreshed, account.Id).Error; err != nil { t.Fatal(err) }
	if refreshed.SpeedLimitDown == nil || *refreshed.SpeedLimitDown != 1 {
		t.Fatalf("looser second quota overwrote the stricter first quota speed cap: got %v want 1 KB/s", refreshed.SpeedLimitDown)
	}
	var allocations int64
	if err := db.Model(&model.QuotaAllocation{}).Where("account_id = ?", account.Id).Count(&allocations).Error; err != nil || allocations != 2 {
		t.Fatalf("expected one allocation in each independent quota, got %d err=%v", allocations, err)
	}
}


func TestRemovingLastQuotaScopedGroupRefundsAndReaddingReactivatesSameAllocation(t *testing.T) {
	gs, root, account, groupA, groupB, grant := setupQuotaScopedGroupApply(t, true)
	if _, err := gs.Apply(root, account.Email, 0, []int{groupA, groupB}); err != nil { t.Fatal(err) }
	var before []model.QuotaAllocation
	if err := database.GetDB().Where("account_id = ?", account.Id).Find(&before).Error; err != nil { t.Fatal(err) }
	if len(before) != 1 || before[0].State != model.QuotaAllocationActive { t.Fatalf("expected one active shared allocation before removal: %+v", before) }
	allocationID := before[0].Id

	if _, err := gs.Apply(root, account.Email, 0, []int{}); err != nil { t.Fatalf("removing all group memberships failed: %v", err) }
	var released model.QuotaAllocation
	if err := database.GetDB().First(&released, allocationID).Error; err != nil { t.Fatal(err) }
	if released.State != model.QuotaAllocationReleased || released.AssignedBytes != 0 {
		t.Fatalf("last membership removal must release the unused package: %+v", released)
	}
	var lot model.QuotaCreditLot
	if err := database.GetDB().Where("lot_key = ?", "multi-group-lot").First(&lot).Error; err != nil { t.Fatal(err) }
	if lot.AvailableBytes != grant { t.Fatalf("unused quota was not returned to its original lot: %d want=%d", lot.AvailableBytes, grant) }

	if _, err := gs.Apply(root, account.Email, 0, []int{groupA}); err != nil { t.Fatalf("re-adding a quota-scoped group should reactivate the released allocation: %v", err) }
	var after []model.QuotaAllocation
	if err := database.GetDB().Where("account_id = ?", account.Id).Find(&after).Error; err != nil { t.Fatal(err) }
	if len(after) != 1 || after[0].Id != allocationID || after[0].State != model.QuotaAllocationActive || after[0].AssignedBytes != account.TotalGB {
		t.Fatalf("re-add must reuse and fund the original allocation row exactly once: %+v", after)
	}
	var sources []model.QuotaAllocationSource
	if err := database.GetDB().Where("allocation_id = ?", allocationID).Find(&sources).Error; err != nil { t.Fatal(err) }
	var netAssigned, sourceConsumed int64
	for _, source := range sources {
		netAssigned += source.AssignedBytes - source.ReturnedBytes
		sourceConsumed += source.ConsumedBytes
	}
	if len(sources) == 0 || netAssigned != after[0].AssignedBytes || sourceConsumed != after[0].ConsumedBytes {
		t.Fatalf("reactivated source slices are inconsistent: sources=%+v allocation=%+v", sources, after[0])
	}
}
