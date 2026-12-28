---
title: momentum_undo
---

# `momentum_undo`

## Purpose

Undo log for chain reorganizations. It holds the row changes of the last 60
momentums so the indexer can take them back when the node switches to another
branch. Internal to the indexer; consumers should not read it.

See
[Sync and recovery](../architecture/sync-and-recovery.md#chain-reorganizations)
for how it is used.

## Columns

| Column | Type | Null | Default | Notes |
|---|---|---|---|---|
| `id` | `BIGSERIAL` | NO | — | Primary key; the order the changes were made in. |
| `height` | `BIGINT` | NO | — | Momentum whose transaction made the change. |
| `table_name` | `TEXT` | NO | — | Changed table. |
| `op` | `TEXT` | NO | — | `INSERT`, `UPDATE` or `DELETE`. |
| `row_data` | `JSONB` | NO | — | The new row for an `INSERT`, the old row otherwise. |

## Primary key & indexes

- **Primary key:** `id`.
- `idx_momentum_undo_height`.

## Relations

- `height` ↔ [`momentums.height`](momentums.md).

## Write path

- A trigger, `momentum_undo_trg`, on every table the per-momentum transaction
  writes. It only fires while the setting `nom.undo_height` is set, which
  `queueUndoCapture`
  ([`internal/indexer/reorg.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/reorg.go))
  does inside the transactions of momentums near the frontier.
- The same function deletes entries older than 60 momentums.
- `rollback_momentums(target_height)` applies the entries above the target in
  reverse order and deletes them. It raises an error, and changes nothing, if
  the log does not cover the whole range.
- `rollback_journaled_momentums()` rolls back every momentum the log covers.
  Repairs call it first (see [Gotchas](#gotchas)).
- `lock_momentum_tip(expected_height, expected_hash)` makes the transactions that
  write momentums wait for each other. It raises `NM001` if the stored tip is a
  different momentum. The rollback functions and `Indexer.Backfill` take the same
  advisory lock.

## Read patterns

None for consumers.

## Gotchas

- **Repairing old rows?** Call `rollback_journaled_momentums()` first, in the
  same transaction. The log holds copies of rows from before the repair, and a
  later rollback would restore them.
- `balances` and `tokens` are copied from the node's current state, so an old copy
  may already include the abandoned branch. `rollbackReorg` therefore reads the
  affected addresses and tokens from the node again.
- Writes made by the bridge, cached-data and cron loops are not journaled. They
  are refreshed from the node anyway. If such a loop updated a row after the
  journaled change, a rollback restores the older values until the next refresh.
- **Adding a table** that `processMomentum` writes to? Give it a primary key and
  the trigger in the same migration, or a reorganization will leave orphaned
  rows in it.
- **Adding a column** to a journaled table is safe. Log entries written before
  the migration restore it as `NULL`, so a `NOT NULL` column needs the indexer
  to be caught up on a stable chain for 60 momentums before it can roll back
  across the migration.
