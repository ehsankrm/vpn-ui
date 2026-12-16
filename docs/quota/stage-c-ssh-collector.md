# Quota Stage C — SSH collector

## Scope

This stage adds the source adapter for the panel's built-in SSH relay. It does not
implement quota attribution or financial policy, register a production worker, alter
the traffic job, start an SSH listener, or connect to an operational server. The
CollectorEngine and Mapper remain separate Stage B contracts.

## Counter lifecycle when the worker is inactive

Constructing `NewSSHQuotaCollectorAdapter` or its internal adapter value does not
enable `sshManager.quotaTracking`. Adapter construction is inert and does not start
a worker. The legacy traffic projection therefore retains its original cleanup
behavior when no quota worker is polling: after it has reported an inactive account's
last delta, its next normal collection tick may prune the counter.

The quota worker (when implemented and explicitly started in a later stage) owns the
tracking transition through `sshManager.setQuotaTrackingActive(true)`. While tracking
is active, legacy collection does not prune a counter until its current total has
been durably staged by the quota adapter. Worker shutdown must occur only after its
final source snapshot has been staged; the lifecycle flag is not a substitute for
that final flush. Stage C does not start or register such a worker.

Automated lifecycle tests cover both sides: adapter construction without a worker
does not pin inactive counters in memory, while an explicitly active test lifecycle
retains unstaged bytes and prunes them only after durable staging. The legacy
`CollectTraffic` output and reset/consumption behavior are not changed.

## SSH source facts

The SSH gateway counts bytes at successful io.Copy writes. The adapter emits one
source event per non-zero direction and account/inbound pair:

- ClientIdentity: the authenticated account email.
- GroupID: the SSH inbound ID (the canonical inbound/group scope).
- Direction: up or down.
- Bytes: the positive byte delta observed by the gateway.
- EventKey and Sequence: unique within the SSH process generation and stream.

The adapter does not choose an owner, quota, allocation, multiplier, or ledger entry.
Those decisions belong exclusively to a later accounting Mapper.

## Non-destructive counter hand-off

SSH counters are now monotonic within a process generation. The existing legacy
CollectTraffic projection keeps its own watermark; the quota adapter maintains a
separate watermark. Reading the legacy projection can no longer Swap(0) and steal
bytes from the quota collector.

Before returning a new batch, the adapter writes the complete immutable source batch
and opaque ACK token to ssh_collector_pending_batches in one SQLite transaction.
Only after that transaction succeeds does it advance the adapter's in-memory captured
watermark. If the write fails, the next fetch sees the same counter delta.

There is at most one pending SSH source batch per source generation. Descriptor()
selects that batch's original generation after a process restart. FetchBatch() replays
the stored payload verbatim. Acknowledge() deletes the staged row only after the
engine's durable commit; repeating the same ACK after deletion is an idempotent success.
This keeps the spool bounded rather than retaining one audit row per polling interval.
The generic CollectorEngine then commits
Journal, Ledger, and Checkpoint atomically and invokes ACK only after commit.

## Crash and durability boundary

The process-crash test terminates a child process immediately after the source batch is
durably staged but before FetchBatch() returns. A fresh process, manager, and SQLite
connection recover the old generation's pending payload, commit it through the
CollectorEngine, validate Batch/Journal/Checkpoint/Ledger relationships and SQLite
integrity, then ACK it. A separate test covers a committed batch whose first ACK fails;
replay does not duplicate financial rows.

**Known source-side window:** the SSH gateway's live byte counters are in memory until
the adapter stages them. A process crash before the next successful FetchBatch()
therefore loses bytes accumulated since the previous durable snapshot. Once the spool
transaction succeeds, the batch survives process termination and can be replayed. This
stage does not claim zero-loss accounting for bytes that have not yet been snapshotted.
Closing that window would require durable writes on the data path or a separately
designed bounded-loss spool; writing SQLite synchronously for every forwarded chunk
would impose material throughput and latency costs and is not silently introduced here.

SQLite uses the production WAL + synchronous=NORMAL policy. As accepted in Stage B,
this protects the tested process-crash model but does not guarantee the latest commit
survives physical power loss or storage-cache failure.

## Verification and deliberate non-goals

- Source facts only; financial effects are supplied by a test Mapper.
- Per-account/inbound upload and download deltas.
- Monotonic sequence continuation after ACK.
- ACK failure and restart replay without duplicate Journal/Ledger rows.
- Child-process termination after durable source staging, database reopen, graph checks,
  and PRAGMA integrity_check.
- Concurrent counter readers exercised under the Race Detector.
- A local integration test starts the actual in-process SSH listener and a real
  `golang.org/x/crypto/ssh` client, authenticates through the server's password
  callback, opens real `direct-tcpip` channels, and transfers upload/download payloads
  through a loopback TCP echo target. A local SOCKS5 test endpoint replaces only the
  Xray egress; no external network or operational server is used. The test compares
  exact transferred byte counts with raw Collector Journal events and checks account
  and inbound identity separation.
- The local integration test does not exercise a production Xray process, actual
  internet egress, or an OpenSSH binary. No live quota Mapper, production
  scheduler/worker registration, or operational-server test is included.
- No main changes, merge, Release, or production-server action.
