# Quota Stage D — RADIUS eviction saga and durable side-effect fence

## Status

Design checkpoint only. This document does not change the RADIUS runtime, accounting rules, nftables, daemon behavior, or any VPS.

The free-slot reservation model now proves token-scoped ownership changes in isolation. It does not make user-limit eviction reversible: the live allocator still has destructive effects that cannot be compensated by restoring Go maps.

## Audit conclusion

The current RADIUS allocator and accounting paths expose three classes of effects:

1. **Reversible in-memory state** — station-to-IP claims, station timestamps, pending leases, and session-map ownership. These can be changed only under the RADIUS mutex and fenced by exact owner/version/token snapshots.
2. **Durable quota/accounting state** — final traffic samples, folded usage, authenticated lifetime records, and binding-session state. These require database transactions and idempotency keys; restoring an in-memory snapshot cannot undo them.
3. **External effects** — nftables packet-match changes, legacy accounting removal/reset, and tunnel termination. These are not transactionally coupled to SQLite and must be represented as retryable desired state or durable work.

The current legacy eviction path reads and resets counters, folds traffic, removes accounting, and kills the victim tunnel. A failure between any two of those operations can leave an ambiguous state. A map-only rollback is therefore insufficient.

## Non-negotiable invariants

- A reservation token owns only the exact IP reservation carrying that token.
- A victim identity is a complete session lifetime, not merely protocol + IP. It includes the durable session key or equivalent unique lifetime token, group ID, client identity, and owner version.
- Every delayed worker rechecks that the victim lifetime is still the one it was created to retire. It must not act on a newer owner that reused the IP.
- The replacement owner is not visible to authentication until its identity and ownership decision are durable.
- A victim is not terminated before the replacement lifetime and retirement intent are durably committed.
- Every retirement step is idempotent and has a durable completion marker.
- No legacy and Stage D packet-accounting rules may count the same traffic simultaneously.
- Group ID is the only business-level scope for admins/resellers. The technical `inboundId` remains the existing group identifier; no separate inbound permission or assignment layer is introduced.

## Proposed durable records

The exact schema is a follow-up implementation task. The durable model must express at least:

### Allocation transaction

- `reservation_token` — unique opaque token for this allocation attempt.
- `new_session_key` — unique authenticated lifetime key for the replacement.
- `new_owner_version` — monotonically increasing owner generation for the IP.
- `ip`, `protocol`, `group_id`, `client_identity` — immutable replacement identity.
- `prior_owner_session_key` and `prior_owner_version` — exact victim snapshot, nullable for a free slot.
- `state` — planned, reserved, persisted, committed, aborted, or failed-recovery.
- timestamps and bounded error/retry metadata.

### Victim retirement intent

- `intent_id` — stable idempotency key.
- `victim_session_key` and `victim_owner_version` — immutable victim lifetime fence.
- `victim_ip`, protocol, group, and client identity — audit context, not identity substitutes.
- `counter_generation` and `counter_sample_id` — identify the exact final cumulative sample.
- `traffic_fold_state` — pending/applied, with a unique sample application key.
- `accounting_detach_state` — pending/applied.
- `tunnel_termination_state` — pending/applied/not-applicable.
- `state`, attempt count, last error, created/updated timestamps.

The allocation commit and creation of the victim retirement intent must be one SQLite transaction. If the replacement is committed without a corresponding victim intent, the victim can be orphaned; if the intent exists without a committed replacement, a worker could terminate a still-authoritative session.

## Transaction and worker protocol

### A. Read-only planning

Under the in-memory lock, snapshot the candidate IP owner, station claims and timestamps, pending lease, and exact victim lifetime. Route/liveness probes and database I/O remain outside the lock. The plan is rejected if the candidate is ambiguous.

### B. Provisional reservation

Under the lock, install a token-scoped provisional reservation only after comparing every captured mutable field. Do not delete the victim, reset counters, change nftables, or terminate a tunnel.

### C. Durable prepare

Outside the lock, in one SQLite transaction:

1. Verify the prior durable owner still matches the planned victim lifetime/version.
2. Persist the replacement authenticated lifetime.
3. Persist the allocation transaction and the victim retirement intent, if there is a victim.
4. Enforce uniqueness for active ownership of the IP and idempotency keys.

A conflict aborts the prepare. The caller then performs token-checked in-memory rollback. It must not try to reverse any external effect because none has run yet.

### D. In-memory commit

Under the lock, compare the reservation token, prior owner version, station claim set, station timestamps, and pending lease against the captured plan. Publish the new owner only if all fences still match.

If the compare-and-swap fails after durable prepare, mark the durable allocation attempt for recovery/abort using its exact token; never overwrite the newer in-memory owner. A recovery worker must reconcile the durable prepared record before the IP is offered again.

### E. Victim retirement worker

A worker claims the durable intent with a lease/claim token, then performs each step independently:

1. **Final traffic sample:** read the victim's cumulative counter generation without resetting it. Persist the sample under a unique sample ID and apply the traffic fold exactly once. If the process crashes after applying the fold but before marking completion, replay must detect the same sample ID and not bill twice.
2. **Detach accounting:** request removal of only the victim's packet-match binding. The operation must be generation/session fenced. It must never reset or delete shared cumulative named counters while a newer session still references them.
3. **Terminate tunnel:** invoke the protocol-specific termination only after verifying that the victim session key/version is still the target. An IP-only kill is forbidden when the address may already belong to the replacement.
4. **Complete:** mark the intent complete only after all required steps are confirmed. Transient errors remain retryable and visible; permanent ambiguity remains quarantined for operator review.

A worker must be safe to run concurrently, after process restart, and more than once. Its lease is only a work-claim optimization; correctness comes from database idempotency keys and victim-generation fences.

## Critical legacy-accounting blocker

The existing legacy helper `ReadAndResetClientCounters` combines observation with destructive reset. If the process crashes after reset but before the traffic fold is durably committed, bytes can be lost. If it retries a fold without an idempotency key, bytes can be billed twice.

Therefore:

- Do not migrate accept-eviction to the outbox while it still depends on an unprotected read-and-reset operation.
- First establish a durable, idempotent final-sample protocol for legacy counters, or complete and validate the generation-fenced Stage D counter cutover for that traffic path.
- Do not run legacy reset and Stage D cumulative sampling concurrently.
- Until that gate is met, keep the current runtime behavior unchanged and do not claim that eviction rollback is implemented.

## Crash-point acceptance matrix

| Crash point | Required recovery behavior |
|---|---|
| Before durable prepare | Expire/rollback only the matching provisional reservation; old owner remains authoritative. |
| After prepare, before in-memory commit | Reconcile the prepared token; do not offer the IP to a different owner until resolved. |
| After in-memory commit, before worker claim | Durable retirement intent remains pending and is discovered after restart. |
| After counter sample, before fold | Replay the same sample ID and fold once. |
| After fold, before completion marker | Idempotency key proves the fold already happened; do not bill again. |
| After accounting detach, before marker | Reconcile actual desired state; detach is idempotent and must not remove a newer generation. |
| After tunnel termination, before marker | Recheck exact victim lifetime; repeated termination is harmless or recorded as already absent. |
| During IP reuse / delayed Stop | Old lifetime's Stop/worker cannot release, detach, reset, or terminate the replacement lifetime. |

## Required automated tests before implementation

- Durable prepare is atomic: replacement lifetime and victim intent either both exist or neither exists.
- Two allocators cannot prepare competing owners for one IP.
- A stale prior-owner version cannot prepare or commit.
- Failed in-memory CAS after prepare is recoverable and never overwrites a newer owner.
- Worker claim lease expiry permits retry without duplicate side effects.
- Counter sample replay folds exactly once across crash/restart boundaries.
- Accounting detach for victim A cannot detach replacement B after IP reuse.
- Delayed Stop for A cannot release B or alter B's counters.
- Tunnel termination is fenced by exact victim lifetime and is not authorized by IP alone.
- Multiple sessions sharing one client/group counter pair do not detach the shared packet match until the final binding session is released.
- Full Go tests and race tests pass; no operational VPS is involved.

## Implementation order

1. Add durable allocation transaction and retirement-intent models/migrations plus database-level atomicity/idempotency tests.
2. Add a worker/claim protocol with fake side-effect adapters and crash-point tests.
3. Add a non-destructive, idempotent final counter-sample/fold contract for the currently active accounting generation.
4. Integrate the free-slot path first; it has no victim retirement.
5. Integrate pending-lease and stale-session reclamation only after their exact lifetime cleanup is durable.
6. Integrate accept-eviction last.
7. Only then consider live RADIUS lifecycle integration and protocol-specific tests.

## Explicit non-goals

- No production RADIUS allocator changes in this checkpoint.
- No nftables, daemon, firewall, or VPS changes.
- No public release or main-branch changes.
- No conversion of admin/reseller workflows to a separate inbound concept.
