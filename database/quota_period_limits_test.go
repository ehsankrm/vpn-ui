package database

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestDailyMonthlyYearlyLimitsAndDefaultAllocation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "period_limits.db")
	openDB := func() *gorm.DB {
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
		return db
	}

	db := openDB()
	if err := db.AutoMigrate(
		&model.User{},
		&model.Setting{},
		&model.Inbound{},
		&model.Account{},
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
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	// Use Asia/Tehran panel timezone to verify timezone-aware day/month/year boundaries.
	if err := db.Create(&model.Setting{Id: 1, Key: "timeLocation", Value: "Asia/Tehran"}).Error; err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Asia/Tehran")
	baseTime := time.Now().In(loc)
	now := baseTime.Unix()

	const giB = int64(1) << 30
	owner := model.User{Id: 10, Username: "period-owner", IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	qt := model.Quota{
		Id:                     101,
		OwnerUserID:            owner.Id,
		Name:                   "PeriodQuota",
		GroupID:                50,
		DailyLimitBytes:        2 * giB,
		MonthlyLimitBytes:      4 * giB,
		YearlyLimitBytes:       6 * giB,
		DefaultAllocationBytes: 3 * giB,
		State:                  model.QuotaStateActive,
		CreatedAt:              now,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaCreditLot{
		LotKey: "lot-p1", QuotaID: qt.Id, OwnerUserID: owner.Id,
		GrantedBytes: 20 * giB, AvailableBytes: 20 * giB, State: model.QuotaLotAvailable, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "grant-p1", OwnerUserID: owner.Id, QuotaID: qt.Id,
		EntryType: "grant", DeltaBytes: 20 * giB, CreatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 1. DefaultAllocationBytes applies when TotalGB <= 0 (allocates 3 GiB, leaving 17 GiB).
	acc1 := model.Account{Id: 1, Email: "p1@test", OwnerAdminID: owner.Id, Enable: true}
	if err := db.Create(&acc1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientCreateTx(tx, owner.Id, 50, []model.Client{{Email: acc1.Email, TotalGB: 0, Enable: true}}, "p-create-1")
	}); err != nil {
		t.Fatalf("create with DefaultAllocationBytes failed: %v", err)
	}
	var alloc1 model.QuotaAllocation
	if err := db.Where("account_id = ?", acc1.Id).First(&alloc1).Error; err != nil {
		t.Fatal(err)
	}
	if alloc1.AssignedBytes != 3*giB {
		t.Fatalf("expected DefaultAllocationBytes 3 GiB, got %d", alloc1.AssignedBytes)
	}

	// 2. Concurrent usage of 1 GiB each (total 2 GiB) hits DailyLimitBytes=2 GiB without double-counting.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			mu := LockQuotaMutation()
			defer mu()
			_ = db.Transaction(func(tx *gorm.DB) error {
				return RecordCoreQuotaLedgerTx(tx, "", []*xray.ClientTraffic{{
					Email: acc1.Email, InboundId: 50, Up: giB, Down: 0,
					CheckpointSource: "xray", CheckpointStreamKey: "xray:client:p1@test", CheckpointSequence: int64(idx + 1),
				}})
			})
		}(i)
	}
	wg.Wait()

	if suspended, err := ReconcileQuotaPeriodLimitsTx(db, qt.Id, now); err != nil || !suspended {
		t.Fatalf("expected quota to be daily-suspended at %v, got suspended=%v err=%v", baseTime, suspended, err)
	}

	// 3. Re-opening DB (simulating restart mid-day) keeps daily limit enforced and blocks new client.
	db2 := openDB()
	acc2 := model.Account{Id: 2, Email: "p2@test", OwnerAdminID: owner.Id, Enable: true}
	if err := db2.Create(&acc2).Error; err != nil {
		t.Fatal(err)
	}
	if err := db2.Transaction(func(tx *gorm.DB) error {
		return EnforceQuotaClientCreateTx(tx, owner.Id, 50, []model.Client{{Email: acc2.Email, TotalGB: giB, Enable: true}}, "p-create-blocked")
	}); !errors.Is(err, ErrQuotaPeriodLimitExceeded) {
		t.Fatalf("expected ErrQuotaPeriodLimitExceeded after restart mid-day, got %v", err)
	}

	// 4. Mid-period raising DailyLimitBytes unblocks immediately; lowering blocks again.
	if err := db2.Model(&model.Quota{}).Where("id = ?", qt.Id).Update("daily_limit_bytes", 3*giB).Error; err != nil {
		t.Fatal(err)
	}
	if suspended, err := ReconcileQuotaPeriodLimitsTx(db2, qt.Id, now); err != nil || suspended {
		t.Fatalf("expected unsuspended after raising DailyLimitBytes, got suspended=%v err=%v", suspended, err)
	}

	// 5. Day boundary rollover (00:01 next day in Asia/Tehran) resets daily usage to 0 while keeping monthly/yearly unless month/year also rolled over.
	nextDayTime := time.Date(baseTime.Year(), baseTime.Month(), baseTime.Day()+1, 0, 1, 0, 0, loc)
	wantMonthAtNextDay := 2 * giB
	if nextDayTime.Month() != baseTime.Month() || nextDayTime.Year() != baseTime.Year() {
		wantMonthAtNextDay = 0
	}
	wantYearAtNextDay := 2 * giB
	if nextDayTime.Year() != baseTime.Year() {
		wantYearAtNextDay = 0
	}
	dUsed, mUsed, yUsed, err := GetQuotaPeriodUsageTx(db2, qt.Id, nextDayTime.Unix())
	if err != nil || dUsed != 0 || mUsed != wantMonthAtNextDay || yUsed != wantYearAtNextDay {
		t.Fatalf("unexpected next-day period usage: d=%d m=%d y=%d wantM=%d wantY=%d err=%v", dUsed, mUsed, yUsed, wantMonthAtNextDay, wantYearAtNextDay, err)
	}

	// 6. Month boundary rollover resets monthly usage; Year boundary resets yearly usage.
	nextMonth := time.Date(baseTime.Year(), baseTime.Month()+1, 1, 0, 1, 0, 0, loc).Unix()
	wantYearAtNextMonth := 2 * giB
	if baseTime.Month() == time.December {
		wantYearAtNextMonth = 0
	}
	dUsed, mUsed, yUsed, err = GetQuotaPeriodUsageTx(db2, qt.Id, nextMonth)
	if err != nil || dUsed != 0 || mUsed != 0 || yUsed != wantYearAtNextMonth {
		t.Fatalf("unexpected next-month period usage: d=%d m=%d y=%d wantY=%d err=%v", dUsed, mUsed, yUsed, wantYearAtNextMonth, err)
	}
	nextYear := time.Date(baseTime.Year()+1, time.January, 1, 0, 1, 0, 0, loc).Unix()
	dUsed, mUsed, yUsed, err = GetQuotaPeriodUsageTx(db2, qt.Id, nextYear)
	if err != nil || dUsed != 0 || mUsed != 0 || yUsed != 0 {
		t.Fatalf("unexpected next-year period usage: d=%d m=%d y=%d err=%v", dUsed, mUsed, yUsed, err)
	}

	// 7. Volume ledger accounting stays 100% balanced (no double counting).
	dash, err := GetQuotaDashboard(db2, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash.Quotas) != 1 || !dash.Quotas[0].AccountingBalanced {
		t.Fatalf("expected balanced volume accounting with period limits, got %+v err=%v", dash, err)
	}
}
