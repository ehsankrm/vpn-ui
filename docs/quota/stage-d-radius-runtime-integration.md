# Quota Stage D — RADIUS runtime integration gate

## Status

The NFTables counter, durable binding, reconciler, snapshot adapter, and collector
contracts have focused tests. They are not yet wired into the live RADIUS session
lifecycle. This document records the integration boundary and the gates that must pass
before any runtime switch is made.

No production accounting path is changed by this document.

## Authenticated identity and group scope

A quota binding must be created only from the successful authentication/session record.
The IP address is a packet-match locator, never an identity source.

For RADIUS-backed protocols, the integration must carry all of:

- Protocol, normalized to the quota source's supported protocol name.
- The exact **group ID** resolved for that authenticated session. Admins and resellers
  operate on groups only; they must not be exposed to or asked to manage a separate
  "inbound" concept. In the implementation, the group's ID is stored in the technical
  `inboundId` field because each group maps to one inbound. Do not introduce a second
  group hierarchy or a second permission/assignment layer for inbounds.
- Client identity resolved from the same inbound's authenticated client record.
  A protocol-wide username lookup is insufficient because usernames may repeat
  across inbounds.
- The tunnel IP assigned to that session.
- A unique session key representing that particular authenticated session lifetime.

Missing or ambiguous identity, inbound, address, or session key must fail closed. It
must not fall back to IP-only attribution, a first-match username lookup, or a guessed
inbound.

## Session-key requirements

The binding-session table has a globally unique session key. Keys therefore must not
be only an IP address, because an address can be reused by a later session while the
previous released session row remains as history.

- L2TP/PPTP and other Accounting-Session-ID protocols may use a normalized protocol
  prefix plus the daemon's session ID, provided tests establish its uniqueness and
  stability across retransmissions and late Stop packets.
- OpenConnect is different: the auth path allocates the tunnel IP before ocserv sends
  useful accounting metadata. Its runtime record is currently keyed by IP, and its
  daemon Acct-Session-ID becomes available only on later interim updates. The quota
  integration must introduce a per-authentication lifetime identity and a durable
  recovery/mapping rule; it must not use `oc:<ip>` as the durable session key.
- Reconnect, IP reassignment, duplicate Start, duplicate Stop, late Stop, and daemon
  restart must not release or overwrite a newer session's binding.

## Lifecycle paths that must be migrated together

The existing RADIUS accounting lifecycle is broader than Acct-Start/Stop. A runtime
switch is incomplete unless all applicable paths use the same durable session
coordinator and preserve final cumulative deltas:

1. Successful authentication paths that allocate/record a session, including the
   OpenConnect PAP auth path.
2. Accounting-Start and retransmitted Start.
3. Interim-Update adoption/recovery after a panel restart.
4. Accounting-Stop, including stale Stop after an IP has been reassigned.
5. OpenConnect's auth-created session, interim heartbeat, adoption, and Stop checks.
6. CleanStaleSessions and protocol-specific stale-session sweeps.
7. User-limit eviction and client-disable/kill paths.
8. rbridge-managed local sessions where those protocols share the same RADIUS session
   store, without confusing their `cp:<protocol>:` keys with daemon session IDs.

A single missed teardown path can leave a durable session active forever; a single
IP-only cleanup can detach a newer owner's live packet match.

## Source audit findings (2026-12-17)

The current `radius.go` audit confirms the following live legacy accounting paths;
these are migration targets, not permission to switch them individually:

| Runtime path | Current legacy behavior | Stage D requirement |
|---|---|---|
| RADIUS Acct-Start | Adds legacy accounting for the tunnel IP | Attach using the exact authenticated group, client identity, and daemon session lifetime key |
| RADIUS Acct-Stop | Reads and resets counters, folds bytes, then removes accounting | Release only the matching durable session; preserve named cumulative counters |
| RADIUS Interim adoption | Recreates an in-memory session and adds legacy accounting | Adopt/recover the same durable session idempotently; never create a second lifetime |
| OpenConnect auth | Creates `oc:<ip>` session and adds legacy accounting | Persist a per-authentication lifetime key; IP must remain only a match locator |
| OpenConnect Interim/Stop | Learns daemon Acct-Session-ID after auth; Stop checks it against in-memory state, then resets/removes counters | Persist the daemon ID-to-auth-lifetime mapping so restart and late Stop are safe |
| CleanStaleSessions | Reads/resets, folds, and removes accounting for stale sessions | Release exact session keys and let the collector finish cumulative counter sampling |
| rbridge reconciliation | Adds accounting for new local sessions; resets/folds/removes vanished sessions | Use a separate, stable session namespace and exact release semantics |
| User-limit eviction | Resets/folds/removes the victim IP before reuse | Fence old and new session generations so late Stop cannot touch the new owner |
| OpenConnect route reclaim | Deletes the IP-keyed session and removes accounting when route probe says stale | Reconcile against durable session state and retain final counter delta |

Additional constraints found in the implementation:

- `RestartRadius` preserves the in-memory map, but a full process restart recreates
  it. Interim adoption is therefore a real recovery path, not an optional optimization.
- OpenConnect auth is the first point where the panel knows the allocated tunnel IP,
  but the daemon Acct-Session-ID arrives later. The current `oc:<ip>` key and the
  in-memory `acctID` guard do not constitute a durable session-lifetime identity.
- Several legacy cleanup paths operate by protocol/IP rather than a durable session
  key. They must be converted together; otherwise a late cleanup can release the
  packet match now owned by a newer session using the same address.
- Admin/reseller permissions, assignments, dashboards, and quota reports must use
  the group as their only business-level scope. The technical `inboundId` is the
  group's existing identifier, not a second object or permission layer.

## Counter ownership and cutover

The current legacy paths use `AddClientAccounting`,
`ReadAndResetClientCounters`, and `RemoveClientAccounting`. Stage D uses named
cumulative counters and removes packet matches without resetting those counters.

These two accounting modes must not be active on the same traffic path at once:
parallel legacy and Stage D rules can double count, while a legacy reset can destroy
the cumulative source history expected by the Stage D collector.

The cutover must therefore be explicit and generation-fenced:

- Establish and validate the Stage D generation, ruleset identity, and baseline before
  any Stage D snapshot is billed.
- Ensure exactly one packet-accounting rule set counts each direction for a given
  protocol/IP at a time.
- Stage the final legacy counter delta before disabling/removing legacy accounting.
- Do not reset or delete Stage D named counters during session release; only detach the
  session's packet match after the last live session is released.
- Preserve the existing legacy billing projection until a tested migration boundary
  proves that the new collector owns the full delta without overlap or gap.
- On any ambiguous state or failed reconciliation, retain durable intent and fail
  closed; do not fall back to destructive counter reset.

## Required automated tests before runtime activation

- Identity lookup is scoped to the exact authenticated inbound; duplicate usernames
  across two inbounds resolve to the correct distinct client identities.
- Missing email/client identity or unresolved inbound cannot create a quota binding.
- Duplicate Start is idempotent and does not create another live binding session.
- Multiple legitimate sessions for one client/group share the expected cumulative
  counter pair while retaining independent session keys.
- Releasing one of several sessions leaves the packet match active; releasing the last
  detaches it but preserves named cumulative counters.
- Late Stop from a previous owner after IP reassignment cannot release the new owner's
  session or alter its counters.
- Reused IP with a different owner creates a new history row and new counter identity.
- OpenConnect auth, first Interim-Update, daemon session-ID adoption, restart recovery,
  reconnect, and stale Stop are tested as one lifecycle.
- CleanStaleSessions, eviction, disable, and rbridge reconciliation all release the
  exact session keys they own.
- Failed nft apply/remove leaves retryable desired state and never invokes legacy reset.
- A migration/cutover test proves no double-counted or missing bytes across the old/new
  accounting boundary for every supported protocol family.

## Activation gate

Do not wire the coordinator into the live RADIUS path until the identity and session-key
contracts above are implemented, all lifecycle paths are migrated, and the cutover tests
pass. Unit tests for the coordinator alone do not prove runtime integration. Do not
change operational VPS state or enable quota billing as part of this stage.


## Durable session identity design (2026-12-17)

The source inspection of `NftQuotaSessionCoordinator`, its database persistence
functions, and `RadiusService.handleAcct` establishes these implementation
constraints:

- `NftQuotaBindingSession.SessionKey` is globally unique and is retained after
  release. A key is therefore a lifetime identifier, not a reusable protocol/IP
  label. Reusing it for a different owner or binding correctly returns a conflict.
- `Attach` is idempotent for the same key and the same exact binding. It does not
  provide an alias/adoption operation for a later daemon identifier.
- The coordinator already supports multiple independent session keys sharing one
  client/group counter pair. Each tunnel IP remains its own packet-match binding.
- A release must name the exact lifetime key. IP-only release is prohibited.

### RADIUS protocols with Acct-Session-ID at Start

For L2TP/PPTP and other protocols whose Start packet contains a stable daemon
Acct-Session-ID, derive the durable key from a versioned, unambiguous encoding of:

1. protocol;
2. resolved group ID (the existing inbound ID);
3. NAS-Identifier (or another stable NAS identity if available);
4. daemon Acct-Session-ID.

The group must be resolved from the authenticated NAS identity or the session IP
before a binding is created. Empty session IDs, unresolved groups, or ambiguous
identity must fail closed. Retransmitted Start must derive exactly the same key.
Stop must derive/use the same identity and must never fall back to an IP-wide
release. Tests must cover duplicate IDs across protocols, groups, and NASes, plus
retransmission and stale Stop.

### OpenConnect auth-to-accounting adoption

OpenConnect needs a separate durable alias/lifecycle record because auth allocates
the tunnel IP before ocserv provides its Acct-Session-ID:

1. At successful auth, create a unique per-authentication lifetime token and
   durably associate it with protocol, group, client identity, and allocated IP
   before returning Access-Accept.
2. Attach the NFT binding using that auth lifetime token; do not use `oc:<ip>`
   as the durable key.
3. On the first Interim-Update, atomically bind the daemon Acct-Session-ID to the
   already-created auth lifetime. Repeated Interim packets for that same daemon
   session are idempotent.
4. On restart, recover the auth lifetime and daemon-ID alias from durable state.
   If the mapping is missing or ambiguous, do not guess from IP alone.
5. On Stop, resolve the daemon ID to the exact auth lifetime and release only that
   key. A late Stop for an earlier lifetime must not release a newer owner of the IP.

This requires a durable mapping/alias record (or an equivalent schema extension)
with uniqueness constraints for the daemon session identity and explicit lifetime
state. The current `NftQuotaBindingSession` row alone has no daemon-ID alias field,
and the in-memory `radiusSession.acctID` guard is not restart-safe.

### Lifecycle integration boundary

The session key contract must be threaded through Acct-Start/Stop, Interim
recovery, OpenConnect auth/adoption, stale-session cleanup, user-limit eviction,
client disable/kill, and rbridge-managed local sessions. These paths must share
the exact same durable lifetime token for attach and release. This design does
not authorize a partial runtime switch: legacy destructive counter reads/resets
remain in place until the complete generation-fenced cutover is implemented and
tested.


## Implementation checkpoint — durable OpenConnect auth lifetime groundwork (2026-12-17)

The database-only foundation has now been added and its focused tests are included
in the Stage D workflow:

- `NftQuotaAuthSession` stores a unique auth-lifetime key, protocol, existing group
  ID (the technical `inboundId`), NAS identity, client identity, canonical tunnel
  IPv4 address, active/released state, and timestamps.
- `CreateNftQuotaAuthSession` is idempotent for an identical active lifetime and
  rejects key reuse with changed identity, reuse of a released lifetime key, and
  a second active owner of the same protocol/group/NAS/IP tuple.
- `ResolveNftQuotaAuthSession` resolves active lifetimes by exact key only.
- `ReleaseNftQuotaAuthSession` retires only the named lifetime; it does not release
  by IP.
- SQLite lifecycle tests cover create, identical retry, resolve, conflicting IP
  ownership, identity mismatch, exact release, and safe IP reuse while preserving
  the old history row. Invalid IP and missing identity are also rejected.

**Important boundary:** this table is persistence groundwork only. The live
`RadiusService.handleAuth` OpenConnect PAP path does not yet create this row, and
the table is not yet atomically coupled to `NftQuotaBindingSession`. The current
OpenConnect auth path still records `oc:<ip>` in memory and starts legacy
`AddClientAccounting`. No claim is made that durable OpenConnect identity is live.

### Remaining integration work before OpenConnect can be considered migrated

1. Introduce a collision-resistant per-authentication lifetime key. It must not be
   derived only from the IP, username, or wall-clock timestamp.
2. Resolve the authenticated client identity against the exact group represented by
   the existing inbound ID; do not use a protocol-wide first-match username lookup.
3. Persist the auth lifetime before Access-Accept. If any later required step fails,
   roll back/release the exact just-created lifetime and reject the authentication;
   never return an accepted tunnel with an untracked lifetime.
4. Attach the NFT binding with that same lifetime key only when the Stage D generation
   is explicitly prepared for the complete cutover. Until then, preserve legacy
   accounting and do not run both accounting modes on the same traffic.
5. On first Interim-Update, bind the daemon Acct-Session-ID to the existing lifetime
   through the durable alias table. Duplicate Interim packets must be idempotent;
   alias conflicts must not fall back to matching by IP.
6. On Stop, resolve the alias to the exact auth lifetime, release that lifetime, and
   retire its auth record. A stale Stop must be harmless after the address is reused.
7. Recover active auth lifetimes and aliases after process restart before allowing
   their IPs to be reassigned. Missing/ambiguous mappings fail closed.
8. Add tests for persistence failure before Access-Accept, process restart between
   auth and first Interim, restart after alias creation, duplicate daemon IDs across
   NAS/group scopes, stale Stop after IP reuse, and auth/binding rollback behavior.

The latest CI run for the database foundation passed the focused NFT/race/SQLite
checks and the full Go test suite. This does not satisfy the runtime integration or
cutover gate above.


## Runtime call-graph audit — OpenConnect PAP and RADIUS lifecycle (2026-12-17)

A focused read of the current `web/service/radius.go` confirms the integration
boundary and several hazards that must be handled together:

- `RadiusService` currently has no injected DB handle or Stage D coordinator.
  `Start` initializes the in-memory maps; `listen` binds handlers and stores
  `runningRadius`. `RestartRadius` preserves the in-memory map but does not rebuild
  it from durable authenticated lifetimes. A process restart therefore loses the
  current OpenConnect owner map.
- OpenConnect PAP currently calls `getClientIP`; its allocator records an
  `oc:<ip>` entry in `s.sessions` while holding `s.mu`. The auth branch then adds
  legacy NFT accounting and returns Access-Accept. It does not write
  `NftQuotaAuthSession`.
- The allocator also has side effects beyond the map: station claims, pending leases,
  stale-session reclamation, eviction and legacy counter folding. Therefore rejecting
  after allocation because a later DB write failed is NOT safe unless a precise
  rollback/compensation path is designed and tested. A simple `delete(s.sessions)`
  would leak or corrupt those other state transitions.
- `handleOcservAcct` currently keys Interim/Stop by IP. Interim assigns
  `acctID` in memory; an unknown Interim may adopt a session after resolving email
  in the exact inbound. Stop checks the in-memory `acctID`, then destructively calls
  `ReadAndResetClientCounters`, folds traffic and removes legacy accounting.
- The current exact-inbound identity lookup returns email only. Inbound ID is the
  existing group ID; there must not be a second admin/reseller-facing inbound layer.

### Safe integration design constraints

1. Do not insert database I/O into `allocateBlockIP` or while `s.mu` is held.
2. Refactor allocation into an explicit reservation/result object so the auth handler
   can identify the exact allocation transition and compensate it if durable identity
   creation fails. Compensation must be conditional on the same allocation/lifetime
   token; never undo an IP that has since been reassigned.
3. Generate an opaque per-auth lifetime token using a cryptographically secure random
   source. Do not use IP, username, Calling-Station-ID, or timestamp as the lifetime
   key.
4. Resolve and retain the exact client identity and group before allocation. A
   duplicate username in another group must never be selected by a protocol-wide query.
5. Persist the auth lifetime before Access-Accept. The durable record and the in-memory
   owner must refer to the same token. If persistence fails, compensate the reservation
   and reject; if compensation cannot be proven safe, fail closed and retain a
   quarantined reservation rather than handing the IP to another owner.
6. Make first Interim alias adoption conditional on an exact active auth lifetime.
   If a process restarted after auth but before Interim, recovery must restore the
   active lifetime before accepting new allocations. If the mapping is ambiguous,
   do not adopt by IP alone.
7. Make Stop resolve the exact alias and retire only that lifetime. The existing
   destructive legacy counter path remains in force until a separate, generation-fenced
   accounting cutover is fully designed and verified.
8. Add concurrency tests for two simultaneous auths competing for one IP, persistence
   failure during allocation, auth->restart->Interim, alias creation->restart->Stop,
   stale Stop after IP reuse, and compensation racing with a newer owner.

This audit intentionally makes no runtime code change: the existing allocator's
multi-map and accounting side effects mean a narrow persistence call in the PAP
branch would create an unsafe partial integration. The next code change should
introduce the reservation/compensation boundary and its tests before wiring durable
auth records into production flow.
