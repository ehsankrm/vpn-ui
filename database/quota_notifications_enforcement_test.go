package database

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/gorm"
)

func openNotificationsEnforcementTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := openStagesEFGTestDB(t)
	if err := db.AutoMigrate(
		&model.TelegramManager{},
		&model.QuotaAlertSetting{},
		&model.QuotaNotification{},
	); err != nil {
		t.Fatalf("automigrate alert tables: %v", err)
	}
	return db
}

func TestQuotaAlertSettingsAllSevenEventsFailureRetryAndRBAC(t *testing.T) {
	db := openNotificationsEnforcementTestDB(t)
	now := time.Now().Unix()

	superAdmin := model.User{Id: 1, Username: "super", IsSuperAdmin: true}
	ownerA := model.User{Id: 2, Username: "resellerA", IsReseller: true}
	ownerB := model.User{Id: 3, Username: "resellerB", IsReseller: true}
	for _, u := range []model.User{superAdmin, ownerA, ownerB} {
		if err := db.Create(&u).Error; err != nil {
			t.Fatal(err)
		}
	}
	tgA, tgB := int64(111111), int64(222222)
	if err := db.Create(&model.TelegramManager{UserID: ownerA.Id, TelegramID: &tgA}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.TelegramManager{UserID: ownerB.Id, TelegramID: &tgB}).Error; err != nil {
		t.Fatal(err)
	}

	// Non-super-admin cannot change alert settings.
	if _, err := UpsertQuotaAlertSetting(db, &ownerA, QuotaAlertSettingInput{OwnerUserID: 0, VolumeAlertEnabled: false}); !errors.Is(err, ErrQuotaNotificationAccessDenied) {
		t.Fatalf("expected ErrQuotaNotificationAccessDenied for non-super-admin, got %v", err)
	}

	// SuperAdmin sets global default (10 GiB, 24h) and per-owner override for ownerA (20 GiB, 48h).
	if _, err := UpsertQuotaAlertSetting(db, &superAdmin, QuotaAlertSettingInput{
		OwnerUserID: 0, VolumeAlertEnabled: true, VolumeThresholdBytes: 10 << 30,
		ExpiryAlertEnabled: true, ExpiryThresholdSeconds: 86400,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := UpsertQuotaAlertSetting(db, &superAdmin, QuotaAlertSettingInput{
		OwnerUserID: ownerA.Id, VolumeAlertEnabled: true, VolumeThresholdBytes: 20 << 30,
		ExpiryAlertEnabled: true, ExpiryThresholdSeconds: 172800,
	}); err != nil {
		t.Fatal(err)
	}

	// Seed quota for ownerA with 15 GiB balance (<= 20 GiB override) and expiring in 30h (<= 48h override).
	qt := model.Quota{
		Id: 50, OwnerUserID: ownerA.Id, Name: "AlphaPool", GroupID: 1,
		State: model.QuotaStateActive, CreatedAt: now,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaCreditLot{
		LotKey: "lot-50", QuotaID: qt.Id, OwnerUserID: ownerA.Id,
		GrantedBytes: 15 << 30, AvailableBytes: 15 << 30, ExpiresAt: now + 30*3600, State: "available", CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "grant-50", OwnerUserID: ownerA.Id, QuotaID: qt.Id,
		EntryType: "grant", DeltaBytes: 15 << 30, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Evaluate threshold alerts: enqueues volume_low + expiry_soon once, idempotent on replay.
	n1, err := EvaluateQuotaThresholdAlerts(db, now)
	if err != nil || n1 != 2 {
		t.Fatalf("expected 2 threshold alerts, got %d err=%v", n1, err)
	}
	n2, err := EvaluateQuotaThresholdAlerts(db, now)
	if err != nil || n2 != 0 {
		t.Fatalf("expected 0 duplicate threshold alerts on replay, got %d err=%v", n2, err)
	}

	// Enqueue the remaining 5 required event types.
	otherEvents := []string{
		model.QuotaAlertEventCreated,
		model.QuotaAlertEventAutoRenewSuccess,
		model.QuotaAlertEventReserveSuccess,
		model.QuotaAlertEventAutoRenewFailed,
		model.QuotaAlertEventLimitsChanged,
	}
	for _, ev := range otherEvents {
		ok, err := EnqueueQuotaEventNotification(db, ev, qt.Id, qt.Name, ownerA.Id, "op-1", ev, "details")
		if err != nil || !ok {
			t.Fatalf("enqueue %s: ok=%v err=%v", ev, ok, err)
		}
	}

	// First dispatch fails -> all 7 marked 'failed' with LastError, never lost.
	sent, failed, err := DispatchPendingQuotaNotifications(db, 20, func(n model.QuotaNotification) error {
		return errors.New("telegram network timeout")
	})
	if err != nil || sent != 0 || failed != 7 {
		t.Fatalf("expected sent=0 failed=7, got sent=%d failed=%d err=%v", sent, failed, err)
	}

	// RBAC: ownerB cannot see ownerA's notifications or retry them.
	if _, err := ListQuotaNotifications(db, &ownerB, ownerA.Id, "all", 20, 0); !errors.Is(err, ErrQuotaNotificationAccessDenied) {
		t.Fatalf("expected cross-owner list denied, got %v", err)
	}
	rowsA, err := ListQuotaNotifications(db, &ownerA, 0, "failed", 20, 0)
	if err != nil || len(rowsA) != 7 {
		t.Fatalf("expected 7 failed notifications for ownerA, got %d err=%v", len(rowsA), err)
	}
	if err := RetryQuotaNotification(db, &ownerB, rowsA[0].Id); !errors.Is(err, ErrQuotaNotificationAccessDenied) {
		t.Fatalf("expected cross-owner retry denied, got %v", err)
	}

	// Retry and dispatch successfully.
	for _, r := range rowsA {
		if err := RetryQuotaNotification(db, &ownerA, r.Id); err != nil {
			t.Fatalf("retry %d: %v", r.Id, err)
		}
	}
	sent2, failed2, err := DispatchPendingQuotaNotifications(db, 20, func(n model.QuotaNotification) error {
		if n.RecipientTelegramID != 111111 {
			return errors.New("wrong recipient")
		}
		return nil
	})
	if err != nil || sent2 != 7 || failed2 != 0 {
		t.Fatalf("expected sent=7 failed=0 after retry, got sent=%d failed=%d err=%v", sent2, failed2, err)
	}
}

func TestQuotaBackendEnforcementLimitsConcurrencyAndUnusedRefund(t *testing.T) {
	db := openNotificationsEnforcementTestDB(t)
	now := time.Now().Unix()
	const oneGiB = int64(1) << 30

	owner := model.User{Id: 10, Username: "owner10", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageGTestInboundGroupMapping(t, db, 3, owner.Id)
	// Quota with MaxClients=2, Free=10 GiB, SpeedDown=20 Mbps (2,500,000 B/s).
	qt := model.Quota{
		Id: 70, OwnerUserID: owner.Id, Name: "EnforcedQuota", GroupID: 1_000_003,
		MaxClients: 2, SpeedLimitDownBytesPerSecond: 2500000, SpeedLimitUpBytesPerSecond: 1250000,
		State: model.QuotaStateActive, CreatedAt: now,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaCreditLot{
		LotKey: "lot-70", QuotaID: qt.Id, OwnerUserID: owner.Id,
		GrantedBytes: 10 * oneGiB, AvailableBytes: 10 * oneGiB, State: "available", CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "grant-70", OwnerUserID: owner.Id, QuotaID: qt.Id,
		EntryType: "grant", DeltaBytes: 10 * oneGiB, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Create 4 accounts; concurrently attempt to enforce creation of 4 clients (6 GiB each or 3 GiB each).
	emails := []string{"c1@test", "c2@test", "c3@test", "c4@test"}
	for i, em := range emails {
		if err := db.Create(&model.Account{Id: 100 + i, Email: em, OwnerAdminID: owner.Id}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.AccountGroup{AccountID: 100 + i, GroupID: 1_000_003}).Error; err != nil { t.Fatal(err) }
	}

	var succeeded atomic.Int32
	var wg sync.WaitGroup
	for _, em := range emails {
		email := em
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := LockQuotaMutation()
			defer unlock()
			err := db.Transaction(func(tx *gorm.DB) error {
				highSpeed := 999999.0 // must be capped by quota SpeedLimit!
				clients := []model.Client{{Email: email, TotalGB: 4 * oneGiB, SpeedLimitDown: &highSpeed}}
				if err := EnforceQuotaClientCreateTx(tx, owner.Id, 1_000_003, clients, "op-"+email); err != nil {
					return err
				}
				// Verify speed cap was applied to client.
				wantMaxKB := float64(2500000) / 1024.0
				if clients[0].SpeedLimitDown == nil || *clients[0].SpeedLimitDown > wantMaxKB {
					return errors.New("speed cap not applied")
				}
				return nil
			})
			if err == nil {
				succeeded.Add(1)
			}
		}()
	}
	wg.Wait()

	// MaxClients=2 AND 10 GiB free (4 GiB each -> max 2 fit): at most 2 can succeed!
	if succeeded.Load() != 2 {
		t.Fatalf("expected exactly 2 concurrent client creations to succeed (MaxClients=2, Free=10GiB), got %d", succeeded.Load())
	}

	// Simulate 1 GiB consumed on one of the winning allocations, then delete/refund -> ONLY 3 GiB unused refunded!
	var allocC1 model.QuotaAllocation
	if err := db.Where("quota_id = ? AND state = ?", qt.Id, "active").Order("id ASC").First(&allocC1).Error; err != nil {
		t.Fatal(err)
	}
	ensureStageEInboundGroupMapping(t, db, 3)

	if err := db.Transaction(func(tx *gorm.DB) error {
		return RecordCoreQuotaLedgerTx(tx, "consume-c1", []*xray.ClientTraffic{{
			Email: allocC1.AccountEmail, InboundId: 3, Up: oneGiB / 2, Down: oneGiB / 2,
		}})
	}); err != nil {
		t.Fatal(err)
	}
	var refunded int64
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		refunded, err = RefundQuotaClientAllocationTx(tx, qt.Id, allocC1.AccountEmail, "client_deleted", "del-c1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if refunded != 3*oneGiB {
		t.Fatalf("expected 3 GiB unused refunded, got %d", refunded)
	}
	// Replay refund -> 0 (no double refund).
	var refunded2 int64
	_ = db.Transaction(func(tx *gorm.DB) error {
		var err error
		refunded2, err = RefundQuotaClientAllocationTx(tx, qt.Id, allocC1.AccountEmail, "client_deleted", "del-c1")
		return err
	})
	if refunded2 != 0 {
		t.Fatalf("expected 0 on replay refund, got %d", refunded2)
	}

	// Verify accounting balance: 10 GiB granted - 1 GiB consumed = 9 GiB total balance.
	dash, err := GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash.Quotas) != 1 || !dash.Quotas[0].AccountingBalanced || dash.Quotas[0].TotalBalanceBytes != 9*oneGiB {
		t.Fatalf("expected balanced 9 GiB total balance, got %+v err=%v", dash, err)
	}
}

func TestQuotaDashboardDetailsAndAccountingIdentity(t *testing.T) {
	db := openNotificationsEnforcementTestDB(t)
	now := time.Now().Unix()
	const oneGiB = int64(1) << 30

	// Seed exact example from spec:
	// Total=500 GiB, Consumed=120 GiB -> Balance=380 GiB
	// ClientRemaining=300 GiB, Unallocated=80 GiB, MaxClients=50, Clients=32 -> RemainingCapacity=18
	// Speed=20 Mbps (2,500,000 B/s)
	owner := model.User{Id: 20, Username: "spec-admin", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	qt := model.Quota{
		Id: 80, OwnerUserID: owner.Id, Name: "Spec500G", GroupID: 1,
		MaxClients: 50, SpeedLimitDownBytesPerSecond: 2500000, SpeedLimitUpBytesPerSecond: 2500000,
		State: model.QuotaStateActive, CreatedAt: now,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaCreditLot{
		LotKey: "lot-80", QuotaID: qt.Id, OwnerUserID: owner.Id,
		GrantedBytes: 500 * oneGiB, AvailableBytes: 80 * oneGiB, State: "available", CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "grant-80", OwnerUserID: owner.Id, QuotaID: qt.Id,
		EntryType: "grant", DeltaBytes: 500 * oneGiB, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "usage-80", OwnerUserID: owner.Id, QuotaID: qt.Id,
		EntryType: "usage_debit", DeltaBytes: -(120 * oneGiB), CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	// 32 active client allocations totaling 420 GiB assigned, 120 GiB consumed -> 300 GiB remaining.
	for i := 0; i < 32; i++ {
		consumed := int64(0)
		assigned := 10 * oneGiB
		if i == 0 {
			assigned = 110 * oneGiB
			consumed = 120*oneGiB - 10*oneGiB // just keep sum assigned=420, sum consumed=120
			// simpler: i==0 assigned=200 GiB, consumed=120 GiB (remaining 80 GiB); i=1..31 assigned=220 GiB? Wait:
		}
		_ = consumed
		_ = assigned
	}
	// Exact clean split: 1 client with 120 GiB consumed out of 130 GiB (10 GiB rem), plus 31 clients with ~9.35 GiB? Keep integer GiB:
	// i==0: assigned=130 GiB, consumed=120 GiB (rem=10 GiB); i=1..29 (29 clients): assigned=10 GiB (rem=290 GiB); i=30..31 (2 clients): assigned=0 GiB (rem=0).
	// Total clients=32, sum(assigned)=420 GiB, sum(consumed)=120 GiB, sum(rem)=300 GiB!
	for i := 0; i < 32; i++ {
		assigned := 10 * oneGiB
		consumed := int64(0)
		if i == 0 {
			assigned = 130 * oneGiB
			consumed = 120 * oneGiB
		} else if i >= 30 {
			assigned = 0
		}
		if err := db.Create(&model.QuotaAllocation{
			QuotaID: qt.Id, AccountID: 500 + i, AccountEmail: "u" + string(rune('a'+i%26)) + string(rune('0'+i/26)) + "@test",
			GroupID: 1, AssignedBytes: assigned, ConsumedBytes: consumed, State: model.QuotaAllocationActive, CreatedAt: now,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	details, err := GetQuotaDetails(db, &owner, qt.Id)
	if err != nil {
		t.Fatalf("GetQuotaDetails: %v", err)
	}
	q := details.Quota
	if !q.AccountingBalanced || q.InvariantDeltaBytes != 0 {
		t.Fatalf("expected balanced invariant, got %+v", q)
	}
	if q.TotalBalanceBytes != 380*oneGiB || q.UnallocatedBalanceBytes != 80*oneGiB || q.ClientRealRemainingBytes != 300*oneGiB {
		t.Fatalf("unexpected balances: total=%d unalloc=%d clientRem=%d", q.TotalBalanceBytes, q.UnallocatedBalanceBytes, q.ClientRealRemainingBytes)
	}
	if q.ClientCount != 32 || q.MaxClients != 50 || q.RemainingClientCapacity != 18 {
		t.Fatalf("unexpected client capacity: count=%d max=%d rem=%d", q.ClientCount, q.MaxClients, q.RemainingClientCapacity)
	}
}

func TestQuotaUpdateClientAndDeleteRefundEnforcement(t *testing.T) {
	db := openNotificationsEnforcementTestDB(t)
	now := time.Now().Unix()
	const oneGiB = int64(1) << 30

	owner := model.User{Id: 30, Username: "upd-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	qt := model.Quota{
		Id: 90, OwnerUserID: owner.Id, Name: "UpdateQuota", GroupID: 505,
		MaxClients: 1, SpeedLimitDownBytesPerSecond: 1024000, SpeedLimitUpBytesPerSecond: 512000,
		State: model.QuotaStateActive, CreatedAt: now,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaCreditLot{
		LotKey: "lot-90", QuotaID: qt.Id, OwnerUserID: owner.Id,
		GrantedBytes: 10 * oneGiB, AvailableBytes: 10 * oneGiB, State: "available", CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "grant-90", OwnerUserID: owner.Id, QuotaID: qt.Id,
		EntryType: "grant", DeltaBytes: 10 * oneGiB, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.Inbound{}, &model.AccountInbound{}, &model.ClientGroup{}, &model.GroupInbound{}, &model.AccountGroup{}); err != nil { t.Fatal(err) }
	if err := db.Create(&model.ClientGroup{ID: 505, Name: "update-group"}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.GroupInbound{GroupID: 505, InboundID: 5}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.Account{Id: 701, Email: "upd@test", OwnerAdminID: owner.Id}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountGroup{AccountID: 701, GroupID: 505}).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.AccountInbound{AccountId: 701, InboundId: 5}).Error; err != nil { t.Fatal(err) }

	okDown := 1000.0
	okUp := 500.0
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientCreateForGroupTx(tx, owner.Id, 505, []model.Client{{
			Email: "upd@test", TotalGB: 4 * oneGiB, Enable: true,
			SpeedLimitDown: &okDown, SpeedLimitUp: &okUp,
		}}, "create-upd")
	}); err != nil {
		t.Fatalf("create failed: %v", err)
	}

	// 1. Speed limit exceeding quota cap must fail.
	tooFast := 2000.0
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientUpdateTx(tx, 505,
			model.Client{Email: "upd@test", TotalGB: 4 * oneGiB, Enable: true},
			model.Client{Email: "upd@test", TotalGB: 4 * oneGiB, Enable: true, SpeedLimitDown: &tooFast, SpeedLimitUp: &okUp},
			"spd-fail")
	}); !errors.Is(err, ErrQuotaSpeedLimitExceeded) {
		t.Fatalf("expected ErrQuotaSpeedLimitExceeded, got %v", err)
	}

	// 2. Increasing volume beyond remaining 6 GiB free balance must fail.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientUpdateTx(tx, 505,
			model.Client{Email: "upd@test", TotalGB: 4 * oneGiB, Enable: true},
			model.Client{Email: "upd@test", TotalGB: 12 * oneGiB, Enable: true, SpeedLimitDown: &okDown, SpeedLimitUp: &okUp},
			"vol-fail")
	}); !errors.Is(err, ErrQuotaInsufficientBalance) {
		t.Fatalf("expected ErrQuotaInsufficientBalance, got %v", err)
	}

	// 3. Valid increase 4 GiB -> 6 GiB succeeds (free becomes 4 GiB).
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientUpdateTx(tx, 505,
			model.Client{Email: "upd@test", TotalGB: 4 * oneGiB, Enable: true},
			model.Client{Email: "upd@test", TotalGB: 6 * oneGiB, Enable: true, SpeedLimitDown: &okDown, SpeedLimitUp: &okUp},
			"vol-inc")
	}); err != nil {
		t.Fatalf("valid volume increase failed: %v", err)
	}

	// 4. Consume 2 GiB, then reduce 6 GiB -> 3 GiB: only unused 3 GiB (out of 4 GiB unused) is refunded.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return RecordCoreQuotaLedgerTx(tx, "consume-upd", []*xray.ClientTraffic{{
			Email: "upd@test", InboundId: 5, Up: oneGiB, Down: oneGiB,
		}})
	}); err != nil {
		t.Fatal(err)
	}
	var debugAllocation model.QuotaAllocation
	if err := db.Where("account_email = ?", "upd@test").First(&debugAllocation).Error; err != nil { t.Fatal(err) }
	var debugSources []model.QuotaAllocationSource
	if err := db.Where("allocation_id = ?", debugAllocation.Id).Order("id ASC").Find(&debugSources).Error; err != nil { t.Fatal(err) }
	t.Logf("before volume reduce: allocation=%+v sourceSlices=%+v", debugAllocation, debugSources)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientUpdateTx(tx, 505,
			model.Client{Email: "upd@test", TotalGB: 6 * oneGiB, Enable: true},
			model.Client{Email: "upd@test", TotalGB: 3 * oneGiB, Enable: true, SpeedLimitDown: &okDown, SpeedLimitUp: &okUp},
			"vol-dec")
	}); err != nil {
		t.Fatalf("volume reduce failed: %v", err)
	}

	// 5. Delete the commercial group membership, then refund the remaining 1 GiB unused.
	var r1, r2 int64
	if err := db.Where("account_id = ? AND group_id = ?", 701, 505).Delete(&model.AccountGroup{}).Error; err != nil { t.Fatal(err) }
	if err := db.Where("account_id = ? AND inbound_id = ?", 701, 5).Delete(&model.AccountInbound{}).Error; err != nil { t.Fatal(err) }
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		r1, err = RefundQuotaClientByEmailTx(tx, 505, "upd@test", "client_deleted", "del-upd-1")
		return err
	}); err != nil || r1 != oneGiB {
		t.Fatalf("expected 1 GiB refund on delete, got %d err=%v", r1, err)
	}
	_ = db.Transaction(func(tx *gorm.DB) error {
		var err error
		r2, err = RefundQuotaClientByEmailTx(tx, 505, "upd@test", "client_deleted", "del-upd-1")
		return err
	})
	if r2 != 0 {
		t.Fatalf("expected 0 on replay delete refund, got %d", r2)
	}

	// Total balance = 10 GiB granted - 2 GiB consumed = 8 GiB, all in unallocated lots, AccountingBalanced == true.
	dash, err := GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash.Quotas) != 1 || !dash.Quotas[0].AccountingBalanced ||
		dash.Quotas[0].TotalBalanceBytes != 8*oneGiB || dash.Quotas[0].UnallocatedBalanceBytes != 8*oneGiB {
		t.Fatalf("expected balanced 8 GiB after update+consume+reduce+delete, got %+v err=%v", dash, err)
	}
}

func TestEnforceQuotaClientUpdateSpeedLimitsConsistency(t *testing.T) {
	db := openNotificationsEnforcementTestDB(t)
	const oneGiB int64 = 1024 * 1024 * 1024
	owner := model.User{Username: "speed-owner", Password: "x", Enable: true, IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	qt := model.Quota{
		OwnerUserID:                  owner.Id,
		Name:                         "SpeedCap",
		GroupID:                      9,
		MaxClients:                   5,
		SpeedLimitDownBytesPerSecond: 2048 * 1024, // 2048 KB/s
		SpeedLimitUpBytesPerSecond:   1024 * 1024, // 1024 KB/s
		State:                        model.QuotaStateActive,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaCreditLot{
		LotKey: "lot-speed", QuotaID: qt.Id, OwnerUserID: owner.Id, GrantedBytes: 10 * oneGiB, AvailableBytes: 10 * oneGiB, State: "available",
	}).Error; err != nil {
		t.Fatal(err)
	}
	acc := model.Account{Email: "spd@test", OwnerAdminID: owner.Id, Enable: true}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	if err := EnforceQuotaClientCreateTx(db, owner.Id, 9, []model.Client{{Email: "spd@test", TotalGB: oneGiB}}, "spd-create"); err != nil {
		t.Fatal(err)
	}

	f := func(v float64) *float64 { return &v }
	// 1. nil and 0 speeds on Update should clamp to quota cap rather than rejecting legacy/unset clients.
	if err := EnforceQuotaClientUpdateTx(db, 9, model.Client{Email: "spd@test", TotalGB: oneGiB}, model.Client{Email: "spd@test", TotalGB: oneGiB, Enable: true, SpeedLimitDown: nil, SpeedLimitUp: f(0)}, "spd-nil-zero"); err != nil {
		t.Fatalf("expected nil/0 speed update to clamp cleanly, got: %v", err)
	}
	var updatedAcc model.Account
	if err := db.First(&updatedAcc, acc.Id).Error; err != nil || updatedAcc.SpeedLimitDown == nil || *updatedAcc.SpeedLimitDown != 2048 || updatedAcc.SpeedLimitUp == nil || *updatedAcc.SpeedLimitUp != 1024 {
		t.Fatalf("expected clamped account speeds 2048/1024, got down=%v up=%v err=%v", updatedAcc.SpeedLimitDown, updatedAcc.SpeedLimitUp, err)
	}

	// 2. Negative speed must be rejected.
	if err := EnforceQuotaClientUpdateTx(db, 9, model.Client{Email: "spd@test", TotalGB: oneGiB}, model.Client{Email: "spd@test", TotalGB: oneGiB, Enable: true, SpeedLimitDown: f(-1)}, "spd-neg"); err == nil {
		t.Fatal("expected negative speed to be rejected")
	}

	// 3. Speed > cap must be rejected.
	if err := EnforceQuotaClientUpdateTx(db, 9, model.Client{Email: "spd@test", TotalGB: oneGiB}, model.Client{Email: "spd@test", TotalGB: oneGiB, Enable: true, SpeedLimitDown: f(3000), SpeedLimitUp: f(512)}, "spd-over"); !errors.Is(err, ErrQuotaSpeedLimitExceeded) {
		t.Fatalf("expected ErrQuotaSpeedLimitExceeded, got %v", err)
	}

	// 4. Speed <= cap must succeed.
	if err := EnforceQuotaClientUpdateTx(db, 9, model.Client{Email: "spd@test", TotalGB: oneGiB}, model.Client{Email: "spd@test", TotalGB: oneGiB, Enable: true, SpeedLimitDown: f(1024), SpeedLimitUp: f(512)}, "spd-ok"); err != nil {
		t.Fatalf("expected speed within cap to succeed, got %v", err)
	}
}

func TestOutboxAtomicClaimAndUnknownManualResendOnly(t *testing.T) {
	db := openNotificationsEnforcementTestDB(t)
	now := time.Now().Unix()

	owner := model.User{Id: 50, Username: "outbox-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	n := model.QuotaNotification{
		IdempotencyKey:      "ambig-1",
		OwnerUserID:         owner.Id,
		QuotaID:             1,
		EventType:           model.QuotaAlertEventLimitsChanged,
		RecipientTelegramID: 998877,
		Message:             "test ambiguous delivery",
		State:               model.QuotaNotificationPending,
		CreatedAt:           now,
	}
	if err := db.Create(&n).Error; err != nil {
		t.Fatal(err)
	}

	// Ambiguous error must mark notification unknown and prevent automatic retry.
	sent, failed, err := DispatchPendingQuotaNotifications(db, 10, func(msg model.QuotaNotification) error {
		return ErrAmbiguousNotificationDelivery
	})
	if err != nil || sent != 0 || failed != 1 {
		t.Fatalf("unexpected dispatch result: sent=%d failed=%d err=%v", sent, failed, err)
	}

	var got model.QuotaNotification
	if err := db.First(&got, n.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.State != model.QuotaNotificationUnknown {
		t.Fatalf("expected state unknown, got %q", got.State)
	}

	// Automatic dispatch must NOT retry unknown notifications.
	sent2, failed2, err := DispatchPendingQuotaNotifications(db, 10, func(msg model.QuotaNotification) error {
		t.Fatal("unknown notification must not be auto-retried")
		return nil
	})
	if err != nil || sent2 != 0 || failed2 != 0 {
		t.Fatalf("expected 0 auto-retries for unknown state, got sent=%d failed=%d err=%v", sent2, failed2, err)
	}

	// Manual resend resets unknown -> pending, and next dispatch delivers it once.
	if err := RetryQuotaNotification(db, &owner, n.Id); err != nil {
		t.Fatalf("RetryQuotaNotification failed: %v", err)
	}
	sent3, failed3, err := DispatchPendingQuotaNotifications(db, 10, func(msg model.QuotaNotification) error {
		return nil
	})
	if err != nil || sent3 != 1 || failed3 != 0 {
		t.Fatalf("expected manual resend to succeed: sent=%d failed=%d err=%v", sent3, failed3, err)
	}
}

func TestOutboxCrashWhileSendingRecoveryAndRBACIdempotency(t *testing.T) {
	db := openNotificationsEnforcementTestDB(t)
	now := time.Now().Unix()

	owner := model.User{Id: 51, Username: "crash-owner", IsReseller: true}
	otherOwner := model.User{Id: 52, Username: "other-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&otherOwner).Error; err != nil {
		t.Fatal(err)
	}

	// Simulate crash leaving a row stuck in 'sending' 5 minutes ago.
	stale := model.QuotaNotification{
		IdempotencyKey:      "crash-sending-1",
		OwnerUserID:         owner.Id,
		QuotaID:             1,
		EventType:           model.QuotaAlertEventLimitsChanged,
		RecipientTelegramID: 556677,
		Message:             "interrupted send",
		State:               model.QuotaNotificationSending,
		CreatedAt:           now - 300,
		UpdatedAt:           now - 300,
	}
	if err := db.Create(&stale).Error; err != nil {
		t.Fatal(err)
	}

	// Before recovery, dispatcher must NOT blindly re-send 'sending'.
	s0, f0, err := DispatchPendingQuotaNotifications(db, 10, func(msg model.QuotaNotification) error {
		t.Fatal("stale sending notification must not be blindly re-sent")
		return nil
	})
	if err != nil || s0 != 0 || f0 != 0 {
		t.Fatalf("unexpected dispatch before recovery: sent=%d failed=%d err=%v", s0, f0, err)
	}

	// Startup/periodic recovery transitions stale 'sending' -> 'unknown'.
	recovered, err := RecoverStaleSendingQuotaNotifications(db, 2*time.Minute)
	if err != nil || recovered != 1 {
		t.Fatalf("expected 1 recovered stale sending notification, got %d err=%v", recovered, err)
	}
	var got model.QuotaNotification
	if err := db.First(&got, stale.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.State != model.QuotaNotificationUnknown || got.LastError == "" {
		t.Fatalf("expected unknown state with last_error after recovery, got state=%q err=%q", got.State, got.LastError)
	}

	// Cross-owner manual retry must be rejected.
	if err := RetryQuotaNotification(db, &otherOwner, stale.Id); !errors.Is(err, ErrQuotaNotificationAccessDenied) {
		t.Fatalf("expected ErrQuotaNotificationAccessDenied for other owner, got %v", err)
	}

	// Owner manual retry -> pending -> sent -> second retry rejected (idempotent).
	if err := RetryQuotaNotification(db, &owner, stale.Id); err != nil {
		t.Fatalf("owner RetryQuotaNotification failed: %v", err)
	}
	s1, f1, err := DispatchPendingQuotaNotifications(db, 10, func(msg model.QuotaNotification) error {
		return nil
	})
	if err != nil || s1 != 1 || f1 != 0 {
		t.Fatalf("expected 1 sent after manual retry, got sent=%d failed=%d err=%v", s1, f1, err)
	}
	if err := RetryQuotaNotification(db, &owner, stale.Id); err == nil {
		t.Fatal("expected error when retrying an already sent notification")
	}
}


func TestEvaluateQuotaThresholdAlertsReturnsOutboxInsertErrors(t *testing.T) {
	db := openNotificationsEnforcementTestDB(t)
	now := time.Now().Unix()
	owner := model.User{Id: 88, Username: "alert-error-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	qt := model.Quota{Id: 880, OwnerUserID: owner.Id, Name: "LowBalance", GroupID: 8, State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaCreditLot{LotKey: "alert-error-lot", QuotaID: qt.Id, OwnerUserID: owner.Id, GrantedBytes: 1, AvailableBytes: 1, State: model.QuotaLotAvailable, CreatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{IdempotencyKey: "alert-error-grant", OwnerUserID: owner.Id, QuotaID: qt.Id, EntryType: "grant", DeltaBytes: 1, CreatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TRIGGER reject_quota_alert_insert BEFORE INSERT ON quota_notifications BEGIN SELECT RAISE(ABORT, 'injected outbox failure'); END").Error; err != nil {
		t.Fatal(err)
	}
	enqueued, err := EvaluateQuotaThresholdAlerts(db, now)
	if err == nil || !strings.Contains(err.Error(), "enqueue volume alert for quota 880") {
		t.Fatalf("expected surfaced volume outbox error, enqueued=%d err=%v", enqueued, err)
	}
}


func TestQuotaDashboardLedgerSummaryUsesBoundedBatches(t *testing.T) {
	db := openNotificationsEnforcementTestDB(t)
	now := time.Now().Unix()
	const entryCount = quotaLedgerSummaryBatchSize*2 + 17
	owner := model.User{Id: 991, Username: "ledger-batch-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	qt := model.Quota{Id: 991, OwnerUserID: owner.Id, Name: "BatchLedger", GroupID: 1, State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&qt).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaCreditLot{LotKey:"batch-ledger-lot", QuotaID:qt.Id, OwnerUserID:owner.Id, GrantedBytes:entryCount, AvailableBytes:entryCount, State:"available", CreatedAt:now}).Error; err != nil { t.Fatal(err) }
	entries := make([]model.QuotaLedgerEntry, entryCount)
	for i := range entries {
		entries[i] = model.QuotaLedgerEntry{
			IdempotencyKey: fmt.Sprintf("batch-ledger-%d", i+1), OwnerUserID:owner.Id, QuotaID:qt.Id,
			EntryType:"grant", DeltaBytes:1, CreatedAt:now+int64(i),
		}
	}
	if err := db.CreateInBatches(&entries, 200).Error; err != nil { t.Fatal(err) }

	withoutHistory, err := GetQuotaDashboard(db, &model.User{Id:1, IsSuperAdmin:true}, 0, false, 7)
	if err != nil { t.Fatal(err) }
	if len(withoutHistory.Quotas)!=1 { t.Fatalf("expected one quota, got %d",len(withoutHistory.Quotas)) }
	row := withoutHistory.Quotas[0]
	if row.History.TotalEntries != entryCount || row.TotalBalanceBytes != entryCount || !row.AccountingBalanced {
		t.Fatalf("full ledger accounting lost across batches: entries=%d balance=%d balanced=%v",row.History.TotalEntries,row.TotalBalanceBytes,row.AccountingBalanced)
	}
	if len(row.RecentEntries)!=0 { t.Fatalf("history disabled must not retain recent entries, got %d",len(row.RecentEntries)) }

	withHistory, err := GetQuotaDashboard(db, &model.User{Id:1, IsSuperAdmin:true}, 0, true, 7)
	if err != nil { t.Fatal(err) }
	row = withHistory.Quotas[0]
	if row.History.TotalEntries != entryCount || len(row.RecentEntries)!=7 {
		t.Fatalf("expected complete summary and 7 recent entries, got total=%d recent=%d",row.History.TotalEntries,len(row.RecentEntries))
	}
	if row.RecentEntries[0].Id <= row.RecentEntries[6].Id {
		t.Fatalf("recent entries must remain newest-first: first=%d last=%d",row.RecentEntries[0].Id,row.RecentEntries[6].Id)
	}
}
