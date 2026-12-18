# 115Deck v0.3（双向与开放）技术架构设计方案

> 状态：**v0.3 实施基线** · 开源协议：`Apache-2.0` · 承接总体架构基线 [`docs/design.md`](design.md)（D1–D5）与 [`docs/design-v0.2.md`](design-v0.2.md)

## 摘要与交付边界

**115Deck v0.3（双向与开放：校验补全下载、离线下载编排与 CLI / MCP Agent 化）** 在 `v0.1` 单容器双模同步底座与 `v0.2` 零流量盘库治理的基础上，安全补齐三项高频能力：

1. **带 SHA-1 校验的断点续传批量补全下载（`DeckModule: download`）**：在用户显式挂载独立读写卷 `DECK_DOWNLOAD_DIR`（建议挂载点 `/downloads`，默认禁用）的前提下，支持单文件、云端目录递归以及直接联动 `v0.2` 离线比对「云端独有（`remote_only`）」条目批量补全下载；通过 `PathGuard` 双向物理隔离守卫、HTTP `Range` 断点续传、流式下行限速、直链过期自动换链、全量流式 SHA-1 校验与原子提交落盘，严守源盘 `:ro` 零写入与防静默覆盖红线。
2. **115 离线下载 / 转存任务编排（`DeckModule: offline`）**：支持磁力/ed2k/HTTP(S)/FTP/Thunder 链接校验脱敏与批量提交至指定 115 目录、低频风控保护远端状态同步、SSE 实时推送与去重脱敏通知，全程严守**云端零删改红线**。
3. **分级 API Key、OpenAPI 3.1、同二进制 CLI 与纯 Go MCP Server**：激活 `001_init.sql` 预留的 `api_keys` 表，落地 `read`（默认最小权限）/ `operate`（显式授权受控触发）两级 API Key 与 Admin Session 三层权限硬隔离矩阵；归档与路由强一致校验的 `docs/openapi.yaml`；在同一 Go 二进制下提供结构化 CLI 子命令与纯 Go 零外部依赖 MCP Server（Streamable HTTP `POST /api/v1/mcp` + `115deck mcp` `stdio` 桥接）。

### 核心工程红线（不可妥协）

| 维度 | 硬性红线约束 | 保障机制 |
| --- | --- | --- |
| **独立 `/downloads` 物理隔离** | 仅当显式设置 `DECK_DOWNLOAD_DIR` 时启用下载落盘；目标路径严格禁止等于、嵌套于或包含 `/sources`、`/data`、`DECK_DATA_DIR` 或 SQLite 中任一已配置 `local_root`；本地同步源盘始终保持 `:ro` 零写入 | `internal/download/pathguard.go` 在任务创建、写 `.115deck.part` 前与原子落盘前执行双重 `filepath.Clean` + 逐级 `EvalSymlinks` + `os.Lstat` 符号链接逃逸拦截，并在 Linux 经 `/proc/self/mountinfo` 只读检测挂载态 |
| **SHA-1 校验与防静默覆盖** | 所有下载先写临时 `.115deck.part`，全量流式 SHA-1 校验通过后才原子提交；同名异哈希文件严禁静默覆盖 | 数据库 `download_tasks.conflict_policy` 强约束 `CHECK IN ('skip_and_record', 'rename_with_suffix')`，杜绝 `overwrite`；落盘前 `fsync` + 原子链接/重命名 |
| **分级 API Key 与最小权限默认** | API Key 仅支持 `read`（默认）与 `operate` 两级；高敏管理操作仅限 Admin Session；MCP Server 默认仅向 `read` Key 暴露和放行只读工具 | `internal/authweb` 三层中间件硬隔离（`RequireAuth` / `RequireScope` / `RequireAdminSession`）；Bearer 鉴权失败绝不回退 Session Cookie；API Key 读取 `/api/v1/accounts*` 时擦除 `app_id`；MCP `tools/list` 按 scope 裁剪、`tools/call` 服务端二次强检 |
| **云端零删改红线延续** | 严禁新增删除、清空、覆盖或静默重命名 115 云端已有文件或云端离线任务的协议方法、REST 接口、CLI 命令、MCP 工具或前端按钮 | `internal/provider` 不实现 `del_task` / `clear_task` 等任何删改端点；`DELETE /api/v1/modules/offline/tasks/{id}` 严格仅删本地 SQLite 编排记录并返回 `local_only: true` |
| **零新增外部依赖** | v0.3 全链路（双模下载/离线协议适配、M115 RSA/XOR、断点下载、离线编排、分级 API Key、纯 Go MCP JSON-RPC 2.0、CLI 与 WebUI）**零新增 Go/npm 第三方依赖** | 基于 Go 1.24 标准库与既有 D1 宽松白名单依赖实现，由 `scripts/check-licenses.sh` 强门禁校验 |
| **数据库无损前向升级** | **严禁修改既有 `001_init.sql` 与 `002_insights.sql`**；`v0.1` 与 `v0.2` 存量库无损自动升级至 `schema_version = 3` | 新增 `003_v03_tasks.sql` 建表与补索引，配套 `001 → 003` 与 `002 → 003` 单测及单容器冷启动升级冒烟 |
| **公开仓净空与敏感脱敏** | 严禁泄露宿主机路径、隐私文件名、带签名的 115 下载直链、Cookie、Token、API Key（`dk_live_*`）或私有 tracker passkey | `internal/redact` 新增 `dk_live_*` 与 `/downloads/*` 擦除规则；`DownloadURLResult.Headers` 仅驻留内存（`json:"-"`）；`notify` 下载/离线事件仅输出脱敏聚合统计；`scripts/check-hygiene.sh` 全绿 |
| **明确不做** | 不做公网 SaaS 多租户、OIDC 或复杂角色 RBAC；不做云端删改工具 | 保持个人/家庭 NAS 单容器轻量化与安全边界清晰 |

---

## 一、系统分层与 Go 包边界

v0.3 在 `internal/module.Registry` 注册两个新的编译期强类型 `DeckModule`——**`download`（校验补全下载）** 与 **`offline`（离线下载编排）**，复用既有 `module.CapDownloadURL` 与 `module.CapOfflineTask` 能力键，同时扩展 `internal/authweb` 分级鉴权、新增纯 Go `internal/mcp` 协议引擎与 `internal/cli` 结构化命令行客户端。

```mermaid
flowchart TB
    subgraph Access["1. 统一接入层 (WebUI / REST / CLI / MCP)"]
        WebUI["WebUI: 下载与离线 (/tasks) + 设置页 API Key / CLI / MCP"]
        CLI["同二进制 CLI: 115deck status/accounts/sync/insights/download/offline"]
        MCPStdio["同二进制 MCP stdio 桥: 115deck mcp"]
        HTTP["HTTP REST (/api/v1/*) + Streamable HTTP MCP (/api/v1/mcp) + SSE"]
    end

    subgraph Auth["2. 分级最小权限防线 (internal/authweb)"]
        AuthMW["双模鉴权: Admin Session Cookie | Bearer API Key (dk_live_*)"]
        TierAdmin["Admin Session 独占: 改密 / 设置写 / 账号凭据 / 通知写 / API Key CRUD"]
        TierOp["operate 权限: 探活 / 触发同步 / 盘库 / 补全下载 / 离线编排"]
        TierRead["read 默认权限: 只读查询 / 盘库审计 / MCP 只读工具集"]
    end

    subgraph Mods["3. v0.3 新增模块与内核"]
        MCPCore["internal/mcp: 纯 Go JSON-RPC 2.0 + 工具级 read/operate 双检"]
        DLMod["internal/modules/download + internal/download (PathGuard / Range / SHA-1)"]
        OFFMod["internal/modules/offline + internal/offline (提交 / 低频同步 / 零删改)"]
    end

    subgraph Base["4. 既有底座与 Stage 1 扩展"]
        Prov["internal/provider: DownloadURLProvider + OfflineTaskProvider + Router + internal/risk"]
        DB["SQLite WAL: 001 + 002 + 003_v03_tasks.sql (schema_version=3)"]
        Notify["events.Bus + SSE + notify (download_task / offline_task 脱敏摘要)"]
        VolDL["独立下载卷 DECK_DOWNLOAD_DIR (/downloads 强制与 /sources:ro 及 /data 隔离)"]
    end

    WebUI --> HTTP
    CLI --> HTTP
    MCPStdio --> HTTP
    HTTP --> AuthMW
    AuthMW --> TierAdmin
    AuthMW --> TierOp
    AuthMW --> TierRead
    TierRead --> MCPCore
    TierOp --> DLMod
    TierOp --> OFFMod
    MCPCore --> DLMod
    MCPCore --> OFFMod
    DLMod --> Prov
    DLMod --> DB
    DLMod --> Notify
    DLMod --> VolDL
    OFFMod --> Prov
    OFFMod --> DB
    OFFMod --> Notify
```

### 子包职责边界清单

| 包路径 | 职责范围 | 依赖与隔离边界 |
| --- | --- | --- |
| `internal/config` | 新增 `DefaultDownloadDir = "/downloads"` 与 `Config.DownloadDir`（读取 `DECK_DOWNLOAD_DIR`，未配置默认为空，显式 opt-in） | 零外部依赖 |
| `internal/db/migrations/003_v03_tasks.sql` | 新增 `download_tasks`、`download_items`、`offline_tasks` 与索引，并为既有 `api_keys` 补齐 `idx_api_keys_active` | 严禁修改 `001_init.sql` 与 `002_insights.sql` |
| `internal/provider` | 保持 `CloudProvider` 6 方法 100% 兼容，新增 `DownloadURLProvider`、`OfflineTaskProvider`、`Capabilities.{DownloadURL,OfflineTask}`；OpenAPI 与 Cookie 双模实现；`Router` 策略路由与风控守卫联动 | 零云端删改方法；Cookie M115 基于 Go 标准库 `crypto/rsa`/`math/big`/`encoding/base64` 净室实现 |
| `internal/redact` | 新增 `dk_live_[A-Za-z0-9_-]+` 擦除为 `dk_live_[REDACTED]`、`/downloads/*` 路径擦除与带签名下载直链参数脱敏 | 零外部依赖 |
| `internal/modules/notify` | 新增 `EventDownloadTask`（`download_task`）、`EventOfflineTask`（`offline_task`）及 4 个总线事件常量，白名单摘要脱敏订阅 | 严禁泄露宿主机路径、隐私文件名、直链签名 URL、原始离线 URL、Cookie 或 API Key |
| `internal/download` + `internal/modules/download` | `/downloads` 路径隔离守卫、流式 Range 断点续传、全量 SHA-1 校验、原子落盘防覆盖、批量任务调度（`file`/`dir`/`compare_remote_only`）与 `/api/v1/modules/download/*` | 复用 `internal/transfer.RateLimiter` 与 `internal/modules/sync.CheckSourceMount` |
| `internal/offline` + `internal/modules/offline` | 离线链接校验脱敏、提交、远端配额/列表只读查询、低频状态对账轮询器与 `/api/v1/modules/offline/*` | 严格云端零删改；空闲零轮询 |
| `internal/authweb` | 分级 API Key（`read`/`operate`）生命周期服务、`Principal` 上下文模型与三层权限中间件 | 保持对既有 `UserFromContext` / Session Cookie 100% 兼容 |
| `internal/mcp` | 纯 Go MCP JSON-RPC 2.0 协议引擎（兼容 `2025-03-26` 与 `2024-11-05`）、11 个只读工具 + 6 个受控写工具、Streamable HTTP 处理器与 `StdioBridge` | 零外部依赖；工具权限单真源在服务端统一裁决 |
| `internal/server` + `docs/openapi.yaml` | 装配 `download`/`offline` 模块与 `/api/v1/api-keys*`、`/api/v1/mcp`、全路由权限矩阵、脱敏诊断扩展与 `chi.Walk` OpenAPI 3.1 双向一致性测试 | `go.mod` 零新增依赖 |
| `internal/cli` + `cmd/115deck` | 同二进制结构化 CLI 子命令（`status`/`accounts`/`sync`/`insights`/`download`/`offline`）与 `115deck mcp` `stdio` 桥接入口 | 全部通过 HTTP + Bearer API Key 通信，绝不直连 SQLite 争抢 `flock` |
| `web/src/**` | 一级导航「下载与离线（`/tasks`）」、设置页「API Key 与 CLI / MCP」页签、总览摘要卡与比对页联动跳转 | 严格遵循 `Frontend Standard v1.0.0`，零新增 npm 依赖 |

---

## 二、SQLite `003_v03_tasks.sql` 前向无损数据模型

遵循编号前向迁移契约：**严禁修改 `001_init.sql` 与 `002_insights.sql`**。既有 `001_init.sql` 已完整预留 `api_keys` 表，`003_v03_tasks.sql` 仅为其追加活跃查询索引并新建三张核心业务表。

```mermaid
erDiagram
    accounts ||--o{ download_tasks : "schedules downloads"
    compare_runs ||--o{ download_tasks : "fills remote_only (optional)"
    download_tasks ||--o{ download_items : "tracks range and sha1"
    accounts ||--o{ download_items : "owns items"
    accounts ||--o{ offline_tasks : "orchestrates offline urls"

    download_tasks {
        text id PK
        text account_id FK
        text name
        text source_type
        text remote_cid
        text remote_path_display
        text compare_run_id FK
        text dest_subdir
        text conflict_policy
        int concurrency
        int file_interval_ms
        int jitter_ms
        int rate_limit_kbps
        text status
        int total_files
        int completed_files
        int skipped_files
        int conflict_files
        int failed_files
        int total_bytes
        int downloaded_bytes
        text channel_used
        text error_message
        text created_at
        text started_at
        text finished_at
        text updated_at
    }

    download_items {
        text id PK
        text task_id FK
        text account_id FK
        text remote_file_id
        text remote_pick_code
        text remote_path
        text file_name
        text rel_path
        int expected_size
        text expected_sha1
        int downloaded_bytes
        text verified_sha1
        text part_rel_path
        text final_rel_path
        text etag
        text status
        int attempts
        text conflict_reason
        text last_error
        text created_at
        text updated_at
        text completed_at
    }

    offline_tasks {
        text id PK
        text account_id FK
        text source_url_masked
        text source_url_hash
        text url_scheme
        text target_cid
        text target_path_display
        text remote_info_hash
        text remote_file_id
        text remote_name
        int size_bytes
        text status
        int remote_status_code
        real progress_percent
        text channel_used
        int notify_sent
        text error_message
        text submitted_at
        text last_synced_at
        text completed_at
        text updated_at
    }
```

### 核心约束与索引要点

1. **`download_tasks`**：
   - `source_type`：`CHECK (source_type IN ('file', 'dir', 'compare_remote_only'))`
   - `conflict_policy`：`CHECK (conflict_policy IN ('skip_and_record', 'rename_with_suffix'))`（数据库层彻底禁止 `overwrite`）
   - `concurrency`：`CHECK (concurrency >= 1 AND concurrency <= 4)`，默认 `1`
   - `status`：`CHECK (status IN ('pending', 'running', 'paused', 'paused_risk', 'cancelled', 'completed', 'completed_with_issues', 'failed', 'interrupted'))`
   - 外键：`account_id REFERENCES accounts(id) ON DELETE CASCADE`、`compare_run_id REFERENCES compare_runs(id) ON DELETE SET NULL`
   - 索引：`idx_download_tasks_account_created(account_id, created_at DESC)`、`idx_download_tasks_status(status)`
2. **`download_items`**：
   - `status`：`CHECK (status IN ('pending', 'downloading', 'verifying', 'completed', 'skipped_verified', 'conflict', 'paused', 'cancelled', 'failed'))`
   - `UNIQUE(task_id, rel_path)`，所有路径列仅存储相对 `DECK_DOWNLOAD_DIR` 的规范化相对路径，绝不持久化宿主机绝对路径或带签名 CDN URL
   - 外键：`task_id REFERENCES download_tasks(id) ON DELETE CASCADE`、`account_id REFERENCES accounts(id) ON DELETE CASCADE`
   - 索引：`idx_download_items_queue(task_id, status, expected_size DESC, rel_path ASC)`（大文件优先出队）、`idx_download_items_status(task_id, status)`
3. **`offline_tasks`**：
   - `status`：`CHECK (status IN ('submitted', 'pending', 'downloading', 'completed', 'failed', 'unknown'))`
   - `progress_percent`：`CHECK (progress_percent >= 0 AND progress_percent <= 100)`
   - `notify_sent`：`CHECK (notify_sent IN (0, 1))`（原子去重，确保单条任务仅触发一次完成/失败通知）
   - 外键：`account_id REFERENCES accounts(id) ON DELETE CASCADE`
   - 索引：`idx_offline_tasks_account_submitted(account_id, submitted_at DESC)`、`idx_offline_tasks_account_infohash(account_id, remote_info_hash)`、`idx_offline_tasks_status(status)`
4. **`api_keys` 索引补齐**：
   - `CREATE INDEX IF NOT EXISTS idx_api_keys_active ON api_keys(revoked_at, created_at DESC);`（不改动既有表结构）

---

## 三、双模协议扩展与风控收口（`internal/provider`）

完整协议核验细节归档于 [`docs/protocol-spike-v0.3.md`](protocol-spike-v0.3.md)。核心架构约定：

1. **零破坏可选接口扩展**：保持 `CloudProvider` 现有 6 个方法签名不变，在 `Capabilities` 结构体新增 `DownloadURL bool` 与 `OfflineTask bool`，并在 `internal/provider/provider.go` 新增两个可选扩展接口：
   - `DownloadURLProvider`：`GetDownloadURL(ctx context.Context, pickCode string) (*DownloadURLResult, error)`
   - `OfflineTaskProvider`：`AddOfflineTasks(ctx context.Context, req AddOfflineTasksRequest) (*AddOfflineTasksResult, error)`、`ListOfflineTasks(ctx context.Context, page int) (*OfflineTaskList, error)`、`OfflineQuota(ctx context.Context) (*OfflineQuotaInfo, error)`
   - 严禁新增任何云端删除、清空、移动、覆盖或重命名方法。
2. **双通道完整支持与内存态 Header 绑定**：
   - OpenAPI 与 Cookie 两个适配器均实现 `DownloadURLProvider` 与 `OfflineTaskProvider`，声明 `DownloadURL: true, OfflineTask: true`；
   - `DownloadURLResult.Headers` 使用 `json:"-"` 标签隔离，仅驻留进程内存，精确携带取链所用的 `User-Agent`（Cookie 通道附带内存态 `Cookie`），防止 115 CDN 因 UA 不一致返回 `403`，且绝不落盘或进入日志/响应体。
3. **`Router` 统一风控与精准能力聚合**：
   - `Router` 实现 `DownloadURLProvider` 与 `OfflineTaskProvider`，所有调用强制先经 `waitRiskQuota(ctx)` 校验全局单账号令牌桶与熔断窗，调用失败时强经 `handleRiskIfNeeded(err)`；
   - 遇 HTTP `405`/`429` 或 `911` 验证码立即进入全局单账号 `StatusRiskPaused` 熔断，**严禁跨通道偷偷切换至 Cookie 规避风控**；
   - `Router.Capabilities()` 按 `routing_mode` 与 `allow_cookie_fallback` 精确聚合 `DownloadURL` 与 `OfflineTask`。

---

## 四、独立 `/downloads` 路径隔离与校验补全下载（`internal/download`）

### 4.1 独立下载卷显式启用与 `PathGuard` 双向隔离

1. **显式 opt-in 启用**：
   - `Config.DownloadDir` 仅由环境变量 `DECK_DOWNLOAD_DIR` 注入，未设置时默认为空字符串（禁用落盘），保证 `v0.1`/`v0.2` 存量容器无配置升级时绝不意外写入容器 overlayfs；
   - 部署时必须确认宿主机卷来源互不重叠。容器内路径检查无法识别所有不同挂载点背后的目录别名。
   - `InspectStorage` 检查目录是否存在、是否为绝对路径、是否为目录，并复用只读 `/proc/self/mountinfo` 探测挂载态（严禁通过写探针文件探测），若为只读（`ro`）则标记禁用并拒绝创建任务。
2. **双向路径重叠与符号链接逃逸防护**：
   - 动态收集系统禁区（`DataDir`、`/data`、`/sources`）及 SQLite 中全部已配置 `local_root`（`sync_jobs`、`compare_runs`、`naming_audit_runs`、`patrol_schedules`）；
   - 对所有路径执行 `filepath.Clean` 与逐级最深已有祖先 `filepath.EvalSymlinks` 规范化；若下载目录或解析后的落盘路径等于、嵌套于或包含任意禁区路径，立即返回 `ErrPathIsolationViolation`；
   - 对 `dest_subdir` 与每个 `rel_path` 严格拒绝绝对路径、`..` 穿越、NUL 字节、Windows 盘符前缀以及逐段 `os.Lstat` 发现的逃逸符号链接；
   - 在创建任务时、打开 `.115deck.part` 写入前、最终原子重命名前分别执行 `PathGuard` 校验，防御 TOCTOU 符号链接替换攻击。

### 4.2 流式 `Range` 断点续传与全量 SHA-1 校验原子落盘

```mermaid
sequenceDiagram
    participant D as Download Worker
    participant PG as PathGuard (/downloads)
    participant R as Provider Router + RiskGuard
    participant CDN as 115 CDN
    participant FS as /downloads 文件系统

    D->>PG: 校验目标路径与 .115deck.part 隔离安全
    D->>FS: 检查已存在 .115deck.part 偏移量 offset
    D->>R: GetDownloadURL(pick_code) [受风控守卫]
    R-->>D: URL + 内存态 Headers (含绑定 User-Agent) + ExpiresAt + 可选 SHA-1
    break 无有效预期 SHA-1
        D-->>D: 标记 failed (checksum_unavailable)，保留已有断点
    end
    D->>CDN: GET URL (携带绑定 UA, 若 offset>0 附带 Range/If-Range)
    alt 返回 206 Partial Content
        CDN-->>FS: 经 RateLimitedReader 追加写入 .115deck.part
    else 返回 200 OK
        CDN-->>FS: 截断 .115deck.part 从 0 流式写入
    else 返回 403/410 直链过期
        D->>R: 重新 GetDownloadURL 换链 (有界重试 <=3)
        D->>CDN: 从既有 .115deck.part 偏移续传
    end
    D->>FS: 对完整 .115deck.part 执行全量流式 SHA-1 校验
    alt SHA-1 不匹配
        D-->>D: 标记 failed (checksum_mismatch), 绝不重命名落盘
    else SHA-1 校验通过
        D->>PG: 落盘前二次 PathGuard 复检
        D->>FS: 检查目标文件是否存在同名异哈希 (仅 skip_and_record 或 rename_with_suffix)
        D->>FS: fsync(.part) + 原子 Link/Rename 提交落盘
    end
```

预期 SHA-1 优先使用任务指定值、目录或比对元数据，缺失时从取链接口的 `sha1` 补齐。未取得有效摘要时在请求 CDN 前停止，已有断点保持原样。即使断点长度已经达到预期大小，也必须从头计算完整文件的 `verified_sha1` 并与预期摘要匹配，才能提交。摘要不匹配时清理损坏断点，恢复后从零下载。

### 4.3 三种任务来源与低风控调度

- **任务来源**：`file`（单文件）、`dir`（云端目录递归，支持复用新鲜 `remote_tree_cache` 或受风控守卫分页列举）、`compare_remote_only`（直接导入 `v0.2` `compare_items` 中 `category='remote_only'` 条目批量补全）。
- **低风控队列**：默认 `concurrency = 1`（合法上限 `4`）、`file_interval_ms = 2000`、`jitter_ms = 500`，按 `expected_size DESC, rel_path ASC` 大文件优先出队；支持运行中暂停/恢复/取消。重启将残留运行态转为 `interrupted`，保留 `.115deck.part` 等待恢复。支持节流 SSE 进度推送与完成/失败脱敏通知。

---

## 五、离线下载编排与云端零删改（`internal/offline`）

1. **链接校验与脱敏**：支持 `magnet:`、`ed2k://`、`http://`、`https://`、`ftp://`、`thunder://` 批量提交（单次上限 50 条），拒绝 `file://`/`javascript:` 等非法协议；持久化 `source_url_masked`（隐藏 HTTP 查询参数及磁力链接私有 tracker `passkey`/`token`）与 `source_url_hash = SHA256(rawURL)`，从磁力链接提取标准化 `info_hash` 便于远端对账。
2. **低频风控轮询与去重通知**：
   - 后台 Poller（默认周期 `60s`，抖动窗口 `10s`）**仅在数据库存在活跃（`submitted`/`pending`/`downloading`）本地任务时**发起按账号受限页数（最多 5 页）的远端列表同步；无活跃任务时零上游请求，账号处于 `risk_paused`/`auth_expired` 时自动跳过；
   - 状态进入 `completed` 或 `failed` 且 `notify_sent == 0` 时原子置 `1` 并向 `events.Bus` 发布 `offline.task_completed` / `offline.task_failed` 脱敏摘要事件，杜绝重复告警。
3. **云端零删改硬约束**：
   - 仅支持新增提交、本地历史查询、远端配额/任务只读查看与手动同步；
   - `DELETE /api/v1/modules/offline/tasks/{id}` 严格仅删除本地 `offline_tasks` 表记录并返回 `{"ok": true, "local_only": true}`，零上游删除请求。

---

## 六、分级 API Key 权限矩阵、OpenAPI 3.1、CLI 与纯 Go MCP Server

### 6.1 分级 API Key 与三层最小权限矩阵

- **密钥形态**：`dk_live_` + 32 字节密码学随机（`crypto/rand`）Base64 RawURL 编码；仅创建响应一次性返回明文 `secret_key`，数据库仅持久化 `key_prefix`（前 16 字符）与 `key_hash = hex(SHA256(rawKey))`。
- **分级 Scope**：仅允许 `["read"]`（默认）与 `["read", "operate"]` 两级，任何 `admin`/`write`/`*` 均被拒绝。
- **Bearer 零回退原则**：请求携带 `Authorization: Bearer ...` 头时强制按 API Key 鉴权，失效/过期/吊销直接返回 `401 unauthorized`，绝不静默回退至浏览器 Session Cookie。

| 路由 / 能力层级 | 匿名 | `read` API Key（默认） | `operate` API Key | 管理员 Session |
| --- | --- | --- | --- | --- |
| 公开健康/认证（`/api/v1/health`、`/api/v1/auth/{status,setup,login}`） | 允许 | 允许 | 允许 | 允许 |
| 只读查询与盘库审计（`/api/v1/capabilities`、`/api/v1/events`、`/api/v1/settings` GET、`/api/v1/diagnostics/export`、账号列表、账号详情与目录查询、`GET /api/v1/modules/*`） | `401` | **允许**（`accounts` 擦除 `app_id`） | **允许**（`accounts` 擦除 `app_id`） | **允许** |
| `POST /api/v1/mcp` | `401` | 11 个只读工具 | 11 个只读和 6 个受控工具 | 同 `operate` |
| 受控触发与任务编排（`POST /api/v1/accounts/{id}/probe`、`/api/v1/modules/{sync,insights,download,offline}/*` 写操作） | `401` | **`403 insufficient_scope`** | **允许** | **允许** |
| 高敏管理（`GET /api/v1/auth/me`、登出、改密、系统设置写、账号增删改/路由/扫码/Cookie 导入/风控解除、通知渠道写/测、API Key CRUD/吊销） | `401` | **`403 admin_session_required`** | **`403 admin_session_required`** | **允许** |
| 云端删改已有文件 / 删除云端离线文件 | **不存在** | **不存在** | **不存在** | **不存在** |

### 6.2 OpenAPI 3.1 契约与路由强一致校验

- [`docs/openapi.yaml`](openapi.yaml) 以 `openapi: 3.1.0` 完整声明所有 `/api/v1/*` 路径、方法、请求/响应 Schema、`components.securitySchemes`（`sessionCookie` + `bearerApiKey`）及每端点 `x-required-scope`；
- `internal/server/openapi_parity_test.go` 通过 `chi.Walk` 遍历真实路由并与 `docs/openapi.yaml` 做双向集合断言（纯 Go 解析，零新增外部 YAML 依赖），防止契约漂移。

### 6.3 同二进制结构化 CLI 与纯 Go MCP Server 双传输

- **统一通信边界**：CLI 子命令（`status`/`accounts`/`sync`/`insights`/`download`/`offline`）与 `115deck mcp` 全部通过 HTTP + `Authorization: Bearer <api_key>` 与运行中的 115Deck 服务端通信，绝不直连 `/data/115deck.db`，彻底避免与主容器争抢 `/data/115deck.lock` `flock` 文件锁。
- **纯 Go MCP JSON-RPC 2.0 内核（`internal/mcp`）**：
  - 兼容 `2025-03-26` 与 `2024-11-05` 协议版本，实现 `initialize`、`notifications/initialized`、`ping`、`tools/list`、`tools/call`；
  - **11 个只读工具（`read` 默认可见可执行）**：`deck_get_status`、`deck_list_accounts`、`deck_list_remote_dirs`、`deck_get_sync_summary`、`deck_list_sync_issues`、`deck_get_insights_summary`、`deck_get_storage_insights`、`deck_get_compare_report`、`deck_get_naming_audit`、`deck_list_download_tasks`、`deck_list_offline_tasks`；
  - **6 个受控触发工具（仅持有 `operate` 权限或 Admin Session 时出现在 `tools/list`，且 `tools/call` 二次强检拒掉 `read` Key）**：`deck_trigger_sync`、`deck_start_snapshot`、`deck_start_compare`、`deck_start_naming_audit`、`deck_create_download_task`、`deck_submit_offline_task`；
  - **零高敏与零删改工具**：不注册任何改密、凭据管理、API Key 管理、通知修改或云端删改工具；
  - **双传输形态**：服务端暴露 `POST /api/v1/mcp`（Streamable HTTP）；同二进制 `115deck mcp` 通过 `StdioBridge` 逐行桥接 `stdin`/`stdout` JSON-RPC 帧至服务端 `POST /api/v1/mcp`（所有诊断错误仅写向 `stderr`），天然复用服务端单真源权限裁决。

---

## 七、WebUI 信息架构（遵循 Frontend Standard v1.0.0）

严格遵循仓内固定副本 `docs/frontend-standard/`（`Frontend Standard v1.0.0`）与 `web/project-brand.json`，零新增 npm 依赖：

1. **动态一级导航「下载与离线（`/tasks`）」**：
   - 基于 `GET /api/v1/capabilities` 动态发现 `download`/`offline` 启用态，在「盘库与治理」与「连接与凭证」之间挂载一级导航，懒加载 `TasksPage`；
   - **Tab 1 校验补全下载**：顶部展示 `/downloads` 独立卷隔离态横幅（未配置时安全禁用创建按钮并给出挂载指引）、支持单文件 / 云端目录 / 联动 v0.2 离线比对「云端独有」三种来源抽屉（冲突策略仅限跳过记录或后缀保留，无覆盖项）、实时 SSE 进度条与单文件 SHA-1 校验明细抽屉；
   - **Tab 2 离线下载编排**：展示账号离线配额、多行链接提交抽屉（显式标注云端零删改）、本地编排历史与只读远端实时任务双视图（严禁出现任何删除云端任务/文件按钮）。
2. **设置页新增页签「API Key 与 CLI / MCP」（`/settings?tab=api-keys`）**：
   - 最小权限说明横幅、创建分级 Key 抽屉（默认选中 `read`，勾选 `operate` 展示风险确认提示）、一次性明文复制弹窗（关闭即从内存擦除）、Key 元数据列表与即时吊销，以及 `115deck` CLI、MCP `stdio` 与 Streamable HTTP 脱敏接入配置示例（仅使用 `127.0.0.1` 与 `<YOUR_API_KEY>` 占位符）。
3. **总览页与比对页联动**：总览页新增下载与离线紧凑摘要卡；`Insights → 离线比对` 在存在 `remote_only_count > 0` 时提供「补全下载云端独有项」直达按钮至 `/tasks?tab=download&compare_run_id=<id>`；通知渠道表单扩展勾选 `download_task` 与 `offline_task`。

---

## 八、分阶段实施路径与主要技术风险缓解

### 8.1 分阶段实施路径（Stage 1–5）

| Stage | 里程碑 | 独占交付边界 |
| --- | --- | --- |
| **Stage 1** | **T1：架构与协议 Spike 归档、双模下载/离线扩展、`003` 迁移与通知底座** | `docs/design-v0.3.md`、`docs/protocol-spike-v0.3.md`、`internal/config/**`、`internal/db/migrations/003_v03_tasks.sql`、`internal/db/db_test.go`、`internal/provider/**`、`internal/redact/**`、`internal/modules/notify/**`、`schema_version=3` 既有断言适配 |
| **Stage 2** | **T2：带 SHA-1 校验的断点续传下载引擎、`/downloads` 隔离守卫与 `download` 模块** | `internal/download/**`、`internal/modules/download/**` |
| **Stage 2** | **T3：离线下载编排引擎、低频远端同步轮询与 `offline` 模块** | `internal/offline/**`、`internal/modules/offline/**` |
| **Stage 2** | **T4：分级 API Key 生命周期服务与双模 Session/Bearer 权限矩阵中间件** | `internal/authweb/**` |
| **Stage 3** | **T5：服务端模块装配、全路由权限矩阵、API Key 管理接口、纯 Go MCP Server 与 OpenAPI 3.1** | `internal/mcp/**`、`internal/server/**`、`cmd/115deck/main.go`（装配）、`docs/openapi.yaml`、`docs/api.md` |
| **Stage 4** | **T6：同二进制 `115deck` 结构化 CLI 子命令与 `stdio` MCP 桥接** | `internal/cli/**`、`cmd/115deck/main.go`（分发） |
| **Stage 4** | **T7：WebUI「下载与离线（Tasks）」与 API Key / CLI / MCP 管理面板** | `web/src/**` |
| **Stage 5** | **T8：`v0.1/v0.2 → v0.3` 升级兼容冒烟、全链路 E2E、Compose/文档同步与合规审计** | 升级夹具与冒烟脚本、CI、Compose 模板、中英文文档与 `CHANGELOG.md`（`Unreleased`） |

### 8.2 主要技术风险与缓解策略

| 风险项 | 影响 | 缓解策略 |
| --- | --- | --- |
| 下载目标误指向 `/sources` 或借符号链接逃逸污染只读源盘 | 高 | `DECK_DOWNLOAD_DIR` 默认 opt-in 禁用；`PathGuard` 在创建、写 `.part` 与落盘前多点执行 `Clean` + `EvalSymlinks` + `Lstat` 双向隔离校验与单测全覆盖 |
| 115 下载直链因 `User-Agent` 不一致返回 `403` 或长传期间签名过期 | 高 | `GetDownloadURL` 绑定并返回内存态 `Headers["User-Agent"]`；下载器原样复用，遇 `403`/`410` 自动受风控守卫换链并从 `.part` Range 续传 |
| 外部 Agent 通过 MCP 或 API Key 越权触发写入/管理操作 | 高 | 全路由三层硬隔离；Bearer 失效不回退 Cookie；MCP `tools/list` 按 scope 裁剪、`tools/call` 服务端二次强检；彻底不注册任何高敏管理与云端删改工具 |
| 同二进制 CLI / MCP 直连 SQLite 争抢主容器 `flock` | 中 | CLI 与 `115deck mcp` 一律通过 HTTP + Bearer API Key 通信，零本地数据库直连 |
| `003_v03_tasks.sql` 升级破坏存量 `v0.1`/`v0.2` 数据库 | 中 | 严禁修改 `001`/`002`；单元测试覆盖全新库、`001 → 003` 与 `002 → 003` 无损升级及约束校验；Stage 5 配套双版本非 root 容器升级冒烟 |

### 8.3 单容器集成验证

从仓库根目录运行 [AGENTS.md](../AGENTS.md) 中的四种 `--image` 冒烟。所有模式都在一次性非 root 容器中检查管理会话、只读源、锁、分级密钥、CLI、HTTP / stdio MCP、诊断脱敏及优雅停机和重启。

| 模式 | 专项断言 |
| --- | --- |
| `full` | 空库冷启动，未配置下载卷时拒绝下载，原有盘库与同步流程可用 |
| `downloads` | 空库显式挂载独立卷，拒绝目标指向源盘、数据目录或包含穿越片段 |
| `upgrade-v01` | 真实 001 旧库迁移至 schema 3，既有缓存可直接用于比对和体检 |
| `upgrade-v02` | 001 + 002 旧库及快照、比对、命名、巡检历史保留，实际执行模拟上游下载和离线任务 |

两条升级路径均在停机后比较主密钥及旧表原有列，检查 SQLite 完整性、外键与迁移序号。账号路由在启动时重写 `accounts.updated_at`，该列独立检查时间不回退。验证命令只使用合成数据，测试私钥和模拟服务不进入正式镜像。
