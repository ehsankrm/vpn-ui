package database

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestNftQuotaEventMapperUsesExactGroupAndNftablesLedgerIdentity(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(22000, 0)
	account := model.Account{Email: "nft-mapper@example.test"}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	quota := model.Quota{OwnerUserID: 41, Name: "named-group-quota", GroupID: 17, State: model.QuotaStateActive, CreatedAt: 10}
	if err := db.Create(&quota).Error; err != nil {
		t.Fatal(err)
	}
	allocation := model.QuotaAllocation{QuotaID: quota.Id, AccountID: account.Id, GroupID: 17, AssignedBytes: 500, State: model.QuotaAllocationActive}
	if err := db.Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{LotKey: "nft-mapper-lot", QuotaID: quota.Id, OwnerUserID: 41,
		GrantedBytes: 500, AvailableBytes: 500, State: model.QuotaLotAvailable, CreatedAt: 10}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	journal := model.CollectorJournal{SourceID: 8, GenerationID: 9, EventKey: "nft-event-1",
		StreamKey: "nft:cumulative", Sequence: 1, ClientIdentity: account.Email, GroupID: 17,
		Direction: "up", Bytes: 125, ObservedAt: now.Unix(), PayloadHash: "nft-payload-hash"}
	batch := model.CollectorBatch{BatchKey: "nft-batch-1", SourceID: 8, GenerationID: 9,
		StreamKey: "nft:cumulative", FirstSequence: 1, LastSequence: 1, EventCount: 1, CreatedAt: now.Unix()}
	checkpoint := model.CollectorCheckpoint{SourceID: 8, GenerationID: 9, StreamKey: "nft:cumulative",
		LastSequence: 1, SnapshotJSON: `{"version":1,"clients":[]}`, UpdatedAt: now.Unix()}
	mapper := NftQuotaEventMapper{DB: db, Now: func() time.Time { return now }}
	commit, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey: "nft:local"},
		CollectorSourceBatch{Batch: batch, Checkpoint: checkpoint, Events: []model.CollectorJournal{journal}})
	if err != nil {
		t.Fatal(err)
	}
	if len(commit.Events) != 1 || len(commit.Events[0].Effects) != 1 {
		t.Fatalf("unexpected mapped events: %+v", commit.Events)
	}
	effect := commit.Events[0].Effects[0]
	if effect.QuotaID != quota.Id || effect.AllocationID != allocation.Id || effect.CreditLotID != lot.Id ||
		effect.AccountID != account.Id || effect.DeltaBytes != -125 || effect.EntryType != "usage" {
		t.Fatalf("wrong exact-group debit: %+v", effect)
	}
	if effect.IdempotencyKey != "nftables:8:9:nft-event-1:0" {
		t.Fatalf("wrong idempotency key: %s", effect.IdempotencyKey)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(effect.MetadataJSON), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["source"] != "nftables" || metadata["groupId"] != float64(17) {
		t.Fatalf("wrong ledger metadata: %+v", metadata)
	}
	if err := CommitQuotaBatch(db, commit); err != nil {
		t.Fatal(err)
	}
	var updated model.QuotaCreditLot
	if err := db.First(&updated, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if updated.AvailableBytes != 375 || updated.ConsumedBytes != 125 {
		t.Fatalf("wrong projected lot: %+v", updated)
	}
}

func TestNftQuotaEventMapperUnmappedRespectsGroupScope(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(25000, 0)
	account := model.Account{Email: "nft-multi-group@example.test", OwnerAdminID: 99, OwnerConfirmed: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	// Group 21 -> Quota 101 (Owner 6) via QuotaGroupScope, released allocation
	q1 := model.Quota{Id: 101, OwnerUserID: 6, Name: "q-g21", GroupID: 21, State: model.QuotaStateActive, CreatedAt: 10}
	// Group 22 -> Quota 102 (Owner 7) via QuotaGroupScope, expired allocation (newer id than alloc 1001)
	q2 := model.Quota{Id: 102, OwnerUserID: 7, Name: "q-g22", GroupID: 22, State: model.QuotaStateActive, CreatedAt: 20}
	// Group 24 -> Legacy quota without QuotaGroupScope rows (Owner 8)
	qLegacy := model.Quota{Id: 103, OwnerUserID: 8, Name: "q-g24-legacy", GroupID: 24, State: model.QuotaStateActive, CreatedAt: 30}
	for _, q := range []*model.Quota{&q1, &q2, &qLegacy} {
		if err := db.Create(q).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: q1.Id, GroupID: 21, CreatedAt: 10}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: q2.Id, GroupID: 22, CreatedAt: 20}).Error; err != nil {
		t.Fatal(err)
	}
	a1 := model.QuotaAllocation{Id: 1001, QuotaID: q1.Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: 21, AssignedBytes: 500, ConsumedBytes: 500, State: model.QuotaAllocationReleased}
	a2 := model.QuotaAllocation{Id: 1002, QuotaID: q2.Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: 22, AssignedBytes: 500, ConsumedBytes: 100, State: model.QuotaAllocationActive, ExpiresAt: now.Unix() - 10}
	aLegacy := model.QuotaAllocation{Id: 1003, QuotaID: qLegacy.Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: 0, AssignedBytes: 500, ConsumedBytes: 500, State: model.QuotaAllocationReleased}
	for _, a := range []*model.QuotaAllocation{&a1, &a2, &aLegacy} {
		if err := db.Create(a).Error; err != nil {
			t.Fatal(err)
		}
	}
	mapper := NftQuotaEventMapper{DB: db, Now: func() time.Time { return now }}
	commit, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey: "nft:local"}, CollectorSourceBatch{
		Events: []model.CollectorJournal{
			{SourceID: 1, GenerationID: 1, EventKey: "ev-g21", ClientIdentity: account.Email, GroupID: 21, Bytes: 100, ObservedAt: now.Unix()},
			{SourceID: 1, GenerationID: 1, EventKey: "ev-g22", ClientIdentity: account.Email, GroupID: 22, Bytes: 100, ObservedAt: now.Unix()},
			{SourceID: 1, GenerationID: 1, EventKey: "ev-g23-missing", ClientIdentity: account.Email, GroupID: 23, Bytes: 100, ObservedAt: now.Unix()},
			{SourceID: 1, GenerationID: 1, EventKey: "ev-g24-legacy", ClientIdentity: account.Email, GroupID: 24, Bytes: 100, ObservedAt: now.Unix()},
		},
	})
	if err != nil {
		t.Fatalf("MapBatch: %v", err)
	}
	check := func(idx, wantOwner, wantQuota, wantAlloc int, wantUnresolved bool, wantReason string) {
		t.Helper()
		eff := commit.Events[idx].Effects[0]
		if eff.EntryType != "usage_unmapped" || eff.OwnerUserID != wantOwner || eff.QuotaID != wantQuota || eff.AllocationID != wantAlloc {
			t.Fatalf("event %s mismatch: got owner=%d quota=%d alloc=%d (want %d/%d/%d)",
				commit.Events[idx].Journal.EventKey, eff.OwnerUserID, eff.QuotaID, eff.AllocationID, wantOwner, wantQuota, wantAlloc)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(eff.MetadataJSON), &meta); err != nil {
			t.Fatal(err)
		}
		if meta["needsReview"] != true || meta["ownerUnresolved"] != wantUnresolved || meta["reason"] != wantReason {
			t.Fatalf("event %s unexpected metadata: %+v", commit.Events[idx].Journal.EventKey, meta)
		}
	}
	check(0, 6, 101, 1001, false, "allocation_released")
	check(1, 7, 102, 1002, false, "allocation_expired")
	check(2, 0, 0, 0, true, "no_active_allocation")
	check(3, 8, 103, 1003, false, "allocation_released")
}

func TestNftQuotaEventMapperUnmappedFailsClosedOnScopeDBError(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(26000, 0)
	account := model.Account{Email: "nft-scope-err@example.test", OwnerAdminID: 99, OwnerConfirmed: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	q := model.Quota{Id: 201, OwnerUserID: 6, Name: "q-scope-err", GroupID: 21, State: model.QuotaStateActive, CreatedAt: 10}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	a := model.QuotaAllocation{Id: 2001, QuotaID: q.Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: 21, AssignedBytes: 500, ConsumedBytes: 500, State: model.QuotaAllocationReleased}
	if err := db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	// Introduce a real SQLite error on quota_group_scopes so HasTable() is true,
	// while querying quota_id fails deterministically instead of falling back to legacy.
	if err := db.Exec("DROP TABLE quota_group_scopes").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE quota_group_scopes (broken_col INTEGER)").Error; err != nil {
		t.Fatal(err)
	}
	mapper := NftQuotaEventMapper{DB: db, Now: func() time.Time { return now }}
	_, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey: "nft:local"}, CollectorSourceBatch{
		Events: []model.CollectorJournal{
			{SourceID: 1, GenerationID: 1, EventKey: "ev-scope-err", ClientIdentity: account.Email, GroupID: 21, Bytes: 100, ObservedAt: now.Unix()},
		},
	})
	if err == nil {
		t.Fatal("expected MapBatch to fail closed on quota_group_scopes DB error, got nil")
	}
}

func TestQuotaGroupScopeTableExistsDistinguishesDBError(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	exists, err := quotaGroupScopeTableExists(db)
	if err != nil || !exists {
		t.Fatalf("expected table to exist with nil err, got exists=%v err=%v", exists, err)
	}
	// Canceled context MUST return a real error, never (false, nil)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if ex, cerr := quotaGroupScopeTableExists(db.WithContext(canceledCtx)); cerr == nil || ex {
		t.Fatalf("expected error on canceled ctx, got exists=%v err=%v", ex, cerr)
	}
	// Dropping table legitimately returns (false, nil)
	if err := db.Exec("DROP TABLE quota_group_scopes").Error; err != nil {
		t.Fatal(err)
	}
	if ex, derr := quotaGroupScopeTableExists(db); derr != nil || ex {
		t.Fatalf("expected (false, nil) after dropping table, got exists=%v err=%v", ex, derr)
	}
	// Closed underlying sql.DB MUST return a real error, never (false, nil)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	if ex, serr := quotaGroupScopeTableExists(db); serr == nil || ex {
		t.Fatalf("expected error on closed DB, got exists=%v err=%v", ex, serr)
	}
}

func TestNftQuotaEventMapperExplicitScopeOverridesLegacyGroupID(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(27000, 0)
	account := model.Account{Email: "nft-scope-prio@example.test", OwnerAdminID: 99, OwnerConfirmed: true}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	// Legacy qt.GroupID is 22, but explicit QuotaGroupScope restricts it ONLY to group 21.
	q := model.Quota{Id: 301, OwnerUserID: 6, Name: "q-scope-only-21", GroupID: 22, State: model.QuotaStateActive, CreatedAt: 10}
	if err := db.Create(&q).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaGroupScope{QuotaID: q.Id, GroupID: 21, CreatedAt: 10}).Error; err != nil {
		t.Fatal(err)
	}
	a := model.QuotaAllocation{Id: 3001, QuotaID: q.Id, AccountID: account.Id, AccountEmail: account.Email, GroupID: 22, AssignedBytes: 500, ConsumedBytes: 500, State: model.QuotaAllocationReleased}
	if err := db.Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	mapper := NftQuotaEventMapper{DB: db, Now: func() time.Time { return now }}
	commit, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey: "nft:local"}, CollectorSourceBatch{
		Events: []model.CollectorJournal{
			{SourceID: 1, GenerationID: 1, EventKey: "ev-group-22-blocked", ClientIdentity: account.Email, GroupID: 22, Bytes: 100, ObservedAt: now.Unix()},
		},
	})
	if err != nil {
		t.Fatalf("MapBatch: %v", err)
	}
	eff := commit.Events[0].Effects[0]
	if eff.EntryType != "usage_unmapped" || eff.OwnerUserID != 0 || eff.QuotaID != 0 || eff.AllocationID != 0 {
		t.Fatalf("explicit scope must override legacy GroupID=22; got owner=%d quota=%d alloc=%d", eff.OwnerUserID, eff.QuotaID, eff.AllocationID)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(eff.MetadataJSON), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["needsReview"] != true || meta["ownerUnresolved"] != true || meta["reason"] != "no_active_allocation" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
}

func TestNftQuotaEventMapperUnmappedAccountQueryErrorFailsClosed(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	now := time.Unix(28000, 0)
	// Drop accounts table so ListRadiusQuotaCandidates returns ErrRecordNotFound/empty
	// and MapBatch hits First(&acc) with a real SQLite error (not ErrRecordNotFound).
	if err := db.Exec("DROP TABLE accounts").Error; err != nil {
		t.Fatal(err)
	}
	mapper := NftQuotaEventMapper{DB: db, Now: func() time.Time { return now }}
	_, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey: "nft:local"}, CollectorSourceBatch{
		Events: []model.CollectorJournal{
			{SourceID: 1, GenerationID: 1, EventKey: "ev-acc-db-err", ClientIdentity: "acc-err@example.test", GroupID: 21, Bytes: 100, ObservedAt: now.Unix()},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "no such table: accounts") {
		t.Fatalf("expected fail-closed accounts DB error, got %v", err)
	}
}

func TestNftQuotaEventMapperUnmappedOwnerResolutionErrorFailsClosed(t *testing.T) {
	db := radiusQuotaMapperTestDB(t)
	if err := db.AutoMigrate(&model.ResellerClient{}); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(29000, 0)
	account := model.Account{Email: "nft-ambig-owner@example.test", OwnerAdminID: 0, OwnerConfirmed: false}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	// Two conflicting reseller_clients rows force QuotaOwnerUserIDTx to return an error.
	if err := db.Create(&model.ResellerClient{UserId: 10, Email: account.Email}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerClient{UserId: 11, Email: strings.ToUpper(account.Email)}).Error; err != nil {
		t.Fatal(err)
	}
	mapper := NftQuotaEventMapper{DB: db, Now: func() time.Time { return now }}
	_, err := mapper.MapBatch(context.Background(), CollectorSourceDescriptor{SourceKey: "nft:local"}, CollectorSourceBatch{
		Events: []model.CollectorJournal{
			{SourceID: 1, GenerationID: 1, EventKey: "ev-owner-err", ClientIdentity: account.Email, GroupID: 21, Bytes: 100, ObservedAt: now.Unix()},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "resolve owner") {
		t.Fatalf("expected resolve owner error from QuotaOwnerUserIDTx, got %v", err)
	}
}
