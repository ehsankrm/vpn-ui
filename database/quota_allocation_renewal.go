package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrQuotaAllocationAutoRenew = errors.New("quota allocation automatic renewal unavailable")

const maxQuotaAllocationRenewalBytes int64 = 1<<53 - 1

// RenewDueQuotaAllocations renews only allocations whose own volume or expiry
// has reached its limit. Each allocation is an independent package, even when
// the same account belongs to several quotas.
func RenewDueQuotaAllocations(db *gorm.DB, now int64) ([]int, error) {
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	nowSeconds := now / 1000
	var ids []int
	if err := db.Model(&model.QuotaAllocation{}).
		Where("auto_renew_enabled = ? AND state IN ?", true, []string{model.QuotaAllocationActive, model.QuotaAllocationExhausted}).
		Where("(auto_renew_limit = 0 OR auto_renew_count < auto_renew_limit)").
		Where("(expires_at > 0 AND expires_at <= ?) OR (COALESCE(auto_renew_quota_bytes, package_quota_bytes) > 0 AND assigned_bytes > 0 AND assigned_bytes - consumed_bytes - reserved_bytes <= 0)", nowSeconds).
		Order("id ASC").Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	renewed := make([]int, 0, len(ids))
	var firstErr error
	for _, id := range ids {
		didRenew := false
		err := SnapshotTransaction(db, func(tx *gorm.DB) error {
			var allocation model.QuotaAllocation
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&allocation, id).Error; err != nil {
				return err
			}
			if !allocation.AutoRenewEnabled ||
				(allocation.State != model.QuotaAllocationActive && allocation.State != model.QuotaAllocationExhausted) ||
				(allocation.AutoRenewLimit > 0 && allocation.AutoRenewCount >= allocation.AutoRenewLimit) {
				return nil
			}
			packageBytes := allocation.PackageQuotaBytes
			if allocation.AutoRenewQuotaBytes != nil {
				packageBytes = *allocation.AutoRenewQuotaBytes
			}
			volumeDue := packageBytes > 0 && allocation.AssignedBytes > 0 &&
				allocation.AssignedBytes-allocation.ConsumedBytes-allocation.ReservedBytes <= 0
			timeDue := allocation.ExpiresAt > 0 && allocation.ExpiresAt <= nowSeconds
			if !volumeDue && !timeDue {
				return nil
			}
			// Collector exhaustion is a terminal allocation state until a funded
			// renewal succeeds. Do not renew an exhausted row merely because a stale
			// expiry timestamp happens to be due; it must still be volume-due.
			if allocation.State == model.QuotaAllocationExhausted && !volumeDue {
				return nil
			}
			// A live reservation has an unresolved consumer. Never refund or renew
			// around it; doing so could mint capacity or detach a pending debit.
			if allocation.ReservedBytes != 0 {
				return nil
			}
			var account model.Account
			if err := tx.First(&account, allocation.AccountID).Error; err != nil {
				return err
			}
			if !account.Enable || account.RepresentativeBlocked ||
				strings.TrimSpace(account.Email) == "" ||
				!strings.EqualFold(strings.TrimSpace(account.Email), strings.TrimSpace(allocation.AccountEmail)) {
				// Match client auto-renew's manual-disable and representative-block
				// gates. A stale allocation identity is never repaired by guessing.
				return nil
			}
			if allocation.AssignedBytes > 0 || allocation.ConsumedBytes > 0 {
				if _, err := loadQuotaAllocationSourcesTx(tx, allocation.Id); err != nil {
					return err
				}
			}
			var quota model.Quota
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&quota, allocation.QuotaID).Error; err != nil {
				return err
			}
			if quota.State != model.QuotaStateActive || quota.OwnerUserID <= 0 {
				return nil
			}
			// Period limits are a separate hard ceiling from the allocation's own
			// package volume. Auto-renew must never bypass a daily/monthly/yearly
			// quota suspension by moving an exhausted allocation back to active.
			if period, _, _, err := CheckQuotaPeriodLimitsTx(tx, &quota, nowSeconds); err != nil {
				return err
			} else if period != "" {
				return nil
			}
			var owner model.User
			if err := tx.First(&owner, quota.OwnerUserID).Error; err != nil {
				return err
			}
			if !owner.Enable {
				return nil
			}

			duration := allocation.RenewalDuration
			if allocation.AutoRenewDuration != nil {
				duration = *allocation.AutoRenewDuration
			} else if allocation.ExpiresAt > 0 && duration <= 0 {
				// Same fail-closed rule as client renewal: do not infer a package
				// duration from a moving expiry timestamp.
				return fmt.Errorf("%w: allocation %d renewal duration is unknown", ErrQuotaAllocationAutoRenew, allocation.Id)
			}
			if packageBytes < 0 || packageBytes > maxQuotaAllocationRenewalBytes ||
				duration < 0 || (packageBytes == 0 && duration == 0) {
				return fmt.Errorf("%w: allocation %d has an invalid renewal package", ErrQuotaAllocationAutoRenew, allocation.Id)
			}
			newExpiry := int64(0)
			if duration > 0 {
				durationSeconds := duration / 1000
				if duration%1000 != 0 {
					durationSeconds++
				}
				if durationSeconds > math.MaxInt64-nowSeconds {
					return fmt.Errorf("%w: renewal expiry overflows", ErrQuotaAllocationAutoRenew)
				}
				newExpiry = nowSeconds + durationSeconds
			}
			nextCount := allocation.AutoRenewCount + 1
			operationKey := fmt.Sprintf("quota-allocation-auto-renew:%d:%d", allocation.Id, nextCount)
			refundBytes := int64(0)
			if timeDue {
				refundBytes = allocation.AssignedBytes - allocation.ConsumedBytes
				if refundBytes < 0 {
					return fmt.Errorf("%w: allocation %d has negative unused balance", ErrQuotaAllocationAutoRenew, allocation.Id)
				}
			}
			metadataBytes, err := json.Marshal(map[string]int64{
				"packageBytes": packageBytes, "duration": duration,
				"oldExpiry": allocation.ExpiresAt, "newExpiry": newExpiry,
				"refundBytes": refundBytes, "renewalNumber": int64(nextCount),
			})
			if err != nil {
				return err
			}
			metadata := string(metadataBytes)
			if applied, err := quotaMutationAlreadyAppliedTx(tx, operationKey, "quota_allocation_auto_renew", metadata); err != nil {
				return err
			} else if applied {
				// The ledger and projection are committed atomically. Seeing the
				// ledger while this allocation is still due signals corruption.
				return fmt.Errorf("%w: renewal ledger exists while allocation %d remains due", ErrQuotaAllocationAutoRenew, allocation.Id)
			}

			if timeDue {
				if refundBytes > 0 {
					if err := refundQuotaAllocationSourcesTx(tx, allocation, quota, refundBytes,
						operationKey+":expiry-refund", "auto_renew_expiry", nowSeconds); err != nil {
						return err
					}
					if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", allocation.Id).
						Update("assigned_bytes", gorm.Expr("assigned_bytes - ?", refundBytes)).Error; err != nil {
						return err
					}
					allocation.AssignedBytes -= refundBytes
				}
			}
			if packageBytes > 0 {
				if allocation.AssignedBytes > math.MaxInt64-packageBytes {
					return fmt.Errorf("%w: allocation %d byte total overflows", ErrQuotaAllocationAutoRenew, allocation.Id)
				}
				var lots []model.QuotaCreditLot
				if err := tx.Where("quota_id = ? AND owner_user_id = ? AND state IN ? AND available_bytes > 0 AND (expires_at = 0 OR expires_at > ?)",
					quota.Id, quota.OwnerUserID, []string{model.QuotaLotAvailable, "active"}, nowSeconds).
					Order("id ASC").Find(&lots).Error; err != nil {
					return err
				}
				if err := fundQuotaAllocationSourcesTx(tx, allocation.Id, quota.Id, quota.OwnerUserID,
					packageBytes, lots, operationKey+":fund", nowSeconds); err != nil {
					return err
				}
			}
			metadataBytes, err = json.Marshal(map[string]int64{
				"packageBytes": packageBytes, "duration": duration,
				"oldExpiry": allocation.ExpiresAt, "newExpiry": newExpiry,
				"refundBytes": refundBytes, "renewalNumber": int64(nextCount),
			})
			if err != nil {
				return err
			}
			metadata = string(metadataBytes)
			entry := model.QuotaLedgerEntry{
				IdempotencyKey: operationKey, OwnerUserID: quota.OwnerUserID,
				QuotaID: quota.Id, AllocationID: allocation.Id, AccountID: allocation.AccountID,
				EntryType: "quota_allocation_auto_renew", DeltaBytes: 0,
				MetadataJSON: metadata, CreatedAt: nowSeconds,
			}
			if err := tx.Create(&entry).Error; err != nil {
				return err
			}
			updates := map[string]any{
				"assigned_bytes": gorm.Expr("assigned_bytes + ?", packageBytes),
				"package_quota_bytes": packageBytes,
				"renewal_duration": duration,
				"expires_at": newExpiry,
				"last_renewed_at": max(now, allocation.LastRenewedAt+1),
				"last_renewal_automatic": true,
				"auto_renew_count": gorm.Expr("auto_renew_count + 1"),
				"auto_renew_enabled": gorm.Expr("auto_renew_limit = 0 OR auto_renew_count + 1 < auto_renew_limit"),
				"state": model.QuotaAllocationActive,
				"updated_at": nowSeconds,
			}
			result := tx.Model(&model.QuotaAllocation{}).
				Where("id = ? AND auto_renew_enabled = ? AND auto_renew_count = ? AND state IN ?",
					allocation.Id, true, allocation.AutoRenewCount, []string{model.QuotaAllocationActive, model.QuotaAllocationExhausted}).
				Updates(updates)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return fmt.Errorf("%w: allocation %d changed during renewal", ErrQuotaAllocationAutoRenew, allocation.Id)
			}
			op := model.QuotaOperation{
				OperationKey: operationKey, OperationType: "quota_allocation_auto_renew",
				ActorUserID: quota.OwnerUserID, State: model.QuotaOperationCompleted,
				RequestJSON: metadata, ResultJSON: fmt.Sprintf(`{"allocationId":%d,"renewalCount":%d}`, allocation.Id, nextCount),
				CreatedAt: nowSeconds, CompletedAt: nowSeconds,
			}
			if err := tx.Create(&op).Error; err != nil {
				return err
			}
			var telegram model.TelegramManager
			if err := tx.Where("user_id = ?", quota.OwnerUserID).First(&telegram).Error; err != nil {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			} else if telegram.TelegramID != nil && *telegram.TelegramID > 0 {
				notice := model.QuotaRenewalNotice{
					OperationKey: operationKey, OperationID: op.Id,
					RecipientUserID: quota.OwnerUserID, RecipientTelegramID: *telegram.TelegramID,
					QuotaID: quota.Id, QuotaName: quota.Name, AmountBytes: packageBytes,
					Kind: "allocation_auto_renew", AccountEmail: allocation.AccountEmail,
					ExpiresAt: newExpiry, State: model.QuotaNoticePending, CreatedAt: nowSeconds,
				}
				if err := tx.Create(&notice).Error; err != nil {
					return err
				}
			}
			didRenew = true
			return nil
		})
		if err != nil {
			// One allocation with an insufficient/ambiguous funding source must
			// not starve other owners' independent renewal attempts.
			if firstErr == nil {
				firstErr = fmt.Errorf("quota allocation %d auto-renew: %w", id, err)
			}
			continue
		}
		if didRenew {
			renewed = append(renewed, id)
		}
	}
	return renewed, firstErr
}


// ConfigureQuotaAllocationAutoRenew updates one allocation's automatic renewal
// policy. Access is scoped exactly like the quota dashboard: super-admin or owner.
func ConfigureQuotaAllocationAutoRenew(db *gorm.DB, caller *model.User, quotaID, allocationID int,
	enabled bool, limit *int, quotaBytes, duration *int64, clearPackageOverride, resetCount bool) error {
	if db == nil || caller == nil || caller.Id <= 0 || quotaID <= 0 || allocationID <= 0 {
		return ErrQuotaAllocationAutoRenew
	}
	if limit != nil && (*limit < 0 || *limit > 10000) {
		return fmt.Errorf("%w: invalid renewal limit", ErrQuotaAllocationAutoRenew)
	}
	if quotaBytes != nil && (*quotaBytes < 0 || *quotaBytes > maxQuotaAllocationRenewalBytes) {
		return fmt.Errorf("%w: invalid renewal volume", ErrQuotaAllocationAutoRenew)
	}
	const maxDuration int64 = 10 * 365 * 24 * 60 * 60 * 1000
	if duration != nil && (*duration < 0 || *duration > maxDuration) {
		return fmt.Errorf("%w: invalid renewal duration", ErrQuotaAllocationAutoRenew)
	}
	return SnapshotTransaction(db, func(tx *gorm.DB) error {
		var quota model.Quota
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&quota, quotaID).Error; err != nil {
			return err
		}
		if !caller.IsSuperAdmin && quota.OwnerUserID != caller.Id {
			return ErrQuotaDashboardAccessDenied
		}
		var allocation model.QuotaAllocation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND quota_id = ?", allocationID, quotaID).First(&allocation).Error; err != nil {
			return err
		}
		if (allocation.State != model.QuotaAllocationActive && allocation.State != model.QuotaAllocationExhausted) ||
			quota.State != model.QuotaStateActive {
			return fmt.Errorf("%w: only active or exhausted allocations in active quotas can auto-renew", ErrQuotaAllocationAutoRenew)
		}
		newLimit := allocation.AutoRenewLimit
		if limit != nil {
			newLimit = *limit
		}
		count := allocation.AutoRenewCount
		if resetCount {
			count = 0
		}
		nextQuota := allocation.AutoRenewQuotaBytes
		nextDuration := allocation.AutoRenewDuration
		if clearPackageOverride {
			nextQuota, nextDuration = nil, nil
		} else {
			if quotaBytes != nil {
				v := *quotaBytes
				nextQuota = &v
			}
			if duration != nil {
				v := *duration
				nextDuration = &v
			}
		}
		packageBytes := allocation.PackageQuotaBytes
		if nextQuota != nil {
			packageBytes = *nextQuota
		}
		packageDuration := allocation.RenewalDuration
		if nextDuration != nil {
			packageDuration = *nextDuration
		} else if allocation.ExpiresAt > 0 && packageDuration <= 0 {
			return fmt.Errorf("%w: current package duration is unknown; set an explicit duration", ErrQuotaAllocationAutoRenew)
		}
		if enabled && (packageBytes < 0 || packageBytes > maxQuotaAllocationRenewalBytes ||
			packageDuration < 0 || (packageBytes == 0 && packageDuration == 0)) {
			return fmt.Errorf("%w: automatic renewal needs a valid volume or duration package", ErrQuotaAllocationAutoRenew)
		}
		active := enabled && (newLimit == 0 || count < newLimit)
		updates := map[string]any{
			"auto_renew_enabled": active,
			"auto_renew_limit": newLimit,
			"auto_renew_count": count,
			"auto_renew_quota_bytes": nextQuota,
			"auto_renew_duration": nextDuration,
			"updated_at": time.Now().Unix(),
		}
		result := tx.Model(&model.QuotaAllocation{}).
			Where("id = ? AND quota_id = ?", allocationID, quotaID).Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("%w: allocation policy was not updated", ErrQuotaAllocationAutoRenew)
		}
		return nil
	})
}
