---
title: Sentinel contract
---

# Sentinel contract

## Contract address

`z1qxemdeddedxsentynelxxxxxxxxxxxxxwy0r2r` — `SentinelAddress`.

## Methods observed

| Method | Inputs | Triggers |
|---|---|---|
| `Register` | (none) | Insert the paired sender into `sentinels`. |
| `Revoke` | (none) | Set `sentinels.active = false` for the paired sender. |

The cached-data sync (`SentinelApi.GetAllActive`) refreshes
`is_revocable` and `revoke_cooldown` every 5 minutes.

## Per-method write effects

- **Register**
    - `sentinels`: `InsertRegisteredBatch(owner, ts)`, where `ts` is the
      timestamp of the momentum the contract block acknowledged. Does nothing
      if the row already exists.
- **Revoke**
    - `sentinels`: `SetInactiveBatch(owner)` flips `active` to false.

## Special computation

None.

## Tests

- [`internal/indexer/sync_integration_test.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/sync_integration_test.go) — `TestIntegration_ContractStateMatchesNode` covers registration.

## Notes

Sentinel-source rewards land in [`reward_transactions`](../schema/reward_transactions.md)
as `RewardTypeSentinel` (4), routed through `classifyReward` — see
[`rewards.md`](rewards.md).
