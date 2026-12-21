package database

import (
	"errors"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var (
	ErrRadiusQuotaAttributionInput     = errors.New("radius quota attribution: invalid input")
	ErrRadiusQuotaAttributionAmbiguous = errors.New("radius quota attribution: account identity is ambiguous")
)

// RadiusQuotaCandidate is a read-only candidate mapping from the canonical Account
// email resolved during RADIUS authentication and its exact group to an allocation. It does
// not decide which of several quotas should consume traffic.
type RadiusQuotaCandidate struct {
	AllocationID    int    `json:"allocationId" gorm:"column:allocation_id"`
	AccountID       int    `json:"accountId" gorm:"column:account_id"`
	AccountEmail    string `json:"accountEmail" gorm:"column:account_email"`
	QuotaID         int    `json:"quotaId" gorm:"column:quota_id"`
	OwnerUserID     int    `json:"ownerUserId" gorm:"column:owner_user_id"`
	GroupID         int    `json:"groupId" gorm:"column:group_id"`
	Priority        int    `json:"priority" gorm:"column:priority"`
	AssignedBytes   int64  `json:"assignedBytes" gorm:"column:assigned_bytes"`
	ReservedBytes   int64  `json:"reservedBytes" gorm:"column:reserved_bytes"`
	ConsumedBytes   int64  `json:"consumedBytes" gorm:"column:consumed_bytes"`
	AllocationState string `json:"allocationState" gorm:"column:allocation_state"`
	QuotaState      string `json:"quotaState" gorm:"column:quota_state"`
	ExpiresAt       int64  `json:"expiresAt" gorm:"column:expires_at"`
}

// ListRadiusQuotaCandidates resolves the authenticated client email to the
// canonical accounts.id, then lists every active allocation whose quota includes the exact group.
// AccountEmail is a display/cache field; it is deliberately not used as the join
// key. Multiple matching quotas are returned rather than silently selecting one.
// Candidates are ordered by quota creation time (oldest first), then quota ID. This is the deterministic same-group fallback order; allocation priority is metadata only.
func ListRadiusQuotaCandidates(db *gorm.DB, accountEmail string, groupID int, now time.Time) ([]RadiusQuotaCandidate, error) {
	accountEmail = strings.TrimSpace(accountEmail)
	if db == nil || accountEmail == "" || groupID <= 0 {
		return nil, ErrRadiusQuotaAttributionInput
	}
	if now.IsZero() {
		now = time.Now()
	}

	var accounts []model.Account
	if err := db.Where("LOWER(TRIM(email)) = LOWER(TRIM(?))", accountEmail).Limit(2).Find(&accounts).Error; err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, nil
	}
	if len(accounts) != 1 {
		return nil, ErrRadiusQuotaAttributionAmbiguous
	}

	allocationSchema := &gorm.Statement{DB: db}
	if err := allocationSchema.Parse(&model.QuotaAllocation{}); err != nil {
		return nil, err
	}
	quotaSchema := &gorm.Statement{DB: db}
	if err := quotaSchema.Parse(&model.Quota{}); err != nil {
		return nil, err
	}

	var candidates []RadiusQuotaCandidate
	err := db.Table(allocationSchema.Schema.Table+" AS allocation").
		Select(`allocation.id AS allocation_id,
			allocation.account_id AS account_id,
			allocation.quota_id AS quota_id,
			quota.owner_user_id AS owner_user_id,
			? AS group_id,
			allocation.priority AS priority,
			allocation.assigned_bytes AS assigned_bytes,
			allocation.reserved_bytes AS reserved_bytes,
			allocation.consumed_bytes AS consumed_bytes,
			allocation.state AS allocation_state,
			quota.state AS quota_state,
			allocation.expires_at AS expires_at`, groupID).
		Joins("JOIN "+quotaSchema.Schema.Table+" AS quota ON quota.id = allocation.quota_id").
		Where("allocation.account_id = ?", accounts[0].Id).
		Where("(EXISTS (SELECT 1 FROM quota_group_scopes qgs WHERE qgs.quota_id = quota.id) OR allocation.group_id IN (?, 0))", groupID).
		Where("(EXISTS (SELECT 1 FROM quota_group_scopes qgs WHERE qgs.quota_id = quota.id AND qgs.group_id = ?) OR (NOT EXISTS (SELECT 1 FROM quota_group_scopes qgs WHERE qgs.quota_id = quota.id) AND quota.group_id = ?))", groupID, groupID).
		Where("allocation.state = ? AND quota.state = ?", "active", "active").
		Where("(allocation.expires_at = 0 OR allocation.expires_at > ?)", now.Unix()).
		Order("quota.created_at ASC").Order("quota.id ASC").
		Scan(&candidates).Error
	if err != nil {
		return nil, err
	}
	for i := range candidates {
		candidates[i].AccountEmail = accounts[0].Email
	}
	return candidates, nil
}
