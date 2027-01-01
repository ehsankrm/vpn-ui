package model

import "time"

const (
	// BytesPerGiB is the exact binary gigabyte used for all integer wallet billing math.
	BytesPerGiB int64 = 1073741824

	// WalletCreditBatch states.
	WalletBatchStateActive    = "active"
	WalletBatchStateQueued    = "queued"
	WalletBatchStateExhausted = "exhausted"
	WalletBatchStateExpired   = "expired"
	WalletBatchStateCancelled = "cancelled"

	// WalletLedger event types (append-only).
	WalletLedgerTopup          = "wallet_topup"
	WalletLedgerBatchQueued    = "wallet_batch_queued"
	WalletLedgerBatchActivated = "wallet_batch_activated"
	WalletLedgerBatchCancelled = "wallet_batch_cancelled"
	WalletLedgerHold           = "wallet_hold"
	WalletLedgerSettle         = "wallet_settle"
	WalletLedgerHoldRefund     = "wallet_hold_refund"
	WalletLedgerHoldRelease    = "wallet_hold_release"
	WalletLedgerExpire         = "wallet_expire"
	WalletLedgerAdjustment     = "wallet_adjustment"
	WalletLedgerTransferOut    = "wallet_transfer_out"
	WalletLedgerTransferIn     = "wallet_transfer_in"

	// TrashKindSubReseller is the PanelTrash.Kind for soft-deleted sub-resellers.
	TrashKindSubReseller = "sub_reseller"

	// WalletTopupRequest states.
	WalletTopupStatePending  = "pending"
	WalletTopupStateApproved = "approved"
	WalletTopupStateRejected = "rejected"

	// WalletAccountHold states.
	WalletHoldStateActive   = "active"
	WalletHoldStateReleased = "released"
)

// GroupTier defines a pricing & policy tier shared by multiple ClientGroups (N:1).
// All monetary fields are int64 (never float).
type GroupTier struct {
	ID              int       `gorm:"primaryKey;autoIncrement" json:"id"`
	Name            string    `gorm:"size:64;not null" json:"name"`
	BadgeKey        string    `gorm:"size:24;not null;default:'custom'" json:"badgeKey"` // gold|silver|bronze|eco|custom
	ColorHex        string    `gorm:"size:16;not null;default:'#3ad3ba'" json:"colorHex"`
	SortOrder       int       `gorm:"not null;default:0;index" json:"sortOrder"`
	Enabled         bool      `gorm:"not null;default:true;index" json:"enabled"`
	PricePerGiB     int64     `gorm:"column:price_per_gib;not null;default:0" json:"pricePerGib"`
	Currency        string    `gorm:"size:16;not null;default:'IRT'" json:"currency"`
	MaxDownloadKbps int64     `gorm:"not null;default:0" json:"maxDownloadKbps"` // 0 = unlimited
	MaxUploadKbps   int64     `gorm:"not null;default:0" json:"maxUploadKbps"`   // 0 = unlimited
	MaxClients      int       `gorm:"not null;default:0" json:"maxClients"`      // 0 = unlimited
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

func (GroupTier) TableName() string {
	return "group_tiers"
}

// OwnerTierPrice stores an optional per-owner (admin, reseller, or sub-reseller)
// price-per-GiB override for a GroupTier. When absent, GroupTier.PricePerGiB applies.
type OwnerTierPrice struct {
	ID          int       `gorm:"primaryKey;autoIncrement" json:"id"`
	OwnerUserID int       `gorm:"not null;uniqueIndex:ux_owner_tier_price,priority:1;index" json:"ownerUserId"`
	TierID      int       `gorm:"not null;uniqueIndex:ux_owner_tier_price,priority:2;index" json:"tierId"`
	PricePerGiB int64     `gorm:"column:price_per_gib;not null;default:0" json:"pricePerGib"`
	SetByUserID int       `gorm:"not null;default:0" json:"setByUserId"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

func (OwnerTierPrice) TableName() string {
	return "owner_tier_prices"
}

// ResellerTierPrice stores a delegated reseller's default selling price and optional
// caps for a GroupTier offered to their own sub-resellers.
// It NEVER overrides the reseller's own upstream wholesale cost (which comes from
// OwnerTierPrice for resellerUserID, or their parent's ResellerTierPrice, or GroupTier.PricePerGiB).
type ResellerTierPrice struct {
	ID              int       `gorm:"primaryKey;autoIncrement" json:"id"`
	ResellerUserID  int       `gorm:"not null;uniqueIndex:ux_reseller_tier_price,priority:1;index" json:"resellerUserId"`
	TierID          int       `gorm:"not null;uniqueIndex:ux_reseller_tier_price,priority:2;index" json:"tierId"`
	PricePerGiB     int64     `gorm:"column:price_per_gib;not null;default:0" json:"pricePerGib"`
	MaxDownloadKbps int64     `gorm:"not null;default:0" json:"maxDownloadKbps"`
	MaxUploadKbps   int64     `gorm:"not null;default:0" json:"maxUploadKbps"`
	MaxClients      int       `gorm:"not null;default:0" json:"maxClients"`
	GroupIDsJSON    string    `gorm:"type:text;not null;default:'[]'" json:"groupIdsJson"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

func (ResellerTierPrice) TableName() string {
	return "reseller_tier_prices"
}

// OwnerWallet stores integer wallet balances, spend/client caps, and sub-reseller tree policy per Admin/Reseller.
type OwnerWallet struct {
	ID                  int       `gorm:"primaryKey;autoIncrement" json:"id"`
	OwnerUserID         int       `gorm:"not null;uniqueIndex" json:"ownerUserId"`
	ParentUserID        int       `gorm:"not null;default:0;index" json:"parentUserId"`
	ResellerDepth       int       `gorm:"not null;default:0" json:"resellerDepth"`
	CanCreateResellers  bool      `gorm:"not null;default:false" json:"canCreateResellers"`
	MaxSubResellers     int       `gorm:"not null;default:0" json:"maxSubResellers"`     // 0 = unlimited
	MaxResellerDepth    int       `gorm:"not null;default:1" json:"maxResellerDepth"`    // max depth below root
	MaxDownloadKbps     int64     `gorm:"not null;default:0" json:"maxDownloadKbps"`     // 0 = unlimited
	MaxUploadKbps       int64     `gorm:"not null;default:0" json:"maxUploadKbps"`       // 0 = unlimited
	AllowedGroupIDsJSON string    `gorm:"type:text;not null;default:'[]'" json:"allowedGroupIdsJson"`
	AvailableBalance    int64     `gorm:"not null;default:0" json:"availableBalance"`
	HeldBalance         int64     `gorm:"not null;default:0" json:"heldBalance"`
	TotalSpent          int64     `gorm:"not null;default:0" json:"totalSpent"`
	TotalHoldRefunded   int64     `gorm:"not null;default:0" json:"totalHoldRefunded"`
	Currency            string    `gorm:"size:16;not null;default:'IRT'" json:"currency"`
	MaxClients          int       `gorm:"not null;default:0" json:"maxClients"`      // 0 = unlimited
	DailySpendCap       int64     `gorm:"not null;default:0" json:"dailySpendCap"`   // 0 = unlimited
	MonthlySpendCap     int64     `gorm:"not null;default:0" json:"monthlySpendCap"` // 0 = unlimited
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

func (OwnerWallet) TableName() string {
	return "owner_wallets"
}

// ResellerAuditEvent records an immutable Activity/Audit trail entry for all sub-reseller lifecycle operations.
type ResellerAuditEvent struct {
	ID           int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	ActorUserID  int       `gorm:"not null;index" json:"actorUserId"`
	ParentUserID int       `gorm:"not null;index" json:"parentUserId"`
	TargetUserID int       `gorm:"not null;index" json:"targetUserId"`
	EventType    string    `gorm:"size:32;not null;index" json:"eventType"` // created|updated|transfer|suspended|trashed|restored|purged
	Amount       int64     `json:"amount,omitempty"`
	DetailsJSON  string    `gorm:"type:text" json:"detailsJson,omitempty"`
	CreatedAt    time.Time `gorm:"index" json:"createdAt"`
}

func (ResellerAuditEvent) TableName() string {
	return "reseller_audit_events"
}

// WalletCreditBatch tracks expiring credit batches and queued Auto-Renewal batches.
// Queued batches compute expires_at at activation time (now + duration_days), NOT at queue time.
type WalletCreditBatch struct {
	ID              int        `gorm:"primaryKey;autoIncrement" json:"id"`
	OwnerUserID     int        `gorm:"not null;index:idx_wcb_owner_state,priority:1" json:"ownerUserId"`
	Amount          int64      `gorm:"not null" json:"amount"`
	RemainingAmount int64      `gorm:"not null" json:"remainingAmount"`
	DurationDays    int        `gorm:"not null;default:0" json:"durationDays"` // 0 = unlimited
	State           string     `gorm:"size:24;not null;default:'active';index:idx_wcb_owner_state,priority:2" json:"state"`
	ActivatedAt     *time.Time `json:"activatedAt,omitempty"`
	ExpiresAt       *time.Time `gorm:"index" json:"expiresAt,omitempty"`
	Priority        int        `gorm:"not null;default:0;index" json:"priority"`
	Note            string     `gorm:"size:512" json:"note"`
	CreatedBy       int        `gorm:"not null;default:0" json:"createdBy"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

func (WalletCreditBatch) TableName() string {
	return "wallet_credit_batches"
}

// WalletLedger is an immutable append-only financial journal with price snapshots and integer remainder carry.
type WalletLedger struct {
	ID             int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	IdempotencyKey string    `gorm:"size:128;not null;uniqueIndex" json:"idempotencyKey"`
	OwnerUserID    int       `gorm:"not null;index:idx_wl_owner_created,priority:1" json:"ownerUserId"`
	EventType      string    `gorm:"size:40;not null;index" json:"eventType"`
	Amount         int64     `gorm:"not null" json:"amount"`
	BalanceAfter   int64     `gorm:"not null" json:"balanceAfter"`
	HeldAfter      int64     `gorm:"not null" json:"heldAfter"`
	AccountID      int       `gorm:"index" json:"accountId,omitempty"`
	GroupID        int       `gorm:"index" json:"groupId,omitempty"`
	TierID         int       `gorm:"index" json:"tierId,omitempty"`
	BatchID        int       `gorm:"index" json:"batchId,omitempty"`
	BytesDelta     int64     `json:"bytesDelta,omitempty"`
	HoldPriceGiB   int64     `gorm:"column:hold_price_per_gib" json:"holdPricePerGib,omitempty"`
	TierPriceGiB   int64     `gorm:"column:tier_price_per_gib" json:"tierPricePerGib,omitempty"`
	TierPricesJSON string    `gorm:"type:text" json:"tierPricesJson,omitempty"`
	Remainder      int64     `json:"remainder,omitempty"`
	ActorUserID    int       `gorm:"not null;default:0" json:"actorUserId"`
	Note           string    `gorm:"size:512" json:"note"`
	CreatedAt      time.Time `gorm:"index:idx_wl_owner_created,priority:2" json:"createdAt"`
}

func (WalletLedger) TableName() string {
	return "wallet_ledgers"
}

// WalletTopupRequest allows a reseller/admin to request wallet credit for 1-click Super Admin approval.
type WalletTopupRequest struct {
	ID           int        `gorm:"primaryKey;autoIncrement" json:"id"`
	OwnerUserID  int        `gorm:"not null;index" json:"ownerUserId"`
	Amount       int64      `gorm:"not null" json:"amount"`
	DurationDays int        `gorm:"not null;default:0" json:"durationDays"`
	TrackingCode string     `gorm:"size:128" json:"trackingCode"`
	Note         string     `gorm:"size:512" json:"note"`
	ReceiptName  string     `gorm:"size:255" json:"receiptName,omitempty"`
	ReceiptData  string     `gorm:"type:text" json:"receiptData,omitempty"`
	State        string     `gorm:"size:24;not null;default:'pending';index" json:"state"` // pending|approved|rejected
	ApprovedMode string     `gorm:"size:16" json:"approvedMode,omitempty"`                // active|queued
	BatchID      int        `json:"batchId,omitempty"`
	ReviewedBy   int        `json:"reviewedBy,omitempty"`
	ReviewedAt   *time.Time `json:"reviewedAt,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
}

func (WalletTopupRequest) TableName() string {
	return "wallet_topup_requests"
}

// WalletAccountHold stores the immutable allocation-time price snapshot and exact remainder carry
// for an account billed under tiered group wallet billing.
type WalletAccountHold struct {
	ID                 int       `gorm:"primaryKey;autoIncrement" json:"id"`
	AccountID          int       `gorm:"not null;uniqueIndex" json:"accountId"`
	OwnerUserID        int       `gorm:"not null;index" json:"ownerUserId"`
	HoldPricePerGiB    int64     `gorm:"column:hold_price_per_gib;not null;default:0" json:"holdPricePerGib"`
	TierPricesJSON     string    `gorm:"type:text;not null;default:'{}'" json:"tierPricesJson"`
	AllocatedBytes     int64     `gorm:"not null;default:0" json:"allocatedBytes"`
	ConsumedBytes      int64     `gorm:"not null;default:0" json:"consumedBytes"`
	HeldAmount         int64     `gorm:"not null;default:0" json:"heldAmount"`
	SettledAmount      int64     `gorm:"not null;default:0" json:"settledAmount"`
	RefundedAmount     int64     `gorm:"not null;default:0" json:"refundedAmount"`
	ReleasedAmount     int64     `gorm:"not null;default:0" json:"releasedAmount"`
	HoldRemainder      int64     `gorm:"not null;default:0" json:"holdRemainder"`
	SettleRemainder    int64     `gorm:"not null;default:0" json:"settleRemainder"`
	RefundRemainder    int64     `gorm:"not null;default:0" json:"refundRemainder"`
	MaxDownloadKbps    int64     `gorm:"not null;default:0" json:"maxDownloadKbps"`
	MaxUploadKbps      int64     `gorm:"not null;default:0" json:"maxUploadKbps"`
	PrimaryTierID      int       `gorm:"index" json:"primaryTierId"`
	State              string    `gorm:"size:24;not null;default:'active';index" json:"state"` // active|released
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

func (WalletAccountHold) TableName() string {
	return "wallet_account_holds"
}
