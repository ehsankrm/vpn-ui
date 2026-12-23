package model

import (
	"errors"

	"gorm.io/gorm"
)

// Persistence contracts only: no collector or financial business logic is activated here.
const (
	CollectorSourceActive              = "active"
	CollectorSourceDegraded            = "degraded"
	CollectorSourceBlocked             = "blocked"
	CollectorGenerationPreparing       = "preparing"
	CollectorGenerationReadyToActivate = "ready_to_activate"
	CollectorGenerationOpen            = "open"
	CollectorGenerationClosed          = "closed"
	CollectorGenerationLost            = "lost"
	CollectorBatchPending              = "pending"
	CollectorBatchApplied              = "applied"
	CollectorBatchFailed               = "failed"
	CollectorEventPending              = "pending"
	CollectorEventApplied              = "applied"
	CollectorEventReconciliation       = "reconciliation"
	QuotaStateActive                   = "active"
	QuotaStateSuspended                = "suspended"
	QuotaStateClosed                   = "closed"
	QuotaLotAvailable                  = "available"
	QuotaLotExhausted                  = "exhausted"
	QuotaLotRevoked                    = "revoked"
	QuotaAllocationActive              = "active"
	QuotaAllocationExhausted           = "exhausted"
	QuotaAllocationReleased            = "released"
	QuotaOperationPending              = "pending"
	QuotaOperationCompleted            = "completed"
	QuotaOperationFailed               = "failed"
	QuotaPendingOpen                   = "open"
	QuotaPendingResolved               = "resolved"
	QuotaPendingDismissed              = "dismissed"
)

// CollectorSource identifies one accounting source on one panel/node.
type CollectorSource struct {
	Id          int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceKey   string `json:"sourceKey" gorm:"not null;uniqueIndex:ux_collector_source_key"`
	SourceType  string `json:"sourceType" gorm:"not null;index:idx_collector_source_type_node,priority:1"`
	NodeID      int    `json:"nodeId" gorm:"not null;default:0;index:idx_collector_source_type_node,priority:2"`
	InstanceKey string `json:"instanceKey" gorm:"not null;default:''"`
	State       string `json:"state" gorm:"not null;default:active;index"`
	CreatedAt   int64  `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt   int64  `json:"updatedAt" gorm:"not null;default:0"`
}

// CollectorGeneration fences a process lifetime or recreated counter/rule.
type CollectorGeneration struct {
	Id              int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceID        int    `json:"sourceId" gorm:"not null;uniqueIndex:ux_collector_generation_key,priority:1;index"`
	GenerationKey   string `json:"generationKey" gorm:"not null;uniqueIndex:ux_collector_generation_key,priority:2"`
	ProcessIdentity string `json:"processIdentity" gorm:"not null;default:''"`
	// KernelBootID and RulesetIdentity fence volatile kernel state. Counter names
	// bind this generation to its two independent cumulative directions.
	KernelBootID       string `json:"kernelBootId" gorm:"not null;default:'';index"`
	RulesetIdentity    string `json:"rulesetIdentity" gorm:"not null;default:''"`
	UpCounterName      string `json:"upCounterName" gorm:"not null;default:''"`
	DownCounterName    string `json:"downCounterName" gorm:"not null;default:''"`
	BaselineUpBytes    int64  `json:"baselineUpBytes" gorm:"not null;default:0"`
	BaselineDownBytes  int64  `json:"baselineDownBytes" gorm:"not null;default:0"`
	BaselineCapturedAt int64  `json:"baselineCapturedAt" gorm:"not null;default:0"`
	StartedAt          int64  `json:"startedAt" gorm:"not null;default:0"`
	EndedAt            int64  `json:"endedAt" gorm:"not null;default:0"`
	State              string `json:"state" gorm:"not null;default:open;index"`
	CreatedAt          int64  `json:"createdAt" gorm:"not null;default:0"`
}

// CollectorBatch and all its journal rows/checkpoint updates must commit atomically.
type CollectorBatch struct {
	Id             int    `json:"id" gorm:"primaryKey;autoIncrement"`
	BatchKey       string `json:"batchKey" gorm:"not null;uniqueIndex"`
	SourceID       int    `json:"sourceId" gorm:"not null;index:idx_collector_batch_source_state,priority:1"`
	GenerationID   int    `json:"generationId" gorm:"not null;index"`
	StreamKey      string `json:"streamKey" gorm:"not null;default:''"`
	FirstSequence  int64  `json:"firstSequence" gorm:"not null;default:0"`
	LastSequence   int64  `json:"lastSequence" gorm:"not null;default:0"`
	CheckpointHash string `json:"checkpointHash" gorm:"not null;default:''"`
	// EffectsHash pins every persisted financial field for ACK-safe replay.
	EffectsHash string `json:"effectsHash" gorm:"not null;default:''"`
	EventCount  int    `json:"eventCount" gorm:"not null;default:0"`
	State       string `json:"state" gorm:"not null;default:pending;index:idx_collector_batch_source_state,priority:2"`
	CreatedAt   int64  `json:"createdAt" gorm:"not null;default:0"`
	AppliedAt   int64  `json:"appliedAt" gorm:"not null;default:0"`
}

// CollectorJournal stores source facts before financial interpretation. Sequence is
// monotonic within StreamKey and GenerationID; ClientIdentity may be unresolved.
type CollectorJournal struct {
	Id             int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceID       int    `json:"sourceId" gorm:"not null;uniqueIndex:ux_collector_event_key,priority:1;uniqueIndex:ux_collector_event_sequence,priority:1;index"`
	GenerationID   int    `json:"generationId" gorm:"not null;uniqueIndex:ux_collector_event_key,priority:2;uniqueIndex:ux_collector_event_sequence,priority:2;index"`
	EventKey       string `json:"eventKey" gorm:"not null;uniqueIndex:ux_collector_event_key,priority:3"`
	StreamKey      string `json:"streamKey" gorm:"not null;default:'';uniqueIndex:ux_collector_event_sequence,priority:3"`
	Sequence       int64  `json:"sequence" gorm:"not null;uniqueIndex:ux_collector_event_sequence,priority:4"`
	BatchID        int    `json:"batchId" gorm:"not null;default:0;index"`
	ClientIdentity string `json:"clientIdentity" gorm:"not null;default:'';index"`
	GroupID        int    `json:"groupId" gorm:"not null;default:0;index"`
	Direction      string `json:"direction" gorm:"not null"`
	Bytes          int64  `json:"bytes" gorm:"not null"`
	ObservedAt     int64  `json:"observedAt" gorm:"not null;default:0;index"`
	ReceivedAt     int64  `json:"receivedAt" gorm:"not null;default:0"`
	PayloadHash    string `json:"payloadHash" gorm:"not null;default:''"`
	PayloadJSON    string `json:"payloadJson" gorm:"not null;default:''"`
	State          string `json:"state" gorm:"not null;default:pending;index"`
}

// CollectorCheckpoint stores the last durably accepted position/snapshot.
type CollectorCheckpoint struct {
	Id           int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceID     int    `json:"sourceId" gorm:"not null;uniqueIndex:ux_collector_checkpoint,priority:1"`
	GenerationID int    `json:"generationId" gorm:"not null;uniqueIndex:ux_collector_checkpoint,priority:2"`
	StreamKey    string `json:"streamKey" gorm:"not null;default:'';uniqueIndex:ux_collector_checkpoint,priority:3"`
	LastSequence int64  `json:"lastSequence" gorm:"not null;default:0"`
	SnapshotJSON string `json:"snapshotJson" gorm:"not null;default:''"`
	UpdatedAt    int64  `json:"updatedAt" gorm:"not null;default:0"`
}

// Quota is a named policy owned by an Admin or Reseller. GroupID and
// QuotaGroupScope contain Group IDs only; Inbound IDs are never quota scopes.
type Quota struct {
	Id          int    `json:"id" gorm:"primaryKey;autoIncrement"`
	OwnerUserID int    `json:"ownerUserId" gorm:"not null;uniqueIndex:ux_quota_owner_name,priority:1;index"`
	Name        string `json:"name" gorm:"not null;uniqueIndex:ux_quota_owner_name,priority:2"`
	GroupID     int    `json:"groupId" gorm:"not null;default:0;index"`
	// DefaultAllocationBytes is the default volume assigned to each account allocation.
	DefaultAllocationBytes       int64  `json:"defaultAllocationBytes" gorm:"not null;default:0"`
	MaxClients                   int    `json:"maxClients" gorm:"not null;default:0"`
	DailyLimitBytes              int64  `json:"dailyLimitBytes" gorm:"not null;default:0"`
	MonthlyLimitBytes            int64  `json:"monthlyLimitBytes" gorm:"not null;default:0"`
	YearlyLimitBytes             int64  `json:"yearlyLimitBytes" gorm:"not null;default:0"`
	SpeedLimitUpBytesPerSecond   int64  `json:"speedLimitUpBytesPerSecond" gorm:"not null;default:0"`
	SpeedLimitDownBytesPerSecond int64  `json:"speedLimitDownBytesPerSecond" gorm:"not null;default:0"`
	State                        string `json:"state" gorm:"not null;default:active;index"`
	CreatedBy                    int    `json:"createdBy" gorm:"not null;default:0;index"`
	CreatedAt                    int64  `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt                    int64  `json:"updatedAt" gorm:"not null;default:0"`
}

// TableName preserves the established singular table name used by existing databases.
func (Quota) TableName() string { return "quota" }


// QuotaGroupScope maps a quota to every group whose traffic may draw from it.
// An empty scope set preserves the legacy single GroupID field on Quota.
type QuotaGroupScope struct {
	Id        int   `json:"id" gorm:"primaryKey;autoIncrement"`
	QuotaID   int   `json:"quotaId" gorm:"not null;uniqueIndex:ux_quota_group_scope,priority:1;index"`
	GroupID   int   `json:"groupId" gorm:"not null;uniqueIndex:ux_quota_group_scope,priority:2;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
}

// QuotaCreditLot preserves grant provenance. Transfers create child lots; balance
// fields are projections updated in the same transaction as ledger entries.
type QuotaCreditLot struct {
	Id              int    `json:"id" gorm:"primaryKey;autoIncrement"`
	LotKey          string `json:"lotKey" gorm:"not null;uniqueIndex"`
	QuotaID         int    `json:"quotaId" gorm:"not null;index"`
	OwnerUserID     int    `json:"ownerUserId" gorm:"not null;index"`
	GrantedByUserID int    `json:"grantedByUserId" gorm:"not null;default:0;index"`
	ParentLotID     int    `json:"parentLotId" gorm:"not null;default:0;index"`
	OriginLotID     int    `json:"originLotId" gorm:"not null;default:0;index"`
	GrantedBytes    int64  `json:"grantedBytes" gorm:"not null;default:0"`
	AvailableBytes  int64  `json:"availableBytes" gorm:"not null;default:0"`
	ReservedBytes   int64  `json:"reservedBytes" gorm:"not null;default:0"`
	ConsumedBytes   int64  `json:"consumedBytes" gorm:"not null;default:0"`
	RevokedBytes    int64  `json:"revokedBytes" gorm:"not null;default:0"`
	ExpiresAt       int64  `json:"expiresAt" gorm:"not null;default:0;index"`
	State           string `json:"state" gorm:"not null;default:available;index"`
	CreatedAt       int64  `json:"createdAt" gorm:"not null;default:0"`
}

// One quota may be assigned to many accounts; one account may belong to many quotas.
// The unique pair is also the max-client counting unit.
type QuotaAllocation struct {
	Id               int    `json:"id" gorm:"primaryKey;autoIncrement"`
	QuotaID          int    `json:"quotaId" gorm:"not null;uniqueIndex:ux_quota_allocation_account,priority:1;index"`
	AccountID        int    `json:"accountId" gorm:"not null;uniqueIndex:ux_quota_allocation_account,priority:2;index"`
	AccountEmail     string `json:"accountEmail" gorm:"not null;default:'';index"`
	GroupID          int    `json:"groupId" gorm:"not null;default:0;index"`
	AssignedBytes    int64  `json:"assignedBytes" gorm:"not null;default:0"`
	ReservedBytes    int64  `json:"reservedBytes" gorm:"not null;default:0"`
	ConsumedBytes    int64  `json:"consumedBytes" gorm:"not null;default:0"`
	Priority         int    `json:"priority" gorm:"not null;default:0;index"`
	State            string `json:"state" gorm:"not null;default:active;index"`
	CreatedAt        int64  `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt        int64  `json:"updatedAt" gorm:"not null;default:0"`
	AutoRenewEnabled bool   `json:"autoRenewEnabled" gorm:"not null;default:false"`
	AutoRenewLimit   int    `json:"autoRenewLimit" gorm:"not null;default:0"`
	AutoRenewCount   int    `json:"autoRenewCount" gorm:"not null;default:0"`
	// PackageQuotaBytes and RenewalDuration preserve the current package independently
	// of cumulative AssignedBytes/ConsumedBytes. Renewal overrides are nullable:
	// nil inherits the current package, matching Account.AutoRenewPlan semantics.
	PackageQuotaBytes  int64  `json:"packageQuotaBytes" gorm:"not null;default:0"`
	RenewalDuration    int64  `json:"renewalDuration" gorm:"not null;default:0"`
	AutoRenewQuotaBytes *int64 `json:"autoRenewQuota" gorm:"column:auto_renew_quota_bytes"`
	AutoRenewDuration   *int64 `json:"autoRenewDuration" gorm:"column:auto_renew_duration"`
	LastRenewedAt       int64  `json:"lastRenewedAt" gorm:"not null;default:0"`
	LastRenewalAutomatic bool  `json:"lastRenewalAutomatic" gorm:"not null;default:false"`
	// ExpiresAt is Unix seconds, matching QuotaCreditLot.ExpiresAt and the
	// enforcement collector. RenewalDuration remains milliseconds like Account.
	ExpiresAt           int64  `json:"expiresAt" gorm:"not null;default:0;index"`
}

// QuotaAllocationSource records the exact credit-lot slices that funded an allocation.
// AssignedBytes is the amount moved out of the lot; ConsumedBytes and ReturnedBytes
// are monotonic projections updated transactionally with the corresponding ledger effects.
type QuotaAllocationSource struct {
	Id             int   `json:"id" gorm:"primaryKey;autoIncrement"`
	AllocationID   int   `json:"allocationId" gorm:"not null;uniqueIndex:ux_quota_allocation_source,priority:1;index"`
	CreditLotID    int   `json:"creditLotId" gorm:"not null;uniqueIndex:ux_quota_allocation_source,priority:2;index"`
	AssignedBytes  int64 `json:"assignedBytes" gorm:"not null;default:0"`
	ConsumedBytes  int64 `json:"consumedBytes" gorm:"not null;default:0"`
	ReturnedBytes  int64 `json:"returnedBytes" gorm:"not null;default:0"`
	CreatedAt      int64 `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt      int64 `json:"updatedAt" gorm:"not null;default:0"`
}

// QuotaOperation is the idempotency envelope for grants, transfers, renewals and allocations.
type QuotaOperation struct {
	Id            int    `json:"id" gorm:"primaryKey;autoIncrement"`
	OperationKey  string `json:"operationKey" gorm:"not null;uniqueIndex"`
	OperationType string `json:"operationType" gorm:"not null;index"`
	ActorUserID   int    `json:"actorUserId" gorm:"not null;default:0;index"`
	State         string `json:"state" gorm:"not null;default:pending;index"`
	RequestJSON   string `json:"requestJson" gorm:"not null;default:''"`
	ResultJSON    string `json:"resultJson" gorm:"not null;default:''"`
	CreatedAt     int64  `json:"createdAt" gorm:"not null;default:0"`
	CompletedAt   int64  `json:"completedAt" gorm:"not null;default:0"`
}

// QuotaLedgerEntry is append-only. Every financial effect has a stable unique key.
type QuotaLedgerEntry struct {
	Id                 int    `json:"id" gorm:"primaryKey;autoIncrement"`
	IdempotencyKey     string `json:"idempotencyKey" gorm:"not null;uniqueIndex"`
	OperationID        int    `json:"operationId" gorm:"not null;default:0;index"`
	SourceEventID      int    `json:"sourceEventId" gorm:"not null;default:0;index"`
	OwnerUserID        int    `json:"ownerUserId" gorm:"not null;index"`
	QuotaID            int    `json:"quotaId" gorm:"not null;index"`
	CreditLotID        int    `json:"creditLotId" gorm:"not null;default:0;index"`
	RelatedCreditLotID int    `json:"relatedCreditLotId" gorm:"not null;default:0;index"`
	AllocationID       int    `json:"allocationId" gorm:"not null;default:0;index"`
	AccountID          int    `json:"accountId" gorm:"not null;default:0;index"`
	EntryType          string `json:"entryType" gorm:"not null;index"`
	DeltaBytes         int64  `json:"deltaBytes" gorm:"not null"`
	MetadataJSON       string `json:"metadataJson" gorm:"not null;default:''"`
	CreatedAt          int64  `json:"createdAt" gorm:"not null;default:0;index"`
}

func (QuotaLedgerEntry) BeforeUpdate(_ *gorm.DB) error {
	return errors.New("quota ledger entries are immutable")
}
func (QuotaLedgerEntry) BeforeDelete(_ *gorm.DB) error {
	return errors.New("quota ledger entries are immutable")
}

// QuotaPendingUsage holds a durable source event awaiting attribution/resolution.
type QuotaPendingUsage struct {
	Id                   int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceEventID        int    `json:"sourceEventId" gorm:"not null;uniqueIndex"`
	ClientIdentity       string `json:"clientIdentity" gorm:"not null;default:'';index"`
	GroupID              int    `json:"groupId" gorm:"not null;default:0;index"`
	Bytes                int64  `json:"bytes" gorm:"not null"`
	Reason               string `json:"reason" gorm:"not null;index"`
	State                string `json:"state" gorm:"not null;default:open;index"`
	ResolvedAllocationID int    `json:"resolvedAllocationId" gorm:"not null;default:0;index"`
	CreatedAt            int64  `json:"createdAt" gorm:"not null;default:0"`
	ResolvedAt           int64  `json:"resolvedAt" gorm:"not null;default:0"`
}

// CollectorReconciliation records a source gap or ambiguous counter lifecycle.
// It is operational evidence, never a financial usage estimate.
type CollectorReconciliation struct {
	Id                   int    `json:"id" gorm:"primaryKey;autoIncrement"`
	ReconciliationKey    string `json:"reconciliationKey" gorm:"not null;uniqueIndex"`
	SourceID             int    `json:"sourceId" gorm:"not null;index"`
	GenerationID         int    `json:"generationId" gorm:"not null;default:0;index"`
	StreamKey            string `json:"streamKey" gorm:"not null;default:'';index"`
	Reason               string `json:"reason" gorm:"not null;index"`
	ExpectedFromSequence int64  `json:"expectedFromSequence" gorm:"not null;default:0"`
	ExpectedToSequence   int64  `json:"expectedToSequence" gorm:"not null;default:0"`
	DetailsJSON          string `json:"detailsJson" gorm:"not null;default:''"`
	State                string `json:"state" gorm:"not null;default:open;index"`
	CreatedAt            int64  `json:"createdAt" gorm:"not null;default:0"`
	ResolvedAt           int64  `json:"resolvedAt" gorm:"not null;default:0"`
}

// CollectorReconciliationDecision is the immutable, owner-attributed disposition of
// one reconciliation case. A unique reconciliation ID permits exactly one final
// decision; corrections must be represented by a separate audited workflow.
type CollectorReconciliationDecision struct {
	Id               int    `json:"id" gorm:"primaryKey;autoIncrement"`
	ReconciliationID int    `json:"reconciliationId" gorm:"not null;uniqueIndex;index"`
	ActorID          int    `json:"actorId" gorm:"not null;index"`
	ActorUsername    string `json:"actorUsername" gorm:"not null"`
	Decision         string `json:"decision" gorm:"not null;index"`
	Reason           string `json:"reason" gorm:"not null"`
	EvidenceJSON     string `json:"evidenceJson" gorm:"not null;default:''"`
	CreatedAt        int64  `json:"createdAt" gorm:"not null;index"`
}

// SSHCollectorPendingBatch is a durable source-side hand-off. It stores immutable SSH
// counter snapshots until the quota CollectorEngine has committed the matching journal
// batch and acknowledged this token. It contains source facts only, never financial data.
type SSHCollectorPendingBatch struct {
	Id              int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceKey       string `json:"sourceKey" gorm:"not null;index:idx_ssh_collector_pending,priority:1"`
	GenerationKey   string `json:"generationKey" gorm:"not null;index:idx_ssh_collector_pending,priority:2"`
	ProcessIdentity string `json:"processIdentity" gorm:"not null"`
	StreamKey       string `json:"streamKey" gorm:"not null"`
	BatchKey        string `json:"batchKey" gorm:"not null;uniqueIndex"`
	AckToken        string `json:"ackToken" gorm:"not null;uniqueIndex"`
	FirstSequence   int64  `json:"firstSequence" gorm:"not null"`
	LastSequence    int64  `json:"lastSequence" gorm:"not null"`
	PayloadJSON     string `json:"payloadJson" gorm:"not null"`
	State           string `json:"state" gorm:"not null;default:pending;index:idx_ssh_collector_pending,priority:3"`
	CreatedAt       int64  `json:"createdAt" gorm:"not null;default:0"`
}

// NFTCollectorPendingBatch is an immutable source-side spool for cumulative NFT
// snapshots. It is intentionally separate from SSH collector state.
type NFTCollectorPendingBatch struct {
	Id              int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceKey       string `json:"sourceKey" gorm:"not null;index:idx_nft_collector_pending,priority:1"`
	GenerationKey   string `json:"generationKey" gorm:"not null;index:idx_nft_collector_pending,priority:2"`
	ProcessIdentity string `json:"processIdentity" gorm:"not null"`
	StreamKey       string `json:"streamKey" gorm:"not null"`
	BatchKey        string `json:"batchKey" gorm:"not null;uniqueIndex"`
	AckToken        string `json:"ackToken" gorm:"not null;uniqueIndex"`
	FirstSequence   int64  `json:"firstSequence" gorm:"not null"`
	LastSequence    int64  `json:"lastSequence" gorm:"not null"`
	PayloadJSON     string `json:"payloadJson" gorm:"not null"`
	State           string `json:"state" gorm:"not null;default:pending;index:idx_nft_collector_pending,priority:3"`
	CreatedAt       int64  `json:"createdAt" gorm:"not null;default:0"`
}

// NftQuotaBinding is a durable owner of one generation/protocol/IP packet match.
// It survives disconnects so cumulative named counters are never mistaken for a new client.
type NftQuotaBinding struct {
	Id              int    `json:"id" gorm:"primaryKey;autoIncrement"`
	GenerationKey   string `json:"generationKey" gorm:"not null;index:idx_nft_quota_binding_ip,priority:1;index"`
	Protocol        string `json:"protocol" gorm:"not null;index:idx_nft_quota_binding_ip,priority:2;index"`
	MatchIP         string `json:"matchIp" gorm:"not null;index:idx_nft_quota_binding_ip,priority:3"`
	ClientIdentity  string `json:"clientIdentity" gorm:"not null;index"`
	GroupID         int    `json:"groupId" gorm:"not null;index"`
	UpCounterName   string `json:"upCounterName" gorm:"not null"`
	DownCounterName string `json:"downCounterName" gorm:"not null"`
	State           string `json:"state" gorm:"not null;default:active;index"`
	// RuleDesiredRevision is incremented transactionally whenever the desired kernel
	// rule state changes. RuleAppliedRevision is advanced only after a serialized
	// reconciler confirms that exact revision was applied.
	RuleDesiredRevision int64 `json:"ruleDesiredRevision" gorm:"not null;default:0"`
	RuleAppliedRevision int64 `json:"ruleAppliedRevision" gorm:"not null;default:0"`
	CreatedAt           int64 `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt           int64 `json:"updatedAt" gorm:"not null;default:0"`
}

// NftQuotaBindingSession tracks authenticated live sessions using a durable IP binding.
// Several sessions may share one binding; the nft rule is detached only after the last ends.
type NftQuotaBindingSession struct {
	Id         int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SessionKey string `json:"sessionKey" gorm:"not null;uniqueIndex"`
	BindingID  int    `json:"bindingId" gorm:"not null;index"`
	State      string `json:"state" gorm:"not null;default:active;index"`
	StartedAt  int64  `json:"startedAt" gorm:"not null;default:0"`
	EndedAt    int64  `json:"endedAt" gorm:"not null;default:0"`
}

// NftQuotaSessionAlias durably maps a daemon accounting identity to the
// authenticated session lifetime created by the panel. OpenConnect uses this
// to adopt ocserv's later Acct-Session-ID without relying on an IP-only key.
type NftQuotaSessionAlias struct {
	Id              int    `json:"id" gorm:"primaryKey;autoIncrement"`
	Protocol        string `json:"protocol" gorm:"not null;index:idx_nft_quota_session_alias,priority:1"`
	GroupID         int    `json:"groupId" gorm:"not null;index:idx_nft_quota_session_alias,priority:2"`
	NASIdentity     string `json:"nasIdentity" gorm:"not null;index:idx_nft_quota_session_alias,priority:3"`
	DaemonSessionID string `json:"daemonSessionId" gorm:"not null;index:idx_nft_quota_session_alias,priority:4"`
	SessionKey      string `json:"sessionKey" gorm:"not null;index"`
	State           string `json:"state" gorm:"not null;default:active;index"`
	CreatedAt       int64  `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt       int64  `json:"updatedAt" gorm:"not null;default:0"`
}

// NftQuotaAuthSession records the panel-authenticated lifetime before a daemon
// accounting ID exists. OpenConnect creates this row at successful auth, then
// adopts ocserv's later Acct-Session-ID through NftQuotaSessionAlias.
type NftQuotaAuthSession struct {
	Id             int    `json:"id" gorm:"primaryKey;autoIncrement"`
	SessionKey     string `json:"sessionKey" gorm:"not null;uniqueIndex"`
	Protocol       string `json:"protocol" gorm:"not null;index:idx_nft_quota_auth_session_ip,priority:1"`
	GroupID        int    `json:"groupId" gorm:"not null;index:idx_nft_quota_auth_session_ip,priority:2"`
	NASIdentity    string `json:"nasIdentity" gorm:"not null;index:idx_nft_quota_auth_session_ip,priority:3"`
	ClientIdentity string `json:"clientIdentity" gorm:"not null;index"`
	MatchIP        string `json:"matchIp" gorm:"not null;index:idx_nft_quota_auth_session_ip,priority:4"`
	State          string `json:"state" gorm:"not null;default:active;index"`
	CreatedAt      int64  `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt      int64  `json:"updatedAt" gorm:"not null;default:0"`
	EndedAt        int64  `json:"endedAt" gorm:"not null;default:0"`
}

// RadiusAllocationTransaction is the durable prepare/commit envelope for one IP
// ownership change. It stores immutable snapshots; it performs no daemon or nft I/O.
type RadiusAllocationTransaction struct {
	Id                          int    `json:"id" gorm:"primaryKey;autoIncrement"`
	ReservationToken            string `json:"reservationToken" gorm:"not null;uniqueIndex"`
	NewSessionKey               string `json:"newSessionKey" gorm:"not null;uniqueIndex"`
	IP                          string `json:"ip" gorm:"not null;index:idx_radius_allocation_tx_ip_state,priority:1"`
	Protocol                    string `json:"protocol" gorm:"not null"`
	GroupID                     int    `json:"groupId" gorm:"not null;index"`
	NASIdentity                 string `json:"nasIdentity" gorm:"not null"`
	ClientIdentity              string `json:"clientIdentity" gorm:"not null"`
	PriorSessionKey             string `json:"priorSessionKey" gorm:"not null;default:''"`
	PriorOwnerVersion           uint64 `json:"priorOwnerVersion" gorm:"not null;default:0"`
	NewOwnerVersion             uint64 `json:"newOwnerVersion" gorm:"not null;default:0"`
	PriorTunnelTerminationState string `json:"priorTunnelTerminationState" gorm:"not null;default:pending"`
	PriorTrafficFoldState       string `json:"priorTrafficFoldState" gorm:"not null;default:pending"`
	KernelRulesState            string `json:"kernelRulesState" gorm:"not null;default:pending"`
	State                       string `json:"state" gorm:"not null;default:prepared;index:idx_radius_allocation_tx_ip_state,priority:2"`
	CreatedAt                   int64  `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt                   int64  `json:"updatedAt" gorm:"not null;default:0"`
}

// RadiusAllocationOwner is the durable compare-and-swap owner for an allocated IP.
// One row per IP is retained and updated; transaction rows preserve the history.
type RadiusAllocationOwner struct {
	Id             int    `json:"id" gorm:"primaryKey;autoIncrement"`
	IP             string `json:"ip" gorm:"not null;uniqueIndex"`
	SessionKey     string `json:"sessionKey" gorm:"not null;uniqueIndex"`
	Protocol       string `json:"protocol" gorm:"not null"`
	GroupID        int    `json:"groupId" gorm:"not null;index"`
	NASIdentity    string `json:"nasIdentity" gorm:"not null"`
	ClientIdentity string `json:"clientIdentity" gorm:"not null"`
	Version        uint64 `json:"version" gorm:"not null;default:1"`
	UpdatedAt      int64  `json:"updatedAt" gorm:"not null;default:0"`
}

// RadiusRetirementIntent is a durable outbox item. It is created in prepared state
// and becomes pending only when the replacement owner commits in SQLite.
type RadiusRetirementIntent struct {
	Id                     int    `json:"id" gorm:"primaryKey;autoIncrement"`
	IntentKey              string `json:"intentKey" gorm:"not null;uniqueIndex"`
	VictimSessionKey       string `json:"victimSessionKey" gorm:"not null;uniqueIndex"`
	VictimOwnerVersion     uint64 `json:"victimOwnerVersion" gorm:"not null"`
	VictimIP               string `json:"victimIp" gorm:"not null;index"`
	Protocol               string `json:"protocol" gorm:"not null"`
	GroupID                int    `json:"groupId" gorm:"not null;index"`
	NASIdentity            string `json:"nasIdentity" gorm:"not null"`
	ClientIdentity         string `json:"clientIdentity" gorm:"not null"`
	CounterGeneration      string `json:"counterGeneration" gorm:"not null;default:''"`
	CounterSampleID        string `json:"counterSampleId" gorm:"not null;default:''"`
	TrafficFoldState       string `json:"trafficFoldState" gorm:"not null;default:pending"`
	AccountingDetachState  string `json:"accountingDetachState" gorm:"not null;default:pending"`
	TunnelTerminationState string `json:"tunnelTerminationState" gorm:"not null;default:pending"`
	// TunnelTerminatedAt is the durable lower bound for a valid final counter sample.
	TunnelTerminatedAt     int64  `json:"tunnelTerminatedAt" gorm:"not null;default:0;index"`
	State                  string `json:"state" gorm:"not null;default:prepared;index"`
	Attempts               int    `json:"attempts" gorm:"not null;default:0"`
	FailureCount           int    `json:"failureCount" gorm:"not null;default:0"`
	LeaseReclaimCount      int    `json:"leaseReclaimCount" gorm:"not null;default:0"`
	RequeueCount           int    `json:"requeueCount" gorm:"not null;default:0"`
	RequeueFailureBaseline int    `json:"requeueFailureBaseline" gorm:"not null;default:0"`
	LastError              string `json:"lastError" gorm:"not null;default:''"`
	QuarantinedAt          int64  `json:"quarantinedAt" gorm:"not null;default:0;index"`
	QuarantineReason       string `json:"quarantineReason" gorm:"not null;default:''"`
	// ClaimToken is a fencing token: every worker mutation must present the latest token.
	ClaimToken     string `json:"-" gorm:"not null;default:'';index"`
	ClaimedBy      string `json:"claimedBy" gorm:"not null;default:'';index"`
	LeaseExpiresAt int64  `json:"leaseExpiresAt" gorm:"not null;default:0;index"`
	NextAttemptAt  int64  `json:"nextAttemptAt" gorm:"not null;default:0;index"`
	CreatedAt      int64  `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt      int64  `json:"updatedAt" gorm:"not null;default:0"`
	CompletedAt    int64  `json:"completedAt" gorm:"not null;default:0"`
}

// RadiusRetirementAuditLog is an append-only audit record for operator actions
// (such as requeuing a quarantined intent) so full retry/failure history is
// preserved across multiple requeue cycles.
type RadiusRetirementAuditLog struct {
	Id                        int    `json:"id" gorm:"primaryKey;autoIncrement"`
	IntentID                  int    `json:"intentId" gorm:"not null;index"`
	IntentKey                 string `json:"intentKey" gorm:"not null;index"`
	Action                    string `json:"action" gorm:"not null"`
	ActorID                   int    `json:"actorId" gorm:"not null;default:0;index"`
	Actor                     string `json:"actor" gorm:"not null"`
	Reason                    string `json:"reason" gorm:"not null"`
	PreviousState             string `json:"previousState" gorm:"not null"`
	NewState                  string `json:"newState" gorm:"not null"`
	PreviousQuarantineReason  string `json:"previousQuarantineReason" gorm:"not null;default:''"`
	PreviousLastError         string `json:"previousLastError" gorm:"not null;default:''"`
	AttemptsSnapshot          int    `json:"attemptsSnapshot" gorm:"not null;default:0"`
	FailureCountSnapshot      int    `json:"failureCountSnapshot" gorm:"not null;default:0"`
	LeaseReclaimCountSnapshot int    `json:"leaseReclaimCountSnapshot" gorm:"not null;default:0"`
	CreatedAt                 int64  `json:"createdAt" gorm:"not null;index"`
}

func (RadiusRetirementAuditLog) BeforeUpdate(_ *gorm.DB) error {
	return errors.New("radius retirement audit logs are immutable")
}

func (RadiusRetirementAuditLog) BeforeDelete(_ *gorm.DB) error {
	return errors.New("radius retirement audit logs are immutable")
}

// RadiusAllocationFoldSample is an immutable, allocation-scoped source snapshot.
// It is a durable spool record only: creating it never marks a retirement fold complete
// and never creates quota ledger effects.
type RadiusAllocationFoldSample struct {
	Id                 int    `json:"id" gorm:"primaryKey;autoIncrement"`
	IntentID           int    `json:"intentId" gorm:"not null;uniqueIndex:ux_radius_fold_sample,priority:1;index"`
	SampleID           string `json:"sampleId" gorm:"not null;uniqueIndex:ux_radius_fold_sample,priority:2"`
	VictimSessionKey   string `json:"victimSessionKey" gorm:"not null;index"`
	VictimOwnerVersion uint64 `json:"victimOwnerVersion" gorm:"not null"`
	CounterGeneration  string `json:"counterGeneration" gorm:"not null"`
	KernelBootID       string `json:"kernelBootId" gorm:"not null"`
	RulesetIdentity    string `json:"rulesetIdentity" gorm:"not null"`
	UpCounterName      string `json:"upCounterName" gorm:"not null"`
	DownCounterName    string `json:"downCounterName" gorm:"not null"`
	UpBytes            int64  `json:"upBytes" gorm:"not null"`
	DownBytes          int64  `json:"downBytes" gorm:"not null"`
	SampledAt          int64  `json:"sampledAt" gorm:"not null"`
	PayloadHash        string `json:"payloadHash" gorm:"not null"`
	CreatedAt          int64  `json:"createdAt" gorm:"not null;default:0"`
}

func (RadiusAllocationFoldSample) BeforeUpdate(_ *gorm.DB) error {
	return errors.New("radius allocation fold samples are immutable")
}
func (RadiusAllocationFoldSample) BeforeDelete(_ *gorm.DB) error {
	return errors.New("radius allocation fold samples are immutable")
}

// RadiusLegacyFoldLedger records each legacy RADIUS teardown traffic fold atomically
// inside the same SQLite transaction that updates client_traffics and account_inbounds,
// preventing double counting on retries even if in-memory state is lost before marking folded.
type RadiusLegacyFoldLedger struct {
	Id          int    `json:"id" gorm:"primaryKey;autoIncrement"`
	FoldKey     string `json:"foldKey" gorm:"not null;uniqueIndex:ux_radius_legacy_fold_key"`
	Email       string `json:"email" gorm:"not null;index"`
	Protocol    string `json:"protocol" gorm:"not null"`
	InboundID   int    `json:"inboundId" gorm:"not null;default:0"`
	UpBytes     int64  `json:"upBytes" gorm:"not null"`
	DownBytes   int64  `json:"downBytes" gorm:"not null"`
	PayloadHash string `json:"payloadHash" gorm:"not null"`
	CreatedAt   int64  `json:"createdAt" gorm:"not null;default:0"`
}

func (RadiusLegacyFoldLedger) BeforeUpdate(_ *gorm.DB) error {
	return errors.New("radius legacy fold ledger entries are immutable")
}
func (RadiusLegacyFoldLedger) BeforeDelete(_ *gorm.DB) error {
	return errors.New("radius legacy fold ledger entries are immutable")
}

// RadiusLegacyIPRetirement durably persists in-flight or failed legacy IP retirement
// state (IP fence, epoch, independent Up/Down reset progress, fold, nft detach, kill)
// across process restarts so Startup Recovery can resume without releasing the IP early.
type RadiusLegacyIPRetirement struct {
	Id              int    `json:"id" gorm:"primaryKey;autoIncrement"`
	IP              string `json:"ip" gorm:"not null;index"`
	Protocol        string `json:"protocol" gorm:"not null"`
	InboundID       int    `json:"inboundId" gorm:"not null;default:0"`
	Epoch           uint64 `json:"epoch" gorm:"not null"`
	FoldKey         string `json:"foldKey" gorm:"not null;uniqueIndex:ux_radius_legacy_ip_retire_fold_key"`
	Email           string `json:"email" gorm:"not null;default:''"`
	StartedUnixNano int64  `json:"startedUnixNano" gorm:"not null;default:0"`
	UpReadDone      bool   `json:"upReadDone" gorm:"not null;default:false"`
	DownReadDone    bool   `json:"downReadDone" gorm:"not null;default:false"`
	PendingUp       int64  `json:"pendingUp" gorm:"not null;default:0"`
	PendingDown     int64  `json:"pendingDown" gorm:"not null;default:0"`
	UpReadErr       string `json:"upReadErr" gorm:"type:text"`
	DownReadErr     string `json:"downReadErr" gorm:"type:text"`
	Folded          bool   `json:"folded" gorm:"not null;default:false"`
	FoldAttempts    int    `json:"foldAttempts" gorm:"not null;default:0"`
	PermanentErr    bool   `json:"permanentErr" gorm:"not null;default:false"`
	NftRemoved      bool   `json:"nftRemoved" gorm:"not null;default:false"`
	Killed          bool   `json:"killed" gorm:"not null;default:false"`
	State           string `json:"state" gorm:"not null;default:'retiring';index"`
	LastErr         string `json:"lastErr" gorm:"type:text"`
	UpdatedAt       int64  `json:"updatedAt" gorm:"not null;default:0"`
}

// QuotaRenewalNotice is a durable outbox record created in the same transaction
// as a reseller quota-credit renewal. Delivery workers must never resend an
// ambiguous attempt automatically: Telegram may have accepted the message
// before the network response was lost.
const (
	QuotaNoticePending = "pending"
	QuotaNoticeSent    = "sent"
	QuotaNoticeUnknown = "unknown"
)

type QuotaRenewalNotice struct {
	Id                  int    `json:"id" gorm:"primaryKey;autoIncrement"`
	OperationKey        string `json:"operationKey" gorm:"not null;uniqueIndex"`
	OperationID         int    `json:"operationId" gorm:"not null;uniqueIndex"`
	RecipientUserID     int    `json:"recipientUserId" gorm:"not null;index"`
	RecipientTelegramID int64  `json:"recipientTelegramId" gorm:"not null;index"`
	QuotaID             int    `json:"quotaId" gorm:"not null;index"`
	QuotaName           string `json:"quotaName" gorm:"not null;default:''"`
	AmountBytes         int64  `json:"amountBytes" gorm:"not null"`
	Kind                string `json:"kind" gorm:"not null;default:'credit_renewal';index"`
	AccountEmail        string `json:"accountEmail" gorm:"not null;default:''"`
	ExpiresAt           int64  `json:"expiresAt" gorm:"not null;default:0"`
	State               string `json:"state" gorm:"not null;default:pending;index"`
	CreatedAt           int64  `json:"createdAt" gorm:"not null;default:0;index"`
	AttemptedAt         int64  `json:"attemptedAt" gorm:"not null;default:0"`
	SentAt              int64  `json:"sentAt" gorm:"not null;default:0"`
	LastError           string `json:"lastError" gorm:"not null;default:''"`
}

// RadiusRequestDedup persists RADIUS Access-Request and Accounting-Request
// identities so retransmissions or post-restart replays never re-allocate IPs
// or double-count accounting.
type RadiusRequestDedup struct {
	Id           int    `json:"id" gorm:"primaryKey;autoIncrement"`
	RequestKey   string `json:"requestKey" gorm:"not null;uniqueIndex"`
	PacketType   string `json:"packetType" gorm:"not null;index"`
	StatusType   uint32 `json:"statusType" gorm:"not null;default:0"`
	Protocol     string `json:"protocol" gorm:"not null;default:''"`
	InboundID    int    `json:"inboundId" gorm:"not null;default:0"`
	Username     string `json:"username" gorm:"not null;default:''"`
	State        string `json:"state" gorm:"not null;default:'processing';index"`
	AssignedIP   string `json:"assignedIp" gorm:"not null;default:''"`
	SessionKey   string `json:"sessionKey" gorm:"not null;default:''"`
	ResponseCode int    `json:"responseCode" gorm:"not null;default:0"`
	CreatedAt    int64  `json:"createdAt" gorm:"not null;default:0;index"`
	UpdatedAt    int64  `json:"updatedAt" gorm:"not null;default:0"`
}

const (
	QuotaAlertEventVolumeLow        = "quota_volume_low"
	QuotaAlertEventExpirySoon       = "quota_expiry_soon"
	QuotaAlertEventCreated          = "quota_created"
	QuotaAlertEventAutoRenewSuccess = "quota_auto_renew_success"
	QuotaAlertEventReserveSuccess   = "quota_reserve_success"
	QuotaAlertEventAutoRenewFailed  = "quota_auto_renew_failed"
	QuotaAlertEventLimitsChanged    = "quota_limits_changed"

	QuotaNotificationPending = "pending"
	QuotaNotificationSending = "sending"
	QuotaNotificationSent    = "sent"
	QuotaNotificationFailed  = "failed"
	QuotaNotificationUnknown = "unknown"

	DefaultQuotaVolumeThresholdBytes int64 = 10 * 1024 * 1024 * 1024 // 10 GiB
	DefaultQuotaExpiryThresholdSecs  int64 = 86400                   // 1 day
)

// QuotaAlertSetting stores global (OwnerUserID=0) and per-owner alert thresholds.
type QuotaAlertSetting struct {
	Id                     int   `json:"id" gorm:"primaryKey;autoIncrement"`
	OwnerUserID            int   `json:"ownerUserId" gorm:"not null;uniqueIndex"`
	VolumeAlertEnabled     bool  `json:"volumeAlertEnabled" gorm:"not null;default:true"`
	VolumeThresholdBytes   int64 `json:"volumeThresholdBytes" gorm:"not null;default:10737418240"`
	ExpiryAlertEnabled     bool  `json:"expiryAlertEnabled" gorm:"not null;default:true"`
	ExpiryThresholdSeconds int64 `json:"expiryThresholdSeconds" gorm:"not null;default:86400"`
	UpdatedBy              int   `json:"updatedBy" gorm:"not null;default:0"`
	UpdatedAt              int64 `json:"updatedAt" gorm:"not null;default:0"`
}

// QuotaNotification is a durable, idempotent Telegram notification outbox record.
type QuotaNotification struct {
	Id                  int    `json:"id" gorm:"primaryKey;autoIncrement"`
	IdempotencyKey      string `json:"idempotencyKey" gorm:"not null;uniqueIndex"`
	EventType           string `json:"eventType" gorm:"not null;index"`
	OwnerUserID         int    `json:"ownerUserId" gorm:"not null;index"`
	QuotaID             int    `json:"quotaId" gorm:"not null;index"`
	QuotaName           string `json:"quotaName" gorm:"not null;default:''"`
	RecipientTelegramID int64  `json:"recipientTelegramId" gorm:"not null;default:0;index"`
	Title               string `json:"title" gorm:"not null;default:''"`
	Message             string `json:"message" gorm:"type:text;not null"`
	State               string `json:"state" gorm:"not null;default:'pending';index"`
	RetryCount          int    `json:"retryCount" gorm:"not null;default:0"`
	LastError           string `json:"lastError" gorm:"type:text;not null;default:''"`
	SentAt              int64  `json:"sentAt" gorm:"not null;default:0"`
	CreatedAt           int64  `json:"createdAt" gorm:"not null;default:0;index"`
	UpdatedAt           int64  `json:"updatedAt" gorm:"not null;default:0"`
}
