package database

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openStagesEFGTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "stages_efg.db")
	db, err := gorm.Open(sqlite.Open(dbPath+"?_journal_mode=WAL&_busy_timeout=10000"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(
		&model.User{},
		&model.ResellerProfile{},
		&model.ResellerClient{},
		&model.Account{},
		&model.Inbound{},
		&model.AccountInbound{},
		&model.AccountGroup{},
		&model.Setting{},
		&model.ClientGroup{},
		&model.GroupInbound{},
		&xray.ClientTraffic{},
		&model.Quota{},
		&model.QuotaGroupScope{},
		&model.QuotaCreditLot{},
		&model.QuotaAllocation{},
		&model.QuotaAllocationSource{},
		&model.QuotaOperation{},
		&model.QuotaLedgerEntry{},
		&model.CollectorSource{},
		&model.CollectorGeneration{},
		&model.CollectorCheckpoint{},
		&model.RadiusRequestDedup{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	// Stage E/F tests exercise runtime ledger behavior after the one-time
	// inbound-to-group migration has already completed. Stage G tests below
	// exercise canonical mapping directly and do not use this marker.
	if err := db.Create(&model.Setting{Key: quotaInboundGroupMigrationKey, Value: "1"}).Error; err != nil {
		t.Fatalf("seed completed quota group migration marker: %v", err)
	}
	return db
}



func ensureStageGTestInboundGroupMapping(t *testing.T, db *gorm.DB, inboundID, ownerUserID int) {
	t.Helper()
	if inboundID <= 0 {
		t.Fatalf("invalid test inbound ID %d", inboundID)
	}
	if ownerUserID <= 0 {
		ownerUserID = 1
	}
	var owner model.User
	if err := db.First(&owner, ownerUserID).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		owner = model.User{Id: ownerUserID, Username: fmt.Sprintf("stage-g-test-owner-%d", ownerUserID)}
		if err := db.Create(&owner).Error; err != nil {
			t.Fatalf("create test inbound owner %d: %v", ownerUserID, err)
		}
	} else if err != nil {
		t.Fatalf("load test inbound owner %d: %v", ownerUserID, err)
	}
	var inbound model.Inbound
	if err := db.First(&inbound, inboundID).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		inbound = model.Inbound{
			Id: inboundID, UserId: ownerUserID, Tag: fmt.Sprintf("stage-g-test-inbound-%d", inboundID),
			Port: 30000 + inboundID, Protocol: model.VLESS, Enable: true,
		}
		if err := db.Create(&inbound).Error; err != nil {
			t.Fatalf("create test inbound %d: %v", inboundID, err)
		}
	} else if err != nil {
		t.Fatalf("load test inbound %d: %v", inboundID, err)
	}
	var links []model.GroupInbound
	if err := db.Where("inbound_id = ?", inboundID).Order("group_id ASC").Find(&links).Error; err != nil {
		t.Fatalf("load test inbound %d group links: %v", inboundID, err)
	}
	if len(links) == 0 {
		// Keep fixture Group IDs distinct from Inbound IDs so tests cannot
		// accidentally pass by conflating the two identifier domains.
		groupID := 1_000_000 + inboundID
		var group model.ClientGroup
		if err := db.First(&group, groupID).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			group = model.ClientGroup{ID: groupID, Name: fmt.Sprintf("stage-g-test-group-%d", groupID)}
			if err := db.Create(&group).Error; err != nil {
				t.Fatalf("create canonical test group %d: %v", groupID, err)
			}
		} else if err != nil {
			t.Fatalf("load canonical test group %d: %v", groupID, err)
		}
		if err := db.Create(&model.GroupInbound{GroupID: groupID, InboundID: inboundID}).Error; err != nil {
			t.Fatalf("map test inbound %d to canonical group %d: %v", inboundID, groupID, err)
		}
		return
	}
	for _, link := range links {
		var group model.ClientGroup
		if err := db.First(&group, link.GroupID).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			group = model.ClientGroup{ID: link.GroupID, Name: fmt.Sprintf("stage-g-test-group-%d", link.GroupID)}
			if err := db.Create(&group).Error; err != nil {
				t.Fatalf("create canonical test group %d: %v", link.GroupID, err)
			}
		} else if err != nil {
			t.Fatalf("load canonical test group %d: %v", link.GroupID, err)
		}
	}
}

func ensureStageGTestGroupMappings(t *testing.T, db *gorm.DB) {
	t.Helper()
	// Validate fixture mappings that were explicitly created by each test.
	// Never synthesize GroupInbound rows here: doing so can hide a deliberately
	// unmapped inbound and turn an invalid fixture into a passing migration.
	if _, err := loadStageGInboundGroupMap(db); err != nil {
		t.Fatalf("validate explicit Stage G test GroupInbound mappings: %v", err)
	}
}


func createStageETestAccountGroupMembership(t *testing.T, db *gorm.DB, accountID, groupID int) {
	t.Helper()
	if accountID <= 0 || groupID <= 0 {
		t.Fatalf("invalid Stage E AccountGroup fixture account=%d group=%d", accountID, groupID)
	}
	if err := db.Create(&model.AccountGroup{AccountID: accountID, GroupID: groupID}).Error; err != nil {
		t.Fatalf("create explicit Stage E AccountGroup membership account=%d group=%d: %v", accountID, groupID, err)
	}
}

func ensureStageEInboundGroupMapping(t *testing.T, db *gorm.DB, inboundID int) {
	t.Helper()
	var owner model.User
	if err := db.First(&owner, 1).Error; err == gorm.ErrRecordNotFound {
		owner = model.User{Id: 1, Username: "stage-e-inbound-owner", Password: "fixture-password-hash", Enable: true, IsSuperAdmin: true, IsPanelOwner: true}
		if err := db.Create(&owner).Error; err != nil {
			t.Fatalf("seed Stage E inbound owner: %v", err)
		}
	} else if err != nil {
		t.Fatalf("load Stage E inbound owner: %v", err)
	}
	var inbound model.Inbound
	if err := db.First(&inbound, inboundID).Error; err == gorm.ErrRecordNotFound {
		inbound = model.Inbound{
			Id: inboundID, UserId: owner.Id, Tag: fmt.Sprintf("stage-e-inbound-%d", inboundID),
			Remark: "Stage E canonical group fixture", Port: 10000 + inboundID,
			Protocol: model.VLESS, Enable: true, Settings: "{}", StreamSettings: "{}",
		}
		if err := db.Create(&inbound).Error; err != nil {
			t.Fatalf("seed Stage E inbound %d: %v", inboundID, err)
		}
	} else if err != nil {
		t.Fatalf("load Stage E inbound %d: %v", inboundID, err)
	}
	ensureStageGTestInboundGroupMapping(t, db, inboundID, owner.Id)
}

func migrateStageGForTest(t *testing.T, db *gorm.DB, opts StageGMigrationOptions) (*StageGMigrationResult, error) {
	t.Helper()
	ensureStageGTestGroupMappings(t, db)
	return MigrateLegacyQuotasToStageG(db, opts)
}

func seedQuotaAllocationSourceForTest(t *testing.T, db *gorm.DB, allocation model.QuotaAllocation, lot model.QuotaCreditLot) {
	t.Helper()
	if lot.Id == 0 { t.Fatal("source lot must be persisted") }
	if err := db.Create(&model.QuotaAllocationSource{
		AllocationID: allocation.Id, CreditLotID: lot.Id,
		AssignedBytes: allocation.AssignedBytes, ConsumedBytes: allocation.ConsumedBytes,
		CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix(),
	}).Error; err != nil { t.Fatal(err) }
}

func TestStageEMtprotoCheckpointPreventsPanelRestartDoubleCount(t *testing.T) {
	db := openStagesEFGTestDB(t)

	// First tick: telemt reports cumulative (1000, 2000).
	du1, dd1, ok1 := RecordMtprotoCounterCheckpoint(db, "15/alice", 1000, 2000)
	if !ok1 || du1 != 1000 || dd1 != 2000 {
		t.Fatalf("tick1: got (%d,%d,%v) want (1000,2000,true)", du1, dd1, ok1)
	}

	// Panel restarts while telemt stays up and reports same cumulative (1000, 2000): delta MUST be (0, 0).
	du2, dd2, ok2 := RecordMtprotoCounterCheckpoint(db, "15/alice", 1000, 2000)
	if !ok2 || du2 != 0 || dd2 != 0 {
		t.Fatalf("panel restart same counters: got (%d,%d,%v) want (0,0,true)", du2, dd2, ok2)
	}

	// Panel advances by (300, 400): delta MUST be (300, 400).
	du3, dd3, ok3 := RecordMtprotoCounterCheckpoint(db, "15/alice", 1300, 2400)
	if !ok3 || du3 != 300 || dd3 != 400 {
		t.Fatalf("tick3: got (%d,%d,%v) want (300,400,true)", du3, dd3, ok3)
	}

	// telemt itself restarts and resets cumulative counters to (150, 250): delta MUST be (150, 250).
	du4, dd4, ok4 := RecordMtprotoCounterCheckpoint(db, "15/alice", 150, 250)
	if !ok4 || du4 != 150 || dd4 != 250 {
		t.Fatalf("telemt restart: got (%d,%d,%v) want (150,250,true)", du4, dd4, ok4)
	}
}

func TestStageECoreQuotaLedgerTxDebitsAndPreservesLegacy(t *testing.T) {
	db := openStagesEFGTestDB(t)
	ensureStageGTestInboundGroupMapping(t, db, 5, 1)
	now := time.Now().Unix()

	accQuota := model.Account{Id: 10, Email: "vless@example.test"}
	accLegacy := model.Account{Id: 11, Email: "legacy-vmess@example.test"}
	for _, a := range []model.Account{accQuota, accLegacy} {
		if err := db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
	}
	createStageETestAccountGroupMembership(t, db, accQuota.Id, 1_000_005)
	qt := model.Quota{Id: 20, OwnerUserID: 1, Name: "Core Pool", GroupID: 1_000_005, State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	alloc := model.QuotaAllocation{
		Id: 30, QuotaID: qt.Id, AccountID: accQuota.Id, AccountEmail: accQuota.Email, GroupID: 1_000_005,
		AssignedBytes: 5000, State: model.QuotaAllocationActive, CreatedAt: now,
	}
	if err := db.Create(&alloc).Error; err != nil {
		t.Fatal(err)
	}
	coreLot := model.QuotaCreditLot{LotKey:"core-pool-lot",QuotaID:qt.Id,OwnerUserID:qt.OwnerUserID,GrantedBytes:5000,AvailableBytes:0,State:model.QuotaLotAvailable,CreatedAt:now}
	if err := db.Create(&coreLot).Error; err != nil { t.Fatal(err) }
	seedQuotaAllocationSourceForTest(t,db,alloc,coreLot)

	records := []*xray.ClientTraffic{
		{Email: accQuota.Email, InboundId: 5, Up: 400, Down: 600},
		{Email: accLegacy.Email, InboundId: 5, Up: 100, Down: 200},
	}

	ensureStageEInboundGroupMapping(t, db, 5)

	// Apply with deterministic sourceKey and replay twice -> single debit of 1000.
	for i := 0; i < 2; i++ {
		if err := db.Transaction(func(tx *gorm.DB) error {
			return RecordCoreQuotaLedgerTx(tx, "xray-tick-1", records)
		}); err != nil {
			t.Fatalf("RecordCoreQuotaLedgerTx pass %d: %v", i, err)
		}
	}

	var gotAlloc model.QuotaAllocation
	if err := db.First(&gotAlloc, alloc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAlloc.ConsumedBytes != 1000 {
		t.Fatalf("expected ConsumedBytes=1000 without double count, got %d", gotAlloc.ConsumedBytes)
	}
	var ledgerCount int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("quota_id = ? AND entry_type = ?", qt.Id, "usage_debit").Count(&ledgerCount).Error; err != nil {
		t.Fatal(err)
	}
	if ledgerCount != 1 {
		t.Fatalf("expected 1 ledger entry, got %d", ledgerCount)
	}
}

func TestStageFDurableRadiusRequestDedupConcurrentAndReplay(t *testing.T) {
	db := openStagesEFGTestDB(t)
	auth := []byte("0123456789abcdef")
	key := CanonicalRadiusRequestKey("auth", "127.0.0.1", "openconnect-7", 42, auth, 0, "")

	const workers = 6
	var wg sync.WaitGroup
	winners := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, isDup, err := ReserveRadiusRequestDedup(db, model.RadiusRequestDedup{
				RequestKey: key, PacketType: "auth", Protocol: "openconnect", InboundID: 7, Username: "alice",
			})
			if err != nil {
				t.Errorf("ReserveRadiusRequestDedup error: %v", err)
				return
			}
			winners <- !isDup
		}()
	}
	wg.Wait()
	close(winners)

	winCount := 0
	for w := range winners {
		if w {
			winCount++
		}
	}
	if winCount != 1 {
		t.Fatalf("expected exactly 1 dedup reservation winner, got %d", winCount)
	}

	if err := CompleteRadiusRequestDedup(db, key, "accepted", "10.66.0.10", "oc:10.66.0.10", 2); err != nil {
		t.Fatalf("CompleteRadiusRequestDedup: %v", err)
	}

	existing, isDup, err := ReserveRadiusRequestDedup(db, model.RadiusRequestDedup{
		RequestKey: key, PacketType: "auth", Protocol: "openconnect", InboundID: 7, Username: "alice",
	})
	if err != nil || !isDup || existing == nil || existing.AssignedIP != "10.66.0.10" || existing.State != "accepted" {
		t.Fatalf("expected cached accepted replay 10.66.0.10, got existing=%+v isDup=%v err=%v", existing, isDup, err)
	}
	// Reclaim stale 'processing' row after simulated crash.
	staleKey := CanonicalRadiusRequestKey("auth", "127.0.0.1", "openconnect-7", 99, auth, 0, "")
	if _, isDup, err := ReserveRadiusRequestDedup(db, model.RadiusRequestDedup{
		RequestKey: staleKey, PacketType: "auth", Protocol: "openconnect", InboundID: 7, Username: "bob",
	}); err != nil || isDup {
		t.Fatalf("expected initial reserve for staleKey, got isDup=%v err=%v", isDup, err)
	}
	if err := ReclaimStaleRadiusRequestDedup(db, 0); err != nil {
		t.Fatalf("ReclaimStaleRadiusRequestDedup: %v", err)
	}
	if _, isDup, err := ReserveRadiusRequestDedup(db, model.RadiusRequestDedup{
		RequestKey: staleKey, PacketType: "auth", Protocol: "openconnect", InboundID: 7, Username: "bob",
	}); err != nil || isDup {
		t.Fatalf("expected reclaimed aborted dedup row to allow retry, got isDup=%v err=%v", isDup, err)
	}
}



func TestStageGInboundGroupMapRejectsMissingGroupRecord(t *testing.T) {
	db := openStagesEFGTestDB(t)
	if err := db.Create(&model.GroupInbound{GroupID: 9301, InboundID: 131}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := loadStageGInboundGroupMap(db); err == nil || !strings.Contains(err.Error(), "matching client_groups exist") {
		t.Fatalf("mapping to a nonexistent canonical group must fail closed, got %v", err)
	}
}

func TestStageGMigrationUsesCanonicalGroupIDsForMultiInboundGroup(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const (
		ownerID = 1
		resellerID = 2
		groupID = 9001
		oneGiB = int64(1024 * 1024 * 1024)
		tenGiB = 10 * oneGiB
		twentyGiB = 20 * oneGiB
	)
	for _, user := range []model.User{
		{Id: ownerID, Username: "owner", IsSuperAdmin: true, IsPanelOwner: true},
		{Id: resellerID, Username: "canonical-group-reseller", IsReseller: true},
	} {
		if err := db.Create(&user).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.ClientGroup{ID: groupID, Name: "canonical-group"}).Error; err != nil { t.Fatal(err) }
	inbounds := []model.Inbound{
		{Id: 101, UserId: resellerID, Tag: "legacy-inbound-a", Port: 2101, Protocol: model.VLESS, Enable: true},
		{Id: 102, UserId: resellerID, Tag: "legacy-inbound-b", Port: 2102, Protocol: model.VLESS, Enable: true},
	}
	for _, inbound := range inbounds {
		if err := db.Create(&inbound).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.GroupInbound{GroupID: groupID, InboundID: inbound.Id}).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.ResellerProfile{UserId: resellerID, CreatedBy: ownerID, AllowanceBytes: twentyGiB, SpentBytes: tenGiB}).Error; err != nil { t.Fatal(err) }
	account := model.Account{Id: 501, OwnerAdminID: resellerID, OwnerConfirmed: true, Email: "canonical-group@example.test", TotalGB: tenGiB, Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	for _, inbound := range inbounds {
		if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: inbound.Id}).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: groupID}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerClient{Email: account.Email, UserId: resellerID, InboundId: inbounds[0].Id, ChargedBytes: tenGiB}).Error; err != nil { t.Fatal(err) }
	// InboundID here is only the legacy HOME/display inbound. It must not become
	// the quota's business scope.
	if err := db.Create(&xray.ClientTraffic{Email: account.Email, InboundId: inbounds[1].Id, AllTime: oneGiB, Enable: true}).Error; err != nil { t.Fatal(err) }

	result, err := MigrateLegacyQuotasToStageG(db, StageGMigrationOptions{OperationKey: "stage-g-canonical-group", ActorUserID: ownerID})
	if err != nil || result.MigratedQuotas != 1 || result.MigratedAllocations != 1 || len(result.Skipped) != 0 {
		t.Fatalf("canonical group migration failed: result=%+v err=%v", result, err)
	}
	var quota model.Quota
	if err := db.First(&quota, result.CreatedQuotaIDs[0]).Error; err != nil { t.Fatal(err) }
	if quota.GroupID != groupID {
		t.Fatalf("quota stored inbound ID instead of canonical group ID: got=%d want=%d", quota.GroupID, groupID)
	}
	var scopes []model.QuotaGroupScope
	if err := db.Where("quota_id = ?", quota.Id).Find(&scopes).Error; err != nil { t.Fatal(err) }
	if len(scopes) != 1 || scopes[0].GroupID != groupID {
		t.Fatalf("two inbounds in one group must coalesce to one canonical scope: %+v", scopes)
	}
	var allocation model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).First(&allocation).Error; err != nil { t.Fatal(err) }
	if allocation.GroupID != groupID {
		t.Fatalf("allocation group ID=%d want canonical group %d", allocation.GroupID, groupID)
	}
}

func TestStageGMigrationUsesAccountGroupInsteadOfUnmappedAccountInboundProjection(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const (
		ownerID = 1
		resellerID = 2
		groupID = 9101
		tenGiB = int64(10 * 1024 * 1024 * 1024)
	)
	for _, user := range []model.User{
		{Id: ownerID, Username: "owner", IsSuperAdmin: true},
		{Id: resellerID, Username: "account-group-authority-reseller", IsReseller: true},
	} {
		if err := db.Create(&user).Error; err != nil { t.Fatal(err) }
	}
	for _, inbound := range []model.Inbound{
		{Id: 111, UserId: resellerID, Tag: "canonical-group-inbound", Port: 2111, Protocol: model.VLESS, Enable: true},
		{Id: 112, UserId: ownerID, Tag: "other-group-serving-projection", Port: 2112, Protocol: model.VLESS, Enable: true},
	} {
		if err := db.Create(&inbound).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&[]model.ClientGroup{{ID: groupID, Name: "canonical-account-group"}, {ID: 9202, Name: "projection-only-group"}}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&[]model.GroupInbound{{GroupID: groupID, InboundID: 111}, {GroupID: 9202, InboundID: 112}}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerProfile{UserId: resellerID, CreatedBy: ownerID, AllowanceBytes: 2 * tenGiB, SpentBytes: tenGiB}).Error; err != nil { t.Fatal(err) }
	account := model.Account{Id: 601, OwnerAdminID: resellerID, OwnerConfirmed: true, Email: "account-group-authority@example.test", Enable: true}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	// The authoritative membership is the canonical Group. The second
	// AccountInbound is intentionally a serving projection into another valid
	// Group and must not change the authoritative AccountGroup quota scope.
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: groupID}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&[]model.AccountInbound{
		{AccountId: account.Id, InboundId: 111},
		{AccountId: account.Id, InboundId: 112},
	}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerClient{Email: account.Email, UserId: resellerID, InboundId: 112, ChargedBytes: tenGiB}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&xray.ClientTraffic{Email: account.Email, InboundId: 112, AllTime: 1}).Error; err != nil { t.Fatal(err) }

	result, err := MigrateLegacyQuotasToStageG(db, StageGMigrationOptions{OperationKey: "stage-g-account-group-authority", ActorUserID: ownerID})
	if err != nil || result.MigratedQuotas != 1 || result.MigratedAllocations != 1 || len(result.Skipped) != 0 {
		t.Fatalf("AccountGroup must remain authoritative despite a different AccountInbound projection: result=%+v err=%v", result, err)
	}
	var allocation model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_id = ?", result.CreatedQuotaIDs[0], account.Id).First(&allocation).Error; err != nil { t.Fatal(err) }
	if allocation.GroupID != groupID {
		t.Fatalf("allocation used serving Inbound ID instead of AccountGroup ID: got=%d want=%d", allocation.GroupID, groupID)
	}
	var count int64
	if err := db.Model(&model.QuotaGroupScope{}).Where("quota_id = ? AND group_id = ?", result.CreatedQuotaIDs[0], groupID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("expected exactly one canonical quota group scope: count=%d err=%v", count, err)
	}
}

func TestStageGMigrationFailsClosedWhenOwnedInboundHasNoGroupInboundMapping(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const (
		ownerID = 1
		resellerID = 2
		groupID = 9301
		inboundID = 131
		tenGiB = int64(10 * 1024 * 1024 * 1024)
	)
	for _, user := range []model.User{
		{Id: ownerID, Username: "owner", IsSuperAdmin: true},
		{Id: resellerID, Username: "unmapped-inbound-reseller", IsReseller: true},
	} {
		if err := db.Create(&user).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.ClientGroup{ID: groupID, Name: "valid-account-group"}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.Inbound{Id: inboundID, UserId: resellerID, Tag: "missing-group-link", Port: 2131, Protocol: model.VLESS, Enable: true}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerProfile{UserId: resellerID, CreatedBy: ownerID, AllowanceBytes: 2 * tenGiB, SpentBytes: tenGiB}).Error; err != nil { t.Fatal(err) }
	account := model.Account{Id: 931, OwnerAdminID: resellerID, OwnerConfirmed: true, Email: "missing-group-link@example.test"}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: groupID}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerClient{Email: account.Email, UserId: resellerID, InboundId: inboundID, ChargedBytes: tenGiB}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&xray.ClientTraffic{Email: account.Email, InboundId: inboundID, AllTime: 1}).Error; err != nil { t.Fatal(err) }

	result, err := MigrateLegacyQuotasToStageG(db, StageGMigrationOptions{OperationKey: "stage-g-missing-groupinbound", ActorUserID: ownerID})
	if err != nil { t.Fatalf("missing GroupInbound should be reported as a fail-closed skip: %v", err) }
	if result.MigratedQuotas != 0 || len(result.Skipped) != 1 || !strings.Contains(result.Skipped[0].Reason, "no canonical group mapping") {
		t.Fatalf("expected no migration for an owned inbound without GroupInbound: %+v", result)
	}
	var count int64
	if err := db.Model(&model.Quota{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("unmapped owned inbound must not create quota: count=%d err=%v", count, err)
	}
}

func TestStageGInboundGroupMapRejectsInboundAssignedToMultipleGroups(t *testing.T) {
	db := openStagesEFGTestDB(t)
	for _, link := range []model.GroupInbound{
		{GroupID: 9201, InboundID: 121},
		{GroupID: 9202, InboundID: 121},
	} {
		if err := db.Create(&link).Error; err != nil { t.Fatal(err) }
	}
	if _, err := loadStageGInboundGroupMap(db); err == nil || !strings.Contains(err.Error(), "belongs to multiple groups") {
		t.Fatalf("ambiguous inbound/group mapping must fail closed, got %v", err)
	}
}

func TestStageGMigrationIdempotentSkipsAmbiguousAndRollback(t *testing.T) {
	db := openStagesEFGTestDB(t)

	// Reseller 1: provable 10 GiB allowance, 2 GiB spent -> 8 GiB remaining.
	// Reseller 2: unlimited (must be skipped, no auto-grant).
	for _, u := range []model.User{
		{Id: 1, Username: "owner", IsSuperAdmin: true},
		{Id: 2, Username: "res-provable", IsReseller: true},
		{Id: 3, Username: "res-unlimited", IsReseller: true},
	} {
		if err := db.Create(&u).Error; err != nil {
			t.Fatal(err)
		}
	}
	const twoGiB = int64(2) * 1024 * 1024 * 1024
	const tenGiB = int64(10) * 1024 * 1024 * 1024
	for _, p := range []model.ResellerProfile{
		{UserId: 2, AllowanceBytes: tenGiB, Unlimited: false, CreatedBy: 1},
		{UserId: 3, AllowanceBytes: 0, Unlimited: true, CreatedBy: 1},
	} {
		if err := db.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
	}
	acc := model.Account{Id: 50, Email: "res2-client@example.test"}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerClient{UserId: 2, Email: "RES2-CLIENT@EXAMPLE.TEST"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 1, UserId: 2, Tag: "reseller-group", Port: 20001, Protocol: model.VLESS, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageGTestInboundGroupMapping(t, db, 1, 2)
	if err := db.Create(&xray.ClientTraffic{Email: acc.Email, InboundId: 1, AllTime: twoGiB, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}

	// DryRun makes zero changes.
	dryRes, err := migrateStageGForTest(t, db, StageGMigrationOptions{OperationKey: "mig_v113", ActorUserID: 1, DryRun: true})
	if err != nil || dryRes.MigratedQuotas != 1 || len(dryRes.Skipped) != 1 {
		t.Fatalf("unexpected dry-run result: %+v err=%v", dryRes, err)
	}
	var qCount int64
	_ = db.Model(&model.Quota{}).Count(&qCount).Error
	if qCount != 0 {
		t.Fatalf("dry-run must not write quotas, got %d", qCount)
	}

	// Real migration.
	res, err := migrateStageGForTest(t, db, StageGMigrationOptions{OperationKey: "mig_v113", ActorUserID: 1})
	if err != nil || res.MigratedQuotas != 1 || res.MigratedLots != 1 || len(res.Skipped) != 1 {
		t.Fatalf("unexpected migration result: %+v err=%v", res, err)
	}
	var lot model.QuotaCreditLot
	if err := db.First(&lot, res.CreatedLotIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	if lot.GrantedBytes != tenGiB || lot.ConsumedBytes != twoGiB || lot.AvailableBytes != (tenGiB-twoGiB) {
		t.Fatalf("unexpected migrated lot balances: %+v", lot)
	}
	var migratedQuota model.Quota
	if err := db.First(&migratedQuota, res.CreatedQuotaIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	if migratedQuota.MaxClients != 0 {
		t.Fatalf("legacy prepaid balance must not inherit an artificial client-count cap; available credit is the limit, got %+v", migratedQuota)
	}
	var placeholderAllocations int64
	if err := db.Model(&model.QuotaAllocation{}).Where("quota_id = ? AND account_id = ? AND assigned_bytes = 0 AND state = ?", migratedQuota.Id, acc.Id, model.QuotaAllocationActive).Count(&placeholderAllocations).Error; err != nil {
		t.Fatal(err)
	}
	if placeholderAllocations != 1 {
		t.Fatalf("zero-charged legacy client must retain one active client slot, got %d", placeholderAllocations)
	}

	// Re-running same OperationKey is idempotent (no duplicate migration).
	replay, err := migrateStageGForTest(t, db, StageGMigrationOptions{OperationKey: "mig_v113", ActorUserID: 1})
	if err != nil || !replay.AlreadyApplied {
		t.Fatalf("expected AlreadyApplied=true on replay, got %+v err=%v", replay, err)
	}

	// A foreign key that matches the old SQL LIKE pattern through '_' wildcards
	// must still be treated as post-migration activity and block rollback.
	foreignEntry := model.QuotaLedgerEntry{
		IdempotencyKey: "migXv113:foreign", OwnerUserID: 1, QuotaID: res.CreatedQuotaIDs[0],
		EntryType: "adjustment", DeltaBytes: 0, MetadataJSON: "{}", CreatedAt: time.Now().Unix(),
	}
	if err := db.Create(&foreignEntry).Error; err != nil {
		t.Fatalf("insert foreign ledger entry: %v", err)
	}
	if err := RollbackStageGMigration(db, "mig_v113"); err == nil {
		t.Fatal("rollback must reject a foreign ledger key that only matches a LIKE wildcard pattern")
	}
	if err := db.Exec("DELETE FROM quota_ledger_entries WHERE id = ?", foreignEntry.Id).Error; err != nil {
		t.Fatalf("remove test-only foreign ledger entry: %v", err)
	}

	// Rollback closes migrated quotas, zeroes lots, and appends immutable reversal ledger entries.
	if err := RollbackStageGMigration(db, "mig_v113"); err != nil {
		t.Fatalf("RollbackStageGMigration failed: %v", err)
	}
	if err := db.First(&lot, res.CreatedLotIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != 0 || lot.ReservedBytes != 0 || lot.ConsumedBytes != twoGiB ||
		lot.RevokedBytes != tenGiB-twoGiB {
		t.Fatalf("rollback must preserve historical consumption and revoke the remainder: %+v", lot)
	}
	var reversalCountBefore int64
	if err := db.Model(&model.QuotaLedgerEntry{}).
		Where("idempotency_key LIKE ?", "mig_v113:rollback:%").Count(&reversalCountBefore).Error; err != nil {
		t.Fatal(err)
	}
	if err := RollbackStageGMigration(db, "mig_v113"); err != nil {
		t.Fatalf("repeated RollbackStageGMigration must be idempotent: %v", err)
	}
	var reversalCountAfter int64
	if err := db.Model(&model.QuotaLedgerEntry{}).
		Where("idempotency_key LIKE ?", "mig_v113:rollback:%").Count(&reversalCountAfter).Error; err != nil {
		t.Fatal(err)
	}
	if reversalCountAfter != reversalCountBefore {
		t.Fatalf("repeated rollback created extra reversals: before=%d after=%d", reversalCountBefore, reversalCountAfter)
	}
	var qt model.Quota
	if err := db.First(&qt, res.CreatedQuotaIDs[0]).Error; err != nil || qt.State != model.QuotaStateClosed {
		t.Fatalf("expected closed quota after rollback, got %+v err=%v", qt, err)
	}
	dash, err := GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash.Quotas) != 1 || !dash.Quotas[0].AccountingBalanced || dash.Quotas[0].TotalBalanceBytes != 0 {
		t.Fatalf("expected balanced zeroed quota after rollback, got %+v err=%v", dash, err)
	}
	var prof model.ResellerProfile
	if err := db.Where("user_id = ?", 2).First(&prof).Error; err != nil || prof.AllowanceBytes != tenGiB {
		t.Fatalf("legacy ResellerProfile must be preserved after rollback: %+v err=%v", prof, err)
	}
}

func TestStageEMtprotoPeekAndTxAtomicRollbackAndNoDoubleCount(t *testing.T) {
	db := openStagesEFGTestDB(t)
	ensureStageGTestInboundGroupMapping(t, db, 15, 1)
	now := time.Now().Unix()

	acc := model.Account{Id: 101, Email: "mtp@example.test"}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	createStageETestAccountGroupMembership(t, db, acc.Id, 1_000_015)
	qt := model.Quota{Id: 201, OwnerUserID: 1, Name: "MTProto Pool", GroupID: 1_000_015, State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	alloc := model.QuotaAllocation{
		Id: 301, QuotaID: qt.Id, AccountID: acc.Id, AccountEmail: acc.Email, GroupID: 1_000_015,
		AssignedBytes: 10000, State: model.QuotaAllocationActive, CreatedAt: now,
	}
	if err := db.Create(&alloc).Error; err != nil {
		t.Fatal(err)
	}
	mtpLot := model.QuotaCreditLot{LotKey:"mtp-pool-lot",QuotaID:qt.Id,OwnerUserID:qt.OwnerUserID,GrantedBytes:10000,AvailableBytes:0,State:model.QuotaLotAvailable,CreatedAt:now}
	if err := db.Create(&mtpLot).Error; err != nil { t.Fatal(err) }
	seedQuotaAllocationSourceForTest(t,db,alloc,mtpLot)

	// Peek does NOT advance the checkpoint in SQLite.
	du, dd, ok := PeekMtprotoCounterDelta(db, "15/mtp@example.test", 1000, 2000)
	if !ok || du != 1000 || dd != 2000 {
		t.Fatalf("peek1: got (%d,%d,%v) want (1000,2000,true)", du, dd, ok)
	}

	ensureStageEInboundGroupMapping(t, db, 15)

	// Simulate crash/rollback inside AddTraffic transaction after checkpoint write.
	_ = db.Transaction(func(tx *gorm.DB) error {
		cdu, cdd, cok, err := RecordMtprotoCounterCheckpointTx(tx, "15/mtp@example.test", 1000, 2000)
		if err != nil || !cok || cdu != 1000 || cdd != 2000 {
			t.Fatalf("tx checkpoint: got (%d,%d,%v,%v)", cdu, cdd, cok, err)
		}
		if err := RecordCoreQuotaLedgerTx(tx, "", []*xray.ClientTraffic{{
			Email: acc.Email, InboundId: 15, Up: cdu, Down: cdd,
		}}); err != nil {
			t.Fatalf("ledger tx: %v", err)
		}
		return gorm.ErrInvalidTransaction // force rollback
	})

	// Next tick MUST still see full (1000, 2000) delta because tx rolled back!
	du2, dd2, ok2 := PeekMtprotoCounterDelta(db, "15/mtp@example.test", 1000, 2000)
	if !ok2 || du2 != 1000 || dd2 != 2000 {
		t.Fatalf("after rollback peek: got (%d,%d,%v) want (1000,2000,true)", du2, dd2, ok2)
	}

	// Now commit atomically.
	if err := db.Transaction(func(tx *gorm.DB) error {
		cdu, cdd, cok, err := RecordMtprotoCounterCheckpointTx(tx, "15/mtp@example.test", 1000, 2000)
		if err != nil || !cok || cdu != 1000 || cdd != 2000 {
			t.Fatalf("commit checkpoint: got (%d,%d,%v,%v)", cdu, cdd, cok, err)
		}
		return RecordCoreQuotaLedgerTx(tx, "", []*xray.ClientTraffic{{
			Email: acc.Email, InboundId: 15, Up: cdu, Down: cdd,
		}})
	}); err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	// Panel restart with same counters -> (0, 0) delta, no double counting.
	du3, dd3, ok3 := PeekMtprotoCounterDelta(db, "15/mtp@example.test", 1000, 2000)
	if !ok3 || du3 != 0 || dd3 != 0 {
		t.Fatalf("after commit peek: got (%d,%d,%v) want (0,0,true)", du3, dd3, ok3)
	}

	// Independent up reset (1000 -> 200) while down advances (2000 -> 2500).
	if err := db.Transaction(func(tx *gorm.DB) error {
		cdu, cdd, cok, err := RecordMtprotoCounterCheckpointTx(tx, "15/mtp@example.test", 200, 2500)
		if err != nil || !cok || cdu != 200 || cdd != 500 {
			t.Fatalf("independent reset: got (%d,%d,%v,%v) want (200,500,true,nil)", cdu, cdd, cok, err)
		}
		return RecordCoreQuotaLedgerTx(tx, "", []*xray.ClientTraffic{{
			Email: acc.Email, InboundId: 15, Up: cdu, Down: cdd,
		}})
	}); err != nil {
		t.Fatalf("independent reset tx: %v", err)
	}

	var gotAlloc model.QuotaAllocation
	if err := db.First(&gotAlloc, alloc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAlloc.ConsumedBytes != 3700 {
		t.Fatalf("expected ConsumedBytes=3700, got %d", gotAlloc.ConsumedBytes)
	}
}

func TestStageGMigrationHardenedEdgeCases(t *testing.T) {
	// Case 1: Missing client_traffics table -> must skip, never assume spentBytes=0.
	dbMissing := openStagesEFGTestDB(t)
	if err := dbMissing.Create(&model.User{Id: 1, Username: "owner", IsSuperAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := dbMissing.Create(&model.User{Id: 2, Username: "res-missing-tbl", IsReseller: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := dbMissing.Create(&model.ResellerProfile{UserId: 2, AllowanceBytes: 10000, CreatedBy: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := dbMissing.Migrator().DropTable(&xray.ClientTraffic{}); err != nil {
		t.Fatal(err)
	}
	resMissing, err := migrateStageGForTest(t, dbMissing, StageGMigrationOptions{OperationKey: "mig-missing", ActorUserID: 1})
	if err != nil {
		t.Fatalf("MigrateLegacyQuotasToStageG missing table err: %v", err)
	}
	if resMissing.MigratedQuotas != 0 || len(resMissing.Skipped) != 1 {
		t.Fatalf("expected 0 migrated and 1 skipped when client_traffics missing, got %+v", resMissing)
	}

	// Case 2: SpentBytes > 0 with empty client_traffics, negative traffic, and over-allowance spent.
	db := openStagesEFGTestDB(t)
	for _, u := range []model.User{
		{Id: 1, Username: "owner", IsSuperAdmin: true},
		{Id: 10, Username: "res-prof-spent", IsReseller: true},
		{Id: 11, Username: "res-neg-traffic", IsReseller: true},
		{Id: 12, Username: "res-over-spent", IsReseller: true},
	} {
		if err := db.Create(&u).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []model.ResellerProfile{
		{UserId: 10, AllowanceBytes: 10000, SpentBytes: 4000, CreatedBy: 1},
		{UserId: 11, AllowanceBytes: 10000, SpentBytes: 0, CreatedBy: 1},
		{UserId: 12, AllowanceBytes: 5000, SpentBytes: 6000, CreatedBy: 1},
	} {
		if err := db.Create(&p).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AutoMigrate(&model.Inbound{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 99, UserId: 10, Tag: "in-99", Port: 20099, Protocol: model.VLESS, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageGTestInboundGroupMapping(t, db, 99, 10)
	if err := db.Create(&model.ResellerClient{UserId: 11, Email: "neg@example.test"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: "neg@example.test", InboundId: 1, Up: -100, Down: 50}).Error; err != nil {
		t.Fatal(err)
	}

	res, err := migrateStageGForTest(t, db, StageGMigrationOptions{OperationKey: "mig-edge", ActorUserID: 1})
	if err != nil {
		t.Fatalf("MigrateLegacyQuotasToStageG edge err: %v", err)
	}
	if res.MigratedQuotas != 1 || len(res.Skipped) != 2 {
		t.Fatalf("expected 1 migrated (res-prof-spent) and 2 skipped, got %+v", res)
	}
	var lot model.QuotaCreditLot
	if err := db.First(&lot, res.CreatedLotIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	if lot.ConsumedBytes != 4000 || lot.AvailableBytes != 6000 {
		t.Fatalf("expected ResellerProfile.SpentBytes=4000 preserved, got %+v", lot)
	}
}

func TestStageEXrayPeekAndTxAtomicRollbackAndRestart(t *testing.T) {
	db := openStagesEFGTestDB(t)
	ensureStageGTestInboundGroupMapping(t, db, 8, 1)
	now := time.Now().Unix()

	acc := model.Account{Id: 102, Email: "vless-cp@example.test"}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	createStageETestAccountGroupMembership(t, db, acc.Id, 1_000_008)
	qt := model.Quota{Id: 202, OwnerUserID: 1, Name: "Xray Pool", GroupID: 1_000_008, State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	alloc := model.QuotaAllocation{
		Id: 302, QuotaID: qt.Id, AccountID: acc.Id, AccountEmail: acc.Email, GroupID: 1_000_008,
		AssignedBytes: 20000, State: model.QuotaAllocationActive, CreatedAt: now,
	}
	if err := db.Create(&alloc).Error; err != nil {
		t.Fatal(err)
	}
	xrayLot := model.QuotaCreditLot{LotKey:"xray-pool-lot",QuotaID:qt.Id,OwnerUserID:qt.OwnerUserID,GrantedBytes:20000,AvailableBytes:0,State:model.QuotaLotAvailable,CreatedAt:now}
	if err := db.Create(&xrayLot).Error; err != nil { t.Fatal(err) }
	seedQuotaAllocationSourceForTest(t,db,alloc,xrayLot)

	streamKey := "xray:client:" + acc.Email
	// 1. Peek does NOT advance checkpoint in SQLite.
	du1, dd1, ok1 := PeekXrayCounterDelta(db, streamKey, 1000, 2000)
	if !ok1 || du1 != 1000 || dd1 != 2000 {
		t.Fatalf("peek1: got (%d,%d,%v) want (1000,2000,true)", du1, dd1, ok1)
	}

	ensureStageEInboundGroupMapping(t, db, 8)

	// 2. Simulate crash/rollback between GetTraffic(false) and AddTraffic commit.
	_ = db.Transaction(func(tx *gorm.DB) error {
		cdu, cdd, seq, cok, err := RecordXrayCounterCheckpointTx(tx, streamKey, 1000, 2000)
		if err != nil || !cok || seq != 1 || cdu != 1000 || cdd != 2000 {
			t.Fatalf("tx checkpoint: got (%d,%d,%d,%v,%v)", cdu, cdd, seq, cok, err)
		}
		if err := RecordCoreQuotaLedgerTx(tx, "", []*xray.ClientTraffic{{
			Email: acc.Email, InboundId: 8, Up: cdu, Down: cdd,
			CheckpointSource: "xray", CheckpointStreamKey: streamKey, CheckpointSequence: seq,
		}}); err != nil {
			t.Fatalf("ledger tx: %v", err)
		}
		return gorm.ErrInvalidTransaction
	})

	// Next tick MUST still see full (1000, 2000) because tx rolled back!
	du2, dd2, ok2 := PeekXrayCounterDelta(db, streamKey, 1000, 2000)
	if !ok2 || du2 != 1000 || dd2 != 2000 {
		t.Fatalf("after rollback peek: got (%d,%d,%v) want (1000,2000,true)", du2, dd2, ok2)
	}

	// 3. Commit atomically -> seq=1, ConsumedBytes=3000.
	if err := db.Transaction(func(tx *gorm.DB) error {
		cdu, cdd, seq, cok, err := RecordXrayCounterCheckpointTx(tx, streamKey, 1000, 2000)
		if err != nil || !cok || seq != 1 || cdu != 1000 || cdd != 2000 {
			t.Fatalf("commit checkpoint: got (%d,%d,%d,%v,%v)", cdu, cdd, seq, cok, err)
		}
		return RecordCoreQuotaLedgerTx(tx, "", []*xray.ClientTraffic{{
			Email: acc.Email, InboundId: 8, Up: cdu, Down: cdd,
			CheckpointSource: "xray", CheckpointStreamKey: streamKey, CheckpointSequence: seq,
		}})
	}); err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	// 4. Panel restart while Xray stays up with same cumulative (1000, 2000) -> (0, 0).
	du3, dd3, ok3 := PeekXrayCounterDelta(db, streamKey, 1000, 2000)
	if !ok3 || du3 != 0 || dd3 != 0 {
		t.Fatalf("after commit peek: got (%d,%d,%v) want (0,0,true)", du3, dd3, ok3)
	}

	// 5. Xray core restarts and resets counters to (150, 250) -> seq=2, delta=(150, 250).
	if err := db.Transaction(func(tx *gorm.DB) error {
		cdu, cdd, seq, cok, err := RecordXrayCounterCheckpointTx(tx, streamKey, 150, 250)
		if err != nil || !cok || seq != 2 || cdu != 150 || cdd != 250 {
			t.Fatalf("core restart checkpoint: got (%d,%d,%d,%v,%v)", cdu, cdd, seq, cok, err)
		}
		return RecordCoreQuotaLedgerTx(tx, "", []*xray.ClientTraffic{{
			Email: acc.Email, InboundId: 8, Up: cdu, Down: cdd,
			CheckpointSource: "xray", CheckpointStreamKey: streamKey, CheckpointSequence: seq,
		}})
	}); err != nil {
		t.Fatalf("core restart tx: %v", err)
	}

	var gotAlloc model.QuotaAllocation
	if err := db.First(&gotAlloc, alloc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAlloc.ConsumedBytes != 3400 {
		t.Fatalf("expected ConsumedBytes=3400, got %d", gotAlloc.ConsumedBytes)
	}
}

func TestStageGBackupRestoreUpgradeAndLegacyPreservation(t *testing.T) {
	dir := t.TempDir()
	livePath := filepath.Join(dir, "live.db")
	bakPath := filepath.Join(dir, "backup.db")

	db, err := gorm.Open(sqlite.Open(livePath+"?_journal_mode=WAL&_busy_timeout=10000"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open live sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(
		&model.User{},
		&model.Setting{},
		&model.Inbound{},
		&model.ClientGroup{},
		&model.GroupInbound{},
		&model.AccountInbound{},
		&model.AccountGroup{},
		&model.ResellerProfile{},
		&model.ResellerClient{},
		&model.Account{},
		&xray.ClientTraffic{},
		&model.Quota{},
		&model.QuotaGroupScope{},
		&model.QuotaCreditLot{},
		&model.QuotaAllocation{},
		&model.QuotaAllocationSource{},
		&model.QuotaOperation{},
		&model.QuotaLedgerEntry{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	// Seed legacy users, settings, inbound, and reseller profile.
	if err := db.Create(&model.User{Id: 1, Username: "admin", IsSuperAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.User{Id: 2, Username: "reseller1", IsReseller: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Id: 1, Key: "webPort", Value: "2053"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerProfile{UserId: 2, AllowanceBytes: 50000, SpentBytes: 12000, CreatedBy: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Account{Id: 1, Email: "legacy-keep@example.test"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerClient{UserId: 2, Email: "legacy-keep@example.test"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 1, UserId: 2, Tag: "legacy-group", Port: 20001, Protocol: model.VLESS, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientGroup{ID: 901, Name: "legacy-canonical-group"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.GroupInbound{GroupID: 901, InboundID: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: 1, GroupID: 901}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&xray.ClientTraffic{Email: "legacy-keep@example.test", InboundId: 1, Up: 6000, Down: 6000, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}

	// Ensure the canonical group mapping is part of the backup.
	ensureStageGTestGroupMappings(t, db)
	// Create consistent SQLite backup before migration.
	if err := db.Exec("VACUUM INTO ?", bakPath).Error; err != nil {
		t.Fatalf("VACUUM INTO backup: %v", err)
	}

	// Run DryRun + Migration on live DB.
	res, err := migrateStageGForTest(t, db, StageGMigrationOptions{OperationKey: "mig-backup-test", ActorUserID: 1})
	if err != nil || res.MigratedQuotas != 1 {
		t.Fatalf("migration failed: %+v err=%v", res, err)
	}
	dash, err := GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, true, 20)
	if err != nil || len(dash.Quotas) != 1 || !dash.Quotas[0].AccountingBalanced || dash.Quotas[0].InvariantDeltaBytes != 0 {
		t.Fatalf("expected balanced dashboard after migration: %+v err=%v", dash, err)
	}

	// Open restored backup DB and verify zero quota rows + intact legacy settings/accounts.
	restoredDB, err := gorm.Open(sqlite.Open(bakPath+"?_busy_timeout=10000"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open restored backup: %v", err)
	}
	if sqlDB, err := restoredDB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	var qCount int64
	_ = restoredDB.Model(&model.Quota{}).Count(&qCount).Error
	if qCount != 0 {
		t.Fatalf("expected 0 quotas in pre-migration backup, got %d", qCount)
	}
	var setting model.Setting
	if err := restoredDB.Where("key = ?", "webPort").First(&setting).Error; err != nil || setting.Value != "2053" {
		t.Fatalf("legacy setting lost in backup: %+v err=%v", setting, err)
	}
	var acc model.Account
	if err := restoredDB.Where("email = ?", "legacy-keep@example.test").First(&acc).Error; err != nil {
		t.Fatalf("legacy account lost in backup: %v", err)
	}

	// Re-running migration on restored backup produces identical balanced quota.
	res2, err := migrateStageGForTest(t, restoredDB, StageGMigrationOptions{OperationKey: "mig-backup-test", ActorUserID: 1})
	if err != nil || res2.MigratedQuotas != 1 {
		t.Fatalf("re-migration on restored backup failed: %+v err=%v", res2, err)
	}
	dash2, err := GetQuotaDashboard(restoredDB, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash2.Quotas) != 1 || !dash2.Quotas[0].AccountingBalanced || dash2.Quotas[0].TotalBalanceBytes != 38000 {
		t.Fatalf("expected balanced 38000 balance after restore+migration: %+v err=%v", dash2, err)
	}
}

func TestStageGMigrationPreservesActiveClientChargedBytesAndHistory(t *testing.T) {
	db := openStagesEFGTestDB(t)
	if err := db.AutoMigrate(&model.Setting{}, &model.Inbound{}); err != nil {
		t.Fatalf("automigrate setting/inbound: %v", err)
	}
	const giB = int64(1) << 30
	if err := db.Create(&model.User{Id: 1, Username: "admin", IsSuperAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.User{Id: 2, Username: "reseller-active", IsReseller: true}).Error; err != nil {
		t.Fatal(err)
	}
	// 100 GiB allowance, 25 GiB spent (20 GiB active client + 5 GiB deleted history), active client used 3 GiB.
	if err := db.Create(&model.ResellerProfile{
		UserId: 2, AllowanceBytes: 100 * giB, SpentBytes: 25 * giB, CreatedBy: 1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 1, UserId: 2, Tag: "active-group", Port: 20001, Protocol: model.VLESS, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageGTestInboundGroupMapping(t, db, 1, 2)
	if err := db.Create(&model.Account{Id: 10, Email: "active@example.test", OwnerAdminID: 2}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountInbound{AccountId: 10, InboundId: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: 10, GroupID: 1_000_001}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerClient{
		UserId: 2, Email: "active@example.test", ChargedBytes: 20 * giB,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{
		Email: "active@example.test", InboundId: 1, Up: 1 * giB, Down: 2 * giB, AllTime: 3 * giB, Enable: true,
	}).Error; err != nil {
		t.Fatal(err)
	}

	res, err := migrateStageGForTest(t, db, StageGMigrationOptions{OperationKey: "mig-active-preserve", ActorUserID: 1})
	if err != nil || res.MigratedQuotas != 1 {
		t.Fatalf("migration failed: %+v err=%v", res, err)
	}

	var alloc model.QuotaAllocation
	if err := db.Where("LOWER(account_email) = ?", "active@example.test").First(&alloc).Error; err != nil {
		t.Fatalf("expected active QuotaAllocation: %v", err)
	}
	if alloc.AssignedBytes != 20*giB || alloc.ConsumedBytes != 3*giB {
		t.Fatalf("unexpected allocation: assigned=%d consumed=%d", alloc.AssignedBytes, alloc.ConsumedBytes)
	}
	var source model.QuotaAllocationSource
	if err := db.Where("allocation_id = ? AND credit_lot_id = ?", alloc.Id, res.CreatedLotIDs[0]).First(&source).Error; err != nil {
		t.Fatalf("expected exact migrated allocation source slice: %v", err)
	}
	if source.AssignedBytes != 20*giB || source.ConsumedBytes != 3*giB || source.ReturnedBytes != 0 {
		t.Fatalf("unexpected migrated source slice: %+v", source)
	}

	dash, err := GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash.Quotas) != 1 {
		t.Fatalf("dashboard error: %+v err=%v", dash, err)
	}
	q := dash.Quotas[0]
	if q.UnallocatedBalanceBytes != 75*giB || q.ClientRealRemainingBytes != 17*giB || q.TotalBalanceBytes != 92*giB || !q.AccountingBalanced {
		t.Fatalf("unexpected dashboard balance: unalloc=%d clientRem=%d total=%d balanced=%v",
			q.UnallocatedBalanceBytes, q.ClientRealRemainingBytes, q.TotalBalanceBytes, q.AccountingBalanced)
	}

	if err := RollbackStageGMigration(db, "mig-active-preserve"); err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	var allocCount int64
	if err := db.Model(&model.QuotaAllocation{}).Where("quota_id = ?", alloc.QuotaID).Count(&allocCount).Error; err != nil {
		t.Fatal(err)
	}
	if allocCount != 0 {
		t.Fatalf("expected 0 allocations after rollback, got %d", allocCount)
	}
	var sourceCount int64
	if err := db.Model(&model.QuotaAllocationSource{}).Where("allocation_id = ?", alloc.Id).Count(&sourceCount).Error; err != nil {
		t.Fatal(err)
	}
	if sourceCount != 0 {
		t.Fatalf("expected source slices removed with rolled-back allocations, got %d", sourceCount)
	}
}

func TestMultiInboundSameQuotaReuseAndNoPrematureRefund(t *testing.T) {
	db := openStagesEFGTestDB(t)
	if err := db.AutoMigrate(&model.Inbound{}, &model.AccountInbound{}, &model.ClientGroup{}, &model.GroupInbound{}, &model.AccountGroup{}); err != nil {
		t.Fatalf("automigrate group and inbound membership: %v", err)
	}
	const giB = int64(1) << 30
	now := time.Now().Unix()

	owner := model.User{Id: 20, Username: "multi-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	qt := model.Quota{
		Id: 201, OwnerUserID: owner.Id, Name: "MultiInboundQuota", GroupID: 1200,
		MaxClients: 1, State: model.QuotaStateActive, CreatedAt: now,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 101, UserId: owner.Id, Tag: "in-101", Port: 20101, Protocol: model.VLESS, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 102, UserId: owner.Id, Tag: "in-102", Port: 20102, Protocol: model.VLESS, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientGroup{ID: 1200, Name: "multi-inbound"}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&[]model.GroupInbound{{GroupID: 1200, InboundID: 101}, {GroupID: 1200, InboundID: 102}}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaGroupScope{QuotaID: qt.Id, GroupID: 1200}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaCreditLot{
		LotKey: "lot-201", QuotaID: qt.Id, OwnerUserID: owner.Id,
		GrantedBytes: 10 * giB, AvailableBytes: 10 * giB, State: model.QuotaLotAvailable, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "grant-201", OwnerUserID: owner.Id, QuotaID: qt.Id,
		EntryType: "grant", DeltaBytes: 10 * giB, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	acc := model.Account{Id: 301, Email: "multi@test", OwnerAdminID: owner.Id, Enable: true}
	if err := db.Create(&acc).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountGroup{AccountID: acc.Id, GroupID: 1200}).Error; err != nil { t.Fatal(err) }

	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := EnforceQuotaClientCreateForGroupTx(tx, owner.Id, 1200, []model.Client{{Email: "multi@test", TotalGB: 4 * giB, Enable: true}}, "c1"); err != nil {
			return err
		}
		return tx.Create(&model.AccountInbound{AccountId: acc.Id, InboundId: 101}).Error
	}); err != nil {
		t.Fatalf("first inbound create failed: %v", err)
	}

	// Second inbound in the same quota must reuse the existing allocation without double-charging or hitting MaxClients=1.
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := EnforceQuotaClientCreateForGroupTx(tx, owner.Id, 1200, []model.Client{{Email: "multi@test", TotalGB: 4 * giB, Enable: true}}, "c2"); err != nil {
			return err
		}
		return tx.Create(&model.AccountInbound{AccountId: acc.Id, InboundId: 102}).Error
	}); err != nil {
		t.Fatalf("second inbound create in same quota failed: %v", err)
	}

	var lot model.QuotaCreditLot
	if err := db.Where("quota_id = ?", qt.Id).First(&lot).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != 6*giB {
		t.Fatalf("expected 6 GiB unallocated (no double charge), got %d", lot.AvailableBytes)
	}

	// Deleting inbound 101 while inbound 102 remains in the same quota must NOT refund yet.
	var r1 int64
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("account_id = ? AND inbound_id = ?", acc.Id, 101).Delete(&model.AccountInbound{}).Error; err != nil {
			return err
		}
		var err error
		r1, err = RefundQuotaClientByEmailTx(tx, 1200, "multi@test", "client_deleted", "del-101")
		return err
	}); err != nil || r1 != 0 {
		t.Fatalf("expected 0 premature refund while inbound 102 active, got %d err=%v", r1, err)
	}

	// Even after both technical inbound projections are gone, the commercial
	// account/group membership keeps the allocation. Refund only when that group
	// membership itself is removed.
	var r2 int64
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("account_id = ? AND inbound_id = ?", acc.Id, 102).Delete(&model.AccountInbound{}).Error; err != nil { return err }
		var err error
		r2, err = RefundQuotaClientByEmailTx(tx, 1200, "multi@test", "client_deleted", "del-102")
		return err
	}); err != nil || r2 != 0 { t.Fatalf("group membership must retain allocation until explicitly removed, got %d err=%v", r2, err) }
	if err := db.Where("account_id = ? AND group_id = ?", acc.Id, 1200).Delete(&model.AccountGroup{}).Error; err != nil { t.Fatal(err) }
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		r2, err = RefundQuotaClientByEmailTx(tx, 1200, "multi@test", "client_deleted", "del-group")
		return err
	}); err != nil || r2 != 4*giB { t.Fatalf("expected 4 GiB refund when group membership is removed, got %d err=%v", r2, err) }
}

func TestRecordCoreQuotaLedgerNoOverdrawOnLastAllocation(t *testing.T) {
	db := openStagesEFGTestDB(t)
	if err := db.AutoMigrate(&model.Inbound{}); err != nil {
		t.Fatalf("automigrate Inbound: %v", err)
	}
	const giB = int64(1) << 30
	now := time.Now().Unix()

	owner := model.User{Id: 30, Username: "over-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	qt := model.Quota{
		Id: 301, OwnerUserID: owner.Id, Name: "OverQuota", GroupID: 1_000_150,
		State: model.QuotaStateActive, CreatedAt: now,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 150, UserId: owner.Id, Tag: "in-150", Port: 20150, Protocol: model.VLESS, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageGTestInboundGroupMapping(t, db, 150, owner.Id)
	lot := model.QuotaCreditLot{
		LotKey: "lot-301", QuotaID: qt.Id, OwnerUserID: owner.Id,
		GrantedBytes: 1 * giB, AvailableBytes: 0, State: model.QuotaLotExhausted, CreatedAt: now,
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "grant-301", OwnerUserID: owner.Id, QuotaID: qt.Id, CreditLotID: lot.Id,
		EntryType: "grant", DeltaBytes: 1 * giB, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	acc := model.Account{Id: 401, Email: "over@test", OwnerAdminID: owner.Id, Enable: true}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	createStageETestAccountGroupMembership(t, db, acc.Id, 1_000_150)
	alloc := model.QuotaAllocation{
		QuotaID: qt.Id, AccountID: acc.Id, AccountEmail: acc.Email,
		AssignedBytes: 1 * giB, ConsumedBytes: 0, State: model.QuotaAllocationActive, CreatedAt: now,
	}
	if err := db.Create(&alloc).Error; err != nil {
		t.Fatal(err)
	}
	seedQuotaAllocationSourceForTest(t,db,alloc,lot)

	ensureStageEInboundGroupMapping(t, db, 150)

	if err := db.Transaction(func(tx *gorm.DB) error {
		du, dd, seq, ok, err := RecordXrayCounterCheckpointTx(tx, "xray:client:over@test", 2*giB, 0)
		if err != nil || !ok {
			return err
		}
		return RecordCoreQuotaLedgerTx(tx, "", []*xray.ClientTraffic{{
			Email: acc.Email, InboundId: 150, Up: du, Down: dd,
			CheckpointSource: "xray", CheckpointStreamKey: "xray:client:over@test", CheckpointSequence: seq,
		}})
	}); err != nil {
		t.Fatalf("RecordCoreQuotaLedgerTx failed: %v", err)
	}

	// Idle replay and simulated restart with 0 new bytes must NOT double-count overage.
	if du, dd, ok := PeekXrayCounterDelta(db, "xray:client:over@test", 2*giB, 0); !ok || du != 0 || dd != 0 {
		t.Fatalf("expected 0 delta on idle replay, got (%d,%d,%v)", du, dd, ok)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		du, dd, seq, ok, err := RecordXrayCounterCheckpointTx(tx, "xray:client:over@test", 0, 0)
		if err != nil || !ok {
			return err
		}
		if du+dd == 0 {
			return nil
		}
		return RecordCoreQuotaLedgerTx(tx, "", []*xray.ClientTraffic{{
			Email: acc.Email, InboundId: 150, Up: du, Down: dd,
			CheckpointSource: "xray", CheckpointStreamKey: "xray:client:over@test", CheckpointSequence: seq,
		}})
	}); err != nil {
		t.Fatalf("restart checkpoint tx failed: %v", err)
	}

	var gotAlloc model.QuotaAllocation
	if err := db.First(&gotAlloc, alloc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAlloc.ConsumedBytes != 1*giB {
		t.Fatalf("expected ConsumedBytes capped at 1 GiB (no overdraw), got %d", gotAlloc.ConsumedBytes)
	}

	var overageCount int64
	if err := db.Model(&model.QuotaLedgerEntry{}).
		Where("quota_id = ? AND entry_type = ? AND delta_bytes = 0", qt.Id, "usage_overage").
		Count(&overageCount).Error; err != nil {
		t.Fatal(err)
	}
	if overageCount != 1 {
		t.Fatalf("expected 1 usage_overage ledger entry, got %d", overageCount)
	}

	dash, err := GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash.Quotas) != 1 || !dash.Quotas[0].AccountingBalanced {
		t.Fatalf("expected balanced dashboard after capped overage, got %+v err=%v", dash, err)
	}
	if dash.Quotas[0].ConsumedBytes != 1*giB || dash.Quotas[0].OverageBytes != 1*giB {
		t.Fatalf("expected ConsumedBytes=1GiB and OverageBytes=1GiB, got consumed=%d overage=%d",
			dash.Quotas[0].ConsumedBytes, dash.Quotas[0].OverageBytes)
	}
}


func TestStageGMigrationApplyRequiresOperationKeyAtServiceBoundary(t *testing.T) {
	db := openStagesEFGTestDB(t)
	_, err := migrateStageGForTest(t, db, StageGMigrationOptions{
		ActorUserID: 1,
		DryRun:      false,
	})
	if err == nil {
		t.Fatal("expected Apply without OperationKey to be rejected")
	}
	var operations int64
	if err := db.Model(&model.QuotaOperation{}).Count(&operations).Error; err != nil {
		t.Fatal(err)
	}
	if operations != 0 {
		t.Fatalf("rejected Apply must not create quota operations, got %d", operations)
	}
}


func TestStageGMigrationRejectsReusedForeignPendingAndRolledBackOperationKeys(t *testing.T) {
	cases := []struct {
		name string
		op   model.QuotaOperation
	}{
		{
			name: "foreign operation type",
			op: model.QuotaOperation{
				OperationKey: "foreign-key", OperationType: "credit_transfer",
				State: model.QuotaOperationCompleted, ResultJSON: `{}`,
			},
		},
		{
			name: "pending operation",
			op: model.QuotaOperation{
				OperationKey: "pending-key", OperationType: stageGMigrationOperationType,
				State: model.QuotaOperationPending,
			},
		},
		{
			name: "rolled back operation",
			op: model.QuotaOperation{
				OperationKey: "rolled-back-key", OperationType: stageGMigrationOperationType,
				State: model.QuotaOperationFailed,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openStagesEFGTestDB(t)
			if err := db.Create(&tc.op).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := migrateStageGForTest(t, db, StageGMigrationOptions{
				OperationKey: tc.op.OperationKey, ActorUserID: 1,
			}); err == nil {
				t.Fatal("expected reused operation key to be rejected")
			}
			var count int64
			if err := db.Model(&model.Quota{}).Count(&count).Error; err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Fatalf("rejected operation key must not create quotas, got %d", count)
			}
		})
	}
}


func TestStageEExpiredAllocationIsUnmappedAndNeverDebited(t *testing.T) {
	db := openStagesEFGTestDB(t)
	ensureStageGTestInboundGroupMapping(t, db, 44, 1)
	now := time.Now().Unix()
	account := model.Account{Id: 801, Email: "expired-core@example.test"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{Id: 802, OwnerUserID: 1, Name: "expired-core", GroupID: 44, State: model.QuotaStateActive, CreatedAt: now - 100}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{
		Id: 803, QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: 44, AssignedBytes: 1000, ConsumedBytes: 100, State: model.QuotaAllocationActive,
		ExpiresAt: now - 1, CreatedAt: now - 100,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageEInboundGroupMapping(t, db, 44)

	if err := RecordCoreQuotaLedgerTx(db, "expired-core-source", []*xray.ClientTraffic{{
		Email: account.Email, InboundId: 44, Up: 200, Down: 300,
	}}); err != nil {
		t.Fatalf("RecordCoreQuotaLedgerTx: %v", err)
	}
	var got model.QuotaAllocation
	if err := db.First(&got, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.ConsumedBytes != 100 {
		t.Fatalf("expired allocation must not be debited: consumed=%d", got.ConsumedBytes)
	}
	var debits int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("quota_id = ? AND entry_type IN ?", quota.Id, []string{"usage_debit", "usage"}).Count(&debits).Error; err != nil {
		t.Fatal(err)
	}
	if debits != 0 {
		t.Fatalf("expired allocation created %d usage debits", debits)
	}
	var unmapped model.QuotaLedgerEntry
	if err := db.Where("quota_id = ? AND entry_type = ?", quota.Id, "usage_unmapped").First(&unmapped).Error; err != nil {
		t.Fatalf("expected auditable usage_unmapped entry: %v", err)
	}
	if !strings.Contains(unmapped.MetadataJSON, "allocation_expired") {
		t.Fatalf("unmapped reason must identify expiry, got %s", unmapped.MetadataJSON)
	}
}


func TestStageECoreQuotaDebitsOldestQuotaBeforeAllocationPriority(t *testing.T) {
	db := openStagesEFGTestDB(t)
	ensureStageGTestInboundGroupMapping(t, db, 45, 1)
	account := model.Account{Id: 901, Email: "quota-age-core@example.test"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	createStageETestAccountGroupMembership(t, db, account.Id, 1_000_045)
	older := model.Quota{Id: 902, OwnerUserID: 1, Name: "older", GroupID: 1_000_045, State: model.QuotaStateActive, CreatedAt: 100}
	newer := model.Quota{Id: 903, OwnerUserID: 1, Name: "newer", GroupID: 45, State: model.QuotaStateActive, CreatedAt: 200}
	for _, q := range []model.Quota{older, newer} {
		if err := db.Create(&q).Error; err != nil {
			t.Fatal(err)
		}
	}
	oldAlloc := model.QuotaAllocation{
		Id: 904, QuotaID: older.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: 1_000_045, Priority: 999, AssignedBytes: 1000, State: model.QuotaAllocationActive,
	}
	newAlloc := model.QuotaAllocation{
		Id: 905, QuotaID: newer.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: 45, Priority: -999, AssignedBytes: 1000, State: model.QuotaAllocationActive,
	}
	oldLot := model.QuotaCreditLot{LotKey:"oldest-core-lot",QuotaID:older.Id,OwnerUserID:older.OwnerUserID,GrantedBytes:1000,AvailableBytes:0,State:model.QuotaLotAvailable,CreatedAt:100}
	newLot := model.QuotaCreditLot{LotKey:"newest-core-lot",QuotaID:newer.Id,OwnerUserID:newer.OwnerUserID,GrantedBytes:1000,AvailableBytes:0,State:model.QuotaLotAvailable,CreatedAt:200}
	if err := db.Create(&oldLot).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&newLot).Error; err != nil { t.Fatal(err) }
	for _, a := range []model.QuotaAllocation{oldAlloc, newAlloc} {
		if err := db.Create(&a).Error; err != nil { t.Fatal(err) }
		if a.Id == 0 { t.Fatal("allocation ID was not assigned") }
		if a.QuotaID == older.Id { seedQuotaAllocationSourceForTest(t,db,a,oldLot) } else { seedQuotaAllocationSourceForTest(t,db,a,newLot) }
	}
	ensureStageEInboundGroupMapping(t, db, 45)

	if err := RecordCoreQuotaLedgerTx(db, "quota-age-core", []*xray.ClientTraffic{{
		Email: account.Email, InboundId: 45, Up: 150, Down: 0,
	}}); err != nil {
		t.Fatalf("RecordCoreQuotaLedgerTx: %v", err)
	}
	var gotOld, gotNew model.QuotaAllocation
	if err := db.First(&gotOld, oldAlloc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&gotNew, newAlloc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotOld.ConsumedBytes != 150 || gotNew.ConsumedBytes != 0 {
		t.Fatalf("core usage must debit oldest quota first, independent of priority: older=%d newer=%d", gotOld.ConsumedBytes, gotNew.ConsumedBytes)
	}
}


func TestStageGMigrationPreservesActiveAllocationReservations(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const (
		ownerID = 1
		resellerID = 2
		accountID = 50
		inboundID = 7
		homeInboundID = 99
		oneGiB = int64(1024 * 1024 * 1024)
		twoGiB = 2 * oneGiB
		threeGiB = 3 * oneGiB
		tenGiB = 10 * oneGiB
	)
	for _, user := range []model.User{
		{Id: ownerID, Username: "owner", IsSuperAdmin: true},
		{Id: resellerID, Username: "res-active", IsReseller: true},
	} {
		if err := db.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
	}
	profile := model.ResellerProfile{
		UserId: resellerID, AllowanceBytes: tenGiB, SpentBytes: twoGiB,
		CreatedBy: ownerID,
	}
	if err := db.Create(&profile).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{
		Id: inboundID, UserId: resellerID, Tag: "legacy-group", Port: 20007,
		Protocol: model.VLESS, Enable: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageGTestInboundGroupMapping(t, db, inboundID, resellerID)
	// The legacy traffic row's InboundId is only the HOME/display inbound. It
	// must not grant the reseller scope over this main-admin-owned inbound.
	if err := db.Create(&model.Inbound{
		Id: homeInboundID, UserId: ownerID, Tag: "home-only", Port: 20099,
		Protocol: model.VLESS, Enable: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{
		Id: 8, UserId: ownerID, Tag: "manually-disabled-group", Port: 20008,
		Protocol: model.VLESS, Enable: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{
		Id: 9, UserId: ownerID, Tag: "quota-suspended-group", Port: 20009,
		Protocol: model.VLESS, Enable: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	account := model.Account{Id: accountID, Email: "active-reseller-client@example.test"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountInbound{
		AccountId: accountID, InboundId: inboundID,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountGroup{AccountID: accountID, GroupID: 1_000_007}).Error; err != nil { t.Fatal(err) }
	disabledMembership := false
	if err := db.Create(&model.AccountInbound{
		AccountId: accountID, InboundId: 8, Enable: &disabledMembership,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountInbound{
		AccountId: accountID, InboundId: 9, QuotaSuspended: true,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerClient{
		UserId: resellerID, Email: account.Email, ChargedBytes: threeGiB, AllTimeBase: oneGiB,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{
		Email: account.Email, InboundId: homeInboundID, AllTime: 2 * oneGiB, Enable: true,
	}).Error; err != nil {
		t.Fatal(err)
	}

	dryRun, err := migrateStageGForTest(t, db, StageGMigrationOptions{
		OperationKey: "stage-g-active-reservation", ActorUserID: ownerID, DryRun: true,
	})
	if err != nil || dryRun.MigratedQuotas != 1 || dryRun.MigratedLots != 1 || dryRun.MigratedAllocations != 1 {
		t.Fatalf("DryRun must report the active allocation without writing: result=%+v err=%v", dryRun, err)
	}
	var preApplyQuotaCount int64
	if err := db.Model(&model.Quota{}).Count(&preApplyQuotaCount).Error; err != nil {
		t.Fatal(err)
	}
	if preApplyQuotaCount != 0 {
		t.Fatalf("DryRun must not create quotas, got %d", preApplyQuotaCount)
	}

	result, err := migrateStageGForTest(t, db, StageGMigrationOptions{
		OperationKey: "stage-g-active-reservation", ActorUserID: ownerID,
	})
	if err != nil {
		t.Fatalf("Stage G migration failed: %v", err)
	}
	if result.MigratedQuotas != 1 || result.MigratedLots != 1 || result.MigratedAllocations != 1 {
		t.Fatalf("expected one quota, lot and allocation, got %+v", result)
	}
	var scopes []model.QuotaGroupScope
	if err := db.Where("quota_id = ?", result.CreatedQuotaIDs[0]).Order("group_id ASC").Find(&scopes).Error; err != nil {
		t.Fatal(err)
	}
	if len(scopes) != 1 || scopes[0].GroupID != 1_000_007 {
		t.Fatalf("Stage G must use reseller-owned/explicit membership groups, never ClientTraffic HOME inbound %d; scopes=%+v", homeInboundID, scopes)
	}

	var lot model.QuotaCreditLot
	if err := db.First(&lot, result.CreatedLotIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	if lot.GrantedBytes != tenGiB || lot.AvailableBytes != 7*oneGiB ||
		lot.ReservedBytes != 0 || lot.ConsumedBytes != oneGiB {
		t.Fatalf("migrated lot must retain only unallocated availability; client reservation belongs to the allocation: %+v", lot)
	}

	var allocation model.QuotaAllocation
	if err := db.First(&allocation, result.CreatedAllocIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	if allocation.GroupID != 1_000_007 || allocation.AssignedBytes != threeGiB || allocation.ReservedBytes != 0 ||
		allocation.ConsumedBytes != oneGiB {
		t.Fatalf("migrated active allocation must keep historical client remainder usable, not mark it as a pending reservation; got %+v", allocation)
	}
	var source model.QuotaAllocationSource
	if err := db.Where("allocation_id = ? AND credit_lot_id = ?", allocation.Id, lot.Id).First(&source).Error; err != nil {
		t.Fatal(err)
	}
	if source.AssignedBytes != threeGiB || source.ConsumedBytes != oneGiB {
		t.Fatalf("unexpected allocation source provenance: %+v", source)
	}
	dashboard, err := GetQuotaDashboard(db, &model.User{Id: ownerID, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dashboard.Quotas) != 1 || !dashboard.Quotas[0].AccountingBalanced ||
		dashboard.Quotas[0].TotalBalanceBytes != 9*oneGiB ||
		dashboard.Quotas[0].ClientRealRemainingBytes != 2*oneGiB ||
		dashboard.Quotas[0].ReservedBytes != 0 {
		t.Fatalf("migrated active allocation must expose its 2 GiB client remainder as usable, without double-counting it as a reservation: %+v err=%v", dashboard, err)
	}

	if err := RollbackStageGMigration(db, "stage-g-active-reservation"); err != nil {
		t.Fatalf("rollback of migrated active allocation failed: %v", err)
	}
	if err := db.First(&lot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != 0 || lot.ReservedBytes != 0 || lot.ConsumedBytes != oneGiB ||
		lot.RevokedBytes != tenGiB-oneGiB {
		t.Fatalf("rollback must revoke unallocated and reserved bytes but preserve consumed history: %+v", lot)
	}
}

func TestCoreQuotaExplicitGroupScopesAreAuthoritative(t *testing.T) {
	db := openStagesEFGTestDB(t)
	if err := db.AutoMigrate(&model.Inbound{}); err != nil {
		t.Fatalf("automigrate Inbound: %v", err)
	}
	now := time.Now().Unix()
	owner := model.User{Id: 91, Username: "scope-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	for _, inbound := range []model.Inbound{
		{Id: 901, UserId: owner.Id, Tag: "scope-base", Port: 20901, Protocol: model.VLESS, Enable: true},
		{Id: 902, UserId: owner.Id, Tag: "scope-shared", Port: 20902, Protocol: model.VLESS, Enable: true},
	} {
		if err := db.Create(&inbound).Error; err != nil {
			t.Fatal(err)
		}
	}
	ensureStageGTestInboundGroupMapping(t, db, 901, owner.Id)
	ensureStageGTestInboundGroupMapping(t, db, 902, owner.Id)
	quota := model.Quota{Id: 91, OwnerUserID: owner.Id, Name: "scoped", GroupID: 1_000_901, State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	// The explicit scope contains ONLY group 902. The old GroupID=901 is
	// retained for legacy compatibility but must not authorize group 901.
	if err := db.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: 1_000_902}).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{
		LotKey: "scope-lot", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 1000, AvailableBytes: 0, State: model.QuotaLotExhausted, CreatedAt: now,
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	account := model.Account{Id: 91, Email: "scope-client@test", OwnerAdminID: owner.Id, Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	createStageETestAccountGroupMembership(t, db, account.Id, 1_000_902)
	allocation := model.QuotaAllocation{
		QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
		GroupID: 1_000_901, AssignedBytes: 1000, State: model.QuotaAllocationActive, CreatedAt: now,
	}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	seedQuotaAllocationSourceForTest(t, db, allocation, lot)

	ensureStageEInboundGroupMapping(t, db, 901)
	ensureStageEInboundGroupMapping(t, db, 902)

	// A traffic event on the legacy/base GroupID is outside the explicit scope
	// and must not consume this quota.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return RecordCoreQuotaLedgerTx(tx, "scope-outside", []*xray.ClientTraffic{{
			Email: account.Email, InboundId: 901, Up: 100, CheckpointSource: "xray",
		}})
	}); err != nil {
		t.Fatalf("out-of-scope Core event: %v", err)
	}
	var gotAllocation model.QuotaAllocation
	if err := db.First(&gotAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAllocation.ConsumedBytes != 0 {
		t.Fatalf("out-of-scope group consumed quota: got %d bytes", gotAllocation.ConsumedBytes)
	}

	// The same allocation IS shared with explicitly-scoped group 902, even
	// though allocation.GroupID remains 901.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return RecordCoreQuotaLedgerTx(tx, "scope-inside", []*xray.ClientTraffic{{
			Email: account.Email, InboundId: 902, Up: 100, CheckpointSource: "xray",
		}})
	}); err != nil {
		t.Fatalf("in-scope Core event: %v", err)
	}
	if err := db.First(&gotAllocation, allocation.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotAllocation.ConsumedBytes != 100 {
		t.Fatalf("explicitly-scoped group should consume shared allocation: got %d want 100", gotAllocation.ConsumedBytes)
	}
	var gotLot model.QuotaCreditLot
	if err := db.First(&gotLot, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotLot.AvailableBytes != 0 || gotLot.ConsumedBytes != 100 {
		t.Fatalf("unexpected pre-funded credit lot projection: available=%d consumed=%d", gotLot.AvailableBytes, gotLot.ConsumedBytes)
	}
}

func TestFindOwnerQuotaForInboundTxExplicitScopesOverrideLegacyGroupID(t *testing.T) {
	db := openStagesEFGTestDB(t)
	owner := model.User{Id: 92, Username: "scope-lookup-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	explicit := model.Quota{Id: 920, OwnerUserID: owner.Id, Name: "explicit", GroupID: 9201, State: model.QuotaStateActive}
	legacy := model.Quota{Id: 921, OwnerUserID: owner.Id, Name: "legacy", GroupID: 9201, State: model.QuotaStateActive}
	if err := db.Create(&explicit).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: explicit.Id, GroupID: 9202}).Error; err != nil {
		t.Fatal(err)
	}

	if got, err := FindOwnerQuotaForInboundTx(db, owner.Id, 9201); err != nil {
		t.Fatalf("lookup outside explicit scope: %v", err)
	} else if got == nil || got.Id != legacy.Id {
		t.Fatalf("expected legacy quota only for group 9201; got %+v", got)
	}
	if got, err := FindOwnerQuotaForInboundTx(db, owner.Id, 9202); err != nil {
		t.Fatalf("lookup inside explicit scope: %v", err)
	} else if got == nil || got.Id != explicit.Id {
		t.Fatalf("expected explicitly-scoped quota for group 9202; got %+v", got)
	}
}

func TestCoreQuotaLegacyGroupFallbackMatchesRadiusAttribution(t *testing.T) {
	db := openStagesEFGTestDB(t)
	if err := db.AutoMigrate(&model.Inbound{}); err != nil {
		t.Fatalf("automigrate Inbound: %v", err)
	}
	now := time.Now().Unix()
	owner := model.User{Id: 93, Username: "legacy-scope-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Inbound{Id: 903, UserId: owner.Id, Tag: "legacy-scope", Port: 20903, Protocol: model.VLESS, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageGTestInboundGroupMapping(t, db, 903, owner.Id)

	type fixture struct {
		accountID int
		quotaID int
		allocationGroupID int
		quotaGroupID int
	}
	cases := []fixture{
		{accountID: 93, quotaID: 930, allocationGroupID: 0, quotaGroupID: 1_000_903},   // legacy zero group remains valid
		{accountID: 94, quotaID: 931, allocationGroupID: 1_000_904, quotaGroupID: 1_000_903}, // wrong allocation group rejected
		{accountID: 95, quotaID: 932, allocationGroupID: 1_000_903, quotaGroupID: 1_000_904}, // wrong quota group rejected
	}
	var records []*xray.ClientTraffic
	for i, tc := range cases {
		account := model.Account{Id: tc.accountID, Email: fmt.Sprintf("legacy-scope-%d@test", i), OwnerAdminID: owner.Id, Enable: true}
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
		createStageETestAccountGroupMembership(t, db, account.Id, 1_000_903)
		quota := model.Quota{Id: tc.quotaID, OwnerUserID: owner.Id, Name: fmt.Sprintf("legacy-%d", i), GroupID: tc.quotaGroupID, State: model.QuotaStateActive, CreatedAt: now + int64(i)}
		if err := db.Create(&quota).Error; err != nil {
			t.Fatal(err)
		}
		lot := model.QuotaCreditLot{LotKey: fmt.Sprintf("legacy-scope-lot-%d", i), QuotaID: quota.Id, OwnerUserID: owner.Id, GrantedBytes: 1000, AvailableBytes: 0, State: model.QuotaLotExhausted, CreatedAt: now}
		if err := db.Create(&lot).Error; err != nil {
			t.Fatal(err)
		}
		allocation := model.QuotaAllocation{
			QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
			GroupID: tc.allocationGroupID, AssignedBytes: 1000, State: model.QuotaAllocationActive, CreatedAt: now,
		}
		if err := db.Create(&allocation).Error; err != nil {
			t.Fatal(err)
		}
		seedQuotaAllocationSourceForTest(t, db, allocation, lot)
		records = append(records, &xray.ClientTraffic{Email: account.Email, InboundId: 903, Up: 100, CheckpointSource: "xray"})
	}
	ensureStageEInboundGroupMapping(t, db, 903)

	if err := db.Transaction(func(tx *gorm.DB) error {
		return RecordCoreQuotaLedgerTx(tx, "legacy-group-fallback", records)
	}); err != nil {
		t.Fatalf("record legacy Core usage: %v", err)
	}
	for i, tc := range cases {
		var allocation model.QuotaAllocation
		if err := db.Where("quota_id = ? AND account_id = ?", tc.quotaID, tc.accountID).First(&allocation).Error; err != nil {
			t.Fatal(err)
		}
		want := int64(0)
		if i == 0 {
			want = 100
		}
		if allocation.ConsumedBytes != want {
			t.Fatalf("case %d allocation group=%d quota group=%d consumed=%d want=%d", i, tc.allocationGroupID, tc.quotaGroupID, allocation.ConsumedBytes, want)
		}
	}
}

func TestRefundQuotaClientByEmailIgnoresLegacyGroupOutsideExplicitScope(t *testing.T) {
	db := openStagesEFGTestDB(t)
	if err := db.AutoMigrate(&model.Inbound{}, &model.AccountInbound{}, &model.ClientGroup{}, &model.GroupInbound{}, &model.AccountGroup{}); err != nil {
		t.Fatalf("automigrate group and inbound membership: %v", err)
	}
	const giB = int64(1) << 30
	now := time.Now().Unix()
	owner := model.User{Id: 96, Username: "refund-scope-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{
		Id: 961, OwnerUserID: owner.Id, Name: "scoped-refund",
		GroupID: 1101, MaxClients: 1, State: model.QuotaStateActive, CreatedAt: now,
	}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{101, 102} {
		if err := db.Create(&model.Inbound{Id: id, UserId: owner.Id, Tag: fmt.Sprintf("refund-in-%d", id), Port: 21000 + id, Protocol: model.VLESS, Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// The legacy anchor is group 1101, but explicit scope allows only group 1102.
	if err := db.Create(&[]model.ClientGroup{{ID: 1101, Name: "outside"}, {ID: 1102, Name: "inside"}}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&[]model.GroupInbound{{GroupID: 1101, InboundID: 101}, {GroupID: 1102, InboundID: 102}}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: 1102}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaCreditLot{
		LotKey: "refund-scope-lot", QuotaID: quota.Id, OwnerUserID: owner.Id,
		GrantedBytes: 10 * giB, AvailableBytes: 10 * giB, State: model.QuotaLotAvailable, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	account := model.Account{Id: 961, Email: "refund-scope@test", OwnerAdminID: owner.Id, Enable: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := EnforceQuotaClientCreateForGroupTx(tx, owner.Id, 1102, []model.Client{{Email: account.Email, TotalGB: 4 * giB, Enable: true}}, "refund-scope-create"); err != nil {
			return err
		}
		if err := tx.Create(&[]model.AccountInbound{{AccountId: account.Id, InboundId: 102}, {AccountId: account.Id, InboundId: 101}}).Error; err != nil { return err }
		if err := tx.Create(&[]model.AccountGroup{{AccountID: account.Id, GroupID: 1102}, {AccountID: account.Id, GroupID: 1101}}).Error; err != nil { return err }
		return nil
	}); err != nil {
		t.Fatalf("create scoped allocation and memberships: %v", err)
	}
	var refunded int64
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("account_id = ? AND inbound_id = ?", account.Id, 102).Delete(&model.AccountInbound{}).Error; err != nil {
			return err
		}
		var err error
		if err := tx.Where("account_id = ? AND group_id = ?", account.Id, 1102).Delete(&model.AccountGroup{}).Error; err != nil { return err }
		refunded, err = RefundQuotaClientByEmailTx(tx, 1102, account.Email, "client_deleted", "refund-scope-delete")
		return err
	}); err != nil {
		t.Fatalf("refund after deleting last in-scope group: %v", err)
	}
	if refunded != 4*giB {
		t.Fatalf("refund=%d want=%d; out-of-scope legacy GroupID must not retain allocation", refunded, 4*giB)
	}
	var lot model.QuotaCreditLot
	if err := db.Where("quota_id = ?", quota.Id).First(&lot).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != 10*giB {
		t.Fatalf("unallocated balance after refund=%d want=%d", lot.AvailableBytes, 10*giB)
	}
}


func TestStageGMigrationRejectsInt64OverflowInLegacyCounters(t *testing.T) {
	const maxInt64 int64 = 1<<63 - 1

	t.Run("charged bytes", func(t *testing.T) {
		db := openStagesEFGTestDB(t)
		if err := db.Create(&model.User{Id: 1, Username: "admin", IsSuperAdmin: true}).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.User{Id: 2, Username: "reseller", IsReseller: true}).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.ResellerProfile{UserId: 2, AllowanceBytes: maxInt64, CreatedBy: 1}).Error; err != nil { t.Fatal(err) }
		rows := []model.ResellerClient{
			{UserId: 2, Email: "one@example.test", ChargedBytes: maxInt64},
			{UserId: 2, Email: "two@example.test", ChargedBytes: 1},
		}
		for _, row := range rows {
			if err := db.Create(&row).Error; err != nil { t.Fatal(err) }
		}
		res, err := migrateStageGForTest(t, db, StageGMigrationOptions{OperationKey: "overflow-charged", ActorUserID: 1})
		if err != nil { t.Fatalf("migration should safely skip overflowed reseller: %v", err) }
		if res.MigratedQuotas != 0 || len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0].Reason, "overflows int64") {
			t.Fatalf("expected fail-closed charged-byte overflow skip, got %+v", res)
		}
		var count int64
		if err := db.Model(&model.Quota{}).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("overflow must not create quota: count=%d err=%v", count, err)
		}
	})

	t.Run("traffic counters with active allocations", func(t *testing.T) {
		db := openStagesEFGTestDB(t)
		if err := db.Create(&model.User{Id: 1, Username: "admin", IsSuperAdmin: true}).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.User{Id: 2, Username: "reseller", IsReseller: true}).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.ResellerProfile{UserId: 2, AllowanceBytes: maxInt64, CreatedBy: 1}).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.Inbound{Id: 1, UserId: 2, Tag: "overflow-group", Port: 20001, Protocol: model.VLESS, Enable: true}).Error; err != nil { t.Fatal(err) }
		ensureStageGTestInboundGroupMapping(t, db, 1, 2)
		emails := []string{"one@example.test", "two@example.test"}
		for i, email := range emails {
			accountID := 10 + i
			if err := db.Create(&model.Account{Id: accountID, Email: email, OwnerAdminID: 2}).Error; err != nil { t.Fatal(err) }
			if err := db.Create(&model.AccountInbound{AccountId: accountID, InboundId: 1}).Error; err != nil { t.Fatal(err) }
			if err := db.Create(&model.AccountGroup{AccountID: accountID, GroupID: 1_000_001}).Error; err != nil { t.Fatal(err) }
			if err := db.Create(&model.ResellerClient{UserId: 2, Email: email, ChargedBytes: 1}).Error; err != nil { t.Fatal(err) }
		}
		traffic := []xray.ClientTraffic{
			{Email: emails[0], InboundId: 1, AllTime: maxInt64, Enable: true},
			{Email: emails[1], InboundId: 1, AllTime: 1, Enable: true},
		}
		for _, row := range traffic {
			if err := db.Create(&row).Error; err != nil { t.Fatal(err) }
		}
		res, err := migrateStageGForTest(t, db, StageGMigrationOptions{OperationKey: "active-traffic-sum-overflow", ActorUserID: 1})
		if err != nil { t.Fatalf("migration with individually provable active allocations should succeed: %v", err) }
		if res.MigratedQuotas != 1 || res.MigratedLots != 1 || res.MigratedAllocations != 2 || len(res.Skipped) != 0 {
			t.Fatalf("overflow in unused aggregate must not reject individually capped allocations: %+v", res)
		}
		var count int64
		if err := db.Model(&model.Quota{}).Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("expected one migrated quota: count=%d err=%v", count, err)
		}
	})

	t.Run("unallocated historical traffic overflow", func(t *testing.T) {
		db := openStagesEFGTestDB(t)
		if err := db.Create(&model.User{Id: 1, Username: "admin", IsSuperAdmin: true}).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.User{Id: 2, Username: "reseller", IsReseller: true}).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.ResellerProfile{UserId: 2, AllowanceBytes: maxInt64, CreatedBy: 1}).Error; err != nil { t.Fatal(err) }
		if err := db.Create(&model.Inbound{Id: 1, UserId: 2, Tag: "overflow-group", Port: 20001, Protocol: model.VLESS, Enable: true}).Error; err != nil { t.Fatal(err) }
		ensureStageGTestInboundGroupMapping(t, db, 1, 2)
		emails := []string{"one@example.test", "two@example.test"}
		for _, email := range emails {
			if err := db.Create(&model.Account{Email: email}).Error; err != nil { t.Fatal(err) }
			if err := db.Create(&model.ResellerClient{UserId: 2, Email: email, ChargedBytes: 0}).Error; err != nil { t.Fatal(err) }
		}
		traffic := []xray.ClientTraffic{
			{Email: emails[0], InboundId: 1, AllTime: maxInt64, Enable: true},
			{Email: emails[1], InboundId: 1, AllTime: 1, Enable: true},
		}
		for _, row := range traffic {
			if err := db.Create(&row).Error; err != nil { t.Fatal(err) }
		}
		res, err := migrateStageGForTest(t, db, StageGMigrationOptions{OperationKey: "unallocated-traffic-overflow", ActorUserID: 1})
		if err != nil { t.Fatalf("migration should safely skip unprovable aggregate: %v", err) }
		if res.MigratedQuotas != 0 || len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0].Reason, "overflows int64") {
			t.Fatalf("expected fail-closed historical traffic overflow skip, got %+v", res)
		}
		var count int64
		if err := db.Model(&model.Quota{}).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("overflow must not create quota: count=%d err=%v", count, err)
		}
	})
}


// A single legacy client can be served by multiple groups. Stage G must preserve
// one shared allocation and rely on the quota's explicit multi-group scope.
func TestStageGMigrationSupportsOneClientAcrossMultipleGroups(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const oneGiB = int64(1024 * 1024 * 1024)
	const twoGiB = 2 * oneGiB
	const tenGiB = 10 * oneGiB

	root := model.User{Id: 1, Username: "owner", IsSuperAdmin: true}
	reseller := model.User{Id: 2, Username: "multi-group-reseller", IsReseller: true}
	for _, u := range []model.User{root, reseller} {
		if err := db.Create(&u).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.ResellerProfile{
		UserId: reseller.Id, AllowanceBytes: tenGiB, SpentBytes: twoGiB, CreatedBy: root.Id,
	}).Error; err != nil { t.Fatal(err) }

	account := model.Account{Id: 77, Email: "multi-group@example.test"}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	for _, in := range []model.Inbound{
		{Id: 71, UserId: reseller.Id, Tag: "group-a", Port: 2071, Protocol: model.VLESS, Enable: true},
		{Id: 72, UserId: reseller.Id, Tag: "group-b", Port: 2072, Protocol: model.VLESS, Enable: true},
	} {
		if err := db.Create(&in).Error; err != nil { t.Fatal(err) }
	}
	for _, group := range []model.ClientGroup{
		{ID: 7101, Name: "legacy-multi-group-a"},
		{ID: 7201, Name: "legacy-multi-group-b"},
	} {
		if err := db.Create(&group).Error; err != nil { t.Fatal(err) }
	}
	for _, mapping := range []model.GroupInbound{
		{GroupID: 7101, InboundID: 71},
		{GroupID: 7201, InboundID: 72},
	} {
		if err := db.Create(&mapping).Error; err != nil { t.Fatal(err) }
	}
	for _, inboundID := range []int{71, 72} {
		if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: inboundID}).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&[]model.AccountGroup{
		{AccountID: account.Id, GroupID: 7101},
		{AccountID: account.Id, GroupID: 7201},
	}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerClient{
		Email: account.Email, UserId: reseller.Id, InboundId: 71,
		ChargedBytes: twoGiB, AllTimeBase: 0,
	}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&xray.ClientTraffic{
		Email: account.Email, InboundId: 71, AllTime: oneGiB, Enable: true,
	}).Error; err != nil { t.Fatal(err) }

	result, err := migrateStageGForTest(t, db, StageGMigrationOptions{
		OperationKey: "mig-multi-group", ActorUserID: root.Id,
	})
	if err != nil { t.Fatal(err) }
	if result.MigratedQuotas != 1 || result.MigratedLots != 1 || result.MigratedAllocations != 1 || len(result.Skipped) != 0 {
		t.Fatalf("multi-group migration was not completed cleanly: %+v", result)
	}

	var quota model.Quota
	if err := db.First(&quota, result.CreatedQuotaIDs[0]).Error; err != nil { t.Fatal(err) }
	if quota.MaxClients != 0 {
		t.Fatalf("legacy prepaid reseller balance must not inherit an artificial client-count cap, got %d", quota.MaxClients)
	}
	var scopes []model.QuotaGroupScope
	if err := db.Where("quota_id = ?", quota.Id).Order("group_id").Find(&scopes).Error; err != nil { t.Fatal(err) }
	if len(scopes) != 2 || scopes[0].GroupID != 7101 || scopes[1].GroupID != 7201 {
		t.Fatalf("expected explicit scope for both groups, got %+v", scopes)
	}

	var allocation model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).First(&allocation).Error; err != nil { t.Fatal(err) }
	if allocation.GroupID != 0 || allocation.AssignedBytes != twoGiB || allocation.ConsumedBytes != oneGiB {
		t.Fatalf("expected one shared multi-group allocation with correct consumption, got %+v", allocation)
	}
	var lot model.QuotaCreditLot
	if err := db.First(&lot, result.CreatedLotIDs[0]).Error; err != nil { t.Fatal(err) }
	if lot.GrantedBytes != tenGiB || lot.ConsumedBytes != oneGiB || lot.AvailableBytes != eightGiB {
		t.Fatalf("unexpected owner/client remaining balance: %+v", lot)
	}
}


// A migrated prepaid representative must be able to spend the remaining legacy
// balance on a NEW client, not only preserve allocations that existed before upgrade.
func TestStageGMigratedLegacyResellerBalanceCanFundNewClient(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const oneGiB = int64(1024 * 1024 * 1024)
	const twoGiB = 2 * oneGiB
	const threeGiB = 3 * oneGiB
	const fiveGiB = 5 * oneGiB
	const tenGiB = 10 * oneGiB

	owner := model.User{Id: 1, Username: "legacy-owner", IsSuperAdmin: true}
	reseller := model.User{Id: 2, Username: "legacy-prepaid-reseller", IsReseller: true}
	for _, user := range []model.User{owner, reseller} {
		if err := db.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.ResellerProfile{
		UserId: reseller.Id, AllowanceBytes: tenGiB, SpentBytes: twoGiB, CreatedBy: owner.Id,
	}).Error; err != nil {
		t.Fatal(err)
	}
	inbound := model.Inbound{
		Id: 81, UserId: reseller.Id, Tag: "legacy-prepaid-group",
		Port: 2081, Protocol: model.VLESS, Enable: true,
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageGTestInboundGroupMapping(t, db, inbound.Id, reseller.Id)

	result, err := migrateStageGForTest(t, db, StageGMigrationOptions{
		OperationKey: "mig-legacy-new-client", ActorUserID: owner.Id,
	})
	if err != nil {
		t.Fatalf("migrate legacy balance: %v", err)
	}
	if result.MigratedQuotas != 1 || result.MigratedLots != 1 || len(result.Skipped) != 0 {
		t.Fatalf("legacy reseller balance was not migrated cleanly: %+v", result)
	}
	var quota model.Quota
	if err := db.First(&quota, result.CreatedQuotaIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	var scopes []model.QuotaGroupScope
	if err := db.Where("quota_id = ?", quota.Id).Find(&scopes).Error; err != nil {
		t.Fatal(err)
	}
	if len(scopes) != 1 {
		t.Fatalf("expected one canonical group scope, got %+v", scopes)
	}

	account := model.Account{Id: 82, OwnerAdminID: reseller.Id, OwnerConfirmed: true, Email: "new-after-migration@example.test"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	clients := []model.Client{{Email: account.Email, TotalGB: threeGiB}}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientCreateForGroupTx(tx, reseller.Id, scopes[0].GroupID, clients, "legacy-new-client-create")
	}); err != nil {
		t.Fatalf("remaining legacy credit should fund a new 3 GiB client: %v", err)
	}

	var lot model.QuotaCreditLot
	if err := db.First(&lot, result.CreatedLotIDs[0]).Error; err != nil {
		t.Fatal(err)
	}
	if lot.AvailableBytes != fiveGiB || lot.ReservedBytes != 0 {
		t.Fatalf("expected 5 GiB unallocated after funding the new client, got %+v", lot)
	}
	var allocation model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).First(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	if allocation.AssignedBytes != threeGiB || allocation.State != model.QuotaAllocationActive {
		t.Fatalf("new client allocation was not funded from the migrated balance: %+v", allocation)
	}
	var source model.QuotaAllocationSource
	if err := db.Where("allocation_id = ?", allocation.Id).First(&source).Error; err != nil {
		t.Fatal(err)
	}
	if source.AssignedBytes != threeGiB || source.CreditLotID != lot.Id {
		t.Fatalf("new client funding provenance is incorrect: %+v", source)
	}
}

const eightGiB = int64(8) * 1024 * 1024 * 1024


func TestStageGAdminMigrationUsesAccountGroupWithoutAccountInboundProjection(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const (
		rootID = 1
		adminID = 2
		groupID = 8801
		inboundID = 81
		tenGiB = int64(10 * 1024 * 1024 * 1024)
	)
	for _, user := range []model.User{
		{Id: rootID, Username: "root", IsSuperAdmin: true, IsPanelOwner: true},
		{Id: adminID, Username: "account-group-admin", Enable: true},
	} {
		if err := db.Create(&user).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.ClientGroup{ID: groupID, Name: "admin-canonical-group"}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.Inbound{Id: inboundID, UserId: adminID, Tag: "admin-canonical-inbound", Port: 2081, Protocol: model.VLESS, Enable: true}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.GroupInbound{GroupID: groupID, InboundID: inboundID}).Error; err != nil { t.Fatal(err) }
	account := model.Account{Id: 881, Email: "admin-account-group@example.test", OwnerAdminID: adminID, OwnerConfirmed: true, TotalGB: tenGiB}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	// Deliberately create no AccountInbound row: AccountGroup is sufficient
	// and authoritative for the client's quota ownership scope.
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: groupID}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&xray.ClientTraffic{Email: account.Email, InboundId: inboundID, Total: tenGiB, Up: 1, Down: 2, Enable: true}).Error; err != nil { t.Fatal(err) }

	result, err := MigrateLegacyQuotasToStageG(db, StageGMigrationOptions{OperationKey: "stage-g-admin-account-group-only", ActorUserID: rootID})
	if err != nil || result.MigratedQuotas != 1 || result.MigratedAllocations != 1 || len(result.Skipped) != 0 {
		t.Fatalf("admin migration must use AccountGroup without AccountInbound projection: result=%+v err=%v", result, err)
	}
	var quota model.Quota
	if err := db.First(&quota, result.CreatedQuotaIDs[0]).Error; err != nil { t.Fatal(err) }
	if quota.GroupID != groupID {
		t.Fatalf("admin quota must store canonical Group ID: got=%d want=%d", quota.GroupID, groupID)
	}
	var allocation model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).First(&allocation).Error; err != nil { t.Fatal(err) }
	if allocation.GroupID != groupID {
		t.Fatalf("admin allocation must use AccountGroup ID: got=%d want=%d", allocation.GroupID, groupID)
	}
}

func TestStageGMigrationCreatesNonExpiringAdminInitialQuota(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const oneGiB = int64(1024 * 1024 * 1024)
	const twoGiB = 2 * oneGiB
	const threeGiB = 3 * oneGiB
	const tenGiB = 10 * oneGiB

	root := model.User{Id: 1, Username: "panel-owner", IsSuperAdmin: true, IsPanelOwner: true}
	admin := model.User{Id: 2, Username: "legacy-admin", Enable: true}
	for _, u := range []model.User{root, admin} {
		if err := db.Create(&u).Error; err != nil { t.Fatal(err) }
	}
	if err := db.AutoMigrate(&model.InboundAccess{}); err != nil { t.Fatal(err) }
	for _, in := range []model.Inbound{
		{Id: 81, UserId: admin.Id, Tag: "admin-group-a", Port: 2081, Protocol: model.VLESS, Enable: true},
		{Id: 82, UserId: admin.Id, Tag: "admin-group-b", Port: 2082, Protocol: model.VLESS, Enable: true},
		{Id: 83, UserId: root.Id, Tag: "admin-authorized-extra-group", Port: 2083, Protocol: model.VLESS, Enable: true},
	} {
		if err := db.Create(&in).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.InboundAccess{UserId: admin.Id, InboundId: 83}).Error; err != nil { t.Fatal(err) }
	for _, group := range []model.ClientGroup{{ID: 881, Name: "admin-group-a"}, {ID: 882, Name: "admin-group-b"}, {ID: 883, Name: "admin-authorized-extra-group"}} {
		if err := db.Create(&group).Error; err != nil { t.Fatal(err) }
	}
	for _, mapping := range []model.GroupInbound{
		{GroupID: 881, InboundID: 81},
		{GroupID: 882, InboundID: 82},
		{GroupID: 883, InboundID: 83},
	} {
		if err := db.Create(&mapping).Error; err != nil { t.Fatal(err) }
	}
	account := model.Account{
		Id: 88, Email: "admin-legacy@example.test", OwnerAdminID: admin.Id,
		OwnerConfirmed: true, TotalGB: tenGiB, RenewalDuration: 86400000,
	}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	for _, inboundID := range []int{81, 82} {
		if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: inboundID}).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&[]model.AccountGroup{
		{AccountID: account.Id, GroupID: 881},
		{AccountID: account.Id, GroupID: 882},
	}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&xray.ClientTraffic{
		Email: account.Email, InboundId: 81, Total: tenGiB, Up: oneGiB, Down: twoGiB, Enable: true,
	}).Error; err != nil { t.Fatal(err) }

	result, err := migrateStageGForTest(t, db, StageGMigrationOptions{
		OperationKey: "admin-owner-initial", ActorUserID: root.Id,
	})
	if err != nil { t.Fatal(err) }
	if result.MigratedQuotas != 1 || result.MigratedLots != 1 || result.MigratedAllocations != 1 || len(result.Skipped) != 0 {
		t.Fatalf("admin initial quota migration failed: %+v", result)
	}
	var quota model.Quota
	if err := db.First(&quota, result.CreatedQuotaIDs[0]).Error; err != nil { t.Fatal(err) }
	if quota.OwnerUserID != admin.Id || quota.MaxClients != 1 || quota.SpeedLimitUpBytesPerSecond != 0 || quota.SpeedLimitDownBytesPerSecond != 0 {
		t.Fatalf("admin initial quota should be one unlimited-speed client slot: %+v", quota)
	}
	var scopes []model.QuotaGroupScope
	if err := db.Where("quota_id = ?", quota.Id).Order("group_id").Find(&scopes).Error; err != nil { t.Fatal(err) }
	if quota.GroupID != 881 || len(scopes) != 3 || scopes[0].GroupID != 881 || scopes[1].GroupID != 882 || scopes[2].GroupID != 883 {
		t.Fatalf("admin initial quota must store canonical group IDs, not legacy inbound IDs: quota=%+v scopes=%+v", quota, scopes)
	}
	var lot model.QuotaCreditLot
	if err := db.First(&lot, result.CreatedLotIDs[0]).Error; err != nil { t.Fatal(err) }
	if lot.GrantedBytes != tenGiB || lot.ConsumedBytes != threeGiB || lot.AvailableBytes != 0 || lot.ExpiresAt != 0 {
		t.Fatalf("admin initial lot should preserve remaining client volume and never expire: %+v", lot)
	}
	var allocation model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_id = ?", quota.Id, account.Id).First(&allocation).Error; err != nil { t.Fatal(err) }
	if allocation.GroupID != 0 || allocation.AssignedBytes != tenGiB || allocation.ConsumedBytes != threeGiB || allocation.ExpiresAt != 0 {
		t.Fatalf("admin legacy client allocation was not migrated as a shared multi-group allocation: %+v", allocation)
	}
	replay, err := migrateStageGForTest(t, db, StageGMigrationOptions{
		OperationKey: "admin-owner-initial", ActorUserID: root.Id,
	})
	if err != nil || !replay.AlreadyApplied {
		t.Fatalf("admin owner migration must be idempotent: %+v err=%v", replay, err)
	}
}


func TestStageGMigrationCreatesInitialQuotaForConsumptionBasedRepresentative(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const oneGiB = int64(1024 * 1024 * 1024)
	const threeGiB = 3 * oneGiB
	const tenGiB = 10 * oneGiB
	root := model.User{Id: 1, Username: "panel-owner", IsSuperAdmin: true, IsPanelOwner: true}
	rep := model.User{Id: 2, Username: "consumption-rep", IsReseller: true}
	for _, u := range []model.User{root, rep} {
		if err := db.Create(&u).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.ResellerProfile{
		UserId: rep.Id, ConsumptionBased: true, Unlimited: true, UsageBase: 5 * oneGiB, CreatedBy: root.Id,
	}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.Inbound{Id: 91, UserId: rep.Id, Tag: "consumption-group", Port: 2091, Protocol: model.VLESS, Enable: true}).Error; err != nil { t.Fatal(err) }
	ensureStageGTestInboundGroupMapping(t, db, 91, rep.Id)
	account := model.Account{Id: 99, Email: "consumption-client@example.test", TotalGB: tenGiB}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: 91}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: 1_000_091}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerClient{
		Email: account.Email, UserId: rep.Id, InboundId: 91, AllTimeBase: 5 * oneGiB,
	}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&xray.ClientTraffic{
		Email: account.Email, InboundId: 91, Total: tenGiB, Up: oneGiB, Down: 2 * oneGiB, AllTime: 20 * oneGiB,
	}).Error; err != nil { t.Fatal(err) }

	result, err := migrateStageGForTest(t, db, StageGMigrationOptions{
		OperationKey: "consumption-rep-initial", ActorUserID: root.Id,
	})
	if err != nil { t.Fatal(err) }
	if result.MigratedQuotas != 1 || result.MigratedLots != 1 || result.MigratedAllocations != 1 || len(result.Skipped) != 0 {
		t.Fatalf("consumption-based representative quota migration failed: %+v", result)
	}
	var lot model.QuotaCreditLot
	if err := db.First(&lot, result.CreatedLotIDs[0]).Error; err != nil { t.Fatal(err) }
	if lot.GrantedBytes != tenGiB || lot.ConsumedBytes != threeGiB || lot.AvailableBytes != 0 || lot.ExpiresAt != 0 {
		t.Fatalf("initial quota must preserve current client-period balance, not add UsageBase: %+v", lot)
	}
}


func TestStageGMigrationUsesClientQuotaWhenPrepaidRepresentativeBalanceIsZero(t *testing.T) {
	db := openStagesEFGTestDB(t)
	const oneGiB = int64(1024 * 1024 * 1024)
	const tenGiB = 10 * oneGiB
	root := model.User{Id: 1, Username: "panel-owner", IsSuperAdmin: true, IsPanelOwner: true}
	rep := model.User{Id: 2, Username: "zero-balance-rep", IsReseller: true}
	for _, u := range []model.User{root, rep} {
		if err := db.Create(&u).Error; err != nil { t.Fatal(err) }
	}
	if err := db.Create(&model.ResellerProfile{UserId: rep.Id, CreatedBy: root.Id}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.Inbound{Id: 101, UserId: rep.Id, Tag: "zero-balance-group", Port: 2101, Protocol: model.VLESS, Enable: true}).Error; err != nil { t.Fatal(err) }
	ensureStageGTestInboundGroupMapping(t, db, 101, rep.Id)
	account := model.Account{Id: 109, Email: "zero-balance-client@example.test", TotalGB: tenGiB}
	if err := db.Create(&account).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: 101}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: 1_000_101}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.ResellerClient{Email: account.Email, UserId: rep.Id, InboundId: 101}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&xray.ClientTraffic{Email: account.Email, InboundId: 101, Total: tenGiB, Up: oneGiB, Enable: true}).Error; err != nil { t.Fatal(err) }

	result, err := migrateStageGForTest(t, db, StageGMigrationOptions{
		OperationKey: "zero-balance-rep-initial", ActorUserID: root.Id,
	})
	if err != nil { t.Fatal(err) }
	if result.MigratedQuotas != 1 || result.MigratedLots != 1 || result.MigratedAllocations != 1 || len(result.Skipped) != 0 {
		t.Fatalf("zero-balance representative client quota migration failed: %+v", result)
	}
	var lot model.QuotaCreditLot
	if err := db.First(&lot, result.CreatedLotIDs[0]).Error; err != nil { t.Fatal(err) }
	if lot.GrantedBytes != tenGiB || lot.ConsumedBytes != oneGiB || lot.AvailableBytes != 0 || lot.ExpiresAt != 0 {
		t.Fatalf("expected finite client remainder without invented owner balance: %+v", lot)
	}
}


func TestSummarizeQuotaLedgersBatchesAcrossQuotasAndKeepsPerQuotaTotals(t *testing.T) {
	db := openStagesEFGTestDB(t)
	ownerID := 77
	quotas := []model.Quota{
		{OwnerUserID: ownerID, Name: "batch-a", State: model.QuotaStateActive},
		{OwnerUserID: ownerID, Name: "batch-b", State: model.QuotaStateActive},
	}
	if err := db.Create(&quotas).Error; err != nil {
		t.Fatal(err)
	}
	entries := make([]model.QuotaLedgerEntry, 0, quotaLedgerSummaryBatchSize+3)
	for i := 0; i < quotaLedgerSummaryBatchSize+1; i++ {
		entries = append(entries, model.QuotaLedgerEntry{
			IdempotencyKey: fmt.Sprintf("batch-a-%04d", i), OwnerUserID: ownerID,
			QuotaID: quotas[0].Id, AllocationID: 9001, EntryType: "usage", DeltaBytes: -2,
		})
	}
	entries = append(entries,
		model.QuotaLedgerEntry{IdempotencyKey: "batch-b-grant-1", OwnerUserID: ownerID, QuotaID: quotas[1].Id, EntryType: "quota_grant", DeltaBytes: 100},
		model.QuotaLedgerEntry{IdempotencyKey: "batch-b-grant-2", OwnerUserID: ownerID, QuotaID: quotas[1].Id, EntryType: "quota_grant", DeltaBytes: 200},
	)
	if err := db.Create(&entries).Error; err != nil {
		t.Fatal(err)
	}
	summaries, err := summarizeQuotaLedgers(db, []int{quotas[0].Id, quotas[1].Id}, true, 2)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := summaries[quotas[0].Id]
	if !ok {
		t.Fatal("missing summary for first quota")
	}
	if a.history.TotalEntries != quotaLedgerSummaryBatchSize+1 || a.history.ConsumptionBytes != 2*(quotaLedgerSummaryBatchSize+1) {
		t.Fatalf("first quota totals mismatch: %+v", a.history)
	}
	if a.netBalance != -2*(quotaLedgerSummaryBatchSize+1) || a.consumedByAlloc[9001] != 2*(quotaLedgerSummaryBatchSize+1) {
		t.Fatalf("first quota ledger balances mismatch: %+v", a)
	}
	if len(a.recent) != 2 || a.recent[0].QuotaID != quotas[0].Id || a.recent[1].QuotaID != quotas[0].Id {
		t.Fatalf("first quota recent history crossed quota boundary: %+v", a.recent)
	}
	b, ok := summaries[quotas[1].Id]
	if !ok {
		t.Fatal("missing summary for second quota")
	}
	if b.history.TotalEntries != 2 || b.grants != 300 || b.netBalance != 300 || len(b.recent) != 2 {
		t.Fatalf("second quota totals mismatch: %+v", b)
	}
	for _, entry := range b.recent {
		if entry.QuotaID != quotas[1].Id {
			t.Fatalf("second quota recent history crossed quota boundary: %+v", b.recent)
		}
	}
}
