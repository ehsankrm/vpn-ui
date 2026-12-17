# Stage D — RADIUS IP allocation reservation boundary

Status: design checkpoint only. No runtime behavior is changed by this document.

## Scope and invariants

The RADIUS allocator currently combines address selection, in-memory ownership changes,
legacy NFT accounting changes, traffic folding, and tunnel termination. A database write
for an OpenConnect authenticated lifetime cannot safely be inserted after that combined
operation: rejecting authentication after a persistence error would leave some of those
effects committed.

This design separates the allocator into a reservation transaction and explicitly
deferred effects. The existing inbound ID remains the group ID. Admins and resellers
continue to work with groups only; no second inbound-facing layer is introduced.

Required invariants:

1. A reservation has a cryptographically random lifetime key, protocol, group ID,
   authenticated client identity, and canonical IPv4 address.
2. A reservation is not an authenticated lifetime until durable persistence succeeds.
3. Persistence failure must not remove or rewrite a different live owner's session,
   station claim, pending lease, or traffic counters.
4. A rollback may undo only state still owned by that exact reservation token. It must
   never erase a newer reservation that reused the same IP or station key.
5. The RADIUS mutex protects only in-memory compare-and-swap operations. Database I/O,
   nft commands, route probes, traffic folding, and daemon termination run outside it.
6. Existing legacy accounting remains authoritative until a separate generation-fenced
   cutover is implemented. No simultaneous legacy and Stage D counting is allowed.

## Current allocator side-effect inventory

The current allocator performs these operations while holding RadiusService.mu:

| Branch | In-memory effects | External/destructive effects |
|---|---|---|
| Free IP | station claim, station timestamp, pending lease; OpenConnect session record | none on the direct free path |
| Idempotent PPP redial | refresh station timestamp and pending lease | none |
| Expired pending/ghost reclaim | overwrite station claim and pending lease | none directly |
| OpenConnect stale-session reclaim | delete old session | remove legacy NFT accounting |
| Accept eviction | delete victim session and invalidate activity | read/reset counters, fold traffic, remove legacy accounting, kill old tunnel |
| Deny | may already have pruned expired station claims/pending leases | none |

Rollback cannot be implemented by deleting only the OpenConnect session map entry.
The allocator may have changed other maps, deleted a prior session, reset counters,
folded quota usage, or terminated a tunnel before it returns.

## Target transaction shape

### Phase A — inspect and plan (read-only)

Under mu, capture the exact owner/version of every state item relevant to the chosen
slot and build an allocationPlan. The plan records the selected IP, reservation token,
station key, expected prior station owner, expected prior pending lease, and—if the
policy is accept—the exact victim session identity/version.

Do not mutate maps, probe routes, invoke nft, fold traffic, or terminate tunnels in this
phase. Route probes for OpenConnect stale candidates happen before taking mu; the
final plan must revalidate the candidate under the lock.

### Phase B — reserve (compare-and-swap)

Under mu, revalidate the plan and write a provisional reservation tagged with its
unique token. A competing auth that sees the same IP must fail/retry or observe the
existing reservation; it must not overwrite it.

The reservation result carries the token and immutable snapshot of prior in-memory
values needed for compensation. No old owner's session is deleted in this phase.
For OpenConnect, do not publish the new oc: session as authenticated yet.

### Phase C — persist authenticated lifetime

Outside mu, persist the OpenConnect lifetime using CreateNftQuotaAuthSession.
The session token is generated once per auth attempt with a cryptographically secure
random source (128 random bits). The current implementation exposes
`newAllocationReservationToken` and derives the durable key with
`allocationSessionKey(plan)` as protocol + canonical IP + lifetime token. The key is
therefore available before the in-memory commit and can be persisted in this phase.
A retry may reuse that key only for the same exact auth attempt; a new authentication
lifetime must receive a new token even when protocol and IP are unchanged.

If persistence fails, invoke token-checked rollback. If persistence succeeds, continue
to commit. A released key is never resurrected or rebound.

### Phase D — commit ownership

Under mu, commit only if the provisional reservation token still owns the selected IP
and its expected prior-state version still matches. Publish the OpenConnect session,
clear the provisional lease as appropriate, and record the reservation token on the
session. If ownership changed, do not overwrite the newer owner; release the just-created
durable lifetime and return an authentication failure.

### Phase E — deferred victim cleanup

Eviction is not a reversible reservation side effect. Only after the new reservation
and durable lifetime are committed may the old victim be retired. Before retiring it,
capture and fold its final legacy counter delta exactly once, then remove legacy
accounting and terminate the old tunnel. This phase needs a generation/owner fence so a
late Stop or cleanup for the victim cannot touch the new owner of the reused IP.

For OpenConnect, the daemon Acct-Session-ID alias is bound later by the first Interim
Update, and only to the exact active auth lifetime token. A stale Stop must resolve to
and release that exact lifetime, never the current IP owner.

## Safe implementation sequence

1. Introduce explicit plan/reservation/result structs and pure validation helpers. Add
   table-driven tests for owner snapshots, duplicate reservation, token mismatch, and
   IP reuse. No production path changes in this step.
2. Convert the free-slot path only. It has no victim cleanup and is the smallest path
   where compensation can be proven without attempting to reverse external effects.
   The pure reservation book now snapshots and compare-and-swaps the selected IP owner,
   station-to-IP claim, and pending-lease deadline together. Commit rejects if either
   station ownership or lease deadline changed after planning; rollback remains scoped
   to the exact provisional token. This remains a test model, not the live allocator.
3. Convert idempotent PPP redial and pending-lease reclamation with token-checked state
   updates. Preserve existing behavior and test concurrency.
4. Convert OpenConnect stale-session reclamation only after its old lifetime can be
   durably released and its final traffic delta is accounted for safely.
5. Convert accept-eviction last. Use a durable eviction intent/outbox or equivalent
   recoverable state so crashes between reservation commit, final counter fold, and
   daemon termination cannot leave ambiguous ownership.
6. Only after these steps, connect RADIUS PAP to durable auth-session persistence and
   attach Stage D bindings. Keep legacy accounting active until the generation-fenced
   cutover is independently tested.

## Required tests before runtime integration

- Two concurrent reservations for one free IP: exactly one owner wins.
- Independently generated lifetime tokens are opaque and distinct.
- The durable session key is available before commit and differs for two lifetimes
  reusing the same protocol/IP.
- Persistence failure: exact provisional reservation is rolled back; unrelated/newer
  owner and station claims remain untouched.
- Rollback races with IP reuse: rollback of token A cannot erase token B.
- Process restart with an uncommitted reservation: deterministic recovery/release.
- Process restart after durable auth-session creation: restore the active lifetime
  before the IP is offered to another client.
- Accept eviction crash points: before and after counter fold, accounting removal,
  lifetime release, and tunnel termination.
- Delayed Acct-Stop from victim A after IP reuse by owner B: B remains active and its
  counters are not reset.
- Repeated auth/Interim/Stop packets: idempotent lifetime and alias transitions.
- Run focused tests, race tests, and the complete Go suite; no operational VPS is used
  for these code-level tests.

## Explicit non-goals

- No changes to the RADIUS production path in this design checkpoint.
- No changes to live VPSs, daemon configuration, nftables rules, or public releases.
- No new admin/reseller-facing inbound layer; group ID remains the existing inbound ID.


## Implementation checkpoint — read-only free-slot selector

The live allocator now delegates only the free-slot choice to the pure
`firstFreeBlockIP` helper. It preserves the configured block order and reads the
occupied-IP snapshot without changing it. The existing `assign` closure remains the
only publisher of station claims, pending leases, and OpenConnect auth sessions.
This is intentionally a narrow behavior-preserving seam: it does not yet provide
reservation/CAS against concurrent live RADIUS requests, and it does not alter
idempotent redial, ghost reclaim, stale OpenConnect reclaim, or accept-eviction.
Focused tests verify first-free ordering, no-slot behavior, and input immutability.
