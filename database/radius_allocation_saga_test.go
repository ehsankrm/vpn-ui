package database

import (
 "errors"
 "fmt"
 "path/filepath"
 "testing"
 "sync"
 "time"

 "github.com/mhsanaei/3x-ui/v2/database/model"
 "gorm.io/driver/sqlite"
 "gorm.io/gorm"
)
func radiusSagaTestDB(t *testing.T)*gorm.DB{
 t.Helper();gdb,err:=gorm.Open(sqlite.Open(filepath.Join(t.TempDir(),"radius-saga.db")+sqliteDSNParams),&gorm.Config{});if err!=nil{t.Fatal(err)}
 if err:=gdb.AutoMigrate(&model.NftQuotaAuthSession{},&model.RadiusAllocationTransaction{},&model.RadiusAllocationOwner{},&model.RadiusRetirementIntent{},&model.RadiusAllocationFoldSample{});err!=nil{t.Fatal(err)}
 if err:=migrateNftQuotaAuthSessionIndexes(gdb);err!=nil{t.Fatal(err)};if err:=migrateRadiusAllocationIndexes(gdb);err!=nil{t.Fatal(err)};return gdb
}

func markRadiusAllocationReady(t *testing.T, g *gorm.DB, token string, hasPrior bool, now time.Time) {
	t.Helper()
	if hasPrior {
		for _, step := range []string{"tunnel_termination", "traffic_fold"} {
			if err := MarkRadiusAllocationStep(g, token, step, now); err != nil { t.Fatalf("mark %s: %v", step, err) }
		}
	}
	if err := MarkRadiusAllocationStep(g, token, "kernel_rules_replace", now); err != nil { t.Fatalf("mark kernel rules: %v", err) }
}

func TestPrepareRadiusAllocationIsAtomicAndIdempotent(t *testing.T){
 g:=radiusSagaTestDB(t);now:=time.Unix(100,0);in:=RadiusAllocationPrepareInput{ReservationToken:"reserve-a",NewSessionKey:"session-new",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"alice",MatchIP:"10.10.0.4",Now:now}
 first,created,err:=PrepareRadiusAllocation(g,in);if err!=nil||!created{t.Fatalf("first prepare created=%v err=%v",created,err)}
 second,created,err:=PrepareRadiusAllocation(g,in);if err!=nil||created||second.Id!=first.Id{t.Fatalf("retry created=%v row=%+v err=%v",created,second,err)}
 for table,want:=range map[string]int64{"nft_quota_auth_sessions":1,"radius_allocation_transactions":1,"radius_retirement_intents":0}{var n int64;if err:=g.Table(table).Count(&n).Error;err!=nil{t.Fatal(err)};if n!=want{t.Fatalf("%s=%d want %d",table,n,want)}}
 changed:=in;changed.ClientIdentity="mallory";if _,_,err:=PrepareRadiusAllocation(g,changed);!errors.Is(err,ErrRadiusAllocationConflict){t.Fatalf("mutated retry err=%v",err)}
}
func TestPrepareRadiusAllocationAtomicRollbackOnIntentCollision(t *testing.T){
 g:=radiusSagaTestDB(t);victim:=model.NftQuotaAuthSession{SessionKey:"victim",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"old",MatchIP:"10.10.0.5",State:"active"}
 if err:=g.Create(&victim).Error;err!=nil{t.Fatal(err)};if err:=g.Create(&model.RadiusAllocationOwner{IP:victim.MatchIP,SessionKey:victim.SessionKey,Protocol:victim.Protocol,GroupID:7,NASIdentity:"nas-a",ClientIdentity:"old",Version:3}).Error;err!=nil{t.Fatal(err)}
 if err:=g.Create(&model.RadiusRetirementIntent{IntentKey:"reserve-b-retire",VictimSessionKey:"victim",VictimOwnerVersion:3,VictimIP:victim.MatchIP,Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"old",State:"prepared"}).Error;err!=nil{t.Fatal(err)}
 in:=RadiusAllocationPrepareInput{ReservationToken:"reserve-b",NewSessionKey:"session-b",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"new",MatchIP:victim.MatchIP,PriorSessionKey:"victim",PriorOwnerVersion:3}
 if _,_,err:=PrepareRadiusAllocation(g,in);err==nil{t.Fatal("expected collision")}
 for table,want:=range map[string]int64{"nft_quota_auth_sessions":1,"radius_allocation_transactions":0}{var n int64;if err:=g.Table(table).Count(&n).Error;err!=nil{t.Fatal(err)};if n!=want{t.Fatalf("%s=%d want %d",table,n,want)}}
}
func TestCommitRadiusAllocationActivatesIntentAndIsIdempotent(t *testing.T){
 g:=radiusSagaTestDB(t);now:=time.Unix(200,0);v:=model.NftQuotaAuthSession{SessionKey:"victim-c",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"old",MatchIP:"10.10.0.6",State:"active"}
 if err:=g.Create(&v).Error;err!=nil{t.Fatal(err)};if err:=g.Create(&model.RadiusAllocationOwner{IP:v.MatchIP,SessionKey:v.SessionKey,Protocol:v.Protocol,GroupID:7,NASIdentity:v.NASIdentity,ClientIdentity:v.ClientIdentity,Version:9}).Error;err!=nil{t.Fatal(err)}
 in:=RadiusAllocationPrepareInput{ReservationToken:"reserve-c",NewSessionKey:"session-c",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"new",MatchIP:v.MatchIP,PriorSessionKey:v.SessionKey,PriorOwnerVersion:9,Now:now}
 if _,created,err:=PrepareRadiusAllocation(g,in);err!=nil||!created{t.Fatalf("prepare created=%v err=%v",created,err)}
 markRadiusAllocationReady(t,g,"reserve-c",true,now)
 row,err:=CommitRadiusAllocation(g,"reserve-c",now.Add(time.Second));if err!=nil{t.Fatal(err)};if row.State!=radiusAllocationCommitted||row.NewOwnerVersion!=10{t.Fatalf("row=%+v",row)}
 var owner model.RadiusAllocationOwner;if err:=g.Where("ip = ?",v.MatchIP).First(&owner).Error;err!=nil{t.Fatal(err)};if owner.SessionKey!="session-c"||owner.Version!=10{t.Fatalf("owner=%+v",owner)}
 var oldS,newS model.NftQuotaAuthSession;_ = g.Where("session_key = ?",v.SessionKey).First(&oldS).Error;_ = g.Where("session_key = ?","session-c").First(&newS).Error
 if oldS.State!="retiring"||newS.State!="active"{t.Fatalf("states old=%s new=%s",oldS.State,newS.State)}
 pending,err:=ListPendingRadiusRetirements(g,10);if err!=nil||len(pending)!=1||pending[0].VictimSessionKey!=v.SessionKey{t.Fatalf("pending=%+v err=%v",pending,err)}
 if _,err:=CommitRadiusAllocation(g,"reserve-c",now.Add(2*time.Second));err!=nil{t.Fatal(err)}
 var count int64;if err:=g.Model(&model.RadiusRetirementIntent{}).Count(&count).Error;err!=nil||count!=1{t.Fatalf("intent count=%d err=%v",count,err)}
}
func TestCommitRadiusAllocationRejectsStaleOwner(t *testing.T){
 g:=radiusSagaTestDB(t);v:=model.NftQuotaAuthSession{SessionKey:"victim-d",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"old",MatchIP:"10.10.0.7",State:"active"}
 if err:=g.Create(&v).Error;err!=nil{t.Fatal(err)};if err:=g.Create(&model.RadiusAllocationOwner{IP:v.MatchIP,SessionKey:v.SessionKey,Protocol:v.Protocol,GroupID:7,NASIdentity:v.NASIdentity,ClientIdentity:v.ClientIdentity,Version:4}).Error;err!=nil{t.Fatal(err)}
 in:=RadiusAllocationPrepareInput{ReservationToken:"reserve-d",NewSessionKey:"session-d",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"new",MatchIP:v.MatchIP,PriorSessionKey:v.SessionKey,PriorOwnerVersion:4}
 if _,_,err:=PrepareRadiusAllocation(g,in);err!=nil{t.Fatal(err)};if err:=g.Model(&model.RadiusAllocationOwner{}).Where("ip = ?",v.MatchIP).Update("version",5).Error;err!=nil{t.Fatal(err)}
 markRadiusAllocationReady(t,g,"reserve-d",true,time.Now())
 if _,err:=CommitRadiusAllocation(g,"reserve-d",time.Now());!errors.Is(err,ErrRadiusAllocationConflict){t.Fatalf("stale commit err=%v",err)}
 var row model.RadiusAllocationTransaction;if err:=g.Where("reservation_token = ?","reserve-d").First(&row).Error;err!=nil{t.Fatal(err)};if row.State!="prepared"{t.Fatalf("state=%s",row.State)}
}
func TestAbortRadiusAllocationOnlyBeforeCommit(t *testing.T){
 g:=radiusSagaTestDB(t);in:=RadiusAllocationPrepareInput{ReservationToken:"reserve-e",NewSessionKey:"session-e",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"alice",MatchIP:"10.10.0.8"}
 if _,_,err:=PrepareRadiusAllocation(g,in);err!=nil{t.Fatal(err)}
 if err:=AbortRadiusAllocation(g,"reserve-e",time.Unix(300,0));err!=nil{t.Fatal(err)};if err:=AbortRadiusAllocation(g,"reserve-e",time.Unix(301,0));err!=nil{t.Fatalf("retry abort: %v",err)}
 if _,err:=CommitRadiusAllocation(g,"reserve-e",time.Now());!errors.Is(err,ErrRadiusAllocationState){t.Fatalf("commit aborted err=%v",err)}
 var s model.NftQuotaAuthSession;if err:=g.Where("session_key = ?","session-e").First(&s).Error;err!=nil{t.Fatal(err)};if s.State!="aborted"{t.Fatalf("session state=%s",s.State)}
}

func TestCommitRadiusAllocationRollsBackWhenRetirementIntentMissing(t *testing.T) {
 g := radiusSagaTestDB(t)
 victim := model.NftQuotaAuthSession{SessionKey:"victim-rollback", Protocol:"openconnect", GroupID:7, NASIdentity:"nas-a", ClientIdentity:"old", MatchIP:"10.10.0.9", State:"active"}
 if err := g.Create(&victim).Error; err != nil { t.Fatal(err) }
 if err := g.Create(&model.RadiusAllocationOwner{IP:victim.MatchIP, SessionKey:victim.SessionKey, Protocol:victim.Protocol, GroupID:victim.GroupID, NASIdentity:victim.NASIdentity, ClientIdentity:victim.ClientIdentity, Version:11}).Error; err != nil { t.Fatal(err) }
 in := RadiusAllocationPrepareInput{ReservationToken:"reserve-rollback", NewSessionKey:"session-rollback", Protocol:"openconnect", GroupID:7, NASIdentity:"nas-a", ClientIdentity:"new", MatchIP:victim.MatchIP, PriorSessionKey:victim.SessionKey, PriorOwnerVersion:11, Now:time.Unix(400,0)}
 if _, created, err := PrepareRadiusAllocation(g,in); err != nil || !created { t.Fatalf("prepare created=%v err=%v",created,err) }
 markRadiusAllocationReady(t,g,"reserve-rollback",true,time.Unix(400,0))
 if err := g.Where("intent_key = ?", "reserve-rollback-retire").Delete(&model.RadiusRetirementIntent{}).Error; err != nil { t.Fatal(err) }
 if _, err := CommitRadiusAllocation(g,"reserve-rollback",time.Unix(401,0)); !errors.Is(err,ErrRadiusAllocationConflict) { t.Fatalf("commit err=%v",err) }
 var owner model.RadiusAllocationOwner
 if err := g.Where("ip = ?",victim.MatchIP).First(&owner).Error; err != nil { t.Fatal(err) }
 if owner.SessionKey != victim.SessionKey || owner.Version != 11 { t.Fatalf("owner changed despite rollback: %+v",owner) }
 var oldSession, newSession model.NftQuotaAuthSession
 if err := g.Where("session_key = ?",victim.SessionKey).First(&oldSession).Error; err != nil { t.Fatal(err) }
 if err := g.Where("session_key = ?","session-rollback").First(&newSession).Error; err != nil { t.Fatal(err) }
 if oldSession.State != "active" || newSession.State != "prepared" { t.Fatalf("session states old=%s new=%s",oldSession.State,newSession.State) }
 var tx model.RadiusAllocationTransaction
 if err := g.Where("reservation_token = ?","reserve-rollback").First(&tx).Error; err != nil { t.Fatal(err) }
 if tx.State != radiusAllocationPrepared { t.Fatalf("transaction state=%s",tx.State) }
}

func TestPrepareRadiusAllocationConcurrentSameIPHasSingleWinner(t *testing.T) {
 g := radiusSagaTestDB(t)
 const workers = 8
 start := make(chan struct{})
 type outcome struct { created bool; err error }
 results := make(chan outcome, workers)
 var wg sync.WaitGroup
 for i:=0; i<workers; i++ {
  wg.Add(1)
  go func(i int) {
   defer wg.Done()
   <-start
   in := RadiusAllocationPrepareInput{
    ReservationToken: fmt.Sprintf("parallel-reserve-%d", i),
    NewSessionKey: fmt.Sprintf("parallel-session-%d", i),
    Protocol: "openconnect", GroupID: 7, NASIdentity: "nas-a",
    ClientIdentity: fmt.Sprintf("client-%d", i), MatchIP: "10.10.0.44",
   }
   _, created, err := PrepareRadiusAllocation(g, in)
   results <- outcome{created:created, err:err}
  }(i)
 }
 close(start)
 wg.Wait()
 close(results)
 winners := 0
 for result := range results {
  if result.created { winners++ }
  if result.err != nil && !errors.Is(result.err, ErrRadiusAllocationConflict) {
   t.Fatalf("unexpected prepare error: %v", result.err)
  }
 }
 if winners != 1 { t.Fatalf("successful reservations=%d want exactly 1", winners) }
 var txCount, sessionCount int64
 if err:=g.Model(&model.RadiusAllocationTransaction{}).Where("ip = ? AND state = ?", "10.10.0.44", radiusAllocationPrepared).Count(&txCount).Error; err!=nil { t.Fatal(err) }
 if err:=g.Model(&model.NftQuotaAuthSession{}).Where("match_ip = ? AND state = ?", "10.10.0.44", "prepared").Count(&sessionCount).Error; err!=nil { t.Fatal(err) }
 if txCount != 1 || sessionCount != 1 { t.Fatalf("prepared tx=%d sessions=%d; want one each", txCount, sessionCount) }
}

func TestPreparedRadiusAllocationSurvivesDatabaseReopenAndCanBeRecovered(t *testing.T) {
 path := filepath.Join(t.TempDir(), "radius-restart.db")
 open := func() *gorm.DB {
  g, err := gorm.Open(sqlite.Open(path+sqliteDSNParams), &gorm.Config{})
  if err != nil { t.Fatal(err) }
  if err := g.AutoMigrate(&model.NftQuotaAuthSession{}, &model.RadiusAllocationTransaction{}, &model.RadiusAllocationOwner{}, &model.RadiusRetirementIntent{}); err != nil { t.Fatal(err) }
  if err := migrateNftQuotaAuthSessionIndexes(g); err != nil { t.Fatal(err) }
  if err := migrateRadiusAllocationIndexes(g); err != nil { t.Fatal(err) }
  return g
 }
 g := open()
 input := RadiusAllocationPrepareInput{ReservationToken:"restart-reserve", NewSessionKey:"restart-session", Protocol:"openconnect", GroupID:7, NASIdentity:"nas-a", ClientIdentity:"alice", MatchIP:"10.10.0.45", Now:time.Unix(500,0)}
 if _, created, err := PrepareRadiusAllocation(g,input); err != nil || !created { t.Fatalf("prepare created=%v err=%v",created,err) }
 sqlDB, err := g.DB(); if err != nil { t.Fatal(err) }
 if err := sqlDB.Close(); err != nil { t.Fatal(err) }

 reopened := open()
 prepared, err := ListPreparedRadiusAllocations(reopened,10)
 if err != nil { t.Fatal(err) }
 if len(prepared)!=1 || prepared[0].ReservationToken!="restart-reserve" || prepared[0].NewSessionKey!="restart-session" {
  t.Fatalf("prepared recovery rows=%+v",prepared)
 }
 markRadiusAllocationReady(t,reopened,"restart-reserve",false,time.Unix(501,0))
 committed, err := CommitRadiusAllocation(reopened,"restart-reserve",time.Unix(501,0))
 if err != nil { t.Fatal(err) }
 if committed.State!=radiusAllocationCommitted { t.Fatalf("recovered transaction state=%s",committed.State) }
 again, err := ListPreparedRadiusAllocations(reopened,10)
 if err != nil || len(again)!=0 { t.Fatalf("prepared rows after commit=%+v err=%v",again,err) }
}

func TestRadiusRetirementLeaseFencesExpiredWorkerAndRequiresAllSteps(t *testing.T) {
 g:=radiusSagaTestDB(t);now:=time.Unix(700,0)
 intent:=model.RadiusRetirementIntent{IntentKey:"lease-a",VictimSessionKey:"lease-victim",VictimOwnerVersion:1,VictimIP:"10.10.0.70",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"alice",State:radiusRetirementPending}
 if err:=g.Create(&intent).Error;err!=nil{t.Fatal(err)}
 first,ok,err:=ClaimNextRadiusRetirement(g,"worker-a","fence-a",now,10*time.Second)
 if err!=nil||!ok||first.Id!=intent.Id||first.Attempts!=1{t.Fatalf("first claim=%+v ok=%v err=%v",first,ok,err)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-b","fence-b",now.Add(5*time.Second),10*time.Second);err!=nil||ok{t.Fatalf("early takeover ok=%v err=%v",ok,err)}
 second,ok,err:=ClaimNextRadiusRetirement(g,"worker-b","fence-b",now.Add(11*time.Second),10*time.Second)
 if err!=nil||!ok||second.ClaimToken!="fence-b"||second.Attempts!=2{t.Fatalf("takeover=%+v ok=%v err=%v",second,ok,err)}
 if err:=MarkRadiusRetirementStep(g,intent.Id,"worker-a","fence-a","traffic_fold",now.Add(12*time.Second));!errors.Is(err,ErrRadiusAllocationState){t.Fatalf("stale worker step err=%v",err)}
 if err:=CompleteRadiusRetirement(g,intent.Id,"worker-b","fence-b",now.Add(12*time.Second));!errors.Is(err,ErrRadiusAllocationState){t.Fatalf("premature completion err=%v",err)}
 if err:=MarkRadiusRetirementStep(g,intent.Id,"worker-b","fence-b","traffic_fold",now.Add(12*time.Second));!errors.Is(err,ErrRadiusAllocationState){t.Fatalf("traffic fold before tunnel termination err=%v",err)}
 if err:=MarkRadiusRetirementStep(g,intent.Id,"worker-b","fence-b","accounting_detach",now.Add(12*time.Second));!errors.Is(err,ErrRadiusAllocationState){t.Fatalf("accounting detach before traffic fold err=%v",err)}
 for _,step:=range []string{"tunnel_termination","traffic_fold","accounting_detach"}{if err:=MarkRadiusRetirementStep(g,intent.Id,"worker-b","fence-b",step,now.Add(12*time.Second));err!=nil{t.Fatalf("mark %s: %v",step,err)}}
 if err:=CompleteRadiusRetirement(g,intent.Id,"worker-b","fence-b",now.Add(13*time.Second));err!=nil{t.Fatal(err)}
 var got model.RadiusRetirementIntent;if err:=g.First(&got,intent.Id).Error;err!=nil{t.Fatal(err)}
 if got.State!=radiusRetirementCompleted||got.ClaimToken!=""||got.LeaseExpiresAt!=0||got.Attempts!=2{t.Fatalf("completed intent=%+v",got)}
}

func TestRadiusRetirementRetryReleasesClaimAndHonorsBackoff(t *testing.T) {
 g:=radiusSagaTestDB(t);now:=time.Unix(800,0)
 intent:=model.RadiusRetirementIntent{IntentKey:"lease-retry",VictimSessionKey:"retry-victim",VictimOwnerVersion:1,VictimIP:"10.10.0.80",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"alice",State:radiusRetirementPending}
 if err:=g.Create(&intent).Error;err!=nil{t.Fatal(err)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-a","retry-fence",now,10*time.Second);err!=nil||!ok{t.Fatalf("claim ok=%v err=%v",ok,err)}
 if err:=RetryRadiusRetirement(g,intent.Id,"worker-a","retry-fence","temporary failure",now.Add(time.Second),now.Add(time.Minute));err!=nil{t.Fatal(err)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-b","retry-fence-2",now.Add(30*time.Second),10*time.Second);err!=nil||ok{t.Fatalf("claimed before backoff ok=%v err=%v",ok,err)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-b","retry-fence-2",now.Add(time.Minute),10*time.Second);err!=nil||!ok{t.Fatalf("claim after backoff ok=%v err=%v",ok,err)}
}

func TestRadiusRetirementLeaseRenewalAndSameTokenRetry(t *testing.T) {
 g:=radiusSagaTestDB(t);now:=time.Unix(900,0)
 intent:=model.RadiusRetirementIntent{IntentKey:"lease-renew",VictimSessionKey:"renew-victim",VictimOwnerVersion:1,VictimIP:"10.10.0.90",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"alice",State:radiusRetirementPending}
 if err:=g.Create(&intent).Error;err!=nil{t.Fatal(err)}
 first,ok,err:=ClaimNextRadiusRetirement(g,"worker-a","renew-fence",now,10*time.Second)
 if err!=nil||!ok{t.Fatalf("claim=%+v ok=%v err=%v",first,ok,err)}
 retried,ok,err:=ClaimNextRadiusRetirement(g,"worker-a","renew-fence",now.Add(time.Second),10*time.Second)
 if err!=nil||!ok||retried.Attempts!=1{t.Fatalf("same-token retry=%+v ok=%v err=%v",retried,ok,err)}
 if err:=RenewRadiusRetirementLease(g,intent.Id,"worker-a","renew-fence",now.Add(5*time.Second),20*time.Second);err!=nil{t.Fatal(err)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-b","renew-fence-b",now.Add(15*time.Second),10*time.Second);err!=nil||ok{t.Fatalf("claimed before renewed expiry ok=%v err=%v",ok,err)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-b","renew-fence-b",now.Add(26*time.Second),10*time.Second);err!=nil||!ok{t.Fatalf("takeover after renewed expiry ok=%v err=%v",ok,err)}
 if err:=RenewRadiusRetirementLease(g,intent.Id,"worker-a","renew-fence",now.Add(27*time.Second),10*time.Second);!errors.Is(err,ErrRadiusAllocationState){t.Fatalf("stale renew err=%v",err)}
}

func TestRadiusRetirementLeaseAndRetryDeadlinesDoNotExpireEarlyAtSecondPrecision(t *testing.T) {
 g:=radiusSagaTestDB(t)
 now:=time.Unix(100,900_000_000)
 intent:=model.RadiusRetirementIntent{IntentKey:"lease-fraction",VictimSessionKey:"fraction-victim",VictimOwnerVersion:1,VictimIP:"10.10.0.100",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"alice",State:radiusRetirementPending}
 if err:=g.Create(&intent).Error;err!=nil{t.Fatal(err)}
 claimed,ok,err:=ClaimNextRadiusRetirement(g,"worker-a","fraction-fence",now,2*time.Second)
 if err!=nil||!ok{t.Fatalf("claim=%+v ok=%v err=%v",claimed,ok,err)}
 if claimed.LeaseExpiresAt!=103{t.Fatalf("lease deadline=%d, want rounded-up 103",claimed.LeaseExpiresAt)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-b","fraction-fence-b",time.Unix(102,900_000_000),2*time.Second);err!=nil||ok{t.Fatalf("lease reclaimed early ok=%v err=%v",ok,err)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-b","fraction-fence-b",time.Unix(103,0),2*time.Second);err!=nil||!ok{t.Fatalf("lease not reclaimed at deadline ok=%v err=%v",ok,err)}

 // A sub-second backoff is rounded up because persisted deadlines have second precision.
 if err:=RetryRadiusRetirement(g,intent.Id,"worker-b","fraction-fence-b","temporary",time.Unix(103,0),time.Unix(103,100_000_000));err!=nil{t.Fatal(err)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-c","fraction-fence-c",time.Unix(103,900_000_000),2*time.Second);err!=nil||ok{t.Fatalf("retry claimed before rounded deadline ok=%v err=%v",ok,err)}
 if _,ok,err:=ClaimNextRadiusRetirement(g,"worker-c","fraction-fence-c",time.Unix(104,0),2*time.Second);err!=nil||!ok{t.Fatalf("retry not claimable at rounded deadline ok=%v err=%v",ok,err)}
}

func TestCommitRadiusAllocationRequiresExternalEffectsBeforeOwnershipSwitch(t *testing.T) {
	g := radiusSagaTestDB(t)
	now := time.Unix(1500,0)
	victim := model.NftQuotaAuthSession{SessionKey:"victim-stage",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"old",MatchIP:"10.10.0.150",State:"active"}
	if err:=g.Create(&victim).Error; err!=nil { t.Fatal(err) }
	if err:=g.Create(&model.RadiusAllocationOwner{IP:victim.MatchIP,SessionKey:victim.SessionKey,Protocol:victim.Protocol,GroupID:7,NASIdentity:victim.NASIdentity,ClientIdentity:victim.ClientIdentity,Version:2}).Error; err!=nil { t.Fatal(err) }
	in:=RadiusAllocationPrepareInput{ReservationToken:"stage-reserve",NewSessionKey:"stage-new",Protocol:"openconnect",GroupID:7,NASIdentity:"nas-a",ClientIdentity:"new",MatchIP:victim.MatchIP,PriorSessionKey:victim.SessionKey,PriorOwnerVersion:2,Now:now}
	if _,_,err:=PrepareRadiusAllocation(g,in);err!=nil { t.Fatal(err) }
	if _,err:=CommitRadiusAllocation(g,"stage-reserve",now); !errors.Is(err,ErrRadiusAllocationState) { t.Fatalf("premature commit err=%v",err) }
	var owner model.RadiusAllocationOwner
	if err:=g.Where("ip = ?",victim.MatchIP).First(&owner).Error;err!=nil { t.Fatal(err) }
	if owner.SessionKey!=victim.SessionKey || owner.Version!=2 { t.Fatalf("owner changed before effects: %+v",owner) }
	if err:=MarkRadiusAllocationStep(g,"stage-reserve","traffic_fold",now); !errors.Is(err,ErrRadiusAllocationState) { t.Fatalf("fold before termination err=%v",err) }
	if err:=MarkRadiusAllocationStep(g,"stage-reserve","kernel_rules_replace",now); !errors.Is(err,ErrRadiusAllocationState) { t.Fatalf("rules before termination/fold err=%v",err) }
	if err:=MarkRadiusAllocationStep(g,"stage-reserve","tunnel_termination",now);err!=nil { t.Fatal(err) }
	if err:=MarkRadiusAllocationStep(g,"stage-reserve","tunnel_termination",now);err!=nil { t.Fatalf("idempotent termination stage replay: %v",err) }
	if err:=MarkRadiusAllocationStep(g,"stage-reserve","traffic_fold",now);err!=nil { t.Fatal(err) }
	var stagedIntent model.RadiusRetirementIntent
	if err:=g.Where("intent_key = ?","stage-reserve-retire").First(&stagedIntent).Error;err!=nil { t.Fatal(err) }
	if stagedIntent.TunnelTerminationState!="completed" || stagedIntent.TrafficFoldState!="completed" { t.Fatalf("pre-commit effects not carried into retirement outbox: %+v",stagedIntent) }
	if err:=MarkRadiusAllocationStep(g,"stage-reserve","kernel_rules_replace",now);err!=nil { t.Fatal(err) }
	if _,err:=CommitRadiusAllocation(g,"stage-reserve",now.Add(time.Second));err!=nil { t.Fatal(err) }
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
	if err := g.Create(&intent).Error; err != nil { t.Fatal(err) }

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
	if err := g.Create(&sample).Error; err != nil { t.Fatal(err) }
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
 if err := g.Create(&intent).Error; err != nil { t.Fatal(err) }
 terminatedAt := now.Add(3*time.Second)
 if err := MarkRadiusRetirementStep(g, intent.Id, "termination-worker", "termination-claim", "tunnel_termination", terminatedAt); err != nil { t.Fatal(err) }
 var got model.RadiusRetirementIntent
 if err := g.First(&got, intent.Id).Error; err != nil { t.Fatal(err) }
 if got.TunnelTerminationState != "completed" || got.TunnelTerminatedAt != terminatedAt.Unix() {
  t.Fatalf("termination marker not persisted: state=%q at=%d want=%d", got.TunnelTerminationState, got.TunnelTerminatedAt, terminatedAt.Unix())
 }
}
