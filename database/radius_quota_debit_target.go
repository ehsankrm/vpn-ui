package database

import (
	"errors"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var (
	ErrRadiusQuotaDebitTargetInput        = errors.New("radius quota debit target: invalid input")
	ErrRadiusQuotaDebitTargetUnavailable  = errors.New("radius quota debit target: allocation or credit lot unavailable")
	ErrRadiusQuotaDebitTargetInsufficient = errors.New("radius quota debit target: insufficient available bytes")
)

// RadiusQuotaDebitTarget is a read-only, exact-ID preflight result. It never
// chooses an allocation or lot and never reserves or consumes bytes.
type RadiusQuotaDebitTarget struct {
	AllocationID             int
	AccountID                int
	QuotaID                  int
	OwnerUserID              int
	GroupID                  int
	AllocationAvailableBytes int64
	CreditLotID              int
	CreditLotAvailableBytes  int64
}

// InspectRadiusQuotaDebitTarget verifies one explicitly selected allocation and
// one explicitly selected credit lot. It is not a reservation: callers must
// repeat these checks inside the eventual debit transaction to prevent races.
func InspectRadiusQuotaDebitTarget(db *gorm.DB, allocationID, accountID, groupID, creditLotID int, bytes int64, now time.Time) (RadiusQuotaDebitTarget, error) {
	if db == nil || allocationID <= 0 || accountID <= 0 || groupID <= 0 || creditLotID <= 0 || bytes <= 0 {
		return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetInput
	}
	if now.IsZero() {
		now = time.Now()
	}

	var allocation model.QuotaAllocation
	if err := db.Where("id = ?", allocationID).First(&allocation).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetUnavailable
		}
		return RadiusQuotaDebitTarget{}, err
	}
	if allocation.AccountID != accountID || allocation.State != "active" ||
		(allocation.ExpiresAt != 0 && allocation.ExpiresAt <= now.Unix()) {
		return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetUnavailable
	}

	var quota model.Quota
	if err := db.Where("id = ?", allocation.QuotaID).First(&quota).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetUnavailable
		}
		return RadiusQuotaDebitTarget{}, err
	}
	if quota.OwnerUserID <= 0 || quota.State != "active" {
		return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetUnavailable
	}
	var scopeCount int64
	if err := db.Model(&model.QuotaGroupScope{}).Where("quota_id = ?", quota.Id).Count(&scopeCount).Error; err != nil {
		return RadiusQuotaDebitTarget{}, err
	}
	if scopeCount > 0 {
		var matchingScope int64
		if err := db.Model(&model.QuotaGroupScope{}).Where("quota_id = ? AND group_id = ?", quota.Id, groupID).Count(&matchingScope).Error; err != nil {
			return RadiusQuotaDebitTarget{}, err
		}
		if matchingScope == 0 {
			return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetUnavailable
		}
	} else if quota.GroupID != groupID || (allocation.GroupID != 0 && allocation.GroupID != groupID) {
		// Without explicit multi-group scope, both the quota and its legacy
		// allocation anchor must match the requested group.
		return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetUnavailable
	}

	allocationAvailable := allocation.AssignedBytes - allocation.ReservedBytes - allocation.ConsumedBytes
	if allocation.AssignedBytes < 0 || allocation.ReservedBytes < 0 || allocation.ConsumedBytes < 0 || allocationAvailable < bytes {
		return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetInsufficient
	}

	var lot model.QuotaCreditLot
	if err := db.Where("id = ?", creditLotID).First(&lot).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetUnavailable
		}
		return RadiusQuotaDebitTarget{}, err
	}
	if lot.QuotaID != quota.Id || lot.OwnerUserID != quota.OwnerUserID ||
		lot.State != "available" || (lot.ExpiresAt != 0 && lot.ExpiresAt <= now.Unix()) {
		return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetUnavailable
	}
	// A debit must fail closed if any persisted lot projection is negative.
	// We intentionally do not require the sum of projections to equal GrantedBytes
	// here: older transfer/reconciliation paths may leave historical grant totals
	// that need a dedicated migration/rebuild contract before enforcing that invariant.
	if lot.GrantedBytes < 0 || lot.AvailableBytes < 0 || lot.ReservedBytes < 0 ||
		lot.ConsumedBytes < 0 || lot.RevokedBytes < 0 {
		return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetUnavailable
	}
	if lot.AvailableBytes < bytes {
		return RadiusQuotaDebitTarget{}, ErrRadiusQuotaDebitTargetInsufficient
	}

	return RadiusQuotaDebitTarget{
		AllocationID: allocation.Id, AccountID: allocation.AccountID,
		QuotaID: quota.Id, OwnerUserID: quota.OwnerUserID, GroupID: groupID,
		AllocationAvailableBytes: allocationAvailable,
		CreditLotID:              lot.Id, CreditLotAvailableBytes: lot.AvailableBytes,
	}, nil
}
