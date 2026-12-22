package database

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestMigrateQuotaInboundScopesToGroups(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-group-migration.db")), &gorm.Config{})
	if err != nil { t.Fatal(err) }
	models := []any{
		&model.Setting{}, &model.ClientGroup{}, &model.GroupInbound{},
		&model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaAllocation{},
		&model.CollectorJournal{}, &model.QuotaPendingUsage{}, &model.NftQuotaBinding{},
		&model.NftQuotaSessionAlias{}, &model.NftQuotaAuthSession{},
		&model.RadiusAllocationTransaction{}, &model.RadiusAllocationOwner{}, &model.RadiusRetirementIntent{},
	}
	for _, item := range models {
		if err := db.AutoMigrate(item); err != nil { t.Fatalf("migrate %T: %v", item, err) }
	}
	if err := db.Create(&[]model.GroupInbound{
		{GroupID: 9001, InboundID: 11}, {GroupID: 9001, InboundID: 12}, {GroupID: 9002, InboundID: 13},
	}).Error; err != nil { t.Fatal(err) }
	quota := model.Quota{OwnerUserID: 1, Name: "legacy", GroupID: 11, State: model.QuotaStateActive}
	if err := db.Create(&quota).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&[]model.QuotaGroupScope{
		{QuotaID: quota.Id, GroupID: 11, CreatedAt: 10},
		{QuotaID: quota.Id, GroupID: 12, CreatedAt: 20},
		{QuotaID: quota.Id, GroupID: 13, CreatedAt: 30},
	}).Error; err != nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: 7, GroupID: 12, State: model.QuotaAllocationActive}
	if err := db.Create(&allocation).Error; err != nil { t.Fatal(err) }
	journal := model.CollectorJournal{SourceID: 1, GenerationID: 1, EventKey: "event", StreamKey: "s", Sequence: 1, GroupID: 13, Direction: "up", Bytes: 5, State: model.CollectorEventPending}
	if err := db.Create(&journal).Error; err != nil { t.Fatal(err) }
	pending := model.QuotaPendingUsage{SourceEventID: 1, GroupID: 11, Bytes: 5, Reason: "unmapped"}
	if err := db.Create(&pending).Error; err != nil { t.Fatal(err) }
	binding := model.NftQuotaBinding{GenerationKey: "g", Protocol: "wg", MatchIP: "10.0.0.1/32", ClientIdentity: "c", GroupID: 12, UpCounterName: "u", DownCounterName: "d", State: "active"}
	if err := db.Create(&binding).Error; err != nil { t.Fatal(err) }
	alias := model.NftQuotaSessionAlias{Protocol: "wg", GroupID: 13, NASIdentity: "nas", DaemonSessionID: "sid", SessionKey: "session", State: "active"}
	if err := db.Create(&alias).Error; err != nil { t.Fatal(err) }
	auth := model.NftQuotaAuthSession{SessionKey: "auth", Protocol: "wg", GroupID: 11, NASIdentity: "nas", ClientIdentity: "c", MatchIP: "10.0.0.2/32", State: "active"}
	if err := db.Create(&auth).Error; err != nil { t.Fatal(err) }
	radiusTx := model.RadiusAllocationTransaction{ReservationToken: "token", NewSessionKey: "new", IP: "10.0.0.3", Protocol: "wg", GroupID: 12, NASIdentity: "nas", ClientIdentity: "c", State: "prepared"}
	if err := db.Create(&radiusTx).Error; err != nil { t.Fatal(err) }
	radiusOwner := model.RadiusAllocationOwner{IP: "10.0.0.4", SessionKey: "owner", Protocol: "wg", GroupID: 13, NASIdentity: "nas", ClientIdentity: "c"}
	if err := db.Create(&radiusOwner).Error; err != nil { t.Fatal(err) }
	retirement := model.RadiusRetirementIntent{IntentKey: "intent", VictimSessionKey: "victim", VictimIP: "10.0.0.5", Protocol: "wg", GroupID: 11, NASIdentity: "nas", ClientIdentity: "c", State: "pending"}
	if err := db.Create(&retirement).Error; err != nil { t.Fatal(err) }

	if err := MigrateQuotaInboundScopesToGroups(db); err != nil { t.Fatal(err) }
	var gotQuota model.Quota
	if err := db.First(&gotQuota, quota.Id).Error; err != nil || gotQuota.GroupID != 9001 { t.Fatalf("quota group=%d err=%v", gotQuota.GroupID, err) }
	var gotScopes []model.QuotaGroupScope
	if err := db.Where("quota_id = ?", quota.Id).Order("group_id").Find(&gotScopes).Error; err != nil { t.Fatal(err) }
	if len(gotScopes) != 2 || gotScopes[0].GroupID != 9001 || gotScopes[1].GroupID != 9002 {
		t.Fatalf("scope rows were not translated and coalesced: %+v", gotScopes)
	}
	checks := []struct{name string; row any; id int; want int}{
		{"allocation", &model.QuotaAllocation{}, allocation.Id, 9001},
		{"collector journal", &model.CollectorJournal{}, journal.Id, 9002},
		{"pending usage", &model.QuotaPendingUsage{}, pending.Id, 9001},
		{"nft binding", &model.NftQuotaBinding{}, binding.Id, 9001},
		{"nft alias", &model.NftQuotaSessionAlias{}, alias.Id, 9002},
		{"nft auth", &model.NftQuotaAuthSession{}, auth.Id, 9001},
		{"radius transaction", &model.RadiusAllocationTransaction{}, radiusTx.Id, 9001},
		{"radius owner", &model.RadiusAllocationOwner{}, radiusOwner.Id, 9002},
		{"radius retirement", &model.RadiusRetirementIntent{}, retirement.Id, 9001},
	}
	for _, check := range checks {
		if err := db.First(check.row, check.id).Error; err != nil { t.Fatal(err) }
		var got int
		if err := db.Model(check.row).Where("id = ?", check.id).Pluck("group_id", &got).Error; err != nil { t.Fatal(err) }
		if got != check.want { t.Fatalf("%s group=%d want=%d", check.name, got, check.want) }
	}
	if err := MigrateQuotaInboundScopesToGroups(db); err != nil { t.Fatalf("second run must be idempotent: %v", err) }
}

func TestMigrateQuotaInboundScopesToGroupsFailsClosedOnUnmappedScope(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-group-migration-unmapped.db")), &gorm.Config{})
	if err != nil { t.Fatal(err) }
	for _, item := range []any{&model.Setting{}, &model.GroupInbound{}, &model.Quota{}} {
		if err := db.AutoMigrate(item); err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.Quota{OwnerUserID: 1, Name: "unmapped", GroupID: 999, State: model.QuotaStateActive}).Error; err != nil { t.Fatal(err) }
	if err := MigrateQuotaInboundScopesToGroups(db); err == nil { t.Fatal("unmapped legacy inbound scope must fail closed") }
	var quota model.Quota
	if err := db.First(&quota).Error; err != nil { t.Fatal(err) }
	if quota.GroupID != 999 { t.Fatalf("failed migration partially rewrote quota: %+v", quota) }
}
