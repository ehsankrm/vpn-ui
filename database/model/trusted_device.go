package model

// TrustedDevice is scoped to one panel account and browser profile.
// ID is the digest of the random browser token.
type TrustedDevice struct {
	ID         string `gorm:"primaryKey" json:"id"`
	UserID     int    `gorm:"not null;index" json:"userId"`
	Browser    string `json:"browser"`
	FirstSeen  int64  `json:"firstSeen"`
	TrustedAt  int64  `json:"trustedAt"`
	ExpiresAt  int64  `json:"expiresAt"`
	LastActive int64  `json:"lastActive"`
	PINHash    []byte `json:"-"`
	Locked     bool   `json:"locked"`
	Revoked    bool   `json:"revoked"`
	Failures   int    `json:"-"`
	RetryAt    int64  `json:"-"`
}

type TrustedDevicePolicy struct {
	ID          int  `gorm:"primaryKey" json:"-"`
	Enabled     bool `json:"enabled"`
	Days        int  `json:"days"`
	AllowNoIdle bool `json:"allowNoIdle"`
	MinSeconds  int  `json:"minSeconds"`
	MaxSeconds  int  `json:"maxSeconds"`
}

type TrustedDevicePreference struct {
	UserID      int  `gorm:"primaryKey;autoIncrement:false" json:"-"`
	IdleOff     bool `json:"idleOff"`
	IdleSeconds int  `json:"idleSeconds"`
}

// QuotaDashboardPreference controls which quota dashboard sections an account may
// view. It is presentation-only: it never changes quota policy, accounting or RBAC.
type QuotaDashboardPreference struct {
	UserID         int  `gorm:"primaryKey;autoIncrement:false" json:"userId"`
	Summary        bool `gorm:"not null;default:true" json:"summary"`
	Consumption    bool `gorm:"not null;default:true" json:"consumption"`
	ClientCapacity bool `gorm:"not null;default:true" json:"clientCapacity"`
	LimitsSpeed    bool `gorm:"not null;default:true" json:"limitsSpeed"`
	History       bool `gorm:"not null;default:true" json:"history"`
	AutoRenew     bool `gorm:"not null;default:true" json:"autoRenew"`
}
