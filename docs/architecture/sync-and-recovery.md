---
title: Sync and recovery
---

# Sync and recovery

How the indexer catches up from a cold start, transitions to real-time
mode, and recovers from connection drops.

## One path forward

`Indexer.catchUp` is the only code that advances the indexed height. It runs

- once at startup, through `sync`, which first loads the pillar cache;
- after every subscription event;
- every 30 seconds (`livePollInterval`), in case the subscription goes silent;
- after a lost subscription, before resubscribing.

Subscription events are only a wake-up. Their content is not used, so a
missed or duplicated event cannot create a gap.

## Catch-up

```go
for {
    tip := latest indexed momentum                       // wrapped in withRetry
    frontier := LedgerApi.GetFrontierMomentum()          // wrapped in withRetry
    if tip.Height > frontier.Height { return }           // the node is behind
    if tip.Height == frontier.Height {
        if tip.Hash == frontier.Hash { return }          // caught up
        rollbackReorg() or return; continue
    }

    for _, m := range GetMomentumsByHeight(tip.Height+1, 100) {
        if m.Height != tip.Height+1 { return error }     // never skip a height
        if m.PreviousHash != tip.Hash { rollbackReorg() or return; break }
        processMomentum(m)                               // wrapped in withRetry
        tip = m
    }
}
```

Key properties:

- **Batches of 100**, processed one momentum at a time and in order, which
  makes `MAX(height)` a reliable cursor.
- **Every momentum must build on the stored tip.** Height and previous hash
  are both checked before anything is written.
- **One writer at a time.** Each momentum's transaction takes a database lock and
  checks that the stored tip is still its predecessor. If another process moved
  the tip, for example a [backfill](#backfill), `catchUp` reads it again.
- **Genesis.** An empty database starts at height 1. Genesis has its own block
  type (`BlockTypeGenesisReceive = 1`) and uses the same code path.
- **Cached data** (sentinels, projects, bridge) is refreshed by its own loops,
  not by the catch-up.

## Chain reorganizations

A Zenon node can replace its most recent momentums, up to 30 of them, when it
switches to a stronger branch. `catchUp` notices because the next momentum does
not build on the stored tip, or because the node's frontier has the same height
as the stored tip but another hash. `rollbackReorg`
([`internal/indexer/reorg.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/reorg.go))
then:

1. Fetches the node's last 60 momentums up to the stored tip (`undoWindow`). If
   they do not include another momentum at the tip's height, nothing is rolled
   back.
2. Compares them with the stored ones and finds the newest one both have.
3. Calls the SQL function `rollback_momentums(height)`, which restores every
   table the per-momentum transaction writes to its state at that height. In the
   same transaction it stores the affected balances and tokens as the node now
   reports them, because the old copies may include the abandoned branch.
4. Returns to the catch-up, which indexes the new branch.

One pass of `catchUp` rolls back at most once. If the node does not confirm the
reorganization in step 1, or another one shows up in the same pass, `catchUp`
logs a warning and waits for the next momentum or poll. This keeps several nodes
behind one URL, or a proxy with stale answers, from undoing valid momentums or
keeping the indexer busy without a pause.

The undo data is in [`momentum_undo`](../schema/momentum_undo.md). It is
recorded only for momentums within 60 of the node's frontier, so a deep initial
sync does not pay for it.

The rollback refuses to run, and the indexer stops advancing with an error, if

- the node and the database share no momentum in the last 60 heights (wrong
  network or an unrelated fork), or
- the undo log does not reach back far enough. That can happen if the stored
  tip was already on an abandoned branch when migration 019 was installed. The
  fix is a reindex.

Clients of the [streaming API](../api/index.md) see the affected heights again,
with new hashes.

## Subscription session

`runSubscriptionLoop` runs one `runSubscriptionSession` after another, with a
`sync` in between. A session subscribes with
`SubscriberApi.ToMomentums`, runs `catchUp`, and waits for the next event or
poll. It ends when:

- the context is cancelled;
- the subscription reports an error or its channel closes;
- a restart signal arrives on `restartSubCh`;
- `catchUp` fails after its retries.

## Reconnect handling

The SDK owns the WebSocket lifecycle. Two callbacks are registered for each
client:

- `AddOnConnectionEstablishedCallback` signals `restartSubCh`, so the session
  ends and a new one starts on the fresh connection.
- `AddOnConnectionLostCallback` logs a warning. The SDK reconnects
  automatically.

```mermaid
sequenceDiagram
    participant SDK as SDK
    participant Sub as runSubscriptionSession
    participant Loop as runSubscriptionLoop
    participant Sync as sync()

    Note over SDK,Sub: connection alive
    SDK->>Sub: momentum events
    Sub->>Sub: catchUp

    Note over SDK: connection lost
    SDK->>SDK: reconnect
    SDK->>Sub: subscription channel closes / restart signal
    Sub-->>Loop: return (err or nil)
    Loop->>Sync: catch-up
    Sync-->>Loop: done
    Loop->>Sub: new session
```

## Retry helper

`withRetry` in
[`internal/indexer/retry.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/retry.go)
wraps RPC + DB calls in the catch-up loop:

- 6 attempts.
- Exponential backoff starting at 500 ms, capped at 30 s.
- Cancellable via ctx.
- Returns `fmt.Errorf("%s failed after %d attempts: %w", label,
  attempts, lastErr)` on giveup.

Wrapped sites: loading the stored tip, `GetFrontierMomentum`,
`GetMomentumsByHeight` and `processMomentum` as a whole. The RPC calls inside
`processMomentum` are not wrapped individually: any failure fails the momentum,
nothing is written, and the momentum is retried.

## Backfill

Two parallel paths for filling gaps in `momentums`:

- `BACKFILL_ON_STARTUP=true` runs `Indexer.Backfill` at startup, before
  entering the main sync loop.
- `cmd/backfill` runs the same code path standalone, against a
  running indexer.

The backfill query identifies both "missing height" gaps and
"incomplete momentum" rows (`tx_count > 0 AND actual_account_blocks <
tx_count`). An incomplete momentum only gets the blocks it is missing. Heights
that cannot be repaired are logged, and the backfill then returns an error.

If there is anything to repair, the backfill holds the momentum lock for its
whole run, on a connection of its own besides the pool, so a running indexer
waits. It first rolls back the momentums in the
undo log, whose row copies predate the repair. The catch-up indexes them again.
See
[`docs/operations/backfill.md`](../operations/backfill.md).

## What can go wrong

- **Node returns stale data.** The indexer follows the node. If the
  node is on a stuck fork, the indexer's `MAX(height)` reflects that.
  Detection: compare against a second node.
- **Per-momentum batch failure.** Transaction rolls back, sync retries
  the height. If the same height keeps failing, the data is genuinely
  bad — open an issue.
- **The node switched branches.** Handled automatically; see
  [Chain reorganizations](#chain-reorganizations).
- **DB connection pool exhaustion.** Goroutines acquire connections;
  if `pool_size` is too small under load, ops time out. See
  [`docs/operations/failure-modes.md`](../operations/failure-modes.md).
