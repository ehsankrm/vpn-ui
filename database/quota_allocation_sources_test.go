package database

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func quotaAllocationSourceTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "quota-allocation-source.db")+sqliteDSNParams), &gorm.Config{})
	if err != nil { t.Fatal(err) }
	sqlDB, err := db.DB()
	if err != nil { t.Fatal(err) }
	t.Cleanup(func(){ _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.Quota{}, &model.QuotaCreditLot{}, &model.QuotaAllocation{},
		&model.QuotaAllocationSource{}, &model.QuotaLedgerEntry{}); err != nil { t.Fatal(err) }
	return db
}

func TestFundAndRefundQuotaAllocationPreservesOriginalLotSlices(t *testing.T) {
	db := quotaAllocationSourceTestDB(t)
	quota := model.Quota{OwnerUserID:7,Name:"multi-lot",State:model.QuotaStateActive}
	if err:=db.Create(&quota).Error; err!=nil { t.Fatal(err) }
	allocation := model.QuotaAllocation{QuotaID:quota.Id,AccountID:10,AssignedBytes:100,State:model.QuotaAllocationActive}
	if err:=db.Create(&allocation).Error; err!=nil { t.Fatal(err) }
	lots:=[]model.QuotaCreditLot{
		{LotKey:"lot-a",QuotaID:quota.Id,OwnerUserID:7,GrantedBytes:40,AvailableBytes:40,State:model.QuotaLotAvailable,CreatedAt:10},
		{LotKey:"lot-b",QuotaID:quota.Id,OwnerUserID:7,GrantedBytes:60,AvailableBytes:60,State:model.QuotaLotAvailable,CreatedAt:20},
	}
	for i:=range lots { if err:=db.Create(&lots[i]).Error; err!=nil { t.Fatal(err) } }
	if err:=fundQuotaAllocationSourcesTx(db,allocation.Id,quota.Id,7,100,lots,"source-create-1",100); err!=nil { t.Fatal(err) }
	var sources []model.QuotaAllocationSource
	if err:=db.Where("allocation_id = ?",allocation.Id).Order("id ASC").Find(&sources).Error; err!=nil { t.Fatal(err) }
	if len(sources)!=2 || sources[0].CreditLotID!=lots[0].Id || sources[0].AssignedBytes!=40 ||
		sources[1].CreditLotID!=lots[1].Id || sources[1].AssignedBytes!=60 {
		t.Fatalf("incorrect source slices: %+v",sources)
	}
	if err:=db.Model(&model.QuotaAllocationSource{}).Where("id = ?",sources[0].Id).Update("consumed_bytes",10).Error; err!=nil { t.Fatal(err) }
	if err:=db.Model(&model.QuotaCreditLot{}).Where("id = ?",lots[0].Id).Update("state",model.QuotaLotExhausted).Error;err!=nil { t.Fatal(err) }
	if err:=db.Model(&model.QuotaCreditLot{}).Where("id = ?",lots[0].Id).Update("consumed_bytes",10).Error; err!=nil { t.Fatal(err) }
	if err:=db.Model(&model.QuotaAllocation{}).Where("id = ?",allocation.Id).Update("consumed_bytes",10).Error;err!=nil { t.Fatal(err) }
	if err:=refundQuotaAllocationSourcesTx(db,allocation,quota,50,"reduce-1","test",200); err!=nil { t.Fatal(err) }
	if err:=db.Model(&model.QuotaAllocation{}).Where("id = ?",allocation.Id).Update("assigned_bytes",50).Error;err!=nil { t.Fatal(err) }
	var gotA,gotB model.QuotaCreditLot
	if err:=db.First(&gotA,lots[0].Id).Error; err!=nil { t.Fatal(err) }
	if err:=db.First(&gotB,lots[1].Id).Error; err!=nil { t.Fatal(err) }
	if gotA.AvailableBytes!=30 || gotB.AvailableBytes!=20 || gotA.State!=model.QuotaLotAvailable {
		t.Fatalf("refund did not return across original source lots: A=%d/%s B=%d",gotA.AvailableBytes,gotA.State,gotB.AvailableBytes)
	}
	if err:=db.First(&sources[0],sources[0].Id).Error; err!=nil { t.Fatal(err) }
	if sources[0].ConsumedBytes!=10 || sources[0].ReturnedBytes!=30 {
		t.Fatalf("source slice projection mismatch: %+v",sources[0])
	}
	if err:=db.First(&sources[1],sources[1].Id).Error;err!=nil { t.Fatal(err) }
	if sources[1].ReturnedBytes!=20 || sources[1].ConsumedBytes!=0 {
		t.Fatalf("second source slice was not partially refunded: %+v",sources[1])
	}
}

func TestLoadQuotaAllocationSourcesRejectsLegacyUnknownProvenance(t *testing.T) {
	db:=quotaAllocationSourceTestDB(t)
	if _,err:=loadQuotaAllocationSourcesTx(db,123); err==nil {
		t.Fatal("legacy allocation without source slices must not be assigned guessed provenance")
	}
}

func TestFundQuotaAllocationMergesRepeatedFundingFromSameLot(t *testing.T) {
	db:=quotaAllocationSourceTestDB(t)
	quota:=model.Quota{OwnerUserID:7,Name:"repeat",State:model.QuotaStateActive}
	if err:=db.Create(&quota).Error;err!=nil { t.Fatal(err) }
	allocation:=model.QuotaAllocation{QuotaID:quota.Id,AccountID:10,AssignedBytes:60,State:model.QuotaAllocationActive}
	if err:=db.Create(&allocation).Error;err!=nil { t.Fatal(err) }
	lot:=model.QuotaCreditLot{LotKey:"repeat-lot",QuotaID:quota.Id,OwnerUserID:7,GrantedBytes:100,AvailableBytes:100,State:model.QuotaLotAvailable}
	if err:=db.Create(&lot).Error;err!=nil { t.Fatal(err) }
	lots:=[]model.QuotaCreditLot{lot}
	if err:=fundQuotaAllocationSourcesTx(db,allocation.Id,quota.Id,7,40,lots,"source-increase-1",100);err!=nil { t.Fatal(err) }
	if err:=fundQuotaAllocationSourcesTx(db,allocation.Id,quota.Id,7,20,lots,"source-increase-2",101);err!=nil { t.Fatal(err) }
	var source model.QuotaAllocationSource
	if err:=db.Where("allocation_id = ? AND credit_lot_id = ?",allocation.Id,lot.Id).First(&source).Error;err!=nil { t.Fatal(err) }
	var got model.QuotaCreditLot
	if err:=db.First(&got,lot.Id).Error;err!=nil { t.Fatal(err) }
	if source.AssignedBytes!=60 || got.AvailableBytes!=40 {
		t.Fatalf("repeated source funding was not merged: source=%d available=%d",source.AssignedBytes,got.AvailableBytes)
	}
}

func TestRefundQuotaAllocationRejectsPartialLegacySourceCoverage(t *testing.T) {
	db:=quotaAllocationSourceTestDB(t)
	quota:=model.Quota{OwnerUserID:7,Name:"partial",State:model.QuotaStateActive}
	if err:=db.Create(&quota).Error;err!=nil { t.Fatal(err) }
	allocation:=model.QuotaAllocation{QuotaID:quota.Id,AccountID:10,AssignedBytes:100,State:model.QuotaAllocationActive}
	if err:=db.Create(&allocation).Error;err!=nil { t.Fatal(err) }
	lot:=model.QuotaCreditLot{LotKey:"partial-lot",QuotaID:quota.Id,OwnerUserID:7,AvailableBytes:0,State:model.QuotaLotAvailable}
	if err:=db.Create(&lot).Error;err!=nil { t.Fatal(err) }
	if err:=db.Create(&model.QuotaAllocationSource{AllocationID:allocation.Id,CreditLotID:lot.Id,AssignedBytes:20}).Error;err!=nil { t.Fatal(err) }
	if err:=refundQuotaAllocationSourcesTx(db,allocation,quota,20,"partial-refund","test",200);err==nil {
		t.Fatal("partial source coverage must not be treated as complete funding provenance")
	}
}

func TestQuotaMutationIdempotencyRejectsDuplicateAndConflictingPayload(t *testing.T) {
	db:=quotaAllocationSourceTestDB(t)
	entry:=model.QuotaLedgerEntry{IdempotencyKey:"client-update:op-1:42",EntryType:"client_allocate",
		MetadataJSON:`{"deltaBytes":25,"inboundId":9}`}
	if err:=db.Create(&entry).Error;err!=nil { t.Fatal(err) }
	applied,err:=quotaMutationAlreadyAppliedTx(db,entry.IdempotencyKey,entry.EntryType,entry.MetadataJSON)
	if err!=nil || !applied { t.Fatalf("exact replay should be recognized: applied=%v err=%v",applied,err) }
	if _,err:=quotaMutationAlreadyAppliedTx(db,entry.IdempotencyKey,entry.EntryType,`{"deltaBytes":50,"inboundId":9}`);err==nil {
		t.Fatal("same idempotency key with a different financial amount must be rejected")
	}
	if _,err:=quotaMutationAlreadyAppliedTx(db,"new-operation","client_allocate",`{"deltaBytes":1}`);err!=nil {
		t.Fatalf("new operation should be allowed: %v",err)
	}
}

func TestFundQuotaAllocationSkipsExpiredCreditLots(t *testing.T) {
	db:=quotaAllocationSourceTestDB(t)
	quota:=model.Quota{OwnerUserID:7,Name:"expiry",State:model.QuotaStateActive}
	if err:=db.Create(&quota).Error;err!=nil { t.Fatal(err) }
	allocation:=model.QuotaAllocation{QuotaID:quota.Id,AccountID:10,AssignedBytes:20,State:model.QuotaAllocationActive}
	if err:=db.Create(&allocation).Error;err!=nil { t.Fatal(err) }
	lot:=model.QuotaCreditLot{LotKey:"expired-lot",QuotaID:quota.Id,OwnerUserID:7,GrantedBytes:20,AvailableBytes:20,
		State:model.QuotaLotAvailable,ExpiresAt:99}
	if err:=db.Create(&lot).Error;err!=nil { t.Fatal(err) }
	lots:=[]model.QuotaCreditLot{lot}
	if err:=fundQuotaAllocationSourcesTx(db,allocation.Id,quota.Id,7,20,lots,"expired-funding",100);err==nil {
		t.Fatal("expired credit lot must never fund a new allocation")
	}
	var got model.QuotaCreditLot
	if err:=db.First(&got,lot.Id).Error;err!=nil { t.Fatal(err) }
	if got.AvailableBytes!=20 { t.Fatalf("expired lot was debited: available=%d",got.AvailableBytes) }
	var count int64
	if err:=db.Model(&model.QuotaAllocationSource{}).Where("allocation_id = ?",allocation.Id).Count(&count).Error;err!=nil { t.Fatal(err) }
	if count!=0 { t.Fatalf("expired lot created %d funding source rows",count) }
}

func TestFundQuotaAllocationSourcesIsIdempotentByOperationKey(t *testing.T) {
	db:=quotaAllocationSourceTestDB(t)
	quota:=model.Quota{OwnerUserID:7,Name:"fund-replay",State:model.QuotaStateActive}
	if err:=db.Create(&quota).Error;err!=nil { t.Fatal(err) }
	allocation:=model.QuotaAllocation{QuotaID:quota.Id,AccountID:11,AssignedBytes:100,State:model.QuotaAllocationActive}
	if err:=db.Create(&allocation).Error;err!=nil { t.Fatal(err) }
	lots:=[]model.QuotaCreditLot{
		{LotKey:"replay-a",QuotaID:quota.Id,OwnerUserID:7,GrantedBytes:40,AvailableBytes:40,State:model.QuotaLotAvailable},
		{LotKey:"replay-b",QuotaID:quota.Id,OwnerUserID:7,GrantedBytes:60,AvailableBytes:60,State:model.QuotaLotAvailable},
	}
	if err:=db.Create(&lots).Error;err!=nil { t.Fatal(err) }
	if err:=fundQuotaAllocationSourcesTx(db,allocation.Id,quota.Id,7,100,lots,"fund-replay-op",100);err!=nil { t.Fatal(err) }
	var before []model.QuotaCreditLot
	if err:=db.Where("quota_id = ?",quota.Id).Order("id ASC").Find(&before).Error;err!=nil { t.Fatal(err) }
	retryLots:=append([]model.QuotaCreditLot(nil),before...)
	if err:=fundQuotaAllocationSourcesTx(db,allocation.Id,quota.Id,7,100,retryLots,"fund-replay-op",101);err!=nil { t.Fatalf("exact replay failed: %v",err) }
	var after []model.QuotaCreditLot
	if err:=db.Where("quota_id = ?",quota.Id).Order("id ASC").Find(&after).Error;err!=nil { t.Fatal(err) }
	for i:=range before { if before[i].AvailableBytes!=after[i].AvailableBytes { t.Fatalf("replay changed lot %d available: %d -> %d",before[i].Id,before[i].AvailableBytes,after[i].AvailableBytes) } }
	var sources []model.QuotaAllocationSource
	if err:=db.Where("allocation_id = ?",allocation.Id).Find(&sources).Error;err!=nil { t.Fatal(err) }
	var assigned int64
	for _,source:=range sources { assigned+=source.AssignedBytes }
	if assigned!=100 { t.Fatalf("replay duplicated source funding: assigned=%d",assigned) }
	if err:=fundQuotaAllocationSourcesTx(db,allocation.Id,quota.Id,7,90,retryLots,"fund-replay-op",102);err==nil {
		t.Fatal("same operation key with a different funding amount must fail")
	}
}
