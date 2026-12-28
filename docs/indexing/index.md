---
title: Indexing flow
---

# Indexing flow

How a momentum becomes rows. Starting at the wire and ending at committed
Postgres transactions.

## High level

1. **Receive a momentum.** The indexer subscribes to
   `SubscriberApi.ToMomentums` and treats each event as a wake-up. It then
   calls `LedgerApi.GetMomentumsByHeight` for everything after its stored tip
   and checks that each momentum builds on the previous one. See
   [Sync and recovery](../architecture/sync-and-recovery.md).
2. **Build a pgx batch.** `processMomentum` in
   [`internal/indexer/processor.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/processor.go)
   creates a `pgx.Batch` and queues every write for the momentum.
3. **Loop the account blocks.**
   `processAccountBlocks` iterates `m.Content`. For each block:
    - Fetch the full block via `LedgerApi.GetAccountBlockByHash`.
    - Decode ABI inputs if the block targets an embedded contract
      (see [`abi-decoding.md`](abi-decoding.md)).
    - Upsert the [`accounts`](../schema/accounts.md) row + flow metrics.
    - Insert the [`account_blocks`](../schema/account_blocks.md) row.
    - Dispatch to a per-contract handler if applicable (this page).
    - Detect reward-receive blocks and route through
      [`rewards.md`](rewards.md).
    - Update [`tokens`](../schema/tokens.md) if `TokenInfo` is present.
4. **Update balances.** Skipped when `tx_count >= 1000` (genesis safety
   valve). Otherwise calls `GetAccountInfoByAddress` per touched address
   and upserts [`balances`](../schema/balances.md).
5. **Queue producer + momentum writes.** The producer pillar's
   `produced_momentum_count` increment and the parent `momentums` row
   are queued at the end of the batch.
6. **Commit or roll back.** `processMomentum` opens the transaction
   immediately before `SendBatch`. On any per-op error inside the
   batch, the whole transaction rolls back and the sync loop retries
   the height.

## Contract dispatch

`indexEmbeddedContracts` in
[`internal/indexer/embedded.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/embedded.go)
switches on the embedded contract address and routes to one of:

| Contract | Handler | Page |
|---|---|---|
| Pillar | `indexPillarContract` | [pillar-contract.md](pillar-contract.md) |
| Sentinel | `indexSentinelContract` | [sentinel-contract.md](sentinel-contract.md) |
| Stake | `indexStakeContract` | [stake-contract.md](stake-contract.md) |
| Plasma | `indexPlasmaContract` | [plasma-contract.md](plasma-contract.md) |
| Accelerator | `indexAcceleratorContract` | [accelerator-contract.md](accelerator-contract.md) |
| Token | `indexTokenContract` | [token-contract.md](token-contract.md) |
| HTLC | `indexHtlcContract` | [htlcs](../schema/htlcs.md#write-path) |
| PTLC | `indexPtlcContract` | [ptlcs](../schema/ptlcs.md#write-path) |
| Swap | `indexSwapContract` | [swap_retrievals](../schema/swap_retrievals.md) |
| Liquidity | (reward-only — no method handler) | [liquidity-contract.md](liquidity-contract.md) |
| Bridge | `updateBridgeWrapRequests` / `updateBridgeUnwrapRequests` | [bridge-contract.md](bridge-contract.md) |

Each handler matches on the decoded `txData.Method` and performs the
appropriate batched writes. Spork calls are decoded into
[`account_blocks`](../schema/account_blocks.md) but have no handler.

## Rejected calls

A contract answers every call with a contract-receive block, including the calls
it refuses. The block's `data` holds the outcome as a big-endian 64-bit number:
`1` for success, `2` for a refused call, whose funds are sent back. go-zenon and
go-zenon-v1 both do this.

`processAccountBlocks` checks this with `contractCallFailed` and does not run
the handler for a refused call. The blocks themselves are still in
[`account_blocks`](../schema/account_blocks.md). To list refused calls:

```sql
SELECT s.hash, s.address, s.method, r.momentum_height
FROM account_blocks r
JOIN account_blocks s ON s.hash = r.paired_account_block
WHERE r.block_type = 5 AND r.data = '0000000000000002';
```

## Time as the contract sees it

A contract does not see the momentum that will include its block. It sees the
one the block **acknowledges**, normally one earlier. Stake and sentinel times
and fusion expiry are therefore taken from the acknowledged momentum, so they
match what the node reports.

## Cross-cutting helpers

- **`resolvePillarOwner(name, height)`** — owner of a pillar name: first from
  [`pillar_updates`](../schema/pillar_updates.md) as of that height, then from
  the cached pillar map.
- **`contractTime(block)`** — timestamp of the momentum the block acknowledges.
- **`getPillarInfoForProducer(producer, height)`** — historical resolution
  of (producer → owner, name) via
  [`pillar_updates`](../schema/pillar_updates.md), falling back to the
  current [`pillars`](../schema/pillars.md) row.
- **`getVotingID(id)`** — ABI encode/decode round-trip on the Accelerator
  ABI to derive the voting_id for a project or phase.
- **`getStakeCancelID(id)` / `getFusionCancelID(id)`** — same idea for
  cancel IDs against the Stake / Plasma ABIs.

## Reward classification

Reward indexing is its own subsystem because a reward can only be recognized by
following the chain of calls that paid it. See
[`rewards.md`](rewards.md) for the full story.

## Idempotency

Every per-contract write uses one of three patterns:

- `ON CONFLICT … DO NOTHING` (event-keyed rows, e.g.,
  [`token_mints`](../schema/token_mints.md))
- `ON CONFLICT … DO UPDATE SET …` (state rows, e.g.,
  [`pillars`](../schema/pillars.md))
- Additive `amount = existing + EXCLUDED` (counters in
  [`cumulative_rewards`](../schema/cumulative_rewards.md))

The `momentums` row itself is a plain `INSERT`, so a height can only be indexed
once. The first two patterns are safe to retry; the third is **only** safe inside
the original transaction, because retrying after the contributing
event-keyed row was committed would double-count. See
[`schema/conventions.md`](../schema/conventions.md#batch-writes-and-idempotency).
