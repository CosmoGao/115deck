# Changelog

All notable changes to **115Deck** are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.4.4] - 2026-12-24

### Fixed

- **Cookie recycle verification.** A generic `invalid_file_response` could hide which step failed. 115Deck now keeps separate redacted reason codes for the move-to-bin receipt, the original file lookup by ID and the Cookie folder lookup for that same ID. A later lookup failure no longer overwrites the move error in `recovery_hint.write_reason_code`.
- **Missing files.** A lookup establishes absence only when it returns an empty list on success or a recognized missing-item code, with no conflicting evidence. The Cookie channel also checks the same ID as a folder. 115Deck rejects statistics without an identifier, conflicting or incorrect IDs, parse errors, warnings, authentication failures and risk-control responses as proof of recycling.

### Added

- **Check a missing receipt on the original plan** with `POST /api/v1/modules/fileops/plans/{id}/recycle-receipt` or the MCP tool `deck_verify_cloud_recycle_receipt`. This works for confirmed, single-item recycle plans that failed or were interrupted, including older `recycle_requested` and `recycled_pending_verification` checkpoints.
- As the original caller with recycle permission, start with read-only `mode=check`. Use `mode=apply` **only if `can_apply=true`**. It repeats verification and saves `recycle_item_id` and `recovery_hint.revert_endpoint` in one local transaction. Look for `applied=true` to confirm success. Neither mode writes to the drive, queues a batch or restores a file. Restoration requires separate confirmation.
- Both modes recheck access to the original parent folder, confirm the original ID is absent and check `rb_pass` locks on the bin and individual entries. Exactly one new entry must match the original parent, name, size, request time window and SHA-1 when present in the preview. After excluding that entry, 115Deck compares the digest of all remaining recycle-bin IDs with the pre-write snapshot. Later recycling can change the digest and block verification. If evidence is insufficient, keep the checkpoint and check the official 115 client before retention expires. Avoid probing with a general retry.

This patch leaves the frontend unchanged. Integration tests used simulated upstreams and temporary databases. **Cloud file operations on live 115 accounts remain unverified.**

### Upgrading from v0.4.3, v0.4.2 or v0.4.1

All three upgrade paths preserve schema 4, existing checkpoints and configuration. There are no migrations, new dependencies, expanded permissions or changes to feature defaults. Both public Compose templates keep `DECK_ENABLE_CLOUD_FILEOPS` off by default.

1. **Stop 115Deck and make a cold backup of the entire `/data` volume.** Include hidden files, the generated `.master.key` if present and any SQLite WAL/SHM files. Verify the backup. Securely save the original image digest, configuration and any external `DECK_MASTER_KEY`.
2. Change only `image` to the published v0.4.4 multi-architecture reference pinned by its immutable digest. Keep the existing settings, including `DECK_ENABLE_CLOUD_FILEOPS`, the `/data` volume, read-only source mounts (`:ro`) and any separate download volume.
3. Restart and verify that `GET /api/v1/health` reports `version=0.4.4` and `db.schema_version=4`. To inspect an old single-item checkpoint without writing to the drive, start with `mode=check` on the original plan.
4. **To roll back**, stop 115Deck, set aside the upgraded data and restore the complete cold backup into an empty data directory. Restore the original configuration, matching master key and previous image digest. Restart and verify the original version and schema 4. Review key permissions and revocations before reconnecting clients. Restoring local data cannot undo cloud operations.

## [0.4.3] - 2026-12-23

### Fixed

- **Cookie folder paths.** Missing paths in remote file and folder details could block organize and recycle previews. In `fileopswire`, an explicit JSON `null` or empty array (`[]`) no longer hides a later valid `path` or `paths` field. If the initial response for a non-root item leaves `ancestors` empty, 115Deck makes live, read-only checks on the same locked Cookie channel, following parent folders up to 128 levels. Each lookup respects the account rate limit and circuit breaker.
  Folder authorization still fails closed. 115Deck never invents ancestors or reports the target as `not_found` just because an ancestor is missing. The existing folder checks and OpenAPI channel behavior are unchanged.
- **MCP preview timeouts.** The CLI's 30-second HTTP default no longer overrides the `115deck mcp` stdio bridge's 60-second timeout per frame. This prevents Cookie organize previews from timing out at 30 seconds under default rate limiting. Explicit `--timeout` values, cancellation signals, rate limits and the 30-second default for other CLI commands still apply.

This patch keeps schema 4 without a migration, adds no dependencies or permissions and leaves feature switches unchanged. Integration tests used a simulated upstream. **Cloud file operations on live 115 accounts remain unverified.** If you already use this feature, recheck details and previews after upgrading without confirming any cloud changes.

### Upgrading from v0.4.2 or v0.4.1

Both upgrade paths keep schema 4 and existing permissions. A direct upgrade from v0.4.1 also includes the v0.4.2 folder alignment fix in both pickers. Both public Compose templates keep `DECK_ENABLE_CLOUD_FILEOPS` off by default.

1. **Stop 115Deck and make a cold backup of the entire `/data` volume**, including hidden files and any SQLite WAL/SHM files. Verify the backup. Securely save the original v0.4.2 or v0.4.1 image digest, configuration and any external `DECK_MASTER_KEY`.
2. Change only `image` to the published v0.4.3 multi-architecture reference pinned by its immutable digest. Keep all settings, including the current `DECK_ENABLE_CLOUD_FILEOPS` value, the `/data` volume, read-only source mounts (`:ro`) and any separate download volume. Restart and check that `GET /api/v1/health` reports `version=0.4.3` and `db.schema_version=4`.
3. **To roll back**, stop 115Deck, set aside the upgraded data and restore the full cold backup into an empty data directory. Restore the original configuration, matching master key and saved v0.4.2 or v0.4.1 image digest. Restart and verify the original version and schema 4. Restoring the backup reverts later local changes. Review key permissions and revocations before reconnecting clients.

## [0.4.2] - 2026-12-23

### Fixed

- Folder icons and names now align to the left in the Name column of both the remote folder picker and the single-file download picker. Long folder names, breadcrumb paths and the folder ID (CID) on the confirmation button wrap as needed. This display fix leaves selection logic, the backend, APIs and dependencies unchanged.

### Upgrading from v0.4.1

The database stays on schema 4. This update adds no permissions and changes no defaults. Both public Compose templates keep `DECK_ENABLE_CLOUD_FILEOPS` off by default.

1. **Stop 115Deck and make a cold backup of the entire `/data` volume**, including hidden files and any SQLite WAL/SHM files. Verify the backup. Securely save the v0.4.1 image digest, configuration and any external `DECK_MASTER_KEY`.
2. Change only the image to the published v0.4.2 multi-architecture digest. Keep all settings and volumes, including read-only source mounts (`:ro`). Restart and check that health reports version `0.4.2` and schema 4.
3. **To roll back**, stop 115Deck, set aside the upgraded data and restore the full cold backup into an empty data directory. Restore the original configuration, matching master key and saved v0.4.1 image digest. Restart and verify version `0.4.1` and schema 4. Restoring the backup reverts later local changes, so review key permissions and revocations before reconnecting clients.

## [0.4.1] - 2026-12-23

### Added

- Administrators can edit an active API key’s scopes, cloud account and root directories in Settings or via `PATCH /api/v1/api-keys/{id}`. Clients use the same key with the new permissions on their next request. The expiry stays the same. Revoked, expired or otherwise inactive keys cannot be edited.

### Upgrading from v0.4.0

- The database stays on schema 4. The upgrade grants no additional permissions to existing keys. Both Compose templates keep `DECK_ENABLE_CLOUD_FILEOPS` off by default.
- **Stop 115Deck and make a cold backup of the entire `/data` volume** before upgrading. Include hidden files and any SQLite WAL/SHM files. Verify the backup and save the original image digest, configuration and any external master key. Change only the image, keeping your settings and volume mounts.
- To roll back, stop the service, set aside the upgraded data and restore the previous image, configuration, matching master key and full backup together. Check key permissions and revocations before reconnecting clients. Restoring the backup reverts local changes made since the snapshot.

## [0.4.0] - 2026-12-22

**115Deck v0.4.0** adds opt-in cloud file management. Sync remains append-only and Insights stays read-only.

### Upgrading from v0.3

- **Stop 115Deck and make a cold backup of the entire `/data` volume** before starting v0.4.0. Include hidden files and any SQLite WAL/SHM files. Verify the backup and securely save the original Compose configuration, image digest and any external `DECK_MASTER_KEY`. Startup runs `004_v04_fileops.sql` to migrate schema 3 to 4 even when file management is off.
- To roll back, stop 115Deck and restore the previous image, configuration, matching master key and complete cold backup together. Never open schema 4 with the old binary. Restoring local data cannot undo cloud operations.
- `DECK_ENABLE_CLOUD_FILEOPS` defaults to `false`. An administrator must also enable each account, restrict root folder IDs (CIDs), actions and batch size, and opt in to recycling separately. Existing `read` and `operate` keys gain no cloud write access.

### Added

- Inspect files and preview selected comparison rows or explicit actions in the WebUI, REST API, CLI and both MCP transports. Preview makes no cloud changes. Review planned folders, conflicts and preserved siblings, then confirm the plan to create folders, rename or move files.
- Separate `cloud_organize` and `cloud_recycle` grants bind each cloud key to one account and authorized folders. Both the account policy and the key must cover the source and destination.
- Recycling requires a readable, unlocked bin and separate confirmation of the exact item count. Restore one item at a time from its local plan record after verifying the receipt, original folder access and absence of name conflicts. Permanent deletion and emptying the bin are unavailable.
- Each plan keeps its preview channel and supports idempotent confirmation, live pre-write checks, per-step retries, progress events, redacted notifications and aggregate diagnostics.
- Non-root container tests cover schema 3 upgrades and simulated OpenAPI and Cookie operations, including partial failures and rate limits. **Live 115 accounts remain untested.** No Go or npm dependencies were added.

## [0.3.0] - 2026-12-18

**115Deck v0.3.0** adds resumable downloads with SHA-1 verification, cloud offline jobs and automation through the CLI and MCP.

### Upgrading from v0.1 or v0.2

- **Stop 115Deck and make a cold backup of the entire `/data` volume** before starting v0.3.0. Include hidden files and any SQLite WAL/SHM files. Save the original Compose configuration, image digest and any external `DECK_MASTER_KEY` securely. Startup migrates the database to schema 3. To roll back, stop the service and restore the previous image, matching backup and master key together.
- **Local downloads are off by default.** To enable them, mount a dedicated writable volume at `/downloads` and set `DECK_DOWNLOAD_DIR=/downloads`. Keep it separate from `/data` and every source directory on both host and container. Keep all `/sources/*` mounts read-only (`:ro`). Cloud offline jobs need no download volume.

### Added

- Added the `download` and `offline` modules for both OpenAPI and independent Cookie sessions. Both use the existing per-account throttling, fallback and circuit breakers.
- Added verified downloads for individual files, directory trees and cloud-only comparison results. The queue supports size priority, bandwidth limits, pause, resume, cancellation, HTTP Range, link renewal, full-file SHA-1 verification and atomic commit.
- Added batch offline submissions, quota and remote progress queries, low-frequency reconciliation, local history cleanup, SSE updates and redacted Feishu/Webhook notifications for both modules.
- Added scoped API keys with expiration, last-use tracking and immediate revocation, a JSON CLI in the server binary, a Go MCP server at `POST /api/v1/mcp`, a `115deck mcp` stdio bridge and the [OpenAPI 3.1 contract](https://github.com/CosmoGao/115deck/blob/v0.3.0/docs/openapi.yaml).
- Added the Tasks page, Dashboard summaries, a shortcut from Insights comparisons and an API key and CLI/MCP panel in Settings.

### Changed

- Forward migration `003_v03_tasks.sql` adds download tasks, checkpoints, offline history and an API key index.
- Extended capability discovery, diagnostics, both Compose templates and the English and Chinese guides. No new Go or npm dependencies.
- CI now exercises both historical database upgrades, isolated downloads, the CLI and both MCP transports in non-root containers, including shutdown and recovery. Transfer tests use a simulated HTTPS upstream. Transfers with a live 115 account remain unverified.

### Fixed

- A missing or unverifiable download mount now disables local downloads, even when the directory is writable on the container filesystem.
- Concurrent downloads to the same destination now use separate checkpoints and serialize writes to protect verified files. If a file already exists, 115Deck skips it when the SHA-1 matches and records a conflict by default when it differs. Choose `rename_with_suffix` to keep both files.
- Both MCP transports now declare the required arguments for `deck_create_download_task` by `source_type`. Use `account_id`, `pick_code` and `file_name` for `file`, or `account_id` and `remote_cid` for `dir`. For `compare_remote_only`, only `compare_run_id` is required alongside `source_type`.

### Security

- Downloads require a matching full-file SHA-1 before commit. Missing expected digests fail the item and preserve its checkpoint. Mismatches discard the damaged partial file.
- Download checks reject overlaps with data or source roots, traversal and symlink escapes. Existing cloud files cannot be deleted or overwritten.
- Keys default to `read`. Explicit `operate` adds six controlled MCP triggers to the eleven read tools. Only an administrator session can manage passwords, credentials, notifications and API keys. Invalid Bearer credentials cannot fall back to that session.
- Only the creation response returns the key secret. Storage retains a prefix and SHA-256 digest. Account responses for key clients omit AppID. Diagnostics omit key material, credentials and host paths. The hygiene gate detects hardcoded API keys.

## [0.2.0] - 2026-12-18

**v0.2.0 — Library Governance (`Insights`: Zero-Download Metadata Audit & Storage Insights)** release of **115Deck**, shipping with **zero new Go or npm dependencies** and 100% lossless forward-compatible SQLite upgrade from `v0.1.0`.

### Added

#### Protocol Extension, Architecture Archive & `002_insights.sql` Forward Migration
- Archived v0.2 architecture baseline (`docs/design-v0.2.md`) and cloud tree snapshot protocol spike report (`docs/protocol-spike-v0.2.md`).
- Extended `internal/provider` with optional `DirTreeExporter` interface (`StartExportDir` / `PollExportDir`), `ErrUnsupportedCapability`, `MaxListDirLimit` (`<= 1150`) clamping across OpenAPI and Cookie `ListDir`, pure-Go Cookie `export_dir` UTF-16LE/UTF-16BE/UTF-8 directory tree parser (`internal/provider/cookie/export_dir.go`), and precise `Router.Capabilities().ExportDir` reporting with single-call read-only routing and `internal/risk` enforcement.
- Added forward-only lossless SQLite migration `internal/db/migrations/002_insights.sql` (without modifying `001_init.sql`): extends `remote_tree_cache` with default-empty `snapshot_id` and `rel_path` columns + indexes, and introduces `tree_snapshots`, `tree_snapshot_queue`, `compare_runs`, `compare_items`, `naming_audit_runs`, `naming_audit_items`, `patrol_schedules`, and `patrol_runs`.
- Added `module.CapInsights` capability constant and `insights_patrol` notification subscription (`internal/modules/notify`) consuming `insights.patrol_completed` and `insights.patrol_failed` for Feishu and Webhook channels.

#### Cloud Metadata Snapshots, Offline Diff, Naming Deep Audit & Storage Insights Engines
- **Cloud Metadata Snapshot Engine** (`internal/insights/snapshot`): dual-strategy (`auto` / `export_dir` / `paged_bfs`) tree metadata collector defaulting to low-risk persisted-queue paged BFS (zero cloud writes/deletes, complete `sha1`/`size`/`updated_at`), O(1) resumable checkpoint queue (`tree_snapshot_queue`), orphan cleanup on full completion, cancel / risk-pause / restart recovery, and throttled SSE events (`insights.snapshot_progress`, `insights.snapshot_updated`).
- **Local `:ro` vs. Cloud Offline Compare Engine** (`internal/insights/compare`): zero-network 5-way classifier (`matched`, `local_only`, `remote_only`, `conflict_sha1`, `moved_or_renamed`), on-demand single-pass SHA-1 reusing `local_file_index`, paginated item filtering, and redacted JSON / CSV report export with CSV formula-injection neutralization.
- **115 Naming Compatibility Deep Audit & Safe POSIX Fix Script** (`internal/insights/naming`): dual-source (`local` `:ro` & `remote_snapshot`) 5-category rule engine (leading/trailing spaces & sibling collisions, `> 255` UTF-8 bytes / 8.3 short-name / `> 4096`-byte path, control characters, cross-platform illegal characters / trailing dot / Windows reserved names, case-insensitive sibling collisions) and deterministic deepest-first POSIX `/bin/sh` fix script preview/download (`local` audits only, `DRY_RUN=1` default, POSIX single-quote escaping, `mv -n --` no-overwrite guards, no hardcoded host paths).
- **Offline Cloud SHA-1 Deduplication & Storage Analytics** (`internal/insights/storage`): strictly zero-network, read-only queries over `remote_tree_cache` for overview metrics, SHA-1 duplicate groups and reclaimable byte totals, recursive Top-N directory rollups with `parent_cid` drill-down, 7 file categories & Top-N extension distribution, and 6-tier hot/warm/cool/cold/archive/unknown mtime temperature buckets.

#### Insights `DeckModule`, Scheduled Patrols, REST/SSE API & WebUI
- Registered `insights` `DeckModule` (`internal/modules/insights`, version `0.2.0`, capabilities `["insights", "export_dir"]`) with complete `/api/v1/modules/insights/*` REST endpoints, Cron scheduled 5-step patrol orchestrator (`robfig/cron/v3`), startup recovery, graceful shutdown drain, and updated `docs/api.md` contract.
- Built the embedded WebUI **Insights (`/insights`)** page (`web/src/pages/InsightsPage.tsx` and `web/src/components/insights/{Snapshots,Compare,Naming,Storage,Patrols}Tab.tsx`) dynamically discovered via `/api/v1/capabilities`, plus a Dashboard governance summary card, SSE live updates, and Settings `insights_patrol` notification subscription — strictly compliant with `Frontend Standard v1.0.0`.

#### Upgrade Compatibility, E2E Smoke & Documentation
- Added `scripts/seed_v01_fixture.go`, strengthened `internal/db` and `internal/server` `v0.1 -> v0.2` forward-upgrade regression tests, extended `scripts/smoke-e2e.sh` across full v0.2 `insights` flows and `v0.1 -> v0.2` upgrade verification (including recursive source-directory zero-write assertions), and added a non-root single-container `v0.1 -> v0.2` upgrade compatibility smoke step in `.github/workflows/ci.yml`.
- Synchronized `README.md`, `README.zh-CN.md`, `AGENTS.md`, `docs/design.md`, `docs/api.md`, and `THIRD_PARTY_NOTICES.md`.

### Changed
- Expanded `GET /api/v1/diagnostics/export` (`internal/server/diagnostics_handler.go`) to include sanitized `insights` summaries (`recent_snapshots`, `patrol_schedules`, `recent_patrol_runs`, `recent_compare_runs`, `recent_naming_audits`) while scrubbing `local_root` paths across `sync_jobs`, `compare_runs`, `naming_audit_runs`, and `patrol_schedules`.
- Updated `GET /api/v1/capabilities` to expose registered `insights` module metadata alongside `notify` and `sync`.

### Security
- Enforced strict **Cloud Read-Only Audit** guarantees across `v0.2`: zero endpoints, protocol methods, or UI controls to delete, move, overwrite, or rename cloud files; `remote_snapshot` naming audits strictly reject fix-script export (`400 fix_script_local_only`).
- Enforced strict **Source `:ro` Zero-Write** guarantees across offline compare and local naming audits, verified with recursive host-directory integrity checks in E2E smoke tests.
- Enforced strict **Redaction & Zero-Leakage** across compare JSON/CSV exports (stripping host `local_root` and neutralizing CSV formulas), POSIX fix scripts (parameterized `--root`, never embedding host paths), `insights_patrol` alerts (whitelist aggregate counters only), and diagnostic exports.

## [0.1.0] - 2026-12-17

Initial **v0.1 MVP** release of **115Deck**, a self-hosted, single-container (`Apache-2.0`) 115 Cloud Drive workbench for personal servers and home NAS deployments.

### Added

#### Single-Container Foundation & Security Base
- Single-binary **Go 1.24 + SQLite (WAL, pure-Go `modernc.org/sqlite`, zero CGO) + embedded React 19 / TypeScript** architecture (`cmd/115deck`, `web/embed.go`).
- Process-level non-blocking exclusive file lock (`flock /data/115deck.lock`) preventing concurrent instances from sharing the same `/data` directory (`internal/lock`).
- AES-256-GCM encrypted credential vault (`internal/crypto`) with versioned ciphertext (`v1:`) and automatic `0600` atomic master key generation at `/data/.master.key` when `DECK_MASTER_KEY` is unset.
- Numbered forward-only SQLite migration runner (`schema_migrations`, `internal/db/migrations/001_init.sql`) enforcing `WAL`, `foreign_keys = ON`, `busy_timeout = 5000`, and `synchronous = FULL`.
- Built-in lightweight admin authentication (`internal/authweb`) using Argon2id password hashing and `HttpOnly + SameSite=Lax` session cookies (`Secure=true` by default; `DECK_ALLOW_INSECURE_HTTP` opt-in for trusted LAN HTTP).
- Strongly typed `DeckModule` extensibility registry (`internal/module`), `/api/v1/health`, `/api/v1/capabilities`, in-memory event bus (`internal/events`), and `115deck healthcheck` / `115deck version` subcommands.
- Multi-arch (`linux/amd64`, `linux/arm64`) non-root (`10001:10001`) `Dockerfile` (`alpine:3.21`), root `compose.yaml`, and QNAP Portainer stack template (`deploy/qnap-portainer-compose.yaml`).

#### Dual-Mode 115 Auth Guardian, Protocol Adapters & Global Risk Guard
- Protocol Spike verification report (`docs/protocol-spike.md`) and clean `CloudProvider` abstraction (`internal/provider`).
- **115 OpenAPI adapter** (`internal/provider/openapi`): user-supplied `AppID` (zero hardcoded third-party public `AppID`), RFC 7636 PKCE QR login (`code_verifier` memory-only and erased upon exchange), and 4-layer rolling `refresh_token` protection (`flock` + per-account mutex + monotonic `token_version` double-check + SQLite `BEGIN IMMEDIATE` transaction & atomic `auth_state.<account_id>.enc` dual-write reconciliation + proactive keepalive).
- **Independent client QR Cookie adapter** (`internal/provider/cookie`): supports `alipaymini` (recommended), `wechatmini`, `tv`, and `qandroid` QR login plus emergency Cookie import, constant-time NIST P-224 ECDH (`filippo.io/nistec`) + AES-128-CBC + bounds-checked LZ4 block decoding for `uplb/4.0/initupload.php`.
- Explicit account-level dual-mode router (`openapi_only`, `cookie_only`, `openapi_preferred` with explicit `allow_cookie_fallback` opt-in and periodic OpenAPI recovery probing).
- Global per-account risk guard (`internal/risk`): token bucket rate limiting, randomized inter-file jitter, HTTP `405`/`429`/captcha circuit breaking with exponential backoff (`1m -> 5m -> 15m -> 60m`), and manual circuit resume.

#### Streaming SHA-1 & Aliyun OSS v2 Resumable Transfer Engine
- Single-pass streaming SHA-1 hasher (`internal/transfer/hasher.go`) computing both `preid` (first `128 KiB`) and `fileid` (full file) in one sequential read, plus targeted `io.SectionReader` range verification for `>= 1 MiB` `sign_check` challenges.
- Aliyun OSS SDK v2 (`Apache-2.0`) multipart resumable uploader (`internal/transfer/oss_uploader.go`): automatic adaptive part sizing (`10 MiB` default; auto-scaled above `80 GiB` to stay `<= 10000` parts), SQLite-persisted `upload_checkpoints` resume across interruptions, automatic STS credential refresh on expiry, strict `x-oss-callback` / `x-oss-callback-var` pass-through & response validation, and live hot-adjustable upload bandwidth throttling.

#### One-Way Incremental Sync Engine, Naming Preflight, Alerts & REST/SSE API
- Strictly read-only source scanner (`internal/modules/sync`): zero writes to source directories, `/proc/self/mountinfo` `:ro`/`rw` detection with writable-source warning, built-in NAS junk exclusions (`@Recycle`, `.@__thumb`, `@eaDir`, `.DS_Store`, temporary download extensions, etc.), `min_file_size_bytes` filter, and small-file density warning.
- Large-file-first queue (`size DESC, rel_path ASC`), incremental `local_file_index` caching, strict append-only / zero-overwrite cloud policy (`conflict_policy = 'skip_and_record'` enforced in both API and SQLite `CHECK`), non-destructive conflict acknowledgment, and read-only naming compatibility preflight (leading/trailing spaces & sibling collisions, `> 255` UTF-8 bytes, control characters `0x00–0x1F` / `0x7F`).
- Cron scheduler (`robfig/cron/v3`), manual run/pause/cancel controls, and startup recovery for interrupted runs and expired checkpoints.
- Redacted notification engine (`internal/modules/notify`, `internal/redact`): Feishu custom bot (v2 HMAC-SHA256 signing) and generic Webhook (`X-115Deck-Signature` / `X-115Deck-Timestamp`), with encrypted channel storage and test delivery.
- Complete REST API, SSE live event stream (`/api/v1/events` with heartbeat & graceful shutdown drain), and strictly redacted diagnostics snapshot export (`/api/v1/diagnostics/export`), documented in `docs/api.md`.

#### WebUI (Frontend Standard v1.0.0 Compliant)
- Full React 19 + TypeScript + Vite + Tailwind CSS v4 interface embedded via Go `embed` (`web/`), strictly implementing the vendored `Frontend Standard v1.0.0` (`docs/frontend-standard/`) with light/dark semantic tokens and original `115Deck` brand assets (`web/project-brand.json`).
- Complete pages: first-boot setup & login (`Auth`), live dashboard with SSE telemetry (`Dashboard`), sync jobs / runs / queue / conflicts & naming issues / remote directory picker (`Sync`), dual-mode 115 account & QR auth manager (`Connections`), and notifications / global risk thresholds / password / theme / redacted diagnostics export (`Settings`).

#### Compliance, Documentation & CI Gates
- Bilingual documentation (`README.md` and `README.zh-CN.md`), architecture design (`docs/design.md`), API contract (`docs/api.md`), protocol spike report (`docs/protocol-spike.md`), and complete third-party dependency license inventory (`THIRD_PARTY_NOTICES.md`).
- Hardened CI & local verification scripts: `scripts/check-licenses.sh` (D1 permissive license whitelist + `node_modules` `LICENSE` text inspection + `THIRD_PARTY_NOTICES.md` sync check), `scripts/check-hygiene.sh` (public repository hygiene & secret scan), and `scripts/smoke-e2e.sh` (end-to-end cold-start smoke test used in GitHub Actions multi-arch Docker CI).

[Unreleased]: https://github.com/CosmoGao/115deck/compare/v0.4.4...HEAD
[0.4.4]: https://github.com/CosmoGao/115deck/compare/v0.4.3...v0.4.4
[0.4.3]: https://github.com/CosmoGao/115deck/compare/v0.4.2...v0.4.3
[0.4.2]: https://github.com/CosmoGao/115deck/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/CosmoGao/115deck/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/CosmoGao/115deck/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/CosmoGao/115deck/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/CosmoGao/115deck/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/CosmoGao/115deck/releases/tag/v0.1.0
