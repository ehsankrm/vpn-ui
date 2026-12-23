package database

import (
    "testing"

    "github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestSameAccountAndGroupAllocationsRemainIsolatedAcrossQuotas(t *testing.T) {
    db := quotaAllocationSourceTestDB(t)
    const ownerID = int64(7)
    const accountID = int64(42)
    const groupID = int64(9)

    quotas := []model.Quota{
        {OwnerUserID: ownerID, Name: "silver-overlap", GroupID: groupID, State: model.QuotaStateActive},
        {OwnerUserID: ownerID, Name: "bronze-overlap", GroupID: groupID, State: model.QuotaStateActive},
    }
    if err := db.Create(&quotas).Error; err != nil { t.Fatal(err) }

    allocations := []model.QuotaAllocation{
        {QuotaID: quotas[0].Id, AccountID: accountID, GroupID: groupID, AssignedBytes: 100, State: model.QuotaAllocationActive},
        {QuotaID: quotas[1].Id, AccountID: accountID, GroupID: groupID, AssignedBytes: 100, State: model.QuotaAllocationActive},
    }
    if err := db.Create(&allocations).Error; err != nil { t.Fatal(err) }

    lots := []model.QuotaCreditLot{
        {LotKey: "silver-overlap-lot", QuotaID: quotas[0].Id, OwnerUserID: ownerID, GrantedBytes: 100, AvailableBytes: 100, State: model.QuotaLotAvailable},
        {LotKey: "bronze-overlap-lot", QuotaID: quotas[1].Id, OwnerUserID: ownerID, GrantedBytes: 100, AvailableBytes: 100, State: model.QuotaLotAvailable},
    }
    if err := db.Create(&lots).Error; err != nil { t.Fatal(err) }

    for i := range quotas {
        if err := fundQuotaAllocationSourcesTx(db, allocations[i].Id, quotas[i].Id, ownerID, 100,
            []model.QuotaCreditLot{lots[i]}, "overlap-fund-"+quotas[i].Name, 100); err != nil {
            t.Fatalf("fund quota %s: %v", quotas[i].Name, err)
        }
    }

    // Return 40 bytes from only the silver allocation. The same account and
    // group in bronze must not cause cross-quota credit movement.
    if err := refundQuotaAllocationSourcesTx(db, allocations[0], quotas[0], 40, "silver-only-refund", "test", 200); err != nil {
        t.Fatal(err)
    }
    if err := db.Model(&model.QuotaAllocation{}).Where("id = ?", allocations[0].Id).Update("assigned_bytes", 60).Error; err != nil {
        t.Fatal(err)
    }

    var silver, bronze model.QuotaCreditLot
    if err := db.First(&silver, lots[0].Id).Error; err != nil { t.Fatal(err) }
    if err := db.First(&bronze, lots[1].Id).Error; err != nil { t.Fatal(err) }
    if silver.AvailableBytes != 40 {
        t.Fatalf("silver refund should return 40 bytes to its own lot, got %d", silver.AvailableBytes)
    }
    if bronze.AvailableBytes != 0 {
        t.Fatalf("silver refund must not alter bronze lot, available=%d", bronze.AvailableBytes)
    }

    var silverSource, bronzeSource model.QuotaAllocationSource
    if err := db.Where("allocation_id = ? AND credit_lot_id = ?", allocations[0].Id, lots[0].Id).First(&silverSource).Error; err != nil { t.Fatal(err) }
    if err := db.Where("allocation_id = ? AND credit_lot_id = ?", allocations[1].Id, lots[1].Id).First(&bronzeSource).Error; err != nil { t.Fatal(err) }
    if silverSource.ReturnedBytes != 40 || bronzeSource.ReturnedBytes != 0 {
        t.Fatalf("source isolation broken: silver returned=%d bronze returned=%d", silverSource.ReturnedBytes, bronzeSource.ReturnedBytes)
    }
}
