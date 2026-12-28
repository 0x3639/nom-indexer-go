---
title: ptlcs
---

# `ptlcs`

## Purpose

One row per PTLC (point-time-locked contract) entry. A PTLC works like an
[HTLC](htlcs.md), but the lock is a public key ("point") instead of a hash, and
it opens with a **signature** instead of a preimage. The sender **Creates** an
entry with a point lock and an expiry. Whoever can sign for the point can
**Unlock** it. After expiry the sender can **Reclaim** it. If the entry has the
optional second lock, the reclaim lock, that takes a signature for it too.

The PTLC contract exists only on go-zenon-v1 networks where the PTLC spork is
active. On other networks this table stays empty.

## Columns

From
[`migrations/017_ptlcs.up.sql`](https://github.com/0x3639/nom-indexer-go/blob/main/migrations/017_ptlcs.up.sql).

| Column | Type | Null | Default | Notes |
|---|---|---|---|---|
| `id` | `TEXT` | NO | — | Primary key. The hash of the send block that created the entry. |
| `time_locked_address` | `TEXT` | NO | `''` | Sender (`z1…`); can reclaim. |
| `destination_address` | `TEXT` | NO | `''` | Recipient set at creation. The all-zero address (`EmptyAddress`) means anyone with a valid signature. |
| `token_standard` | `TEXT` | NO | `''` | Locked token (`zts1…`). |
| `amount` | `BIGINT` | NO | `0` | Locked amount. int64 cap applies. {% include "schema/fragments/int64-cap-caveat.md" %} |
| `expiration_timestamp` | `BIGINT` | NO | `0` | Unix seconds. |
| `point_type` | `SMALLINT` | NO | `0` | Type of the point lock. |
| `point_lock` | `TEXT` | NO | `''` | Hex-encoded public key. |
| `reclaim_point_type` | `SMALLINT` | NO | `-1` | Type of the reclaim lock; `-1` = no reclaim lock. |
| `reclaim_point_lock` | `TEXT` | NO | `''` | Hex-encoded public key; empty without a reclaim lock. |
| `status` | `SMALLINT` | NO | `0` | Lifecycle, see below. |
| `signature` | `TEXT` | NO | `''` | Hex-encoded signature that settled the entry; empty while active and after a plain `Reclaim`. |
| `creation_momentum_height` | `BIGINT` | NO | `0` | Momentum height of the creation. |
| `creation_momentum_timestamp` | `BIGINT` | NO | `0` | Unix seconds of that momentum. |
| `settle_momentum_height` | `BIGINT` | NO | `0` | Momentum height of the unlock or reclaim; `0` while active. |
| `settle_momentum_timestamp` | `BIGINT` | NO | `0` | Unix seconds of that momentum; `0` while active. |

## Enums

| Column | Value | Meaning |
|---|---|---|
| `status` | `0` | active |
| `status` | `1` | unlocked |
| `status` | `2` | reclaimed |
| `point_type`, `reclaim_point_type` | `0` | Ed25519 |
| `point_type`, `reclaim_point_type` | `1` | BIP-340 |
| `point_type`, `reclaim_point_type` | `2` | secp256k1 point |
| `reclaim_point_type` | `-1` | no reclaim lock |

The Go constants are `PtlcStatus*` and `PtlcNoReclaimLock` in
[`internal/models/models.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/models/models.go).

## Primary key & indexes

- **Primary key:** `id`.
- `idx_ptlcs_time_locked`, `idx_ptlcs_destination`, `idx_ptlcs_status`.

## Relations

- `time_locked_address`, `destination_address` ↔ [`accounts.address`](accounts.md).
- `token_standard` ↔ [`tokens.token_standard`](tokens.md).
- `id` ↔ [`account_blocks.hash`](account_blocks.md) of the creating send.

## Write path

All writes come from `indexPtlcContract` in
[`internal/indexer/ptlc.go`](https://github.com/0x3639/nom-indexer-go/blob/main/internal/indexer/ptlc.go):

- **`InsertBatch`** on `Create` and `CreateWithReclaimLock`.
- **`SettleBatch`** on `Unlock` and `ProxyUnlock` (`status = 1`), and on
  `Reclaim` and `ReclaimWithSignature` (`status = 2`).

Calls the contract rejected are ignored, so a failed unlock leaves the entry
active.

## Read patterns

- **Active PTLCs** — `WHERE status = 0`.
- **PTLCs for an address** — `WHERE time_locked_address = $1 OR destination_address = $1`.
- **PTLC by id** — direct PK lookup.

## Gotchas

- `ProxyUnlock` names the destination in the call itself.
  `destination_address` keeps the value from creation. To see who was paid, look
  at the settling block's descendants in [`account_blocks`](account_blocks.md).
- The znn-sdk-go ABI tables do not include this contract. The indexer ships its
  own copy of the go-zenon-v1 ABI in `ptlc.go`.
- PTLCs created before the upgrade to migration 017 are not backfilled. A
  reindex adds them.
