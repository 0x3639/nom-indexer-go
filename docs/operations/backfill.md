---
title: Backfill
---

# Backfill

Three paths exist for filling gaps in the indexer's tables. Pick by use case.

## 1. `BACKFILL_ON_STARTUP=true`

Set this env var (in `.env` or compose) and restart the indexer. The
binary will scan for gaps in `momentums` and incomplete momentums
(where `tx_count > 0` but the matching account blocks are missing),
then process them before entering real-time sync.

```bash
echo 'BACKFILL_ON_STARTUP=true' >> .env
docker compose up -d
docker logs nom-indexer -f
```

Use when: a fresh deploy onto a populated DB that was left behind by
an older indexer release.

Cost: scales with gap count. ~40 momentums/sec on a healthy
local + remote stack. 10k gaps ≈ 4 minutes. If there are gaps, the last 60 or
so momentums are also removed and indexed again (see
[below](#how-a-backfill-and-a-running-indexer-interact)).

Once done, remove or set `BACKFILL_ON_STARTUP=false` so subsequent
restarts don't redo the scan.

## 2. `cmd/backfill` standalone tool

The standalone binary at
[`cmd/backfill/main.go`](https://github.com/0x3639/nom-indexer-go/blob/main/cmd/backfill/main.go)
performs the same gap-fill without restarting the live indexer.

```bash
DATABASE_PASSWORD=<pw> DATABASE_ADDRESS=localhost \
  GOWORK=off go run ./cmd/backfill 2>&1 | tee backfill.log
```

Use when: you want to fill gaps without restarting the indexer. The tool does
not run migrations, so after an upgrade start the new indexer first.

The tool delegates to `indexer.Backfill` so the gap-finding query and
processing path are shared with `BACKFILL_ON_STARTUP`. It exits with an error if
some heights could not be repaired; the log names them.

### How a backfill and a running indexer interact

Only one process writes momentums at a time; a database lock enforces it. While
the backfill runs, a running indexer waits, and new momentums do not appear.
Afterwards it catches up. If you use the [watchdog](watchdog.md), a backfill
longer than `stall_threshold` looks like a stall to it and can cause a
failover. Disable it for a long backfill.

Before the repair, the backfill rolls back the momentums that are still in the
[undo log](../schema/momentum_undo.md), about the last 60, and the indexer
indexes them again. Otherwise a later chain reorganization could bring back rows
from before the repair.

The [streaming API](../api/index.md) sends the momentums that are indexed again,
but not the gaps that were filled: to its clients, an old height means that
everything from there on was replaced.

### After filling gaps

- Run `scripts/backfill-rewards` (below). A reward whose claim was in a gap is
  not recognized when the later payout is indexed first.
- If a gap contained calls to the embedded contracts (pillars, delegations,
  stakes, votes, tokens and so on), prefer a [reindex](#reindexing). The
  backfill applies an old call to today's tables, so it can overwrite newer
  state. For example, an old `Delegate` replaces the current one. Rows that were
  derived while the call was missing also stay as they are, such as
  `momentums.producer_name` for a pillar whose registration was in the gap.

## 3. One-shot scripts for specific data

The [`scripts/`](https://github.com/0x3639/nom-indexer-go/tree/main/scripts)
directory carries focused tools for data the indexer can't backfill by
re-running:

| Script | Purpose |
|---|---|
| [`scripts/backfill-rewards/`](https://github.com/0x3639/nom-indexer-go/tree/main/scripts/backfill-rewards) | Rebuilds `reward_transactions` + `cumulative_rewards` from `account_blocks`, replacing their contents. Safe to repeat. Run once on a DB written before migration 017. |
| [`scripts/repair-votes/`](https://github.com/0x3639/nom-indexer-go/tree/main/scripts/repair-votes) | Rebuilds `votes` from `account_blocks`: leaves out rejected votes and stores each vote under the pillar's owner address. Run once on a DB written before migration 017. |
| [`scripts/phase-outreach/`](https://github.com/0x3639/nom-indexer-go/tree/main/scripts/phase-outreach) | Operational query helper, not strictly a backfill. |

Stop the indexer before running either of the first two. They need migration 019,
so start the upgraded indexer once before that. Both also roll back the momentums
in the undo log; the indexer indexes them again when you start it.

`backfill-rewards` refuses to run while momentums or blocks are missing, because
it could miss rewards. Fill the gaps first.

Each script reads the same env vars as the indexer
(`DATABASE_PASSWORD`, etc.); see the script's source for any
script-specific args.

## Verifying gap closure

After any of the above, sanity-check:

```sql
SELECT MIN(height), MAX(height), COUNT(*),
       MAX(height) - MIN(height) + 1 - COUNT(*) AS gaps
FROM momentums;
```

`gaps = 0` means no missing momentums. The "incomplete momentum" check
(below) catches momentums whose `tx_count` exceeds the number of
account blocks stored:

```sql
SELECT COUNT(*) FROM momentums m
LEFT JOIN (
  SELECT momentum_height, COUNT(*) AS actual_txs
  FROM account_blocks GROUP BY momentum_height
) ab ON m.height = ab.momentum_height
WHERE m.tx_count > 0 AND COALESCE(ab.actual_txs, 0) < m.tx_count;
```

## What backfill *won't* do

- Re-process tables that have no source-of-truth in `account_blocks`
  (`pillars`, `sentinels`, `tokens` non-event fields). These come from
  the cached-data sync; restart the indexer to refresh them.
- Repopulate `balances` for past heights. Balance updates skip
  high-tx-count momentums by design (see
  [`schema/balances.md`](../schema/balances.md)).
- Fix data that's downstream of a known bug. Rewards and votes have the scripts
  above; for the rest, see
  [Reindexing](#reindexing).

## Reindexing

Some errors in databases written before migration 017 can only be fixed by
indexing the chain again. [Known issues](../reference/known-issues.md#databases-written-before-migration-017)
lists them. To reindex:

1. Back up the database.
2. Stop the indexer.
3. Create a new, empty database and point only the indexer at it. With the
   compose stack:

    ```bash
    docker exec nom-indexer-postgres sh -c 'createdb -U "$POSTGRES_USER" nom_indexer_v2'
    POSTGRES_DB=nom_indexer_v2 docker compose up -d --no-deps indexer
    ```

    It applies the migrations and syncs from height 1. Leave `POSTGRES_DB` in
    `.env` as it is for now, so the API and MCP servers keep serving the old
    database. Until step 4, put `POSTGRES_DB=nom_indexer_v2` in front of every
    `docker compose up` that touches the indexer. Without it, compose switches
    the indexer back to the old database.
4. When it has caught up, set `POSTGRES_DB=nom_indexer_v2` in `.env` and run
   `docker compose up -d`. That moves the API and MCP servers over.
5. Drop the old database once everything works.
