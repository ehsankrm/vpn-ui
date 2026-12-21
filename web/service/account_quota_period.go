package service

import (
	"fmt"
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

type quotaPeriodMembershipCandidate struct {
	AccountID int
	GroupID   int
	Email     string
}

// ReconcileQuotaPeriodMemberships projects period-limit suspension onto the
// exact account/inbound membership. A quota's GroupID is the inbound ID; the
// same account may therefore remain enabled on another group with an active
// allocation. QuotaSuspended is kept separate from AccountInbound.Enable so a
// period rollover can never undo an operator's manual disable.
func (s *AccountService) ReconcileQuotaPeriodMemberships(tx *gorm.DB) (map[int]map[string]bool, bool, error) {
	if tx == nil || !tx.Migrator().HasTable(&model.QuotaAllocation{}) ||
		!tx.Migrator().HasTable(&model.Quota{}) ||
		!tx.Migrator().HasTable(&model.AccountInbound{}) ||
		!tx.Migrator().HasTable(&model.Account{}) {
		return nil, false, nil
	}

	active := tx.Table("quota_allocations AS active_allocations").
		Select("1").
		Where("active_allocations.account_id = suspended_allocations.account_id").
		Where("active_allocations.group_id = suspended_allocations.group_id").
		Where("active_allocations.state = ?", model.QuotaAllocationActive).
		Where("EXISTS (?)", tx.Model(&model.Quota{}).Select("1").
			Where("id = active_allocations.quota_id").
			Where("state = ?", model.QuotaStateActive)).
		Where("(active_allocations.expires_at = 0 OR active_allocations.expires_at > ?)", time.Now().Unix())

	var candidates []quotaPeriodMembershipCandidate
	if err := tx.Table("quota_allocations AS suspended_allocations").
		Select("suspended_allocations.account_id, suspended_allocations.group_id, COALESCE(accounts.email, '') AS email").
		Joins("LEFT JOIN accounts ON accounts.id = suspended_allocations.account_id").
		Where("suspended_allocations.state = ?", database.QuotaAllocationPeriodSuspended).
		Where("suspended_allocations.account_id > 0").
		Where("NOT EXISTS (?)", active).
		Group("suspended_allocations.account_id, suspended_allocations.group_id").
		Order("suspended_allocations.account_id, suspended_allocations.group_id").
		Scan(&candidates).Error; err != nil {
		return nil, false, err
	}

	desired := make(map[quotaPeriodMembershipKey]string, len(candidates))
	suspendedByInbound := make(map[int]map[string]bool)
	candidateAccounts := make(map[int]bool, len(candidates))
	for _, candidate := range candidates {
		email := strings.ToLower(strings.TrimSpace(candidate.Email))
		if candidate.AccountID <= 0 || candidate.GroupID <= 0 || email == "" {
			return nil, false, fmt.Errorf(
				"period-suspended allocation cannot be mapped to an account/inbound membership: account=%d group=%d email=%q",
				candidate.AccountID, candidate.GroupID, candidate.Email,
			)
		}
		key := quotaPeriodMembershipKey{accountID: candidate.AccountID, inboundID: candidate.GroupID}
		desired[key] = email
		candidateAccounts[candidate.AccountID] = true
		if suspendedByInbound[candidate.GroupID] == nil {
			suspendedByInbound[candidate.GroupID] = make(map[string]bool)
		}
		suspendedByInbound[candidate.GroupID][email] = true
	}

	// Reconcile only memberships for affected accounts plus previously suspended
	// rows that may need clearing after a rollover. Scanning every AccountInbound
	// on every traffic tick makes this maintenance path scale with the whole panel.
	var memberships []model.AccountInbound
	membershipQuery := tx
	if len(candidateAccounts) > 0 {
		accountIDs := make([]int, 0, len(candidateAccounts))
		for accountID := range candidateAccounts {
			accountIDs = append(accountIDs, accountID)
		}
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
			return nil, false, fmt.Errorf("period-suspended allocation has no account/inbound membership: account=%d group=%d", key.accountID, key.inboundID)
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
	for _, accountID := range accountIDs {
		if _, err := s.ProjectAccount(tx, accountID); err != nil {
			return nil, false, fmt.Errorf("project quota period suspension for account %d: %w", accountID, err)
		}
	}
	return suspendedByInbound, changed, nil
}
