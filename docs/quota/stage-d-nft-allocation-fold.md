# Stage D — allocation-scoped NFT traffic fold contract

Status: allocation-scoped sample spool implemented; financial fold integration remains blocked pending an explicit, verified RADIUS-to-quota attribution contract.

## Verified repository state

- `database/db.go:initModels` registers the collector journal, checkpoint, batch,
  quota ledger, NFT pending-batch, RADIUS allocation, owner, and retirement models
  through additive GORM `AutoMigrate` calls.
- `CollectorJournal` stores immutable source facts: source/generation/stream,
  sequence, client identity, group ID, direction, byte delta, observation time,
  payload hash, and payload JSON.
- `QuotaLedgerEntry` stores the corresponding financial effect. Its idempotency key
  is unique; the model rejects updates/deletes and startup installs SQLite no-update
  and no-delete triggers.
- `CommitQuotaBatch` atomically persists batch, journal events, ledger entries, and
  checkpoint. It verifies the complete payload on replay and rejects a reused key
  with different source or financial data.
- The collector engine acknowledges a source batch only after the database commit.
  A lost ACK is recoverable by replaying and verifying the same committed batch.
- `NFTCollectorPendingBatch` is only a persistence model at present. The repository
  has no NFT collector adapter that stages allocation-scoped final samples and
  converts them into collector events.
- `RadiusRetirementIntent` stores the selected counter generation/sample ID.
  The dedicated `RadiusAllocationFoldSample` model now stores the immutable final
  directional snapshot, exact victim session/version, boot/ruleset identity, counter
  names, sample time, and canonical payload hash. `StageRadiusAllocationFoldSample`
  enforces the active worker claim, lease, completed tunnel termination, exact victim,
  and immutable idempotent replay. The tunnel-termination step now records a durable
  `TunnelTerminatedAt` timestamp; the final sample must be timestamped at or after that
  marker and no later than its observation time. Legacy completed intents without this
  marker fail closed and require reconciliation rather than accepting an unprovable
  sample time. It does not write ledger rows or complete the fold.
- `MarkRadiusRetirementStep(..., "traffic_fold", ...)` still accepts a caller assertion;
  it is not yet protected by a durable proof tying both directional journal/ledger
  effects to the staged sample. This is a known integration gap and must be closed
  before any live RADIUS path can use this state transition.
- SQLite is configured for WAL + `synchronous=NORMAL`. The existing collector
  contract covers process-crash/reopen recovery, not power-loss durability.


## Repository inspection: selected spool and remaining accounting bridge

The dedicated immutable `RadiusAllocationFoldSample` design has been selected and
implemented. It is intentionally a source-fact spool, not a financial commit.

The existing `CommitQuotaBatch` contract is reusable only after the RADIUS fold has
a valid collector identity and accounting attribution:

- A collector batch requires numeric `SourceID` and `GenerationID`, a stable stream,
  contiguous ordered sequence numbers, and a matching checkpoint. The RADIUS sample
  currently carries a string counter generation and does not yet resolve these
  collector records.
- Each mapped journal event must preserve the source identity and payload. Its ledger
  effect must have a stable idempotency key and `DeltaBytes == -Journal.Bytes`.
- The accounting mapper must provide `OwnerUserID`, `QuotaID`, and `AccountID`.
  The RADIUS retirement record currently identifies the protocol, group, NAS, and
  client identity, but the code inspected so far does not establish a canonical,
  durable mapping from that identity to one or more active quota allocations.
- `QuotaAllocation` is keyed by `(QuotaID, AccountID)` and carries `GroupID` and
  `AccountEmail`; a group/client string match alone is not sufficient proof of
  owner, quota, account, or credit-lot attribution. Do not infer these IDs or charge
  a guessed quota.

Therefore the next implementation must define and validate the RADIUS account-to-quota
allocation mapping (including the intended handling when a client belongs to multiple
quotas) and provision a stable collector source/generation/stream for each allocation
counter lifecycle. Only then can one atomic operation persist both directional journal
and ledger effects and a fold-proof record bound to the staged sample. The retirement
state transition must require that proof, not merely trust a caller-supplied
"completed" flag.


## Read-only RADIUS account-to-quota candidate resolver

A read-only resolver now exists in `database/radius_quota_attribution.go`. Its input must be the canonical account email returned by the existing `RadiusService.lookupEmailInInbound` resolution for the exact authenticated group—not the raw RADIUS username, NAS identity, or IP. The resolver is not wired into the live RADIUS path:

- It resolves the authenticated `ClientIdentity` against `accounts.email` using
  case-insensitive, trimmed matching, then uses the canonical `accounts.id` as
  the allocation join key. The cached `QuotaAllocation.AccountEmail` is not
  trusted as the account identity.
- If normalized matching finds more than one Account row, it returns an explicit
  ambiguity error. It never picks the first row.
- It returns all active allocations whose allocation group and parent quota group
  both equal the exact RADIUS `GroupID`; inactive allocations/quotas and expired
  allocations are excluded.
- Multiple matching quotas are preserved as multiple candidates. The existing
  `Priority` field is returned as metadata only; no consumption-order semantics
  have been inferred from it.
- This resolver is read-only. It does not choose a quota, split bytes, allocate
  across quotas, touch credit lots or balances, create journal/ledger entries, or
  mark a retirement fold complete.

Focused tests cover case/whitespace normalization, duplicate normalized Account
identity rejection, exact group filtering, inactive/expired exclusions, and
preserving multiple quota candidates.

**Remaining policy gate:** before financial mapping, the quota project must define
how one traffic delta is assigned when multiple active quota allocations exist
for the same account and group (including priority semantics, split/sequence rules,
and behavior for insufficient remaining allocation). The resolver intentionally
does not invent that business rule.

## Required allocation-scoped final-fold identity

A final sample must be bound to the exact retiring owner, never to IP alone:

- victim session key;
- victim owner version;
- allocation counter generation;
- immutable sample ID;
- boot ID and nft ruleset identity;
- exact up/down counter names;
- final up/down byte values and sample time.

The sample payload must be canonicalized and hashed. Reusing the same sample ID with
different identity, counters, or byte values must fail closed.

## Required financial commit semantics

1. Read the final allocation-scoped snapshot without resetting or deleting counters.
2. Validate boot ID, ruleset identity, generation, counter names, and monotonic values
   against the last accepted sample for this exact allocation.
3. Derive up/down deltas only from the last durable baseline. A counter decrease,
   identity change, missing direction, duplicate counter, or ambiguous rule state is
   reconciliation-required; never estimate missing traffic.
4. Persist the immutable sample facts and both directional journal events in a durable
   source-side spool before acknowledging/advancing any in-memory watermark.
5. Apply the corresponding quota ledger effects with stable idempotency keys derived
   from victim session + owner version + generation + sample ID + direction.
6. Both directions must be committed atomically with the checkpoint/baseline update.
   A retry with the same sample and same payload is a verified no-op; the same key with
   a different payload is a hard conflict.
7. Only after the database confirms both directional effects and their source facts
   may the retirement intent be marked `traffic_fold=completed`.
8. Only after that durable proof may old accounting rules/counters be detached or
   deleted. The new owner's fresh counters must never be folded into the victim.

## Crash and retry cases that must be tested

- Crash after final snapshot read but before spool insert: retry reads/reconstructs the
  same sample or safely obtains a later monotonic final sample without losing bytes.
- Crash after spool insert but before ledger commit: replay the immutable spool.
- Crash after ledger commit but before retirement state update: verify the exact
  existing ledger rows and then mark the fold complete without double charging.
- Crash after one direction is prepared: neither direction may be financially visible
  alone; the transaction must commit both or neither.
- Same sample ID with changed bytes, counter names, generation, or owner version:
  reject as conflict.
- Counter reset, kernel reboot, ruleset replacement, missing counter, or ambiguous rule:
  persist reconciliation evidence and retain old accounting state; do not mark complete.
- Two workers racing on one retirement intent: lease/fencing token and unique idempotency
  keys prevent stale workers from changing the fold or completing retirement.
- IP reuse by owner B while delayed cleanup for owner A runs: every operation must use
  A's session key/version and allocation tag, and must not touch B's rules or counters.

## Integration boundary

Do not connect this path to live RADIUS authentication or the existing shared
client/group NFT accounting API yet. The latter intentionally supports multiple sessions
sharing cumulative counters and must remain unchanged.

Before schema changes, decide whether to:
- extend the immutable NFT pending-batch spool with the allocation/sample identity and
  complete directional snapshot; or
- add a dedicated immutable allocation-fold sample record with a unique
  (victim session, owner version, generation, sample ID) key.

Whichever option is chosen, the final database operation must atomically bind the
verified sample, both directional journal/ledger effects, the accepted baseline, and
the retirement fold completion (or provide a rigorously idempotent two-transaction
protocol with an explicit recoverable intermediate state).

The app-wide nft reconcile lock only serializes cooperating application components.
It does not prevent arbitrary external nft commands from changing rules between an
inspection and a later delete; kernel integration must account for that limitation.

## Follow-up audit: financial projection boundary

A focused read of `database/quota_collector.go`, `database/model/quota.go`,
and the existing collector tests found a second gap beyond account-to-allocation
attribution:

- `CommitQuotaBatch` validates that each ledger delta is the negative of its
  journal byte count, then atomically inserts the journal row and immutable ledger
  row with the batch/checkpoint. It does not update
  `QuotaAllocation.ConsumedBytes`, `QuotaCreditLot.ConsumedBytes`, reserved or
  available lot balances, or any other quota projection.
- The generic commit path does not require non-zero `AllocationID` or
  `CreditLotID`; the current collector test fixtures also intentionally create
  ledger rows without either field. Tightening the generic collector contract
  globally would therefore be a broader compatibility change and must not be
  smuggled into the RADIUS fold implementation.
- The current ledger schema contains the attribution fields
  `OwnerUserID`, `QuotaID`, `CreditLotID`, `AllocationID`, and `AccountID`,
  but the generic batch validation does not establish that these IDs refer to
  mutually consistent live records or that a lot belongs to the selected quota
  and owner.

Consequences for the RADIUS fold design:

1. A RADIUS-specific accounting mapper/commit boundary must validate the exact
   candidate allocation, quota owner, account, and eligible credit lot before
   producing financial effects. Missing, stale, or inconsistent references must
   go to reconciliation, not a guessed fallback.
2. The selected quota's available allocation and credit-lot balances must be
   updated in the same database transaction as both directional journal/ledger
   rows and the fold proof, or be explicitly defined as rebuildable projections
   derived from the immutable ledger. The current collector commit does neither.
3. The implementation must define how a usage debit is attributed to one or more
   credit lots and how the allocation's consumed/reserved values are maintained.
   This is independent of the still-unresolved policy for choosing among multiple
   active quota allocations for one account/group.
4. Keep the existing generic SSH/NFT collector contract unchanged until a separate
   migration and compatibility plan is approved. Do not silently reinterpret its
   ledger rows or assume zero allocation/lot IDs are valid for RADIUS accounting.

This is a repository-code audit only. No accounting behavior or runtime integration
was changed by this checkpoint.

## Read-only debit target validation

A RADIUS-specific preflight helper, `InspectRadiusQuotaDebitTarget`, now validates
an explicitly supplied tuple of allocation ID, account ID, group ID, credit-lot ID,
and positive byte amount. It verifies:

- the allocation belongs to the exact account and group, is active, and has not expired;
- the quota belongs to that allocation, is active, and is configured for the same group;
- the quota owner is present and the allocation has enough unreserved, unconsumed bytes;
- the selected credit lot belongs to the exact quota and owner, is available, has not
  expired, and has enough available bytes.

The helper is deliberately read-only. It does not choose among allocations or lots,
interpret `Priority`, reserve bytes, change balances, or write ledger rows. Because
this is only a preflight read, any eventual debit must repeat the validation and
apply both allocation/lot balance projections and immutable ledger effects inside
one database transaction. A successful preflight is not a reservation and does not
protect against concurrent changes.

Focused tests cover exact tuple acceptance, account/group mismatch, expired allocation,
owner mismatch, insufficient allocation/lot balances, invalid input, and verify that
the inspection does not mutate balances. The Stage D workflow now includes these tests
in both the database functional and race-test filters.

## Scope guard

This checkpoint changes documentation only. No schema migration, collector activation,
RADIUS runtime integration, nft command on a real host, production VPS operation,
main-branch change, or release is authorized by this work.

## Transactional usage projection checkpoint

CommitQuotaBatch now has a narrowly scoped RADIUS projection path for usage
events that explicitly carry both AllocationID and CreditLotID:

- Before writing the batch, it validates the exact allocation/account/group/quota-owner/
  credit-lot tuple inside the same database transaction. It rejects partial attribution,
  inactive or expired records, negative balance projections, and insufficient available
  bytes. It does not choose an allocation or interpret Priority.
- It aggregates both directional usage events by allocation and credit lot, then updates
  QuotaAllocation.ConsumedBytes and the lot's AvailableBytes/ConsumedBytes in the same
  transaction as journal, ledger, and checkpoint writes.
- Conditional updates guard against a balance changing before the projection write.
  Any mismatch or insufficient balance rolls back the complete batch.
- A retry of an already committed batch verifies the immutable payload and returns
  without applying projections a second time.
- Legacy collector usage events with both IDs zero retain their existing journal/ledger-only
  behavior for compatibility. A usage event with only one ID is rejected.

Focused tests cover two-direction aggregation, exact retry without double application,
insufficient credit rollback, and group mismatch rollback. These tests are part of the
Stage D database CI filters.

This is an incremental transaction boundary, not the completed RADIUS fold protocol:
the allocation-scoped final sample still needs a mapper that supplies the exact IDs,
and the sample, both directional events, their ledger rows, accepted baseline, and
retirement fold completion are not yet bound by one end-to-end proof. Do not connect
this helper to live RADIUS authentication or mark retirement folds complete until that
proof and recovery protocol are implemented and tested.

## Multi-group quota scope foundation

The quota schema now supports an explicit `QuotaGroupScope` relation: one quota may cover multiple selected groups. Client opt-in remains represented by the existing per-account `QuotaAllocation`; a group is eligible only when the authenticated connection group is included in that quota scope. RADIUS candidate resolution and debit-target preflight both honor the explicit scope relation.

For backward compatibility, a quota with no `QuotaGroupScope` rows continues to use its legacy `Quota.GroupID`; a legacy allocation with a non-zero `GroupID` remains restricted to that group, while `GroupID=0` permits the explicit multi-group scope to decide eligibility. This is additive and does not rewrite existing quota rows.

This change establishes group eligibility only. It does not yet implement renewal chains, fallback between separately granted quota records, owner-bound depletion transitions, disconnect enforcement, or reseller dashboard warnings. A depleted quota must never borrow another owner’s balance or another group’s quota. Those runtime transitions remain gated until renewal and exhaustion are implemented with atomic ledger and session-state updates.


### Same-group quota fallback ordering

When a client has multiple active quota allocations covering the same group, candidate resolution returns them in deterministic creation order: the oldest quota first, then quota ID as a stable tie-breaker. Quota names are user-defined and never participate in ordering. The legacy QuotaAllocation.Priority field is not used to override this rule. This resolver only establishes order; it does not yet execute renewal, debit, exhaustion, or disconnect transitions.
