package model

import (
	"errors"

	"gorm.io/gorm"
)

// Persistence contracts only: no collector or financial business logic is activated here.
const (
	CollectorSourceActive = "active"
	CollectorSourceDegraded = "degraded"
	CollectorSourceBlocked = "blocked"
	CollectorGenerationPreparing = "preparing"
	CollectorGenerationReadyToActivate = "ready_to_activate"
	CollectorGenerationOpen = "open"
	CollectorGenerationClosed = "closed"
	CollectorGenerationLost = "lost"
	CollectorBatchPending = "pending"
	CollectorBatchApplied = "applied"
	CollectorBatchFailed = "failed"
	CollectorEventPending = "pending"
	CollectorEventApplied = "applied"
	CollectorEventReconciliation = "reconciliation"
	QuotaStateActive = "active"
	QuotaStateSuspended = "suspended"
	QuotaStateClosed = "closed"
	QuotaLotAvailable = "available"
	QuotaLotExhausted = "exhausted"
	QuotaLotRevoked = "revoked"
	QuotaAllocationActive = "active"
	QuotaAllocationExhausted = "exhausted"
	QuotaAllocationReleased = "released"
	QuotaOperationPending = "pending"
	QuotaOperationCompleted = "completed"
	QuotaOperationFailed = "failed"
	QuotaPendingOpen = "open"
	QuotaPendingResolved = "resolved"
	QuotaPendingDismissed = "dismissed"
)

// CollectorSource identifies one accounting source on one panel/node.
type CollectorSource struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceKey string `json:"sourceKey" gorm:"not null;uniqueIndex:ux_collector_source_key"`
	SourceType string `json:"sourceType" gorm:"not null;index:idx_collector_source_type_node,priority:1"`
	NodeID int `json:"nodeId" gorm:"not null;default:0;index:idx_collector_source_type_node,priority:2"`
	InstanceKey string `json:"instanceKey" gorm:"not null;default:''"`
	State string `json:"state" gorm:"not null;default:active;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt int64 `json:"updatedAt" gorm:"not null;default:0"`
}

// CollectorGeneration fences a process lifetime or recreated counter/rule.
type CollectorGeneration struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceID int `json:"sourceId" gorm:"not null;uniqueIndex:ux_collector_generation_key,priority:1;index"`
	GenerationKey string `json:"generationKey" gorm:"not null;uniqueIndex:ux_collector_generation_key,priority:2"`
	ProcessIdentity string `json:"processIdentity" gorm:"not null;default:''"`
	// KernelBootID and RulesetIdentity fence volatile kernel state. Counter names
	// bind this generation to its two independent cumulative directions.
	KernelBootID string `json:"kernelBootId" gorm:"not null;default:'';index"`
	RulesetIdentity string `json:"rulesetIdentity" gorm:"not null;default:''"`
	UpCounterName string `json:"upCounterName" gorm:"not null;default:''"`
	DownCounterName string `json:"downCounterName" gorm:"not null;default:''"`
	BaselineUpBytes int64 `json:"baselineUpBytes" gorm:"not null;default:0"`
	BaselineDownBytes int64 `json:"baselineDownBytes" gorm:"not null;default:0"`
	BaselineCapturedAt int64 `json:"baselineCapturedAt" gorm:"not null;default:0"`
	StartedAt int64 `json:"startedAt" gorm:"not null;default:0"`
	EndedAt int64 `json:"endedAt" gorm:"not null;default:0"`
	State string `json:"state" gorm:"not null;default:open;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
}

// CollectorBatch and all its journal rows/checkpoint updates must commit atomically.
type CollectorBatch struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	BatchKey string `json:"batchKey" gorm:"not null;uniqueIndex"`
	SourceID int `json:"sourceId" gorm:"not null;index:idx_collector_batch_source_state,priority:1"`
	GenerationID int `json:"generationId" gorm:"not null;index"`
	StreamKey string `json:"streamKey" gorm:"not null;default:''"`
	FirstSequence int64 `json:"firstSequence" gorm:"not null;default:0"`
	LastSequence int64 `json:"lastSequence" gorm:"not null;default:0"`
	CheckpointHash string `json:"checkpointHash" gorm:"not null;default:''"`
	EventCount int `json:"eventCount" gorm:"not null;default:0"`
	State string `json:"state" gorm:"not null;default:pending;index:idx_collector_batch_source_state,priority:2"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
	AppliedAt int64 `json:"appliedAt" gorm:"not null;default:0"`
}

// CollectorJournal stores source facts before financial interpretation. Sequence is
// monotonic within StreamKey and GenerationID; ClientIdentity may be unresolved.
type CollectorJournal struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceID int `json:"sourceId" gorm:"not null;uniqueIndex:ux_collector_event_key,priority:1;uniqueIndex:ux_collector_event_sequence,priority:1;index"`
	GenerationID int `json:"generationId" gorm:"not null;uniqueIndex:ux_collector_event_key,priority:2;uniqueIndex:ux_collector_event_sequence,priority:2;index"`
	EventKey string `json:"eventKey" gorm:"not null;uniqueIndex:ux_collector_event_key,priority:3"`
	StreamKey string `json:"streamKey" gorm:"not null;default:'';uniqueIndex:ux_collector_event_sequence,priority:3"`
	Sequence int64 `json:"sequence" gorm:"not null;uniqueIndex:ux_collector_event_sequence,priority:4"`
	BatchID int `json:"batchId" gorm:"not null;default:0;index"`
	ClientIdentity string `json:"clientIdentity" gorm:"not null;default:'';index"`
	GroupID int `json:"groupId" gorm:"not null;default:0;index"`
	Direction string `json:"direction" gorm:"not null"`
	Bytes int64 `json:"bytes" gorm:"not null"`
	ObservedAt int64 `json:"observedAt" gorm:"not null;default:0;index"`
	ReceivedAt int64 `json:"receivedAt" gorm:"not null;default:0"`
	PayloadHash string `json:"payloadHash" gorm:"not null;default:''"`
	PayloadJSON string `json:"payloadJson" gorm:"not null;default:''"`
	State string `json:"state" gorm:"not null;default:pending;index"`
}

// CollectorCheckpoint stores the last durably accepted position/snapshot.
type CollectorCheckpoint struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceID int `json:"sourceId" gorm:"not null;uniqueIndex:ux_collector_checkpoint,priority:1"`
	GenerationID int `json:"generationId" gorm:"not null;uniqueIndex:ux_collector_checkpoint,priority:2"`
	StreamKey string `json:"streamKey" gorm:"not null;default:'';uniqueIndex:ux_collector_checkpoint,priority:3"`
	LastSequence int64 `json:"lastSequence" gorm:"not null;default:0"`
	SnapshotJSON string `json:"snapshotJson" gorm:"not null;default:''"`
	UpdatedAt int64 `json:"updatedAt" gorm:"not null;default:0"`
}

// Quota is a named policy owned by an Admin or Reseller. GroupID is the canonical
// inbound/group scope; this schema does not introduce a second group hierarchy.
type Quota struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	OwnerUserID int `json:"ownerUserId" gorm:"not null;uniqueIndex:ux_quota_owner_name,priority:1;index"`
	Name string `json:"name" gorm:"not null;uniqueIndex:ux_quota_owner_name,priority:2"`
	GroupID int `json:"groupId" gorm:"not null;default:0;index"`
	// DefaultAllocationBytes is the default volume assigned to each account allocation.
	DefaultAllocationBytes int64 `json:"defaultAllocationBytes" gorm:"not null;default:0"`
	MaxClients int `json:"maxClients" gorm:"not null;default:0"`
	DailyLimitBytes int64 `json:"dailyLimitBytes" gorm:"not null;default:0"`
	MonthlyLimitBytes int64 `json:"monthlyLimitBytes" gorm:"not null;default:0"`
	YearlyLimitBytes int64 `json:"yearlyLimitBytes" gorm:"not null;default:0"`
	SpeedLimitUpBytesPerSecond int64 `json:"speedLimitUpBytesPerSecond" gorm:"not null;default:0"`
	SpeedLimitDownBytesPerSecond int64 `json:"speedLimitDownBytesPerSecond" gorm:"not null;default:0"`
	State string `json:"state" gorm:"not null;default:active;index"`
	CreatedBy int `json:"createdBy" gorm:"not null;default:0;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt int64 `json:"updatedAt" gorm:"not null;default:0"`
}

// QuotaCreditLot preserves grant provenance. Transfers create child lots; balance
// fields are projections updated in the same transaction as ledger entries.
type QuotaCreditLot struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	LotKey string `json:"lotKey" gorm:"not null;uniqueIndex"`
	QuotaID int `json:"quotaId" gorm:"not null;index"`
	OwnerUserID int `json:"ownerUserId" gorm:"not null;index"`
	GrantedByUserID int `json:"grantedByUserId" gorm:"not null;default:0;index"`
	ParentLotID int `json:"parentLotId" gorm:"not null;default:0;index"`
	OriginLotID int `json:"originLotId" gorm:"not null;default:0;index"`
	GrantedBytes int64 `json:"grantedBytes" gorm:"not null;default:0"`
	AvailableBytes int64 `json:"availableBytes" gorm:"not null;default:0"`
	ReservedBytes int64 `json:"reservedBytes" gorm:"not null;default:0"`
	ConsumedBytes int64 `json:"consumedBytes" gorm:"not null;default:0"`
	RevokedBytes int64 `json:"revokedBytes" gorm:"not null;default:0"`
	ExpiresAt int64 `json:"expiresAt" gorm:"not null;default:0;index"`
	State string `json:"state" gorm:"not null;default:available;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
}

// One quota may be assigned to many accounts; one account may belong to many quotas.
// The unique pair is also the max-client counting unit.
type QuotaAllocation struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	QuotaID int `json:"quotaId" gorm:"not null;uniqueIndex:ux_quota_allocation_account,priority:1;index"`
	AccountID int `json:"accountId" gorm:"not null;uniqueIndex:ux_quota_allocation_account,priority:2;index"`
	AccountEmail string `json:"accountEmail" gorm:"not null;default:'';index"`
	GroupID int `json:"groupId" gorm:"not null;default:0;index"`
	AssignedBytes int64 `json:"assignedBytes" gorm:"not null;default:0"`
	ReservedBytes int64 `json:"reservedBytes" gorm:"not null;default:0"`
	ConsumedBytes int64 `json:"consumedBytes" gorm:"not null;default:0"`
	Priority int `json:"priority" gorm:"not null;default:0;index"`
	State string `json:"state" gorm:"not null;default:active;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt int64 `json:"updatedAt" gorm:"not null;default:0"`
	AutoRenewEnabled bool `json:"autoRenewEnabled" gorm:"not null;default:false"`
	AutoRenewLimit int `json:"autoRenewLimit" gorm:"not null;default:0"`
	AutoRenewCount int `json:"autoRenewCount" gorm:"not null;default:0"`
	ExpiresAt int64 `json:"expiresAt" gorm:"not null;default:0;index"`
}

// QuotaOperation is the idempotency envelope for grants, transfers, renewals and allocations.
type QuotaOperation struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	OperationKey string `json:"operationKey" gorm:"not null;uniqueIndex"`
	OperationType string `json:"operationType" gorm:"not null;index"`
	ActorUserID int `json:"actorUserId" gorm:"not null;default:0;index"`
	State string `json:"state" gorm:"not null;default:pending;index"`
	RequestJSON string `json:"requestJson" gorm:"not null;default:''"`
	ResultJSON string `json:"resultJson" gorm:"not null;default:''"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
	CompletedAt int64 `json:"completedAt" gorm:"not null;default:0"`
}

// QuotaLedgerEntry is append-only. Every financial effect has a stable unique key.
type QuotaLedgerEntry struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	IdempotencyKey string `json:"idempotencyKey" gorm:"not null;uniqueIndex"`
	OperationID int `json:"operationId" gorm:"not null;default:0;index"`
	SourceEventID int `json:"sourceEventId" gorm:"not null;default:0;index"`
	OwnerUserID int `json:"ownerUserId" gorm:"not null;index"`
	QuotaID int `json:"quotaId" gorm:"not null;index"`
	CreditLotID int `json:"creditLotId" gorm:"not null;default:0;index"`
	RelatedCreditLotID int `json:"relatedCreditLotId" gorm:"not null;default:0;index"`
	AllocationID int `json:"allocationId" gorm:"not null;default:0;index"`
	AccountID int `json:"accountId" gorm:"not null;default:0;index"`
	EntryType string `json:"entryType" gorm:"not null;index"`
	DeltaBytes int64 `json:"deltaBytes" gorm:"not null"`
	MetadataJSON string `json:"metadataJson" gorm:"not null;default:''"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0;index"`
}

func (QuotaLedgerEntry) BeforeUpdate(_ *gorm.DB) error {
	return errors.New("quota ledger entries are immutable")
}
func (QuotaLedgerEntry) BeforeDelete(_ *gorm.DB) error {
	return errors.New("quota ledger entries are immutable")
}

// QuotaPendingUsage holds a durable source event awaiting attribution/resolution.
type QuotaPendingUsage struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceEventID int `json:"sourceEventId" gorm:"not null;uniqueIndex"`
	ClientIdentity string `json:"clientIdentity" gorm:"not null;default:'';index"`
	GroupID int `json:"groupId" gorm:"not null;default:0;index"`
	Bytes int64 `json:"bytes" gorm:"not null"`
	Reason string `json:"reason" gorm:"not null;index"`
	State string `json:"state" gorm:"not null;default:open;index"`
	ResolvedAllocationID int `json:"resolvedAllocationId" gorm:"not null;default:0;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
	ResolvedAt int64 `json:"resolvedAt" gorm:"not null;default:0"`
}

// CollectorReconciliation records a source gap or ambiguous counter lifecycle.
// It is operational evidence, never a financial usage estimate.
type CollectorReconciliation struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	ReconciliationKey string `json:"reconciliationKey" gorm:"not null;uniqueIndex"`
	SourceID int `json:"sourceId" gorm:"not null;index"`
	GenerationID int `json:"generationId" gorm:"not null;default:0;index"`
	StreamKey string `json:"streamKey" gorm:"not null;default:'';index"`
	Reason string `json:"reason" gorm:"not null;index"`
	ExpectedFromSequence int64 `json:"expectedFromSequence" gorm:"not null;default:0"`
	ExpectedToSequence int64 `json:"expectedToSequence" gorm:"not null;default:0"`
	DetailsJSON string `json:"detailsJson" gorm:"not null;default:''"`
	State string `json:"state" gorm:"not null;default:open;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
	ResolvedAt int64 `json:"resolvedAt" gorm:"not null;default:0"`
}


// SSHCollectorPendingBatch is a durable source-side hand-off. It stores immutable SSH
// counter snapshots until the quota CollectorEngine has committed the matching journal
// batch and acknowledged this token. It contains source facts only, never financial data.
type SSHCollectorPendingBatch struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	SourceKey string `json:"sourceKey" gorm:"not null;index:idx_ssh_collector_pending,priority:1"`
	GenerationKey string `json:"generationKey" gorm:"not null;index:idx_ssh_collector_pending,priority:2"`
	ProcessIdentity string `json:"processIdentity" gorm:"not null"`
	StreamKey string `json:"streamKey" gorm:"not null"`
	BatchKey string `json:"batchKey" gorm:"not null;uniqueIndex"`
	AckToken string `json:"ackToken" gorm:"not null;uniqueIndex"`
	FirstSequence int64 `json:"firstSequence" gorm:"not null"`
	LastSequence int64 `json:"lastSequence" gorm:"not null"`
	PayloadJSON string `json:"payloadJson" gorm:"not null"`
	State string `json:"state" gorm:"not null;default:pending;index:idx_ssh_collector_pending,priority:3"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
}
 
// NFTCollectorPendingBatch is an immutable source-side spool for cumulative NFT
// snapshots. It is intentionally separate from SSH collector state.
type NFTCollectorPendingBatch struct {
 Id int `json:"id" gorm:"primaryKey;autoIncrement"`
 SourceKey string `json:"sourceKey" gorm:"not null;index:idx_nft_collector_pending,priority:1"`
 GenerationKey string `json:"generationKey" gorm:"not null;index:idx_nft_collector_pending,priority:2"`
 ProcessIdentity string `json:"processIdentity" gorm:"not null"`
 StreamKey string `json:"streamKey" gorm:"not null"`
 BatchKey string `json:"batchKey" gorm:"not null;uniqueIndex"`
 AckToken string `json:"ackToken" gorm:"not null;uniqueIndex"`
 FirstSequence int64 `json:"firstSequence" gorm:"not null"`
 LastSequence int64 `json:"lastSequence" gorm:"not null"`
 PayloadJSON string `json:"payloadJson" gorm:"not null"`
 State string `json:"state" gorm:"not null;default:pending;index:idx_nft_collector_pending,priority:3"`
 CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
}


// NftQuotaBinding is a durable owner of one generation/protocol/IP packet match.
// It survives disconnects so cumulative named counters are never mistaken for a new client.
type NftQuotaBinding struct {
 Id int `json:"id" gorm:"primaryKey;autoIncrement"`
 GenerationKey string `json:"generationKey" gorm:"not null;index:idx_nft_quota_binding_ip,priority:1;index"`
 Protocol string `json:"protocol" gorm:"not null;index:idx_nft_quota_binding_ip,priority:2;index"`
 MatchIP string `json:"matchIp" gorm:"not null;index:idx_nft_quota_binding_ip,priority:3"`
 ClientIdentity string `json:"clientIdentity" gorm:"not null;index"`
 GroupID int `json:"groupId" gorm:"not null;index"`
 UpCounterName string `json:"upCounterName" gorm:"not null"`
 DownCounterName string `json:"downCounterName" gorm:"not null"`
 State string `json:"state" gorm:"not null;default:active;index"`
 // RuleDesiredRevision is incremented transactionally whenever the desired kernel
 // rule state changes. RuleAppliedRevision is advanced only after a serialized
 // reconciler confirms that exact revision was applied.
 RuleDesiredRevision int64 `json:"ruleDesiredRevision" gorm:"not null;default:0"`
 RuleAppliedRevision int64 `json:"ruleAppliedRevision" gorm:"not null;default:0"`
 CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
 UpdatedAt int64 `json:"updatedAt" gorm:"not null;default:0"`
}

// NftQuotaBindingSession tracks authenticated live sessions using a durable IP binding.
// Several sessions may share one binding; the nft rule is detached only after the last ends.
type NftQuotaBindingSession struct {
 Id int `json:"id" gorm:"primaryKey;autoIncrement"`
 SessionKey string `json:"sessionKey" gorm:"not null;uniqueIndex"`
 BindingID int `json:"bindingId" gorm:"not null;index"`
 State string `json:"state" gorm:"not null;default:active;index"`
 StartedAt int64 `json:"startedAt" gorm:"not null;default:0"`
 EndedAt int64 `json:"endedAt" gorm:"not null;default:0"`
}


// NftQuotaSessionAlias durably maps a daemon accounting identity to the
// authenticated session lifetime created by the panel. OpenConnect uses this
// to adopt ocserv's later Acct-Session-ID without relying on an IP-only key.
type NftQuotaSessionAlias struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	Protocol string `json:"protocol" gorm:"not null;index:idx_nft_quota_session_alias,priority:1"`
	GroupID int `json:"groupId" gorm:"not null;index:idx_nft_quota_session_alias,priority:2"`
	NASIdentity string `json:"nasIdentity" gorm:"not null;index:idx_nft_quota_session_alias,priority:3"`
	DaemonSessionID string `json:"daemonSessionId" gorm:"not null;index:idx_nft_quota_session_alias,priority:4"`
	SessionKey string `json:"sessionKey" gorm:"not null;index"`
	State string `json:"state" gorm:"not null;default:active;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt int64 `json:"updatedAt" gorm:"not null;default:0"`
}


// NftQuotaAuthSession records the panel-authenticated lifetime before a daemon
// accounting ID exists. OpenConnect creates this row at successful auth, then
// adopts ocserv's later Acct-Session-ID through NftQuotaSessionAlias.
type NftQuotaAuthSession struct {
	Id int `json:"id" gorm:"primaryKey;autoIncrement"`
	SessionKey string `json:"sessionKey" gorm:"not null;uniqueIndex"`
	Protocol string `json:"protocol" gorm:"not null;index:idx_nft_quota_auth_session_ip,priority:1"`
	GroupID int `json:"groupId" gorm:"not null;index:idx_nft_quota_auth_session_ip,priority:2"`
	NASIdentity string `json:"nasIdentity" gorm:"not null;index:idx_nft_quota_auth_session_ip,priority:3"`
	ClientIdentity string `json:"clientIdentity" gorm:"not null;index"`
	MatchIP string `json:"matchIp" gorm:"not null;index:idx_nft_quota_auth_session_ip,priority:4"`
	State string `json:"state" gorm:"not null;default:active;index"`
	CreatedAt int64 `json:"createdAt" gorm:"not null;default:0"`
	UpdatedAt int64 `json:"updatedAt" gorm:"not null;default:0"`
	EndedAt int64 `json:"endedAt" gorm:"not null;default:0"`
}
