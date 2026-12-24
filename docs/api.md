# 115Deck REST API、SSE 事件流与 MCP 协议契约（v0.4）

本文档定义 115Deck v0.4 服务端对外提供的全部 HTTP REST 接口、分级 API Key 权限矩阵、Server-Sent Events（SSE）实时事件流与纯 Go MCP（Model Context Protocol）JSON-RPC 2.0 端点契约，并与机器可读规范 [`docs/openapi.yaml`](openapi.yaml)（OpenAPI 3.1.0，由 `internal/server/openapi_parity_test.go` 强制做双向路由一致性校验）保持严格一致。

## 1. 通用约定与四层最小权限矩阵

- **基础路径**：`/api/v1`
- **编码格式**：请求与响应统一为 `application/json; charset=utf-8`（SSE 为 `text/event-stream; charset=utf-8`；诊断导出、离线比对 JSON/CSV 导出与本地命名修复脚本 `.sh` 附带 `Content-Disposition: attachment`）。
- **双模鉴权与 Bearer 零回退原则**：
  - **管理员 Session Cookie**（`deck_session`，`HttpOnly + SameSite=Lax`，默认 `Secure=true`）：拥有全部只读、受控触发与高敏管理权限；
  - **分级 Bearer API Key**（`Authorization: Bearer <API_KEY>`，前缀 `dk_live_`）：默认只有 `read`。`operate`、`cloud_organize`、`cloud_recycle` 分别授权，每项只隐含 `read`。
  - **零回退规则**：请求一旦携带 `Authorization: Bearer ...` 头，则强制按 API Key 鉴权；密钥无效、过期或已吊销时直接返回 HTTP `401`（`unauthorized`），**绝不静默回退至浏览器 Session Cookie**。

### 四层最小权限矩阵

公开入口包括 `GET /health`、`GET /auth/status`、`POST /auth/setup` 和 `POST /auth/login`。其他入口均需认证。下表按仅持有指定权限的密钥列示，组合密钥按显式授权取并集。

| 能力与路径 | `x-required-scope` | `read` | `operate` | `cloud_organize` | `cloud_recycle` | 管理员会话 |
| --- | --- | --- | --- | --- | --- | --- |
| 只读查询、账号摘要、实时目录与详情、计划和策略、盘库审计、SSE、诊断、MCP 入口 | `read` | 允许 | 允许 | 允许 | 允许 | 允许 |
| 账号探活及同步、盘库、下载、离线任务触发与配置 | `operate` | 拒绝 | 允许 | 拒绝 | 拒绝 | 允许 |
| 计划预览、执行、取消、重试 | `cloud_organize\|cloud_recycle` | 拒绝 | 拒绝 | 仅整理 | 仅回收 | 允许 |
| 单项回执补查、单条回收还原 | `cloud_recycle` | 拒绝 | 拒绝 | 拒绝 | 允许 | 允许 |
| 会话管理、密钥管理、账号凭据和路由、全局设置修改、通知写入及文件管理策略修改 | `admin_session` | 拒绝 | 拒绝 | 拒绝 | 拒绝 | 允许 |

竖线表示路由入口允许任一权限。服务端还要逐项核对，混合计划需要两项云端权限。管理员也受部署开关、账号策略、实时目录边界及计划确认约束。`auth.scopes` 对管理员仍显示 `read` 和 `operate`，同时返回 `is_admin=true`。

- **错误响应格式**：
  ```json
  { "error": { "code": "<error_code>", "message": "<sanitized_message>" } }
  ```
  - 未鉴权或凭据/Key 无效：HTTP `401`（`code: "unauthorized"`）；
  - API Key 权限不足：HTTP `403`（`code: "insufficient_scope"`）；
  - API Key 访问高敏管理接口：HTTP `403`（`code: "admin_session_required"`）；
  - **115 上游账号凭据过期统一返回 HTTP `409`（`code: "upstream_auth_expired"`）**，严禁返回 `401` 以免前端误判管理员会话失效；
  - 上游 405/429 限流、验证码或风控熔断窗口返回 HTTP `429`（`code: "risk_circuit_open"` 或 `"upstream_rate_limited"`）。
- **核心安全红线**：
  - 任何接口均不返回明文 `access_token`、`refresh_token`、Cookie（`UID`/`CID`/`SEID`/`KID`）、通知加签 `secret`、原始 Webhook Token、API Key `key_hash` 或下载签名直链；API Key 调用 `/api/v1/accounts*` 时额外强制擦除 `app_id` 与 `openapi.app_id`；
  - 仅独立 `fileops` 模块允许明确授权和确认后的整理、回收与单条还原，禁止永久删除、清空回收站及静默覆盖。本地源盘坚持 `:ro` 零写入；独立下载卷 `/downloads` 强制物理隔离，严禁写入 `/sources`、`/data` 或已配置 `local_root`。

---

## 2. 系统健康、管理员鉴权与能力发现

### `GET /api/v1/health`（`public`）
返回服务版本、SQLite WAL 状态（`schema_version: 4`）与 `flock` 独占锁状态。
- **响应 `200 OK`**（异常降级时 `503`）：
  ```json
  {
    "status": "ok",
    "version": "0.4.4",
    "commit": "<release-commit>",
    "build_date": "<build-date-utc>",
    "go_version": "go1.24.9",
    "db": { "status": "ok", "journal_mode": "wal", "foreign_keys": true, "synchronous": 2, "schema_version": 4 },
    "lock": { "held": true, "status": "ok" }
  }
  ```

### `GET /api/v1/auth/status`（`public`）
检查是否已完成首次管理员初始化及当前浏览器会话登录态。
- **响应 `200 OK`**：
  ```json
  {
    "initialized": true,
    "authenticated": true,
    "user": { "id": "uuid", "username": "admin" },
    "allow_insecure_http": false
  }
  ```

### `POST /api/v1/auth/setup`（`public`，仅未初始化时允许）
- **请求体**：`{ "username": "admin", "password": "strong-password" }`（用户名 3–64 字符无空白，密码 >= 8 字符）
- **响应 `201 Created`**（下发 `Set-Cookie: deck_session=...`）：`{ "user": { "id": "...", "username": "admin" } }`

### `POST /api/v1/auth/login`（`public`）
- **请求体**：`{ "username": "admin", "password": "..." }`
- **响应 `200 OK`**（下发 `Set-Cookie`）：`{ "user": { "id": "...", "username": "admin" } }`

### `POST /api/v1/auth/logout`（`admin_session`）
- **响应 `200 OK`**（清理 Cookie）：`{ "ok": true }`

### `GET /api/v1/auth/me`（`admin_session`）
- **响应 `200 OK`**：`{ "user": { "id": "...", "username": "admin" } }`

### `GET /api/v1/capabilities`（`read`）
返回所有已注册的 `DeckModule`（`notify`、`sync`、`insights`、`download`、`offline`、`fileops`）、云端整理部署开关 `fileops_enabled`、已启用能力集合、账号能力摘要、当前调用主体认证范围 `auth` 以及独立下载卷隔离诊断 `download_storage`。
- **响应 `200 OK`**：
  ```json
  {
    "version": "0.4.4",
    "modules": [
      { "id": "notify", "name": "通知告警", "version": "0.1.0", "enabled": true, "required_capabilities": [], "provided_capabilities": ["notify"] },
      { "id": "sync", "name": "单向增量同步", "version": "0.1.0", "enabled": true, "required_capabilities": ["upload"], "provided_capabilities": ["upload"] },
      { "id": "insights", "name": "盘库与治理", "version": "0.2.0", "enabled": true, "required_capabilities": [], "provided_capabilities": ["insights", "export_dir"] },
      { "id": "download", "name": "校验补全下载", "version": "0.3.0", "enabled": true, "required_capabilities": ["download_url"], "provided_capabilities": ["download_url"] },
      { "id": "offline", "name": "离线下载编排", "version": "0.3.0", "enabled": true, "required_capabilities": ["offline_task"], "provided_capabilities": ["offline_task"] },
      { "id": "fileops", "name": "云端文件管理", "version": "0.4.0", "enabled": true, "required_capabilities": ["cloud_fileops"], "provided_capabilities": ["cloud_fileops"] }
    ],
    "fileops_enabled": false,
    "capabilities": ["cloud_fileops", "download_url", "export_dir", "insights", "notify", "offline_task", "upload"],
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
          "export_dir": false,
          "download_url": true,
          "offline_task": true,
          "file_info": true,
          "rename": true,
          "move": true,
          "recycle": true,
          "recycle_list": true,
          "recycle_revert": true
        }
      }
    ],
    "auth": {
      "kind": "api_key",
      "scopes": ["read"],
      "is_admin": false
    },
    "download_storage": {
      "configured": true,
      "enabled": true,
      "isolated": true,
      "mount_status": "rw"
    }
  }
  ```

---

## 3. 分级 API Key 生命周期管理（`/api/v1/api-keys`，`admin_session` 独占）

签发时 `scopes` 缺省或为空即授权 `read`，仅指定 `operate` 时自动补齐 `read`。`expires_in_days`（1–3650）与未来的 `expires_at`（RFC 3339）互斥，均不提供则不过期。吊销立即生效，下一次 Bearer 请求返回 `401 unauthorized`。

所有端点均强制 `RequireAdminSession`，任何 API Key（含 `operate`）调用均返回 `403 admin_session_required`。
- 密钥格式：`dk_live_` + 32 字节密码学随机 Base64 RawURL 字符串；明文 `secret_key` **仅在创建响应中展示一次**，数据库仅落盘 `key_prefix`（前 16 字符）与 SHA-256 哈希；
- 合法 `scopes` 为 `read`、`operate`、`cloud_organize`、`cloud_recycle`。只有授予任一云端权限时才必须同时提交 `fileops_grant`。它绑定一个现存账号和 1 至 50 个不同的目录 CID，按十进制 uint64 字符串传递，禁止前导零。服务端将目录排序去重。无效权限、账号、目录或缺少绑定返回 `400 invalid_input`。
- 修改权限时必须显式提交非空 `scopes` 和所需的完整云端绑定。发送 `{"scopes":["read"]}` 可收回全部操作权限并清除绑定。原密钥、名称和到期时间保持不变，下一次鉴权即按新权限执行。权限变更与 `api_key.permissions_updated` 安全审计事件在同一事务中提交。已吊销、过期或绑定失效的密钥返回 `409 api_key_inactive`，不存在的密钥返回 `404 not_found`。
- 整理密钥请求示例为 `{"name":"demo","scopes":["cloud_organize"],"fileops_grant":{"account_id":"demo","allowed_root_cids":["10"]}}`。密钥与管理员策略必须各自覆盖源目录和目标目录，双方的授权根可以嵌套。绑定限制云端写入，`read` 仍可读取历史与文件详情。

| 方法与路径 | 权限 | 说明 | 请求体 | 响应 |
| --- | --- | --- | --- | --- |
| `GET /api/v1/api-keys` | `admin_session` | 列举全部 API Key 元数据（不含 `key_hash`/明文） | 无 | `200`: `{ "items": [APIKeyView] }` |
| `POST /api/v1/api-keys` | `admin_session` | 签发新的分级 API Key 并一次性返回明文 `secret_key` | `{ "name": "MCP 只读助手", "scopes"?: ["read"], "fileops_grant"?: FileOpsGrant, "expires_in_days"?: 90, "expires_at"?: "2027-01-01T00:00:00Z" }` | `201`: `{ "api_key": APIKeyView, "secret_key": "dk_live_..." }` |
| `PATCH /api/v1/api-keys/{id}` | `admin_session` | 整体替换生效中密钥的权限与目录绑定 | `{ "scopes": ["read", "operate"], "fileops_grant"?: FileOpsGrant }` | `200`: `{ "api_key": APIKeyView }` |
| `POST /api/v1/api-keys/{id}/revoke` | `admin_session` | 立即吊销指定 API Key（幂等，写入安全审计事件） | 无 | `200`: `{ "api_key": APIKeyView }` |
| `DELETE /api/v1/api-keys/{id}` | `admin_session` | 永久删除指定 API Key 记录（写入安全审计事件） | 无 | `200`: `{ "ok": true }` |

`APIKeyView` 字段：`id`、`name`、`key_prefix`、`scopes`、`fileops_grant`（仅云端授权密钥）、`expires_at`、`revoked_at`、`last_used_at`、`created_at`、`active`。

---

## 4. 115 账号与双模连接（`/api/v1/accounts`）

> **API Key 脱敏边界**：当调用主体不是管理员 Session 时，`GET /api/v1/accounts`、`GET /api/v1/accounts/{id}` 与 `POST /api/v1/accounts/{id}/probe` 均会在序列化前强制擦除 `app_id` 与 `openapi.app_id`。

| 方法与路径 | 权限 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- | --- |
| `GET /api/v1/accounts` | `read` | 列举全部账号（API Key 擦除 `app_id`） | 无 | `200`: `{ "items": [AccountView] }` |
| `POST /api/v1/accounts` | `admin_session` | 新建账号 | `{ "name", "app_id"?, "routing_mode"?, "allow_cookie_fallback"? }` | `201`: `{ "account": AccountView }` |
| `GET /api/v1/accounts/{id}` | `read` | 获取单账号详情（API Key 擦除 `app_id`） | 无 | `200`: `{ "account": AccountView }` |
| `PUT /api/v1/accounts/{id}` / `PATCH` | `admin_session` | 更新名称、`app_id`、路由策略与降级开关 | `{ "name"?, "app_id"?, "routing_mode"?, "allow_cookie_fallback"? }` | `200`: `{ "account": AccountView }` |
| `PUT /api/v1/accounts/{id}/routing` | `admin_session` | 仅更新双模路由策略与降级开关 | `{ "routing_mode"?, "allow_cookie_fallback"? }` | `200`: `{ "account": AccountView }` |
| `DELETE /api/v1/accounts/{id}` | `admin_session` | 删除账号并清理 `.enc` 加密备份 | 无 | `200`: `{ "ok": true }` |
| `POST /api/v1/accounts/{id}/openapi/qr/start` | `admin_session` | 发起 OpenAPI PKCE 扫码 | `{ "app_id"? }` | `200`: `{ "session": {...} }` |
| `GET /api/v1/accounts/{id}/openapi/qr/status` | `admin_session` | 轮询 PKCE 扫码状态 | `?session_id=...` | `200`: `{ "result": {...} }` |
| `DELETE /api/v1/accounts/{id}/openapi/qr` | `admin_session` | 取消 PKCE 扫码会话 | `?session_id=...` | `200`: `{ "ok": true }` |
| `POST /api/v1/accounts/{id}/cookie/qr/start` | `admin_session` | 发起独立端扫码登录 | `{ "client_channel"?: "alipaymini\|wechatmini\|tv\|qandroid" }` | `200`: `{ "session": {...} }` |
| `GET /api/v1/accounts/{id}/cookie/qr/status` | `admin_session` | 轮询独立端扫码状态 | `?session_id=...` | `200`: `{ "result": {...} }` |
| `POST /api/v1/accounts/{id}/cookie/import` | `admin_session` | 应急导入原始 Cookie | `{ "cookie": "...", "client_channel"? }` | `200`: `{ "account", "user_info" }` |
| `POST /api/v1/accounts/{id}/probe` | `operate` | 手动探活并刷新空间配额（API Key 擦除 `app_id`） | 无 | `200`: `{ "account", "user_info" }` |
| `POST /api/v1/accounts/{id}/resume-risk` | `admin_session` | 人工解除单账号风控熔断 | 无 | `200`: `{ "account": AccountView }` |
| `GET /api/v1/accounts/{id}/dirs` | `read` | 只读列举 115 远端目录 | `?cid=0&offset=0&limit=200&only_dirs=false` | `200`: `DirListing`，原有字段外增加实际通道的 `capabilities` |
| `GET /api/v1/accounts/{id}/files/{file_id}` | `read` | 实时核对文件或目录，按主体、策略和通道判断允许动作 | 十进制文件或目录 ID | `200`: `RemoteFileInspection`，含 `parent_cid`、`ancestors`、`name`、`is_dir`、`size`、`sha1`、`checksum_available`、`channel_used`、`allowed_operations`、`unavailable_reasons` |

---

## 5. 单向增量同步模块（`/api/v1/modules/sync`）

> 权限规则：全部 `GET` 端点需 `read`；全部 `POST`/`PUT`/`PATCH`/`DELETE` 端点需 `operate`。严格坚持云端只增不删（`conflict_policy` 仅允许 `skip_and_record`）。

| 方法与路径 | 权限 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- | --- |
| `GET /api/v1/modules/sync/summary` | `read` | 总览聚合指标（秒传命中率、冲突数、命名异常数等） | 无 | `200`: `SyncSummary` |
| `GET /api/v1/modules/sync/exclude-defaults` | `read` | 获取内置默认排除模板 | 无 | `200`: `{ "directories", "file_patterns" }` |
| `GET /api/v1/modules/sync/probe-source` | `read` | 只读探测源目录挂载态 | `?path=/sources/photos` | `200`: `MountCheckResult` |
| `POST /api/v1/modules/sync/probe-source` | `operate` | 只读探测源目录挂载态 | `{ "path": "/sources/photos" }` | `200`: `MountCheckResult` |
| `GET /api/v1/modules/sync/jobs` | `read` | 列举同步任务 | 无 | `200`: `{ "items": [JobView] }` |
| `POST /api/v1/modules/sync/jobs` | `operate` | 创建同步任务（仅允许 `skip_and_record`） | `CreateJobInput` | `201`: `{ "job": JobView }` |
| `GET /api/v1/modules/sync/jobs/{id}` | `read` | 获取任务详情及默认排除规则 | 无 | `200`: `{ "job", "default_exclude_rules" }` |
| `PUT /api/v1/modules/sync/jobs/{id}` / `PATCH` | `operate` | 更新任务配置（不可改 `account_id`） | `UpdateJobInput` | `200`: `{ "job": JobView }` |
| `DELETE /api/v1/modules/sync/jobs/{id}` | `operate` | 删除本地同步任务配置（不删云端文件） | 无 | `200`: `{ "ok": true }` |
| `POST /api/v1/modules/sync/jobs/{id}/run` | `operate` | 手动异步触发同步批次 | 无 | `202`: `{ "run": Run }` |
| `POST /api/v1/modules/sync/jobs/{id}/pause` | `operate` | 暂停运行中的同步批次 | 无 | `200`: `{ "ok": true, "status": "pausing" }` |
| `POST /api/v1/modules/sync/jobs/{id}/cancel` | `operate` | 取消运行中的同步批次 | 无 | `200`: `{ "ok": true, "status": "cancelling" }` |
| `GET /api/v1/modules/sync/jobs/{id}/files` | `read` | 分页查询指定任务文件索引 | `?state=&search=&page=1&page_size=50` | `200`: 分页列表 |
| `GET /api/v1/modules/sync/files` | `read` | 跨任务分页查询文件索引 | `?job_id=&state=&search=&page=1&page_size=50` | `200`: 分页列表 |
| `GET /api/v1/modules/sync/runs` | `read` | 分页查询同步执行批次历史 | `?job_id=&status=&page=1&page_size=20` | `200`: 分页列表 |
| `GET /api/v1/modules/sync/runs/{id}` | `read` | 获取单个同步批次详情 | 无 | `200`: `{ "run": Run }` |
| `GET /api/v1/modules/sync/issues` | `read` | 分页查询同名冲突与命名阻断项 | `?job_id=&type=&include_acknowledged=false&page=1&page_size=50` | `200`: 分页列表 |
| `POST /api/v1/modules/sync/issues/{id}/acknowledge` | `operate` | 非破坏性「标记已知晓」 | 无 | `200`: `{ "issue": IssueItem }` |

---

## 6. 通知告警模块（`/api/v1/modules/notify`）

- 支持渠道类型：`feishu`（飞书 v2 HMAC-SHA256 加签）、`webhook`（自定义 Header 与 HMAC 加签）。
- 支持事件订阅：`auth_expired`、`risk_circuit`、`sync_failed`、`sync_conflict`、`insights_patrol`、**`download_task`**（v0.3 补全下载完成/失败脱敏摘要）、**`offline_task`**（v0.3 离线下载完成/失败脱敏摘要）、`fileops`（计划完成、失败与还原计数）。空数组 `[]` 表示订阅全部告警事件。
- **权限边界**：`GET` 需 `read`（仅返回脱敏元数据，不含 Webhook Token/Secret/Header 值）；全部写入与测试发送端点（`POST`/`PUT`/`PATCH`/`DELETE`）均为 **`admin_session` 独占**。

| 方法与路径 | 权限 | 说明 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/modules/notify/channels` | `read` | 列举脱敏通知渠道 | `200`: `{ "items": [ChannelView] }` |
| `POST /api/v1/modules/notify/channels` | `admin_session` | 新增通知渠道 | `201`: `{ "channel": ChannelView }` |
| `GET /api/v1/modules/notify/channels/{id}` | `read` | 获取单渠道脱敏配置 | `200`: `{ "channel": ChannelView }` |
| `PUT /api/v1/modules/notify/channels/{id}` / `PATCH` | `admin_session` | 更新渠道配置 | `200`: `{ "channel": ChannelView }` |
| `DELETE /api/v1/modules/notify/channels/{id}` | `admin_session` | 删除渠道 | `200`: `{ "ok": true }` |
| `POST /api/v1/modules/notify/channels/{id}/test` | `admin_session` | 发送脱敏测试告警 | `200`: `{ "result": DeliveryResult }` |

---

## 7. 全局设置与脱敏诊断导出

| 方法与路径 | 权限 | 说明 | 响应 |
| --- | --- | --- | --- |
| `GET /api/v1/settings` | `read` | 读取全局风控默认阈值与系统配置 | `200`: `{ "settings": GlobalSettings, "system": { "allow_insecure_http": bool } }` |
| `PUT /api/v1/settings` / `PATCH` | `admin_session` | 热更新全局风控阈值与主题偏好 | `200`: 同 `GET /api/v1/settings` |
| `POST /api/v1/settings/password` | `admin_session` | 修改管理员密码并吊销其他活跃会话 | `200`: `{ "ok": true }` |
| `GET /api/v1/diagnostics/export` | `read` | 导出严格脱敏的系统诊断 JSON 快照附件 | `200`: `application/json` 附件 |

### 诊断导出脱敏扩展

- `fileops` 仅返回 `enabled`、`total_plans`、`running_plans`、`interrupted_plans` 和 `summary` 聚合计数，省略目录授权、文件名、摘要、幂等键、回收凭据和明细。
- `download`：`storage_status`（不含宿主机路径）、`summary`（任务/文件/字节聚合统计）与 `recent_tasks`（最近 20 条，不含 `dest_subdir` / 隐私文件名 / 签名直链）；
- `offline`：`summary`（各状态计数）与 `recent_tasks`（最近 20 条，不含原始/脱敏离线 URL、passkey 或隐私文件名）；
- `api_keys`：最近 100 条记录的 `total`、`active`、`revoked`、`expired` 统计及 `items`（仅 `id`/`name`/`key_prefix`/`scopes`/`active`/时间戳，**绝不输出 `key_hash` 或明文 Key**）；
- 敏感擦除清单同时覆盖 `DECK_DOWNLOAD_DIR`、`DECK_DATA_DIR`、`accounts.app_id` 及全表 `local_root`。

---

## 8. 盘库与治理模块（`/api/v1/modules/insights`）

> 权限规则：全部 `GET` 端点需 `read`；全部 `POST`/`PUT`/`PATCH`/`DELETE` 端点需 `operate`。全程坚持云端只读审计红线与源盘 `:ro` 零写入。

| 分类 | 方法与路径 | 权限 | 说明 |
| --- | --- | --- | --- |
| 总览 | `GET /api/v1/modules/insights/summary` | `read` | 盘库与空间洞察聚合摘要（可选 `?account_id=`） |
| 快照 | `GET /api/v1/modules/insights/snapshots` | `read` | 查询云端元数据快照历史 |
| 快照 | `POST /api/v1/modules/insights/snapshots` | `operate` | 异步发起云端元数据快照（`202`） |
| 快照 | `GET /api/v1/modules/insights/snapshots/{id}` | `read` | 获取单个快照详情 |
| 快照 | `POST /api/v1/modules/insights/snapshots/{id}/resume` | `operate` | 断点续扫中断/暂停快照（`202`） |
| 快照 | `POST /api/v1/modules/insights/snapshots/{id}/cancel` | `operate` | 取消运行中快照并保留队列 |
| 比对 | `GET /api/v1/modules/insights/compares` | `read` | 查询离线比对历史批次 |
| 比对 | `POST /api/v1/modules/insights/compares` | `operate` | 异步启动本地 vs 云端零流量比对（`202`） |
| 比对 | `GET /api/v1/modules/insights/compares/{id}` | `read` | 获取单个比对批次详情 |
| 比对 | `GET /api/v1/modules/insights/compares/{id}/items` | `read` | 分页筛选五分类比对明细 |
| 比对 | `GET /api/v1/modules/insights/compares/{id}/export` | `read` | 下载脱敏 JSON/CSV 比对报告 |
| 比对 | `POST /api/v1/modules/insights/compares/{id}/cancel` | `operate` | 取消运行中比对批次 |
| 命名 | `GET /api/v1/modules/insights/naming/audits` | `read` | 查询命名体检历史批次 |
| 命名 | `POST /api/v1/modules/insights/naming/audits` | `operate` | 异步启动本地/云端命名体检（`202`） |
| 命名 | `GET /api/v1/modules/insights/naming/audits/{id}` | `read` | 获取单个命名体检批次详情 |
| 命名 | `GET /api/v1/modules/insights/naming/audits/{id}/items` | `read` | 分页筛选命名异常明细 |
| 命名 | `GET /api/v1/modules/insights/naming/audits/{id}/fix-script` | `read` | 预览/下载本地安全 POSIX 修复脚本（云端快照返 `400 fix_script_local_only`） |
| 空间 | `GET /api/v1/modules/insights/storage/overview` | `read` | 纯离线空间与 SHA-1 查重总览 |
| 空间 | `GET /api/v1/modules/insights/storage/duplicates` | `read` | 纯离线分页查询重复文件分组 |
| 空间 | `GET /api/v1/modules/insights/storage/top-dirs` | `read` | 纯离线查询目录容量 Top-N（支持 `parent_cid` 下钻） |
| 空间 | `GET /api/v1/modules/insights/storage/types` | `read` | 纯离线查询 7 大类别与扩展名容量占比 |
| 空间 | `GET /api/v1/modules/insights/storage/temperature` | `read` | 纯离线查询 6 档文件冷热分布 |
| 巡检 | `GET /api/v1/modules/insights/patrols` | `read` | 列举定时盘库巡检计划 |
| 巡检 | `POST /api/v1/modules/insights/patrols` | `operate` | 创建定时盘库巡检计划（`201`） |
| 巡检 | `GET /api/v1/modules/insights/patrols/runs` | `read` | 分页查询巡检执行历史 |
| 巡检 | `GET /api/v1/modules/insights/patrols/{id}` | `read` | 获取单个巡检计划详情 |
| 巡检 | `PUT /api/v1/modules/insights/patrols/{id}` / `PATCH` | `operate` | 更新巡检计划并热重载 Cron |
| 巡检 | `DELETE /api/v1/modules/insights/patrols/{id}` | `operate` | 删除巡检计划 |
| 巡检 | `POST /api/v1/modules/insights/patrols/{id}/run` | `operate` | 手动异步触发五步巡检流水线（`202`） |

---

## 9. 校验补全下载模块（`/api/v1/modules/download`，v0.3 新增）

校验补全下载模块（`id: "download"`，提供能力 `["download_url"]`）在显式挂载独立读写卷 `DECK_DOWNLOAD_DIR`（示例路径 `/downloads`，默认不配置）时提供带全量流式 SHA-1 校验与 HTTP `Range` 断点续传的批量补全下载能力。

- **硬性隔离红线**：
  - 未配置 `DECK_DOWNLOAD_DIR` 时，`storage-status` 返回 `configured=false`、`enabled=false`、`isolated=true`、`mount_status=""`。单看 `isolated` 不能判断是否启用。创建任务返回 `409 download_dir_not_configured`。目录缺失或挂载只读时分别返回 `409 download_dir_unavailable` 或 `409 download_dir_read_only`。
  - `PathGuard` 双向校验目标目录与相对路径，严禁等于、嵌套于或包含 `/sources`、`/data`、`DECK_DATA_DIR` 或 SQLite 中任意已配置 `local_root`，违例返回 `400 path_isolation_violation`；
  - `conflict_policy` 仅允许 `skip_and_record`（默认）或 `rename_with_suffix`，严禁 `overwrite`（返回 `400 invalid_input`）；
  - 预期 SHA-1 优先取自单文件任务、目录或比对元数据，缺失时从取链接口补齐。下载先写 `.115deck.part` 并 `fsync`，再从头计算整个文件的 `verified_sha1`。只有与预期值匹配才提交。数据库与 API 均不持久化宿主机绝对路径或带签名 CDN URL。

`201` 表示任务已创建。通过 `GET /tasks/{id}/items` 查看异步校验结果。以下两种失败均将文件项标为 `failed`，不生成最终文件。

| `last_error` 前缀 | 断点与恢复方式 |
| --- | --- |
| `checksum_unavailable` | 无有效预期摘要，请求 CDN 前停止，保留已有断点，无 `verified_sha1` 和 `completed_at`。上游补齐后可恢复，也可新建指定可信 `expected_sha1` 的单文件任务。 |
| `checksum_mismatch` | 全文件摘要不匹配，`verified_sha1` 记录实测值，清理损坏断点并归零进度，恢复时从头下载。 |

| 方法与路径 | 权限 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- | --- |
| `GET /api/v1/modules/download/summary` | `read` | 下载汇总统计与 `/downloads` 隔离态 | `?account_id=` | `200`: `DownloadSummary` |
| `GET /api/v1/modules/download/storage-status` | `read` | 查询独立 `/downloads` 卷配置、挂载与隔离状态 | 无 | `200`: `{ "configured", "enabled", "isolated", "mount_status", "reason"? }` |
| `GET /api/v1/modules/download/tasks` | `read` | 分页列举下载任务 | `?account_id=&status=&limit=50&offset=0`（兼容 `page`/`page_size`） | `200`: `{ "items": [Task], "total" }` |
| `POST /api/v1/modules/download/tasks` | `operate` | 创建补全下载任务（`file` / `dir` / `compare_remote_only`） | `CreateDownloadTaskRequest` | `201`: `{ "task": Task }` |
| `GET /api/v1/modules/download/tasks/{id}` | `read` | 获取单个下载任务详情 | 无 | `200`: `{ "task": Task }` |
| `GET /api/v1/modules/download/tasks/{id}/items` | `read` | 分页查询单任务文件断点与 SHA-1 校验明细 | `?status=&search=&page=1&page_size=50` | `200`: `{ "items": [Item], "total", "page", "page_size" }` |
| `POST /api/v1/modules/download/tasks/{id}/pause` | `operate` | 暂停运行中的下载任务（保留 `.115deck.part`） | 无 | `200`: `{ "task": Task }` |
| `POST /api/v1/modules/download/tasks/{id}/resume` | `operate` | 从断点恢复暂停/中断/失败的下载任务 | 无 | `200`: `{ "task": Task }` |
| `POST /api/v1/modules/download/tasks/{id}/cancel` | `operate` | 原子提交任务与待取消文件项的状态，保留已完成文件 | 无 | `200` 返回 `task.status=cancelled`、`task.running=false`。任务已结束返回 `409 task_not_cancellable`，数据库写入失败返回 `500 internal_error`。 |
| `DELETE /api/v1/modules/download/tasks/{id}` | `operate` | 删除非运行态本地任务记录（不删已落盘文件与云端文件） | `?cleanup_part=false` | `200`: `{ "ok": true, "local_only": true, "cleaned_part_files": 0 }` |

### 创建下载任务的参数

| `source_type` | 必填字段 | 可选限制 |
| --- | --- | --- |
| `file` | `account_id`、`pick_code`、`file_name` | 可指定 `expected_size` 与 40 位十六进制 `expected_sha1`。无效的非空摘要返回 `400 invalid_input`。 |
| `dir` | `account_id`、`remote_cid` | `use_cache` 默认开启，优先复用新鲜的目录快照 |
| `compare_remote_only` | `compare_run_id` | `item_ids` 可选取已完成比对的云端独有项，省略时导入整批 |

`dest_subdir` 必须是相对路径，留空表示卷根目录。默认并发 1、文件间隔 2000 ms、抖动 500 ms。`rate_limit_kbps=0` 表示不限速。请求示例使用已授权的 `operate` Key 或管理员会话。

```json
{
  "source_type": "file",
  "account_id": "<account_id>",
  "pick_code": "<pick_code>",
  "file_name": "sample.txt",
  "dest_subdir": "restore",
  "file_interval_ms": 2000,
  "jitter_ms": 500,
  "conflict_policy": "skip_and_record"
}
```

---

## 10. 离线下载编排模块（`/api/v1/modules/offline`，v0.3 新增）

离线下载编排模块（`id: "offline"`，提供能力 `["offline_task"]`）支持批量提交 `magnet:` / `ed2k://` / `http(s)://` / `ftp://` / `thunder://` 链接至指定 115 目录，提供低频风控保护远端对账与去重脱敏通知。

- 提交时提供 `account_id` 和 `urls` 数组（最多 50 条，每条最多 4096 字节）。仅当数组为空或未提供时使用单条 `url`。`target_cid` 默认 `"0"`。`201` 表示编排结果已经落库，仍需检查 `submitted_count`、`failed_count` 和 `tasks[].status`。默认轮询间隔为 60 秒加 0–10 秒抖动，无活跃任务则不访问上游。
- **云端零删改红线**：严禁存在删除云端离线任务或删除云端文件的接口；`DELETE /api/v1/modules/offline/tasks/{id}` 严格仅删除本地 SQLite `offline_tasks` 历史记录并返回 `{"ok": true, "local_only": true}`。

| 方法与路径 | 权限 | 说明 | 请求体 / 查询参数 | 响应 |
| --- | --- | --- | --- | --- |
| `GET /api/v1/modules/offline/summary` | `read` | 本地离线编排状态汇总统计 | `?account_id=` | `200`: `OfflineSummary` |
| `GET /api/v1/modules/offline/quota` | `read` | 只读查询指定账号离线下载配额 | `?account_id=<必填>` | `200`: `OfflineQuota` |
| `GET /api/v1/modules/offline/tasks` | `read` | 分页查询本地离线编排历史（来源 URL 已脱敏） | `?account_id=&status=&page=1&page_size=20` | `200`: `{ "items": [OfflineTask], "total", "page", "page_size" }` |
| `POST /api/v1/modules/offline/tasks` | `operate` | 批量提交离线下载链接（单次上限 50 条） | `{ "account_id", "url"?: "...", "urls"?: [...], "target_cid"?: "0", "target_path_display"?: "/" }` | `201`: `SubmitResult` |
| `GET /api/v1/modules/offline/tasks/{id}` | `read` | 获取单条本地离线编排记录 | 无 | `200`: `{ "task": OfflineTask }` |
| `DELETE /api/v1/modules/offline/tasks/{id}` | `operate` | **仅删除本地 SQLite 记录**（绝不触碰 115 云端） | 无 | `200`: `{ "ok": true, "local_only": true }` |
| `GET /api/v1/modules/offline/remote-tasks` | `read` | 只读分页查询 115 远端实时离线任务 | `?account_id=<必填>&page=1` | `200`: `RemoteTaskList` |
| `POST /api/v1/modules/offline/sync-remote` | `operate` | 手动触发单账号远端离线状态对账同步 | `{ "account_id": "..." }`（或 `?account_id=`） | `200`: `SyncResult` |

---

## 11. 云端文件管理（`/api/v1/modules/fileops`）

模块始终挂载以便读取历史。`fileops_enabled` 反映部署开关 `DECK_ENABLE_CLOUD_FILEOPS`，默认 `false`。按权限检查后，开关关闭时本模块的写请求（含管理员策略更新）均返回 `409 fileops_disabled`。模块元数据中的 `enabled` 和账号能力位只表示路由和协议支持。

| 相对路径 | 请求与限制 | 成功响应 |
| --- | --- | --- |
| `GET /policies/{account_id}` | `read`，缺省禁用 | `200 FileOpsPolicy` |
| `PUT /policies/{account_id}` | 仅管理员会话。全量替换 `enabled`、`allowed_root_cids`、`allowed_actions`、`allow_recycle`、`max_batch_items`。启用时根列表非空，包含 `"0"` 时必须传 `confirm_root_cid_zero=true`。批量默认 200，上限 2000 | `200 FileOpsPolicy` |
| `POST /plans` | 整理需 `cloud_organize`，回收需 `cloud_recycle`。任选一种输入模式，可传 `preview_idempotency_key`。只保存本地预览 | `201 FileOpsPlan` |
| `GET /plans` | `read`，可按 `account_id`、`status` 分页 | `200`，计划摘要页，`planned_mkdirs` 为 `null` |
| `GET /plans/{id}` | `read` | `200 FileOpsPlan`，含全部条目 |
| `GET /plans/{id}/items` | `read`，按条目 `status` 分页 | `200`，计划明细页 |
| `POST /plans/{id}/execute` | 由预览主体提交 `plan_digest`、`idempotency_key`。含回收项时同时提供 `confirm_recycle=true` 和与预览 `recycle_count` 相同的 `expected_recycle_count` | `202 FileOpsPlan` |
| `POST /plans/{id}/cancel` | 原主体提交空请求，停止后续步骤，已执行动作保留 | `200 FileOpsPlan` |
| `POST /plans/{id}/retry-failed` | 原主体重试已确认计划的失败或中断步骤，可传 `idempotency_key` | `202 FileOpsPlan` |
| `POST /plans/{id}/recycle-receipt` | 原主体和 `cloud_recycle`，必传 `mode`，仅支持 `check` 和 `apply` | `200`，返回 `can_apply`、`applied` 和可选的 `reason_code` |
| `POST /plans/{id}/items/{item_id}/revert` | `cloud_recycle`，空请求，仅凭本地计划条目核验回收记录、原目录授权和重名冲突 | `200 FileOpsPlanItem` |

分页返回 `{items,total,page,page_size}`。`page` 从 1 起，`page_size` 默认 50、最大 200，可用 `limit` 替代。计划预览、执行、重试与取消都检查动作授权。幂等键最多 256 字节，重试请求可使用独立键。执行确认绑定预览摘要、主体和有效期（默认 30 分钟）。进程重启后运行中的计划标记为 `interrupted`，由原主体主动重试。

### 预览与复核

显式模式只处理 `items` 中选中的文件。`mkdir` 不传 `file_id`，其余动作需要非零、无前导零的十进制源文件 ID。`rename` 可在原目录只传新名称，`move` 保持原名，`move_and_rename` 同时指定目标和新名称，`recycle` 只接受源文件 ID。

目标父目录 `target_parent_cid` 与根目录 `target_root_cid` 互斥。只要指定 `target_rel_path`，就必须传 `target_root_cid`，即使同时提供了 `target_name`。相对路径包含最终名称，若另传名称则必须与末段一致。

```json
{
  "account_id": "demo",
  "items": [
    {"action": "move_and_rename", "file_id": "21", "target_root_cid": "10", "target_rel_path": "Season 01/episode.mkv"},
    {"action": "recycle", "file_id": "22"}
  ]
}
```

比对模式改传 `{"account_id":"demo","compare_run_id":"run-demo","compare_item_ids":[7],"target_root_cid":"10"}`。只接受已完成批次的显式条目。默认 `action=organize`，从 `matched` 或 `moved_or_renamed` 取相对路径。`action=recycle` 只接受 `remote_only`，可省略目标根。两种模式互斥。

预览先核对 `channel_planned`、`planned_mkdirs`、`preserved_siblings` 和每项前像、目标、冲突原因。执行前再次核对实时祖先链、文件 ID、父目录、名称、大小和可用 SHA-1。`checksum_available=false` 时使用前四项。来源变化或目标重名时跳过，结果不确定时标记 `needs_manual`。成功回收后读取 `recycle_item_id` 和 `recovery_hint`，受控还原使用本地 `item_id`。禁止永久删除和清空回收站。

### 已有计划的安全补查

当文件已在官方回收站可见，但本地缺少还原入口时，请保留原计划。不要新建移入计划，也不要用通用重试试探。通用重试可能将项置为 `needs_manual`，还可能执行同批其他步骤。

1. 读取原计划，检查是否已完成执行确认、仅有一项回收、计划状态为 `failed` 或 `interrupted`，且明细保留 `recycle_requested` 或 `recycled_pending_verification` 断点。旧版 `invalid_file_response` 可按此流程检查。已确认的计划可以在预览过期后补查。运行中、暂停、取消、需人工处理的计划及无效断点不适用。
2. 用原管理员身份或原密钥向 `POST /api/v1/modules/fileops/plans/{id}/recycle-receipt` 提交 `{"mode":"check"}`。MCP 可调用 `deck_verify_cloud_recycle_receipt`，参数为 `{"plan_id":"<原计划 ID>","mode":"check"}`。检查不改计划、明细或尝试次数，不返回候选 ID。
3. 仅当 `can_apply=true` 时，在同一入口把 `mode` 改为 `apply`。服务重新核验，只有 `applied=true` 才已补齐。重新读取原计划，确认明细为 `succeeded / done`，存在 `recycle_item_id` 和 `recovery_hint.revert_endpoint`。两种模式均只读云端，补齐只更新本地记录。还原需要单独确认。
4. 如果不能补齐，原断点保持不变。根据下表核对原因，在保留期内通过官方客户端按原父目录、名称、大小和移入时间人工核实。不要手填回收项 ID、改库或清理回收站来凑匹配。

| 原因码 | 含义 |
| --- | --- |
| `recycle_write_server_error`、`recycle_write_transport` | 移入响应不确定，单独保留在 `recovery_hint.write_reason_code`。旧断点可能没有此字段，无法据读回错误反推首次写入错误 |
| `recycle_write_invalid`、`recycle_warning` | 回执异常、被拒绝或有警告，停止自动处理 |
| `recycle_detail_unconfirmed`、`recycle_category_unconfirmed` | 原文件详情或同 ID 目录补查证据不足。无标识的空统计、错误 ID、解析失败及源目录不再列出文件均不足以确认回收 |
| `recycle_source_present`、`recycle_no_matching_item`、`recycle_multiple_matches` | 原 ID 还存在，或排除旧记录后没有唯一匹配 |
| `recycle_receipt_mismatch`、`recycle_bin_changed` | 已知回执不符，或剔除候选后全量 ID 摘要与写前不同 |
| `recycle_checkpoint_invalid`、`result_unconfirmed` | 断点无效，或分页结果不一致等情况使证据不可靠 |

每次核验都复核原主体、账号、回收权限、策略、原父目录授权链和原通道，要求回收站明确未锁且全量可读。只有原文件按 ID 明确未命中，才会核对回收站。匹配要求原父 CID、名称、字节数一致，预览有 SHA-1 时候选也必须有且相同，移入时间须在原请求所在秒起至请求后两分钟内。即便候选唯一，其他记录的增删或延迟可见也可能导致摘要不同。例如连续两份计划中，第二次写前已见第一项时，只有第二份可能补齐。两项都在第二次快照后出现时，两份都不能绑定。

### 通道与错误处理

OpenAPI 使用开放平台的详情、单文件更新、移动和回收站接口。Cookie 通道对未命中的文件另查目录，改名与移动每次只传一个文件，单项还原使用独立的回收记录参数。详见[双通道协议核验](protocol-spike-v0.4.md)。预览锁定通道，写入不会自动切换通道。

| HTTP | 主要错误码与含义 |
| --- | --- |
| 400 / 404 | `invalid_input`、`root_confirmation_required`、`batch_limit_exceeded` 或 `not_found` |
| 403 | `insufficient_scope`、`admin_session_required`、`policy_disabled`、`action_not_allowed`、`recycle_not_authorized`、`out_of_authorized_scope` |
| 409 | `channel_not_configured`、`channel_capability_unsupported`、`ancestor_verification_unavailable`、`invalid_file_response` 或 `upstream_auth_expired` |
| 409 | `plan_expired`、`plan_digest_mismatch`、`invalid_plan_state`、`idempotency_conflict` 或 `recycle_confirmation_required` |
| 409 | `recycle_bin_password_locked`、`recycle_recoverability_unconfirmed` 或 `recycle_warning`，不能确认可恢复时拒绝回收 |
| 429 | `risk_circuit_open`，风控中断时查看 `paused_risk` 及逐项记录 |

异步执行已返回 `202` 时，从计划状态与明细 `reason_code` 读取后续结果，包括 `source_changed`、`target_name_exists` 和 `result_unconfirmed`。

---

## 12. SSE 实时事件流（`GET /api/v1/events`，`read`）

建立持久 HTTP 流（`Content-Type: text/event-stream; charset=utf-8`），支持管理员 Session Cookie 与 Bearer API Key（`read` 及以上），连接建立立即下发 `connected` 握手帧并默认每 15 秒推送 `heartbeat`。

### 推送事件类型清单

| `event` 名称 | 触发时机 | `payload` 核心字段 |
| --- | --- | --- |
| `connected` / `heartbeat` | 连接握手 / 定时保活心跳 | `{ "type": "connected\|heartbeat", "timestamp": "..." }` |
| `sync.transfer_progress` | 单文件哈希、秒传、分片上传实时进度 | `job_id`, `run_id`, `account_id`, `file_index_id`, `rel_path`, `phase`, `channel`, `bytes_transferred`, `total_bytes`, `bytes_per_second`, `current_part`, `total_parts`, `completed_parts`, `resumed`, `timestamp` |
| `sync.run_updated` / `sync.run_failed` / `sync.run_conflict` / `sync.issue_detected` | 同步批次状态变更、告警与冲突/命名阻断检出 | `account_id`, `job_id`, `run_id`, `status`, 计数与脱敏错误摘要 |
| `provider.status_changed` / `auth.token_refreshed` / `auth.token_reconciled` / `auth.expired` / `auth.cookie_expired` / `risk.circuit_opened` / `risk.circuit_resumed` | 双模通道迁移、滚动令牌续期/自愈、凭据失效与风控熔断 | `account_id`, 状态、通道、风控参数与脱敏原因 |
| `insights.snapshot_progress` / `insights.snapshot_updated` / `insights.compare_updated` / `insights.naming_updated` / `insights.patrol_updated` / `insights.patrol_completed` / `insights.patrol_failed` | 云端快照、离线比对、命名体检与五步定时巡检进度及脱敏通知摘要 | 批次 ID、状态、汇总统计与脱敏错误摘要（严禁含 `local_root`） |
| `download.progress` | 单文件取链、Range 下载、SHA-1 校验与原子提交节流进度（v0.3） | `task_id`, `item_id`, `account_id`, `rel_path`, `phase`, `channel`, `downloaded_bytes`, `expected_size`, `task_downloaded_bytes`, `task_total_bytes`, `bytes_per_second`, `resumed`, `timestamp`（严禁含签名直链或宿主机路径） |
| `download.task_updated` | 下载任务创建、暂停、恢复、取消或终态变更（v0.3） | `task_id`, `account_id`, `status`, `task`（`Task` 对象） |
| `download.task_completed` / `download.task_failed` | 下载任务完成或失败（同步由 `notify` 模块按 `download_task` 脱敏分发，v0.3） | `task_id`, `task_name`, `account_id`, `status`, `total_files`, `completed_files`, `skipped_files`, `conflict_files`, `failed_files`, `total_bytes`, `downloaded_bytes`, `error_message` |
| `fileops.plan_updated` | 计划进度 | `plan_id`、`status` 与七项计数 |
| `fileops.plan_completed` / `fileops.plan_failed` / `fileops.item_reverted` | 文件管理订阅事件 | `total_items`、`planned_mkdir_count`、`succeeded_count`、`skipped_count`、`failed_count`、`needs_manual_count`、`reverted_count` |
| `offline.task_updated` | 离线任务提交或远端对账状态更新（v0.3） | `task_id`, `account_id`, `status`, `task`（`OfflineTask` 对象，来源 URL 已脱敏） |
| `offline.task_completed` / `offline.task_failed` | 离线任务完成或失败（原子去重，同步由 `notify` 模块按 `offline_task` 脱敏分发，v0.3） | `task_id`, `account_id`, `status`, `url_scheme`, `progress_percent`, `size_bytes`, `completed_count`, `failed_count`, `error_message` |

---

## 13. 纯 Go MCP Server（`POST /api/v1/mcp` 与 `stdio` 桥接，v0.3 新增）

115Deck 内置纯 Go 零外部依赖 MCP JSON-RPC 2.0 协议引擎（兼容 `protocolVersion` `2025-03-26` 与 `2024-11-05`），通过两种形态对外服务：
1. **Streamable HTTP**：`POST http://127.0.0.1:8115/api/v1/mcp`（携带 `Authorization: Bearer <YOUR_API_KEY>` 或管理员 Session Cookie）；通知类消息（无 `id`，如 `notifications/initialized`）返回 `202 Accepted` 空响应体；
2. **`StdioBridge`（`internal/mcp/stdio.go`）**：供同二进制 `115deck mcp` 命令复用，逐行桥接 `stdin`/`stdout` JSON-RPC 2.0 帧至服务端 `POST /api/v1/mcp`（所有诊断错误仅输出至 `stderr`，天然共享单真源鉴权且无 `flock` 冲突）。

### 最小权限工具目录（13 只读 + 6 受控触发 + 5 独立授权的云端工具）

| 工具名 | 最低 Scope | 能力说明 |
| --- | --- | --- |
| `deck_get_status` | `read` | 服务健康、版本、SQLite/flock 状态、模块、认证权限范围与 `/downloads` 隔离状态 |
| `deck_list_accounts` | `read` | 全部 115 账号脱敏摘要（严禁返回 `app_id`/Token/Cookie） |
| `deck_list_remote_dirs` | `read` | 只读浏览远端 115 目录 |
| `deck_get_sync_summary` | `read` | 同步汇总指标、脱敏任务列表（不含 `local_root`）与近期批次 |
| `deck_list_sync_issues` | `read` | 分页查询同步冲突与命名阻断项 |
| `deck_get_insights_summary` | `read` | 盘库总览、近期快照与脱敏巡检摘要 |
| `deck_get_storage_insights` | `read` | 离线查重、目录 Top-N、类别占比与冷热分布 |
| `deck_get_compare_report` | `read` | 查询离线比对批次及五分类分页明细（已剥离 `local_root`） |
| `deck_get_naming_audit` | `read` | 查询命名体检批次及异常明细（已剥离 `local_root`） |
| `deck_list_download_tasks` | `read` | 查询下载任务队列、`/downloads` 隔离态与单文件 SHA-1 明细 |
| `deck_list_offline_tasks` | `read` | 查询离线任务编排历史及可选远端配额/进度（URL 已脱敏） |
| `deck_trigger_sync` | `operate` | 异步触发指定同步任务执行批次 |
| `deck_start_snapshot` | `operate` | 异步启动云端目录树元数据快照 |
| `deck_start_compare` | `operate` | 异步启动本地 `:ro` vs 云端零流量离线比对 |
| `deck_start_naming_audit` | `operate` | 异步启动本地或云端命名深度体检 |
| `deck_create_download_task` | `operate` | 创建补全下载任务（`file` / `dir` / `compare_remote_only`，严格受 `/downloads` `PathGuard` 约束） |
| `deck_submit_offline_task` | `operate` | 批量提交离线下载链接（仅新增，严禁云端删改） |
| `deck_inspect_remote_file` | `read` | 必传 `account_id`、`file_id`，返回实时核对详情 |
| `deck_get_fileops_plan` | `read` | 省略 `plan_id` 时列出近期计划摘要，支持 `account_id`、`limit`。传入时返回 `{plan,items,total,page,page_size,has_more}`，`plan` 不重复包含条目。两种模式均可按 `status`、`page`、`page_size` 筛选分页 |
| `deck_preview_cloud_fileops` | 按动作 | 参数与 `POST /plans` 一致，预览不写云端 |
| `deck_execute_cloud_fileops` | 按动作 | 必传 `plan_id`、`plan_digest`、`idempotency_key`。涉及回收时还须传 `confirm_recycle=true` 和 `expected_recycle_count` |
| `deck_retry_cloud_fileops_failed` | 按动作 | 必传 `plan_id`，可传 `idempotency_key` |
| `deck_cancel_cloud_fileops` | 按动作 | 必传 `plan_id` |
| `deck_verify_cloud_recycle_receipt` | `cloud_recycle` | 必传原 `plan_id` 和 `mode`，先 `check`，再按需 `apply` |
| `deck_revert_cloud_recycle_item` | `cloud_recycle` | 必传 `plan_id` 和本地 `item_id` |

`tools/list` 对 `read` 仅显示 13 个工具，`operate` 增加 6 个。开启部署开关后，任一云端权限增加预览、执行、重试和取消，`cloud_recycle` 另增加回执补查和还原。管理员会话在开启时可见全部 25 个工具。没有修改授权策略、管理密钥和凭据、永久删除或清空回收站的工具。

`tools/call` 每次重新检查权限及开关。权限不足返回 `-32003 insufficient_scope`，具备权限但部署未启用返回 `-32003 fileops_disabled`。业务失败返回 `result.isError=true`，`content[0].text` 为含 `error.code` 的 JSON。所有工具结果都经过脱敏。

### MCP 计划分页核对

HTTP 和 stdio 使用相同分页规则。预览、执行、重试和取消都在顶层返回 `plan_id`、`plan_digest`、整份计划的计数和明细首页。预览后按以下步骤核对。

1. 检查 `items`、`planned_mkdirs` 和 `preserved_siblings`。三组明细分别按同一页码和每页条数切片。保留项按名称分页，跨页的同一父目录保留原始 `count`，空组占一条。
2. 如果 `has_more=true`，向 `deck_get_fileops_plan` 传入 `plan_id`、下一页 `page` 和首页返回的 `page_size`。核对 `plan.plan_digest`，读取顶层 `items` 和 `plan` 内的目录、保留项。即使条目已经读完，仍要继续到 `has_more=false`。详情的 `status` 和 `total` 仅针对条目，确认前应无筛选地核对全部明细。
3. 每页默认 50 条，最多 200 条。为适配 4 MiB 帧上限，转义后过大的首页会自动缩小。若后续页超限，服务返回 `-32602`，请减小 `page_size` 并从第 1 页重新查询同一计划。

### CLI 与 stdio

`115deck status --json` 返回 `health` 和 `capabilities` 两个对象。CLI 与 `115deck mcp` 使用 `DECK_SERVER_URL`（默认 `http://127.0.0.1:8115`）和 `DECK_API_KEY`，也可使用全局参数 `--server`、`--api-key`。建议用客户端密钥管理器注入，避免在命令行传递明文。每条 stdio 消息独占一行，通知不产生响应。`tools/call` 越权拒绝是 HTTP 200 响应里的 JSON-RPC `error`，REST 写接口越权则直接返回 HTTP 403。配置示例见[接入指南](../README.zh-CN.md)。

`115deck mcp` 对每帧发往 `POST /api/v1/mcp` 的 HTTP 请求单独计时，默认超时为 60 秒。其他 CLI 命令（含 `fileops preview`）默认 30 秒。可在命令前后用 `--timeout` 指定正时长，例如 `115deck --timeout 2m mcp` 和 `115deck mcp --timeout 2m` 等效。Cookie 预览逐级补查目录时，每次读取仍占用账号配额。大批量或深层目录可能需要更长时间，直连 Streamable HTTP 的客户端需自行设置超时。

### Streamable HTTP MCP 调用示例

1. **握手初始化（`initialize`）**：
   ```bash
   curl -sS -X POST http://127.0.0.1:8115/api/v1/mcp \
     -H 'Content-Type: application/json' \
     -H 'Authorization: Bearer <YOUR_API_KEY>' \
     -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"demo-client","version":"1.0.0"}}}'
   ```

2. **客户端就绪通知（`notifications/initialized` → HTTP `202 Accepted`）**：
   ```bash
   curl -i -sS -X POST http://127.0.0.1:8115/api/v1/mcp \
     -H 'Content-Type: application/json' \
     -H 'Authorization: Bearer <YOUR_API_KEY>' \
     -d '{"jsonrpc":"2.0","method":"notifications/initialized"}'
   ```

3. **发现当前权限可见工具（`tools/list`）**：
   ```bash
   curl -sS -X POST http://127.0.0.1:8115/api/v1/mcp \
     -H 'Content-Type: application/json' \
     -H 'Authorization: Bearer <YOUR_API_KEY>' \
     -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'
   ```

4. **调用只读工具（`deck_get_status`）**：
   ```bash
   curl -sS -X POST http://127.0.0.1:8115/api/v1/mcp \
     -H 'Content-Type: application/json' \
     -H 'Authorization: Bearer <YOUR_API_KEY>' \
     -d '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"deck_get_status","arguments":{}}}'
   ```

5. **`read` Key 越权直接调用 `operate` 工具时的拒绝响应**：
   ```json
   {
     "jsonrpc": "2.0",
     "id": 4,
     "error": {
       "code": -32003,
       "message": "insufficient_scope: tool \"deck_trigger_sync\" requires operate scope",
       "data": {
         "code": "insufficient_scope",
         "required_scope": "operate",
         "tool": "deck_trigger_sync"
       }
     }
   }
   ```
