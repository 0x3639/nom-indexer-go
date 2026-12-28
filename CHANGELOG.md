# Changelog

All notable changes to this project will be documented in this file.

Versions are not yet released as Git tags; entries here track migration
versions and major doc/code milestones.

## Unreleased

### go-zenon-v1 support

- The indexer works with go-zenon-v1, tested against its `dev` branch. A
  `local-node-v1` compose profile runs a local v1 node.
- New table `ptlcs` for the PTLC contract. `Plasma.SetVariables` and Spork calls
  are decoded.
- Updated `znn-sdk-go` to v0.6.0. This needs Go 1.26, and fixes `swap_assets`
  staying empty.

### Fixed

Some of these left wrong rows in existing databases. A reindex is recommended;
see [known issues](docs/reference/known-issues.md#databases-written-before-migration-017).

- Chain reorganizations are detected and rolled back. Before, the abandoned
  momentums stayed in the database.
- Calls a contract refused are no longer recorded as if they had succeeded.
- Rewards are recognized by the minted payout. Refunds are no longer counted as
  rewards.
- `accounts.znn_received` / `qsr_received` include normal receives.
- `fusions.expiration_height` is 3600 momentums, not 360. Stake and sentinel
  times match the contract.
- New pillars and sentinels appear in the momentum that registered them. Tokens
  are refreshed after `UpdateToken` and `Burn`.
- Votes cast by producer address are stored under the pillar's owner, and votes
  cast before their project was known are linked to it later.
- Missing blocks and RPC errors fail the momentum, which is then retried. Before,
  the block was skipped.
- The indexer exits on SIGTERM. Before, it hung until it was killed.
- A backfill restores the links between a repaired block and the blocks around it.

### Changed

- The momentum and transaction streams resend heights that a reorganization
  replaced, with their new hashes. Heights can therefore go back by up to 60.
- A backfill makes a running indexer wait, and the last 60 or so momentums are
  indexed again after it. The same goes for `scripts/backfill-rewards` and
  `scripts/repair-votes`, which now need migration 019.

### Added

- Initial mkdocs-material documentation site under `docs/`, deployed
  to GitHub Pages via `.github/workflows/docs-deploy.yml`.
- LLM-friendly flat indexes: `llms.txt` and `llms-full.txt`, with
  generators and CI checks to keep committed copies in sync.
- Per-package `doc.go` files in every `internal/*` package.
- `CONTRIBUTING.md` at the repo root.
- `docs/api/` live REST API reference (OpenAPI 3.1 + Swagger UI) and
  `docs/mcp/` stub tree reserving a slot for the forthcoming MCP server.

### Schema

For per-migration narrative + rationale see
[`docs/migrations/history.md`](docs/migrations/history.md).

| Migration | Adds |
|---|---|
| 001 | Initial 15-table schema. |
| 002 | Performance indexes across all common-query columns. |
| 003 | `wrap_token_requests`, `unwrap_token_requests`. |
| 004 | Bridge finality tracking columns. |
| 005 | `unwrap_token_requests.log_index` widened to `BIGINT`. |
| 006 | Vote dedup + unique constraint. |
| 007 | `token_mints`, `token_burns` event tables. |
| 008 | Bridge configuration tables. |
| 009 | Account flow metrics + balance refresh timestamp. |
| 010 | Daily stat history tables. |
| 011 | `delegations` history table. |
| 012 | `accounts.first_seen`, `accounts.last_seen`, `accounts.tx_count`. |
| 013 | `indexer_sync_status`. |
| 014 | `htlcs`. |
| 015 | `swap_retrievals`, `swap_assets`. |
| 016 | `bridge_time_challenges`. |
| 017 | `ptlcs`. |
| 018 | Corrects `fusions.expiration_height`. |
| 019 | `momentum_undo` and the reorganization rollback. |

### API

- `GET /api/v1/accounts/{address}` now returns `first_seen`,
  `last_seen`, and `tx_count`. `tx_count` matches `pagination.total`
  from the address's `/transactions` endpoint and is maintained
  incrementally as blocks are indexed (O(1) per request). See
  [accounts endpoint docs](docs/api/endpoints/accounts.md).
