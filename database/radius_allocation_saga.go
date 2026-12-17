package database

import (
 "errors"
 "fmt"
 "strings"
 "sync"
 "time"

 "github.com/mhsanaei/3x-ui/v2/database/model"
 "gorm.io/gorm"
)

// SQLite transactions start deferred. Concurrent RADIUS allocations can all read
// the same snapshot and then fail while upgrading to writers (SQLITE_BUSY), even
// with busy_timeout configured. Serialize saga state transitions in this process;
// the database unique indexes and compare-and-swap checks remain the cross-process
// correctness boundary.
var radiusAllocationTransitionMu sync.Mutex

var (
 ErrRadiusAllocationInput = errors.New("radius allocation: invalid input")
 ErrRadiusAllocationConflict = errors.New("radius allocation: owner or reservation conflict")
 ErrRadiusAllocationState = errors.New("radius allocation: invalid state transition")
)
const (
 radiusAllocationPrepared = "prepared"
 radiusAllocationCommitted = "committed"
 radiusAllocationAborted = "aborted"
 radiusRetirementPending = "pending"
 radiusRetirementPrepared = "prepared"
)

type RadiusAllocationPrepareInput struct {
 ReservationToken string
 NewSessionKey string
 Protocol string
 GroupID int
 NASIdentity string
 ClientIdentity string
 MatchIP string
 PriorSessionKey string
 PriorOwnerVersion uint64
 Now time.Time
}
func normalizeRadiusAllocationPrepare(in RadiusAllocationPrepareInput) (RadiusAllocationPrepareInput,error) {
 in.ReservationToken=strings.TrimSpace(in.ReservationToken); in.NewSessionKey=strings.TrimSpace(in.NewSessionKey)
 in.Protocol=strings.ToLower(strings.TrimSpace(in.Protocol)); in.NASIdentity=strings.TrimSpace(in.NASIdentity)
 in.ClientIdentity=strings.TrimSpace(in.ClientIdentity); in.PriorSessionKey=strings.TrimSpace(in.PriorSessionKey)
 ip,err:=canonicalNftQuotaIPv4(in.MatchIP); if err!=nil{return in,err}; in.MatchIP=ip
 if !safeNftQuotaToken(in.ReservationToken)||in.NewSessionKey==""||!safeNftQuotaToken(in.Protocol)||in.GroupID<=0||
 in.NASIdentity==""||in.ClientIdentity==""||((in.PriorSessionKey=="")!=(in.PriorOwnerVersion==0))||in.PriorSessionKey==in.NewSessionKey{return in,ErrRadiusAllocationInput}
 if in.Now.IsZero(){in.Now=time.Now()}; return in,nil
}
func radiusAllocationInputMatches(row model.RadiusAllocationTransaction,in RadiusAllocationPrepareInput)bool{
 return row.ReservationToken==in.ReservationToken&&row.NewSessionKey==in.NewSessionKey&&row.IP==in.MatchIP&&row.Protocol==in.Protocol&&row.GroupID==in.GroupID&&row.NASIdentity==in.NASIdentity&&row.ClientIdentity==in.ClientIdentity&&row.PriorSessionKey==in.PriorSessionKey&&row.PriorOwnerVersion==in.PriorOwnerVersion
}

// PrepareRadiusAllocation atomically persists the new authenticated lifetime,
// transaction and dormant retirement intent. It performs no external side effects.
func PrepareRadiusAllocation(gdb *gorm.DB,input RadiusAllocationPrepareInput)(model.RadiusAllocationTransaction,bool,error){
 var result model.RadiusAllocationTransaction
 if gdb==nil{return result,false,ErrRadiusAllocationInput}
 in,err:=normalizeRadiusAllocationPrepare(input);if err!=nil{return result,false,err}
 radiusAllocationTransitionMu.Lock()
 defer radiusAllocationTransitionMu.Unlock()
 created:=false
 err=gdb.Transaction(func(tx *gorm.DB)error{
  lookup:=tx.Where("reservation_token = ?",in.ReservationToken).First(&result).Error
  if lookup==nil{if !radiusAllocationInputMatches(result,in){return ErrRadiusAllocationConflict};return nil}
  if !errors.Is(lookup,gorm.ErrRecordNotFound){return lookup}
  var owner model.RadiusAllocationOwner
  ownerErr:=tx.Where("ip = ?",in.MatchIP).First(&owner).Error
  if ownerErr!=nil&&!errors.Is(ownerErr,gorm.ErrRecordNotFound){return ownerErr}
  if errors.Is(ownerErr,gorm.ErrRecordNotFound){if in.PriorSessionKey!=""{return ErrRadiusAllocationConflict}} else if owner.SessionKey!=in.PriorSessionKey||owner.Version!=in.PriorOwnerVersion{return ErrRadiusAllocationConflict}
  if in.PriorSessionKey!="" {
   var victim model.NftQuotaAuthSession
   if err:=tx.Where("session_key = ? AND state = ?",in.PriorSessionKey,"active").First(&victim).Error;err!=nil{return ErrRadiusAllocationConflict}
   if victim.Protocol!=owner.Protocol||victim.GroupID!=owner.GroupID||victim.NASIdentity!=owner.NASIdentity||
      victim.ClientIdentity!=owner.ClientIdentity||victim.MatchIP!=owner.IP{return ErrRadiusAllocationConflict}
  }
  var pending int64
  if err:=tx.Model(&model.RadiusAllocationTransaction{}).Where("ip = ? AND state = ?",in.MatchIP,radiusAllocationPrepared).Count(&pending).Error;err!=nil{return err}
  if pending!=0{return ErrRadiusAllocationConflict}
  var old model.NftQuotaAuthSession
  e:=tx.Where("session_key = ?",in.NewSessionKey).First(&old).Error
  if e==nil{return ErrRadiusAllocationConflict};if !errors.Is(e,gorm.ErrRecordNotFound){return e}
  auth:=model.NftQuotaAuthSession{SessionKey:in.NewSessionKey,Protocol:in.Protocol,GroupID:in.GroupID,NASIdentity:in.NASIdentity,ClientIdentity:in.ClientIdentity,MatchIP:in.MatchIP,State:"prepared",CreatedAt:in.Now.Unix(),UpdatedAt:in.Now.Unix()}
  if err:=tx.Create(&auth).Error;err!=nil{return err}
  result=model.RadiusAllocationTransaction{ReservationToken:in.ReservationToken,NewSessionKey:in.NewSessionKey,IP:in.MatchIP,Protocol:in.Protocol,GroupID:in.GroupID,NASIdentity:in.NASIdentity,ClientIdentity:in.ClientIdentity,PriorSessionKey:in.PriorSessionKey,PriorOwnerVersion:in.PriorOwnerVersion,State:radiusAllocationPrepared,CreatedAt:in.Now.Unix(),UpdatedAt:in.Now.Unix()}
  if err:=tx.Create(&result).Error;err!=nil{return err}
  if in.PriorSessionKey!=""{
   intent:=model.RadiusRetirementIntent{IntentKey:in.ReservationToken+"-retire",VictimSessionKey:in.PriorSessionKey,VictimOwnerVersion:in.PriorOwnerVersion,VictimIP:in.MatchIP,Protocol:owner.Protocol,GroupID:owner.GroupID,NASIdentity:owner.NASIdentity,ClientIdentity:owner.ClientIdentity,TrafficFoldState:"pending",AccountingDetachState:"pending",TunnelTerminationState:"pending",State:radiusRetirementPrepared,CreatedAt:in.Now.Unix(),UpdatedAt:in.Now.Unix()}
   if err:=tx.Create(&intent).Error;err!=nil{return err}
  }
  created=true;return nil
 })
 if err!=nil{return model.RadiusAllocationTransaction{},false,err};return result,created,nil
}

// CommitRadiusAllocation compare-and-swaps the durable IP owner and activates the
// retirement intent in one SQLite transaction. Repeated commits are idempotent.
func CommitRadiusAllocation(gdb *gorm.DB,token string,now time.Time)(model.RadiusAllocationTransaction,error){
 var result model.RadiusAllocationTransaction
 token=strings.TrimSpace(token);if gdb==nil||!safeNftQuotaToken(token){return result,ErrRadiusAllocationInput};if now.IsZero(){now=time.Now()}
 radiusAllocationTransitionMu.Lock()
 defer radiusAllocationTransitionMu.Unlock()
 err:=gdb.Transaction(func(tx *gorm.DB)error{
  if err:=tx.Where("reservation_token = ?",token).First(&result).Error;err!=nil{return err}
  if result.State==radiusAllocationCommitted{return nil};if result.State!=radiusAllocationPrepared{return ErrRadiusAllocationState}
  var owner model.RadiusAllocationOwner
  ownerErr:=tx.Where("ip = ?",result.IP).First(&owner).Error
  if ownerErr!=nil&&!errors.Is(ownerErr,gorm.ErrRecordNotFound){return ownerErr}
  if result.PriorSessionKey==""{
   if ownerErr==nil{return ErrRadiusAllocationConflict}
   owner=model.RadiusAllocationOwner{IP:result.IP,SessionKey:result.NewSessionKey,Protocol:result.Protocol,GroupID:result.GroupID,NASIdentity:result.NASIdentity,ClientIdentity:result.ClientIdentity,Version:1,UpdatedAt:now.Unix()}
   if err:=tx.Create(&owner).Error;err!=nil{return err};result.NewOwnerVersion=1
  }else{
   if ownerErr!=nil||owner.SessionKey!=result.PriorSessionKey||owner.Version!=result.PriorOwnerVersion{return ErrRadiusAllocationConflict}
   result.NewOwnerVersion=owner.Version+1
   updates:=map[string]any{"session_key":result.NewSessionKey,"protocol":result.Protocol,"group_id":result.GroupID,"nas_identity":result.NASIdentity,"client_identity":result.ClientIdentity,"version":result.NewOwnerVersion,"updated_at":now.Unix()}
   updated:=tx.Model(&model.RadiusAllocationOwner{}).Where("id = ? AND session_key = ? AND version = ?",owner.Id,result.PriorSessionKey,result.PriorOwnerVersion).Updates(updates)
   if updated.Error!=nil{return updated.Error};if updated.RowsAffected!=1{return ErrRadiusAllocationConflict}
  }
  if result.PriorSessionKey!=""{
   retired:=tx.Model(&model.NftQuotaAuthSession{}).Where("session_key = ? AND state = ?",""+result.PriorSessionKey,"active").Update("state","retiring")
   if retired.Error!=nil{return retired.Error};if retired.RowsAffected!=1{return ErrRadiusAllocationConflict}
   intent:=tx.Model(&model.RadiusRetirementIntent{}).Where("intent_key = ? AND victim_session_key = ? AND victim_owner_version = ? AND state = ?",token+"-retire",result.PriorSessionKey,result.PriorOwnerVersion,radiusRetirementPrepared).Updates(map[string]any{"state":radiusRetirementPending,"updated_at":now.Unix()})
   if intent.Error!=nil{return intent.Error};if intent.RowsAffected!=1{return ErrRadiusAllocationConflict}
  }
  activated:=tx.Model(&model.NftQuotaAuthSession{}).Where("session_key = ? AND state = ?",result.NewSessionKey,"prepared").Updates(map[string]any{"state":"active","updated_at":now.Unix()})
  if activated.Error!=nil{return activated.Error};if activated.RowsAffected!=1{return ErrRadiusAllocationConflict}
  result.State=radiusAllocationCommitted;result.UpdatedAt=now.Unix();return tx.Save(&result).Error
 })
 if err!=nil{return model.RadiusAllocationTransaction{},err};return result,nil
}

func AbortRadiusAllocation(gdb *gorm.DB,token string,now time.Time)error{
 token=strings.TrimSpace(token);if gdb==nil||!safeNftQuotaToken(token){return ErrRadiusAllocationInput};if now.IsZero(){now=time.Now()}
 radiusAllocationTransitionMu.Lock()
 defer radiusAllocationTransitionMu.Unlock()
 return gdb.Transaction(func(tx *gorm.DB)error{
  var row model.RadiusAllocationTransaction;if err:=tx.Where("reservation_token = ?",token).First(&row).Error;err!=nil{return err}
  if row.State==radiusAllocationAborted{return nil};if row.State!=radiusAllocationPrepared{return ErrRadiusAllocationState}
  if err:=tx.Model(&model.NftQuotaAuthSession{}).Where("session_key = ? AND state = ?",row.NewSessionKey,"prepared").Updates(map[string]any{"state":"aborted","ended_at":now.Unix(),"updated_at":now.Unix()}).Error;err!=nil{return err}
  if err:=tx.Model(&model.RadiusRetirementIntent{}).Where("intent_key = ? AND state = ?",token+"-retire",radiusRetirementPrepared).Update("state","cancelled").Error;err!=nil{return err}
  row.State=radiusAllocationAborted;row.UpdatedAt=now.Unix();return tx.Save(&row).Error
 })
}

// ListPreparedRadiusAllocations exposes durable pre-commit reservations after a
// process restart. Recovery code must inspect these rows and explicitly commit or
// abort them; this read-only function performs no external side effects.
func ListPreparedRadiusAllocations(gdb *gorm.DB,limit int)([]model.RadiusAllocationTransaction,error){
 if gdb==nil{return nil,ErrRadiusAllocationInput};if limit<=0{limit=100}
 var rows []model.RadiusAllocationTransaction
 err:=gdb.Where("state = ?",radiusAllocationPrepared).Order("id ASC").Limit(limit).Find(&rows).Error
 return rows,err
}

func ListPendingRadiusRetirements(gdb *gorm.DB,limit int)([]model.RadiusRetirementIntent,error){
 if gdb==nil{return nil,ErrRadiusAllocationInput};if limit<=0{limit=100}
 var rows []model.RadiusRetirementIntent
 err:=gdb.Where("state = ?",radiusRetirementPending).Order("id ASC").Limit(limit).Find(&rows).Error
 return rows,err
}

func migrateRadiusAllocationIndexes(gdb *gorm.DB)error{
 for _,sql:=range []string{
  "CREATE UNIQUE INDEX IF NOT EXISTS ux_radius_allocation_prepared_ip ON radius_allocation_transactions(ip) WHERE state = 'prepared'",
  "CREATE INDEX IF NOT EXISTS idx_radius_retirement_pending ON radius_retirement_intents(state, id)",
 }{if err:=gdb.Exec(sql).Error;err!=nil{return fmt.Errorf("migrate radius allocation indexes: %w",err)}}
 return nil
}
