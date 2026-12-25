package database

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openStageEGroupMappingTestDB(t *testing.T, withGroupInboundTable bool) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	models := []any{
		&model.User{},
		&model.Account{},
		&model.ClientGroup{},
		&model.Inbound{},
		&model.Quota{},
		&model.QuotaGroupScope{},
		&model.QuotaCreditLot{},
		&model.QuotaAllocation{},
		&model.QuotaAllocationSource{},
		&model.QuotaLedgerEntry{},
		&model.QuotaOperation{},
		&model.CollectorCheckpoint{},
	}
	if withGroupInboundTable {
		models = append(models, &model.GroupInbound{}, &model.AccountGroup{})
	}
	if err := db.AutoMigrate(models...); err != nil {
		t.Fatal(err)
	}
	return db
}

func seedStageEGroupQuotaFixture(t *testing.T, db *gorm.DB, ownerID, accountID, quotaID, groupID int, email string, now int64) model.QuotaAllocation {
	t.Helper()
	qt := model.Quota{
		Id:          quotaID,
		OwnerUserID: ownerID,
		Name:        fmt.Sprintf("quota-%d-%s", quotaID, email),
		GroupID:     groupID,
		State:       model.QuotaStateActive,
		CreatedAt:   now,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: quotaID, GroupID: groupID}).Error; err != nil {
		t.Fatal(err)
	}
	alloc := model.QuotaAllocation{
		QuotaID:       quotaID,
		AccountID:     accountID,
		AccountEmail:  email,
		GroupID:       groupID,
		AssignedBytes: 10000,
		State:         model.QuotaAllocationActive,
		CreatedAt:     now,
	}
	if err := db.Create(&alloc).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{
		LotKey:         fmt.Sprintf("lot-%d", quotaID),
		QuotaID:        quotaID,
		OwnerUserID:    ownerID,
		GrantedBytes:   10000,
		AvailableBytes: 0,
		State:          "available",
		CreatedAt:      now,
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	src := model.QuotaAllocationSource{
		AllocationID:  alloc.Id,
		CreditLotID:   lot.Id,
		AssignedBytes: 10000,
		CreatedAt:     now,
	}
	if err := db.Create(&src).Error; err != nil {
		t.Fatal(err)
	}
	return alloc
}

func TestStageERecordCoreQuotaLedgerGroupInboundFailClosed(t *testing.T) {
	now := time.Now().Unix()

	t.Run("valid_single_mapping_distinct_from_inbound_id_debits_only_canonical_group", func(t *testing.T) {
		db := openStageEGroupMappingTestDB(t, true)
		const (
			ownerID          = 1
			accountID        = 11
			inboundID        = 42
			canonicalGroupID = 9420
			email            = "single-mapped@example.test"
		)
		if err := db.Create(&model.User{Id: ownerID, Username: "owner", IsSuperAdmin: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Account{Id: accountID, Email: email, OwnerAdminID: ownerID}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientGroup{ID: canonicalGroupID, Name: "canonical-group"}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Inbound{Id: inboundID, UserId: ownerID, Tag: "in-42", Port: 20042, Protocol: model.VLESS, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.GroupInbound{GroupID: canonicalGroupID, InboundID: inboundID}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.AccountGroup{AccountID: accountID, GroupID: canonicalGroupID}).Error; err != nil {
			t.Fatal(err)
		}

		// Decoy quota whose GroupID accidentally equals inboundID must never be debited.
		decoyAlloc := seedStageEGroupQuotaFixture(t, db, ownerID, accountID, 501, inboundID, email, now)
		canonicalAlloc := seedStageEGroupQuotaFixture(t, db, ownerID, accountID, 502, canonicalGroupID, email, now)

		err := db.Transaction(func(tx *gorm.DB) error {
			return RecordCoreQuotaLedgerTx(tx, "valid-distinct-group", []*xray.ClientTraffic{{
				Email: email, InboundId: inboundID, Up: 300, Down: 700, CheckpointSource: "xray",
			}})
		})
		if err != nil {
			t.Fatalf("expected valid canonical mapping to succeed: %v", err)
		}

		var gotDecoy, gotCanonical model.QuotaAllocation
		if err := db.First(&gotDecoy, decoyAlloc.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(&gotCanonical, canonicalAlloc.Id).Error; err != nil {
			t.Fatal(err)
		}
		if gotDecoy.ConsumedBytes != 0 {
			t.Fatalf("decoy quota matching InboundID=%d must not be debited; got=%d", inboundID, gotDecoy.ConsumedBytes)
		}
		if gotCanonical.ConsumedBytes != 1000 {
			t.Fatalf("canonical GroupID=%d must be debited 1000; got=%d", canonicalGroupID, gotCanonical.ConsumedBytes)
		}
	})

	t.Run("missing_group_inbound_mapping_fails_closed_even_when_quota_matches_inbound_id", func(t *testing.T) {
		db := openStageEGroupMappingTestDB(t, true)
		const (
			ownerID   = 1
			accountID = 12
			inboundID = 43
			email     = "unmapped@example.test"
		)
		if err := db.Create(&model.User{Id: ownerID, Username: "owner", IsSuperAdmin: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Account{Id: accountID, Email: email, OwnerAdminID: ownerID}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Inbound{Id: inboundID, UserId: ownerID, Tag: "in-43", Port: 20043, Protocol: model.VLESS, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
		// Decoy quota whose GroupID accidentally equals inboundID.
		decoyAlloc := seedStageEGroupQuotaFixture(t, db, ownerID, accountID, 503, inboundID, email, now)

		err := db.Transaction(func(tx *gorm.DB) error {
			return RecordCoreQuotaLedgerTx(tx, "unmapped-fail-closed", []*xray.ClientTraffic{{
				Email: email, InboundId: inboundID, Up: 400, Down: 600, CheckpointSource: "xray",
			}})
		})
		if err == nil || !strings.Contains(err.Error(), "no canonical group mapping") {
			t.Fatalf("expected fail-closed error for unmapped inbound when GroupInbound table exists; got=%v", err)
		}

		var gotDecoy model.QuotaAllocation
		if err := db.First(&gotDecoy, decoyAlloc.Id).Error; err != nil {
			t.Fatal(err)
		}
		if gotDecoy.ConsumedBytes != 0 {
			t.Fatalf("unmapped inbound must not debit quota matching InboundID=%d; got=%d", inboundID, gotDecoy.ConsumedBytes)
		}
		var ledgerCount int64
		if err := db.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil || ledgerCount != 0 {
			t.Fatalf("unmapped inbound must not write ledger entries; count=%d err=%v", ledgerCount, err)
		}
	})

	t.Run("multiple_group_inbound_mappings_fail_closed_with_no_debit", func(t *testing.T) {
		db := openStageEGroupMappingTestDB(t, true)
		const (
			ownerID   = 1
			accountID = 13
			inboundID = 44
			groupA    = 9441
			groupB    = 9442
			email     = "multi-mapped@example.test"
		)
		if err := db.Create(&model.User{Id: ownerID, Username: "owner", IsSuperAdmin: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Account{Id: accountID, Email: email, OwnerAdminID: ownerID}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Inbound{Id: inboundID, UserId: ownerID, Tag: "in-44", Port: 20044, Protocol: model.VLESS, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
		for _, g := range []model.ClientGroup{{ID: groupA, Name: "group-a"}, {ID: groupB, Name: "group-b"}} {
			if err := db.Create(&g).Error; err != nil {
				t.Fatal(err)
			}
		}
		for _, gi := range []model.GroupInbound{{GroupID: groupA, InboundID: inboundID}, {GroupID: groupB, InboundID: inboundID}} {
			if err := db.Create(&gi).Error; err != nil {
				t.Fatal(err)
			}
		}
		allocA := seedStageEGroupQuotaFixture(t, db, ownerID, accountID, 504, groupA, email, now)
		allocB := seedStageEGroupQuotaFixture(t, db, ownerID, accountID, 505, groupB, email, now)

		err := db.Transaction(func(tx *gorm.DB) error {
			return RecordCoreQuotaLedgerTx(tx, "multi-mapped-fail-closed", []*xray.ClientTraffic{{
				Email: email, InboundId: inboundID, Up: 250, Down: 250, CheckpointSource: "xray",
			}})
		})
		if err == nil || !strings.Contains(err.Error(), "group mappings") {
			t.Fatalf("expected fail-closed error for multiply-mapped inbound; got=%v", err)
		}

		for _, id := range []int{allocA.Id, allocB.Id} {
			var got model.QuotaAllocation
			if err := db.First(&got, id).Error; err != nil {
				t.Fatal(err)
			}
			if got.ConsumedBytes != 0 {
				t.Fatalf("multiply-mapped inbound must not debit allocation %d; got=%d", id, got.ConsumedBytes)
			}
		}
		var ledgerCount int64
		if err := db.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil || ledgerCount != 0 {
			t.Fatalf("multiply-mapped inbound must not write ledger entries; count=%d err=%v", ledgerCount, err)
		}
	})

	t.Run("invalid_non_positive_group_id_fails_closed_with_no_debit", func(t *testing.T) {
		db := openStageEGroupMappingTestDB(t, true)
		const (
			ownerID   = 1
			accountID = 15
			inboundID = 46
			email     = "invalid-group-id@example.test"
		)
		if err := db.Create(&model.User{Id: ownerID, Username: "owner", IsSuperAdmin: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Account{Id: accountID, Email: email, OwnerAdminID: ownerID}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Inbound{Id: inboundID, UserId: ownerID, Tag: "in-46", Port: 20046, Protocol: model.VLESS, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
		// Raw insert ensures group_id <= 0 is tested even if a future ORM hook guards it.
		if err := db.Exec("INSERT INTO group_inbounds (group_id, inbound_id) VALUES (?, ?)", 0, inboundID).Error; err != nil {
			t.Fatal(err)
		}
		decoyAlloc := seedStageEGroupQuotaFixture(t, db, ownerID, accountID, 507, inboundID, email, now)

		err := db.Transaction(func(tx *gorm.DB) error {
			return RecordCoreQuotaLedgerTx(tx, "non-positive-group-id", []*xray.ClientTraffic{{
				Email: email, InboundId: inboundID, Up: 100, Down: 200, CheckpointSource: "xray",
			}})
		})
		if err == nil || !strings.Contains(err.Error(), "invalid group mapping") {
			t.Fatalf("expected fail-closed error for group_id <= 0; got=%v", err)
		}
		var got model.QuotaAllocation
		if err := db.First(&got, decoyAlloc.Id).Error; err != nil {
			t.Fatal(err)
		}
		if got.ConsumedBytes != 0 {
			t.Fatalf("invalid group_id mapping must not debit any allocation; got=%d", got.ConsumedBytes)
		}
		var ledgerCount int64
		if err := db.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil || ledgerCount != 0 {
			t.Fatalf("invalid group_id mapping must not write ledger entries; count=%d err=%v", ledgerCount, err)
		}
	})

	t.Run("mapping_to_missing_client_group_fails_closed_with_no_debit", func(t *testing.T) {
		db := openStageEGroupMappingTestDB(t, true)
		const (
			ownerID        = 1
			accountID      = 16
			inboundID      = 47
			missingGroupID = 9999
			email          = "dangling-group@example.test"
		)
		if err := db.Create(&model.User{Id: ownerID, Username: "owner", IsSuperAdmin: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Account{Id: accountID, Email: email, OwnerAdminID: ownerID}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Inbound{Id: inboundID, UserId: ownerID, Tag: "in-47", Port: 20047, Protocol: model.VLESS, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
		// No ClientGroup FK exists in model.GroupInbound, so a dangling link can exist in SQLite.
		if err := db.Create(&model.GroupInbound{GroupID: missingGroupID, InboundID: inboundID}).Error; err != nil {
			t.Fatal(err)
		}
		danglingAlloc := seedStageEGroupQuotaFixture(t, db, ownerID, accountID, 508, missingGroupID, email, now)

		err := db.Transaction(func(tx *gorm.DB) error {
			return RecordCoreQuotaLedgerTx(tx, "missing-client-group", []*xray.ClientTraffic{{
				Email: email, InboundId: inboundID, Up: 150, Down: 250, CheckpointSource: "xray",
			}})
		})
		if err == nil || !strings.Contains(err.Error(), "missing client_group") {
			t.Fatalf("expected fail-closed error for dangling GroupInbound->ClientGroup link; got=%v", err)
		}
		var got model.QuotaAllocation
		if err := db.First(&got, danglingAlloc.Id).Error; err != nil {
			t.Fatal(err)
		}
		if got.ConsumedBytes != 0 {
			t.Fatalf("dangling ClientGroup mapping must not debit any allocation; got=%d", got.ConsumedBytes)
		}
		var ledgerCount int64
		if err := db.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil || ledgerCount != 0 {
			t.Fatalf("dangling ClientGroup mapping must not write ledger entries; count=%d err=%v", ledgerCount, err)
		}
	})

	t.Run("missing_client_groups_table_when_group_inbound_exists_fails_closed", func(t *testing.T) {
		db := openStageEGroupMappingTestDB(t, true)
		const (
			ownerID          = 1
			accountID        = 17
			inboundID        = 48
			canonicalGroupID = 9480
			email            = "missing-client-groups-table@example.test"
		)
		if err := db.Create(&model.User{Id: ownerID, Username: "owner", IsSuperAdmin: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Account{Id: accountID, Email: email, OwnerAdminID: ownerID}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Inbound{Id: inboundID, UserId: ownerID, Tag: "in-48", Port: 20048, Protocol: model.VLESS, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.GroupInbound{GroupID: canonicalGroupID, InboundID: inboundID}).Error; err != nil {
			t.Fatal(err)
		}
		alloc := seedStageEGroupQuotaFixture(t, db, ownerID, accountID, 509, canonicalGroupID, email, now)
		if err := db.Migrator().DropTable(&model.ClientGroup{}); err != nil {
			t.Fatal(err)
		}

		err := db.Transaction(func(tx *gorm.DB) error {
			return RecordCoreQuotaLedgerTx(tx, "missing-client-groups-table", []*xray.ClientTraffic{{
				Email: email, InboundId: inboundID, Up: 100, Down: 200, CheckpointSource: "xray",
			}})
		})
		if err == nil || !strings.Contains(err.Error(), "missing client_groups table") {
			t.Fatalf("expected fail-closed error when ClientGroup table is missing; got=%v", err)
		}
		var got model.QuotaAllocation
		if err := db.First(&got, alloc.Id).Error; err != nil {
			t.Fatal(err)
		}
		if got.ConsumedBytes != 0 {
			t.Fatalf("missing client_groups table must not debit any allocation; got=%d", got.ConsumedBytes)
		}
		var ledgerCount int64
		if err := db.Model(&model.QuotaLedgerEntry{}).Count(&ledgerCount).Error; err != nil || ledgerCount != 0 {
			t.Fatalf("missing client_groups table must not write ledger entries; count=%d err=%v", ledgerCount, err)
		}
	})

	t.Run("old_schema_without_group_inbound_table_remains_distinct_from_missing_mapping", func(t *testing.T) {
		db := openStageEGroupMappingTestDB(t, false)
		const (
			ownerID   = 1
			accountID = 14
			inboundID = 45
			email     = "pre-group-schema@example.test"
		)
		if err := db.Create(&model.User{Id: ownerID, Username: "owner", IsSuperAdmin: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Account{Id: accountID, Email: email, OwnerAdminID: ownerID}).Error; err != nil {
			t.Fatal(err)
		}
		alloc := seedStageEGroupQuotaFixture(t, db, ownerID, accountID, 506, inboundID, email, now)

		err := db.Transaction(func(tx *gorm.DB) error {
			return RecordCoreQuotaLedgerTx(tx, "old-schema-without-table", []*xray.ClientTraffic{{
				Email: email, InboundId: inboundID, Up: 200, Down: 300, CheckpointSource: "xray",
			}})
		})
		if err != nil {
			t.Fatalf("old pre-group schema without GroupInbound table should keep legacy behavior: %v", err)
		}
		var got model.QuotaAllocation
		if err := db.First(&got, alloc.Id).Error; err != nil {
			t.Fatal(err)
		}
		if got.ConsumedBytes != 500 {
			t.Fatalf("expected legacy debit 500 when GroupInbound table does not exist; got=%d", got.ConsumedBytes)
		}
	})
}
