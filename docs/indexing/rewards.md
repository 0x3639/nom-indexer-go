---
title: Rewards classification and aggregation
---

# Rewards classification and aggregation

Reward indexing is the most subtle piece of the per-block pipeline, because
no block says "this is a reward". The indexer has to follow the chain of calls
that produced a payment.

## How a reward is paid

Reward contracts never send ZNN or QSR to a claimant themselves. A claim
creates this chain:

1. The user sends `CollectReward` to the pillar, sentinel, stake or liquidity
   contract.
2. That contract receives it and, as a descendant block, sends `Token.Mint` to
   the token contract.
3. The token contract receives the `Mint` and, as a descendant block, sends the
   minted tokens to the user.
4. The user receives them.

A **direct** send from a reward contract to a user is something else: the
user's own funds coming back (a cancelled stake, a QSR withdrawal, a refused
registration). It is not a reward and is not recorded as one.

## Detection

In `processAccountBlocks`
([`internal/indexer/processor.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/processor.go)),
every `UserReceive` block (type 3) with a paired send is checked:

- If the send came from `LiquidityTreasuryAddress`, `indexLiquidityReward`
  records it.
- Otherwise `indexReceivedReward` records it if the send came from the token
  contract, pays ZNN or QSR, and `AccountBlockRepository.GetRewardSource` can
  walk the chain above back to a `CollectReward` call. The reward contract it
  finds becomes `source_address`.

The walk uses `account_blocks`, so the claim must already be indexed. It always
is during normal sync, because heights are indexed in order. After filling old
gaps with a backfill, rebuild the reward tables (see below).

## Classification (`classifyReward`)

In [`internal/indexer/rewards.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/rewards.go):

```go
switch sourceAddress {
case SentinelAddress: return RewardTypeSentinel
case StakeAddress:    return RewardTypeStake
case LiquidityAddress:return RewardTypeLiquidity
case PillarAddress:
    if i.repos.Pillar.IsWithdrawAddress(receiverAddress, height) {
        return RewardTypePillar
    }
    return RewardTypeDelegation
}
```

The pillar/delegation split uses `IsWithdrawAddress`. A reward is a
`RewardTypePillar` if the receiver was a pillar's withdraw address before that
momentum, and a `RewardTypeDelegation` otherwise. The history is in
[`pillar_updates.withdraw_address`](../schema/pillar_updates.md).

Pillars that exist since genesis have no `pillar_updates` row for their original
address. For them the current
[`pillars.withdraw_address`](../schema/pillars.md) counts, unless an update set it.
Two cases are therefore wrong:

- If a genesis pillar changed its withdraw address, its rewards to the original
  address are stored as delegation rewards. The original address is not on chain.
- During an initial sync, `pillars` already has the node's current state. A
  delegation reward to an address that becomes a withdraw address later in the
  chain is stored as a pillar reward. Running
  [`scripts/backfill-rewards`](#rebuilding) after the sync corrects it.

## Aggregation

Two writes per classified reward, in
[`internal/repository/reward.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/repository/reward.go):

1. **`InsertRewardTransactionBatch`** — `INSERT … ON CONFLICT (hash) DO
   NOTHING` into [`reward_transactions`](../schema/reward_transactions.md).
2. **`UpdateCumulativeRewardsBatch`** — additive upsert into
   [`cumulative_rewards`](../schema/cumulative_rewards.md), in the same
   momentum transaction.

Because a momentum is committed whole and never indexed twice, the running
total stays in step with the event rows. See
[`schema/conventions.md`](../schema/conventions.md#batch-writes-and-idempotency).

## Liquidity rewards

`indexLiquidityReward` is structurally identical but skips
`classifyReward` — the type is hardcoded as `RewardTypeLiquidity`.

## Rebuilding

`RewardRepository.Rebuild` empties both tables and derives them again from
`account_blocks` in one transaction, with the same rules as live indexing.
[`scripts/backfill-rewards/`](https://github.com/0x3639/nom-indexer-go/tree/main/scripts/backfill-rewards)
runs it. Stop the indexer first.

It first rolls back the momentums still in the
[undo log](../schema/momentum_undo.md), so that a later reorganization cannot
bring back the old rows. The indexer indexes them again. It refuses to run if a
momentum or a block is missing, or if a contract send has no `descendant_of`,
because the walk above could miss rewards.

Run it once on any database written before migration 017. Earlier releases
looked for direct sends from the reward contracts, so they missed the minted
rewards and recorded refunds in their place.

## Tests

- [`internal/indexer/sync_integration_test.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/sync_integration_test.go) — reward detection, refunds and `Rebuild` on a full `CollectReward` chain.
- [`internal/repository/integration_test.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/repository/integration_test.go) — `TestIntegration_Reward_CumulativeRewardsAccumulates` for the additive aggregation.
- [`internal/repository/integration_new_tables_test.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/repository/integration_new_tables_test.go) — `TestIntegration_Pillar_IsWithdrawAddress` covers the lookup that drives the pillar/delegation split.
