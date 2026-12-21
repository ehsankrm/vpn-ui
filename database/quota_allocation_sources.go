package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrQuotaAllocationSource = errors.New("quota allocation source provenance unavailable")

// fundQuotaAllocationSourcesTx moves bytes from lots into an allocation and persists
// the exact source slices in the same transaction. The caller must pass lots ordered
// by the policy's deterministic grant order.
func fundQuotaAllocationSourcesTx(tx *gorm.DB, allocationID, quotaID, ownerID int, amount int64, lots []model.QuotaCreditLot, operationKey string, now int64) error {
	if tx == nil || allocationID <= 0 || quotaID <= 0 || ownerID <= 0 || amount < 0 {
		return ErrQuotaAllocationSource
	}
	if amount == 0 { return nil }
	if now <= 0 { now = time.Now().Unix() }
	// Detect a durable replay before changing any lot or source balance.
	if operationKey = strings.TrimSpace(operationKey); operationKey != "" && tx.Migrator().HasTable(&model.QuotaLedgerEntry{}) {
		var prior []model.QuotaLedgerEntry
		if err := tx.Where("allocation_id = ? AND entry_type = ?", allocationID, "client_allocate_source").Find(&prior).Error; err != nil { return err }
		var replayed int64
		for _, entry := range prior {
			prefix := fmt.Sprintf("allocation-source-fund:%s:%d:", operationKey, allocationID)
			if !strings.HasPrefix(entry.IdempotencyKey, prefix) { continue }
			var meta map[string]int64
			if err := json.Unmarshal([]byte(entry.MetadataJSON), &meta); err != nil || meta["assignedSliceBytes"] <= 0 || meta["cumulativeSourceBytes"] < meta["assignedSliceBytes"] {
				return fmt.Errorf("%w: malformed funding replay ledger for allocation %d", ErrQuotaAllocationSource, allocationID)
			}
			var source model.QuotaAllocationSource
			if err := tx.Where("allocation_id = ? AND credit_lot_id = ?", allocationID, entry.CreditLotID).First(&source).Error; err != nil {
				return fmt.Errorf("%w: funding replay source lot %d is missing", ErrQuotaAllocationSource, entry.CreditLotID)
			}
			if source.AssignedBytes < meta["cumulativeSourceBytes"] { return fmt.Errorf("%w: funding replay source lot %d is inconsistent", ErrQuotaAllocationSource, entry.CreditLotID) }
			if meta["assignedSliceBytes"] > int64(^uint64(0)>>1)-replayed { return ErrQuotaAllocationSource }
			replayed += meta["assignedSliceBytes"]
		}
		if replayed > 0 {
			if replayed != amount { return fmt.Errorf("%w: funding operation %q replay amount %d differs from original %d", ErrQuotaAllocationSource, operationKey, amount, replayed) }
			return nil
		}
	}
	var allocation model.QuotaAllocation
	if err := tx.First(&allocation, allocationID).Error; err != nil { return err }
	if allocation.QuotaID != quotaID { return ErrQuotaAllocationSource }
	remaining := amount
	for i := range lots {
		lot := lots[i]
		if remaining == 0 { break }
		if lot.Id <= 0 || lot.QuotaID != quotaID || lot.OwnerUserID != ownerID || lot.AvailableBytes <= 0 ||
			(lot.State != model.QuotaLotAvailable && lot.State != "active") ||
			(lot.ExpiresAt != 0 && lot.ExpiresAt <= now) {
			continue
		}
		take := remaining
		if take > lot.AvailableBytes { take = lot.AvailableBytes }
		res := tx.Model(&model.QuotaCreditLot{}).
			Where("id = ? AND quota_id = ? AND owner_user_id = ? AND available_bytes >= ? AND state IN ? AND (expires_at = 0 OR expires_at > ?)",
				lot.Id, quotaID, ownerID, take, []string{model.QuotaLotAvailable, "active"}, now).
			Update("available_bytes", gorm.Expr("available_bytes - ?", take))
		if res.Error != nil { return res.Error }
		if res.RowsAffected != 1 { return fmt.Errorf("%w: credit lot %d changed during allocation", ErrQuotaAllocationSource, lot.Id) }
		source := model.QuotaAllocationSource{AllocationID: allocationID, CreditLotID: lot.Id,
			AssignedBytes: take, CreatedAt: now, UpdatedAt: now}
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name:"allocation_id"},{Name:"credit_lot_id"}},
			DoUpdates: clause.Assignments(map[string]any{
				"assigned_bytes": gorm.Expr("assigned_bytes + ?", take),
				"updated_at": now,
			}),
		}).Create(&source).Error; err != nil {
			return err
		}
		var persisted model.QuotaAllocationSource
		if err := tx.Where("allocation_id = ? AND credit_lot_id = ?",allocationID,lot.Id).First(&persisted).Error; err != nil { return err }
		if tx.Migrator().HasTable(&model.QuotaLedgerEntry{}) {
			fundingKey := strings.TrimSpace(operationKey)
			if fundingKey == "" {
				fundingKey = fmt.Sprintf("allocation-%d-total-%d", allocationID, persisted.AssignedBytes)
			}
			entry := model.QuotaLedgerEntry{
				IdempotencyKey: fmt.Sprintf("allocation-source-fund:%s:%d:%d",fundingKey,allocationID,lot.Id),
				OwnerUserID:ownerID,QuotaID:quotaID,CreditLotID:lot.Id,AllocationID:allocationID,AccountID:allocation.AccountID,
				EntryType:"client_allocate_source",DeltaBytes:0,
				MetadataJSON:fmt.Sprintf(`{"assignedSliceBytes":%d,"cumulativeSourceBytes":%d}`,take,persisted.AssignedBytes),CreatedAt:now,
			}
			if err := tx.Clauses(clause.OnConflict{Columns:[]clause.Column{{Name:"idempotency_key"}},DoNothing:true}).Create(&entry).Error; err != nil { return err }
		}
		lots[i].AvailableBytes -= take
		remaining -= take
	}
	if remaining != 0 { return fmt.Errorf("%w: allocation %d is short by %d bytes", ErrQuotaAllocationSource, allocationID, remaining) }
	return nil
}


func quotaMutationAlreadyAppliedTx(tx *gorm.DB, key, entryType, metadata string) (bool, error) {
	if tx == nil || strings.TrimSpace(key) == "" || !tx.Migrator().HasTable(&model.QuotaLedgerEntry{}) {
		return false, nil
	}
	var existing model.QuotaLedgerEntry
	err := tx.Where("idempotency_key = ?", key).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) { return false, nil }
	if err != nil { return false, err }
	if existing.EntryType != entryType || existing.MetadataJSON != metadata {
		return false, fmt.Errorf("quota idempotency key %q was reused with a different mutation payload", key)
	}
	return true, nil
}

// loadQuotaAllocationSourcesTx rejects legacy allocations whose original funding
// lots cannot be proven. It never substitutes an arbitrary currently-active lot.
func loadQuotaAllocationSourcesTx(tx *gorm.DB, allocationID int) ([]model.QuotaAllocationSource, error) {
	if tx == nil || allocationID <= 0 { return nil, ErrQuotaAllocationSource }
	var sources []model.QuotaAllocationSource
	if err := tx.Clauses(clause.Locking{Strength:"UPDATE"}).Where("allocation_id = ?", allocationID).Order("id ASC").Find(&sources).Error; err != nil { return nil, err }
	if len(sources) == 0 { return nil, fmt.Errorf("%w: allocation %d has no persisted source slices (legacy provenance is unknown)", ErrQuotaAllocationSource, allocationID) }
	var allocation model.QuotaAllocation
	if err := tx.First(&allocation, allocationID).Error; err != nil { return nil, err }
	var netAssigned, sourceConsumed int64
	for _, source := range sources {
		if source.AssignedBytes < 0 || source.ConsumedBytes < 0 || source.ReturnedBytes < 0 ||
			source.ConsumedBytes > source.AssignedBytes || source.ReturnedBytes > source.AssignedBytes-source.ConsumedBytes {
			return nil, fmt.Errorf("%w: allocation %d has inconsistent source slice %d", ErrQuotaAllocationSource, allocationID, source.Id)
		}
		if source.AssignedBytes-source.ReturnedBytes > int64(^uint64(0)>>1)-netAssigned ||
			source.ConsumedBytes > int64(^uint64(0)>>1)-sourceConsumed {
			return nil, fmt.Errorf("%w: allocation %d source totals overflow", ErrQuotaAllocationSource, allocationID)
		}
		netAssigned += source.AssignedBytes-source.ReturnedBytes
		sourceConsumed += source.ConsumedBytes
	}
	if allocation.AssignedBytes < 0 || allocation.ConsumedBytes < 0 ||
		netAssigned != allocation.AssignedBytes || sourceConsumed != allocation.ConsumedBytes {
		return nil, fmt.Errorf("%w: allocation %d source projection assigned=%d/%d consumed=%d/%d",
			ErrQuotaAllocationSource, allocationID, netAssigned, allocation.AssignedBytes, sourceConsumed, allocation.ConsumedBytes)
	}
	return sources, nil
}

func refundQuotaAllocationSourcesTx(tx *gorm.DB, allocation model.QuotaAllocation, quota model.Quota, amount int64, operationKey, reason string, now int64) error {
	if amount < 0 || allocation.Id <= 0 || quota.Id <= 0 { return ErrQuotaAllocationSource }
	if amount == 0 { return nil }
	sources, err := loadQuotaAllocationSourcesTx(tx, allocation.Id)
	if err != nil { return err }
	remaining := amount
	for _, source := range sources {
		if remaining <= 0 { break }
		available := source.AssignedBytes-source.ConsumedBytes-source.ReturnedBytes
		if available <= 0 { continue }
		take := remaining
		if take > available { take = available }
		var lot model.QuotaCreditLot
		if err := tx.Clauses(clause.Locking{Strength:"UPDATE"}).
			Where("id = ? AND quota_id = ? AND owner_user_id = ?",source.CreditLotID,quota.Id,quota.OwnerUserID).
			First(&lot).Error; err != nil { return fmt.Errorf("%w: source lot %d: %v",ErrQuotaAllocationSource,source.CreditLotID,err) }
			if lot.AvailableBytes > int64(^uint64(0)>>1)-take { return ErrQuotaAllocationSource }
			key := fmt.Sprintf("allocation-source-refund:%s:%d:%d",operationKey,allocation.Id,source.Id)
			entry := model.QuotaLedgerEntry{IdempotencyKey:key,OwnerUserID:quota.OwnerUserID,QuotaID:quota.Id,
				CreditLotID:lot.Id,AllocationID:allocation.Id,AccountID:allocation.AccountID,
				EntryType:"allocation_source_refund",DeltaBytes:0,
				MetadataJSON:fmt.Sprintf(`{"returnedBytes":%d,"reason":%q,"sourceSliceId":%d}`,take,reason,source.Id),CreatedAt:now}
			res := tx.Clauses(clause.OnConflict{Columns:[]clause.Column{{Name:"idempotency_key"}},DoNothing:true}).Create(&entry)
			if res.Error != nil { return res.Error }
			if res.RowsAffected == 0 { remaining -= take; continue }
			sr := tx.Model(&model.QuotaAllocationSource{}).
				Where("id = ? AND assigned_bytes - consumed_bytes - returned_bytes >= ?",source.Id,take).
				Update("returned_bytes",gorm.Expr("returned_bytes + ?",take))
			if sr.Error != nil { return sr.Error }
			if sr.RowsAffected != 1 { return fmt.Errorf("%w: source slice %d changed during refund",ErrQuotaAllocationSource,source.Id) }
			lr := tx.Model(&model.QuotaCreditLot{}).Where("id = ?",lot.Id).
				Updates(map[string]any{
					"available_bytes": gorm.Expr("available_bytes + ?",take),
					"state": gorm.Expr("CASE WHEN state = ? AND (expires_at = 0 OR expires_at > ?) THEN ? ELSE state END",
						model.QuotaLotExhausted,now,model.QuotaLotAvailable),
				})
			if lr.Error != nil { return lr.Error }
			if lr.RowsAffected != 1 { return fmt.Errorf("%w: credit lot %d changed during refund",ErrQuotaAllocationSource,lot.Id) }
			remaining -= take
	}
	if remaining != 0 { return fmt.Errorf("%w: allocation %d source slices cannot refund %d bytes",ErrQuotaAllocationSource,allocation.Id,remaining) }
	return nil
}
