---
title: Known issues
---

# Known issues

Canonical list of known limitations and historical bugs that left
fingerprints in the data. Cross-referenced from
[`operations/failure-modes.md`](../operations/failure-modes.md) and
the per-table schema pages.

## int64 cap on `*big.Int` values

**What:** Amounts > `math.MaxInt64` (≈9.22 × 10¹⁸) are silently capped
to `math.MaxInt64` by `safeBigIntToInt64`. A warning is logged.

**Why:** Schema columns are `BIGINT`. Switching to `NUMERIC(78,0)`
would lose `bigint`-arithmetic ergonomics in SQL and break clients
that read into `int64`. Not changing today.

**Affected:** Any column that comes from a `*big.Int` —
`*.amount`, `*.weight`, `tokens.{total_supply, max_supply}`,
`balances.balance`. ZNN and QSR amounts are well below the cap;
custom ZTS tokens that approach 9.22e18 satoshi will be capped.

**Detection:** Search for "overflow" in the indexer logs, or
`SELECT * FROM tokens WHERE total_supply = 9223372036854775807`.

**Mitigation:** None today. Capping is the documented behavior.

## Balance updates skipped on big momentums

**What:** Momentums with ≥1000 account blocks (genesis, hypothetical
spike blocks) skip per-address balance refresh.

**Why:** `GetAccountInfoByAddress` is one RPC call per address. At
genesis, that's tens of thousands of round-trips — would take hours.

**Affected:** `balances` rows for addresses funded only at genesis;
the flow-tracking columns in `accounts` (which are computed from
sends/receives) remain accurate.

**Mitigation:** None today. See
[`schema/balances.md`](../schema/balances.md).

## Genesis balances are not recorded

**What:** `accounts.genesis_znn_balance` and `genesis_qsr_balance` are always
`0`. Funds from genesis are also missing from `znn_received` and
`qsr_received`.

**Why:** The indexer reads the amount of the genesis receive blocks, but nodes
report `0` there. Genesis balances are part of the network configuration, not of
the blocks.

**Affected:** An address that received funds only at genesis and has not been
active since has no [`balances`](../schema/balances.md) row.

**Mitigation:** Ask the node for the current balance
(`ledger.getAccountInfoByAddress`).

## Databases written before migration 017

**What:** Earlier releases stored some data wrongly. The current code is
correct, but upgrading does not repair every existing row.

| Wrong data | Repair |
|---|---|
| `fusions.expiration_height` was `momentum_height + 360` | Migration 018, automatic |
| `votes` without a `project_id` | Automatic, at the next cached-data refresh |
| Active `pillars` marked revoked by a refused `Revoke` | Automatic, at the next cached-data refresh |
| Token owner and flags after `UpdateToken` | Automatic, when the token is next used |
| `swap_assets` empty | Automatic, at the next cached-data refresh |
| Rewards missing, and refunds recorded as rewards | [`scripts/backfill-rewards`](https://github.com/0x3639/nom-indexer-go/tree/main/scripts/backfill-rewards) |
| Votes the contract refused; votes stored under the producer address | [`scripts/repair-votes`](https://github.com/0x3639/nom-indexer-go/tree/main/scripts/repair-votes) |
| Stakes and fusions marked inactive by a refused cancel | Reindex |
| Stake times, and `pillars.spawn_timestamp` and `revoke_timestamp`, one momentum late | Reindex |
| Other rows created by refused calls, such as `pillar_updates` or `delegations` | Reindex |
| `accounts.znn_received` / `qsr_received` missing normal receives | Reindex |
| Rows from momentums a reorganization replaced | Reindex |
| PTLCs created before the upgrade | Reindex |
| Contract calls in momentums that were skipped or incomplete | Reindex; a [backfill](../operations/backfill.md#after-filling-gaps) restores the blocks but not always the state |

**Status:** Fixed. [Reindexing](../operations/backfill.md#reindexing) repairs
everything in one go and is the recommended path.

## Several pillars under one owner

**What:** One address can own several pillars, but
[`pillars`](../schema/pillars.md) has `owner_address` as its primary key. The
pillars share one row, which shows whichever was written last.
[`votes`](../schema/votes.md) likewise keeps one vote per owner and proposal.

**Why:** Inherited from the original schema. Fixing it changes a primary key
that API consumers rely on.

**Mitigation:** None today. [`pillar_updates`](../schema/pillar_updates.md)
does have every pillar's registrations and updates.

## A pillar or sentinel from an abandoned branch can remain

**What:** [`pillars`](../schema/pillars.md) or
[`sentinels`](../schema/sentinels.md) can keep a row for a registration that a
chain reorganization undid.

**Why:** The cached-data refresh stores what the node lists, every five minutes
and outside the undo log. If it runs after the node accepts a registration but
before the indexer has indexed it, a rollback does not remove the row. The
registration must also not be included again on the new branch, so this is
very unlikely.

**Mitigation:** Compare with the node (`embedded.pillar.getAll`,
`embedded.sentinel.getAllActive`) and delete the row, or reindex.

## Genesis fusions and delegations are missing

**What:** Fusions and delegations that are part of the genesis configuration
are not in [`fusions`](../schema/fusions.md) or
[`delegations`](../schema/delegations.md).

**Why:** They have no account block to index.

**Affected:** Active-fusion totals on networks whose genesis includes fusions
are lower than the plasma contract's own total.

## Historical SDK accelerator-types JSON panic

**What:** The upstream `znn-sdk-go` reused go-zenon's internal types
for client-side JSON deserialization, which caused a panic when
parsing accelerator projects with phases.

**Why:** go-zenon's accelerator type uses a different JSON shape on
the client side than on the chain side; the SDK's reuse broke the
boundary.

**Fix:** The current checkout uses upstream
`github.com/0x3639/znn-sdk-go` directly; there is no `vendor-sdk/`
directory or `replace` directive in `go.mod`.

**Status:** Historical issue. If a future SDK bump brings this panic
back, pin or roll back `github.com/0x3639/znn-sdk-go`, open an
upstream issue, and document the temporary workaround here.

## Bridge unwrap "unknown network" warnings

**What:** Recurring WARN log lines like `bridge sync: failed to update
unwrap requests {"error": "unknown network"}`.

**Why:** The test-network bridge API returns this for certain network
classes the indexer hasn't been configured to ignore.

**Affected:** Test-network deployments. Wraps still sync; only
unwraps miss the refresh on the affected ticks.

**Mitigation:** None today — the indexer logs the warning and
continues. The error doesn't propagate.

## `pillar_stat_histories.momentum_rewards` / `delegate_rewards` not populated

**What:** Both columns exist in the schema and are written by the
cron, but the values are always `0`.

**Why:** Populating them correctly requires joining
[`reward_transactions`](../schema/reward_transactions.md) against
[`delegations`](../schema/delegations.md) history to attribute
delegate rewards to the right pillar at the right time — non-trivial
SQL that hasn't been written.

**Status:** Not implemented; see the `snapshotPillarStats` comment in
[`internal/indexer/cron.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/cron.go).

## `network_stat_histories.daily_tokens` always 0

**What:** The column never reflects per-day token creation.

**Why:** [`tokens`](../schema/tokens.md) has no `created_at` column.
Adding one is a migration plus a write-path change; not done today.

## `delegations` pre-migration-011 history is missing

**What:** Migration 011 introduced the
[`delegations`](../schema/delegations.md) table. Prior delegation
events are recorded as `Delegate`/`Undelegate` rows in
[`account_blocks`](../schema/account_blocks.md) but not as time-bucketed
intervals.

**Status:** A backfill script analogous to `backfill-rewards` is
plausible but not written. The current state (`accounts.delegate`)
remains correct for "who is X delegated to right now?".

## Indexer has no HTTP `/metrics` endpoint

**What:** The indexer binary doesn't expose Prometheus metrics.

**Status:** Won't fix in the indexer for now — operators read sync
state from Postgres (`MAX(momentums.timestamp)` advancing). The
`cmd/api` HTTP service does expose Prometheus metrics on `:9090`
(see [API → Metrics](../api/index.md)) if you run it alongside.

## Dagger CI doesn't run integration tests

**What:** `dagger call test` only runs unit tests.

**Why:** Integration tests need a Postgres sidecar that the current
Dagger module doesn't provision.

**Status:** Plausible follow-up. Locally, run integration tests with
the documented `TEST_DATABASE_URL` flow — see
[`testing/integration-db.md`](../testing/integration-db.md).
