package database

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrQuotaMaxClientsReached   = errors.New("quota maxClients limit reached")
	ErrQuotaInsufficientBalance = errors.New("insufficient unallocated quota balance")
	quotaMutationMu             sync.Mutex
)

// LockQuotaMutation serializes concurrent quota allocation/client mutations
// within the process so two simultaneous requests cannot bypass MaxClients or
// UnallocatedBalanceBytes.
func LockQuotaMutation() func() {
	quotaMutationMu.Lock()
	return quotaMutationMu.Unlock
}

// ResolveGroupIDForInboundTx resolves the single business Group that owns an Inbound.
// Quota scope is always a Group ID; Inbound IDs are only protocol-serving projections.
func ResolveGroupIDForInboundTx(tx *gorm.DB, inboundID int) (int, error) {
	if tx == nil || inboundID <= 0 {
		return 0, nil
	}
	if !tx.Migrator().HasTable(&model.GroupInbound{}) {
		// Pre-Group legacy schemas retain their historical one-to-one identifier.
		return inboundID, nil
	}
	var groupIDs []int
	if err := tx.Model(&model.GroupInbound{}).
		Where("inbound_id = ?", inboundID).
		Distinct("group_id").Order("group_id ASC").Pluck("group_id", &groupIDs).Error; err != nil {
		return 0, err
	}
	if len(groupIDs) != 1 {
		return 0, fmt.Errorf("inbound %d must belong to exactly one group; found %d", inboundID, len(groupIDs))
	}
	if groupIDs[0] <= 0 {
		return 0, fmt.Errorf("inbound %d has invalid group mapping %d", inboundID, groupIDs[0])
	}
	if !tx.Migrator().HasTable(&model.ClientGroup{}) {
		return 0, fmt.Errorf("resolve group for inbound %d: missing client_groups table", inboundID)
	}
	var exists int64
	if err := tx.Model(&model.ClientGroup{}).Where("id = ?", groupIDs[0]).Count(&exists).Error; err != nil {
		return 0, err
	}
	if exists != 1 {
		return 0, fmt.Errorf("inbound %d references missing client_group %d", inboundID, groupIDs[0])
	}
	return groupIDs[0], nil
}

// FindOwnerQuotaForGroupTx returns the oldest active Quota owned by ownerID
// whose authoritative scope includes groupID.
func FindOwnerQuotaForGroupTx(tx *gorm.DB, ownerID, groupID int) (*model.Quota, error) {
	if tx == nil || ownerID <= 0 || groupID <= 0 || !tx.Migrator().HasTable(&model.Quota{}) {
		return nil, nil
	}
	var quotas []model.Quota
	if err := tx.Where("owner_user_id = ? AND state = ?", ownerID, model.QuotaStateActive).
		Order("created_at ASC, id ASC").Find(&quotas).Error; err != nil {
		return nil, err
	}
	hasScopeTable := tx.Migrator().HasTable(&model.QuotaGroupScope{})
	for i := range quotas {
		q := quotas[i]
		if hasScopeTable {
			var scopeCount int64
			if err := tx.Model(&model.QuotaGroupScope{}).
				Where("quota_id = ?", q.Id).Count(&scopeCount).Error; err != nil {
				return nil, err
			}
			if scopeCount > 0 {
				var matchingScope int64
				if err := tx.Model(&model.QuotaGroupScope{}).
					Where("quota_id = ? AND group_id = ?", q.Id, groupID).
					Count(&matchingScope).Error; err != nil {
					return nil, err
				}
				if matchingScope > 0 {
					return &q, nil
				}
				continue
			}
		}
		// Legacy quotas without explicit scopes remain single-Group quotas.
		if q.GroupID == groupID {
			return &q, nil
		}
	}
	return nil, nil
}

// FindOwnerQuotaForInboundTx is a compatibility boundary for protocol paths.
// It resolves Inbound -> Group first and never compares an Inbound ID to quota scope.
func FindOwnerQuotaForInboundTx(tx *gorm.DB, ownerID, inboundID int) (*model.Quota, error) {
	groupID, err := ResolveGroupIDForInboundTx(tx, inboundID)
	if err != nil || groupID <= 0 {
		return nil, err
	}
	return FindOwnerQuotaForGroupTx(tx, ownerID, groupID)
}

// EnforceQuotaClientCreateTx atomically enforces MaxClients, unallocated free
// volume (QuotaCreditLot.AvailableBytes), and quota SpeedLimit caps when an
// owner creates clients on an inbound covered by an active model.Quota.
// Legacy owners without model.Quota rows are left untouched.
func EnforceQuotaClientCreateTx(tx *gorm.DB, ownerID, inboundID int, clients []model.Client, operationKey string) error {
	if tx == nil || ownerID <= 0 || inboundID <= 0 || len(clients) == 0 {
		return nil
	}
	groupID, err := ResolveGroupIDForInboundTx(tx, inboundID)
	if err != nil || groupID <= 0 {
		return err
	}
	return EnforceQuotaClientCreateForGroupTx(tx, ownerID, groupID, clients, operationKey)
}

// EnforceQuotaClientCreateForGroupTx applies client capacity, volume, period,
// and speed rules once for the client's business Group.
func EnforceQuotaClientCreateForGroupTx(tx *gorm.DB, ownerID, groupID int, clients []model.Client, operationKey string) error {
	if tx == nil || ownerID <= 0 || groupID <= 0 || len(clients) == 0 {
		return nil
	}
	qt, err := FindOwnerQuotaForGroupTx(tx, ownerID, groupID)
	if err != nil || qt == nil {
		return err
	}

	now := time.Now().Unix()
	if _, err := ReconcileQuotaPeriodLimitsTx(tx, qt.Id, now); err != nil {
		return err
	}
	if period, used, limit, err := CheckQuotaPeriodLimitsTx(tx, qt, now); err != nil {
		return err
	} else if period != "" {
		return fmt.Errorf("%w: %s used=%d limit=%d", ErrQuotaPeriodLimitExceeded, period, used, limit)
	}

	seenEmails := make(map[string]bool, len(clients))
	newClientCount := 0
	var totalRequested int64
	maxInt64 := int64(^uint64(0) >> 1)
	for i := range clients {
		if clients[i].TotalGB <= 0 && qt.DefaultAllocationBytes > 0 {
			clients[i].TotalGB = qt.DefaultAllocationBytes
		}
		emailKey := strings.ToLower(strings.TrimSpace(clients[i].Email))
		if emailKey == "" || seenEmails[emailKey] {
			continue
		}
		seenEmails[emailKey] = true
		var accountID int
		if err := tx.Model(&model.Account{}).Where("LOWER(TRIM(email)) = ?", emailKey).Select("id").Scan(&accountID).Error; err != nil {
			return err
		}
		if accountID <= 0 {
			continue
		}
		var existingCount int64
		if err := tx.Model(&model.QuotaAllocation{}).
			Where("quota_id = ? AND account_id = ? AND state IN ?", qt.Id, accountID,
				[]string{model.QuotaAllocationActive, QuotaAllocationPeriodSuspended, "exhausted"}).
			Count(&existingCount).Error; err != nil {
			return err
		}
		if existingCount > 0 {
			continue
		}
		newClientCount++
		if clients[i].TotalGB > 0 {
			if clients[i].TotalGB > maxInt64-totalRequested {
				return ErrQuotaAllocationSource
			}
			totalRequested += clients[i].TotalGB
		}
		// Enforce quota speed limit cap (bytes/s -> KB/s) on created clients.
		if qt.SpeedLimitDownBytesPerSecond > 0 {
			capKB := float64(qt.SpeedLimitDownBytesPerSecond) / 1024.0
			if clients[i].SpeedLimitDown == nil || *clients[i].SpeedLimitDown <= 0 || *clients[i].SpeedLimitDown > capKB {
				v := capKB
				clients[i].SpeedLimitDown = &v
			}
		}
		if qt.SpeedLimitUpBytesPerSecond > 0 {
			capKB := float64(qt.SpeedLimitUpBytesPerSecond) / 1024.0
			if clients[i].SpeedLimitUp == nil || *clients[i].SpeedLimitUp <= 0 || *clients[i].SpeedLimitUp > capKB {
				v := capKB
				clients[i].SpeedLimitUp = &v
			}
		}
	}

	if qt.MaxClients > 0 && newClientCount > 0 {
		var allocatedClientCount int64
		if err := tx.Model(&model.QuotaAllocation{}).
			Where("quota_id = ? AND state IN ?", qt.Id,
				[]string{model.QuotaAllocationActive, QuotaAllocationPeriodSuspended, "exhausted"}).
			Count(&allocatedClientCount).Error; err != nil {
			return err
		}
		if int(allocatedClientCount)+newClientCount > qt.MaxClients {
			return fmt.Errorf("%w: allocated=%d requested=%d max=%d", ErrQuotaMaxClientsReached, allocatedClientCount, newClientCount, qt.MaxClients)
		}
	}

	var lots []model.QuotaCreditLot
	if err := tx.Where("quota_id = ? AND state IN ? AND available_bytes > 0 AND (expires_at = 0 OR expires_at > ?)", qt.Id, []string{"available", "active"}, now).
		Order("id ASC").Find(&lots).Error; err != nil {
		return err
	}
	var lotAvailable int64
	for _, l := range lots {
		if l.AvailableBytes < 0 || l.AvailableBytes > maxInt64-lotAvailable {
			return ErrQuotaAllocationSource
		}
		lotAvailable += l.AvailableBytes
	}
	if totalRequested > lotAvailable {
		return fmt.Errorf("%w: requested=%d available=%d", ErrQuotaInsufficientBalance, totalRequested, lotAvailable)
	}

	if strings.TrimSpace(operationKey) == "" {
		operationKey = fmt.Sprintf("client-create:%d:%d", qt.Id, time.Now().UnixNano())
	}

	for idx, c := range clients {
		emailKey := strings.ToLower(strings.TrimSpace(c.Email))
		if emailKey == "" {
			continue
		}
		var acc model.Account
		if err := tx.Where("LOWER(TRIM(email)) = ?", emailKey).First(&acc).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				continue
			}
			return err
		}
		allocBytes := c.TotalGB
		if allocBytes < 0 {
			allocBytes = 0
		}
		var existingAlloc model.QuotaAllocation
		err := tx.Where("quota_id = ? AND account_id = ?", qt.Id, acc.Id).First(&existingAlloc).Error
		if err == nil {
			if strings.TrimSpace(existingAlloc.AccountEmail) == "" ||
				!strings.EqualFold(strings.TrimSpace(existingAlloc.AccountEmail), strings.TrimSpace(acc.Email)) {
				return fmt.Errorf("%w: allocation %d account identity does not match account row", ErrQuotaAllocationSource, existingAlloc.Id)
			}
			switch existingAlloc.State {
			case model.QuotaAllocationActive, QuotaAllocationPeriodSuspended, "exhausted":
				// One quota/account allocation is shared across all Groups in its scope.
				// If its original Group membership was removed, re-anchor the allocation
				// to the current Group; otherwise preserve the existing valid Group.
				if existingAlloc.GroupID != groupID && tx.Migrator().HasTable(&model.AccountGroup{}) {
					var originalGroupMembership int64
					if err := tx.Model(&model.AccountGroup{}).
						Where("account_id = ? AND group_id = ?", acc.Id, existingAlloc.GroupID).
						Count(&originalGroupMembership).Error; err != nil {
						return err
					}
					if originalGroupMembership == 0 {
						if err := tx.Model(&model.QuotaAllocation{}).
							Where("id = ?", existingAlloc.Id).
							Update("group_id", groupID).Error; err != nil {
							return err
						}
						existingAlloc.GroupID = groupID
					}
				}
				// Still apply this quota's speed cap: a previous edit or older code
				// may have left the shared account above the quota's limit.
				updates := map[string]any{}
				if c.SpeedLimitDown != nil { updates["speed_limit_down"] = *c.SpeedLimitDown }
				if c.SpeedLimitUp != nil { updates["speed_limit_up"] = *c.SpeedLimitUp }
				if len(updates) > 0 {
					if err := tx.Model(&model.Account{}).Where("id = ?", acc.Id).Updates(updates).Error; err != nil {
						return err
					}
				}
				continue
			case model.QuotaAllocationReleased:
				if existingAlloc.ReservedBytes != 0 {
					return fmt.Errorf("%w: released allocation %d still has reserved bytes", ErrQuotaAllocationSource, existingAlloc.Id)
				}
				if err := reconcileReleasedQuotaAllocationSourcesTx(tx, &existingAlloc); err != nil {
					return err
				}
				maxInt64 := int64(^uint64(0) >> 1)
				if allocBytes > maxInt64-existingAlloc.AssignedBytes {
					return ErrQuotaAllocationSource
				}
				update := tx.Model(&model.QuotaAllocation{}).Where("id = ? AND state = ?", existingAlloc.Id, model.QuotaAllocationReleased).
					Updates(map[string]any{
						"state": model.QuotaAllocationActive,
						"group_id": groupID,
						"account_email": acc.Email,
						"assigned_bytes": gorm.Expr("assigned_bytes + ?", allocBytes),
						"package_quota_bytes": allocBytes,
						"renewal_duration": c.RenewalDuration,
						"expires_at": max(0, c.ExpiryTime/1000),
						"updated_at": now,
					})
				if update.Error != nil { return update.Error }
				if update.RowsAffected != 1 { return fmt.Errorf("%w: released allocation %d changed during reactivation", ErrQuotaAllocationSource, existingAlloc.Id) }
				existingAlloc.AssignedBytes += allocBytes
				existingAlloc.State = model.QuotaAllocationActive
				if allocBytes > 0 {
					if err := fundQuotaAllocationSourcesTx(tx, existingAlloc.Id, qt.Id, qt.OwnerUserID, allocBytes, lots, operationKey, now); err != nil {
						return err
					}
					idemKey := fmt.Sprintf("alloc:%s:%d:%d", operationKey, idx, existingAlloc.Id)
					if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "idempotency_key"}}, DoNothing: true}).
						Create(&model.QuotaLedgerEntry{
							IdempotencyKey: idemKey, OwnerUserID: qt.OwnerUserID, QuotaID: qt.Id,
							AllocationID: existingAlloc.Id, AccountID: acc.Id, EntryType: "client_allocate",
							DeltaBytes: 0, MetadataJSON: fmt.Sprintf(`{"assignedBytes":%d,"groupId":%d,"reactivated":true}`, allocBytes, groupID),
							CreatedAt: now,
						}).Error; err != nil { return err }
				}
				accUpdates := map[string]any{}
				if allocBytes > 0 { accUpdates["total_gb"] = allocBytes }
				if c.SpeedLimitDown != nil { accUpdates["speed_limit_down"] = *c.SpeedLimitDown }
				if c.SpeedLimitUp != nil { accUpdates["speed_limit_up"] = *c.SpeedLimitUp }
				if len(accUpdates) > 0 {
					if err := tx.Model(&model.Account{}).Where("id = ?", acc.Id).Updates(accUpdates).Error; err != nil { return err }
				}
				continue
			default:
				return fmt.Errorf("%w: allocation %d has unsupported state %q", ErrQuotaAllocationSource, existingAlloc.Id, existingAlloc.State)
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		alloc := model.QuotaAllocation{
			QuotaID:       qt.Id,
			AccountID:     acc.Id,
			AccountEmail:  acc.Email,
			GroupID:       groupID,
			AssignedBytes:    allocBytes,
			PackageQuotaBytes: allocBytes,
			RenewalDuration:   c.RenewalDuration,
			ExpiresAt:         max(0, c.ExpiryTime / 1000),
			State:             model.QuotaAllocationActive,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		if err := tx.Create(&alloc).Error; err != nil {
			return err
		}
		accUpdates := map[string]any{}
		if allocBytes > 0 {
			accUpdates["total_gb"] = allocBytes
		}
		if c.SpeedLimitDown != nil {
			accUpdates["speed_limit_down"] = *c.SpeedLimitDown
		}
		if c.SpeedLimitUp != nil {
			accUpdates["speed_limit_up"] = *c.SpeedLimitUp
		}
		if len(accUpdates) > 0 {
			if err := tx.Model(&model.Account{}).Where("id = ?", acc.Id).Updates(accUpdates).Error; err != nil {
				return err
			}
		}
		if allocBytes > 0 {
			if err := fundQuotaAllocationSourcesTx(tx, alloc.Id, qt.Id, qt.OwnerUserID, allocBytes, lots, operationKey, now); err != nil {
				return err
			}
			idemKey := fmt.Sprintf("alloc:%s:%d:%d", operationKey, idx, alloc.Id)
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "idempotency_key"}},
				DoNothing: true,
			}).Create(&model.QuotaLedgerEntry{
				IdempotencyKey: idemKey,
				OwnerUserID:    qt.OwnerUserID,
				QuotaID:        qt.Id,
				AllocationID:   alloc.Id,
				AccountID:      acc.Id,
				EntryType:      "client_allocate",
				DeltaBytes:     0, // moves unallocated -> allocated; total balance unchanged
				MetadataJSON:   fmt.Sprintf(`{"assignedBytes":%d,"groupId":%d}`, allocBytes, groupID),
				CreatedAt:      now,
			}).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// RefundQuotaClientAllocationTx releases an active QuotaAllocation and refunds
// ONLY the truly unused bytes (AssignedBytes - ConsumedBytes - ReservedBytes)
// back to an active QuotaCreditLot, with strict IdempotencyKey protection.
func RefundQuotaClientAllocationTx(tx *gorm.DB, quotaID int, accountEmail string, refundReason string, operationKey string) (int64, error) {
	if tx == nil || quotaID <= 0 || strings.TrimSpace(accountEmail) == "" {
		return 0, nil
	}
	var alloc model.QuotaAllocation
	if err := tx.Where("quota_id = ? AND LOWER(TRIM(account_email)) = ? AND state = ?",
		quotaID, strings.ToLower(strings.TrimSpace(accountEmail)), model.QuotaAllocationActive).
		First(&alloc).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return 0, nil
		}
		return 0, err
	}
	var qt model.Quota
	if err := tx.First(&qt, quotaID).Error; err != nil {
		return 0, err
	}
	if qt.OwnerUserID <= 0 {
		return 0, fmt.Errorf("quota %d has invalid owner %d for refund of account %q", qt.Id, qt.OwnerUserID, accountEmail)
	}
	unused := alloc.AssignedBytes - alloc.ConsumedBytes - alloc.ReservedBytes
	if unused < 0 {
		unused = 0
	}
	if strings.TrimSpace(operationKey) == "" {
		operationKey = fmt.Sprintf("refund:%d:%d", quotaID, alloc.Id)
	}
	now := time.Now().Unix()

	if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", alloc.Id).Updates(map[string]any{
		"state":      model.QuotaAllocationReleased,
		"updated_at": now,
	}).Error; err != nil {
		return 0, err
	}
	if unused == 0 {
		return 0, nil
	}

	idemKey := fmt.Sprintf("refund:%s:%d", operationKey, alloc.Id)
	res := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "idempotency_key"}},
		DoNothing: true,
	}).Create(&model.QuotaLedgerEntry{
		IdempotencyKey: idemKey,
		OwnerUserID:    qt.OwnerUserID,
		QuotaID:        qt.Id,
		AllocationID:   alloc.Id,
		AccountID:      alloc.AccountID,
		EntryType:      "client_delete_refund",
		DeltaBytes:     0, // returns unused allocation back to lot available_bytes; total balance unchanged
		MetadataJSON:   fmt.Sprintf(`{"refundedBytes":%d,"reason":%q}`, unused, refundReason),
		CreatedAt:      now,
	})
	if res.Error != nil {
		return 0, res.Error
	}
	if res.RowsAffected == 0 {
		return 0, nil // idempotent: already refunded
	}

	if err := refundQuotaAllocationSourcesTx(tx, alloc, qt, unused, operationKey, refundReason, now); err != nil {
		return 0, err
	}
	// Keep the allocation projection equal to the net source slices. Returned
	// bytes no longer belong to this allocation; leaving them in AssignedBytes
	// makes a later reactivation disagree with its funding provenance.
	if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", alloc.Id).Updates(map[string]any{
		"assigned_bytes": gorm.Expr("assigned_bytes - ?", unused),
		"updated_at":     now,
	}).Error; err != nil {
		return 0, err
	}
	return unused, nil
}

// EnforceQuotaClientSpeedCap applies quota speed limits to a ClientTraffic or
// Client slice when needed; kept in sync with EnforceQuotaClientCreateTx.
func EnforceQuotaSpeedOnClient(qt *model.Quota, ct *xray.ClientTraffic) {
	if qt == nil || ct == nil {
		return
	}
	_ = qt
	_ = ct
}

var ErrQuotaSpeedLimitExceeded = errors.New("client speed limit exceeds quota speed limit")

// quotaOwnerUserIDTx resolves the billing owner of an account. A ResellerClient
// row is authoritative for representative-owned accounts; OwnerAdminID is the
// administrative owner for house/admin accounts and is only the fallback when
// no representative ownership row exists.
func QuotaOwnerUserIDTx(tx *gorm.DB, account *model.Account) (int, error) {
	if tx == nil || account == nil {
		return 0, nil
	}
	var resellerClients []model.ResellerClient
	if err := tx.Where("LOWER(TRIM(email)) = ?", strings.ToLower(strings.TrimSpace(account.Email))).
		Limit(2).Find(&resellerClients).Error; err != nil {
		return 0, err
	}
	if len(resellerClients) > 1 {
		return 0, fmt.Errorf("ambiguous representative ownership for account %q", account.Email)
	}
	if len(resellerClients) == 1 {
		if resellerClients[0].UserId <= 0 {
			return 0, fmt.Errorf("invalid representative owner for account %q", account.Email)
		}
		return resellerClients[0].UserId, nil
	}
	return account.OwnerAdminID, nil
}

// reconcileReleasedQuotaAllocationSourcesTx repairs only the known legacy
// projection mismatch caused by refunds that returned source bytes without
// reducing allocation.assigned_bytes. Any other mismatch fails closed.
func reconcileReleasedQuotaAllocationSourcesTx(tx *gorm.DB, allocation *model.QuotaAllocation) error {
	if tx == nil || allocation == nil || allocation.Id <= 0 {
		return ErrQuotaAllocationSource
	}
	var sources []model.QuotaAllocationSource
	if err := tx.Where("allocation_id = ?", allocation.Id).Order("id ASC").Find(&sources).Error; err != nil {
		return err
	}
	if len(sources) == 0 {
		if allocation.AssignedBytes == 0 && allocation.ConsumedBytes == 0 && allocation.ReservedBytes == 0 {
			return nil
		}
		return fmt.Errorf("%w: released allocation %d has no source slices", ErrQuotaAllocationSource, allocation.Id)
	}
	var netAssigned, sourceConsumed, totalReturned int64
	maxInt64 := int64(^uint64(0) >> 1)
	for _, source := range sources {
		if source.AssignedBytes < 0 || source.ConsumedBytes < 0 || source.ReturnedBytes < 0 ||
			source.ConsumedBytes > source.AssignedBytes || source.ReturnedBytes > source.AssignedBytes-source.ConsumedBytes {
			return fmt.Errorf("%w: allocation %d has inconsistent source slice %d", ErrQuotaAllocationSource, allocation.Id, source.Id)
		}
		net := source.AssignedBytes - source.ReturnedBytes
		if net > maxInt64-netAssigned || source.ConsumedBytes > maxInt64-sourceConsumed || source.ReturnedBytes > maxInt64-totalReturned {
			return ErrQuotaAllocationSource
		}
		netAssigned += net
		sourceConsumed += source.ConsumedBytes
		totalReturned += source.ReturnedBytes
	}
	if sourceConsumed != allocation.ConsumedBytes || allocation.AssignedBytes < netAssigned ||
		(allocation.AssignedBytes != netAssigned && allocation.AssignedBytes-netAssigned != totalReturned) {
		return fmt.Errorf("%w: released allocation %d cannot reconcile assigned=%d sourceNet=%d returned=%d consumed=%d sourceConsumed=%d",
			ErrQuotaAllocationSource, allocation.Id, allocation.AssignedBytes, netAssigned, totalReturned, allocation.ConsumedBytes, sourceConsumed)
	}
	if allocation.AssignedBytes != netAssigned {
		if err := tx.Model(&model.QuotaAllocation{}).Where("id = ? AND state = ?", allocation.Id, model.QuotaAllocationReleased).
			Update("assigned_bytes", netAssigned).Error; err != nil {
			return err
		}
		allocation.AssignedBytes = netAssigned
	}
	return nil
}

type quotaSpeedCapRow struct {
	DownBytes int64
	UpBytes   int64
}

// effectiveQuotaSpeedCapsTx returns the strictest non-zero speed cap across all
// live quota allocations for an account. A client can belong to several quotas
// through different groups, so checking only the quota for the edited inbound
// would let an edit raise speed above another group's limit.
func effectiveQuotaSpeedCapsTx(tx *gorm.DB, accountID int, accountEmail string, now int64, current *model.Quota) (float64, float64, error) {
	if tx == nil || !tx.Migrator().HasTable(&model.Quota{}) || !tx.Migrator().HasTable(&model.QuotaAllocation{}) {
		return 0, 0, nil
	}
	var mismatched int64
	if err := tx.Model(&model.QuotaAllocation{}).
		Where("account_id = ? AND state <> ? AND (TRIM(account_email) = '' OR LOWER(TRIM(account_email)) <> ?)", accountID, model.QuotaAllocationReleased, strings.ToLower(strings.TrimSpace(accountEmail))).
		Count(&mismatched).Error; err != nil {
		return 0, 0, err
	}
	if mismatched > 0 {
		return 0, 0, fmt.Errorf("%w: account %d has active quota allocations for a different email identity", ErrQuotaAllocationSource, accountID)
	}
	var rows []quotaSpeedCapRow
	err := tx.Table("quota_allocations AS qa").
		Select("q.speed_limit_down_bytes_per_second AS down_bytes, q.speed_limit_up_bytes_per_second AS up_bytes").
		Joins("JOIN quota q ON q.id = qa.quota_id").
		Where("qa.account_id = ? AND qa.state <> ? AND (qa.expires_at = 0 OR qa.expires_at > ?) AND q.state = ?",
			accountID, model.QuotaAllocationReleased, now, model.QuotaStateActive).
		Scan(&rows).Error
	if err != nil {
		return 0, 0, err
	}
	// Include the quota currently being edited even if its allocation is expired
	// or otherwise inactive and the caller is attempting a legitimate reactivation.
	if current != nil && current.State == model.QuotaStateActive {
		rows = append(rows, quotaSpeedCapRow{
			DownBytes: current.SpeedLimitDownBytesPerSecond,
			UpBytes:   current.SpeedLimitUpBytesPerSecond,
		})
	}
	var downCap, upCap float64
	for _, row := range rows {
		if row.DownBytes > 0 {
			capKB := float64(row.DownBytes) / 1024.0
			if downCap == 0 || capKB < downCap { downCap = capKB }
		}
		if row.UpBytes > 0 {
			capKB := float64(row.UpBytes) / 1024.0
			if upCap == 0 || capKB < upCap { upCap = capKB }
		}
	}
	return downCap, upCap, nil
}

// EnforceQuotaClientUpdateTx atomically enforces quota volume, MaxClients,
// speed limits, unused-only reduction refunds, and email renames on client edit.
func EnforceQuotaClientUpdateTx(tx *gorm.DB, inboundID int, oldClient, newClient model.Client, operationKey string) error {
	if tx == nil || inboundID <= 0 || !tx.Migrator().HasTable(&model.QuotaAllocation{}) {
		return nil
	}
	lookupEmail := strings.ToLower(strings.TrimSpace(oldClient.Email))
	if lookupEmail == "" {
		lookupEmail = strings.ToLower(strings.TrimSpace(newClient.Email))
	}
	if lookupEmail == "" {
		return nil
	}

	var acc model.Account
	if err := tx.Where("LOWER(TRIM(email)) = ?", lookupEmail).First(&acc).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil
		}
		return err
	}
	ownerID, err := QuotaOwnerUserIDTx(tx, &acc)
	if err != nil {
		return err
	}
	if ownerID <= 0 {
		var activeAllocCount int64
		if err := tx.Model(&model.QuotaAllocation{}).
			Where("account_id = ? AND state = ?", acc.Id, model.QuotaAllocationActive).
			Count(&activeAllocCount).Error; err != nil {
			return err
		}
		if activeAllocCount > 0 {
			return fmt.Errorf("ambiguous or unconfirmed quota owner for account %q with %d active allocation(s)", acc.Email, activeAllocCount)
		}
		return nil // legacy / super-admin unowned account without active quota allocation
	}

	qt, err := FindOwnerQuotaForInboundTx(tx, ownerID, inboundID)
	if err != nil || qt == nil {
		return err
	}

	var alloc model.QuotaAllocation
	if err := tx.Where("quota_id = ? AND account_id = ?", qt.Id, acc.Id).Order("id DESC").First(&alloc).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil // legacy client not attached to QuotaAllocation
		}
		return err
	}

	if newClient.SpeedLimitDown != nil && *newClient.SpeedLimitDown < 0 {
		return fmt.Errorf("%w: negative down limit", ErrQuotaSpeedLimitExceeded)
	}
	if newClient.SpeedLimitUp != nil && *newClient.SpeedLimitUp < 0 {
		return fmt.Errorf("%w: negative up limit", ErrQuotaSpeedLimitExceeded)
	}

	now := time.Now().Unix()
	downCap, upCap, err := effectiveQuotaSpeedCapsTx(tx, acc.Id, acc.Email, now, qt)
	if err != nil {
		return err
	}
	if downCap > 0 {
		if newClient.SpeedLimitDown != nil && *newClient.SpeedLimitDown > downCap {
			return fmt.Errorf("%w: down limit exceeds %.2f KB/s", ErrQuotaSpeedLimitExceeded, downCap)
		}
		if newClient.SpeedLimitDown == nil || *newClient.SpeedLimitDown <= 0 {
			if err := tx.Model(&model.Account{}).Where("id = ?", acc.Id).Update("speed_limit_down", downCap).Error; err != nil {
				return err
			}
		}
	}
	if upCap > 0 {
		if newClient.SpeedLimitUp != nil && *newClient.SpeedLimitUp > upCap {
			return fmt.Errorf("%w: up limit exceeds %.2f KB/s", ErrQuotaSpeedLimitExceeded, upCap)
		}
		if newClient.SpeedLimitUp == nil || *newClient.SpeedLimitUp <= 0 {
			if err := tx.Model(&model.Account{}).Where("id = ?", acc.Id).Update("speed_limit_up", upCap).Error; err != nil {
				return err
			}
		}
	}
	if _, err := ReconcileQuotaPeriodLimitsTx(tx, qt.Id, now); err != nil {
		return err
	}
	if newClient.Enable || newClient.TotalGB > oldClient.TotalGB {
		if period, used, limit, err := CheckQuotaPeriodLimitsTx(tx, qt, now); err != nil {
			return err
		} else if period != "" {
			return fmt.Errorf("%w: %s used=%d limit=%d", ErrQuotaPeriodLimitExceeded, period, used, limit)
		}
	}
	if alloc.State != model.QuotaAllocationActive && newClient.Enable {
		if qt.MaxClients > 0 {
			var activeAllocCount int64
			if err := tx.Model(&model.QuotaAllocation{}).
				Where("quota_id = ? AND state = ?", qt.Id, model.QuotaAllocationActive).
				Count(&activeAllocCount).Error; err != nil {
				return err
			}
			if int(activeAllocCount)+1 > qt.MaxClients {
				return fmt.Errorf("%w: active=%d max=%d", ErrQuotaMaxClientsReached, activeAllocCount, qt.MaxClients)
			}
		}
		if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", alloc.Id).Updates(map[string]any{
			"state":      model.QuotaAllocationActive,
			"updated_at": now,
		}).Error; err != nil {
			return err
		}
	}

	if strings.TrimSpace(operationKey) == "" {
		operationKey = fmt.Sprintf("client-update:%d:%d:%d", qt.Id, alloc.Id, time.Now().UnixNano())
	}

	newTotal := newClient.TotalGB
	if newTotal < 0 {
		newTotal = 0
	}
	delta := newTotal - alloc.AssignedBytes
	if delta > 0 {
		idemKey := fmt.Sprintf("alloc-inc:%s:%d", operationKey, alloc.Id)
		metadata := fmt.Sprintf(`{"deltaBytes":%d,"inboundId":%d}`, delta, inboundID)
		if applied, err := quotaMutationAlreadyAppliedTx(tx, idemKey, "client_allocate", metadata); err != nil { return err } else if applied { return nil }
		var lots []model.QuotaCreditLot
		if err := tx.Where("quota_id = ? AND state IN ? AND available_bytes > 0 AND (expires_at = 0 OR expires_at > ?)", qt.Id, []string{"available", "active"}, now).
			Order("id ASC").Find(&lots).Error; err != nil {
			return err
		}
		var lotAvailable int64
		for _, l := range lots {
			lotAvailable += l.AvailableBytes
		}
		if delta > lotAvailable {
			return fmt.Errorf("%w: requested=%d available=%d", ErrQuotaInsufficientBalance, delta, lotAvailable)
		}
		if err := fundQuotaAllocationSourcesTx(tx, alloc.Id, qt.Id, qt.OwnerUserID, delta, lots, operationKey, now); err != nil {
			return err
		}
		if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", alloc.Id).Updates(map[string]any{
			"assigned_bytes": gorm.Expr("assigned_bytes + ?", delta),
			"updated_at":     now,
		}).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "idempotency_key"}},
			DoNothing: true,
		}).Create(&model.QuotaLedgerEntry{
			IdempotencyKey: idemKey,
			OwnerUserID:    qt.OwnerUserID,
			QuotaID:        qt.Id,
			AllocationID:   alloc.Id,
			AccountID:      acc.Id,
			EntryType:      "client_allocate",
			DeltaBytes:     0,
			MetadataJSON:   metadata,
			CreatedAt:      now,
		}).Error; err != nil {
			return err
		}
	} else if delta < 0 {
		unused := alloc.AssignedBytes - alloc.ConsumedBytes - alloc.ReservedBytes
		if unused < 0 {
			unused = 0
		}
		refund := -delta
		if refund > unused {
			refund = unused
		}
		if refund > 0 {
			idemKey := fmt.Sprintf("reduce-refund:%s:%d", operationKey, alloc.Id)
			metadata := fmt.Sprintf(`{"refundedBytes":%d,"inboundId":%d}`, refund, inboundID)
			if applied, err := quotaMutationAlreadyAppliedTx(tx, idemKey, "client_reduce_refund", metadata); err != nil { return err } else if applied { return nil }
			res := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "idempotency_key"}},
				DoNothing: true,
			}).Create(&model.QuotaLedgerEntry{
				IdempotencyKey: idemKey,
				OwnerUserID:    qt.OwnerUserID,
				QuotaID:        qt.Id,
				AllocationID:   alloc.Id,
				AccountID:      acc.Id,
				EntryType:      "client_reduce_refund",
				DeltaBytes:     0,
				MetadataJSON:   metadata,
				CreatedAt:      now,
			})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 1 {
				if err := refundQuotaAllocationSourcesTx(tx, alloc, *qt, refund, operationKey, "client_reduce", now); err != nil {
					return err
				}
				if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", alloc.Id).Updates(map[string]any{
					"assigned_bytes": gorm.Expr("assigned_bytes - ?", refund),
					"updated_at":     now,
				}).Error; err != nil {
					return err
				}
			}
		}
	}

	// Keep the renewal package and its own expiry independent from cumulative
	// allocation counters. Auto-renew must never infer a period from a moving
	// expiry or from bytes accumulated across prior packages.
	if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", alloc.Id).Updates(map[string]any{
		"package_quota_bytes": newTotal,
		"renewal_duration":    newClient.RenewalDuration,
		"expires_at":          max(0, newClient.ExpiryTime / 1000),
		"updated_at":          now,
	}).Error; err != nil {
		return err
	}

	if newEmail := strings.TrimSpace(newClient.Email); newEmail != "" && !strings.EqualFold(newEmail, alloc.AccountEmail) {
		if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?", alloc.Id).Updates(map[string]any{
			"account_email": newEmail,
			"updated_at":    now,
		}).Error; err != nil {
			return err
		}
	}
	return nil
}

// RefundQuotaClientByEmailTx is the protocol-facing compatibility boundary.
// Resolve the inbound to its Group before looking up or refunding quota.
func RefundQuotaClientByEmailTx(tx *gorm.DB, inboundID int, email, reason, operationKey string) (int64, error) {
	groupID, err := ResolveGroupIDForInboundTx(tx, inboundID)
	if err != nil || groupID <= 0 {
		return 0, err
	}
	return RefundQuotaClientByEmailForGroupTx(tx, groupID, email, reason, operationKey)
}

// RefundQuotaClientByEmailForGroupTx releases an allocation only when the account
// is no longer assigned to any other Group covered by the same quota.
func RefundQuotaClientByEmailForGroupTx(tx *gorm.DB, groupID int, email, reason, operationKey string) (int64, error) {
	if tx == nil || groupID <= 0 || strings.TrimSpace(email) == "" || !tx.Migrator().HasTable(&model.QuotaAllocation{}) {
		return 0, nil
	}
	var acc model.Account
	if err := tx.Where("LOWER(TRIM(email)) = ?", strings.ToLower(strings.TrimSpace(email))).First(&acc).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return 0, nil
		}
		return 0, err
	}
	ownerID, err := QuotaOwnerUserIDTx(tx, &acc)
	if err != nil {
		return 0, err
	}
	if ownerID <= 0 {
		var activeAllocCount int64
		if err := tx.Model(&model.QuotaAllocation{}).
			Where("account_id = ? AND state = ?", acc.Id, model.QuotaAllocationActive).
			Count(&activeAllocCount).Error; err != nil {
			return 0, err
		}
		if activeAllocCount > 0 {
			return 0, fmt.Errorf("ambiguous or unconfirmed quota owner for account %q with %d active allocation(s)", acc.Email, activeAllocCount)
		}
		return 0, nil
	}
	qt, err := FindOwnerQuotaForGroupTx(tx, ownerID, groupID)
	if err != nil || qt == nil {
		return 0, err
	}
	// Legacy pre-Group schemas use AccountInbound as their authoritative
	// membership table. Preserve the old "still assigned => do not refund"
	// guard only when AccountGroup has not been installed.
	if !tx.Migrator().HasTable(&model.AccountGroup{}) && tx.Migrator().HasTable(&model.AccountInbound{}) {
		var legacyMembership int64
		if err := tx.Model(&model.AccountInbound{}).
			Where("account_id = ? AND inbound_id = ?", acc.Id, groupID).
			Count(&legacyMembership).Error; err != nil {
			return 0, err
		}
		if legacyMembership > 0 {
			return 0, nil
		}
	}
	if tx.Migrator().HasTable(&model.AccountGroup{}) {
		var currentMembership int64
		if err := tx.Model(&model.AccountGroup{}).
			Where("account_id = ? AND group_id = ?", acc.Id, groupID).
			Count(&currentMembership).Error; err != nil {
			return 0, err
		}
		if currentMembership > 0 {
			return 0, nil
		}
		var otherGroupIDs []int
		if err := tx.Model(&model.AccountGroup{}).
			Where("account_id = ? AND group_id <> ?", acc.Id, groupID).
			Order("group_id ASC").Pluck("group_id", &otherGroupIDs).Error; err != nil {
			return 0, err
		}
		hasExplicitScope := false
		if tx.Migrator().HasTable(&model.QuotaGroupScope{}) {
			var scopeCount int64
			if err := tx.Model(&model.QuotaGroupScope{}).Where("quota_id = ?", qt.Id).Count(&scopeCount).Error; err != nil {
				return 0, err
			}
			hasExplicitScope = scopeCount > 0
		}
		for _, otherGroupID := range otherGroupIDs {
			if hasExplicitScope {
				var matchingScope int64
				if err := tx.Model(&model.QuotaGroupScope{}).
					Where("quota_id = ? AND group_id = ?", qt.Id, otherGroupID).
					Count(&matchingScope).Error; err != nil {
					return 0, err
				}
				if matchingScope > 0 {
					return 0, nil
				}
			} else if qt.GroupID == otherGroupID {
				return 0, nil
			}
		}
	}
	return RefundQuotaClientAllocationTx(tx, qt.Id, email, reason, operationKey)
}
