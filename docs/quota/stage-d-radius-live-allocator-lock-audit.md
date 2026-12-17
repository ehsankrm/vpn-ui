# Stage D — RADIUS live allocator lock audit

## Scope

This checkpoint records the live call graph and synchronization contract before any
attempt to connect the allocation reservation book to production authentication.
It is an audit only: it does not change runtime behavior, database state, nftables,
or tunnel lifecycle.

## Call graph

The live allocation path is:

1. PAP OpenConnect authentication in `RadiusService.handleAuth` calls
   `getClientIP(protocol, inboundId, username, station, nasPort)`.
2. Native MS-CHAPv2 authentication in `RadiusService.handleAuth` calls the same
   `getClientIP` method.
3. IKEv2 / EAP-MSCHAPv2 authentication in `radius_eap.go` calls
   `getClientIP` from the EAP accept path.
4. `getClientIP` resolves the existing group (represented by the technical
   `inboundId`), computes the account's allowed IP block, and calls
   `allocateBlockIP`.

There is no caller-side `RadiusService.mu` lock around these `getClientIP`
calls in the inspected authentication paths.

## Lock contract

`allocateBlockIP` acquires `s.mu` itself at entry and holds it until return.
Therefore its current callers must not acquire that mutex before calling it.
Any live CAS/reservation implementation must preserve this lock boundary or
introduce a separately named lock-held helper with audited callers; recursively
locking `s.mu` would deadlock.

While holding `s.mu`, the current allocator reads and mutates:

- `sessions`
- `pending`
- `stationIP`
- `stationSeen`

The lock currently serializes concurrent calls to `allocateBlockIP` within one
process, including free-slot selection and assignment. This does not provide
cross-process or restart durability.

## Side effects currently performed under the mutex

The allocator's OpenConnect stale-session reclaim path can remove session state,
report observed activity end, and remove nft accounting. The accept/eviction path
can delete a victim session, invalidate its tunnel, read/reset nft counters, fold
traffic, remove nft accounting, and trigger protocol-specific tunnel termination.
These effects are not a safe place to insert a database write after deleting the
prior owner.

The free-slot path now uses the pure `firstFreeBlockIP` selector, then calls the
existing `assign` closure. The selector itself is read-only, but the complete
allocator still prunes expired pending leases and performs assignment while holding
the service mutex.

## Reservation-book boundary

`allocationReservationBook` is an isolated in-memory CAS model. It has concurrency,
owner-version, station-claim, pending-lease, snapshot-detachment, and token-checked
rollback tests, but it is not injected into `RadiusService` and is not called by
any live authentication path.

The current `RadiusService` does not carry a durable allocation token/owner
version or a provisional reservation map. The database RADIUS allocation Saga
and retirement worker are also not wired into the live RADIUS auth path.

## Safe next step

Before production integration, decompose allocation into explicit phases:

1. Snapshot and build a read-only plan without external effects.
2. Reserve the candidate IP with an in-process token/CAS while preserving the
   existing mutex contract.
3. Persist the prepared allocation and retirement intent before retiring any
   previous owner.
4. Perform idempotent retirement effects and durably record each step.
5. Commit the new owner, then return Access-Accept.
6. Recover or abort incomplete reservations without allowing stale tokens to
   remove a newer owner's state.

Do not wire the current test-only reservation book directly into
`allocateBlockIP`. In particular, do not move database writes into the current
eviction block or hold `s.mu` across slow daemon/nftables/database operations
without a separate concurrency and deadlock design.

## Product terminology

Admins and resellers operate on groups only. The existing technical `inboundId`
is the group identifier in this path; this checkpoint does not create a separate
inbound permission or assignment layer.
