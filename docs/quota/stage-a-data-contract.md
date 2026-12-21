# Quota Stage A — persistence contracts

This stage adds persistence shapes only. It does not activate accounting, collectors,
quota APIs, UI, background workers, or migrations on an operational server.

## Identity and attribution

- `CollectorSource` identifies a source on a panel/node.
- `CollectorGeneration` fences a process lifetime or recreated counter/rule.
- `CollectorJournal` stores source facts before financial interpretation.
- `CollectorReconciliation` records missing/ambiguous source history as evidence, never as estimated billable usage.
- `EventKey` is unique within source + generation.
- `Sequence` is unique within source + generation + stream. A stream is the source's
  independently ordered counter/session (for example one SSH session).
- `GroupID` is the canonical inbound/group identifier. No second group hierarchy is
  introduced by this schema.
- `ClientIdentity` remains the raw source identity until resolved to Account.

## Durable batch contract

A collector must insert its `CollectorBatch`, all corresponding
`CollectorJournal` rows, and its `CollectorCheckpoint` update in one DB transaction.
A source may be acknowledged or reset only after that transaction commits. A committed
batch is replayable; a batch that did not commit is not acknowledged. This schema alone
does not make an in-memory source counter durable.

The current SQLite connection uses WAL + synchronous=NORMAL and does not enable
foreign keys globally. Stage A deliberately does not change those global settings.
These models therefore do not claim power-loss durability or enforced relational
foreign keys. Those require a separately reviewed connection-level change and
fault-injection tests before any collector is enabled for financial accounting.

## Financial contract

- `Quota` is a named policy owned by an Admin or Reseller. `DefaultAllocationBytes` is the per-account default; daily/monthly/yearly values are caps, and speed values are bytes per second.
- `QuotaCreditLot` preserves grant lineage. A transfer creates a child lot and
  retains the origin/parent chain; historical grant amounts are not rewritten.
- `QuotaAllocation` is unique per (quota, account); one account may belong to
  multiple different quotas. Renewal counters and expiry are allocation-scoped.
- `QuotaAllocationSource` stores the exact byte slice funded from each
  `QuotaCreditLot` into an allocation. `AssignedBytes`, `ConsumedBytes`, and
  `ReturnedBytes` are updated transactionally; the sum of source assignments
  minus returns must equal the allocation assignment, and source consumption must
  equal allocation consumption.
- Core, RADIUS, and NFT usage must debit the original source slice(s). A reduction
  or release returns only the unused amount to those same source lots. Funding and
  refund slices also receive append-only ledger evidence.
- Missing or incomplete source provenance is not reconstructed from the oldest
  currently-active lot. Such usage remains unmapped, and a refund is rejected until
  the exact source history is established. Stage G writes source slices for the
  allocations it migrates because that migration creates a known source lot.
- `QuotaLedgerEntry` is append-only. Every financial effect has a stable unique
  `IdempotencyKey`; retries must return the existing effect rather than append again.
- `QuotaOperation` is the idempotency envelope for grant/revoke/transfer/renewal/
  allocation/release operations.
- `QuotaPendingUsage` references one source event. Resolution changes attribution,
  not source-event identity, and must not create a second usage event.

## Transaction boundary

The future service layer must keep each financial operation's operation record,
ledger effects, lot/allocation balance projections, and final operation state in one
short SQLite transaction. Collector ingestion is a separate transaction. No network
I/O may occur inside either transaction. All byte quantities are signed 64-bit integers;
GiB conversion belongs only at presentation boundaries.

## Explicit non-goals / gates

- No Exactly Once or generic At Least Once guarantee is asserted.
- No Collector is enabled by these models.
- No source ACK/Reset implementation is included.
- No live data backfill or legacy quota conversion is included.
- No rollback/replay implementation is included.
- No change is made to SQLite synchronous mode or foreign-key policy.
- Ledger immutability is guarded by GORM hooks and SQLite triggers in the panel
  initializer; raw DB access with triggers disabled remains outside the contract.
