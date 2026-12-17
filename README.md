# 115Deck

**English** | [简体中文](README.zh-CN.md)

[![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)

**115Deck** is an open-source (`Apache-2.0`), self-hosted **115 Cloud Drive unified workbench** built for personal servers and home NAS devices (such as QNAP via Portainer). It ships as a single lightweight container (**Go 1.24 + pure-Go SQLite WAL + embedded React 19 / TypeScript WebUI**) combining dual-mode 115 authentication, low-risk native SHA-1 rapid-upload sync, Aliyun OSS v2 resumable multipart transfer, and zero-download **Library Governance (`Insights`)** capabilities (cloud tree metadata snapshots, local vs. cloud offline diff, naming compatibility audits with safe POSIX fix scripts, cloud SHA-1 deduplication & storage insights, and scheduled patrols).

---

## Core Safety Guarantees

1. **Strictly Read-Only Source Mounts (`:ro`) & Zero Source Writes**: All local source directories (used by one-way sync, offline tree diff, and local naming audits) are designed to be mounted read-only (`:ro`). 115Deck never creates, modifies, renames, or deletes files in your source directories. Mount status is detected solely by reading `/proc/self/mountinfo` (zero probe writes), and the WebUI displays a prominent warning if a source path is mounted writable (`rw`). Naming remediation scripts are generated strictly for `local` audits, never executed by the container, do not hardcode host paths, and default to `--dry-run` (`DRY_RUN=1`) for manual host review.
2. **Cloud Append-Only & Strictly Read-Only Audit**: The sync engine enforces `conflict_policy = skip_and_record` at both the API and SQLite `CHECK` constraint levels, and the `Insights` governance module operates strictly as a read-only auditor over `remote_tree_cache`. 115Deck never exposes any backend endpoint, protocol method, or UI button to delete, move, overwrite, or silently rename existing files on 115 Cloud Drive. Same-name files with differing SHA-1 hashes are recorded non-destructively for human review.
3. **Zero Hardcoded Third-Party Public `AppID`**: 115Deck never embeds any third-party public `AppID`. OpenAPI authentication requires your own self-registered 115 Open Platform `AppID`, configured at runtime via the WebUI.
4. **Single-Instance `flock` & 4-Layer Rolling `refresh_token` Protection**: 115 OpenAPI `refresh_token` values are single-use rolling tokens. 115Deck protects them via process-level exclusive `flock` (`/data/115deck.lock`, rejecting concurrent instances sharing `/data`), per-account mutexes, monotonic `token_version` double-checks, and atomic SQLite `BEGIN IMMEDIATE` transactions paired with encrypted dual-write backups (`/data/auth_state.<account_id>.enc`).
5. **Encrypted Credential Vault & Permissive License Baseline**: All 115 tokens, cookies, and notification secrets are encrypted with **AES-256-GCM** using a 32-byte master key (`DECK_MASTER_KEY` or auto-generated `/data/.master.key` with `0600` permissions). All Go and frontend runtime dependencies are audited against a permissive license whitelist with zero `GPL`/`AGPL`/`LGPL`/`SSPL` code (see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)).

---

## Features & Roadmap

### Available in v0.1.0 (MVP)
- **Single-Container Workbench**: Go 1.24 static binary (`CGO_ENABLED=0`), zero-CGO SQLite (`modernc.org/sqlite`, WAL mode), embedded React 19 / TS WebUI (light & dark themes following `Frontend Standard v1.0.0`), non-root container (`10001:10001`), built-in `HEALTHCHECK`.
- **Dual-Mode 115 Auth Guardian**:
  - **115 OpenAPI**: Self-configured `AppID`, RFC 7636 PKCE QR login, 4-layer locked rolling `refresh_token` keepalive & startup reconciliation.
  - **Independent Client QR Cookie**: `alipaymini` (recommended), `wechatmini`, `tv`, and `qandroid` QR login plus emergency Cookie import, avoiding main-app session kicks.
  - Explicit per-account routing (`openapi_preferred` with opt-in `allow_cookie_fallback`, `openapi_only`, `cookie_only`).
- **Native SHA-1 Rapid-Upload & Aliyun OSS v2 Resumable Transfer**:
  - Single-pass streaming SHA-1 (`preid` first `128 KiB` + full `fileid`) and targeted range verification (`sign_check` for `>= 1 MiB` files), with zero WebDAV indirection.
  - Aliyun OSS SDK v2 multipart upload with persistent SQLite checkpoints, adaptive part sizing for files `> 80 GiB`, automatic STS token renewal, strict `x-oss-callback` response validation, and live upload rate limiting (`KB/s`).
- **Low-Risk One-Way Incremental Sync**:
  - Large-file-first queue (`size DESC, rel_path ASC`), `local_file_index` incremental caching, default concurrency `= 1`, per-account token-bucket throttling + randomized jitter, and HTTP `405`/`429`/captcha circuit breaker with exponential backoff (`1m -> 5m -> 15m -> 60m`).
  - Built-in NAS junk exclusions (`@Recycle`, `#recycle`, `.@__thumb`, `@eaDir`, `@Transcode`, `.DS_Store`, `*.tmp`, `*.part`, `*.!qB`, etc.), minimum file size filter, small-file density warning, and read-only naming compatibility preflight (leading/trailing spaces & sibling collisions, `> 255` UTF-8 bytes, control characters).
  - Cron scheduling, manual run/pause/cancel, and restart recovery.
- **Notifications, Live SSE & Redacted Diagnostics**:
  - Feishu custom bot (v2 HMAC-SHA256 signing) and generic Webhook (`X-115Deck-Signature` / `X-115Deck-Timestamp`) alerts for auth expiry, risk circuit trips, sync failures, and conflicts.
  - Live SSE telemetry (`/api/v1/events`) and strictly sanitized diagnostic snapshot export (`/api/v1/diagnostics/export`, stripping tokens, cookies, `AppID`, webhook secrets, and host paths).

### Implemented on `main` for v0.2 — Library Governance (`Insights`, Unreleased)
- **Zero-Download Cloud Metadata Snapshots (`remote_tree_cache`)**:
  - Dual-strategy snapshot engine (`mode: auto | export_dir | paged_bfs`) guarded by `internal/risk`: defaults to low-risk persisted-queue paged BFS (`page_size=1000`, capped at `<= 1150`) with **zero cloud writes/deletes** and complete `sha1`/`size`/`updated_at` metadata; supports optional `DirTreeExporter` capability probing on Cookie channels with transparent fallback (`strategy_used = export_dir_fallback_bfs`).
  - O(1) persistent resume queue (`tree_snapshot_queue`) supporting cancel, risk-circuit pause, restart recovery, and zero-duplicate checkpoint resume, with throttled SSE progress (`insights.snapshot_progress` / `insights.snapshot_updated`).
- **Local `:ro` vs. Cloud Offline 5-Way Tree Diff**:
  - Zero-network offline comparison reusing `local_file_index` SHA-1 caches and on-demand streaming hashing, classifying files into `matched`, `local_only`, `remote_only`, `conflict_sha1`, and `moved_or_renamed`.
  - Paginated filtering and redacted JSON / CSV report download (with CSV formula-injection neutralization and zero host `local_root` path leakage).
- **115 Naming Compatibility Deep Audit & Safe POSIX Fix Script**:
  - Dual-source (`local` `:ro` directory & `remote_snapshot` cached tree) audit covering 5 rule categories (leading/trailing spaces & sibling collisions, `> 255` UTF-8 bytes / 8.3 short-name / `> 4096`-byte paths, illegal control characters, cross-platform illegal characters / trailing dot / Windows reserved names, and case-insensitive sibling collisions).
  - Preview and download a deterministic, deepest-first POSIX `/bin/sh` rename script (`local` audits only — `remote_snapshot` strictly rejected with `400 fix_script_local_only`), featuring POSIX single-quote escaping, no hardcoded host paths (`--root` required), default `DRY_RUN=1` simulation, and per-item no-overwrite conflict guards (`mv -n --`).
- **Offline Cloud SHA-1 Deduplication & Storage Insights (Read-Only)**:
  - Zero-network analytics directly over `remote_tree_cache`: SHA-1 duplicate grouping with reclaimable redundant byte totals, recursive Top-N directory capacity rollups with `parent_cid` drill-down, 7 file categories + Top-N extension breakdown, and 6-tier hot/warm/cool/cold/archive/unknown age distribution.
  - **Cloud Read-Only Audit Guarantee**: zero delete, move, overwrite, or rename endpoints or UI buttons.
- **Scheduled Library Patrols & Redacted `insights_patrol` Alerts**:
  - Cron patrol schedules (`robfig/cron/v3`) orchestrating snapshot refresh, optional offline compare, naming audit, and storage insights with restart recovery and hot reload.
  - Extends Feishu and Webhook notification channels with `insights_patrol` subscriptions delivering strictly redacted aggregate counts (zero filenames, relative paths, host `local_root` paths, or credentials).
- **WebUI `Insights` (`/insights`)**:
  - Dynamically discovered via `/api/v1/capabilities`, adding a top-level **Insights** section (Snapshots / Offline Compare / Naming Audit / Deduplication & Storage / Scheduled Patrols), a Dashboard governance summary card, and Settings patrol alert toggles — built with zero new Go or npm dependencies and 100% compliant with `Frontend Standard v1.0.0`.

### Roadmap
- **v0.3 (Bidirectional & Open Interfaces)**: SHA-1 verified resumable batch downloads (isolated `/downloads` volume), offline download orchestration, and unified single-binary CLI / scoped API Key / MCP server.

---

## Quick Start (Docker Compose)

1. Prepare persistent `/data` storage and a read-only source directory on the host:

```bash
mkdir -p ./data ./sources/example
chown -R 10001:10001 ./data
```

2. Review and adjust [`compose.yaml`](compose.yaml), ensuring all source volumes keep the `:ro` suffix:

```yaml
services:
  115deck:
    image: ghcr.io/cosmogao/115deck:latest
    container_name: 115deck
    restart: unless-stopped
    stop_grace_period: 20s
    user: "10001:10001"
    ports:
      - "127.0.0.1:8115:8115"
    environment:
      TZ: "Asia/Shanghai"
      DECK_DATA_DIR: "/data"
      DECK_LISTEN_ADDR: ":8115"
      DECK_ALLOW_INSECURE_HTTP: "false"
      DECK_SHUTDOWN_TIMEOUT: "15s"
      DECK_LOG_LEVEL: "info"
    volumes:
      - ./data:/data
      - ./sources/example:/sources/example:ro
    healthcheck:
      test: ["CMD", "/usr/local/bin/115deck", "healthcheck"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 10s
```

3. Start the container (or uncomment `build: .` to build locally):

```bash
docker compose up -d
docker compose ps
```

4. Open the WebUI via your HTTPS reverse proxy (e.g., `https://deck.example.com`) — or `http://127.0.0.1:8115` if `DECK_ALLOW_INSECURE_HTTP=true` is enabled for local/trusted-LAN HTTP — and complete the first-boot admin setup.

---

## Environment Variables

| Variable | Default | Required | Description |
| --- | --- | --- | --- |
| `DECK_DATA_DIR` | `/data` | No | Persistent read-write directory for `115deck.db` (WAL), `115deck.lock`, `.master.key`, and `auth_state.*.enc`. Must never be shared by two running instances. |
| `DECK_LISTEN_ADDR` | `:8115` | No | HTTP listen address inside the container (also used by `115deck healthcheck`). |
| `DECK_MASTER_KEY` | *(auto-generated)* | No | Optional 32-byte AES-256-GCM master key (64 hex chars or Base64). When unset, 115Deck atomically generates `/data/.master.key` with `0600` permissions on first start. |
| `DECK_ALLOW_INSECURE_HTTP` | `false` | No | When `false`, admin session cookies enforce `Secure=true` (requires HTTPS reverse proxy). Set to `true` **only** when accessing directly over plain HTTP on a trusted LAN. |
| `DECK_ADMIN_USER` | *(empty)* | No | Optional initial admin username (3–64 chars, no whitespace). Must be paired with `DECK_ADMIN_PASSWORD`; ignored automatically once an admin already exists. |
| `DECK_ADMIN_PASSWORD` | *(empty)* | No | Optional initial admin password (`>= 8` chars), paired with `DECK_ADMIN_USER`. Remove from Compose after first boot if preferred. |
| `DECK_SHUTDOWN_TIMEOUT` | `15s` | No | Graceful shutdown drain timeout (positive Go duration, e.g., `15s`, `30s`). Keep container `stop_grace_period` slightly higher (e.g., `20s`). |
| `DECK_LOG_LEVEL` | `info` | No | Server log verbosity: `debug`, `info`, `warn`, or `error`. |
| `TZ` | `UTC` | No | Container timezone for cron schedules and logs (e.g., `Asia/Shanghai`). `tzdata` is pre-installed in the image. |

---

## QNAP Portainer Deployment Guide

A ready-to-use, sanitized QNAP Portainer Stack template is provided at [`deploy/qnap-portainer-compose.yaml`](deploy/qnap-portainer-compose.yaml).

### Step 1: Prepare `/data` and Permissions on QNAP
SSH into your QNAP NAS and create the persistent data folder:

```bash
mkdir -p /share/Container/115deck/data
chown -R 10001:10001 /share/Container/115deck/data
```

> **UID/GID & NAS Share Permissions**: The container runs non-root as `10001:10001` by default. If your NAS source shares restrict read access to a specific user/group, set `user: "<UID>:<GID>"` in the Compose template to an account that has **read-only** access to the source shares, and `chown -R <UID>:<GID> /share/Container/115deck/data` to match.

### Step 2: Deploy via Portainer Stacks
1. Open **Portainer → Stacks → Add stack**, name it `115deck`.
2. Paste [`deploy/qnap-portainer-compose.yaml`](deploy/qnap-portainer-compose.yaml) into the Web editor.
3. Map your NAS shared folders under `/sources/*` and **always keep `:ro`** at the end of every source mount (e.g., `/share/Public/example-archive:/sources/example-archive:ro`).
4. Click **Deploy the stack** and wait for health status `healthy`.

### Step 3: Network Security (HTTPS Reverse Proxy vs. Trusted LAN HTTP)

- **Recommended — HTTPS Reverse Proxy**:
  Keep `ports: ["127.0.0.1:8115:8115"]` and `DECK_ALLOW_INSECURE_HTTP: "false"`. Point your reverse proxy (QNAP Reverse Proxy, Nginx, Caddy, or Traefik) to `http://127.0.0.1:8115`.
  Because 115Deck streams live progress over **Server-Sent Events (`GET /api/v1/events`)**, disable response buffering for SSE on Nginx:
  ```nginx
  location / {
      proxy_pass http://127.0.0.1:8115;
      proxy_http_version 1.1;
      proxy_set_header Host $host;
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header X-Forwarded-Proto $scheme;
      proxy_buffering off;
      proxy_cache off;
      proxy_read_timeout 3600s;
  }
  ```
- **Trusted LAN Plain HTTP Only** (no HTTPS reverse proxy):
  If you access 115Deck directly over plain HTTP inside a trusted LAN (for example, `http://192.0.2.10:8115`), change the port mapping to `"8115:8115"` and explicitly set `DECK_ALLOW_INSECURE_HTTP: "true"`. Never expose plain HTTP to the public internet.

---

## Connecting 115 Accounts (Dual-Mode Authentication)

After logging in to the WebUI, open **Connections (连接与凭证)** and click **Add Account (新增账号)**.

### Mode A: 115 OpenAPI (Self-Registered `AppID` + PKCE QR Login)
1. Register a personal application on the official 115 Open Platform and obtain your own `AppID` (115Deck never bundles any shared or third-party `AppID`).
2. In **Connections**, enter your `AppID` on the account and click **OpenAPI PKCE QR Auth (OpenAPI 扫码授权)**.
3. 115Deck generates a high-entropy in-memory `code_verifier` (never persisted to disk, wiped immediately after exchange) and displays a QR code.
4. Scan and confirm using the official 115 mobile app. 115Deck exchanges the authorization code for an access token and rolling `refresh_token`, encrypts them with AES-256-GCM into SQLite and `/data/auth_state.<account_id>.enc`, and automatically maintains them under `flock` + per-account mutex protection.

### Mode B: Independent Client QR Cookie (`alipaymini` / `wechatmini` / `tv` / `qandroid`)
1. In **Connections**, click **Independent Client QR Cookie (独立端扫码)** on the account.
2. Choose an independent client channel — **`alipaymini` (recommended)**, `wechatmini`, `tv`, or `qandroid` — to avoid kicking out your primary phone or web browser sessions.
3. Scan and confirm the QR code in the 115 app (or use **Emergency Cookie Import** to paste `UID=...; CID=...; SEID=...` if QR login is temporarily unavailable).
4. Configure the account's **Dual-Mode Routing Policy**:
   - `openapi_preferred` *(recommended)*: Always prefer OpenAPI; optionally enable `allow_cookie_fallback` so 115Deck falls back to the independent Cookie channel if OpenAPI suffers prolonged unavailability, while periodically probing OpenAPI for recovery.
   - `openapi_only`: Strictly use OpenAPI.
   - `cookie_only`: Strictly use the independent Cookie channel.

---

## Database Migrations, Upgrades & Cold-Backup Rollback

115Deck enforces a **forward-only numbered SQLite migration contract** (`schema_migrations`, starting at `001_init.sql` in `v0.1` and advancing losslessly to `002_insights.sql` in `v0.2`) with `journal_mode = WAL`, `foreign_keys = ON`, `busy_timeout = 5000`, and `synchronous = FULL`. Upgrading from `v0.1` to `v0.2` preserves 100% of existing admin accounts, 115 accounts, encrypted credentials, sync jobs, `local_file_index`, `remote_tree_cache`, notification channels, and settings; `Insights` can immediately read migrated `remote_tree_cache` entries on first boot. Down-migrations are intentionally unsupported; deterministic rollback relies on an offline cold backup of `/data`.

### Critical Files Inside `/data`
- `115deck.db`, `115deck.db-wal`, `115deck.db-shm` — SQLite database and active WAL/SHM files.
- `.master.key` (`0600`) — Auto-generated AES-256-GCM master key (unless `DECK_MASTER_KEY` is supplied via environment variable). **Keep this safe**: losing the master key makes encrypted credentials undecryptable.
- `auth_state.<account_id>.enc` — Encrypted dual-write recovery snapshots for rolling OpenAPI tokens.
- `115deck.lock` — Process-level `flock` file (recreated automatically on startup).

### Safe Upgrade Procedure
1. **Stop the container cleanly** so SQLite flushes WAL frames and releases `flock`:
   ```bash
   docker compose stop 115deck
   ```
2. **Cold-backup the entire `/data` directory** (always copy `115deck.db`, `-wal`, `-shm`, `.master.key`, and `auth_state.*.enc` together while stopped):
   ```bash
   tar -cpzf "115deck-data-backup-$(date +%Y%m%d-%H%M%S).tar.gz" -C ./data .
   ```
3. **Pull the new image tag and start**:
   ```bash
   docker compose pull 115deck
   docker compose up -d 115deck
   docker compose exec 115deck /usr/local/bin/115deck healthcheck
   ```

### Deterministic Rollback Procedure
If you need to revert to an earlier version after an upgrade:
1. Stop the container: `docker compose stop 115deck`
2. Restore the pre-upgrade `/data` cold backup archive (preserving permissions, especially `0600` on `.master.key` and `10001:10001` ownership):
   ```bash
   rm -rf ./data/* ./data/.master.key
   tar -xpzf 115deck-data-backup-<timestamp>.tar.gz -C ./data
   chown -R 10001:10001 ./data
   chmod 0600 ./data/.master.key 2>/dev/null || true
   ```
3. Pin the previous image tag in `compose.yaml` and run `docker compose up -d 115deck`.

---

## Local Development, Build & Verification

### Prerequisites
- Go `1.24+`
- Node.js `22+` and `npm`
- Python `3.11+` (standard library only, for validation & compliance scripts)
- Docker with Buildx (for single-container and multi-arch builds)

### Build & Full Local Check Suite

```bash
# 1. Verify pinned Frontend Standard v1.0.0 integrity and token/contrast assertions
(cd docs/frontend-standard && sha256sum -c MANIFEST.sha256)
python3 docs/frontend-standard/validate.py

# 2. Public repository hygiene & secret scan
bash scripts/check-hygiene.sh

# 3. Frontend install, typecheck & production build (embedded by Go)
(cd web && npm ci && npm run typecheck && npm run build)

# 4. Dependency license whitelist & THIRD_PARTY_NOTICES.md sync gate
go mod download
bash scripts/check-licenses.sh

# 5. Go static analysis, race-detector unit/E2E tests & static binary build
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go build -trimpath -o ./115deck ./cmd/115deck

# 6. Validate Compose templates & build multi-arch container image
docker compose -f compose.yaml config -q
docker compose -f deploy/qnap-portainer-compose.yaml config -q
docker buildx build --platform linux/amd64,linux/arm64 .
```

You can also run the end-to-end cold-start smoke test script against any running local/container instance:

```bash
bash scripts/smoke-e2e.sh \
  --base-url http://127.0.0.1:8115 \
  --source-dir /sources/sample \
  --expect-mount-status ro
```

---

## Documentation Index

- [Architecture Design (ZH)](docs/design.md) — Confirmed D1–D5 architecture baseline, six-layer design, and SQLite schema.
- [v0.2 Library Governance Architecture (ZH)](docs/design-v0.2.md) — `002_insights.sql` schema, dual-strategy snapshots, 5-way offline diff, naming audit & POSIX fix scripts, storage analytics, and scheduled patrols.
- [REST API & SSE Contract (ZH)](docs/api.md) — Complete `/api/v1` endpoints (including `/api/v1/modules/insights/*`), error semantics, and SSE event schemas.
- [Protocol Spike Report — v0.1 (ZH)](docs/protocol-spike.md) — 115 OpenAPI vs. independent Cookie protocol verification and dependency rationale.
- [Protocol Spike Report — v0.2 Tree Snapshot (ZH)](docs/protocol-spike-v0.2.md) — `ListDir` pagination limits (`<= 1150`), native `export_dir` constraints, and dual-strategy fallback design.
- [Changelog](CHANGELOG.md) — Release history (`v0.1.0` and `Unreleased` v0.2 changes).
- [Third-Party Notices](THIRD_PARTY_NOTICES.md) — Full direct and transitive dependency license inventory (zero added dependencies in v0.2).
- [Agent & Contributor Guidelines (ZH)](AGENTS.md) — Repository index, engineering guardrails, and Frontend Standard rules.

---

## License

115Deck is licensed under the **[Apache License 2.0](LICENSE)**. See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) for third-party dependency licenses and notices.
