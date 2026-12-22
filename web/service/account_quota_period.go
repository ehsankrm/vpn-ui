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

// ReconcileQuotaPeriodMemberships projects exhausted and period-limited
// allocations onto the exact account/inbound membership. Explicit quota group
// scopes are authoritative, and another active quota can keep the same
// membership online. QuotaSuspended remains separate from AccountInbound.Enable
// so automatic recovery never undoes an operator's manual disable.
func (s *AccountService) ReconcileQuotaPeriodMemberships(tx *gorm.DB) (map[int]map[string]bool, bool, error) {
	if tx == nil || !tx.Migrator().HasTable(&model.QuotaAllocation{}) ||
		!tx.Migrator().HasTable(&model.Quota{}) ||
		!tx.Migrator().HasTable(&model.AccountInbound{}) ||
		!tx.Migrator().HasTable(&model.Account{}) {
		return nil, false, nil
	}
	nowUnix := time.Now().Unix()
	var suspendedAllocations []model.QuotaAllocation
	if err := tx.Where("state IN ? OR (state = ? AND assigned_bytes > 0 AND assigned_bytes - consumed_bytes - reserved_bytes <= 0)", []string{database.QuotaAllocationPeriodSuspended, model.QuotaAllocationExhausted}, model.QuotaAllocationActive).
		Order("account_id ASC, quota_id ASC, id ASC").Find(&suspendedAllocations).Error; err != nil {
		return nil, false, err
	}

	candidateAccounts := make(map[int]bool)
	quotaIDsSet := make(map[int]bool)
	for _, allocation := range suspendedAllocations {
		if allocation.AccountID <= 0 || allocation.QuotaID <= 0 {
			return nil, false, fmt.Errorf("suspended quota allocation %d has incomplete account/quota identity", allocation.Id)
		}
		candidateAccounts[allocation.AccountID] = true
		quotaIDsSet[allocation.QuotaID] = true
	}

	accountIDs := make([]int, 0, len(candidateAccounts))
	for id := range candidateAccounts {
		accountIDs = append(accountIDs, id)
	}
	sort.Ints(accountIDs)

	// Fetch all possible overlapping active entitlements in one query. A shared
	// exhausted quota can cover many groups, and doing a query per membership on
	// every traffic tick would turn enforcement into an N+1 panel-wide scan.
	var activeAllocations []model.QuotaAllocation
	if len(accountIDs) > 0 {
		if err := tx.Where("account_id IN ? AND state = ? AND (expires_at = 0 OR expires_at > ?) AND (assigned_bytes = 0 OR (assigned_bytes > 0 AND assigned_bytes - consumed_bytes - reserved_bytes > 0))",
			accountIDs, model.QuotaAllocationActive, nowUnix).
			Order("account_id ASC, quota_id ASC, id ASC").Find(&activeAllocations).Error; err != nil {
			return nil, false, err
		}
		for _, allocation := range activeAllocations {
			quotaIDsSet[allocation.QuotaID] = true
		}
	}

	quotaIDs := make([]int, 0, len(quotaIDsSet))
	for id := range quotaIDsSet {
		quotaIDs = append(quotaIDs, id)
	}
	sort.Ints(quotaIDs)

	quotaByID := make(map[int]model.Quota, len(quotaIDs))
	if len(quotaIDs) > 0 {
		var quotas []model.Quota
		if err := tx.Where("id IN ?", quotaIDs).Find(&quotas).Error; err != nil {
			return nil, false, err
		}
		for _, quota := range quotas {
			quotaByID[quota.Id] = quota
		}
	}
	scopeByQuota := make(map[int][]int)
	if len(quotaIDs) > 0 && tx.Migrator().HasTable(&model.QuotaGroupScope{}) {
		var scopes []model.QuotaGroupScope
		if err := tx.Where("quota_id IN ?", quotaIDs).Order("quota_id ASC, group_id ASC").Find(&scopes).Error; err != nil {
			return nil, false, err
		}
		for _, scope := range scopes {
			if scope.GroupID > 0 {
				scopeByQuota[scope.QuotaID] = append(scopeByQuota[scope.QuotaID], scope.GroupID)
			}
		}
	}
	accountByID := make(map[int]model.Account, len(accountIDs))
	if len(accountIDs) > 0 {
		var accounts []model.Account
		if err := tx.Where("id IN ?", accountIDs).Find(&accounts).Error; err != nil {
			return nil, false, err
		}
		for _, account := range accounts {
			accountByID[account.Id] = account
		}
	}

	// QuotaGroupScope describes where a quota may be used, not every group
	// an account belongs to. Project only onto actual account/inbound rows.
	var memberships []model.AccountInbound
	membershipQuery := tx
	if len(accountIDs) > 0 {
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
	groupIDsFor := func(accountID int, allocation model.QuotaAllocation) ([]int, error) {
		quota, ok := quotaByID[allocation.QuotaID]
		if !ok {
			return nil, fmt.Errorf("quota allocation %d references missing quota %d", allocation.Id, allocation.QuotaID)
		}
		groups := scopeByQuota[quota.Id]
		if len(groups) == 0 {
			groupID := quota.GroupID
			if groupID <= 0 {
				groupID = allocation.GroupID
			}
			if groupID <= 0 {
				return nil, fmt.Errorf("quota allocation %d has no resolvable group scope", allocation.Id)
			}
			groups = []int{groupID}
		}
		actual := make([]int, 0, len(groups))
		for _, groupID := range groups {
			if membershipExists[quotaPeriodMembershipKey{accountID: accountID, inboundID: groupID}] {
				actual = append(actual, groupID)
			}
		}
		return actual, nil
	}

	activeByMembership := make(map[quotaPeriodMembershipKey]bool)
	for _, allocation := range activeAllocations {
		quota, ok := quotaByID[allocation.QuotaID]
		if !ok || quota.State != model.QuotaStateActive {
			continue
		}
		groups, err := groupIDsFor(allocation.AccountID, allocation)
		if err != nil {
			return nil, false, err
		}
		for _, groupID := range groups {
			activeByMembership[quotaPeriodMembershipKey{accountID: allocation.AccountID, inboundID: groupID}] = true
		}
	}

	desired := make(map[quotaPeriodMembershipKey]string)
	for _, allocation := range suspendedAllocations {
		account, ok := accountByID[allocation.AccountID]
		if !ok {
			return nil, false, fmt.Errorf("suspended quota allocation %d references missing account %d", allocation.Id, allocation.AccountID)
		}
		email := strings.ToLower(strings.TrimSpace(account.Email))
		if email == "" {
			return nil, false, fmt.Errorf("suspended quota allocation %d has an empty account email", allocation.Id)
		}
		groups, err := groupIDsFor(allocation.AccountID, allocation)
		if err != nil {
			return nil, false, err
		}
		for _, groupID := range groups {
			key := quotaPeriodMembershipKey{accountID: account.Id, inboundID: groupID}
			if !activeByMembership[key] {
				desired[key] = email
			}
		}
	}

	suspendedByInbound := make(map[int]map[string]bool)
	for key, email := range desired {
		if suspendedByInbound[key.inboundID] == nil {
			suspendedByInbound[key.inboundID] = make(map[string]bool)
		}
		suspendedByInbound[key.inboundID][email] = true
	}

	// Reconcile the previously loaded memberships for candidate accounts and
	// clear stale quota gates after a period rollover or successful renewal.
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

	changedAccountIDs := make([]int, 0, len(changedAccounts))
	for accountID := range changedAccounts {
		changedAccountIDs = append(changedAccountIDs, accountID)
	}
	sort.Ints(changedAccountIDs)
	for _, accountID := range changedAccountIDs {
		if _, err := s.ProjectAccount(tx, accountID); err != nil {
			return nil, false, fmt.Errorf("project quota suspension for account %d: %w", accountID, err)
		}
	}
	return suspendedByInbound, changed, nil
}
