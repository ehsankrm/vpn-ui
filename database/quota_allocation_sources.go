package database

import (
	"errors"
	"fmt"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrQuotaAllocationSource = errors.New("quota allocation source provenance unavailable")

// fundQuotaAllocationSourcesTx moves bytes from lots into an allocation and persists
// the exact source slices in the same transaction. The caller must pass lots ordered
// by the policy's deterministic grant order.
func fundQuotaAllocationSourcesTx(tx *gorm.DB, allocationID, quotaID, ownerID int, amount int64, lots []model.QuotaCreditLot, now int64) error {
	if tx == nil || allocationID <= 0 || quotaID <= 0 || ownerID <= 0 || amount < 0 {
		return ErrQuotaAllocationSource
	}
	if amount == 0 { return nil }
	if now <= 0 { now = time.Now().Unix() }
	remaining := amount
	for i := range lots {
		lot := lots[i]
		if remaining == 0 { break }
		if lot.Id <= 0 || lot.QuotaID != quotaID || lot.OwnerUserID != ownerID || lot.AvailableBytes <= 0 ||
			(lot.State != model.QuotaLotAvailable && lot.State != "active") {
			continue
		}
		take := remaining
		if take > lot.AvailableBytes { take = lot.AvailableBytes }
		res := tx.Model(&model.QuotaCreditLot{}).
			Where("id = ? AND quota_id = ? AND owner_user_id = ? AND available_bytes >= ?", lot.Id, quotaID, ownerID, take).
			Update("available_bytes", gorm.Expr("available_bytes - ?", take))
		if res.Error != nil { return res.Error }
		if res.RowsAffected != 1 { return fmt.Errorf("%w: credit lot %d changed during allocation", ErrQuotaAllocationSource, lot.Id) }
		source := model.QuotaAllocationSource{AllocationID: allocationID, CreditLotID: lot.Id,
			AssignedBytes: take, CreatedAt: now, UpdatedAt: now}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name:"allocation_id"},{Name:"credit_lot_id"}}, DoNothing:true}).Create(&source).Error; err != nil {
			return err
		}
		lots[i].AvailableBytes -= take
		remaining -= take
	}
	if remaining != 0 { return fmt.Errorf("%w: allocation %d is short by %d bytes", ErrQuotaAllocationSource, allocationID, remaining) }
	return nil
}

// loadQuotaAllocationSourcesTx rejects legacy allocations whose original funding
// lots cannot be proven. It never substitutes an arbitrary currently-active lot.
func loadQuotaAllocationSourcesTx(tx *gorm.DB, allocationID int) ([]model.QuotaAllocationSource, error) {
	if tx == nil || allocationID <= 0 { return nil, ErrQuotaAllocationSource }
	var sources []model.QuotaAllocationSource
	if err := tx.Clauses(clause.Locking{Strength:"UPDATE"}).Where("allocation_id = ?", allocationID).Order("id ASC").Find(&sources).Error; err != nil { return nil, err }
	if len(sources) == 0 { return nil, fmt.Errorf("%w: allocation %d has no persisted source slices (legacy provenance is unknown)", ErrQuotaAllocationSource, allocationID) }
	var total int64
	for _, s := range sources {
		if s.AssignedBytes < 0 || s.ConsumedBytes < 0 || s.ReturnedBytes < 0 ||
			s.ConsumedBytes > s.AssignedBytes || s.ReturnedBytes > s.AssignedBytes-s.ConsumedBytes {
			return nil, fmt.Errorf("%w: allocation %d has inconsistent source slice %d", ErrQuotaAllocationSource, allocationID, s.Id)
		}
		total += s.AssignedBytes
	}
	return sources, nil
}
