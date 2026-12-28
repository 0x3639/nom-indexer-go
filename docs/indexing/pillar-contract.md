---
title: Pillar contract
---

# Pillar contract

## Contract address

`z1qxemdeddedxpyllarxxxxxxxxxxxxxxxsy3fmg` — defined as
`PillarAddress` in
[`internal/models/constants.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/models/constants.go).

## Methods observed

Handler dispatch lives in `indexPillarContract` in
[`internal/indexer/embedded.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/embedded.go).

| Method | Inputs (decoded) | Triggers |
|---|---|---|
| `Register`, `RegisterLegacy` | `name`, `producerAddress`, `rewardAddress` | Insert into `pillar_updates` and `pillars`, with `spawn_timestamp` (the registration time the contract stores) and the `slot_cost_qsr` burned by the descendant call. |
| `UpdatePillar` | `name`, `producerAddress`, `rewardAddress` | Insert into `pillar_updates`. |
| `Delegate` | `name` (the pillar's name) | Update `accounts.delegate` + `delegation_start_timestamp`; close any open row in `delegations`; open a new row. |
| `Undelegate` | (none) | Clear `accounts.delegate`; close the open `delegations` row. |
| `Revoke` | `name` | Set `pillars.is_revoked = true` and `revoke_timestamp`, preserving the rest of the row's fields. |

## Per-method write effects

- **Register / RegisterLegacy**
    - `pillar_updates`: append a row with the owner from `block.PairedAccountBlock.Address`.
    - `pillars`: `InsertRegisteredBatch` writes the row, so later momentums can resolve the new pillar. `Delegate` calls in the same momentum find it through an in-memory list. Rank, weight and the rest arrive on the next `updateCachedData` tick.
- **UpdatePillar**
    - `pillar_updates`: append a row. The owner is the sender of the call, because the contract accepts `UpdatePillar` only from the pillar's owner.
- **Delegate**
    - Looks up the target pillar's owner: first among the pillars registered earlier in the same momentum, then via `resolvePillarOwner(name, height)`, which reads `pillar_updates` as of that height and then the cached pillar map. If the name is unknown, the delegation is skipped with a warning.
    - `accounts.delegate` / `delegation_start_timestamp`: updated for the delegator (`block.PairedAccountBlock.Address`).
    - `delegations`: `CloseActiveBatch(delegator, ts)` + `OpenBatch(delegator, pillar_owner, ts)`.
- **Undelegate**
    - `accounts.delegate`: cleared to `''`, `delegation_start_timestamp` reset to 0.
    - `delegations`: `CloseActiveBatch(delegator, ts)` only.
- **Revoke**
    - `pillars`: `SetAsRevokedBatch(owner, name, ts)`, only if the row holds that name — see
      [`schema/pillars.md`](../schema/pillars.md) for the preserved-fields
      contract.

## Special computation

- **Spawn QSR cost.** The Register call doesn't carry the cost directly;
  the handler scans `block.DescendantBlocks` for a Burn descendant to
  the Token contract and reads its `Amount` field.

## Tests

- [`internal/indexer/voting_id_test.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/voting_id_test.go) — voting_id derivation (also used by accelerator votes).
- Integration tests in
  [`internal/repository/integration_new_tables_test.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/repository/integration_new_tables_test.go)
  cover the `delegations` open/close round-trip and the pillar revoke
  field-preservation invariant.
