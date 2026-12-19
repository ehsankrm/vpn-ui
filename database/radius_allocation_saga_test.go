package database

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func radiusSagaTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	gdb, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "radius-saga.db")+sqliteDSNParams), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := gdb.AutoMigrate(&model.NftQuotaAuthSession{}, &model.RadiusAllocationTransaction{}, &model.RadiusAllocationOwner{}, &model.RadiusRetirementIntent{}, &model.RadiusRetirementAuditLog{}, &model.RadiusAllocationFoldSample{}); err != nil {
		t.Fatal(err)
	}
	if err := migrateNftQuotaAuthSessionIndexes(gdb); err != nil {
		t.Fatal(err)
	}
	if err := migrateRadiusAllocationIndexes(gdb); err != nil {
		t.Fatal(err)
	}
	return gdb
}

func markRadiusAllocationReady(t *testing.T, g *gorm.DB, token string, hasPrior bool, now time.Time) {
	t.Helper()
	if hasPrior {
		for _, step := range []string{"tunnel_termination", "traffic_fold"} {
			if err := MarkRadiusAllocationStep(g, token, step, now); err != nil {
				t.Fatalf("mark %s: %v", step, err)
			}
		}
	}
	if err := MarkRadiusAllocationStep(g, token, "kernel_rules_replace", now); err != nil {
		t.Fatalf("mark kernel rules: %v", err)
	}
}

func TestPrepareRadiusAllocationIsAtomicAndIdempotent(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(100, 0)
	in := RadiusAllocationPrepareInput{ReservationToken: "reserve-a", NewSessionKey: "session-new", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "alice", MatchIP: "10.10.0.4", Now: now}
	first, created, err := PrepareRadiusAllocation(g, in)
	if err != nil || !created {
		t.Fatalf("first prepare created=%v err=%v", created, err)
	}
	second, created, err := PrepareRadiusAllocation(g, in)
	if err != nil || created || second.Id != first.Id {
		t.Fatalf("retry created=%v row=%+v err=%v", created, second, err)
	}
	for table, want := range map[string]int64{"nft_quota_auth_sessions": 1, "radius_allocation_transactions": 1, "radius_retirement_intents": 0} {
		var n int64
		if err := g.Table(table).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Fatalf("%s=%d want %d", table, n, want)
		}
	}
	changed := in
	changed.ClientIdentity = "mallory"
	if _, _, err := PrepareRadiusAllocation(g, changed); !errors.Is(err, ErrRadiusAllocationConflict) {
		t.Fatalf("mutated retry err=%v", err)
	}
}
func TestPrepareRadiusAllocationAtomicRollbackOnIntentCollision(t *testing.T) {
	g := radiusSagaTestDB(t)
	victim := model.NftQuotaAuthSession{SessionKey: "victim", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "old", MatchIP: "10.10.0.5", State: "active"}
	if err := g.Create(&victim).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Create(&model.RadiusAllocationOwner{IP: victim.MatchIP, SessionKey: victim.SessionKey, Protocol: victim.Protocol, GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "old", Version: 3}).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Create(&model.RadiusRetirementIntent{IntentKey: "reserve-b-retire", VictimSessionKey: "victim", VictimOwnerVersion: 3, VictimIP: victim.MatchIP, Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "old", State: "prepared"}).Error; err != nil {
		t.Fatal(err)
	}
	in := RadiusAllocationPrepareInput{ReservationToken: "reserve-b", NewSessionKey: "session-b", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "new", MatchIP: victim.MatchIP, PriorSessionKey: "victim", PriorOwnerVersion: 3}
	if _, _, err := PrepareRadiusAllocation(g, in); err == nil {
		t.Fatal("expected collision")
	}
	for table, want := range map[string]int64{"nft_quota_auth_sessions": 1, "radius_allocation_transactions": 0} {
		var n int64
		if err := g.Table(table).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Fatalf("%s=%d want %d", table, n, want)
		}
	}
}
func TestCommitRadiusAllocationActivatesIntentAndIsIdempotent(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(200, 0)
	v := model.NftQuotaAuthSession{SessionKey: "victim-c", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "old", MatchIP: "10.10.0.6", State: "active"}
	if err := g.Create(&v).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Create(&model.RadiusAllocationOwner{IP: v.MatchIP, SessionKey: v.SessionKey, Protocol: v.Protocol, GroupID: 7, NASIdentity: v.NASIdentity, ClientIdentity: v.ClientIdentity, Version: 9}).Error; err != nil {
		t.Fatal(err)
	}
	in := RadiusAllocationPrepareInput{ReservationToken: "reserve-c", NewSessionKey: "session-c", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "new", MatchIP: v.MatchIP, PriorSessionKey: v.SessionKey, PriorOwnerVersion: 9, Now: now}
	if _, created, err := PrepareRadiusAllocation(g, in); err != nil || !created {
		t.Fatalf("prepare created=%v err=%v", created, err)
	}
	markRadiusAllocationReady(t, g, "reserve-c", true, now)
	row, err := CommitRadiusAllocation(g, "reserve-c", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if row.State != radiusAllocationCommitted || row.NewOwnerVersion != 10 {
		t.Fatalf("row=%+v", row)
	}
	var owner model.RadiusAllocationOwner
	if err := g.Where("ip = ?", v.MatchIP).First(&owner).Error; err != nil {
		t.Fatal(err)
	}
	if owner.SessionKey != "session-c" || owner.Version != 10 {
		t.Fatalf("owner=%+v", owner)
	}
	var oldS, newS model.NftQuotaAuthSession
	_ = g.Where("session_key = ?", v.SessionKey).First(&oldS).Error
	_ = g.Where("session_key = ?", "session-c").First(&newS).Error
	if oldS.State != "retiring" || newS.State != "active" {
		t.Fatalf("states old=%s new=%s", oldS.State, newS.State)
	}
	pending, err := ListPendingRadiusRetirements(g, 10)
	if err != nil || len(pending) != 1 || pending[0].VictimSessionKey != v.SessionKey {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	if _, err := CommitRadiusAllocation(g, "reserve-c", now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := g.Model(&model.RadiusRetirementIntent{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("intent count=%d err=%v", count, err)
	}
}
func TestCommitRadiusAllocationRejectsStaleOwner(t *testing.T) {
	g := radiusSagaTestDB(t)
	v := model.NftQuotaAuthSession{SessionKey: "victim-d", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "old", MatchIP: "10.10.0.7", State: "active"}
	if err := g.Create(&v).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Create(&model.RadiusAllocationOwner{IP: v.MatchIP, SessionKey: v.SessionKey, Protocol: v.Protocol, GroupID: 7, NASIdentity: v.NASIdentity, ClientIdentity: v.ClientIdentity, Version: 4}).Error; err != nil {
		t.Fatal(err)
	}
	in := RadiusAllocationPrepareInput{ReservationToken: "reserve-d", NewSessionKey: "session-d", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "new", MatchIP: v.MatchIP, PriorSessionKey: v.SessionKey, PriorOwnerVersion: 4}
	if _, _, err := PrepareRadiusAllocation(g, in); err != nil {
		t.Fatal(err)
	}
	if err := g.Model(&model.RadiusAllocationOwner{}).Where("ip = ?", v.MatchIP).Update("version", 5).Error; err != nil {
		t.Fatal(err)
	}
	markRadiusAllocationReady(t, g, "reserve-d", true, time.Now())
	if _, err := CommitRadiusAllocation(g, "reserve-d", time.Now()); !errors.Is(err, ErrRadiusAllocationConflict) {
		t.Fatalf("stale commit err=%v", err)
	}
	var row model.RadiusAllocationTransaction
	if err := g.Where("reservation_token = ?", "reserve-d").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != "prepared" {
		t.Fatalf("state=%s", row.State)
	}
}
func TestAbortRadiusAllocationOnlyBeforeCommit(t *testing.T) {
	g := radiusSagaTestDB(t)
	in := RadiusAllocationPrepareInput{ReservationToken: "reserve-e", NewSessionKey: "session-e", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "alice", MatchIP: "10.10.0.8"}
	if _, _, err := PrepareRadiusAllocation(g, in); err != nil {
		t.Fatal(err)
	}
	if err := AbortRadiusAllocation(g, "reserve-e", time.Unix(300, 0)); err != nil {
		t.Fatal(err)
	}
	if err := AbortRadiusAllocation(g, "reserve-e", time.Unix(301, 0)); err != nil {
		t.Fatalf("retry abort: %v", err)
	}
	if _, err := CommitRadiusAllocation(g, "reserve-e", time.Now()); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("commit aborted err=%v", err)
	}
	var s model.NftQuotaAuthSession
	if err := g.Where("session_key = ?", "session-e").First(&s).Error; err != nil {
		t.Fatal(err)
	}
	if s.State != "aborted" {
		t.Fatalf("session state=%s", s.State)
	}
}

func TestCommitRadiusAllocationRollsBackWhenRetirementIntentMissing(t *testing.T) {
	g := radiusSagaTestDB(t)
	victim := model.NftQuotaAuthSession{SessionKey: "victim-rollback", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "old", MatchIP: "10.10.0.9", State: "active"}
	if err := g.Create(&victim).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Create(&model.RadiusAllocationOwner{IP: victim.MatchIP, SessionKey: victim.SessionKey, Protocol: victim.Protocol, GroupID: victim.GroupID, NASIdentity: victim.NASIdentity, ClientIdentity: victim.ClientIdentity, Version: 11}).Error; err != nil {
		t.Fatal(err)
	}
	in := RadiusAllocationPrepareInput{ReservationToken: "reserve-rollback", NewSessionKey: "session-rollback", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "new", MatchIP: victim.MatchIP, PriorSessionKey: victim.SessionKey, PriorOwnerVersion: 11, Now: time.Unix(400, 0)}
	if _, created, err := PrepareRadiusAllocation(g, in); err != nil || !created {
		t.Fatalf("prepare created=%v err=%v", created, err)
	}
	markRadiusAllocationReady(t, g, "reserve-rollback", true, time.Unix(400, 0))
	if err := g.Where("intent_key = ?", "reserve-rollback-retire").Delete(&model.RadiusRetirementIntent{}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := CommitRadiusAllocation(g, "reserve-rollback", time.Unix(401, 0)); !errors.Is(err, ErrRadiusAllocationConflict) {
		t.Fatalf("commit err=%v", err)
	}
	var owner model.RadiusAllocationOwner
	if err := g.Where("ip = ?", victim.MatchIP).First(&owner).Error; err != nil {
		t.Fatal(err)
	}
	if owner.SessionKey != victim.SessionKey || owner.Version != 11 {
		t.Fatalf("owner changed despite rollback: %+v", owner)
	}
	var oldSession, newSession model.NftQuotaAuthSession
	if err := g.Where("session_key = ?", victim.SessionKey).First(&oldSession).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Where("session_key = ?", "session-rollback").First(&newSession).Error; err != nil {
		t.Fatal(err)
	}
	if oldSession.State != "active" || newSession.State != "prepared" {
		t.Fatalf("session states old=%s new=%s", oldSession.State, newSession.State)
	}
	var tx model.RadiusAllocationTransaction
	if err := g.Where("reservation_token = ?", "reserve-rollback").First(&tx).Error; err != nil {
		t.Fatal(err)
	}
	if tx.State != radiusAllocationPrepared {
		t.Fatalf("transaction state=%s", tx.State)
	}
}

func TestPrepareRadiusAllocationConcurrentSameIPHasSingleWinner(t *testing.T) {
	g := radiusSagaTestDB(t)
	const workers = 8
	start := make(chan struct{})
	type outcome struct {
		created bool
		err     error
	}
	results := make(chan outcome, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			in := RadiusAllocationPrepareInput{
				ReservationToken: fmt.Sprintf("parallel-reserve-%d", i),
				NewSessionKey:    fmt.Sprintf("parallel-session-%d", i),
				Protocol:         "openconnect", GroupID: 7, NASIdentity: "nas-a",
				ClientIdentity: fmt.Sprintf("client-%d", i), MatchIP: "10.10.0.44",
			}
			_, created, err := PrepareRadiusAllocation(g, in)
			results <- outcome{created: created, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	winners := 0
	for result := range results {
		if result.created {
			winners++
		}
		if result.err != nil && !errors.Is(result.err, ErrRadiusAllocationConflict) {
			t.Fatalf("unexpected prepare error: %v", result.err)
		}
	}
	if winners != 1 {
		t.Fatalf("successful reservations=%d want exactly 1", winners)
	}
	var txCount, sessionCount int64
	if err := g.Model(&model.RadiusAllocationTransaction{}).Where("ip = ? AND state = ?", "10.10.0.44", radiusAllocationPrepared).Count(&txCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Model(&model.NftQuotaAuthSession{}).Where("match_ip = ? AND state = ?", "10.10.0.44", "prepared").Count(&sessionCount).Error; err != nil {
		t.Fatal(err)
	}
	if txCount != 1 || sessionCount != 1 {
		t.Fatalf("prepared tx=%d sessions=%d; want one each", txCount, sessionCount)
	}
}

func TestPreparedRadiusAllocationSurvivesDatabaseReopenAndCanBeRecovered(t *testing.T) {
	path := filepath.Join(t.TempDir(), "radius-restart.db")
	open := func() *gorm.DB {
		g, err := gorm.Open(sqlite.Open(path+sqliteDSNParams), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := g.AutoMigrate(&model.NftQuotaAuthSession{}, &model.RadiusAllocationTransaction{}, &model.RadiusAllocationOwner{}, &model.RadiusRetirementIntent{}); err != nil {
			t.Fatal(err)
		}
		if err := migrateNftQuotaAuthSessionIndexes(g); err != nil {
			t.Fatal(err)
		}
		if err := migrateRadiusAllocationIndexes(g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := open()
	input := RadiusAllocationPrepareInput{ReservationToken: "restart-reserve", NewSessionKey: "restart-session", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "alice", MatchIP: "10.10.0.45", Now: time.Unix(500, 0)}
	if _, created, err := PrepareRadiusAllocation(g, input); err != nil || !created {
		t.Fatalf("prepare created=%v err=%v", created, err)
	}
	sqlDB, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := open()
	prepared, err := ListPreparedRadiusAllocations(reopened, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared) != 1 || prepared[0].ReservationToken != "restart-reserve" || prepared[0].NewSessionKey != "restart-session" {
		t.Fatalf("prepared recovery rows=%+v", prepared)
	}
	markRadiusAllocationReady(t, reopened, "restart-reserve", false, time.Unix(501, 0))
	committed, err := CommitRadiusAllocation(reopened, "restart-reserve", time.Unix(501, 0))
	if err != nil {
		t.Fatal(err)
	}
	if committed.State != radiusAllocationCommitted {
		t.Fatalf("recovered transaction state=%s", committed.State)
	}
	again, err := ListPreparedRadiusAllocations(reopened, 10)
	if err != nil || len(again) != 0 {
		t.Fatalf("prepared rows after commit=%+v err=%v", again, err)
	}
}

func TestRadiusRetirementLeaseFencesExpiredWorkerAndRequiresAllSteps(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(700, 0)
	intent := model.RadiusRetirementIntent{IntentKey: "lease-a", VictimSessionKey: "lease-victim", VictimOwnerVersion: 1, VictimIP: "10.10.0.70", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "alice", State: radiusRetirementPending}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	first, ok, err := ClaimNextRadiusRetirement(g, "worker-a", "fence-a", now, 10*time.Second)
	if err != nil || !ok || first.Id != intent.Id || first.Attempts != 1 {
		t.Fatalf("first claim=%+v ok=%v err=%v", first, ok, err)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-b", "fence-b", now.Add(5*time.Second), 10*time.Second); err != nil || ok {
		t.Fatalf("early takeover ok=%v err=%v", ok, err)
	}
	second, ok, err := ClaimNextRadiusRetirement(g, "worker-b", "fence-b", now.Add(11*time.Second), 10*time.Second)
	if err != nil || !ok || second.ClaimToken != "fence-b" || second.Attempts != 2 {
		t.Fatalf("takeover=%+v ok=%v err=%v", second, ok, err)
	}
	if err := MarkRadiusRetirementStep(g, intent.Id, "worker-a", "fence-a", "traffic_fold", now.Add(12*time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("stale worker step err=%v", err)
	}
	if err := CompleteRadiusRetirement(g, intent.Id, "worker-b", "fence-b", now.Add(12*time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("premature completion err=%v", err)
	}
	if err := MarkRadiusRetirementStep(g, intent.Id, "worker-b", "fence-b", "traffic_fold", now.Add(12*time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("traffic fold before tunnel termination err=%v", err)
	}
	if err := MarkRadiusRetirementStep(g, intent.Id, "worker-b", "fence-b", "accounting_detach", now.Add(12*time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("accounting detach before traffic fold err=%v", err)
	}
	for _, step := range []string{"tunnel_termination", "traffic_fold", "accounting_detach"} {
		if err := MarkRadiusRetirementStep(g, intent.Id, "worker-b", "fence-b", step, now.Add(12*time.Second)); err != nil {
			t.Fatalf("mark %s: %v", step, err)
		}
	}
	if err := CompleteRadiusRetirement(g, intent.Id, "worker-b", "fence-b", now.Add(13*time.Second)); err != nil {
		t.Fatal(err)
	}
	var got model.RadiusRetirementIntent
	if err := g.First(&got, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.State != radiusRetirementCompleted || got.ClaimToken != "" || got.LeaseExpiresAt != 0 || got.Attempts != 2 {
		t.Fatalf("completed intent=%+v", got)
	}
}

func TestRadiusRetirementRetryReleasesClaimAndHonorsBackoff(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(800, 0)
	intent := model.RadiusRetirementIntent{IntentKey: "lease-retry", VictimSessionKey: "retry-victim", VictimOwnerVersion: 1, VictimIP: "10.10.0.80", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "alice", State: radiusRetirementPending}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-a", "retry-fence", now, 10*time.Second); err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	if err := RetryRadiusRetirement(g, intent.Id, "worker-a", "retry-fence", "temporary failure", now.Add(time.Second), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-b", "retry-fence-2", now.Add(30*time.Second), 10*time.Second); err != nil || ok {
		t.Fatalf("claimed before backoff ok=%v err=%v", ok, err)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-b", "retry-fence-2", now.Add(time.Minute), 10*time.Second); err != nil || !ok {
		t.Fatalf("claim after backoff ok=%v err=%v", ok, err)
	}
}

func TestRadiusRetirementLeaseRenewalAndSameTokenRetry(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(900, 0)
	intent := model.RadiusRetirementIntent{IntentKey: "lease-renew", VictimSessionKey: "renew-victim", VictimOwnerVersion: 1, VictimIP: "10.10.0.90", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "alice", State: radiusRetirementPending}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	first, ok, err := ClaimNextRadiusRetirement(g, "worker-a", "renew-fence", now, 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("claim=%+v ok=%v err=%v", first, ok, err)
	}
	retried, ok, err := ClaimNextRadiusRetirement(g, "worker-a", "renew-fence", now.Add(time.Second), 10*time.Second)
	if err != nil || !ok || retried.Attempts != 1 {
		t.Fatalf("same-token retry=%+v ok=%v err=%v", retried, ok, err)
	}
	if err := RenewRadiusRetirementLease(g, intent.Id, "worker-a", "renew-fence", now.Add(5*time.Second), 20*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-b", "renew-fence-b", now.Add(15*time.Second), 10*time.Second); err != nil || ok {
		t.Fatalf("claimed before renewed expiry ok=%v err=%v", ok, err)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-b", "renew-fence-b", now.Add(26*time.Second), 10*time.Second); err != nil || !ok {
		t.Fatalf("takeover after renewed expiry ok=%v err=%v", ok, err)
	}
	if err := RenewRadiusRetirementLease(g, intent.Id, "worker-a", "renew-fence", now.Add(27*time.Second), 10*time.Second); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("stale renew err=%v", err)
	}
}

func TestRadiusRetirementLeaseAndRetryDeadlinesDoNotExpireEarlyAtSecondPrecision(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(100, 900_000_000)
	intent := model.RadiusRetirementIntent{IntentKey: "lease-fraction", VictimSessionKey: "fraction-victim", VictimOwnerVersion: 1, VictimIP: "10.10.0.100", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "alice", State: radiusRetirementPending}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := ClaimNextRadiusRetirement(g, "worker-a", "fraction-fence", now, 2*time.Second)
	if err != nil || !ok {
		t.Fatalf("claim=%+v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.LeaseExpiresAt != 103 {
		t.Fatalf("lease deadline=%d, want rounded-up 103", claimed.LeaseExpiresAt)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-b", "fraction-fence-b", time.Unix(102, 900_000_000), 2*time.Second); err != nil || ok {
		t.Fatalf("lease reclaimed early ok=%v err=%v", ok, err)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-b", "fraction-fence-b", time.Unix(103, 0), 2*time.Second); err != nil || !ok {
		t.Fatalf("lease not reclaimed at deadline ok=%v err=%v", ok, err)
	}

	// A sub-second backoff is rounded up because persisted deadlines have second precision.
	if err := RetryRadiusRetirement(g, intent.Id, "worker-b", "fraction-fence-b", "temporary", time.Unix(103, 0), time.Unix(103, 100_000_000)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-c", "fraction-fence-c", time.Unix(103, 900_000_000), 2*time.Second); err != nil || ok {
		t.Fatalf("retry claimed before rounded deadline ok=%v err=%v", ok, err)
	}
	if _, ok, err := ClaimNextRadiusRetirement(g, "worker-c", "fraction-fence-c", time.Unix(104, 0), 2*time.Second); err != nil || !ok {
		t.Fatalf("retry not claimable at rounded deadline ok=%v err=%v", ok, err)
	}
}

func TestCommitRadiusAllocationRequiresExternalEffectsBeforeOwnershipSwitch(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(1500, 0)
	victim := model.NftQuotaAuthSession{SessionKey: "victim-stage", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "old", MatchIP: "10.10.0.150", State: "active"}
	if err := g.Create(&victim).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Create(&model.RadiusAllocationOwner{IP: victim.MatchIP, SessionKey: victim.SessionKey, Protocol: victim.Protocol, GroupID: 7, NASIdentity: victim.NASIdentity, ClientIdentity: victim.ClientIdentity, Version: 2}).Error; err != nil {
		t.Fatal(err)
	}
	in := RadiusAllocationPrepareInput{ReservationToken: "stage-reserve", NewSessionKey: "stage-new", Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a", ClientIdentity: "new", MatchIP: victim.MatchIP, PriorSessionKey: victim.SessionKey, PriorOwnerVersion: 2, Now: now}
	if _, _, err := PrepareRadiusAllocation(g, in); err != nil {
		t.Fatal(err)
	}
	if _, err := CommitRadiusAllocation(g, "stage-reserve", now); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("premature commit err=%v", err)
	}
	var owner model.RadiusAllocationOwner
	if err := g.Where("ip = ?", victim.MatchIP).First(&owner).Error; err != nil {
		t.Fatal(err)
	}
	if owner.SessionKey != victim.SessionKey || owner.Version != 2 {
		t.Fatalf("owner changed before effects: %+v", owner)
	}
	if err := MarkRadiusAllocationStep(g, "stage-reserve", "traffic_fold", now); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("fold before termination err=%v", err)
	}
	if err := MarkRadiusAllocationStep(g, "stage-reserve", "kernel_rules_replace", now); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("rules before termination/fold err=%v", err)
	}
	if err := MarkRadiusAllocationStep(g, "stage-reserve", "tunnel_termination", now); err != nil {
		t.Fatal(err)
	}
	if err := MarkRadiusAllocationStep(g, "stage-reserve", "tunnel_termination", now); err != nil {
		t.Fatalf("idempotent termination stage replay: %v", err)
	}
	if err := MarkRadiusAllocationStep(g, "stage-reserve", "traffic_fold", now); err != nil {
		t.Fatal(err)
	}
	var stagedIntent model.RadiusRetirementIntent
	if err := g.Where("intent_key = ?", "stage-reserve-retire").First(&stagedIntent).Error; err != nil {
		t.Fatal(err)
	}
	if stagedIntent.TunnelTerminationState != "completed" || stagedIntent.TrafficFoldState != "completed" {
		t.Fatalf("pre-commit effects not carried into retirement outbox: %+v", stagedIntent)
	}
	if err := MarkRadiusAllocationStep(g, "stage-reserve", "kernel_rules_replace", now); err != nil {
		t.Fatal(err)
	}
	if _, err := CommitRadiusAllocation(g, "stage-reserve", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestRadiusAllocationFreeSlotCommitsOwnerWithoutRetirement(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(700, 0)
	input := RadiusAllocationPrepareInput{
		ReservationToken: "free-slot-reserve",
		NewSessionKey:    "free-slot-session",
		Protocol:         "openconnect",
		GroupID:          7,
		NASIdentity:      "nas-free",
		ClientIdentity:   "alice",
		MatchIP:          "10.10.0.40",
		Now:              now,
	}
	prepared, created, err := PrepareRadiusAllocation(g, input)
	if err != nil || !created {
		t.Fatalf("prepare free slot created=%v err=%v", created, err)
	}
	if prepared.PriorSessionKey != "" || prepared.PriorOwnerVersion != 0 {
		t.Fatalf("free-slot transaction unexpectedly has prior owner: %+v", prepared)
	}
	if err := MarkRadiusAllocationStep(g, input.ReservationToken, "kernel_rules_replace", now.Add(time.Second)); err != nil {
		t.Fatalf("mark free-slot kernel rule replacement: %v", err)
	}
	committed, err := CommitRadiusAllocation(g, input.ReservationToken, now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("commit free slot: %v", err)
	}
	if committed.State != radiusAllocationCommitted || committed.NewOwnerVersion != 1 {
		t.Fatalf("committed free-slot transaction = %+v", committed)
	}
	var owner model.RadiusAllocationOwner
	if err := g.Where("ip = ?", input.MatchIP).First(&owner).Error; err != nil {
		t.Fatalf("load committed owner: %v", err)
	}
	if owner.SessionKey != input.NewSessionKey || owner.Version != 1 || owner.ClientIdentity != input.ClientIdentity {
		t.Fatalf("committed owner = %+v", owner)
	}
	var active int64
	if err := g.Model(&model.NftQuotaAuthSession{}).Where("session_key = ? AND state = ?", input.NewSessionKey, "active").Count(&active).Error; err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("active new auth sessions = %d, want 1", active)
	}
	var retirements int64
	if err := g.Model(&model.RadiusRetirementIntent{}).Count(&retirements).Error; err != nil {
		t.Fatal(err)
	}
	if retirements != 0 {
		t.Fatalf("free-slot commit created %d retirement intents, want 0", retirements)
	}
	if _, err := CommitRadiusAllocation(g, input.ReservationToken, now.Add(3*time.Second)); err != nil {
		t.Fatalf("idempotent free-slot commit: %v", err)
	}
}

func TestRadiusAllocationFreeSlotRejectsExistingDurableOwner(t *testing.T) {
	g := radiusSagaTestDB(t)
	owner := model.RadiusAllocationOwner{
		IP: "10.10.0.41", SessionKey: "existing-session", Protocol: "openconnect",
		GroupID: 7, NASIdentity: "nas-free", ClientIdentity: "bob", Version: 4,
	}
	if err := g.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	input := RadiusAllocationPrepareInput{
		ReservationToken: "occupied-free-slot",
		NewSessionKey:    "must-not-prepare",
		Protocol:         "openconnect",
		GroupID:          7,
		NASIdentity:      "nas-free",
		ClientIdentity:   "alice",
		MatchIP:          owner.IP,
		Now:              time.Unix(710, 0),
	}
	if _, created, err := PrepareRadiusAllocation(g, input); !errors.Is(err, ErrRadiusAllocationConflict) || created {
		t.Fatalf("prepare over occupied durable IP created=%v err=%v, want conflict", created, err)
	}
	var authRows int64
	if err := g.Model(&model.NftQuotaAuthSession{}).Count(&authRows).Error; err != nil {
		t.Fatal(err)
	}
	var transactions int64
	if err := g.Model(&model.RadiusAllocationTransaction{}).Count(&transactions).Error; err != nil {
		t.Fatal(err)
	}
	if authRows != 0 || transactions != 0 {
		t.Fatalf("rejected free-slot prepare left auth=%d transactions=%d", authRows, transactions)
	}
}

func TestRadiusAllocationFreeSlotAbortIsDurableAndIdempotent(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(720, 0)
	input := RadiusAllocationPrepareInput{
		ReservationToken: "free-slot-abort",
		NewSessionKey:    "free-slot-abort-session",
		Protocol:         "openconnect",
		GroupID:          7,
		NASIdentity:      "nas-free",
		ClientIdentity:   "alice",
		MatchIP:          "10.10.0.42",
		Now:              now,
	}
	if _, created, err := PrepareRadiusAllocation(g, input); err != nil || !created {
		t.Fatalf("prepare free slot created=%v err=%v", created, err)
	}
	if err := AbortRadiusAllocation(g, input.ReservationToken, now.Add(time.Second)); err != nil {
		t.Fatalf("abort prepared free slot: %v", err)
	}
	if err := AbortRadiusAllocation(g, input.ReservationToken, now.Add(2*time.Second)); err != nil {
		t.Fatalf("idempotent free-slot abort: %v", err)
	}

	var transaction model.RadiusAllocationTransaction
	if err := g.Where("reservation_token = ?", input.ReservationToken).First(&transaction).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != radiusAllocationAborted {
		t.Fatalf("transaction state=%s, want aborted", transaction.State)
	}
	var session model.NftQuotaAuthSession
	if err := g.Where("session_key = ?", input.NewSessionKey).First(&session).Error; err != nil {
		t.Fatal(err)
	}
	if session.State != "aborted" || session.EndedAt != now.Add(time.Second).Unix() {
		t.Fatalf("aborted session=%+v", session)
	}
	var owners, prepared int64
	if err := g.Model(&model.RadiusAllocationOwner{}).Where("ip = ?", input.MatchIP).Count(&owners).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Model(&model.NftQuotaAuthSession{}).Where("match_ip = ? AND state = ?", input.MatchIP, "prepared").Count(&prepared).Error; err != nil {
		t.Fatal(err)
	}
	if owners != 0 || prepared != 0 {
		t.Fatalf("abort left durable owners=%d prepared sessions=%d", owners, prepared)
	}
	if rows, err := ListPreparedRadiusAllocations(g, 10); err != nil || len(rows) != 0 {
		t.Fatalf("prepared allocations after abort=%+v err=%v", rows, err)
	}
}

func TestQuotaAwareRetirementRequiresExactFinalSampleBeforeFoldAndDetach(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(1800, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "sample-fenced-retirement", VictimSessionKey: "sample-fenced-victim",
		VictimOwnerVersion: 4, VictimIP: "10.10.0.180", Protocol: "wireguard",
		GroupID: 9, NASIdentity: "nas-sample", ClientIdentity: "client-sample",
		CounterGeneration: "generation-a", CounterSampleID: "final-sample-a",
		TrafficFoldState: "pending", AccountingDetachState: "pending",
		TunnelTerminationState: "completed", TunnelTerminatedAt: now.Add(-time.Second).Unix(),
		State: radiusRetirementProcessing, ClaimToken: "sample-fence",
		ClaimedBy: "sample-worker", LeaseExpiresAt: now.Add(time.Minute).Unix(),
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	if err := MarkRadiusRetirementStep(g, intent.Id, "sample-worker", "sample-fence", "traffic_fold", now); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("fold without final sample err=%v, want state error", err)
	}
	if err := MarkRadiusRetirementStep(g, intent.Id, "sample-worker", "sample-fence", "accounting_detach", now); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("detach without final sample err=%v, want state error", err)
	}

	sample := model.RadiusAllocationFoldSample{
		IntentID: intent.Id, SampleID: "final-sample-a",
		VictimSessionKey: intent.VictimSessionKey, VictimOwnerVersion: intent.VictimOwnerVersion,
		CounterGeneration: intent.CounterGeneration, KernelBootID: "boot-a",
		RulesetIdentity: "rules-a", UpCounterName: "q_up_a", DownCounterName: "q_down_a",
		UpBytes: 120, DownBytes: 240, SampledAt: now.Unix(),
		PayloadHash: "sample-payload-hash", CreatedAt: now.Unix(),
	}
	if err := g.Create(&sample).Error; err != nil {
		t.Fatal(err)
	}
	if err := MarkRadiusRetirementStep(g, intent.Id, "sample-worker", "sample-fence", "traffic_fold", now); err != nil {
		t.Fatalf("fold with exact final sample: %v", err)
	}
	if err := MarkRadiusRetirementStep(g, intent.Id, "sample-worker", "sample-fence", "accounting_detach", now); err != nil {
		t.Fatalf("detach with exact final sample: %v", err)
	}
	if err := CompleteRadiusRetirement(g, intent.Id, "sample-worker", "sample-fence", now); err != nil {
		t.Fatalf("complete with exact final sample: %v", err)
	}
	// Replays remain safe and do not rewrite the immutable termination timestamp.
	if err := MarkRadiusRetirementStep(g, intent.Id, "sample-worker", "sample-fence", "traffic_fold", now.Add(time.Second)); err != nil {
		t.Fatalf("idempotent fold replay: %v", err)
	}
}

func TestMarkRadiusRetirementTunnelTerminationPersistsTimestamp(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(900, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "termination-time", VictimSessionKey: "termination-victim",
		VictimOwnerVersion: 1, VictimIP: "10.10.0.90", Protocol: "wireguard",
		GroupID: 9, NASIdentity: "nas-time", ClientIdentity: "client-time",
		State: radiusRetirementProcessing, ClaimToken: "termination-claim",
		ClaimedBy: "termination-worker", LeaseExpiresAt: now.Add(time.Minute).Unix(),
		TunnelTerminationState: "pending", CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	terminatedAt := now.Add(3 * time.Second)
	if err := MarkRadiusRetirementStep(g, intent.Id, "termination-worker", "termination-claim", "tunnel_termination", terminatedAt); err != nil {
		t.Fatal(err)
	}
	var got model.RadiusRetirementIntent
	if err := g.First(&got, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.TunnelTerminationState != "completed" || got.TunnelTerminatedAt != terminatedAt.Unix() {
		t.Fatalf("termination marker not persisted: state=%q at=%d want=%d", got.TunnelTerminationState, got.TunnelTerminatedAt, terminatedAt.Unix())
	}
}

func TestRadiusRetirementFailureAndLeaseReclaimCounterSeparation(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(1000, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "cnt-sep", VictimSessionKey: "cnt-sep-victim",
		VictimOwnerVersion: 1, VictimIP: "10.10.0.91", Protocol: "openconnect",
		GroupID: 9, NASIdentity: "nas-cnt", ClientIdentity: "client-cnt",
		State: radiusRetirementPending, CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	// 1. Initial pending claim: Attempts=1, LeaseReclaimCount=0, FailureCount=0.
	c1, ok, err := ClaimNextRadiusRetirement(g, "w-1", "tok-1", now, 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("first claim failed: ok=%v err=%v", ok, err)
	}
	if c1.Attempts != 1 || c1.LeaseReclaimCount != 0 || c1.FailureCount != 0 {
		t.Fatalf("unexpected counters after first pending claim: %+v", c1)
	}

	// 2. Simulated worker crash -> lease expires -> reclaim: Attempts=2, LeaseReclaimCount=1, FailureCount=0.
	c2, ok, err := ClaimNextRadiusRetirement(g, "w-2", "tok-2", now.Add(15*time.Second), 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("reclaim failed: ok=%v err=%v", ok, err)
	}
	if c2.Attempts != 2 || c2.LeaseReclaimCount != 1 || c2.FailureCount != 0 {
		t.Fatalf("unexpected counters after lease reclaim: %+v", c2)
	}

	// 3. Actual operation failure via RetryRadiusRetirement: FailureCount=1, LeaseReclaimCount stays 1.
	tRetry := now.Add(16 * time.Second)
	if err := RetryRadiusRetirement(g, intent.Id, "w-2", "tok-2", "occtl ambiguous", tRetry, tRetry.Add(30*time.Second)); err != nil {
		t.Fatalf("RetryRadiusRetirement failed: %v", err)
	}
	var afterRetry model.RadiusRetirementIntent
	if err := g.First(&afterRetry, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if afterRetry.Attempts != 2 || afterRetry.LeaseReclaimCount != 1 || afterRetry.FailureCount != 1 {
		t.Fatalf("unexpected counters after retry: %+v", afterRetry)
	}

	// 4. Subsequent normal pending claim after RetryDelay: Attempts=3, LeaseReclaimCount=1, FailureCount=1.
	c3, ok, err := ClaimNextRadiusRetirement(g, "w-3", "tok-3", tRetry.Add(30*time.Second), 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("third claim failed: ok=%v err=%v", ok, err)
	}
	if c3.Attempts != 3 || c3.LeaseReclaimCount != 1 || c3.FailureCount != 1 {
		t.Fatalf("unexpected counters after third claim: %+v", c3)
	}

	// Verify attention summary counts repeated crash & expired lease signals accurately.
	summary, err := GetRadiusRetirementAttentionSummary(g, tRetry.Add(31*time.Second), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if summary.ProcessingCount != 1 || summary.RepeatedCrashCount != 1 {
		t.Fatalf("unexpected attention summary: %+v", summary)
	}
}

func TestQuarantineRadiusRetirementFencingAndClaimExclusion(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(2000, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "q-fence", VictimSessionKey: "q-fence-victim",
		VictimOwnerVersion: 1, VictimIP: "10.10.0.92", Protocol: "wireguard",
		GroupID: 9, NASIdentity: "nas-q", ClientIdentity: "client-q",
		State: radiusRetirementPending, CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	claimed, ok, err := ClaimNextRadiusRetirement(g, "w-q", "tok-q", now, 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("claim failed: ok=%v err=%v", ok, err)
	}

	// Stale token / wrong worker / expired lease must fail closed with ErrRadiusAllocationState.
	if err := QuarantineRadiusRetirement(g, claimed.Id, "w-q", "stale-tok", "unsupported_protocol", "wg unsupported", now.Add(time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("stale token quarantine err=%v, want ErrRadiusAllocationState", err)
	}
	if err := QuarantineRadiusRetirement(g, claimed.Id, "other-w", "tok-q", "unsupported_protocol", "wg unsupported", now.Add(time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("wrong worker quarantine err=%v, want ErrRadiusAllocationState", err)
	}
	if err := QuarantineRadiusRetirement(g, claimed.Id, "w-q", "tok-q", "unsupported_protocol", "wg unsupported", now.Add(15*time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("expired lease quarantine err=%v, want ErrRadiusAllocationState", err)
	}
	if err := QuarantineRadiusRetirement(g, claimed.Id, "w-q", "tok-q", "", "wg unsupported", now.Add(time.Second)); !errors.Is(err, ErrRadiusAllocationInput) {
		t.Fatalf("empty reason quarantine err=%v, want ErrRadiusAllocationInput", err)
	}

	// Valid quarantine succeeds and clears claim/lease fields.
	qAt := now.Add(2 * time.Second)
	if err := QuarantineRadiusRetirement(g, claimed.Id, "w-q", "tok-q", "unsupported_protocol", "wireguard termination unsupported", qAt); err != nil {
		t.Fatalf("valid quarantine failed: %v", err)
	}

	var got model.RadiusRetirementIntent
	if err := g.First(&got, claimed.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.State != radiusRetirementQuarantined || got.QuarantinedAt != qAt.Unix() ||
		got.QuarantineReason != "unsupported_protocol" || got.FailureCount != 1 ||
		got.ClaimToken != "" || got.ClaimedBy != "" || got.LeaseExpiresAt != 0 {
		t.Fatalf("unexpected quarantined intent state: %+v", got)
	}

	// ClaimNextRadiusRetirement must skip quarantined rows.
	_, ok, err = ClaimNextRadiusRetirement(g, "w-q2", "tok-q2", qAt.Add(time.Hour), 10*time.Second)
	if err != nil || ok {
		t.Fatalf("quarantined intent must not be claimed: ok=%v err=%v", ok, err)
	}
}

func TestRequeueQuarantinedRadiusRetirementAtomicAuditAndHistoryPreservation(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(3000, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "req-1", VictimSessionKey: "req-victim-1",
		VictimOwnerVersion: 2, VictimIP: "10.10.0.93", Protocol: "openconnect",
		GroupID: 11, NASIdentity: "nas-req", ClientIdentity: "alice@example.test",
		CounterGeneration: "gen-req", CounterSampleID: "fold-abc",
		TunnelTerminationState: "completed", TunnelTerminatedAt: now.Unix() - 5,
		TrafficFoldState: "completed", AccountingDetachState: "pending",
		State: radiusRetirementPending, CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	// Reject requeue while not quarantined or missing actor/reason.
	if err := RequeueQuarantinedRadiusRetirement(g, intent.Id, "admin", "retry", now); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("non-quarantined requeue err=%v, want ErrRadiusAllocationState", err)
	}

	c1, ok, err := ClaimNextRadiusRetirement(g, "w-r1", "tok-r1", now, 10*time.Second)
	if err != nil || !ok {
		t.Fatal(err)
	}
	// Simulate 1 reclaim + 1 retry + 1 quarantine so Attempts=2, LeaseReclaimCount=1, FailureCount=2.
	c2, ok, err := ClaimNextRadiusRetirement(g, "w-r2", "tok-r2", now.Add(15*time.Second), 10*time.Second)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if err := RetryRadiusRetirement(g, c2.Id, "w-r2", "tok-r2", "err-1", now.Add(16*time.Second), now.Add(20*time.Second)); err != nil {
		t.Fatal(err)
	}
	c3, ok, err := ClaimNextRadiusRetirement(g, "w-r3", "tok-r3", now.Add(21*time.Second), 10*time.Second)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if err := QuarantineRadiusRetirement(g, c3.Id, "w-r3", "tok-r3", "max_failures", "err-2", now.Add(22*time.Second)); err != nil {
		t.Fatal(err)
	}
	_ = c1

	if err := RequeueQuarantinedRadiusRetirement(g, intent.Id, "", "fix applied", now.Add(30*time.Second)); !errors.Is(err, ErrRadiusAllocationInput) {
		t.Fatalf("empty actor err=%v, want ErrRadiusAllocationInput", err)
	}
	if err := RequeueQuarantinedRadiusRetirement(g, intent.Id, "admin-1", "", now.Add(30*time.Second)); !errors.Is(err, ErrRadiusAllocationInput) {
		t.Fatalf("empty reason err=%v, want ErrRadiusAllocationInput", err)
	}

	reqAt1 := now.Add(30 * time.Second)
	if err := RequeueQuarantinedRadiusRetirement(g, intent.Id, "admin-1", "daemon restarted", reqAt1); err != nil {
		t.Fatalf("first requeue failed: %v", err)
	}

	var after1 model.RadiusRetirementIntent
	if err := g.First(&after1, intent.Id).Error; err != nil {
		t.Fatal(err)
	}
	if after1.State != radiusRetirementPending ||
		after1.Attempts != 3 || after1.FailureCount != 2 || after1.LeaseReclaimCount != 1 ||
		after1.RequeueCount != 1 || after1.RequeueFailureBaseline != 2 ||
		after1.LastError != "err-2" || after1.QuarantinedAt != 0 || after1.QuarantineReason != "" ||
		after1.TunnelTerminationState != "completed" || after1.TrafficFoldState != "completed" ||
		after1.AccountingDetachState != "pending" || after1.CounterSampleID != "fold-abc" {
		t.Fatalf("requeue corrupted history or completed steps: %+v", after1)
	}

	// Second quarantine + second requeue must append a second audit row without losing the first.
	c4, ok, err := ClaimNextRadiusRetirement(g, "w-r4", "tok-r4", reqAt1, 10*time.Second)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if err := QuarantineRadiusRetirement(g, c4.Id, "w-r4", "tok-r4", "manual_hold", "err-3", reqAt1.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	reqAt2 := reqAt1.Add(10 * time.Second)
	if err := RequeueQuarantinedRadiusRetirement(g, intent.Id, "admin-2", "second review", reqAt2); err != nil {
		t.Fatalf("second requeue failed: %v", err)
	}

	logs, err := ListRadiusRetirementAuditLogs(g, intent.Id, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 {
		t.Fatalf("expected 2 append-only audit logs, got %d", len(logs))
	}
	if logs[0].Actor != "admin-1" || logs[0].Reason != "daemon restarted" ||
		logs[0].PreviousQuarantineReason != "max_failures" || logs[0].PreviousLastError != "err-2" ||
		logs[0].FailureCountSnapshot != 2 || logs[0].AttemptsSnapshot != 3 || logs[0].LeaseReclaimCountSnapshot != 1 {
		t.Fatalf("unexpected first audit log: %+v", logs[0])
	}
	if logs[1].Actor != "admin-2" || logs[1].Reason != "second review" ||
		logs[1].PreviousQuarantineReason != "manual_hold" || logs[1].PreviousLastError != "err-3" ||
		logs[1].FailureCountSnapshot != 3 || logs[1].AttemptsSnapshot != 4 || logs[1].LeaseReclaimCountSnapshot != 1 {
		t.Fatalf("unexpected second audit log: %+v", logs[1])
	}
}

func TestRadiusRetirementMigrationFromStage2BDDLPreservesLegacyRows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-stage2b.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+sqliteDSNParams), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}

	// Exact Stage 2B table DDL (without Stage 3 columns and without radius_retirement_audit_logs).
	legacyDDL := `
CREATE TABLE radius_retirement_intents (id integer PRIMARY KEY AUTOINCREMENT, intent_key text NOT NULL, victim_session_key text NOT NULL, victim_owner_version integer NOT NULL, victim_ip text NOT NULL, protocol text NOT NULL, group_id integer NOT NULL, nas_identity text NOT NULL, client_identity text NOT NULL, counter_generation text NOT NULL DEFAULT '', counter_sample_id text NOT NULL DEFAULT '', traffic_fold_state text NOT NULL DEFAULT 'pending', accounting_detach_state text NOT NULL DEFAULT 'pending', tunnel_termination_state text NOT NULL DEFAULT 'pending', tunnel_terminated_at integer NOT NULL DEFAULT 0, state text NOT NULL DEFAULT 'prepared', attempts integer NOT NULL DEFAULT 0, last_error text NOT NULL DEFAULT '', claim_token text NOT NULL DEFAULT '', claimed_by text NOT NULL DEFAULT '', lease_expires_at integer NOT NULL DEFAULT 0, next_attempt_at integer NOT NULL DEFAULT 0, created_at integer NOT NULL DEFAULT 0, updated_at integer NOT NULL DEFAULT 0, completed_at integer NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX idx_radius_retirement_intents_intent_key ON radius_retirement_intents(intent_key);
CREATE UNIQUE INDEX idx_radius_retirement_intents_victim_session_key ON radius_retirement_intents(victim_session_key);
`
	if err := gdb.Exec(legacyDDL).Error; err != nil {
		t.Fatalf("create legacy DDL: %v", err)
	}

	now := time.Unix(4000, 0)
	if err := gdb.Exec(`
INSERT INTO radius_retirement_intents (
	intent_key, victim_session_key, victim_owner_version, victim_ip, protocol, group_id,
	nas_identity, client_identity, counter_generation, state, attempts, last_error, next_attempt_at, created_at, updated_at
) VALUES
	('legacy-pending', 'legacy-victim-1', 1, '10.10.2.1', 'openconnect', 5, 'nas-1', 'alice', 'gen-1', 'pending', 3, 'prior ambiguous', 4000, 3900, 3990),
	('legacy-completed', 'legacy-victim-2', 1, '10.10.2.2', 'ikev2', 5, 'nas-1', 'bob', 'gen-1', 'completed', 1, '', 0, 3800, 3850)
`).Error; err != nil {
		t.Fatalf("seed legacy rows: %v", err)
	}

	// Run Stage 3 AutoMigrate + index migration against the legacy Stage 2B DB.
	if err := gdb.AutoMigrate(&model.RadiusAllocationTransaction{}, &model.RadiusRetirementIntent{}, &model.RadiusRetirementAuditLog{}); err != nil {
		t.Fatalf("Stage 3 AutoMigrate failed on legacy DB: %v", err)
	}
	if err := migrateRadiusAllocationIndexes(gdb); err != nil {
		t.Fatalf("Stage 3 index migration failed on legacy DB: %v", err)
	}

	var cols []struct {
		Name string `gorm:"column:name"`
	}
	if err := gdb.Raw("PRAGMA table_info(radius_retirement_intents)").Scan(&cols).Error; err != nil {
		t.Fatal(err)
	}
	colSet := map[string]bool{}
	for _, c := range cols {
		colSet[c.Name] = true
	}
	for _, req := range []string{"failure_count", "lease_reclaim_count", "requeue_count", "requeue_failure_baseline", "quarantined_at", "quarantine_reason"} {
		if !colSet[req] {
			t.Fatalf("missing migrated column %q", req)
		}
	}

	var legacyCompleted model.RadiusRetirementIntent
	if err := gdb.Where("intent_key = ?", "legacy-completed").First(&legacyCompleted).Error; err != nil {
		t.Fatal(err)
	}
	if legacyCompleted.State != "completed" || legacyCompleted.Attempts != 1 || legacyCompleted.FailureCount != 0 {
		t.Fatalf("legacy completed row altered unexpectedly: %+v", legacyCompleted)
	}

	// Claim legacy pending row, quarantine it, requeue it, and verify audit log works on migrated DB.
	claimed, ok, err := ClaimNextRadiusRetirement(gdb, "mig-w", "mig-tok", now, 10*time.Second)
	if err != nil || !ok || claimed.IntentKey != "legacy-pending" {
		t.Fatalf("failed to claim migrated legacy pending row: ok=%v err=%v got=%+v", ok, err, claimed)
	}
	if claimed.Attempts != 4 || claimed.FailureCount != 0 || claimed.LeaseReclaimCount != 0 {
		t.Fatalf("unexpected migrated claim counters: %+v", claimed)
	}
	if err := QuarantineRadiusRetirement(gdb, claimed.Id, "mig-w", "mig-tok", "ambiguous_exhausted", "still ambiguous", now.Add(time.Second)); err != nil {
		t.Fatalf("quarantine after migration failed: %v", err)
	}
	if err := RequeueQuarantinedRadiusRetirement(gdb, claimed.Id, "admin-mig", "verified fixed", now.Add(2*time.Second)); err != nil {
		t.Fatalf("requeue after migration failed: %v", err)
	}
	logs, err := ListRadiusRetirementAuditLogs(gdb, claimed.Id, 10)
	if err != nil || len(logs) != 1 || logs[0].Actor != "admin-mig" {
		t.Fatalf("audit log after migration failed: len=%d err=%v logs=%+v", len(logs), err, logs)
	}
}

func TestRadiusRetirementAuditLogImmutabilityGORMAndRawSQL(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(5000, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "audit-imm-1", VictimSessionKey: "audit-imm-victim",
		VictimOwnerVersion: 1, VictimIP: "10.10.2.99", Protocol: "openconnect",
		GroupID: 7, NASIdentity: "nas-imm", ClientIdentity: "alice",
		State: radiusRetirementPending, CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	c, ok, err := ClaimNextRadiusRetirement(g, "w-imm", "tok-imm", now, 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("claim failed: ok=%v err=%v", ok, err)
	}
	if err := QuarantineRadiusRetirement(g, c.Id, "w-imm", "tok-imm", "manual_hold", "err", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := RequeueQuarantinedRadiusRetirement(g, intent.Id, "admin-imm", "initial requeue", now.Add(2*time.Second)); err != nil {
		t.Fatalf("atomic requeue failed: %v", err)
	}

	logs, err := ListRadiusRetirementAuditLogs(g, intent.Id, 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("expected 1 audit row, got len=%d err=%v", len(logs), err)
	}
	row := logs[0]

	// 1. GORM Update and Delete must be rejected by BeforeUpdate / BeforeDelete hooks.
	if err := g.Model(&row).Update("reason", "tampered-gorm").Error; err == nil {
		t.Fatal("expected GORM Update on RadiusRetirementAuditLog to fail")
	}
	if err := g.Delete(&row).Error; err == nil {
		t.Fatal("expected GORM Delete on RadiusRetirementAuditLog to fail")
	}

	// 2. Raw SQL UPDATE and DELETE must be rejected by SQLite triggers.
	if err := g.Exec("UPDATE radius_retirement_audit_logs SET reason = ? WHERE id = ?", "tampered-sql", row.Id).Error; err == nil {
		t.Fatal("expected raw SQL UPDATE on radius_retirement_audit_logs to fail")
	}
	if err := g.Exec("DELETE FROM radius_retirement_audit_logs WHERE id = ?", row.Id).Error; err == nil {
		t.Fatal("expected raw SQL DELETE on radius_retirement_audit_logs to fail")
	}

	// Verify the original audit row is completely unchanged.
	var after []model.RadiusRetirementAuditLog
	if err := g.Where("intent_id = ?", intent.Id).Find(&after).Error; err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].Reason != "initial requeue" || after[0].Actor != "admin-imm" {
		t.Fatalf("audit row was mutated or deleted: %+v", after)
	}
}

func TestReleaseRadiusRetirementForRetry(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(6000, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "release-retry-1", VictimSessionKey: "release-victim-1",
		VictimOwnerVersion: 1, VictimIP: "10.10.2.101", Protocol: "openconnect",
		GroupID: 7, NASIdentity: "nas-rel", ClientIdentity: "alice",
		State: radiusRetirementPending, Attempts: 3, LeaseReclaimCount: 2, FailureCount: 4,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := ClaimNextRadiusRetirement(g, "worker-rel", "tok-rel-1", now, 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("claim failed: ok=%v err=%v", ok, err)
	}
	// ClaimNextRadiusRetirement incremented Attempts from 3 -> 4.
	assertUnchanged := func(t *testing.T) {
		t.Helper()
		var cur model.RadiusRetirementIntent
		if err := g.First(&cur, claimed.Id).Error; err != nil {
			t.Fatal(err)
		}
		if cur.State != radiusRetirementProcessing || cur.ClaimedBy != "worker-rel" ||
			cur.ClaimToken != "tok-rel-1" || cur.LeaseExpiresAt != now.Add(30*time.Second).Unix() ||
			cur.FailureCount != 4 || cur.Attempts != 4 || cur.LeaseReclaimCount != 2 {
			t.Fatalf("intent mutated unexpectedly on rejected release: %+v", cur)
		}
	}

	// 1. Wrong claim token must be rejected without mutating the intent.
	if err := ReleaseRadiusRetirementForRetry(g, claimed.Id, "worker-rel", "wrong-tok", "interrupted", now.Add(time.Second), now.Add(31*time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("expected ErrRadiusAllocationState for wrong claim token, got %v", err)
	}
	assertUnchanged(t)

	// 2. Wrong worker ID must be rejected without mutating the intent.
	if err := ReleaseRadiusRetirementForRetry(g, claimed.Id, "wrong-worker", "tok-rel-1", "interrupted", now.Add(time.Second), now.Add(31*time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("expected ErrRadiusAllocationState for wrong worker ID, got %v", err)
	}
	assertUnchanged(t)

	// 3. nextAttempt <= now must be rejected with ErrRadiusAllocationInput.
	if err := ReleaseRadiusRetirementForRetry(g, claimed.Id, "worker-rel", "tok-rel-1", "interrupted", now.Add(time.Second), now.Add(time.Second)); !errors.Is(err, ErrRadiusAllocationInput) {
		t.Fatalf("expected ErrRadiusAllocationInput for nextAttempt <= now, got %v", err)
	}
	assertUnchanged(t)

	// 4. Expired lease must be rejected without mutating the intent.
	expiredNow := now.Add(30 * time.Second) // lease_expires_at > now.Unix() fails at equality
	if err := ReleaseRadiusRetirementForRetry(g, claimed.Id, "worker-rel", "tok-rel-1", "interrupted", expiredNow, expiredNow.Add(30*time.Second)); !errors.Is(err, ErrRadiusAllocationState) {
		t.Fatalf("expected ErrRadiusAllocationState for expired lease, got %v", err)
	}
	assertUnchanged(t)

	// 5. Valid claim releases back to pending, clears claim/lease, preserves counters.
	releaseNow := now.Add(5 * time.Second)
	nextAttempt := releaseNow.Add(30 * time.Second)
	if err := ReleaseRadiusRetirementForRetry(g, claimed.Id, "worker-rel", "tok-rel-1", "context canceled", releaseNow, nextAttempt); err != nil {
		t.Fatalf("expected valid release to succeed, got %v", err)
	}
	var after model.RadiusRetirementIntent
	if err := g.First(&after, claimed.Id).Error; err != nil {
		t.Fatal(err)
	}
	if after.State != radiusRetirementPending || after.ClaimedBy != "" || after.ClaimToken != "" ||
		after.LeaseExpiresAt != 0 || after.NextAttemptAt != nextAttempt.Unix() ||
		after.FailureCount != 4 || after.Attempts != 4 || after.LeaseReclaimCount != 2 ||
		after.LastError != "context canceled" {
		t.Fatalf("unexpected intent state after valid release: %+v", after)
	}
}

func TestRadiusRetirementReleaseAndQuarantineConcurrentFencingRace(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(7000, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "release-race-1", VictimSessionKey: "release-race-victim",
		VictimOwnerVersion: 1, VictimIP: "10.10.2.102", Protocol: "openconnect",
		GroupID: 7, NASIdentity: "nas-race", ClientIdentity: "alice",
		State: radiusRetirementPending, FailureCount: 2,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
	}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := ClaimNextRadiusRetirement(g, "worker-a", "tok-valid", now, 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("claim failed: ok=%v err=%v", ok, err)
	}

	// Compete: valid worker releasing vs stale worker trying to quarantine, plus
	// another goroutine trying to quarantine with the same valid token.
	start := make(chan struct{})
	type outcome struct {
		name string
		err  error
	}
	results := make(chan outcome, 3)

	go func() {
		<-start
		results <- outcome{
			name: "valid-release",
			err:  ReleaseRadiusRetirementForRetry(g, claimed.Id, "worker-a", "tok-valid", "ctx canceled", now.Add(time.Second), now.Add(31*time.Second)),
		}
	}()
	go func() {
		<-start
		results <- outcome{
			name: "stale-quarantine",
			err:  QuarantineRadiusRetirement(g, claimed.Id, "worker-b", "tok-stale", "invalid_input", "stale", now.Add(time.Second)),
		}
	}()
	go func() {
		<-start
		results <- outcome{
			name: "valid-quarantine",
			err:  QuarantineRadiusRetirement(g, claimed.Id, "worker-a", "tok-valid", "unsupported_protocol", "perm", now.Add(time.Second)),
		}
	}()

	close(start)
	resMap := make(map[string]error, 3)
	for i := 0; i < 3; i++ {
		r := <-results
		resMap[r.name] = r.err
	}

	if !errors.Is(resMap["stale-quarantine"], ErrRadiusAllocationState) {
		t.Fatalf("stale claim must fail with ErrRadiusAllocationState, got %v", resMap["stale-quarantine"])
	}
	relOK := resMap["valid-release"] == nil
	quarOK := resMap["valid-quarantine"] == nil
	if relOK == quarOK {
		t.Fatalf("exactly one valid fenced transition must win: release=%v quarantine=%v", resMap["valid-release"], resMap["valid-quarantine"])
	}

	var final model.RadiusRetirementIntent
	if err := g.First(&final, claimed.Id).Error; err != nil {
		t.Fatal(err)
	}
	if final.ClaimedBy != "" || final.ClaimToken != "" || final.LeaseExpiresAt != 0 {
		t.Fatalf("claim/lease must be cleared in final state: %+v", final)
	}
	if relOK {
		if final.State != radiusRetirementPending || final.FailureCount != 2 {
			t.Fatalf("expected pending with FailureCount=2 after release win, got %+v", final)
		}
	} else {
		if final.State != radiusRetirementQuarantined || final.FailureCount != 3 || final.QuarantineReason != "unsupported_protocol" {
			t.Fatalf("expected quarantined with FailureCount=3 after quarantine win, got %+v", final)
		}
	}
}

func TestRadiusRetirementStage3CSummaryListAuditAndActorRequeue(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(8000, 0)

	// Seed intents covering all summary categories + overlaps:
	// 1. Quarantined (unsupported_protocol)
	// 2. Quarantined (max_cycle_failures)
	// 3. Pending with high failure (5 - 0 >= 5) AND high reclaim (repeated crash)
	// 4. Processing with expired lease AND high reclaim (repeated crash)
	// 5. Completed with historical failures/reclaims
	rows := []model.RadiusRetirementIntent{
		{
			IntentKey: "s3c-q1", VictimSessionKey: "s3c-v1", VictimOwnerVersion: 1,
			VictimIP: "10.10.3.1", Protocol: "wireguard", GroupID: 1, NASIdentity: "n1", ClientIdentity: "c1",
			State: radiusRetirementQuarantined, QuarantineReason: "unsupported_protocol", QuarantinedAt: 7900,
			FailureCount: 1, LeaseReclaimCount: 0, CreatedAt: 7800, UpdatedAt: 7900,
		},
		{
			IntentKey: "s3c-q2", VictimSessionKey: "s3c-v2", VictimOwnerVersion: 1,
			VictimIP: "10.10.3.2", Protocol: "openconnect", GroupID: 1, NASIdentity: "n1", ClientIdentity: "c2",
			State: radiusRetirementQuarantined, QuarantineReason: "max_cycle_failures", QuarantinedAt: 7910,
			FailureCount: 20, LeaseReclaimCount: 1, CreatedAt: 7801, UpdatedAt: 7910,
		},
		{
			IntentKey: "s3c-hf", VictimSessionKey: "s3c-v3", VictimOwnerVersion: 1,
			VictimIP: "10.10.3.3", Protocol: "openconnect", GroupID: 1, NASIdentity: "n1", ClientIdentity: "c3",
			State: radiusRetirementPending, FailureCount: 5, RequeueFailureBaseline: 0, LeaseReclaimCount: 3,
			CreatedAt: 7802, UpdatedAt: 7920,
		},
		{
			IntentKey: "s3c-exp", VictimSessionKey: "s3c-v4", VictimOwnerVersion: 1,
			VictimIP: "10.10.3.4", Protocol: "ikev2", GroupID: 1, NASIdentity: "n1", ClientIdentity: "c4",
			State: radiusRetirementProcessing, ClaimedBy: "w1", ClaimToken: "tok-exp", LeaseExpiresAt: 7999,
			FailureCount: 2, LeaseReclaimCount: 4, CreatedAt: 7803, UpdatedAt: 7930,
		},
		{
			IntentKey: "s3c-done", VictimSessionKey: "s3c-v5", VictimOwnerVersion: 1,
			VictimIP: "10.10.3.5", Protocol: "openconnect", GroupID: 1, NASIdentity: "n1", ClientIdentity: "c5",
			State: radiusRetirementCompleted, FailureCount: 7, LeaseReclaimCount: 2, CompletedAt: 7950,
			CreatedAt: 7804, UpdatedAt: 7950,
		},
	}
	for i := range rows {
		if err := g.Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	summary, err := GetRadiusRetirementAttentionSummary(g, now, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if summary.PendingCount != 1 || summary.ProcessingCount != 1 || summary.QuarantinedCount != 2 || summary.CompletedCount != 1 {
		t.Fatalf("unexpected state counts: %+v", summary)
	}
	if summary.HighFailurePendingCount != 1 || summary.RepeatedCrashCount != 2 || summary.ExpiredLeaseCount != 1 {
		t.Fatalf("unexpected warning counts: %+v", summary)
	}
	// Unique attention intents: q1, q2, hf, exp => 4 (not double-counted with repeatedCrashCount).
	if summary.AttentionCount != 4 {
		t.Fatalf("expected unique AttentionCount=4, got %d", summary.AttentionCount)
	}
	if summary.HistoricalTotalFailureCount != 35 || summary.HistoricalTotalLeaseReclaimCount != 10 {
		t.Fatalf("unexpected historical totals: %+v", summary)
	}
	if summary.ActiveFailureCount != 28 || summary.ActiveLeaseReclaimCount != 8 {
		t.Fatalf("unexpected active totals: %+v", summary)
	}
	if len(summary.QuarantineReasons) != 2 {
		t.Fatalf("expected 2 quarantine reasons, got %+v", summary.QuarantineReasons)
	}

	// Cursor pagination for Attention list (4 items total, page size 2).
	page1, more1, err := ListRadiusRetirementAttentionIntents(g, "attention", 0, 2, now, 0)
	if err != nil || !more1 || len(page1) != 2 {
		t.Fatalf("page1 unexpected: len=%d more=%v err=%v", len(page1), more1, err)
	}
	if page1[0].Id <= page1[1].Id {
		t.Fatalf("expected DESC ordering, got %d, %d", page1[0].Id, page1[1].Id)
	}
	page2, more2, err := ListRadiusRetirementAttentionIntents(g, "attention", page1[1].Id, 2, now, 0)
	if err != nil || more2 || len(page2) != 2 {
		t.Fatalf("page2 unexpected: len=%d more=%v err=%v", len(page2), more2, err)
	}

	// RequeueWithActor must reject actorID <= 0.
	if err := RequeueQuarantinedRadiusRetirementWithActor(g, rows[1].Id, 0, "owner", "reason", now); !errors.Is(err, ErrRadiusAllocationInput) {
		t.Fatalf("expected ErrRadiusAllocationInput for actorID<=0, got %v", err)
	}

	// Requeue s3c-q2 twice across cycles to test reverse-chronological Audit pagination.
	if err := RequeueQuarantinedRadiusRetirementWithActor(g, rows[1].Id, 42, "owner-admin", "first fix", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := ClaimNextRadiusRetirement(g, "w-requeue", "tok-rq-1", now.Add(2*time.Second), 30*time.Second)
	if err != nil || !ok || claimed.Id != rows[1].Id {
		t.Fatalf("claim after requeue failed: ok=%v err=%v claimed=%+v", ok, err, claimed)
	}
	if err := QuarantineRadiusRetirement(g, claimed.Id, "w-requeue", "tok-rq-1", "max_cycle_failures", "second failure", now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := RequeueQuarantinedRadiusRetirementWithActor(g, rows[1].Id, 99, "second-owner", "second fix", now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}

	audits1, auditMore1, err := ListRadiusRetirementAuditLogsPage(g, rows[1].Id, 0, 1)
	if err != nil || !auditMore1 || len(audits1) != 1 {
		t.Fatalf("audit page1 failed: len=%d more=%v err=%v", len(audits1), auditMore1, err)
	}
	if audits1[0].ActorID != 99 || audits1[0].Actor != "second-owner" || audits1[0].Reason != "second fix" {
		t.Fatalf("expected newest audit log first, got %+v", audits1[0])
	}
	audits2, auditMore2, err := ListRadiusRetirementAuditLogsPage(g, rows[1].Id, audits1[0].Id, 1)
	if err != nil || auditMore2 || len(audits2) != 1 {
		t.Fatalf("audit page2 failed: len=%d more=%v err=%v", len(audits2), auditMore2, err)
	}
	if audits2[0].ActorID != 42 || audits2[0].Actor != "owner-admin" || audits2[0].Reason != "first fix" {
		t.Fatalf("expected older audit log second, got %+v", audits2[0])
	}
}

func TestRadiusRetirementRequeueConcurrentRace(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(8500, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey: "s3c-race-rq", VictimSessionKey: "s3c-race-v", VictimOwnerVersion: 1,
		VictimIP: "10.10.3.99", Protocol: "openconnect", GroupID: 1, NASIdentity: "n1", ClientIdentity: "c1",
		State: radiusRetirementQuarantined, QuarantineReason: "max_cycle_failures", QuarantinedAt: 8400,
		FailureCount: 20, CreatedAt: 8300, UpdatedAt: 8400,
	}
	if err := g.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	for i, actorID := range []int{11, 22} {
		go func(idx, id int) {
			<-start
			errs <- RequeueQuarantinedRadiusRetirementWithActor(g, intent.Id, id, fmt.Sprintf("owner-%d", idx), "concurrent requeue", now.Add(time.Duration(idx)*time.Second))
		}(i, actorID)
	}
	close(start)
	err1, err2 := <-errs, <-errs
	if (err1 == nil) == (err2 == nil) {
		t.Fatalf("expected exactly one concurrent requeue to succeed, got err1=%v err2=%v", err1, err2)
	}
	if err1 != nil && !errors.Is(err1, ErrRadiusAllocationState) {
		t.Fatalf("expected ErrRadiusAllocationState on loser, got %v", err1)
	}
	if err2 != nil && !errors.Is(err2, ErrRadiusAllocationState) {
		t.Fatalf("expected ErrRadiusAllocationState on loser, got %v", err2)
	}
	logs, err := ListRadiusRetirementAuditLogs(g, intent.Id, 10)
	if err != nil || len(logs) != 1 {
		t.Fatalf("expected exactly 1 audit log from winning requeue, got len=%d err=%v", len(logs), err)
	}
}

func TestRadiusRetirementAuditLogMigrationAddsActorIDAndPreservesRows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stage3a-audit.db")
	gdb, err := gorm.Open(sqlite.Open(dbPath+sqliteDSNParams), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}

	// Stage 3A/3B DDL for radius_retirement_intents and radius_retirement_audit_logs (WITHOUT actor_id).
	stage3ABDDL := `
CREATE TABLE radius_retirement_intents (id integer PRIMARY KEY AUTOINCREMENT, intent_key text NOT NULL, victim_session_key text NOT NULL, victim_owner_version integer NOT NULL, victim_ip text NOT NULL, protocol text NOT NULL, group_id integer NOT NULL, nas_identity text NOT NULL, client_identity text NOT NULL, counter_generation text NOT NULL DEFAULT '', counter_sample_id text NOT NULL DEFAULT '', traffic_fold_state text NOT NULL DEFAULT 'pending', accounting_detach_state text NOT NULL DEFAULT 'pending', tunnel_termination_state text NOT NULL DEFAULT 'pending', tunnel_terminated_at integer NOT NULL DEFAULT 0, state text NOT NULL DEFAULT 'prepared', attempts integer NOT NULL DEFAULT 0, failure_count integer NOT NULL DEFAULT 0, lease_reclaim_count integer NOT NULL DEFAULT 0, requeue_count integer NOT NULL DEFAULT 0, requeue_failure_baseline integer NOT NULL DEFAULT 0, last_error text NOT NULL DEFAULT '', quarantined_at integer NOT NULL DEFAULT 0, quarantine_reason text NOT NULL DEFAULT '', claim_token text NOT NULL DEFAULT '', claimed_by text NOT NULL DEFAULT '', lease_expires_at integer NOT NULL DEFAULT 0, next_attempt_at integer NOT NULL DEFAULT 0, created_at integer NOT NULL DEFAULT 0, updated_at integer NOT NULL DEFAULT 0, completed_at integer NOT NULL DEFAULT 0);
CREATE TABLE radius_retirement_audit_logs (id integer PRIMARY KEY AUTOINCREMENT, intent_id integer NOT NULL, intent_key text NOT NULL, action text NOT NULL, actor text NOT NULL, reason text NOT NULL, previous_state text NOT NULL, new_state text NOT NULL, previous_quarantine_reason text NOT NULL DEFAULT '', previous_last_error text NOT NULL DEFAULT '', attempts_snapshot integer NOT NULL DEFAULT 0, failure_count_snapshot integer NOT NULL DEFAULT 0, lease_reclaim_count_snapshot integer NOT NULL DEFAULT 0, created_at integer NOT NULL);
`
	if err := gdb.Exec(stage3ABDDL).Error; err != nil {
		t.Fatalf("create Stage 3A/3B DDL: %v", err)
	}

	// Seed 1 quarantined intent + 2 legacy audit rows (without actor_id).
	if err := gdb.Exec(`
INSERT INTO radius_retirement_intents (
	id, intent_key, victim_session_key, victim_owner_version, victim_ip, protocol, group_id,
	nas_identity, client_identity, state, attempts, failure_count, lease_reclaim_count,
	requeue_count, requeue_failure_baseline, last_error, quarantined_at, quarantine_reason,
	created_at, updated_at
) VALUES (
	10, 'mig-s3c-1', 'mig-v-1', 1, '10.10.5.10', 'openconnect', 17,
	'nas-mig', 'alice', 'quarantined', 22, 20, 2,
	2, 10, 'ambiguous session', 9100, 'max_cycle_failures',
	9000, 9100
)`).Error; err != nil {
		t.Fatalf("seed intent: %v", err)
	}

	if err := gdb.Exec(`
INSERT INTO radius_retirement_audit_logs (
	id, intent_id, intent_key, action, actor, reason, previous_state, new_state,
	previous_quarantine_reason, previous_last_error, attempts_snapshot,
	failure_count_snapshot, lease_reclaim_count_snapshot, created_at
) VALUES
	(1, 10, 'mig-s3c-1', 'requeue', 'legacy-admin-1', 'first recovery', 'quarantined', 'pending', 'max_cycle_failures', 'err-1', 11, 10, 1, 9050),
	(2, 10, 'mig-s3c-1', 'requeue', 'legacy-admin-2', 'second recovery', 'quarantined', 'pending', 'manual_hold', 'err-2', 20, 18, 2, 9080)
`).Error; err != nil {
		t.Fatalf("seed legacy audit rows: %v", err)
	}

	// Run real project migration (AutoMigrate + migrateRadiusAllocationIndexes).
	if err := gdb.AutoMigrate(&model.RadiusAllocationTransaction{}, &model.RadiusRetirementIntent{}, &model.RadiusRetirementAuditLog{}); err != nil {
		t.Fatalf("Stage 3C AutoMigrate failed: %v", err)
	}
	if err := migrateRadiusAllocationIndexes(gdb); err != nil {
		t.Fatalf("Stage 3C index/trigger migration failed: %v", err)
	}

	// Verify actor_id column exists.
	var cols []struct {
		Name string `gorm:"column:name"`
	}
	if err := gdb.Raw("PRAGMA table_info(radius_retirement_audit_logs)").Scan(&cols).Error; err != nil {
		t.Fatal(err)
	}
	hasActorID := false
	for _, c := range cols {
		if c.Name == "actor_id" {
			hasActorID = true
			break
		}
	}
	if !hasActorID {
		t.Fatal("expected actor_id column in radius_retirement_audit_logs after migration")
	}

	// Verify legacy rows preserved intact with ActorID == 0.
	legacyLogs, err := ListRadiusRetirementAuditLogs(gdb, 10, 10)
	if err != nil || len(legacyLogs) != 2 {
		t.Fatalf("expected 2 legacy audit rows, got len=%d err=%v", len(legacyLogs), err)
	}
	if legacyLogs[0].Id != 1 || legacyLogs[0].ActorID != 0 || legacyLogs[0].Actor != "legacy-admin-1" ||
		legacyLogs[0].Reason != "first recovery" || legacyLogs[0].PreviousQuarantineReason != "max_cycle_failures" ||
		legacyLogs[0].PreviousLastError != "err-1" || legacyLogs[0].AttemptsSnapshot != 11 ||
		legacyLogs[0].FailureCountSnapshot != 10 || legacyLogs[0].LeaseReclaimCountSnapshot != 1 ||
		legacyLogs[0].CreatedAt != 9050 {
		t.Fatalf("legacy audit row 1 altered: %+v", legacyLogs[0])
	}
	if legacyLogs[1].Id != 2 || legacyLogs[1].ActorID != 0 || legacyLogs[1].Actor != "legacy-admin-2" ||
		legacyLogs[1].Reason != "second recovery" || legacyLogs[1].PreviousQuarantineReason != "manual_hold" ||
		legacyLogs[1].PreviousLastError != "err-2" || legacyLogs[1].AttemptsSnapshot != 20 ||
		legacyLogs[1].FailureCountSnapshot != 18 || legacyLogs[1].LeaseReclaimCountSnapshot != 2 ||
		legacyLogs[1].CreatedAt != 9080 {
		t.Fatalf("legacy audit row 2 altered: %+v", legacyLogs[1])
	}

	// Verify audit index and append-only triggers exist.
	var master []struct {
		Type string
		Name string
	}
	if err := gdb.Raw("SELECT type, name FROM sqlite_master WHERE tbl_name = 'radius_retirement_audit_logs'").Scan(&master).Error; err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, m := range master {
		found[m.Type+":"+m.Name] = true
	}
	for _, req := range []string{
		"index:idx_radius_retirement_audit_intent",
		"trigger:trg_radius_retirement_audit_no_update",
		"trigger:trg_radius_retirement_audit_no_delete",
	} {
		if !found[req] {
			t.Fatalf("missing %s after migration, got %+v", req, found)
		}
	}

	// Insert new audit row via RequeueQuarantinedRadiusRetirementWithActor with real ActorID.
	if err := RequeueQuarantinedRadiusRetirementWithActor(gdb, 10, 77, "owner-migrated", "post-migration requeue", time.Unix(9200, 0)); err != nil {
		t.Fatalf("requeue with actor failed after migration: %v", err)
	}
	allLogs, err := ListRadiusRetirementAuditLogs(gdb, 10, 10)
	if err != nil || len(allLogs) != 3 {
		t.Fatalf("expected 3 audit rows after new requeue, got len=%d err=%v", len(allLogs), err)
	}
	newest := allLogs[2]
	if newest.ActorID != 77 || newest.Actor != "owner-migrated" || newest.Reason != "post-migration requeue" {
		t.Fatalf("unexpected migrated new audit row: %+v", newest)
	}

	// Verify GORM and raw SQL UPDATE/DELETE remain blocked.
	if err := gdb.Model(&newest).Update("reason", "tampered").Error; err == nil {
		t.Fatal("expected GORM Update on migrated audit log to fail")
	}
	if err := gdb.Delete(&newest).Error; err == nil {
		t.Fatal("expected GORM Delete on migrated audit log to fail")
	}
	if err := gdb.Exec("UPDATE radius_retirement_audit_logs SET reason = 'tampered' WHERE id = ?", newest.Id).Error; err == nil {
		t.Fatal("expected raw SQL UPDATE on migrated audit log to fail")
	}
	if err := gdb.Exec("DELETE FROM radius_retirement_audit_logs WHERE id = ?", newest.Id).Error; err == nil {
		t.Fatal("expected raw SQL DELETE on migrated audit log to fail")
	}
}
