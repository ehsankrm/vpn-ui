package database

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openGroupResolverTestDB(t *testing.T, withGroupInbound, withClientGroup bool) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var models []any
	if withGroupInbound {
		models = append(models, &model.GroupInbound{})
	}
	if withClientGroup {
		models = append(models, &model.ClientGroup{})
	}
	if len(models) > 0 {
		if err := db.AutoMigrate(models...); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestResolveGroupIDForInboundTxFailClosed(t *testing.T) {
	t.Run("valid_single_mapping_distinct_from_inbound_id", func(t *testing.T) {
		db := openGroupResolverTestDB(t, true, true)
		if err := db.Create(&model.ClientGroup{ID: 9101, Name: "grp-a"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.GroupInbound{GroupID: 9101, InboundID: 11}).Error; err != nil {
			t.Fatal(err)
		}
		got, err := ResolveGroupIDForInboundTx(db, 11)
		if err != nil || got != 9101 {
			t.Fatalf("got=(%d, %v), want=(9101, nil)", got, err)
		}
	})

	t.Run("missing_mapping_fails_closed", func(t *testing.T) {
		db := openGroupResolverTestDB(t, true, true)
		got, err := ResolveGroupIDForInboundTx(db, 12)
		if err == nil || !strings.Contains(err.Error(), "exactly one group; found 0") || got != 0 {
			t.Fatalf("expected fail-closed error for missing mapping; got=(%d, %v)", got, err)
		}
	})

	t.Run("multiple_mappings_fail_closed", func(t *testing.T) {
		db := openGroupResolverTestDB(t, true, true)
		for _, g := range []model.ClientGroup{{ID: 9102, Name: "g1"}, {ID: 9103, Name: "g2"}} {
			if err := db.Create(&g).Error; err != nil {
				t.Fatal(err)
			}
		}
		for _, gi := range []model.GroupInbound{{GroupID: 9102, InboundID: 13}, {GroupID: 9103, InboundID: 13}} {
			if err := db.Create(&gi).Error; err != nil {
				t.Fatal(err)
			}
		}
		got, err := ResolveGroupIDForInboundTx(db, 13)
		if err == nil || !strings.Contains(err.Error(), "exactly one group; found 2") || got != 0 {
			t.Fatalf("expected fail-closed error for multiple mappings; got=(%d, %v)", got, err)
		}
	})

	t.Run("non_positive_group_id_fails_closed", func(t *testing.T) {
		db := openGroupResolverTestDB(t, true, true)
		if err := db.Exec("INSERT INTO group_inbounds (group_id, inbound_id) VALUES (?, ?)", 0, 14).Error; err != nil {
			t.Fatal(err)
		}
		got, err := ResolveGroupIDForInboundTx(db, 14)
		if err == nil || !strings.Contains(err.Error(), "invalid group mapping") || got != 0 {
			t.Fatalf("expected fail-closed error for group_id <= 0; got=(%d, %v)", got, err)
		}
	})

	t.Run("missing_client_group_row_fails_closed", func(t *testing.T) {
		db := openGroupResolverTestDB(t, true, true)
		if err := db.Create(&model.GroupInbound{GroupID: 9999, InboundID: 15}).Error; err != nil {
			t.Fatal(err)
		}
		got, err := ResolveGroupIDForInboundTx(db, 15)
		if err == nil || !strings.Contains(err.Error(), "missing client_group") || got != 0 {
			t.Fatalf("expected fail-closed error for missing client_group row; got=(%d, %v)", got, err)
		}
	})

	t.Run("missing_client_groups_table_when_group_inbound_exists_fails_closed", func(t *testing.T) {
		db := openGroupResolverTestDB(t, true, false)
		if err := db.Create(&model.GroupInbound{GroupID: 9104, InboundID: 16}).Error; err != nil {
			t.Fatal(err)
		}
		got, err := ResolveGroupIDForInboundTx(db, 16)
		if err == nil || !strings.Contains(err.Error(), "missing client_groups table") || got != 0 {
			t.Fatalf("expected fail-closed error for missing client_groups table; got=(%d, %v)", got, err)
		}
	})

	t.Run("old_schema_without_group_inbound_table_keeps_legacy_fallback", func(t *testing.T) {
		db := openGroupResolverTestDB(t, false, false)
		got, err := ResolveGroupIDForInboundTx(db, 17)
		if err != nil || got != 17 {
			t.Fatalf("expected legacy fallback (17, nil); got=(%d, %v)", got, err)
		}
	})
}
