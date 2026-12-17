# 115Deck REST API 与 SSE 事件流契约（v0.2）

本文档定义 115Deck v0.2 服务端对外提供的全部 HTTP REST 接口与 Server-Sent Events（SSE）实时事件流契约，供 WebUI 与集成测试统一遵循。

## 1. 通用约定

- **基础路径**：`/api/v1`
- **编码格式**：请求与响应统一为 `application/json; charset=utf-8`（SSE 为 `text/event-stream; charset=utf-8`；诊断导出、离线比对 CSV/JSON 导出与本地命名修复脚本 `.sh` 附带 `Content-Disposition: attachment`）。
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
  - 严禁存在覆盖、删除、移动或静默重命名 115 远端文件的接口；本地源目录坚持 `:ro` 零写入，命名修复脚本仅限 `local` 体检导出且默认 `--dry-run`。

---

## 2. 系统健康、管理员鉴权与能力发现

### `GET /api/v1/health`（公开）
返回服务版本、SQLite WAL 状态与 `flock` 独占锁状态。
- **响应 `200 OK`**（异常降级时 `503`）：
  ```json
  {
    "status": "ok",
    "version": "0.2.0",
    "commit": "dev",
    "build_date": "unknown",
    "go_version": "go1.24.9",
    "db": { "status": "ok", "journal_mode": "wal", "foreign_keys": true, "synchronous": 2, "schema_version": 2 },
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
返回所有已注册的 `DeckModule`（`notify`、`sync`、`insights`）、已启用能力集合与每个 115 账号的实时通道能力摘要，供前端按能力动态渲染导航与操作。
- **响应 `200 OK`**：
  ```json
  {
    "version": "0.2.0",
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
      },
      {
        "id": "insights",
        "name": "盘库与治理",
        "version": "0.2.0",
        "enabled": true,
        "description": "...",
        "required_capabilities": [],
        "provided_capabilities": ["insights", "export_dir"]
      }
    ],
    "capabilities": ["export_dir", "insights", "notify", "upload"],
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
- 支持事件订阅：`auth_expired`、`risk_circuit`、`sync_failed`、`sync_conflict`、`insights_patrol`（`events` 为空数组 `[]` 表示订阅全部告警事件）。
  - `insights_patrol` 消费事件总线 `insights.patrol_completed` 与 `insights.patrol_failed`，仅推送白名单聚合统计指标（巡检计划名、状态、总文件数、可回收冗余字节/人类可读容量、重复组数、本地独有数、同名冲突数、命名异常数及脱敏错误摘要），严禁包含真实文件名、相对路径、`local_root` 绝对路径或凭据。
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
导出严格脱敏的诊断 JSON 快照附件（`Content-Disposition: attachment; filename="115deck-diagnostics-<YYYYMMDD-HHMMSS>.json"`），包含版本信息、SQLite PRAGMA、模块元信息、脱敏账号摘要、脱敏任务元数据（不含 `local_root`）、最近 50 条同步批次、通知渠道元数据（不含 Webhook URL/Secret/Header）、最近 200 条脱敏审计事件，以及 `insights` 盘库治理脱敏摘要（最近 20 条云端快照、巡检计划元数据、最近 20 条巡检/比对/命名体检批次）。`accounts.app_id` 以及 `sync_jobs`、`compare_runs`、`naming_audit_runs`、`patrol_schedules` 中的全部 `local_root` 均被纳入敏感字面量擦除清单，严格确保零路径、零隐私文件名、零凭据泄露。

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
| `insights.snapshot_progress` | 云端元数据快照扫描节流实时进度更新 | `snapshot_id`, `account_id`, `root_cid`, `root_path_display`, `status`, `strategy_used`, `channel_used`, `dirs_scanned`, `files_scanned`, `total_bytes`, `pending_dirs`, `requests_made`, `current_dir`, `timestamp` |
| `insights.snapshot_updated` | 云端元数据快照启动、续扫、取消、风控暂停、失败或完成状态变更 | `snapshot_id`, `account_id`, `status`, `snapshot` (`Snapshot` 对象) |
| `insights.compare_updated` | 本地 vs 云端离线比对批次启动、取消、失败或完成状态变更 | `run_id`, `account_id`, `status`, `run` (`CompareRun` 对象) |
| `insights.naming_updated` | 115 命名深度体检批次启动、取消、失败或完成状态变更（绝不含 `local_root`） | `run_id`, `source_type`, `account_id`, `snapshot_id`, `remote_cid`, `remote_path_display`, `source_mount_status`, `source_writable_warning`, `status`, `scanned_entries`, `issue_count`, `error_count`, `warning_count`, `fixable_count`, `error_message` |
| `insights.patrol_updated` | 定时盘库巡检启动、阶段推进或终态更新（脱敏汇总指标） | `schedule_id`, `schedule_name`, `run_id`, `account_id`, `status`, `run` (`PatrolRun` 对象) |
| `insights.patrol_completed` | 定时盘库巡检完成且命中通知条件（同时由通知模块消费并下发 `insights_patrol` 脱敏摘要） | `schedule_id`, `schedule_name`, `run_id`, `account_id`, `status`, `total_files`, `total_bytes`, `reclaimable_bytes`, `duplicate_groups`, `local_only_count`, `conflict_count`, `naming_issue_count` |
| `insights.patrol_failed` | 定时盘库巡检失败或遇风控熔断（同时由通知模块消费并下发 `insights_patrol` 脱敏告警） | 同 `insights.patrol_completed`，额外附带脱敏 `error_message` |

---

## 8. 盘库与治理模块（`/api/v1/modules/insights`，需鉴权）

盘库与治理模块（`id: "insights"`，版本 `0.2.0`，提供能力 `["insights", "export_dir"]`）面向个人与家庭 NAS 场景提供零下载流量的云端目录树元数据快照、本地 vs 云端离线比对、115 命名兼容性深度体检（含本地安全 POSIX 修复脚本预览与下载）、云端 SHA-1 查重与空间冷热洞察，以及 Cron 定时巡检编排。

- **只读审计与安全红线**：
  - **云端严格只读审计**：本模块绝不提供任何删除、移动、覆盖或重命名 115 云端文件的接口；`/storage/*` 与 `/compares` 全程零网络请求。
  - **源盘 `:ro` 零写入**：本地比对与本地命名体检仅通过 `/proc/self/mountinfo` 探测挂载态与只读 `os.ReadDir`/`os.Stat` 遍历；修复脚本仅允许 `source_type="local"` 的已完成体检导出（`remote_snapshot` 体检请求导出返回 `400` `fix_script_local_only`），脚本默认 `--dry-run` 预演且不硬编码宿主机路径。
  - **HTTP 错误码一致性**：
    - 未登录统一由外层会话中间件返回 `401`（`unauthorized`）；
    - 115 上游认证失效返回 `409`（`code: "upstream_auth_expired"`），**严禁返回 `401`**；
    - 115 风控熔断或限流返回 `429`（`code: "risk_circuit_open"` 或 `"upstream_rate_limited"`）；
    - 并发任务冲突、通道策略限制或状态冲突返回 `409`（`channel_not_configured`、`fallback_disabled`、`snapshot_already_running`、`patrol_already_running`、`snapshot_not_running`、`snapshot_not_resumable`、`compare_not_running`、`naming_audit_not_completed`）；
    - 参数非法或不支持操作返回 `400`（`bad_request`、`invalid_input`、`fix_script_local_only`）；资源不存在返回 `404`（`not_found`）。

### 8.1 盘库总览摘要

| 方法与路径 | 说明 | 查询参数 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/modules/insights/summary` | 获取盘库与空间洞察聚合摘要（供总览卡片与顶部状态栏展示；传 `account_id` 按单账号过滤，省略则聚合全部账号） | `?account_id=` | `200`: `InsightsSummary` |

`InsightsSummary` 核心字段：
`account_id`（可选）、`active_snapshots`、`active_compares`、`active_naming_audits`、`active_patrol_runs`、`patrol_schedules_total`、`patrol_schedules_enabled`、`latest_snapshot_id`、`latest_snapshot_at`、`latest_snapshot_status`、`cached_files`、`cached_dirs`、`cached_bytes`、`duplicate_groups`、`duplicate_files`、`reclaimable_bytes`、`latest_compare_run_id`、`latest_compare_at`、`latest_conflict_count`、`latest_local_only_count`、`latest_naming_run_id`、`latest_naming_at`、`latest_naming_issue_count`、`latest_patrol_run_id`、`latest_patrol_at`、`latest_patrol_status`。

### 8.2 云端目录树元数据快照

| 方法与路径 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/modules/insights/snapshots` | 查询云端元数据快照历史（按 `started_at DESC` 排序） | `?account_id=&root_cid=&status=&limit=50&offset=0`（亦兼容 `page` / `page_size`） | `200`: `{ "items": [Snapshot] }` |
| `POST /api/v1/modules/insights/snapshots` | 异步发起云端元数据快照（同一账号同时仅允许 1 个活跃快照，冲突返回 `409`；账号上游失效返回 `409`；风控熔断返回 `429`） | `{ "account_id", "root_cid"?: "0", "root_path_display"?: "/", "mode"?: "auto\|export_dir\|paged_bfs", "page_size"?: 1000 }`（`page_size` 范围 `[50, 1150]`） | `202`: `{ "snapshot": Snapshot }` |
| `GET /api/v1/modules/insights/snapshots/{id}` | 获取单条快照详情与实时状态（含 `running`、`resumable` 标识） | 无 | `200`: `{ "snapshot": Snapshot }` |
| `POST /api/v1/modules/insights/snapshots/{id}/resume` | 对 `cancelled` / `paused` / `paused_risk` / `interrupted` / `failed` 且保留未完成队列的快照执行零重复断点续扫 | 无 | `202`: `{ "snapshot": Snapshot }` |
| `POST /api/v1/modules/insights/snapshots/{id}/cancel` | 取消运行中的快照任务并置为 `cancelled`（保留 `tree_snapshot_queue` 断点队列） | 无 | `200`: `{ "snapshot": Snapshot }` |

> `Snapshot` 核心字段：`id`、`account_id`、`root_cid`、`root_path_display`、`mode_requested`、`strategy_used`（`export_dir` | `paged_bfs` | `export_dir_fallback_bfs`）、`channel_used`、`status`（`pending` | `running` | `paused` | `paused_risk` | `cancelled` | `completed` | `failed` | `interrupted`）、`page_size`、`dirs_scanned`、`files_scanned`、`total_bytes`、`pending_dirs`、`requests_made`、`export_id`、`cursor_json`、`error_message`、`started_at`、`finished_at`、`updated_at`、`running`、`resumable`。

### 8.3 本地 vs 云端零流量离线比对

| 方法与路径 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/modules/insights/compares` | 查询离线比对历史批次（按 `started_at DESC` 排序） | `?account_id=&status=&limit=50&offset=0`（亦兼容 `page` / `page_size`） | `200`: `{ "items": [CompareRun] }` |
| `POST /api/v1/modules/insights/compares` | 异步启动本地 `:ro` 源目录与 `remote_tree_cache` 零流量离线比对（可传 `sync_job_id` 自动继承路径与排除规则） | `{ "account_id", "snapshot_id"?: "", "sync_job_id"?: "", "local_root"?: "", "remote_cid"?: "0", "remote_path_display"?: "/", "verify_sha1"?: true, "exclude_rules"?: [] }` | `202`: `{ "run": CompareRun }` |
| `GET /api/v1/modules/insights/compares/{id}` | 获取单个离线比对批次及五分类汇总计数/字节统计 | 无 | `200`: `{ "run": CompareRun }` |
| `GET /api/v1/modules/insights/compares/{id}/items` | 分页筛选五分类比对明细 | `?category=matched\|local_only\|remote_only\|conflict_sha1\|moved_or_renamed&search=&min_size=0&page=1&page_size=50` | `200`: `{ "items": [CompareItem], "total", "page", "page_size" }` |
| `GET /api/v1/modules/insights/compares/{id}/export` | 下载严格脱敏的比对报告附件（剔除宿主机 `local_root`；CSV 含 UTF-8 表头与公式注入防护） | `?format=json\|csv&category=` | `200`: `application/json` 或 `text/csv` 附件下载（`Content-Disposition: attachment`） |
| `POST /api/v1/modules/insights/compares/{id}/cancel` | 取消运行中的离线比对批次 | 无 | `200`: `{ "run": CompareRun }` |

> `CompareRun` 核心字段：`id`、`account_id`、`snapshot_id`、`sync_job_id`、`local_root`、`source_mount_status`（`ro` | `rw` | `unknown`）、`source_writable_warning`、`remote_cid`、`remote_path_display`、`verify_sha1`、`exclude_rules`、`status`（`pending` | `running` | `cancelled` | `completed` | `failed` | `interrupted`）、`local_files_scanned`、`remote_files_loaded`、`matched_count`/`matched_bytes`、`local_only_count`/`local_only_bytes`、`remote_only_count`/`remote_only_bytes`、`conflict_sha1_count`/`conflict_sha1_bytes`、`moved_or_renamed_count`/`moved_or_renamed_bytes`、`error_message`、`started_at`、`finished_at`、`updated_at`、`running`。

### 8.4 115 命名兼容性深度体检与安全修复脚本

| 方法与路径 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/modules/insights/naming/audits` | 查询命名深度体检批次历史 | `?account_id=&source_type=local\|remote_snapshot&status=&limit=50&offset=0`（亦兼容 `page` / `page_size`） | `200`: `{ "items": [NamingAuditRun] }` |
| `POST /api/v1/modules/insights/naming/audits` | 异步发起本地 `:ro` 源目录或云端快照命名深度体检（5 大类规则） | `{ "source_type": "local\|remote_snapshot", "account_id"?: "", "snapshot_id"?: "", "sync_job_id"?: "", "local_root"?: "", "remote_cid"?: "0", "remote_path_display"?: "/", "exclude_rules"?: [] }` | `202`: `{ "run": NamingAuditRun }` |
| `GET /api/v1/modules/insights/naming/audits/{id}` | 获取单个命名体检批次详情及汇总统计 | 无 | `200`: `{ "run": NamingAuditRun }` |
| `GET /api/v1/modules/insights/naming/audits/{id}/items` | 分页筛选命名异常明细与修复建议 | `?severity=error\|warning&rule_code=&fixable=true\|false&search=&page=1&page_size=50` | `200`: `{ "items": [NamingAuditItem], "total", "page", "page_size" }` |
| `GET /api/v1/modules/insights/naming/audits/{id}/fix-script` | 预览或下载安全 POSIX Shell 修复脚本（**仅限 `source_type="local"` 且已完成批次**；云端快照体检返回 `400` `fix_script_local_only`；脚本默认 `DRY_RUN=1`，由用户在宿主机通过 `--root` 核对后运行） | `?preview=1`（返回 JSON 预览与脚本正文；省略或 `0` 时直接返回 `.sh` 附件下载） | `preview=1` 返回 `200` JSON `FixScript`；默认返回 `200` `text/x-shellscript; charset=utf-8` 附件下载 |

> `FixScript` JSON 预览结构：`{ "run_id", "filename", "content_type", "operations_count", "operations": [{ "rel_path", "proposed_rel_path", "is_dir", "depth", "rule_codes" }], "script", "warning" }`。

### 8.5 云端 SHA-1 查重与空间冷热洞察（纯离线只读）

全部端点仅查询本地 SQLite `remote_tree_cache` 与 `tree_snapshots`，零网络请求，无任何修改云端状态的操作。

| 方法与路径 | 说明 | 查询参数 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/modules/insights/storage/overview` | 指定账号与子树范围的空间总览、基准快照元信息与可回收冗余字节汇总 | `?account_id=<必填>&root_cid=0&min_duplicate_size=1`（亦支持 `min_size`） | `200`: `{ "account_id", "root_cid", "snapshot_id", "snapshot_finished_at", "strategy_used", "channel_used", "total_files", "total_dirs", "total_bytes", "duplicate_groups", "duplicate_files", "reclaimable_bytes" }` |
| `GET /api/v1/modules/insights/storage/duplicates` | 按 SHA-1 聚合重复文件分组（默认 `min_size=1` 排除 0 字节文件，按可回收字节降序） | `?account_id=<必填>&root_cid=0&search=&min_size=1&page=1&page_size=20` | `200`: `{ "groups": [{ "sha1", "file_size", "copy_count", "reclaimable_bytes", "copies": [{ "file_id", "name", "rel_path", "parent_cid", "pick_code", "remote_updated_at" }] }], "total_groups", "total_reclaimable_bytes", "page", "page_size" }` |
| `GET /api/v1/modules/insights/storage/top-dirs` | 自底向上递归统计目录容量 Top-N，支持 `parent_cid` 逐层下钻 | `?account_id=<必填>&root_cid=0&parent_cid=0&max_depth=2&limit=20`（`max_depth` 范围 `1..5`，`limit` 范围 `1..100`） | `200`: `{ "account_id", "root_cid", "parent_cid", "parent_rel_path", "parent_total_bytes", "scope_total_bytes", "max_depth", "limit", "dirs": [{ "file_id", "parent_cid", "name", "rel_path", "depth", "total_bytes", "direct_bytes", "file_count", "dir_count", "share_ratio" }] }` |
| `GET /api/v1/modules/insights/storage/types` | 7 大文件类别（`video`/`audio`/`image`/`archive`/`document`/`disk_image`/`other`）与 Top-N 扩展名容量占比 | `?account_id=<必填>&root_cid=0&ext_limit=20`（`ext_limit` 范围 `1..100`） | `200`: `{ "account_id", "root_cid", "total_files", "total_bytes", "categories": [{ "category", "file_count", "total_bytes", "share_ratio" }], "extensions": [{ "ext", "category", "file_count", "total_bytes", "share_ratio" }] }` |
| `GET /api/v1/modules/insights/storage/temperature` | 按修改时间划分的 6 档有序冷热分布（`hot_30d`/`warm_90d`/`cool_1y`/`cold_3y`/`archive_3y_plus`/`unknown`） | `?account_id=<必填>&root_cid=0` | `200`: `{ "account_id", "root_cid", "reference_at", "total_files", "total_bytes", "buckets": [{ "bucket", "label", "file_count", "total_bytes", "share_ratio" }] }` |

### 8.6 定时盘库巡检计划与执行历史

| 方法与路径 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/modules/insights/patrols` | 列举定时盘库巡检计划（配置本地源时附带只读 `source_mount` 与 `source_writable_warning`、活跃运行态与最近一次执行摘要） | `?account_id=` | `200`: `{ "items": [PatrolScheduleView] }` |
| `POST /api/v1/modules/insights/patrols` | 创建定时盘库巡检计划并热注册内存 Cron 排程（标准 5 字段或 `@daily`/`@weekly` Descriptor） | `{ "account_id", "name", "schedule_cron", "enabled"?: true, "root_cid"?: "0", "root_path_display"?: "/", "snapshot_mode"?: "auto\|export_dir\|paged_bfs", "sync_job_id"?: "", "local_root"?: "", "exclude_rules"?: [], "run_compare"?: true, "run_naming_audit"?: true, "run_storage_insights"?: true, "notify_on_complete"?: true, "notify_only_on_issues"?: false }` | `201`: `{ "patrol": PatrolScheduleView }` |
| `GET /api/v1/modules/insights/patrols/{id}` | 获取单个巡检计划详情 | 无 | `200`: `{ "patrol": PatrolScheduleView }` |
| `PUT /api/v1/modules/insights/patrols/{id}` / `PATCH` | 更新巡检计划并即时热重载 Cron 排程（`account_id` 创建后不可变更，请求体严禁携带未知字段或 `account_id`） | 除 `account_id` 外的任意字段子集 | `200`: `{ "patrol": PatrolScheduleView }` |
| `DELETE /api/v1/modules/insights/patrols/{id}` | 注销 Cron、安全取消运行中巡检并删除计划 | 无 | `200`: `{ "ok": true }` |
| `POST /api/v1/modules/insights/patrols/{id}/run` | 手动异步触发一次五步巡检流水线（云端快照 → 可选离线比对 → 可选命名体检 → 可选查重空间汇总 → 脱敏通知；同计划并发返回 `409` `patrol_already_running`，上游失效返回 `409`，风控熔断返回 `429`） | 无 | `202`: `{ "run": PatrolRun }` |
| `GET /api/v1/modules/insights/patrols/runs` | 分页查询巡检执行历史（脱敏汇总指标） | `?schedule_id=&account_id=&status=&page=1&page_size=20` | `200`: `{ "items": [PatrolRun], "total", "page", "page_size" }` |

> `PatrolRun` 核心字段：`id`、`schedule_id`、`schedule_name`、`account_id`、`trigger_type`（`manual` | `cron` | `recovery`）、`status`（`pending` | `running` | `paused_risk` | `cancelled` | `completed` | `failed` | `interrupted`）、`snapshot_id`、`compare_run_id`、`naming_run_id`、`total_files`、`total_bytes`、`reclaimable_bytes`、`duplicate_groups`、`local_only_count`、`conflict_count`、`naming_issue_count`、`summary`（严格脱敏聚合对象）、`error_message`（已脱敏）、`started_at`、`finished_at`、`updated_at`、`running`。
