# 115Deck v0.1 MVP REST API 与 SSE 事件流契约

本文档定义 115Deck v0.1 服务端对外提供的全部 HTTP REST 接口与 Server-Sent Events（SSE）实时事件流契约，供 WebUI 与集成测试统一遵循。

## 1. 通用约定

- **基础路径**：`/api/v1`
- **编码格式**：请求与响应统一为 `application/json; charset=utf-8`（SSE 为 `text/event-stream; charset=utf-8`；诊断导出附带 `Content-Disposition: attachment`）。
- **鉴权边界**：
  - 公开端点（无需 Session Cookie）：
    - `GET /api/v1/health`
    - `GET /api/v1/auth/status`
    - `POST /api/v1/auth/setup`
    - `POST /api/v1/auth/login`
  - 其余全部 `/api/v1/*` 端点（含 `/api/v1/events`）均受管理员 Session Cookie（`deck_session`，`HttpOnly + SameSite=Lax`，默认 `Secure=true`）保护，未登录访问统一返回 HTTP `401`：
    ```json
    { "error": { "code": "unauthorized", "message": "authentication required" } }
    ```
- **错误响应格式**：
  ```json
  { "error": { "code": "<error_code>", "message": "<sanitized_message>" } }
  ```
  - 注意：115 上游账号凭据过期统一返回 HTTP `409`（`code: "upstream_auth_expired"`），严禁返回 `401` 以免前端误判管理员会话失效。
  - 上游 405/429 限流、验证码或风控熔断窗口返回 HTTP `429`（`code: "risk_circuit_open"` 或 `"upstream_rate_limited"`）。
- **安全红线**：
  - 任何接口均不返回明文 `access_token`、`refresh_token`、Cookie（`UID`/`CID`/`SEID`/`KID`）、通知加签 `secret` 或原始 Webhook Token；
  - 严禁存在覆盖、删除或静默重命名 115 远端文件的接口。

---

## 2. 系统健康、管理员鉴权与能力发现

### `GET /api/v1/health`（公开）
返回服务版本、SQLite WAL 状态与 `flock` 独占锁状态。
- **响应 `200 OK`**（异常降级时 `503`）：
  ```json
  {
    "status": "ok",
    "version": "0.1.0",
    "commit": "dev",
    "build_date": "unknown",
    "go_version": "go1.24.9",
    "db": { "status": "ok", "journal_mode": "wal", "foreign_keys": true, "synchronous": 2, "schema_version": 1 },
    "lock": { "held": true, "status": "ok" }
  }
  ```

### `GET /api/v1/auth/status`（公开）
检查是否已完成首次管理员初始化及当前登录态。
- **响应 `200 OK`**：
  ```json
  {
    "initialized": true,
    "authenticated": true,
    "user": { "id": "uuid", "username": "admin" },
    "allow_insecure_http": false
  }
  ```

### `POST /api/v1/auth/setup`（公开，仅未初始化时允许）
- **请求体**：`{ "username": "admin", "password": "strong-password" }`（用户名 3–64 字符无空白，密码 >= 8 字符）
- **响应 `201 Created`**（同时下发 `Set-Cookie: deck_session=...`）：`{ "user": { "id": "...", "username": "admin" } }`

### `POST /api/v1/auth/login`（公开）
- **请求体**：`{ "username": "admin", "password": "..." }`
- **响应 `200 OK`**（下发 `Set-Cookie`）：`{ "user": { "id": "...", "username": "admin" } }`

### `POST /api/v1/auth/logout`（需鉴权）
- **响应 `200 OK`**（清理 Cookie）：`{ "ok": true }`

### `GET /api/v1/auth/me`（需鉴权）
- **响应 `200 OK`**：`{ "user": { "id": "...", "username": "admin" } }`

### `GET /api/v1/capabilities`（需鉴权）
返回所有已注册的 `DeckModule`（`notify`、`sync`）、已启用能力集合与每个 115 账号的实时通道能力摘要，供前端按能力动态渲染导航与操作。
- **响应 `200 OK`**：
  ```json
  {
    "version": "0.1.0",
    "modules": [
      {
        "id": "notify",
        "name": "通知告警",
        "version": "0.1.0",
        "enabled": true,
        "description": "...",
        "required_capabilities": [],
        "provided_capabilities": ["notify"]
      },
      {
        "id": "sync",
        "name": "单向增量同步",
        "version": "0.1.0",
        "enabled": true,
        "description": "...",
        "required_capabilities": ["upload"],
        "provided_capabilities": ["upload"]
      }
    ],
    "capabilities": ["notify", "upload"],
    "accounts": [
      {
        "account_id": "uuid",
        "name": "家庭主账号",
        "status": "active_openapi",
        "routing_mode": "openapi_preferred",
        "active_channel": "openapi",
        "capabilities": {
          "channel": "openapi",
          "user_info": true,
          "list_dir": true,
          "mkdir": true,
          "upload_init": true,
          "upload_sign_check": true,
          "upload_oss": true,
          "upload_resume": true,
          "export_dir": false
        }
      }
    ]
  }
  ```

---

## 3. 115 账号与双模连接（`/api/v1/accounts`，需鉴权）

### `AccountView` 对象结构
```json
{
  "id": "uuid",
  "name": "家庭主账号",
  "user_id_115": "10001",
  "app_id": "用户自配AppID",
  "routing_mode": "openapi_preferred",
  "allow_cookie_fallback": true,
  "status": "active_openapi",
  "active_channel": "openapi",
  "last_channel": "openapi",
  "degraded": false,
  "space_total": 10995116277760,
  "space_used": 107374182400,
  "last_probed_at": "2026-12-17T08:00:00Z",
  "risk_paused_until": null,
  "risk_reason": "",
  "openapi": {
    "configured": true,
    "app_id": "用户自配AppID",
    "token_version": 2,
    "access_expires_at": "2026-12-17T10:00:00Z",
    "refresh_status": "idle",
    "last_refreshed_at": "2026-12-17T08:00:00Z",
    "last_error": ""
  },
  "cookie": {
    "configured": true,
    "client_channel": "alipaymini",
    "refresh_status": "idle",
    "updated_at": "2026-12-17T08:00:00Z",
    "last_error": ""
  },
  "risk": {
    "account_id": "uuid",
    "paused": false,
    "paused_until": null,
    "remaining": 0,
    "trip_count": 0,
    "trigger": "",
    "reason": "",
    "requests_per_second": 1,
    "burst": 1
  },
  "capabilities": { "...": "..." },
  "created_at": "2026-12-17T08:00:00Z",
  "updated_at": "2026-12-17T08:00:00Z"
}
```
> 枚举值：`routing_mode` 为 `openapi_only` | `cookie_only` | `openapi_preferred`；`status` 为 `unconfigured` | `active_openapi` | `active_cookie` | `degraded_cookie` | `auth_expired` | `risk_paused`。

| 方法与路径 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/accounts` | 列举全部账号 | 无 | `200`: `{ "items": [AccountView] }` |
| `POST /api/v1/accounts` | 新建账号 | `{ "name": "...", "app_id"?: "...", "routing_mode"?: "openapi_preferred", "allow_cookie_fallback"?: false }` | `201`: `{ "account": AccountView }` |
| `GET /api/v1/accounts/{id}` | 获取单账号详情 | 无 | `200`: `{ "account": AccountView }` |
| `PUT /api/v1/accounts/{id}` / `PATCH` | 更新名称、`app_id`、路由策略与降级开关 | `{ "name"?: "...", "app_id"?: "...", "routing_mode"?: "...", "allow_cookie_fallback"?: true }` | `200`: `{ "account": AccountView }` |
| `PUT /api/v1/accounts/{id}/routing` | 仅更新双模路由策略与降级开关 | `{ "routing_mode"?: "...", "allow_cookie_fallback"?: true }` | `200`: `{ "account": AccountView }` |
| `DELETE /api/v1/accounts/{id}` | 删除账号并清理 `.enc` 加密备份 | 无 | `200`: `{ "ok": true }` |
| `POST /api/v1/accounts/{id}/openapi/qr/start` | 发起 OpenAPI PKCE 扫码（无用户 `app_id` 返回 400） | `{ "app_id"?: "..." }`（可选覆盖并保存） | `200`: `{ "session": { "session_id", "account_id", "uid", "qrcode", "expires_at" } }` |
| `GET /api/v1/accounts/{id}/openapi/qr/status` | 轮询 PKCE 扫码状态，确认后自动换票加密落盘并擦除 `code_verifier` | `?session_id=...` | `200`: `{ "result": { "session_id", "status": "waiting\|scanned\|authorized\|expired\|cancelled", "message", "token_version", "expires_at" } }` |
| `DELETE /api/v1/accounts/{id}/openapi/qr` | 主动取消 PKCE 会话并擦除内存 `code_verifier` | `?session_id=...` | `200`: `{ "ok": true }` |
| `POST /api/v1/accounts/{id}/cookie/qr/start` | 发起独立端扫码登录（默认 `alipaymini`） | `{ "client_channel"?: "alipaymini\|wechatmini\|tv\|qandroid" }` | `200`: `{ "session": { "session_id", "account_id", "client_channel", "uid", "qrcode", "expires_at" } }` |
| `GET /api/v1/accounts/{id}/cookie/qr/status` | 轮询独立端扫码状态，确认后加密落盘 | `?session_id=...` | `200`: `{ "result": { "session_id", "client_channel", "status", "message", "user_id" } }` |
| `POST /api/v1/accounts/{id}/cookie/import` | 应急导入原始 Cookie（须含 `UID`/`CID`/`SEID`） | `{ "cookie": "UID=...; CID=...; SEID=...", "client_channel"?: "alipaymini" }` | `200`: `{ "account": AccountView, "user_info": UserInfo \| null }` |
| `POST /api/v1/accounts/{id}/probe` | 手动探活并刷新空间配额（降级态会顺带探测 OpenAPI 恢复） | 无 | `200`: `{ "account": AccountView, "user_info": UserInfo }` |
| `POST /api/v1/accounts/{id}/resume-risk` | 人工解除该账号风控熔断 | 无 | `200`: `{ "account": AccountView }` |
| `GET /api/v1/accounts/{id}/dirs` | 列举 115 远端目录（供目录选择器使用） | `?cid=0&offset=0&limit=200&only_dirs=false` | `200`: `{ "cid", "entries": [DirEntry], "total", "offset", "limit", "has_more", "channel_used" }` |

---

## 4. 单向增量同步模块（`/api/v1/modules/sync`，需鉴权）

### `MountCheckResult`（只读挂载检测）
```json
{
  "path": "/sources/photos",
  "resolved_path": "/sources/photos",
  "exists": true,
  "is_dir": true,
  "mount_point": "/sources/photos",
  "fs_type": "ext4",
  "status": "ro",
  "read_only": true,
  "source_writable_warning": false,
  "message": "源目录处于只读挂载（:ro）"
}
```
> 仅通过读取 `/proc/self/mountinfo` 判定（非 Linux 降级返回 `status: "unknown"`），绝不向源目录写入任何测试文件。

| 方法与路径 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/modules/sync/summary` | 总览聚合指标（秒传命中率、冲突数、命名异常数等） | 无 | `200`: `{ "total_jobs", "active_runs", "total_uploaded_rapid", "total_uploaded_oss", "rapid_hit_rate", "total_bytes_uploaded", "pending_files", "conflict_count", "naming_blocked_count", "failed_count" }` |
| `GET /api/v1/modules/sync/exclude-defaults` | 获取内置默认排除 NAS 目录与临时文件模板 | 无 | `200`: `{ "directories": [...], "file_patterns": [...] }` |
| `GET /api/v1/modules/sync/probe-source` | 只读探测源目录挂载状态 | `?path=/sources/photos` | `200`: `MountCheckResult` |
| `POST /api/v1/modules/sync/probe-source` | 只读探测源目录挂载状态 | `{ "path": "/sources/photos" }` | `200`: `MountCheckResult` |
| `GET /api/v1/modules/sync/jobs` | 列举同步任务（含 `source_mount`、`source_writable_warning`、运行态与队列计数） | 无 | `200`: `{ "items": [JobView] }` |
| `POST /api/v1/modules/sync/jobs` | 创建同步任务（仅允许 `conflict_policy="skip_and_record"`，否则返回 400） | `{ "account_id", "name", "local_root", "remote_cid"?: "0", "remote_path_display"?: "", "enabled"?: true, "schedule_cron"?: "", "concurrency"?: 1, "file_interval_ms"?: 2000, "jitter_ms"?: 500, "rate_limit_kbps"?: 0, "min_file_size_bytes"?: 0, "exclude_rules"?: [], "conflict_policy"?: "skip_and_record" }` | `201`: `{ "job": JobView }` |
| `GET /api/v1/modules/sync/jobs/{id}` | 获取任务详情及默认排除规则 | 无 | `200`: `{ "job": JobView, "default_exclude_rules": ExcludeDefaults }` |
| `PUT /api/v1/modules/sync/jobs/{id}` / `PATCH` | 更新任务（支持运行中热更新 `rate_limit_kbps` 与重载 Cron；`account_id` 创建后不可变更，请求体不得携带 `account_id`） | `{ "name"?: "...", "local_root"?: "...", "remote_cid"?: "0", "remote_path_display"?: "", "enabled"?: true, "schedule_cron"?: "", "concurrency"?: 1, "file_interval_ms"?: 2000, "jitter_ms"?: 500, "rate_limit_kbps"?: 0, "min_file_size_bytes"?: 0, "exclude_rules"?: [], "conflict_policy"?: "skip_and_record" }`（全部可选，严禁携带未知字段或 `account_id`） | `200`: `{ "job": JobView }` |
| `DELETE /api/v1/modules/sync/jobs/{id}` | 删除任务（若运行中先安全取消） | 无 | `200`: `{ "ok": true }` |
| `POST /api/v1/modules/sync/jobs/{id}/run` | 手动异步触发一次同步批次（运行中返回 409） | 无 | `202`: `{ "run": Run }` |
| `POST /api/v1/modules/sync/jobs/{id}/pause` | 暂停运行中的同步批次（保留分片断点） | 无 | `200`: `{ "ok": true, "status": "pausing" }` |
| `POST /api/v1/modules/sync/jobs/{id}/cancel` | 取消运行中的同步批次（保留分片断点） | 无 | `200`: `{ "ok": true, "status": "cancelling" }` |
| `GET /api/v1/modules/sync/jobs/{id}/files` | 分页查询指定任务文件索引与待传队列（大文件优先排序） | `?state=&search=&page=1&page_size=50` | `200`: `{ "items": [FileIndexItem], "total", "page", "page_size" }` |
| `GET /api/v1/modules/sync/files` | 跨任务分页查询文件索引与队列 | `?job_id=&state=&search=&page=1&page_size=50` | `200`: `{ "items": [FileIndexItem], "total", "page", "page_size" }` |
| `GET /api/v1/modules/sync/runs` | 分页查询同步执行批次历史 | `?job_id=&status=&page=1&page_size=20` | `200`: `{ "items": [Run], "total", "page", "page_size" }` |
| `GET /api/v1/modules/sync/runs/{id}` | 查询单个批次详情 | 无 | `200`: `{ "run": Run }` |
| `GET /api/v1/modules/sync/issues` | 分页查询同名异哈希冲突（`conflict`）与命名异常（`naming_blocked`）清单 | `?job_id=&type=conflict\|naming_blocked\|all&include_acknowledged=false&page=1&page_size=50` | `200`: `{ "items": [IssueItem], "total", "page", "page_size" }` |
| `POST /api/v1/modules/sync/issues/{id}/acknowledge` | 非破坏性「标记已知晓」（更新 `sync_state="acknowledged"`，绝不覆盖远端或修改本地文件） | 无 | `200`: `{ "issue": IssueItem }` |

---

## 5. 通知告警模块（`/api/v1/modules/notify`，需鉴权）

- 支持渠道类型：`feishu`（支持飞书自定义机器人 v2 HMAC-SHA256 加签）、`webhook`（支持自定义 Header 与 `X-115Deck-Signature` / `X-115Deck-Timestamp` 加签）。
- 支持事件订阅：`auth_expired`、`risk_circuit`、`sync_failed`、`sync_conflict`（`events` 为空数组 `[]` 表示订阅全部告警事件）。
- 所有敏感配置（`webhook_url`、`secret`、`custom_headers`）均以 AES-256-GCM 密文存储于 `notification_channels.encrypted_config`，查询接口仅返回脱敏后的 `webhook_url_masked`、`has_secret` 与 `custom_header_keys`。

| 方法与路径 | 说明 | 请求体 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/modules/notify/channels` | 列举脱敏通知渠道 | 无 | `200`: `{ "items": [ChannelView] }` |
| `POST /api/v1/modules/notify/channels` | 新增通知渠道 | `{ "name", "channel_type": "feishu\|webhook", "enabled"?: true, "webhook_url", "secret"?: "", "custom_headers"?: {}, "events"?: [] }` | `201`: `{ "channel": ChannelView }` |
| `GET /api/v1/modules/notify/channels/{id}` | 获取单渠道脱敏配置 | 无 | `200`: `{ "channel": ChannelView }` |
| `PUT /api/v1/modules/notify/channels/{id}` / `PATCH` | 更新渠道（未传 `webhook_url`/`secret` 时保留原加密值；传 `clear_secret: true` 清空加签密钥） | 部分或全量字段 | `200`: `{ "channel": ChannelView }` |
| `DELETE /api/v1/modules/notify/channels/{id}` | 删除渠道 | 无 | `200`: `{ "ok": true }` |
| `POST /api/v1/modules/notify/channels/{id}/test` | 发送脱敏测试告警并返回投递状态 | 无 | `200`: `{ "result": { "channel_id", "channel_name", "channel_type", "ok", "status_code", "error", "sent_at" } }` |

---

## 6. 全局设置与脱敏诊断导出（需鉴权）

### `GET /api/v1/settings`
- **响应 `200 OK`**：
  ```json
  {
    "settings": {
      "risk_requests_per_second": 1,
      "risk_burst": 1,
      "default_file_interval_ms": 2000,
      "default_jitter_ms": 500,
      "small_file_density_threshold": 500,
      "theme": "light"
    },
    "system": {
      "allow_insecure_http": false
    }
  }
  ```

### `PUT /api/v1/settings` / `PATCH /api/v1/settings`
热更新全局风控默认阈值（立即生效于运行中的 `risk.Guard`）与主题偏好（`light` | `dark` | `system`）。
- **请求体**：`settings` 中任意子集字段
- **响应 `200 OK`**：同 `GET /api/v1/settings`

### `POST /api/v1/settings/password`
修改当前管理员密码，并注销除当前会话外的其他全部会话。
- **请求体**：`{ "current_password": "...", "new_password": "..." }`
- **响应 `200 OK`**：`{ "ok": true }`（旧密码错误返回 `400`，`code: "invalid_current_password"`）

### `GET /api/v1/diagnostics/export`
导出严格脱敏的诊断 JSON 快照附件（`Content-Disposition: attachment; filename="115deck-diagnostics-<YYYYMMDD-HHMMSS>.json"`），包含版本信息、SQLite PRAGMA、模块元信息、脱敏账号摘要、脱敏任务元数据（不含 `local_root`）、最近 50 条同步批次、通知渠道元数据（不含 Webhook URL/Secret/Header）与最近 200 条脱敏审计事件。

---

## 7. SSE 实时事件流（`GET /api/v1/events`，需鉴权）

建立持久 HTTP 流（`Content-Type: text/event-stream; charset=utf-8`），连接建立立即下发 `connected` 事件并按默认 15 秒周期推送 `heartbeat` 保活帧。

每条业务事件遵循标准 SSE 帧格式：
```text
id: 42
event: sync.transfer_progress
data: {"id":"42","type":"sync.transfer_progress","timestamp":"2026-12-17T08:00:01Z","payload":{...}}

```

### 推送事件类型清单

| `event` 名称 | 触发时机 | `payload` 核心字段 |
| --- | --- | --- |
| `connected` | SSE 连接建立握手 | `{ "type": "connected", "timestamp": "..." }`（顶层直接为 JSON 对象） |
| `heartbeat` | 定时保活心跳 | `{ "type": "heartbeat", "timestamp": "..." }`（顶层直接为 JSON 对象） |
| `sync.transfer_progress` | 单文件哈希、秒传初始化、分片上传实时速率与进度更新 | `job_id`, `run_id`, `account_id`, `file_index_id`, `rel_path`, `phase` (`hashing`\|`init`\|`uploading`\|`rapid_hit`\|`completed`), `channel`, `bytes_transferred`, `total_bytes`, `bytes_per_second`, `current_part`, `total_parts`, `completed_parts`, `resumed`, `timestamp` |
| `sync.run_updated` | 同步批次启动、进度计数变化或终态完成/暂停/熔断/失败 | `account_id`, `job_id`, `job_name`, `run` (`Run` 对象) |
| `sync.run_failed` | 同步批次扫描/执行失败（同时由通知模块消费并下发 `sync_failed` 告警） | `account_id`, `job_id`, `job_name`, `run_id`, `status`, `failed_count`, `error_message` |
| `sync.run_conflict` | 本批次发现新增同名异哈希冲突或命名拦截项（同时由通知模块消费并下发 `sync_conflict` 摘要告警） | `account_id`, `job_id`, `job_name`, `run_id`, `conflict_count`, `naming_blocked_count` |
| `sync.issue_detected` | 扫描或同步过程中新增同名冲突或命名拦截项 | `job_id`, `run_id`, `file_id`, `rel_path`, `issue_type`, `reason`, `suggestion` |
| `provider.status_changed` | 双模账号状态机迁移（激活、降级至 Cookie、探测恢复、风控暂停、认证过期） | `account_id`, `from`, `to`, `channel`, `reason`, `occurred_at` |
| `auth.token_refreshed` / `auth.token_reconciled` | OpenAPI 滚动令牌续期成功或启动自愈 | `account_id`, `auth_type`, `token_version`, `reason`, `occurred_at` |
| `auth.expired` / `auth.cookie_expired` | OpenAPI 或独立端 Cookie 凭据过期失效 | `account_id`, `auth_type`, `reason`, `occurred_at` |
| `risk.circuit_opened` / `risk.circuit_resumed` | 单账号触发 405/429/验证码熔断或人工解除恢复 | `account_id`, `paused`, `paused_until`, `remaining`, `trip_count`, `trigger`, `reason`, `requests_per_second`, `burst` |
