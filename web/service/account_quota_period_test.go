package service

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func seedQuotaPeriodGroupMembership(t *testing.T, db *gorm.DB, accountID, inboundID, groupID int) {
	t.Helper()
	group := model.ClientGroup{ID: groupID, Name: "group-" + strconv.Itoa(groupID)}
	if err := db.Create(&group).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.GroupInbound{GroupID: groupID, InboundID: inboundID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: accountID, GroupID: groupID}).Error; err != nil {
		t.Fatal(err)
	}
}

func TestQuotaPeriodSuspensionIsPerMembershipAndPreservesManualDisable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-membership.db")), &gorm.Config{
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
		&model.QuotaGroupScope{},
		&model.QuotaAllocation{},
	); err != nil {
		t.Fatal(err)
	}

	account := model.Account{Id: 1, Email: "period@test", UUID: "00000000-0000-4000-8000-000000000001", Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	manualOff := false
	for _, inboundID := range []int{11, 12, 13} {
		settings := map[string]any{"clients": []map[string]any{{
			"email": account.Email, "id": account.UUID, "enable": true,
		}}}
		raw, _ := json.Marshal(settings)
		inbound := model.Inbound{
			Id: inboundID, Tag: "quota-group-" + string(rune('0'+inboundID-10)),
			Protocol: model.VLESS, Settings: string(raw),
			StreamSettings: `{"network":"tcp","security":"tls"}`,
		}
		if err := db.Create(&inbound).Error; err != nil {
			t.Fatal(err)
		}
		membership := model.AccountInbound{AccountId: account.Id, InboundId: inboundID}
		if inboundID == 13 {
			membership.Enable = &manualOff
		}
		if err := db.Create(&membership).Error; err != nil {
			t.Fatal(err)
		}
		seedQuotaPeriodGroupMembership(t, db, account.Id, inboundID, inboundID)
	}

	quotas := []model.Quota{
		{Id: 101, OwnerUserID: 1, Name: "period quota", State: model.QuotaStateActive},
		{Id: 102, OwnerUserID: 1, Name: "active quota", State: model.QuotaStateActive},
		{Id: 103, OwnerUserID: 1, Name: "suspended parent quota", State: model.QuotaStateSuspended},
		{Id: 104, OwnerUserID: 1, Name: "expired allocation quota", State: model.QuotaStateActive},
	}
	if err := db.Create(&quotas).Error; err != nil {
		t.Fatal(err)
	}
	allocations := []model.QuotaAllocation{
		{QuotaID: 101, AccountID: account.Id, AccountEmail: account.Email, GroupID: 11, State: database.QuotaAllocationPeriodSuspended, AssignedBytes: 100},
		// An allocation marked active under a suspended parent quota is not a
		// valid entitlement and must not keep this group enabled.
		{QuotaID: 103, AccountID: account.Id, AccountEmail: account.Email, GroupID: 11, State: model.QuotaAllocationActive, AssignedBytes: 100},
		{QuotaID: 104, AccountID: account.Id, AccountEmail: account.Email, GroupID: 11, State: model.QuotaAllocationActive, AssignedBytes: 100, ExpiresAt: 1},
		{QuotaID: 102, AccountID: account.Id, AccountEmail: account.Email, GroupID: 12, State: model.QuotaAllocationActive, AssignedBytes: 100},
	}
	if err := db.Create(&allocations).Error; err != nil {
		t.Fatal(err)
	}

	accountService := &AccountService{}
	var suspended map[int]map[string]bool
	var changed bool
	if err := db.Transaction(func(tx *gorm.DB) error {
		var reconcileErr error
		suspended, changed, reconcileErr = accountService.ReconcileQuotaPeriodMemberships(tx)
		return reconcileErr
	}); err != nil {
		t.Fatalf("reconcile period memberships: %v", err)
	}
	if !changed || !suspended[11]["period@test"] || suspended[12]["period@test"] {
		t.Fatalf("unexpected group-scoped suspension: changed=%v suspended=%v", changed, suspended)
	}

	assertClientEnabled := func(inboundID int, want bool) {
		t.Helper()
		var inbound model.Inbound
		if err := db.First(&inbound, inboundID).Error; err != nil {
			t.Fatal(err)
		}
		var settings struct {
			Clients []struct {
				Email  string `json:"email"`
				Enable bool   `json:"enable"`
			} `json:"clients"`
		}
		if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
			t.Fatal(err)
		}
		if len(settings.Clients) != 1 || settings.Clients[0].Email != account.Email || settings.Clients[0].Enable != want {
			t.Fatalf("inbound %d client projection = %+v, want enable=%v", inboundID, settings.Clients, want)
		}
	}
	assertClientEnabled(11, false)
	assertClientEnabled(12, true)
	assertClientEnabled(13, false)

	// A period rollover clears only the system-owned gate. The manual membership
	// switch remains false and is not accidentally re-enabled by projection.
	if err := db.Model(&model.QuotaAllocation{}).Where("quota_id = ?", 101).
		Update("state", model.QuotaAllocationActive).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		_, _, reconcileErr := accountService.ReconcileQuotaPeriodMemberships(tx)
		return reconcileErr
	}); err != nil {
		t.Fatalf("reconcile after rollover: %v", err)
	}
	assertClientEnabled(11, true)
	assertClientEnabled(12, true)
	assertClientEnabled(13, false)
}

func TestQuotaPeriodSuspensionFailsClosedForUnmappableGroup(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-unmappable.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Account{}, &model.AccountInbound{}, &model.AccountGroup{}, &model.GroupInbound{}, &model.ClientGroup{}, &model.Quota{}, &model.QuotaAllocation{}); err != nil {
		t.Fatal(err)
	}
	account := model.Account{Id: 21, Email: "unmapped@test", Enable: true}
	quota := model.Quota{Id: 22, OwnerUserID: 1, Name: "unmapped", State: model.QuotaStateActive}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: "",
		GroupID: 0, State: database.QuotaAllocationPeriodSuspended,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		_, _, reconcileErr := (&AccountService{}).ReconcileQuotaPeriodMemberships(tx)
		return reconcileErr
	}); err == nil {
		t.Fatal("expected unmappable period-suspended allocation to fail closed")
	}
}

func TestExhaustedSharedQuotaSuspendsOnlyGroupsWithoutAnotherActiveQuota(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-exhausted-membership.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(
		&model.Account{}, &model.AccountInbound{}, &model.AccountGroup{}, &model.GroupInbound{}, &model.ClientGroup{}, &model.Inbound{},
		&model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaAllocation{},
	); err != nil {
		t.Fatal(err)
	}
	account := model.Account{Id: 31, Email: "exhausted@test", UUID: "00000000-0000-4000-8000-000000000031", Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{31, 32} {
		raw, _ := json.Marshal(map[string]any{"clients": []map[string]any{{
			"email": account.Email, "id": account.UUID, "enable": true,
		}}})
		tag := "quota-group-31"
		if groupID == 32 {
			tag = "quota-group-32"
		}
		inbound := model.Inbound{Id: groupID, Tag: tag, Protocol: model.VLESS, Settings: string(raw), StreamSettings: `{"network":"tcp","security":"tls"}`}
		if err := db.Create(&inbound).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: groupID}).Error; err != nil {
			t.Fatal(err)
		}
		seedQuotaPeriodGroupMembership(t, db, account.Id, groupID, groupID)
	}
	shared := model.Quota{Id: 301, OwnerUserID: 1, Name: "shared", State: model.QuotaStateActive}
	other := model.Quota{Id: 302, OwnerUserID: 1, Name: "group-32", GroupID: 32, State: model.QuotaStateActive}
	if err := db.Create(&shared).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{31, 32} {
		if err := db.Create(&model.QuotaGroupScope{QuotaID: shared.Id, GroupID: groupID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	exhausted := model.QuotaAllocation{
		QuotaID: shared.Id, AccountID: account.Id, AccountEmail: account.Email,
		AssignedBytes: 100, ConsumedBytes: 100, State: model.QuotaAllocationExhausted,
	}
	activeOther := model.QuotaAllocation{
		QuotaID: other.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: 32, AssignedBytes: 100, State: model.QuotaAllocationActive,
	}
	if err := db.Create(&exhausted).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&activeOther).Error; err != nil {
		t.Fatal(err)
	}

	suspended, changed := map[int]map[string]bool(nil), false
	if err := db.Transaction(func(tx *gorm.DB) error {
		var reconcileErr error
		suspended, changed, reconcileErr = (&AccountService{}).ReconcileQuotaPeriodMemberships(tx)
		return reconcileErr
	}); err != nil {
		t.Fatal(err)
	}
	if !changed || !suspended[31]["exhausted@test"] || suspended[32]["exhausted@test"] {
		t.Fatalf("shared exhausted quota should suspend only group 31; changed=%v suspended=%v", changed, suspended)
	}
	for groupID, want := range map[int]bool{31: false, 32: true} {
		var membership model.AccountInbound
		if err := db.Where("account_id = ? AND inbound_id = ?", account.Id, groupID).First(&membership).Error; err != nil {
			t.Fatal(err)
		}
		if membership.QuotaSuspended != !want {
			t.Fatalf("group %d quota_suspended=%v want=%v", groupID, membership.QuotaSuspended, !want)
		}
	}

	// Funding/renewal restores the exhausted allocation. Real renewal appends
	// the newly funded package to assigned_bytes; changing state alone would
	// leave the allocation at zero balance and correctly keep it suspended.
	// The projection clears only the system-owned quota gate.
	if err := db.Model(&model.QuotaAllocation{}).Where("id = ?", exhausted.Id).
		Updates(map[string]any{
			"state": model.QuotaAllocationActive,
			"assigned_bytes": 200, // original 100 bytes plus the renewed 100-byte package
		}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		_, _, reconcileErr := (&AccountService{}).ReconcileQuotaPeriodMemberships(tx)
		return reconcileErr
	}); err != nil {
		t.Fatal(err)
	}
	var restored model.AccountInbound
	if err := db.Where("account_id = ? AND inbound_id = ?", account.Id, 31).First(&restored).Error; err != nil {
		t.Fatal(err)
	}
	if restored.QuotaSuspended {
		t.Fatal("successful renewal must clear quota suspension")
	}
}

func TestExhaustedAllocationWithStaleActiveStateDoesNotPreserveMembership(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-stale-active.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(
		&model.Account{}, &model.AccountInbound{}, &model.Inbound{},
		&model.ClientGroup{}, &model.GroupInbound{}, &model.AccountGroup{},
		&model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaAllocation{},
	); err != nil {
		t.Fatal(err)
	}
	account := model.Account{Id: 41, Email: "stale-active@test", UUID: "00000000-0000-4000-8000-000000000041", Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct{ inboundID, groupID int }{{41, 141}, {42, 142}} {
		raw, _ := json.Marshal(map[string]any{"clients": []map[string]any{{
			"email": account.Email, "id": account.UUID, "enable": true,
		}}})
		tag := "stale-group-41"
		if pair.inboundID == 42 { tag = "stale-group-42" }
		inbound := model.Inbound{Id: pair.inboundID, Tag: tag,
			Protocol: model.VLESS, Settings: string(raw),
			StreamSettings: `{"network":"tcp","security":"tls"}`}
		if err := db.Create(&inbound).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: pair.inboundID}).Error; err != nil { t.Fatal(err) }
		seedQuotaPeriodGroupMembership(t, db, account.Id, pair.inboundID, pair.groupID)
	}
	exhaustedQuota := model.Quota{Id: 401, OwnerUserID: 1, Name: "exhausted", State: model.QuotaStateActive}
	staleQuota := model.Quota{Id: 402, OwnerUserID: 1, Name: "stale-active", GroupID: 142, State: model.QuotaStateActive}
	if err := db.Create(&exhaustedQuota).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&staleQuota).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: exhaustedQuota.Id, GroupID: 141}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: exhaustedQuota.Id, GroupID: 142}).Error; err != nil {
		t.Fatal(err)
	}
	exhausted := model.QuotaAllocation{
		QuotaID: exhaustedQuota.Id, AccountID: account.Id, AccountEmail: account.Email,
		AssignedBytes: 100, ConsumedBytes: 100, State: model.QuotaAllocationExhausted,
	}
	staleActive := model.QuotaAllocation{
		QuotaID: staleQuota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: 142, AssignedBytes: 100, ConsumedBytes: 100, State: model.QuotaAllocationActive,
	}
	if err := db.Create(&exhausted).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&staleActive).Error; err != nil {
		t.Fatal(err)
	}
	var suspended map[int]map[string]bool
	if err := db.Transaction(func(tx *gorm.DB) error {
		var reconcileErr error
		suspended, _, reconcileErr = (&AccountService{}).ReconcileQuotaPeriodMemberships(tx)
		return reconcileErr
	}); err != nil {
		t.Fatal(err)
	}
	if !suspended[141]["stale-active@test"] || !suspended[142]["stale-active@test"] {
		t.Fatalf("zero-balance active allocation must not preserve either group: %+v", suspended)
	}
	for _, groupID := range []int{41, 42} {
		var membership model.AccountInbound
		if err := db.Where("account_id = ? AND inbound_id = ?", account.Id, groupID).First(&membership).Error; err != nil {
			t.Fatal(err)
		}
		if !membership.QuotaSuspended {
			t.Fatalf("group %d must be quota-suspended while no positive balance remains", groupID)
		}
	}
}

func TestExhaustedSharedQuotaOnlyProjectsOntoExistingAccountGroups(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-shared-scope-sparse-membership.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(
		&model.Account{}, &model.AccountInbound{}, &model.Inbound{},
		&model.ClientGroup{}, &model.GroupInbound{}, &model.AccountGroup{},
		&model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaAllocation{},
	); err != nil {
		t.Fatal(err)
	}
	account := model.Account{Id: 51, Email: "sparse-scope@test", UUID: "00000000-0000-4000-8000-000000000051", Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"clients": []map[string]any{{
		"email": account.Email, "id": account.UUID, "enable": true,
	}}})
	inbound := model.Inbound{Id: 51, Tag: "sparse-scope-group", Protocol: model.VLESS,
		Settings: string(raw), StreamSettings: `{"network":"tcp","security":"tls"}`}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	seedQuotaPeriodGroupMembership(t, db, account.Id, inbound.Id, 161)
	quota := model.Quota{Id: 501, OwnerUserID: 1, Name: "multi-group-scope", State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{51, 52} {
		if err := db.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: groupID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: 151, AssignedBytes: 100, ConsumedBytes: 100,
		State: model.QuotaAllocationExhausted,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}

	var suspended map[int]map[string]bool
	if err := db.Transaction(func(tx *gorm.DB) error {
		var reconcileErr error
		suspended, _, reconcileErr = (&AccountService{}).ReconcileQuotaPeriodMemberships(tx)
		return reconcileErr
	}); err != nil {
		t.Fatalf("shared quota with an optional group lacking this account must reconcile: %v", err)
	}
	if !suspended[151]["sparse-scope@test"] || len(suspended) != 1 {
		t.Fatalf("only the account's actual group should be suspended, got %+v", suspended)
	}
	var membership model.AccountInbound
	if err := db.Where("account_id = ? AND inbound_id = ?", account.Id, inbound.Id).First(&membership).Error; err != nil {
		t.Fatal(err)
	}
	if !membership.QuotaSuspended {
		t.Fatal("existing group membership should be quota-suspended")
	}
}

func TestStaleActiveZeroBalanceAllocationCannotKeepMembershipOnline(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-stale-active-only.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(
		&model.Account{}, &model.AccountInbound{}, &model.Inbound{},
		&model.ClientGroup{}, &model.GroupInbound{}, &model.AccountGroup{},
		&model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaAllocation{},
	); err != nil {
		t.Fatal(err)
	}
	account := model.Account{Id: 61, Email: "stale-only@test", UUID: "00000000-0000-4000-8000-000000000061", Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"clients": []map[string]any{{
		"email": account.Email, "id": account.UUID, "enable": true,
	}}})
	inbound := model.Inbound{Id: 61, Tag: "stale-only-group", Protocol: model.VLESS,
		Settings: string(raw), StreamSettings: `{"network":"tcp","security":"tls"}`}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	seedQuotaPeriodGroupMembership(t, db, account.Id, inbound.Id, inbound.Id)
	quota := model.Quota{Id: 601, OwnerUserID: 1, Name: "stale-only", State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: 161}).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: 161, AssignedBytes: 100, ConsumedBytes: 100,
		State: model.QuotaAllocationActive,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}

	var suspended map[int]map[string]bool
	if err := db.Transaction(func(tx *gorm.DB) error {
		var reconcileErr error
		suspended, _, reconcileErr = (&AccountService{}).ReconcileQuotaPeriodMemberships(tx)
		return reconcileErr
	}); err != nil {
		t.Fatalf("stale active zero-balance allocation must reconcile safely: %v", err)
	}
	if !suspended[161]["stale-only@test"] {
		t.Fatalf("zero-balance active allocation must not preserve membership: %+v", suspended)
	}
	var membership model.AccountInbound
	if err := db.Where("account_id = ? AND inbound_id = ?", account.Id, inbound.Id).First(&membership).Error; err != nil {
		t.Fatal(err)
	}
	if !membership.QuotaSuspended {
		t.Fatal("zero-balance active allocation must be quota-suspended")
	}
}
