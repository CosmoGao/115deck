# 115Deck

**English** | [简体中文](README.zh-CN.md)

[![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)

**115Deck** is an open-source (`Apache-2.0`), self-hosted **115 Cloud Drive unified workbench** built for personal servers and home NAS devices (such as QNAP via Portainer). It ships as a single lightweight container (**Go 1.24 + pure-Go SQLite WAL + embedded React 19 / TypeScript WebUI**) combining dual-mode 115 authentication, low-risk native SHA-1 rapid-upload sync, Aliyun OSS v2 resumable multipart transfer, and zero-download **Library Governance (`Insights`)** capabilities (cloud tree metadata snapshots, local vs. cloud offline diff, naming compatibility audits with safe POSIX fix scripts, cloud SHA-1 deduplication & storage insights, and scheduled patrols).

---

## Core Safety Guarantees

1. **Strictly Read-Only Source Mounts (`:ro`) & Zero Source Writes**: All local source directories (used by one-way sync, offline tree diff, and local naming audits) are designed to be mounted read-only (`:ro`). 115Deck never creates, modifies, renames, or deletes files in your source directories. Mount status is detected solely by reading `/proc/self/mountinfo` (zero probe writes), and the WebUI displays a prominent warning if a source path is mounted writable (`rw`). Naming remediation scripts are generated strictly for `local` audits, never executed by the container, do not hardcode host paths, and default to `--dry-run` (`DRY_RUN=1`) for manual host review.
2. **Append-only sync and read-only audits**. Sync enforces `conflict_policy = skip_and_record` in the API and SQLite. Same-name files with different SHA-1 values enter the conflict queue. Insights audits the metadata cache. Only the separate, opt-in [file management module](#cloud-file-management-v04) can change selected cloud files after confirmation.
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

### Available in v0.2.0 — Library Governance (`Insights`)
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
  - **Read-only audits**. Selecting comparison rows passes only their IDs to a separate preview. Audits never modify cloud files.
- **Scheduled Library Patrols & Redacted `insights_patrol` Alerts**:
  - Cron patrol schedules (`robfig/cron/v3`) orchestrating snapshot refresh, optional offline compare, naming audit, and storage insights with restart recovery and hot reload.
  - Extends Feishu and Webhook notification channels with `insights_patrol` subscriptions delivering strictly redacted aggregate counts (zero filenames, relative paths, host `local_root` paths, or credentials).
- **WebUI `Insights` (`/insights`)**:
  - Dynamically discovered via `/api/v1/capabilities`, adding a top-level **Insights** section (Snapshots / Offline Compare / Naming Audit / Deduplication & Storage / Scheduled Patrols), a Dashboard governance summary card, and Settings patrol alert toggles — built with zero new Go or npm dependencies and 100% compliant with `Frontend Standard v1.0.0`.

### v0.3.0 — Downloads and automation

- **Verified downloads**. Start a file or directory download from `/tasks`, or import cloud-only entries from an Insights comparison. The queue prioritizes large files, defaults to one worker and supports throttling, pause, resume and per-file SHA-1 verification. Downloads to the same destination use separate checkpoints to protect verified files.
- **Offline jobs**. Open `/tasks?tab=offline`, choose an account and cloud folder, then submit one link per line. Track quota and remote progress. Clearing local history leaves remote jobs and files intact.
- **Automation**. Create a scoped key at `/settings?tab=api-keys`. The CLI and MCP bridge use the same `115deck` binary and connect to the running service over HTTP. Both MCP transports list the [required download arguments](docs/api.md#创建下载任务的参数) for each source type.

Local downloads stay off until you configure a separate writable volume. The v0.3.0 transfer tests used a simulated upstream. Transfers with a live 115 account remain unverified.

### v0.4.0 — Controlled file operations

[Cloud file management](#cloud-file-management-v04) is off by default. Select files in an Insights comparison or in Tasks, preview the changes, then confirm a plan to create folders, rename or move files. Recycling requires separate permission and a second confirmation. Neither `read` nor `operate` grants cloud file management permissions.

### v0.4.1 — Edit API key permissions

Administrators can change an active key’s scopes, cloud account and authorized folders in Settings. Clients use the same key with the new permissions on their next request. Upgrading alone grants no additional permissions.

### v0.4.2 — Folder alignment in both pickers

The remote folder picker and the single-file download picker now left-align folder icons and names in the Name column. Long folder names, breadcrumb paths and the folder ID (CID) on the confirmation button wrap as needed. Selection behavior is unchanged.

### v0.4.3 — Cookie folder paths and MCP preview timeouts

When a file or folder response omits its path, the Cookie channel now checks parent folders live using read-only requests. Organize and recycle previews still block items whose folder access cannot be verified. The `115deck mcp` stdio bridge now allows 60 seconds per frame by default, so the CLI's 30-second timeout no longer cuts short rate-limited previews.

### v0.4.4 — Cookie recycle verification and missing receipts

The Cookie channel now keeps separate redacted reason codes for the move-to-bin receipt, the file lookup and the folder lookup by the same ID. Ambiguous responses cannot confirm that the file is missing. If a single-item recycle plan stopped before recording its receipt, the original caller can [check the plan](docs/api.md#已有计划的安全补查) and save a verified receipt locally. Neither step writes to the drive, queues a batch or restores the file.

---

## Quick Start (Docker Compose)

**Before upgrading an existing instance**, stop 115Deck and [make a cold backup of the entire `/data` volume](#upgrade). Upgrades from v0.4.3, v0.4.2, v0.4.1 or v0.4.0 keep schema 4. Keep your configuration and mounts and replace only the image reference.

Both public Compose templates default to `latest` with cloud file management disabled. The example below uses the `v0.4.4` tag for a new installation. Once v0.4.4 is published, use the **Pinned multi-arch image** reference from its [GitHub Releases](https://github.com/CosmoGao/115deck/releases) entry for upgrades. It includes the immutable image digest.

1. Prepare persistent `/data` storage and a read-only source directory on the host:

```bash
mkdir -p ./data ./sources/example
chown -R 10001:10001 ./data
```

2. Review and adjust [`compose.yaml`](compose.yaml), ensuring all source volumes keep the `:ro` suffix:

```yaml
services:
  115deck:
    image: ghcr.io/cosmogao/115deck:v0.4.4
    container_name: 115deck
    restart: unless-stopped
    stop_grace_period: 20s
    user: "10001:10001"
    ports:
      - "127.0.0.1:8115:8115"
    environment:
      TZ: "Asia/Shanghai"
      DECK_DATA_DIR: "/data"
      # DECK_DOWNLOAD_DIR: "/downloads"
      # DECK_ENABLE_CLOUD_FILEOPS: "false"
      DECK_LISTEN_ADDR: ":8115"
      DECK_ALLOW_INSECURE_HTTP: "false"
      DECK_SHUTDOWN_TIMEOUT: "15s"
      DECK_LOG_LEVEL: "info"
    volumes:
      - ./data:/data
      - ./sources/example:/sources/example:ro
      # - ./downloads:/downloads:rw
    healthcheck:
      test: ["CMD", "/usr/local/bin/115deck", "healthcheck"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 10s
```

3. Start the container and check its status.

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
| `DECK_DOWNLOAD_DIR` | *(empty)* | No | Set to the separate writable mount `/downloads` to enable verified downloads. |
| `DECK_ENABLE_CLOUD_FILEOPS` | `false` | No | Enable the file management workflow. Account policy and plan confirmation still apply. |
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

File management plans always use the channel selected at preview, even when fallback is enabled.

---

## Getting started with downloads and offline jobs

1. **Opt in to local writes**. Create an empty directory on the host (`./downloads` in the standard template) writable by the container user (default `10001:10001`). Uncomment both `DECK_DOWNLOAD_DIR: "/downloads"` and the `:/downloads:rw` volume in the standard or [QNAP template](deploy/qnap-portainer-compose.yaml). Keep every `/sources/*:ro` mount read-only. Check both host and container paths for overlaps, nesting or aliases with `/data`, `/sources` and all sync roots.
2. Run `docker compose config -q && docker compose up -d`. Check that Tasks reports storage enabled and isolated. A missing dedicated mount keeps downloads disabled (`409 download_dir_unavailable`). Leaving `DECK_DOWNLOAD_DIR` unset returns `409 download_dir_not_configured` on task creation. Use relative destination subdirectories only. Absolute paths, `..` and symlink escapes return `400 path_isolation_violation`.
3. Try one file first. Downloads resume from the byte offset in `.115deck.part` via HTTP Range. The worker commits a file only when its full SHA-1 matches the expected digest from the task or provider. With no usable digest, the item fails with `checksum_unavailable` before the CDN request and keeps any existing partial file. Retry when the provider supplies the digest or create a new single-file task with a trusted `--expected-sha1`. A mismatch (`checksum_mismatch`) discards the damaged partial file so a retry starts from zero. Conflicting files are skipped and recorded by default, with an option to keep a suffixed copy. Resume interrupted jobs after restart. Subscribe to `download_task` and `offline_task` for redacted notifications.
4. Cloud offline jobs work without the downloads volume. Submit up to 50 `magnet:`, `ed2k://`, `http(s)://`, `ftp://` or `thunder://` links at a time. The service polls only for active jobs. You can also refresh remote progress manually.

### Scoped API keys and the single-binary CLI

In Settings → API Key & CLI / MCP, issue a default `read` key, pick an expiry and save the one-time secret immediately in a secret manager. Use one key per client. Revoke and replace lost keys.

Only administrators can edit permissions in the key list, and only for active keys. Revoked keys, expired keys and keys with invalid grants cannot be edited. Changes take effect on the next request and appear in the security audit log. The secret and expiry stay the same, so clients need no reconfiguration.

Inject `DECK_API_KEY` into the client process from the secret manager. Run these examples with a local binary, or replace `115deck` with `docker compose exec -T -e DECK_API_KEY 115deck /usr/local/bin/115deck` to use the container.

```bash
export DECK_SERVER_URL=http://127.0.0.1:8115
115deck status --json
115deck accounts list --json
115deck download storage-status --json
115deck offline list --json
```

Use a separate, explicitly authorized `operate` key only in trusted automation. The following commands create jobs. Set `ACCOUNT_ID`, `PICK_CODE` and `LINK` to your own inputs. Set `EXPECTED_SHA1` to the trusted 40-digit hexadecimal SHA-1 of the original file.

```bash
115deck download create --account "$ACCOUNT_ID" --source file --pick-code "$PICK_CODE" --file-name sample.txt --expected-sha1 "$EXPECTED_SHA1" --dest-subdir restore
115deck offline submit --account "$ACCOUNT_ID" --cid 0 --url "$LINK"
```

### MCP server

Start with `read`. This stdio example assumes a client with `mcpServers` support and the binary on `PATH`. Supply placeholders through your client's secret settings. Keep real keys out of source control.

```json
{
  "mcpServers": {
    "deck-read": {
      "command": "115deck",
      "args": ["mcp", "--server", "http://127.0.0.1:8115"],
      "env": { "DECK_API_KEY": "<READ_KEY>" }
    }
  }
}
```

For Streamable HTTP, use the URL and headers below in your client. Use HTTPS across hosts. Set `Bearer <READ_KEY>` for normal access. Configure a separate client as shown only when it needs to trigger operations.

```json
{
  "url": "http://127.0.0.1:8115/api/v1/mcp",
  "headers": { "Authorization": "Bearer <OPERATE_KEY>" }
}
```

Both transports enforce the same policy. After `initialize`, check `tools/list`. In v0.4 a `read` key exposes 13 query tools including `deck_get_status`. A direct write call returns `-32003 insufficient_scope`. An `operate` key adds six triggers including `deck_submit_offline_task`. Neither tier can change passwords or manage credentials, notification settings or keys. Neither can modify existing cloud files. Revocation takes effect on the next request (HTTP 401).

---

## Cloud file management (v0.4)

The [file management module](docs/design-v0.4.md) uses the same permissions in the WebUI, REST API, CLI and MCP. Integration tests used temporary databases and simulated upstreams for both OpenAPI and Cookie. **Cloud file operations on live 115 accounts remain unverified.**

### Enable only the access you need

1. **Deployment**. Leave `DECK_ENABLE_CLOUD_FILEOPS` unset or `false` for read-only inspection and plan history. To opt in, set it to `"true"` in the Compose environment and recreate the service with `docker compose up -d 115deck`. Check `fileops_enabled` in authenticated `GET /api/v1/capabilities`. Setting it back to `"false"` and recreating disables writes.
2. **Account policy**. In an admin session open `/settings?tab=fileops`. Enable one account, restrict root folder IDs (CIDs), select allowed actions and cap the batch size. CID `0` covers the entire drive and requires extra confirmation. Recycling and restoration require a separate opt-in (`allow_recycle`), off by default.
3. **Caller**. At `/settings?tab=api-keys`, an administrator can issue a key for automation or, starting with v0.4.1, edit an active key. Bind it to one account and the smallest set of folders. Both policy and key must cover the source and destination. Grant `cloud_organize` for folder creation, rename and move, or `cloud_recycle` for recycling and restoration. Each implies only `read`. Keys with only `read` or `operate` cannot write through this module (REST `403`, MCP `-32003 insufficient_scope`).
4. **Plan confirmation**. Select specific comparison rows or open `/tasks?tab=fileops`. Preview saves a local plan with zero cloud writes. Review the source, target, conflicts, `planned_mkdirs`, `preserved_siblings` and `channel_planned`. Only the original caller may confirm the exact `plan_digest` before expiry (default 30 minutes). Reuse the same idempotency key when resending a confirmation.

### Preview one file with the CLI or MCP

Inject the scoped key as `DECK_API_KEY` as described above. For this fictional example, put the following array in `items.json`. Only file `1001` (`ep01_cutA.mkv`) moves. The second cut, subtitles, poster and metadata stay in the original folder. Allow `mkdir` if the destination folder is missing.

```json
[
  {"action":"move_and_rename","file_id":"1001","target_root_cid":"10","target_rel_path":"Season 01/Demo Show - S01E01.mkv"}
]
```

```bash
115deck fileops inspect --account-id demo --file-id 1001 --json
115deck fileops preview --account-id demo --items-file items.json --json
```

**The next command writes to the cloud.** After reviewing the preview, set `PLAN_ID` and `PLAN_DIGEST` to its returned values. The CLI derives a repeatable execution key from the digest.

```bash
115deck fileops execute --plan-id "$PLAN_ID" --digest "$PLAN_DIGEST" --confirm --json
115deck fileops status --plan-id "$PLAN_ID" --items --json
```

The Cookie channel may need to verify each parent folder separately. Every lookup counts toward the account rate limit. The `115deck mcp` stdio bridge allows 60 seconds per HTTP request by default. Other CLI commands default to 30 seconds. For deeper folders or larger batches, use `115deck mcp --timeout 2m` and check your MCP client's own timeout.

For the same preview over Streamable HTTP or `115deck mcp` stdio, send this request after initialization.

```json
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"deck_preview_cloud_fileops","arguments":{"account_id":"demo","items":[{"action":"move_and_rename","file_id":"1001","target_root_cid":"10","target_rel_path":"Season 01/Demo Show - S01E01.mkv"}]}}}
```

Read every page with `deck_get_fileops_plan` until `has_more=false`. After approval call `deck_execute_cloud_fileops` with `plan_id`, `plan_digest` and `idempotency_key`. For REST use `POST /api/v1/modules/fileops/plans` then `POST /api/v1/modules/fileops/plans/{id}/execute` with the digest and key. See the [API reference](docs/api.md) for paging, cancellation and item results.

### Checks, recovery and retries

- OpenAPI uses the Open Platform file and recycle-bin endpoints. Cookie checks the directory endpoint on a file lookup miss and sends one file per batch-style operation. Both [channels](docs/protocol-spike-v0.4.md) stay pinned to the preview. Missing capabilities block the operation. Rate limits pause the plan (`paused_risk`) without switching channels.
- Before writing, 115Deck rechecks ancestry, file ID, parent CID, name, size and SHA-1 when available. If `checksum_available=false`, the four other file fields must match. Changed sources and occupied targets are skipped. Review each item and use `115deck fileops retry-failed --plan-id "$PLAN_ID" --confirm` only for failed or interrupted steps. A completed move is preserved if the subsequent rename fails.
- **Recycling** also requires `confirm_recycle=true` and `expected_recycle_count` matching the preview (CLI `--confirm-recycle --recycle-count N`). An unreadable or locked bin (`rb_pass=1`) blocks recycling. Check `recycle_item_id` and `recovery_hint` promptly. Permanent deletion and emptying the bin are unavailable.
- **Missing restore link after recycling**. Keep the original plan. As its original caller, use `deck_verify_cloud_recycle_receipt` with `plan_id` and `mode=check`. If `can_apply=true`, use `mode=apply` to verify again and save the local receipt. Neither mode writes to the drive. If evidence is incomplete, check the official recycle bin before the retention period ends. Avoid resubmitting the file or probing with a general retry. See [receipt checks](docs/api.md#已有计划的安全补查).
- **Restore one file** using the **local plan item** `item_id` with `115deck fileops revert --plan-id "$PLAN_ID" --item-id "$ITEM_ID" --confirm`. The service rechecks the recycle receipt, access to the original folder and availability of the original name. Restoring requires a matching record in the bin and in the local plan.

---

## v0.4.4 cold backup, upgrade and rollback

- **Upgrades from v0.4.3, v0.4.2, v0.4.1 or v0.4.0** keep schema 4 and existing checkpoints. There are no migrations, new dependencies, expanded permissions or changes to feature defaults. Existing API keys retain their scopes, account bindings and authorized folders.
- **From v0.3 or earlier**. Startup applies missing migrations in order. Even with file management disabled, `004_v04_fileops.sql` migrates schema 3 to 4. It retains accounts, encrypted credentials, jobs, comparisons, downloads, offline history and API keys. Migrations are forward-only.

### Critical Files Inside `/data`
- `115deck.db`, `115deck.db-wal`, `115deck.db-shm` — SQLite database and active WAL/SHM files.
- `.master.key` (`0600`) — Auto-generated AES-256-GCM master key (unless `DECK_MASTER_KEY` is supplied via environment variable). **Keep this safe**: losing the master key makes encrypted credentials undecryptable.
- `auth_state.<account_id>.enc` — Encrypted dual-write recovery snapshots for rolling OpenAPI tokens.
- `115deck.lock` — Process-level `flock` file (recreated automatically on startup).

### Upgrade

Pause transfers and schedules. Securely save the original Compose configuration, image digest and any external `DECK_MASTER_KEY`. The example uses a `./data` bind mount, GNU tar and an operator who can preserve ownership. Choose protected backup storage outside the repository. Stop 115Deck, archive the entire volume including hidden files and any WAL/SHM files, then compare the archive with the stopped volume. Resolve any differences before upgrading.

```bash
set -e
umask 077
backup="../115deck-data-$(date +%Y%m%d-%H%M%S).tar.gz"
docker compose stop 115deck
tar -cpzf "$backup" -C ./data .
tar -dzf "$backup" -C ./data
```

In your existing Compose configuration, change only `image` to the v0.4.4 reference pinned by its published multi-architecture digest (`ghcr.io/cosmogao/115deck:v0.4.4@sha256:<digest>`). Keep the same master key, network, environment (including the current `DECK_ENABLE_CLOUD_FILEOPS` setting), `/data` volume, read-only sources (`:ro`) and any separate download volume. Both public templates disable cloud file management by default. Do not overwrite your configuration with a template.

```bash
docker compose config -q
docker compose pull 115deck
docker compose up -d --wait 115deck
docker compose exec -T 115deck /usr/local/bin/115deck healthcheck
curl -fsS http://127.0.0.1:8115/api/v1/health
```

Check that health reports `status=ok`, `version=0.4.4`, `db.schema_version=4`, `db.journal_mode=wal` and `lock.held=true`. Sign in and verify that `fileops_enabled` in `GET /api/v1/capabilities` matches your original setting (default `false`). Check accounts, sync jobs, comparisons, downloads, offline history and key scopes before resuming schedules.

**If an old single-item recycle plan lacks a receipt**, check for a `recycle_requested` or `recycled_pending_verification` checkpoint on a confirmed plan marked `failed` or `interrupted`.

1. As the original caller with recycle permission, use [the receipt endpoint or MCP tool](docs/api.md#已有计划的安全补查) on that plan with read-only `mode=check`.
2. Use `mode=apply` to recheck the evidence only if `can_apply=true`. Confirm `applied=true` and reopen the plan to verify `recycle_item_id` and `recovery_hint.revert_endpoint`. Both modes leave the drive unchanged. Restoration requires separate confirmation.
3. If verification fails, keep the checkpoint. Later recycling can change the digest of all other recycle-bin IDs even when one entry matches. Check the official 115 client before retention expires. Do not recycle the file again or use a general retry to probe the result.

### Deterministic rollback

Restoring the snapshot undoes permission changes and key revocations made after the backup. It also discards new local records needed for single-item restoration. Set `backup` to the full archive taken before the upgrade. Suspend client access, stop 115Deck, move the upgraded data aside and restore the archive into an empty directory. Never open schema 4 with a v0.3 or earlier binary.

```bash
set -e
docker compose stop 115deck
tar -tzf "${backup:?}" >/dev/null
saved="../data-after-upgrade-$(date +%Y%m%d-%H%M%S)"
test ! -e "$saved"
mv ./data "$saved"
mkdir ./data
tar --numeric-owner -xpzf "$backup" -C ./data
tar -dzf "$backup" -C ./data
```

Restore the original Compose configuration, pin the previous image digest and restore the matching master key. Verify ownership and the generated `.master.key` mode (`0600`, if present) before starting.

```bash
set -e
docker compose config -q
docker compose up -d --wait 115deck
docker compose exec -T 115deck /usr/local/bin/115deck healthcheck
curl -fsS http://127.0.0.1:8115/api/v1/health
```

Verify the original version, schema and job history. For v0.4.3, v0.4.2, v0.4.1 or v0.4.0, health must report the restored version and `db.schema_version=4`. Before reconnecting clients, review key permissions and revocation status. Revoke keys again if needed. Keep `/downloads` separate. Rolling back cannot undo remote submissions or cloud file changes. If tokens rotated after the backup, reauthorize affected accounts.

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
go vet scripts/seed_v03_fixture.go
go test -race -count=1 ./...
CGO_ENABLED=0 go build -trimpath -o ./115deck ./cmd/115deck

# 6. Validate Compose templates & build multi-arch container image
docker compose -f compose.yaml config -q
docker compose -f deploy/qnap-portainer-compose.yaml config -q
docker buildx build --platform linux/amd64,linux/arm64 .
```

On Linux, test cold starts, isolated storage, CLI, MCP, upgrades and restarts with disposable containers. This requires Python 3, GNU tar and OpenSSL. The tests use synthetic upstream responses and private test volumes. Keep them away from live instances. The `upgrade-v03` and `fileops` modes require direct host access to a Docker internal bridge on Linux.

```bash
docker build --build-arg VERSION=dev -t 115deck:smoke .
for mode in full downloads upgrade-v01 upgrade-v02 upgrade-v03 fileops; do
  bash scripts/smoke-e2e.sh --image 115deck:smoke --mode "$mode" || exit 1
done
```

---

## Documentation Index

- [Architecture Design (ZH)](docs/design.md) — Confirmed D1–D5 architecture baseline, six-layer design, and SQLite schema.
- [v0.2 Library Governance Architecture (ZH)](docs/design-v0.2.md) — `002_insights.sql` schema, dual-strategy snapshots, 5-way offline diff, naming audit & POSIX fix scripts, storage analytics, and scheduled patrols.
- [v0.3 architecture](docs/design-v0.3.md) · [Download and offline protocols](docs/protocol-spike-v0.3.md)
- [v0.4 file management](docs/design-v0.4.md) · [OpenAPI and Cookie protocols](docs/protocol-spike-v0.4.md) · [OpenAPI 3.1](docs/openapi.yaml)
- [REST API, MCP & SSE Contract (ZH)](docs/api.md) — Complete `/api/v1` endpoints (including `/api/v1/modules/insights/*`), error semantics, and SSE event schemas.
- [Protocol Spike Report — v0.1 (ZH)](docs/protocol-spike.md) — 115 OpenAPI vs. independent Cookie protocol verification and dependency rationale.
- [Protocol Spike Report — v0.2 Tree Snapshot (ZH)](docs/protocol-spike-v0.2.md) — `ListDir` pagination limits (`<= 1150`), native `export_dir` constraints, and dual-strategy fallback design.
- [Changelog](CHANGELOG.md) — Release notes and version comparisons.
- [v0.4.4 release verification (ZH)](docs/releases/v0.4.4.md) — Pinned image digest, Linux checksums, Cookie recycle verification, and receipt checks on v0.4.3 plans via REST and MCP.
- [v0.4.3 release verification (ZH)](docs/releases/v0.4.3.md) — Pinned image digest, Linux checksums, Cookie folder path lookups, MCP stdio timeouts, and upgrade and rollback tests.
- [v0.4.2 release verification (ZH)](docs/releases/v0.4.2.md) — Pinned image digest, Linux checksums, folder and file picker alignment, and upgrade and rollback tests.
- [v0.4.1 release verification (ZH)](docs/releases/v0.4.1.md) — Pinned image digest, Linux checksums, API key permissions, and upgrade and rollback tests.
- [v0.4.0 release verification (ZH)](docs/releases/v0.4.0.md) — Pinned image digest, checksums for both Linux architectures, and upgrade test results.
- [Third-Party Notices](THIRD_PARTY_NOTICES.md) — Full direct and transitive dependency license inventory (zero added dependencies in v0.4).
- [Agent & Contributor Guidelines (ZH)](AGENTS.md) — Repository index, engineering guardrails, and Frontend Standard rules.

---

## License

115Deck is licensed under the **[Apache License 2.0](LICENSE)**. See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) for third-party dependency licenses and notices.
