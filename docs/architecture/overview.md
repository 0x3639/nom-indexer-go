---
title: Architecture overview
---

# Architecture overview

The big picture: one indexer process, read-only REST API and MCP
processes, one Postgres database, and several independent work lanes.

## System context

```mermaid
flowchart LR
    node["Zenon node<br/>(WebSocket RPC)"]:::external
    idx["nom-indexer-go<br/>(cmd/indexer)"]:::core
    pg[(PostgreSQL<br/>37 tables)]:::core
    api["REST API<br/>(cmd/api)"]:::core
    mcp["MCP server<br/>(cmd/mcp)"]:::core
    web["explorer UI / SDK<br/>consumers"]:::external

    node -- "Subscriber + Ledger + Embedded RPCs" --> idx
    idx -- "writes" --> pg
    pg -- "reads" --> api
    pg -- "reads" --> mcp
    api -- "HTTP + JWT" --> web
    mcp -- "MCP + JWT" --> web

    classDef core fill:#3949ab,stroke:#1a237e,color:#fff;
    classDef external fill:#e0e0e0,stroke:#616161;
```

- The REST API server lives at `cmd/api` with HS256 JWT auth and
  Prometheus `/metrics` on a sidecar port. See [API](../api/index.md).
- The MCP server lives at `cmd/mcp`, uses the same repository/DTO
  contracts as the REST API, and exposes them as MCP tools/resources.

## Process layout

One Go process. Inside, the foreground sync/subscription loop and four
managed background loops share the same pgx connection pool; the SDK
also manages its own connection lifecycle:

| # | Lane | Cadence | Responsibility |
|---|---|---|---|
| 1 | Main sync / subscription | reactive | Initial catch-up, then real-time momentum subscription with auto-reconnect. Runs in the foreground of `Indexer.Run`. |
| 2 | Bridge sync | 1 min | Wrap + unwrap requests, bridge config (networks, admin, guardians, orchestrator/security). |
| 3 | Cached data sync | 5 min | Pillars, sentinels, accelerator projects + phases. |
| 4 | Cron loop | 10 min / 1 hr | Voting activity, token holder counts, daily stat snapshots. |
| 5 | SDK connection | reactive | Owned by the SDK; calls back into (1) on reconnect. |
| 6 | Sync watchdog | 30s | Drift detection (indexer-vs-znnd, znnd-vs-chain), automatic resubscribe on drift, node failover/failback when configured. Writes `indexer_sync_status` row. |

The main sync lane is the only one that processes momentums — the
others are independent maintenance lanes.

A `WaitGroup` in `Indexer.Run` makes shutdown wait for the four
managed goroutines (bridge, cached data, cron, watchdog) before
returning. The sync goroutine is the foreground; it returns when ctx
is cancelled or sync fails terminally.

## Package layout

See [`docs/development/project-layout.md`](../development/project-layout.md)
for the full tree. The dependency graph:

```mermaid
flowchart LR
    cmd_indexer[cmd/indexer]
    cmd_backfill[cmd/backfill]
    indexer[internal/indexer]
    repo[internal/repository]
    models[internal/models]
    db[internal/database]
    cfg[internal/config]
    sdk[znn-sdk-go]

    cmd_indexer --> indexer
    cmd_backfill --> indexer
    indexer --> repo
    indexer --> sdk
    indexer --> db
    indexer --> cfg
    repo --> models
    db --> cfg
```

`internal/models` is the leaf — it imports stdlib only. That keeps
it safe for `internal/api/dto` and the MCP tool layer to depend on
without dragging in pgx.

## Data flow at a glance

```mermaid
sequenceDiagram
    participant N as Node
    participant I as Indexer
    participant PG as Postgres

    N->>I: new momentum (subscription event, used as a wake-up)
    I->>N: GetMomentumsByHeight(next height, 100)
    N-->>I: full momentums
    I->>I: check height and previous hash against the stored tip
    I->>N: GetAccountBlockByHash (per block)
    N-->>I: account blocks
    I->>I: decode ABI / classify rewards
    I->>PG: BEGIN
    I->>PG: batched inserts/upserts (account_blocks, mints, rewards, …)
    I->>PG: insert momentum row
    alt batch op fails
        I->>PG: ROLLBACK
        Note over I: retry the height
    else
        I->>PG: COMMIT
    end
```

The whole flow for one momentum lives in
[`internal/indexer/processor.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/processor.go).
See [`data-flow.md`](data-flow.md) for the line-by-line trace.

## Configuration sources

Resolution order (later wins):

1. Hard-coded defaults.
2. `config.yaml` (project root or `/app/config.yaml`).
3. Environment variables.
4. Per-call options (none today).

Validation runs at startup; the binary exits non-zero on invalid
config. See [`docs/config/reference.md`](../config/reference.md).

## Error and retry strategy

- **Transient RPC + DB errors** are retried with exponential backoff
  inside `withRetry`
  ([`internal/indexer/retry.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/retry.go)).
  Default: 6 attempts, 0.5s → 30s backoff, cancellable via ctx.
- **Per-momentum batch failures** roll back the whole momentum and the
  sync loop retries on the next pass. Nothing of a failed momentum is kept,
  which makes retries safe.
- **Chain reorganizations** roll the database back to the last momentum the
  node still agrees with, then index the new branch. See
  [Sync and recovery](sync-and-recovery.md#chain-reorganizations).
- **Cached-data sync failures** are non-fatal — the loop logs and
  tries again on the next tick.
- **Subscription loss** triggers a catch-up sync followed by a fresh
  subscription. A 30-second poll covers a subscription that goes silent.

## What's the contract?

The Postgres schema. Read [`docs/schema/index.md`](../schema/index.md)
first; everything else in this repo serves the schema.
