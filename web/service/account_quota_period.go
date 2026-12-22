package service

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

type quotaPeriodMembershipKey struct {
	accountID int
	inboundID int
}

// quotaAllocationGroupIDsTx resolves the groups covered by one allocation.
// Explicit QuotaGroupScope rows are authoritative; legacy single-group quotas
// continue to use Quota.GroupID, falling back to the allocation's stored group
// only for older rows whose quota metadata predates the scope field.
func quotaAllocationGroupIDsTx(tx *gorm.DB, allocation model.QuotaAllocation) ([]int, error) {
	var quota model.Quota
	if err := tx.First(&quota, allocation.QuotaID).Error; err != nil {
		return nil, err
	}
	if tx.Migrator().HasTable(&model.QuotaGroupScope{}) {
		var groupIDs []int
		if err := tx.Model(&model.QuotaGroupScope{}).
			Where("quota_id = ?", quota.Id).Order("group_id ASC").Pluck("group_id", &groupIDs).Error; err != nil {
			return nil, err
		}
		if len(groupIDs) > 0 {
			unique := make([]int, 0, len(groupIDs))
			seen := make(map[int]bool, len(groupIDs))
			for _, id := range groupIDs {
				if id > 0 && !seen[id] {
					seen[id] = true
					unique = append(unique, id)
				}
			}
			if len(unique) == 0 {
				return nil, fmt.Errorf("quota %d has invalid explicit group scope", quota.Id)
			}
			return unique, nil
		}
	}
	groupID := quota.GroupID
	if groupID <= 0 {
		groupID = allocation.GroupID
	}
	if groupID <= 0 {
		return nil, fmt.Errorf("quota allocation %d has no resolvable group scope", allocation.Id)
	}
	return []int{groupID}, nil
}

// hasActiveQuotaEntitlementTx reports whether any active, unexpired allocation
// for this account still covers inboundID. This is intentionally evaluated
// across ALL quotas: exhausting one package must not disable a group that has
// another independent active package, while a shared multi-group quota must
// suspend every covered membership when its one allocation is exhausted.
func hasActiveQuotaEntitlementTx(tx *gorm.DB, accountID, inboundID int, nowUnix int64) (bool, error) {
	var allocations []model.QuotaAllocation
	if err := tx.Where("account_id = ? AND state = ? AND (expires_at = 0 OR expires_at > ?)",
		accountID, model.QuotaAllocationActive, nowUnix).Order("id ASC").Find(&allocations).Error; err != nil {
		return false, err
	}
	for _, allocation := range allocations {
		var quota model.Quota
		if err := tx.First(&quota, allocation.QuotaID).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				continue
			}
			return false, err
		}
		if quota.State != model.QuotaStateActive {
			continue
		}
		groups, err := quotaAllocationGroupIDsTx(tx, allocation)
		if err != nil {
			return false, err
		}
		for _, groupID := range groups {
			if groupID == inboundID {
				return true, nil
			}
		}
	}
	return false, nil
}

// ReconcileQuotaPeriodMemberships projects exhausted and period-limited
// allocations onto the exact account/inbound membership. Explicit quota group
// scopes are honored, and another active quota can keep the same membership
// online. QuotaSuspended remains separate from AccountInbound.Enable so a
// period rollover or successful renewal never undoes an operator's manual
// disable.
func (s *AccountService) ReconcileQuotaPeriodMemberships(tx *gorm.DB) (map[int]map[string]bool, bool, error) {
	if tx == nil || !tx.Migrator().HasTable(&model.QuotaAllocation{}) ||
		!tx.Migrator().HasTable(&model.Quota{}) ||
		!tx.Migrator().HasTable(&model.AccountInbound{}) ||
		!tx.Migrator().HasTable(&model.Account{}) {
		return nil, false, nil
	}
	nowUnix := time.Now().Unix()
	var suspendedAllocations []model.QuotaAllocation
	if err := tx.Where("state IN ?", []string{database.QuotaAllocationPeriodSuspended, model.QuotaAllocationExhausted}).
		Order("account_id ASC, quota_id ASC, id ASC").Find(&suspendedAllocations).Error; err != nil {
		return nil, false, err
	}

	desired := make(map[quotaPeriodMembershipKey]string)
	candidateAccounts := make(map[int]bool)
	for _, allocation := range suspendedAllocations {
		if allocation.AccountID <= 0 {
			return nil, false, fmt.Errorf("suspended quota allocation %d has no account identity", allocation.Id)
		}
		var account model.Account
		if err := tx.First(&account, allocation.AccountID).Error; err != nil {
			return nil, false, fmt.Errorf("resolve account for suspended quota allocation %d: %w", allocation.Id, err)
		}
		email := strings.ToLower(strings.TrimSpace(account.Email))
		if email == "" {
			return nil, false, fmt.Errorf("suspended quota allocation %d has an empty account email", allocation.Id)
		}
		groups, err := quotaAllocationGroupIDsTx(tx, allocation)
		if err != nil {
			return nil, false, fmt.Errorf("resolve groups for suspended quota allocation %d: %w", allocation.Id, err)
		}
		candidateAccounts[account.Id] = true
		for _, groupID := range groups {
			active, err := hasActiveQuotaEntitlementTx(tx, account.Id, groupID, nowUnix)
			if err != nil {
				return nil, false, err
			}
			if active {
				continue
			}
			desired[quotaPeriodMembershipKey{accountID: account.Id, inboundID: groupID}] = email
		}
	}

	suspendedByInbound := make(map[int]map[string]bool)
	for key, email := range desired {
		if suspendedByInbound[key.inboundID] == nil {
			suspendedByInbound[key.inboundID] = make(map[string]bool)
		}
		suspendedByInbound[key.inboundID][email] = true
	}

	// Reconcile only candidate accounts plus previously suspended memberships
	// that may need clearing after period rollover or successful auto-renewal.
	var memberships []model.AccountInbound
	membershipQuery := tx
	if len(candidateAccounts) > 0 {
		accountIDs := make([]int, 0, len(candidateAccounts))
		for accountID := range candidateAccounts {
			accountIDs = append(accountIDs, accountID)
		}
		sort.Ints(accountIDs)
		membershipQuery = membershipQuery.Where("quota_suspended = ? OR account_id IN ?", true, accountIDs)
	} else {
		membershipQuery = membershipQuery.Where("quota_suspended = ?", true)
	}
	if err := membershipQuery.Find(&memberships).Error; err != nil {
		return nil, false, err
	}
	membershipExists := make(map[quotaPeriodMembershipKey]bool, len(memberships))
	for _, membership := range memberships {
		membershipExists[quotaPeriodMembershipKey{accountID: membership.AccountId, inboundID: membership.InboundId}] = true
	}
	for key := range desired {
		if !membershipExists[key] {
			return nil, false, fmt.Errorf("suspended quota allocation has no account/inbound membership: account=%d group=%d", key.accountID, key.inboundID)
		}
	}

	changedAccounts := make(map[int]bool)
	changed := false
	for _, membership := range memberships {
		key := quotaPeriodMembershipKey{accountID: membership.AccountId, inboundID: membership.InboundId}
		_, shouldSuspend := desired[key]
		if membership.QuotaSuspended == shouldSuspend {
			continue
		}
		if err := tx.Model(&model.AccountInbound{}).
			Where("account_id = ? AND inbound_id = ?", membership.AccountId, membership.InboundId).
			Update("quota_suspended", shouldSuspend).Error; err != nil {
			return nil, false, err
		}
		changedAccounts[membership.AccountId] = true
		changed = true
	}

	accountIDs := make([]int, 0, len(changedAccounts))
	for accountID := range changedAccounts {
		accountIDs = append(accountIDs, accountID)
	}
	sort.Ints(accountIDs)
	for _, accountID := range accountIDs {
		if _, err := s.ProjectAccount(tx, accountID); err != nil {
			return nil, false, fmt.Errorf("project quota suspension for account %d: %w", accountID, err)
		}
	}
	return suspendedByInbound, changed, nil
}
