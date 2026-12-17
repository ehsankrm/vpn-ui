# Stage D — Prepared RADIUS allocation recovery boundary

Status: design checkpoint only. This document records the current kernel identity gap and the recovery contract required before live RADIUS integration. It changes no runtime behavior.

## Verified current behavior

The current branch has two related but distinct durable mechanisms:

1. The RADIUS allocation saga stores a reservation token, new session key, group, NAS identity, client identity, IP, prior owner/version, and a `KernelRulesState` marker. Its prepare operation is database-only; commit requires the recorded external-effect steps.
2. The NFT quota session coordinator persists authenticated session/binding state and reconciles desired packet-rule state to nftables. Rule revisions are acknowledged only after the manager reports successful application.

The existing NFT quota packet rules are **not** a durable identity for one RADIUS allocation:

- Counter names are derived from generation key + group ID + client identity + protocol.
- The packet match itself is IP + direction + named counter in the existing accounting chain.
- The rule binding does not contain the RADIUS reservation token, new session key, or owner version.
- The database NFT binding tracks session keys separately, but that does not make the corresponding kernel rule prove which RADIUS allocation installed it.

Consequently, a matching IP/counter rule or a non-pending `KernelRulesState` marker cannot, by itself, prove that the exact prepared RADIUS allocation owns the kernel state after a process crash.

## Recovery safety rule

Never infer an external effect from its database acknowledgement alone. Recovery must inspect kernel state and match it against an immutable, transaction-specific identity. If the kernel cannot prove either the exact new owner or the exact absence of that owner, leave the transaction unresolved and fail closed for that IP; do not silently commit, abort, or offer the IP to another client.

## Required kernel correlation identity

Before implementing a recovery classifier, define a kernel-visible allocation identity containing at least:

- reservation token (or a collision-resistant digest of it);
- new session key (or a collision-resistant digest);
- IP address;
- group ID and protocol;
- owner version / allocation generation.

The identity must be represented in state that can be inspected after restart, not only in process memory or SQLite. A candidate representation may be a uniquely tagged nftables rule/comment or a dedicated nftables set/map element, but the exact representation must be verified against the supported nft versions and the existing accounting-chain semantics before implementation.

The inspection path must return one of three explicit outcomes:

- `exact_match`: exactly one kernel object matches the full expected identity;
- `definitely_absent`: a successful, complete kernel inspection proves no object for that identity exists;
- `ambiguous_or_unavailable`: command failure, malformed/incomplete output, duplicate identity, conflicting owner, or insufficient metadata.

A failed nft listing is never evidence of absence. An IP-only match is never an exact match.

## Prepared transaction recovery matrix

| Durable transaction | Kernel inspection | Recovery decision |
|---|---|---|
| Prepared; kernel step still pending | exact new identity | Do not assume step order was followed; validate all other required effects and reconcile through an explicit recovery transition |
| Prepared; kernel step still pending | definitely absent | Safe to continue only through an idempotent apply operation, then inspect again |
| Prepared; kernel marker says applied | exact new identity | Candidate for commit after checking prior-owner effects and owner/version CAS |
| Prepared; kernel marker says applied | definitely absent | Marker is stale; reapply idempotently and verify, or keep unresolved on error |
| Prepared | ambiguous/unavailable | Keep prepared, block reuse of the IP, emit actionable diagnostic |
| Committed | exact committed identity | Consistent; no ownership mutation |
| Committed | absent or conflicting identity | Reconciliation incident; do not rewrite ownership based on guesswork |

The first row is intentionally conservative: a kernel object appearing before its marker may be a crash between the external command and the database acknowledgement. It can only be adopted if its transaction-specific identity is exact and all other saga invariants are satisfied.

## Required crash-point tests

Use a fake kernel inspector/manager with explicit identity records, then add a Linux integration test where the environment permits:

1. Crash after SQLite Prepare and before any nft command.
2. Crash after nft apply succeeds but before `MarkRadiusAllocationStep`.
3. Crash after the marker commits but before `CommitRadiusAllocation`.
4. Crash after ownership commit but before RADIUS Access-Accept is sent.
5. Retry recovery repeatedly; the result must be idempotent.
6. Two prepared transactions for different tokens must never claim the same IP.
7. A stale rule for the same IP/client/group but a different token or owner version must not be adopted.
8. nft inspection failure or malformed output must never be treated as absence.
9. A delayed Stop/retirement for the prior session must not remove the new allocation's rule or counters.

## Implementation order

1. Keep the current saga and session coordinator disconnected from live RADIUS authentication.
2. Specify and implement the kernel correlation identity plus strict parser/inspector.
3. Add idempotent apply and exact-match/definitely-absent/ambiguous tests.
4. Implement a pure recovery classifier over the durable transaction snapshot and inspection result.
5. Test every crash point and cross-process retry/fencing behavior.
6. Only then connect recovery orchestration; live authentication remains a separate later gate.

## Non-goals

- No live RADIUS path integration in this checkpoint.
- No changes to production VPSs, daemon configuration, or live nftables rules.
- No release or change to `main`.
- Admins and resellers continue to operate through groups; the existing inbound/group ID remains the same concept.
## Source audit: existing rule manager boundary

The implementation audit confirms that the current generic quota rule manager is intentionally client/group scoped, not RADIUS-allocation scoped:

- `NftQuotaRuleBinding` contains client identity, group, generation, protocol, IP, and the two cumulative counter names; it has no reservation token, session key, or owner version.
- `AddQuotaClientAccounting` creates/reuses shared generation-scoped counters and installs one packet match per tunnel IP. Concurrent sessions for one client/group intentionally feed the same cumulative counter pair.
- `ensureNftQuotaRule` installs a plain IP-match + named-counter rule. It does not attach a transaction-specific comment or metadata tag.
- `quotaRuleHandlesFrom` locates rules by textual counter name + IP/direction and returns handles; it cannot establish which RADIUS allocation created a matching rule.
- The session coordinator persists authenticated session keys in SQLite and reconciles desired revisions, but the kernel rule itself is still not correlated to that immutable session key.

This means the existing generic API must not be retrofitted with a single allocation token: doing so would break its deliberate shared-counter/multi-session semantics. The safer future design is a separate allocation-scoped rule API, or an explicitly optional allocation identity with carefully preserved generic behavior. Its inspector must parse structured nft output and verify both the exact tag and the expected packet expression (IP, direction, and counter); checking a comment alone is insufficient if the rule body can differ.

The current CI workflow runs on Ubuntu 24.04 and already selects `nft_quota_rules*.go`, RADIUS allocation saga files, and their tests. New isolated parser/identity tests can therefore be included in the existing targeted workflow without adding a separate CI pipeline.


## Allocation-scoped nft rule implementation checkpoint

The branch now contains an isolated Linux-only allocation rule API, still disconnected from live RADIUS authentication and the generic shared-counter manager:

- NftQuotaAllocationIdentity derives an opaque deterministic comment from reservation token, session key, owner version, protocol, group ID, and IPv4 host address. Raw tokens and session keys are not written into nftables comments.
- The strict JSON classifier and read-only inspector distinguish exact match, definitely absent, and ambiguous/unavailable. Exact matching validates the comment and packet expression (IP, direction, named counter), not the comment alone.
- The installer adds the two directional rules only after a complete inspection proves absence. It fails closed on command errors, conflicting same-IP rules, or incomplete output.
- The remover deletes only a handle obtained after exact identity verification. It never deletes by IP or comment alone.
- The replacer retires both prior-owner rules before installing either successor rule. It holds the same host-wide reconciliation lock for the entire old-to-new transition. Partial progress is retryable; ambiguous prior ownership blocks the transition.

The allocation-scoped installer/remover/replacer do not create, reset, or delete cumulative counters. They remain separate from the generic client/group API so concurrent sessions continue to share their intended cumulative counters.

These helpers are currently verified with fake-runner tests only. They are not yet wired into the durable RADIUS saga, and fake nft output does not replace a real Linux/nftables integration test. Before live integration, add kernel-backed tests for supported nft versions, counter object lifecycle, chain topology, and crash recovery at every transition boundary.


A successor allocation must also advance the durable owner version and use fresh directional counter names. Reusing the prior owner's counters would carry old bytes into the new session and corrupt quota attribution. The replacer rejects a non-increasing owner version or reused directional counters before issuing any nft command. Counter provisioning and safe retirement/folding remain separate prerequisites; the rule replacer itself never creates or deletes counters.
