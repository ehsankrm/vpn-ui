# Quota Stage B — Collector Engine and durability contract

## Scope

Stage B defines and tests the durable boundary between future source adapters and quota
accounting. It does not implement or enable Xray, SSH, NFTables, MTProto, or RADIUS
adapters. Those integrations remain in their later roadmap stages (C–F). No operational
source is registered or polled by this stage.

## Adapter / engine boundary

A source adapter implements `CollectorAdapter`:

- `Descriptor()` supplies stable source, node, instance, generation, process, and stream
  identity. A source key may not be silently rebound to another identity.
- `FetchBatch(ctx, cursor)` returns source facts only: batch identity, ordered journal
  events, the proposed checkpoint snapshot, and an opaque acknowledgement token.
- `FetchBatch` must not reset, consume, or acknowledge source counters. If a previous
  acknowledgement failed, it must replay that unacknowledged batch even if the supplied
  cursor already includes its committed sequence.
- `Acknowledge(ctx, token)` is called only after the database transaction commits.

A `CollectorEventMapper` is a separate accounting-layer boundary. It maps the source
facts into a `QuotaBatchCommit` by adding financial effects. The engine verifies that
the mapper did not change the source batch, checkpoint, or journal facts. Protocol
adapters therefore do not own quota attribution or financial policy.

The engine performs source reads and acknowledgements outside database transactions.
The commit transaction contains only local database work. If the commit succeeds but
acknowledgement fails, the engine returns `ErrCollectorAckPending`; a subsequent call
replays the same batch, verifies its complete stored payload, and retries the ACK without
duplicating journal or ledger rows.

## Batch identity and idempotency

- Batch keys are globally unique.
- Event keys are unique within source + generation.
- Sequence positions are unique within source + generation + stream.
- Ledger idempotency keys are globally unique.
- Reuse of a key with a different source payload, checkpoint snapshot, batch identity,
  or financial effect is rejected.
- A retry verifies the full journal payload and full ledger payload, not merely row counts
  or the presence of a key.
- Sequences must strictly advance beyond the committed checkpoint and within a batch.
  Sequence gaps are permitted because the source contract does not universally promise
  contiguous numbering; overlaps and duplicate positions are rejected.
- Batch, journal, ledger, and checkpoint writes commit or roll back together.

## SQLite settings and durability limits

Production opens SQLite with the exact DSN options in `database/db.go`:

```
?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=10000
```

Stage B tests reopen databases using the same DSN and assert:

- `PRAGMA journal_mode` = `wal`
- `PRAGMA synchronous` = `1` (`NORMAL`)
- `PRAGMA busy_timeout` = `10000` milliseconds

A successful SQLite transaction commit under WAL + NORMAL provides process-crash
recovery for the tested failure model. It does **not** guarantee that the most recent
committed transaction survives sudden power loss or storage-controller/cache failure:
NORMAL may omit a WAL sync on every commit. The database should remain structurally
consistent, but recent commits may be lost after power failure. Stage B does not claim
power-loss durability or perform a physical power-cut test. That would require a
controlled hardware/VM fault-injection environment and a separately approved durability
policy (for example evaluating FULL, storage flush semantics, latency, and recovery cost).

WAL also requires a filesystem with SQLite-compatible shared-memory/locking semantics;
network filesystems such as NFS/CIFS are not covered by this contract.

## Crash recovery evidence and limits

The process-crash test terminates a child process with `os.Exit(77)` at each write boundary.
The parent closes its setup connection before launching the child, waits for the child to
exit, opens a new SQLite connection, and checks the recovered database. It validates the
relationships and values across Batch, Journal, Checkpoint, and Ledger, plus
`PRAGMA integrity_check`, then retries the batch and checks the final graph again.

This is process termination and SQLite restart/reopen testing, not a simulation of power
removal, kernel crash, disk write-cache loss, or filesystem corruption.

## Deliberate non-goals

- No real source adapter or operational collector is connected.
- No source-specific ACK/reset implementation is included.
- No automatic retry scheduler, worker lifecycle, or source health UI is enabled.
- No guarantee is made about a source's own counter persistence until each future adapter
  defines and tests its source-specific read/ack/reset protocol.
- This stage does not close Stage C gates or authorize later stages.
