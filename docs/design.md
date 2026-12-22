# 115Deck 技术架构设计方案

> **115Deck v0.4.0 架构基线**（`Apache-2.0`）在 `v0.1` MVP、`v0.2` 盘库治理与 `v0.3` 双向与开放的基础上增加受控云端整理。历次变更见[发布说明](../CHANGELOG.md)。

v0.2 索引包括[盘库治理架构](design-v0.2.md)和[目录树快照协议核验](protocol-spike-v0.2.md)。

v0.3 索引包括[架构与数据模型](design-v0.3.md)和[双模协议与 MCP 核验](protocol-spike-v0.3.md)。

v0.4 索引包括[云端文件管理架构](design-v0.4.md)、[双通道模拟核验](protocol-spike-v0.4.md)、[REST / SSE / MCP 契约](api.md)和 [OpenAPI 3.1](openapi.yaml)。

## 摘要与已确认架构决策（D1–D5）

**115Deck** 是面向个人与家庭 NAS 自托管的 **115 网盘统一增值工作台**，围绕「公开开源（`Apache-2.0`）+ 家庭 NAS 单容器轻量自部署 + 低风控原生传输 + 模块化 115 增值工作台」四大目标设计。以下五项核心决策已正式确立为工程基线：

| 序号 | 决策项 | 已确认基线结论 |
| --- | --- | --- |
| **D1** | 技术栈与许可证路线 | 锁定 **Go 1.24 + SQLite（WAL，无 CGO `modernc.org/sqlite`）+ React 19 / TypeScript** 单容器架构；全链路直接及传递依赖仅放行宽松开源许可（`Apache-2.0` / `MIT` / `BSD` / `ISC` 等），由 CI 强制门禁校验，杜绝任何 GPL/AGPL 依赖及许可冲突风险。 |
| **D2** | 双模认证与传输基线 | `v0.1` MVP 首日同步落地 **115 OpenAPI**（用户自配 `AppID` + PKCE 扫码 + `refresh_token` 四重防作废锁控）与 **独立端扫码 Cookie**（`alipaymini` / `wechatmini` / `tv` / `qandroid`）全链路原生 SHA-1 秒传与阿里云 OSS SDK v2 分片续传，绝不硬编码第三方公共 `AppID`，不走 WebDAV 中转。 |
| **D3** | 三期演进路线 | 按 `v0.1`（单容器底座 + 双模认证守护 + 低风控单向同步 + 基础命名预检 + 飞书/Webhook 告警 + 合规 WebUI）/ `v0.2`（零下载离线元数据比对、命名兼容治理与云端 SHA-1 查重）/ `v0.3`（SHA-1 校验断点下载、离线下载编排与同二进制 CLI/MCP）三期推进。 |
| **D4** | 前端规范基线 | 仓内锁定 [Frontend Standard](https://github.com/CosmoGao/frontend-standard) **`v1.0.0`** 固定副本（`docs/frontend-standard/`），使用低饱和石板蓝浅/深双主题与 `115Deck` 独立品牌配置（`web/project-brand.json`）。 |
| **D5** | 公开仓库与工程治理 | 公开仓库固定 `Apache-2.0` 许可与默认分支 `main`；严格执行公开仓净空审计、单元测试与单容器冷启动校验门禁。 |

---

## 一、产品定位与核心边界红线

**115Deck** 定位为面向个人与家庭 NAS 自托管的 **115 网盘统一增值工作台**，以单容器内网服务形态运行，兼顾「高频刚需的低风控大文件增量备份」与「围绕 115 元数据/SHA-1 能力衍生的盘库治理工具箱」。

### 不可妥协的架构红线

| 维度 | 硬性红线约束 | 架构保障机制 |
| --- | --- | --- |
| **开源合规** | 公开仓库固定 `Apache-2.0`，绝不引入 GPL/AGPL/LGPL/SSPL/EUPL 依赖，严禁拷贝上游未明确授权源码 | CI 依赖许可证白名单门禁（`scripts/check-licenses.sh`） |
| **公开净空** | 严禁提交私网 IP/内部域名、NAS 真实路径/隐私文件名、Cookie/Token/密钥/第三方公共 `AppID`、本机绝对路径 | CI 公开仓净空门禁（`scripts/check-hygiene.sh`）与测试夹具隔离 |
| **源盘零写入** | 本地同步源目录一律只读挂载（`:ro`），应用层绝不修改或删除源文件 | 同步模块零本地写/删调用；通过只读方式探测挂载态，可写时 UI 醒目告警 |
| **云端只增不删与只读审计** | 同步模块绝不删除、覆盖或静默重命名 115 已有文件；v0.2 盘库治理坚持云端只读审计，严禁暴露任何云端删除、移动、覆盖或重命名接口与按钮 | 数据库与代码层仅允许 `skip_and_record` 冲突策略；同名异 SHA-1 写入冲突队列待人工裁决；`internal/insights/storage` 不依赖 `CloudProvider` |
| **原生传输** | 源文件直看、不加密分块、**必须走 115 原生 SHA-1 秒传（含 `>= 1 MiB` 二次范围校验）+ 阿里云 OSS v2 分片续传**，不走 WebDAV 中转 | 协议层直连 115 上传初始化接口 + 自研统一流式哈希与 OSS v2 分片回调引擎 |
| **令牌与风控** | OpenAPI `refresh_token` 为一次性滚动令牌，绝不可并发刷新或丢失新值；严控调用频率避免触发 115 限流封控 | 单进程 `flock` + 账号级内存互斥锁 + SQLite 事务原子回写与应急文件双写；全局单账号限流与熔断退避 |

---

## 二、技术栈选型与协议解耦原则

### 2.1 技术栈基线（Go 1.24 + SQLite + React 19 / TS）

- **单二进制与零许可争议**：Go 1.24 静态构建（`CGO_ENABLED=0`）并内嵌 `web/dist` 前端静态资源，全链路依赖采用 `Apache-2.0` / `MIT` / `BSD` / `ISC` 宽松许可组件（如 `github.com/go-chi/chi/v5`、`modernc.org/sqlite`、`golang.org/x/crypto`、`github.com/robfig/cron/v3`、`filippo.io/nistec`、`alibabacloud-oss-go-sdk-v2` 等；协议层采用自研纯 Go 适配器，零外部 115 SDK 许可风险，且 v0.2 全程零新增第三方依赖）。
- **天然适配家庭 NAS**：容器镜像精简轻量、常驻内存低，流式 SHA-1 计算、字节区间校验与限速 OSS 分片上传具备极低 CPU/内存开销。
- **单进程令牌并发安全**：单二进制单进程配合进程级 `flock` 与账号级 `sync.Mutex`，从根本上杜绝多 worker 并发刷新导致一次性 `refresh_token` 作废。
- **同二进制入口**。无参数或 `serve` 启动服务端，CLI 与 `mcp` 经 HTTP 连接服务端，不另开数据库。

### 2.2 协议适配解耦策略

- 业务层与传输引擎**不直接耦合任何第三方 115 SDK**，所有 115 交互统一收口至内部抽象接口 `CloudProvider`（`internal/provider/`）。
- OpenAPI 通道与独立端 Cookie 通道分别作为独立适配器落地在 `internal/provider/openapi/` 与 `internal/provider/cookie/`；由于 115 开放平台存在阶段性维护波动，两条通道在 `v0.1` 均具备完整能力并由双模路由器按策略调度。
- 最关键的大文件单遍流式 SHA-1、二次区间哈希校验、阿里云 OSS SDK v2 自适应分片断点续传、STS 续签、`x-oss-callback` 严格校验与上行限速全部沉淀在自研传输引擎 `internal/transfer/` 中。

---

## 三、系统总体分层架构与扩展点设计

系统分为六层，通过编译期强类型接口 `DeckModule` 扩展功能，所有模块随同一个容器交付。

```mermaid
flowchart TB
    subgraph L1["1. 接入与表现层 (Access & UI)"]
        WebUI["WebUI (React 19 + TS + Frontend Standard / Go embed)"]
        REST["HTTP REST + SSE 实时事件流 (/api/v1)"]
        AuthWeb["内网轻量鉴权 (管理员 Session + v0.3 分级 API Key)"]
        AgentEntry["自动化入口 (v0.3 同二进制 CLI / MCP Server)"]
    end

    subgraph L2["2. 增值模块层 (DeckModule 可扩展能力)"]
        M1["M1 基础单向同步 (v0.1)"]
        M6["M6 通知告警引擎 (v0.1 基础 / v0.2 编排)"]
        M2["M2 离线树比对与命名预检 (v0.2)"]
        M3["M3 云端 SHA-1 查重与空间巡检 (v0.2)"]
        M4["M4 校验补全下载 (v0.3)"]
        M5["M5 离线下载与转存编排 (v0.3)"]
        FileOps["受控云端整理 (v0.4 默认关闭)"]
    end

    subgraph L3["3. 核心编排与风控引擎 (Core Engine)"]
        Scheduler["持久化任务调度器 (Cron / 手动 / 重启恢复)"]
        RiskGuard["全局单账号风控守卫 (令牌桶 + 随机抖动 + 熔断退避)"]
        Transfer["统一传输引擎 (流式 SHA-1 / 范围校验 / OSS v2 分片续传 / 上行限速)"]
    end

    subgraph L4["4. 双模认证与凭证守护层 (Auth Guardian)"]
        TokenLock["OpenAPI PKCE + refresh_token 单进程锁控与原子回写"]
        CookieQR["独立端扫码 Cookie 守护 (alipaymini / wechatmini / tv)"]
        Router["双模通道路由器 (OpenAPI 优先 / Cookie 兜底 / 能力探测)"]
        Vault["凭证加密库 (AES-256-GCM + Master Key)"]
    end

    subgraph L5["5. 协议适配层 (CloudProvider)"]
        OpenAPIAdapter["OpenAPI 适配器 (proapi / passportapi)"]
        CookieAdapter["Cookie 适配器 (qrcodeapi / webapi / uplb)"]
        OSSClient["阿里云 OSS SDK v2 (Apache-2.0)"]
    end

    subgraph L6["6. 本地数据与挂载边界 (Storage & Mounts)"]
        SQLite["SQLite WAL (/data/115deck.db + flock 单实例锁)"]
        SourceRO["本地同步源目录 (/sources/* 强制 :ro 只读挂载)"]
        DownloadRW["独立下载目录 (/downloads 显式启用)"]
    end

    WebUI --> REST
    AgentEntry --> L2
    REST --> AuthWeb --> L2
    L2 --> Scheduler
    L2 --> RiskGuard
    M1 --> Transfer
    M4 --> Transfer
    Scheduler --> SQLite
    RiskGuard --> Router
    Transfer --> Router
    Transfer --> OSSClient
    Router --> TokenLock
    Router --> CookieQR
    TokenLock --> Vault
    CookieQR --> Vault
    Vault --> SQLite
    Router --> OpenAPIAdapter
    Router --> CookieAdapter
    Transfer --> SourceRO
    M4 --> DownloadRW
```

### 增值模块扩展点（`DeckModule` 契约）

系统不引入高运维复杂度的动态 `.so` 或外部进程插件，而是在 Go 内部采用 **强类型模块注册契约**（`internal/module`）：
- `internal/modules/` 下的 `sync`、`notify`、`insights`、`download`、`offline` 和 `fileops` 实现统一接口。
  - `Meta() ModuleMeta` 声明模块 ID、名称、版本、启用状态，以及所需和提供的能力集。云端整理的 `cloud_fileops` 能力与部署开关 `fileops_enabled` 分开返回。
  - `RegisterRoutes(r chi.Router)`：挂载独立命名空间 `/api/v1/modules/<id>/*`。
- 前端按后端 `GET /api/v1/capabilities` 返回的已启用模块与能力清单动态渲染导航与功能入口，不出现空壳或死菜单。

---

## 四、核心子系统深度设计

### 4.1 双模认证与 `refresh_token` 单进程锁控守护

#### OpenAPI 一次性滚动 `refresh_token` 四重防作废机制

115 OpenAPI 的 `refresh_token` 刷新后旧令牌即刻失效，并发刷新或刷新成功未落盘将直接导致掉线。系统采用四重防护确保零丢失：

1. **进程级独占锁（`flock /data/115deck.lock`）**：服务启动时独占文件锁；若同一 `/data` 目录已有活跃实例，第二个实例立刻输出明确错误并以非零状态退出，彻底消除跨进程并发刷新。
2. **账号级内存互斥锁 + 令牌版本号（Double-Check）**：`TokenManager` 按 `account_id` 持有独立 `sync.Mutex` 与单调递增 `token_version`。触发刷新必须携带调用方持有的 `expectedVersion`；持锁后若库中 `token_version > expectedVersion`，直接返回最新 `access_token`，绝不重复提交旧 `refresh_token`。
3. **原子落盘 + 应急文件双写**：
   - 刷新前将 `refresh_status` 标为 `refreshing`；
   - 收到新 `(access_token, refresh_token, expires_at)` 后，在单个 SQLite `BEGIN IMMEDIATE` 事务内经 AES-256-GCM 加密写回并递增 `token_version`；
   - 同步原子双写密文至 `/data/auth_state.<account_id>.enc.tmp` → `fsync` → `rename` 至 `/data/auth_state.<account_id>.enc`；启动加载时自动比对 SQLite 与备份文件 `token_version`，取更高版本自愈回写。
4. **主动保活 + 防刷冷却**：后台守护协程在 `access_token` 剩余寿命 `< 20%` 且满足最小冷却窗口时静默续期；失败超阈值转入 `auth_expired`，暂停受影响任务并触发告警。
5. **AppID 合规边界**：系统严禁内置任何第三方公共 `AppID`。用户自行配置 `AppID`，服务端在内存中生成高熵 `code_verifier`（短 TTL，不落盘）与 `code_challenge = base64url(SHA256(code_verifier))`，完成 PKCE 扫码换票后立即擦除 `code_verifier`。

#### 独立端扫码 Cookie 守护与双模路由

- **独立端选择**：支持 `alipaymini`（默认推荐）、`wechatmini`、`tv`、`qandroid` 等独立登录端，避免与手机/浏览器主端互踢。
- **加密存储与低频探活**：Cookie 凭据经 AES-256-GCM 加密落盘至 `auth_credentials`；后台默认每 6 小时与任务前低频探活，失效即转 `auth_expired` 并发告警。
- **双模路由策略（账号级显式配置）**：
  - `openapi_only`：严格仅走 OpenAPI；
  - `cookie_only`：严格仅走独立端 Cookie；
  - `openapi_preferred`（默认推荐）：优先 OpenAPI；仅当用户显式开启 `allow_cookie_fallback=true` 且 OpenAPI 连续不可用，或执行 OpenAPI 暂不提供的只读能力（如 `v0.2` `export_dir`）时切至 Cookie，并对外透出实际使用通道与状态迁移，支持 OpenAPI 定期探测恢复。

```mermaid
stateDiagram-v2
    [*] --> Unconfigured : 首次启动
    Unconfigured --> ActiveOpenAPI : 配置 AppID 并完成 PKCE 扫码
    Unconfigured --> ActiveCookie : 完成独立端扫码或导入 Cookie

    ActiveOpenAPI --> RefreshingToken : 令牌临近过期或收到 401 (加互斥锁)
    RefreshingToken --> ActiveOpenAPI : 刷新成功并原子落盘
    RefreshingToken --> DegradedCookie : OpenAPI 暂停或失败 且 已开启 Cookie 兜底
    RefreshingToken --> AuthExpired : 刷新失败且无可用兜底 (发告警)

    ActiveCookie --> AuthExpired : 探活失败或 Cookie 过期 (发告警)
    DegradedCookie --> ActiveOpenAPI : OpenAPI 定时探测恢复
    DegradedCookie --> AuthExpired : Cookie 同时过期 (发告警)

    ActiveOpenAPI --> RiskPaused : 触发 405/429 限流或验证码熔断 (发告警)
    ActiveCookie --> RiskPaused : 触发风控熔断 (发告警)
    DegradedCookie --> RiskPaused : 触发风控熔断 (发告警)

    RiskPaused --> ActiveOpenAPI : 退避期满或人工解除恢复
    RiskPaused --> ActiveCookie : 退避期满或人工解除恢复
    AuthExpired --> ActiveOpenAPI : 重新 PKCE 扫码授权
    AuthExpired --> ActiveCookie : 重新独立端扫码续期
```

---

### 4.2 协议适配层与原生 SHA-1 秒传 / OSS 分片续传管线

#### OpenAPI vs Cookie 通道能力矩阵

| 原子能力 | OpenAPI 通道 | 独立端 Cookie 通道 | 应用阶段 |
| --- | --- | --- | --- |
| 用户信息与空间配额查询 | 支持 | 支持 | v0.1 |
| 分页列目录与获取文件 SHA-1 | 支持 | 支持 | v0.1 |
| 创建目录 | 支持 | 支持 | v0.1 |
| 上传初始化（秒传 + `>= 1 MiB` 二次区间 SHA-1 校验） | 支持（`/open/upload/init`） | 支持（`uplb/4.0/initupload.php`） | v0.1 |
| 获取上传 STS 凭证与断点续传凭证 | 支持（`/open/upload/get_token`、`/resume`） | 支持（初始化返回 OSS STS + Callback） | v0.1 |
| 目录树批量导出（`export_dir` 离线树快照） | 不支持（`Capabilities.ExportDir=false`） | 支持 `DirTreeExporter` 原生导出；因原生导出缺 SHA-1/体积且会在云端写临时 `.txt`，快照引擎默认走低风控持久化队列分页 BFS（云端零写入），显式 `export_dir` 缺元数据时自动回退（详见 `docs/protocol-spike-v0.2.md`） | v0.2（已落地） |
| 获取文件直链下载 URL | 支持（`/open/ufile/downurl`） | 支持（`proapi` M115 RSA/XOR 直链，兼容 `webapi`） | v0.3 |
| 离线下载任务提交与查询 | 支持（`/open/offline/*`） | 支持 `space` 签名与 `web/lixian` 提交和查询 | v0.3 |

#### 原生 SHA-1 秒传 + 二次范围校验 + OSS 分片续传流程

```mermaid
sequenceDiagram
    participant W as Sync Worker
    participant FS as 本地只读源 (:ro)
    participant DB as SQLite (索引与断点)
    participant G as 全局风控守卫
    participant API as 115 Provider (OpenAPI / Cookie)
    participant OSS as 阿里云 OSS (SDK v2)

    W->>DB: 查 local_file_index (rel_path + size + mtime_ns)
    alt 命中已同步缓存
        W-->>W: 跳过 (零磁盘哈希与零网络请求)
    else 新增或变更文件
        W->>G: 申请目录检查配额
        G->>API: 检查远端目标目录同名文件 (只读)
        alt 远端同名且 SHA-1 一致
            W->>DB: 标为 synced (跳过上传)
        else 远端同名但 SHA-1 不同
            W->>DB: 标为 conflict (绝不覆盖, 记录待人工裁决)
        else 远端不存在
            W->>FS: 单遍流式读取计算 preid (前 128KiB SHA-1) 与 fileid (全量 SHA-1)
            W->>G: 申请上传初始化配额 (含随机抖动)
            G->>API: UploadInit(name, size, target_cid, fileid, preid)
            alt 服务端要求二次范围校验 (返回 sign_key + sign_check 区间)
                W->>FS: io.SectionReader 精准读取指定字节区间计算 sign_val
                W->>G: 申请二次确认配额
                G->>API: UploadInit(..., sign_key, sign_val)
            end
            alt 秒传命中
                API-->>W: 返回 file_id / pick_code (0 字节上传)
                W->>DB: 更新 local_file_index=synced
            else 秒传未命中 (返回 OSS STS / Bucket / Object / Callback)
                W->>DB: 查 upload_checkpoints 是否存在未过期 upload_id
                W->>OSS: 按分片限速流式 UploadPart (每成功 1 片持久化 ETag)
                Note over W,OSS: 若 STS 过期自动调用续传凭证接口换签继续
                W->>OSS: CompleteMultipartUpload (携带原样 x-oss-callback 与 x-oss-callback-var)
                OSS-->>W: 校验 115 回调响应确认已入库网盘
                W->>DB: 清理 checkpoint 并更新 local_file_index=synced
            end
        end
    end
```

**关键工程防坑点**：
- **严格校验 `x-oss-callback`**：`PutObject` / `CompleteMultipartUpload` 原样透传 115 下发的 `x-oss-callback` 与 `x-oss-callback-var`（按 OSS 规范 Base64 编码），严格解析回调响应 JSON 校验 `state == true` 且含有效 `file_id`，杜绝「OSS 返回 200 但 115 丢文件」。
- **超大文件分片自适应**：默认分片 `10 MiB`；当文件体积超过 `80 GiB` 时自动计算 `ceil(file_size / 8000)` 并向上对齐至 `MiB` 整数倍，保证总分片数严格 `<= 10000`。
- **单遍哈希降低 NAS 硬盘抖动**：一次顺序读同时算出 `preid`（前 `128 KiB`）与 `fileid`（全量 SHA-1）并缓存至 `local_file_index`；仅在服务端要求 `sign_check` 时按字节闭区间精准读取。

---

### 4.3 基础同步、只读安全与全局低风控引擎

1. **默认排除规则**：
   - NAS 系统目录：`@Recycle`、`#recycle`、`.@__thumb`、`@eaDir`、`@Transcode`、`.Spotlight-V100`、`.Trashes`、`.fseventsd`、`System Volume Information`、`$RECYCLE.BIN`
   - 系统元数据与临时文件：`.DS_Store`、`Thumbs.db`、`desktop.ini`、`._*`、`*.tmp`、`*.part`、`*.crdownload`、`*.aria2`、`*.!qB`
   - 支持配置 `min_file_size_bytes` 体积门槛与单目录小文件密度预警。
2. **大文件优先排队策略**：待传队列按 `size DESC, rel_path ASC` 出队，确保核心大文件优先秒传/上传。
3. **全局单账号风控守卫**：
   - 默认并发 `concurrency = 1`（UI 超过 2 并发时显式风控警示）；
   - 默认间隔 `file_interval_ms = 2000` + `jitter_ms = 500`，全局单账号令牌桶默认 `<= 1 req/s`；
   - 流式上行限速器支持 `0`（不限）或按 `KB/s` 精确限速与热调整；
   - 遇到 HTTP 405 / 429 / 频率限制 / 验证码时全局熔断并按指数退避（`1m → 5m → 15m → 60m`），支持人工解除恢复并推送告警。
4. **命名兼容性基础预检**：上传前只读检测前导/尾随空格（含去空格撞名）、UTF-8 字节长度 `> 255`、非法控制字符（`0x00–0x1F`、`0x7F`），命中标 `naming_blocked` 并给出原因与修复建议。

---

### 4.4 SQLite 数据模型设计（WAL + 前向迁移）

采用无 CGO 的 `modernc.org/sqlite`，强制开启 `PRAGMA journal_mode = WAL`、`PRAGMA foreign_keys = ON`、`PRAGMA busy_timeout = 5000`、`PRAGMA synchronous = FULL`；数据库结构严格遵循编号前向迁移契约（`internal/db/migrations/001_init.sql` 起步，`v0.2` 新增无损前向迁移 `internal/db/migrations/002_insights.sql`，完整 v0.2 表结构与索引见 [`docs/design-v0.2.md`](design-v0.2.md)）。

```mermaid
erDiagram
    accounts ||--o{ auth_credentials : "holds (openapi / cookie)"
    accounts ||--o{ sync_jobs : "targets"
    accounts ||--o{ remote_tree_cache : "caches metadata"
    sync_jobs ||--o{ sync_runs : "executes"
    sync_jobs ||--o{ local_file_index : "tracks"
    local_file_index ||--o| upload_checkpoints : "resumes oss parts"

    accounts {
        text id PK
        text name
        text user_id_115
        text app_id
        text routing_mode
        int allow_cookie_fallback
        text status
        int space_total
        int space_used
    }

    auth_credentials {
        text id PK
        text account_id FK
        text auth_type
        text client_channel
        text encrypted_payload
        int token_version
        text access_expires_at
        text refresh_status
    }

    sync_jobs {
        text id PK
        text account_id FK
        text name
        text local_root
        text remote_cid
        text schedule_cron
        int concurrency
        int file_interval_ms
        int rate_limit_kbps
        text exclude_rules_json
        text conflict_policy
    }

    sync_runs {
        text id PK
        text job_id FK
        text trigger_type
        text auth_channel_used
        text status
        int uploaded_rapid
        int uploaded_oss
        int conflict_count
        int bytes_uploaded
    }

    local_file_index {
        text id PK
        text job_id FK
        text rel_path
        int size
        int mtime_ns
        text pre_sha1
        text full_sha1
        text sync_state
        text remote_file_id
        text conflict_reason
        text naming_issue
    }

    upload_checkpoints {
        text id PK
        text file_index_id FK
        text oss_upload_id
        text bucket
        text object_key
        int part_size
        text uploaded_parts_json
        text expires_at
    }

    remote_tree_cache {
        text id PK
        text account_id FK
        text file_id
        text parent_cid
        text name
        int is_dir
        int size
        text sha1
        text pick_code
    }
```

**关键索引与辅助表**：
- `auth_credentials`：`UNIQUE(account_id, auth_type)`，凭据载荷经 AES-256-GCM 加密存储。
- `local_file_index`：`UNIQUE(job_id, rel_path)` 支撑增量扫描 O(1) 匹配；`INDEX(job_id, sync_state, size DESC)` 支撑大文件优先出队；`INDEX(job_id, full_sha1)` 复用支撑 `v0.2` 离线 SHA-1 精检。
- `remote_tree_cache`：`INDEX(account_id, parent_cid, name)`、`INDEX(account_id, sha1)`、`INDEX(account_id, parent_cid)` 贯通 `v0.1` 冲突检查与 `v0.2` 离线比对/云端查重。
- 辅助基础表：`notification_channels`、`audit_events`、`admin_users`、`sessions`、`api_keys`（v0.3 启用）、`app_settings`、`schema_migrations`。

---

### v0.3 数据库扩展

`003_v03_tasks.sql` 在 `api_keys` 上增补索引，新建 `download_tasks`、`download_items`、`offline_tasks`。从 schema 1 或 2 启动时依次运行缺失迁移。回退时恢复原镜像、原主密钥与停服冷备份，详见[升级与回退指南](../README.zh-CN.md)。

### v0.4 数据库扩展

`004_v04_fileops.sql` 新增账号策略、密钥授权、计划、拟建目录和计划明细五张表及对应索引。即使云端整理关闭，首次升级也会迁移至 schema 4。既有密钥不获得新增权限。升级前须[停服冷备整个数据卷](../README.zh-CN.md#升级)。

### 4.5 WebUI 信息架构与 Frontend Standard 对齐

严格遵循仓内固定副本 `docs/frontend-standard/`（`Frontend Standard v1.0.0`）：
- **视觉与主题**：低饱和石板蓝浅/深双主题，`html[data-theme="light"|"dark"]` 为唯一主题真源；直接消费 `tokens.css` 语义变量（严禁 `hsl(var(...))`、严禁硬编码色值、严禁 `backdrop-blur` 玻璃拟态、严禁用统一 `opacity` 制造 `disabled`/`placeholder`）；使用 `web/project-brand.json` 独立定义 `115Deck` 品牌。
- **布局与交互**：固定左侧侧边栏 + 主内容区独立滚动（无双纵向滚动条），控件外轮廓使用 `--color-control-border`，图标统一 `24×24 / 1.75px` 线性风格；满足多视口与键盘无障碍验收。

| 一级导航 | 上线版本 | 核心内容与交互 |
| --- | --- | --- |
| **总览（Dashboard）** | `v0.1` | 双模连接状态卡、风控熔断状态条、SSE 实时速率与传输进度、秒传率与待处理冲突/命名异常快捷入口 |
| **同步备份（Sync）** | `v0.1` | 任务列表与新建/编辑抽屉（`:ro` 状态检测、115 目标目录选择器、Cron、并发/间隔/限速/排除规则）、批次历史与实时队列、冲突与命名异常面板（无覆盖远端操作） |
| **连接与凭证（Connections）** | `v0.1` | 115 账号管理、OpenAPI 自配 `AppID` + PKCE 扫码授权弹窗、独立端 Cookie 扫码弹窗与应急导入、双模路由与降级开关 |
| **通知与设置（Settings）** | `v0.1` | 飞书/通用 Webhook 渠道配置与测试发送、全局风控阈值、管理员密码与主题持久化、脱敏诊断日志导出，v0.3 增加 `/settings?tab=api-keys` 密钥管理与 CLI / MCP 接入示例 |
| **盘库与治理（Insights）** | `v0.2`（已落地） | 五大子视图：云端元数据快照（断点续扫与 SSE 实时进度）、本地 vs 云端离线树比对与脱敏 JSON/CSV 导出、115 命名深度体检与安全 POSIX 修复脚本预览/下载、云端 SHA-1 查重与目录/类型/冷热洞察、定时巡检计划与执行历史（详见 `docs/design-v0.2.md`） |
| **下载与离线（Tasks）** | `v0.3` | SHA-1 校验断点下载队列、115 离线下载编排及进度查询 |

---

### 4.6 家庭 NAS 单容器轻量部署设计

- **非 root 运行形态**：默认 `UID/GID 10001:10001` 运行，内置基于 `/api/v1/health` 的 `HEALTHCHECK`。
- **目录与挂载边界**：
  - `/data`（读写卷）：`115deck.db`（WAL）、`115deck.lock`、`.master.key`（权限 `0600`）、`auth_state.*.enc`。
  - `/sources/<name>`（强制推荐 `:ro` 只读挂载）：待同步源目录。
  - `/downloads`（可选独立读写卷）。设置 `DECK_DOWNLOAD_DIR=/downloads` 且确认挂载点独立、可写、隔离后才启用本地下载。宿主机和容器内均禁止与 `/data`、`/sources` 或已配置源目录重叠或嵌套。
- **网络安全与会话 Cookie**：默认绑定宿主机 `127.0.0.1:8115:8115` 经 HTTPS 反代访问（Session Cookie 默认 `HttpOnly + SameSite=Lax + Secure=true`）；仅纯局域网无 HTTPS 反代环境可显式开启 `DECK_ALLOW_INSECURE_HTTP=true`。
- **升级与冷备份**。数据库仅支持前向迁移。升级前停服冷备份整个 `/data` 目录（含隐藏文件和仍存在的 WAL/SHM 文件），妥善保存原 Compose 配置、镜像摘要和外部主密钥（如有）。回退时一并恢复旧镜像、配套冷备与原主密钥。

---

## 五、版本路线图与实施规划

### 5.1 各版本交付范围

| 版本 | 核心主题 | 交付范围 | 明确边界 |
| --- | --- | --- | --- |
| **v0.1（MVP）** | 稳固底座 + 低风控同步闭环 | Go+SQLite+React 单容器底座；双模认证守护；原生 SHA-1 秒传 + OSS v2 分片续传；单向只读同步、冲突记录与命名预检；飞书/Webhook 告警；合规 WebUI（**已落地发布 `v0.1.0`**） | 不做离线全量比对与查重；不做下载与离线任务；不做云端删改覆盖；不做 CLI/MCP；不做 WebDAV/FUSE |
| **v0.2（盘库治理）** | 零流量元数据审计与空间洞察 | `002_insights.sql` 无损前向迁移、`remote_tree_cache` 断点续扫快照、本地 vs 云端五分类离线比对与脱敏 JSON/CSV 导出、5 大类命名深度体检与默认 `--dry-run` POSIX 修复脚本、云端 SHA-1 查重与目录/类别/冷热洞察、Cron 定时巡检与脱敏通知、`Insights` WebUI 全功能页面（**已发布 `v0.2.0`，详见 [`docs/design-v0.2.md`](design-v0.2.md) 与 [`docs/protocol-spike-v0.2.md`](protocol-spike-v0.2.md)**） | 坚持云端只读审计与源盘 `:ro` 零写入，绝不删除/移动/覆盖云端文件；不进入 v0.3 范围 |
| **v0.3（双向与开放）** | 校验补全下载、离线编排与自动化 | `v0.3.0` 提供 SHA-1 校验断点下载（独立 `/downloads` 卷）、离线下载编排、同二进制 CLI / 分级 API Key / MCP Server、Tasks 及设置页面 | 不做公网 SaaS 多租户运营 |
| **v0.4（云端整理）** | 按计划管理选定文件 | 在 `/settings?tab=fileops` 配置账号策略，在 `/tasks?tab=fileops` 预览、确认和查看结果。REST、CLI 和 MCP 共用相同授权规则 | 默认关闭，回收单独授权并确认数量，还原仅限可核验的单项，禁止永久删除与清空回收站 |

### 5.2 MVP（v0.1）分阶段实施路径

| Stage | 里程碑 | 核心目标 |
| --- | --- | --- |
| **Stage 1** | **T1：工程骨架与安全底座** | Go 1.24 + SQLite WAL 迁移 + React 19/TS + Go `embed`、`docs/design.md`、`Frontend Standard v1.0.0` 固定副本、`flock`、AES-256-GCM 凭证库、管理员鉴权、`Dockerfile`/`compose.yaml`、许可证与净空 CI 门禁 |
| **Stage 2** | **T2：双模认证、协议层与风控守卫** | 协议 Spike 核验、`CloudProvider` 接口、OpenAPI PKCE + `refresh_token` 四重锁控、独立端 Cookie 适配器、双模路由与全局单账号风控守卫 |
| **Stage 2** | **T3：流式 SHA-1 与 OSS v2 传输引擎** | 单遍流式 `preid`+`fileid`、`sign_check` 区间哈希、`upload_checkpoints` 分片断点续传、STS 续签、上行限速与 `x-oss-callback` 严格校验 |
| **Stage 3** | **T4：同步调度引擎、告警与 API/SSE** | `:ro` 只读扫描、默认排除规则、大文件优先排队、同名冲突零覆盖、命名预检、Cron 与重启恢复、飞书/Webhook 脱敏告警、完整 REST API 与 SSE |
| **Stage 4** | **T5：MVP WebUI 全功能页面** | 严格遵循 `Frontend Standard v1.0.0` 的登录/总览/同步/连接/设置页面及多视口浅深双主题与键盘验收 |
| **Stage 4** | **T6：端到端联调、安全审计与部署文档** | 中英文 `README`、QNAP Portainer Compose 模板、`THIRD_PARTY_NOTICES.md`、`CHANGELOG.md`、公开仓净空审计与单容器冷启动冒烟验收 |

### 5.3 v0.2（盘库治理）已落地实施概要

v0.2 详细技术架构与协议核验结论分别归档于 [`docs/design-v0.2.md`](design-v0.2.md) 与 [`docs/protocol-spike-v0.2.md`](protocol-spike-v0.2.md)，核心交付分为 5 个阶段并已完整合入 `main`：

| 阶段 | 模块与交付物 | 关键落点 |
| --- | --- | --- |
| **协议与迁移底座** | `DirTreeExporter`、`002_insights.sql`、`CapInsights`、`insights_patrol` | 零新增第三方依赖；`001_init.sql` → `002_insights.sql` 无损前向升级；Cookie `export_dir` 解析与风控守卫联动 |
| **快照与离线比对** | `internal/insights/snapshot`、`internal/insights/compare` | `tree_snapshot_queue` O(1) 持久化断点续扫 + SSE 进度；本地 `:ro` vs 云端五分类离线比对 + 脱敏 JSON/CSV 导出 |
| **命名体检与空间洞察** | `internal/insights/naming`、`internal/insights/storage` | 5 大类命名深度体检 + 本地默认 `--dry-run` POSIX 修复脚本；纯离线 SHA-1 查重、目录 Top-N 下钻、7 大类别与 6 档冷热分布 |
| **模块装配与定时巡检** | `internal/modules/insights`、`/api/v1/modules/insights/*`、脱敏诊断扩展 | `insights` `DeckModule` 注册、Cron 定时五步巡检与重启自愈、飞书/Webhook 脱敏摘要告警、`docs/api.md` 契约 |
| **WebUI 与升级验收** | `web/src/pages/InsightsPage.tsx`、`web/src/components/insights/*`、`scripts/smoke-e2e.sh` | 遵循 `Frontend Standard v1.0.0` 的盘库与治理 5 子视图 + `v0.1 → v0.2` 数据库升级兼容单容器冒烟与全仓合规审计 |

---

### 5.4 v0.3 实现与验证

- 五个模块由 `/api/v1/capabilities` 统一发现。新增的 `download_url` 和 `offline_task` 表示协议能力，实际下载还要检查 `download_storage.enabled`。
- 离线编排仅在云端新增任务并查询进度，删除记录只影响本地。API Key 默认 `read`，显式 `operate` 才能触发任务。高敏管理保留给管理员会话，两种 MCP 传输共用工具级校验。
- 单容器冒烟用真实 001、002 SQL 生成旧库，迁移后及二次启动后检查旧行、密钥、只读源与完整性。回环模拟上游覆盖 Range 续传、SHA-1 和离线任务生命周期。

---

## 六、主要技术风险与缓解措施

| 风险项 | 影响等级 | 缓解与兜底机制 |
| --- | --- | --- |
| **115 OpenAPI 阶段性暂停或波动** | 高 | MVP 首日即完整落地独立端扫码 Cookie 通道与显式降级开关，业务不中断 |
| **Cookie 私有加密接口变更** | 中 | 协议细节隔离在 `internal/provider/cookie` 之后，与上传/调度/存储层彻底解耦 |
| **并发刷新导致 `refresh_token` 作废** | 高 | `flock` 单实例锁 + 内存互斥锁 + `token_version` Double-Check + SQLite 事务与 `.enc` 原子双写 |
| **大文件重复哈希导致 NAS 磁盘高负载** | 中 | `local_file_index` 缓存 `(rel_path, size, mtime_ns, full_sha1)` 增量跳过；单遍流式同时输出 `preid` 与 `fileid` |
| **触发 115 频率风控导致限流或封控** | 高 | 默认串行并发=1、单账号令牌桶+随机抖动、默认过滤 NAS 垃圾目录、大文件优先、异常指数退避熔断 |
| **数据库升级不可回退** | 中 | 编号前向迁移契约 + 文档明确停服冷备份 `/data` 标准步骤 |
