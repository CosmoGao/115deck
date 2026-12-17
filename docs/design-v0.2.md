# 115Deck v0.2（盘库治理）技术架构设计方案

> 状态：**v0.2 实施基线** · 开源协议：`Apache-2.0` · 承接总体架构基线 `docs/design.md`（D1–D5）

## 摘要与交付边界

**115Deck v0.2（盘库治理：零流量元数据审计与空间洞察）** 在 `v0.1` 单容器底座、双模认证守护、原生 SHA-1 秒传/OSS 分片同步与合规 WebUI 的基础上，面向个人与家庭 NAS 场景提供零下载流量的云端元数据快照、本地与云端离线树比对、115 命名兼容性深度体检（含安全 POSIX 修复脚本导出）、云端按 SHA-1 查重与目录/类型/冷热空间洞察，以及 Cron 定时巡检与脱敏摘要通知。

### 核心工程红线（不可妥协）

| 维度 | 硬性红线约束 | 保障机制 |
| --- | --- | --- |
| **云端只读审计** | v0.2 全程坚持云端只读审计，**严禁提供删除、移动、覆盖或静默重命名 115 云端文件的后端接口、协议方法或前端按钮** | `internal/provider` 不扩展任何云端写/删方法；`storage` 引擎不依赖 `CloudProvider`；REST API 与 WebUI 仅暴露只读查询与脱敏导出 |
| **源盘 `:ro` 零写入** | 本地离线比对与命名深度体检一律按 `:ro` 只读挂载假设设计，严禁向本地源目录创建、修改、重命名或删除任何文件 | 仅通过 `/proc/self/mountinfo` 探测挂载态；仅使用只读 `os.ReadDir`/`os.Stat`；修复脚本仅在用户宿主机人工核对后执行且默认 `--dry-run` |
| **零新增外部依赖** | v0.2 后端与前端计划**零新增 Go / npm 运行时依赖**，100% 沿用既有 D1 宽松白名单依赖 | 全部新引擎复用 Go 标准库与既有 `modernc.org/sqlite`、`robfig/cron/v3`、`chi/v5`、`React 19`/`Tailwind CSS v4`，由 `scripts/check-licenses.sh` 强门禁校验 |
| **数据库无损前向升级** | **严禁修改既有 `001_init.sql`**；`v0.1` 存量 `/data/115deck.db` 自动平滑迁移至 `v0.2`（`schema_version = 2`），存量数据零丢失 | `002_insights.sql` 仅执行向后兼容的 `ALTER TABLE ... ADD COLUMN ... DEFAULT ''` 与新建 v0.2 表，配套真实 `001 → 002` 前向迁移单测与容器冒烟 |
| **脱敏与公开仓净空** | 离线比对导出报告、修复脚本、巡检告警通知与脱敏诊断包**严禁泄露宿主机 `local_root` 绝对路径、隐私文件名或凭据** | 导出器剥离 `local_root`；修复脚本经 `--root` 参数传入；`notify` 仅发送白名单聚合统计指标；`scripts/check-hygiene.sh` 全绿 |
| **明确不做（非 v0.3）** | 本版本不做 SHA-1 校验补全下载（`/downloads`）、不做 115 离线下载/转存编排、不启用 CLI / MCP / 分级 API Key | 保持 `v0.2` 与 `v0.3` 边界清晰，避免范围蔓延 |

---

## 一、模块分层与 Go 包边界

v0.2 对外注册单一 **`DeckModule`（`id: "insights"`，名称「盘库与治理」，版本 `0.2.0`）**，声明提供能力 `insights`（`module.CapInsights`）与 `export_dir`（`module.CapExportDir`），挂载统一路由命名空间 `/api/v1/modules/insights/*`，对应 WebUI 新增一级导航 **盘库与治理（`/insights`）**。

后端内部拆分为 4 个零循环依赖的纯领域引擎子包（`internal/insights/{snapshot,compare,naming,storage}`）与 1 个薄模块装配层（`internal/modules/insights`），实现职责高内聚与并行实施零冲突：

```mermaid
flowchart TB
    subgraph UI["表现层 WebUI (Frontend Standard v1.0.0)"]
        Nav["一级导航: 盘库与治理 (/insights)"]
        Tabs["5 大子视图: 快照 / 离线比对 / 命名体检 / 查重空间 / 定时巡检"]
        Dash["总览盘库摘要卡 + 设置页巡检通知订阅"]
    end

    subgraph Mod["DeckModule 装配层 (internal/modules/insights)"]
        REST["REST API (/api/v1/modules/insights/*)"]
        Patrol["Cron 定时巡检编排器与重启自愈"]
    end

    subgraph Core["v0.2 四大核心领域引擎 (internal/insights/*)"]
        Snap["snapshot: 云端元数据快照引擎 (断点续扫 + SSE)"]
        Cmp["compare: 本地-云端零流量离线比对 + 脱敏导出"]
        Naming["naming: 命名深度体检 + 安全 POSIX 修复脚本"]
        Store["storage: SHA-1 查重 + 目录容量 Top-N + 类别/冷热"]
    end

    subgraph Base["既有复用底座 (v0.1 + v0.2 Stage 1 扩展)"]
        Prov["internal/provider (DirTreeExporter + Router + internal/risk)"]
        DB["SQLite WAL (001_init + 002_insights)"]
        SyncUtil["sync 只读工具 (CheckSourceMount / ExcludeMatcher) + transfer.HashFileSinglePass"]
        Notify["events.Bus + SSE + internal/modules/notify (insights_patrol 脱敏摘要)"]
    end

    UI --> REST
    REST --> Patrol
    REST --> Core
    Patrol --> Snap
    Patrol --> Cmp
    Patrol --> Naming
    Patrol --> Store
    Patrol --> Notify
    Snap --> Prov
    Snap --> DB
    Snap --> Notify
    Cmp --> DB
    Cmp --> SyncUtil
    Naming --> DB
    Naming --> SyncUtil
    Store --> DB
```

### 子包职责边界清单

| 包路径 | 职责范围 | 关键依赖与隔离约束 |
| --- | --- | --- |
| `internal/provider` | 保持 `CloudProvider` 100% 向后兼容，扩展可选接口 `DirTreeExporter`、`ErrUnsupportedCapability`、`Router` `Capabilities().ExportDir` 精准上报与风控守卫联动；OpenAPI / Cookie `ListDir` 单页限幅 `<= 1150` | 严禁新增任何云端写/删方法；Cookie `export_dir` 与纯 Go UTF-16LE/UTF-8 解析器零新增第三方依赖 |
| `internal/insights/snapshot` | 云端元数据快照刷新、`tree_snapshot_queue` O(1) 持久化断点续扫、子树孤儿清理、取消/风控暂停/重启自愈与 SSE 进度推送 | 通过最小接口 `AccountRuntime` 依赖 `CloudProvider` 与 `risk.Guard`，零文件下载流量 |
| `internal/insights/compare` | 本地 `:ro` 目录 vs `remote_tree_cache` 零流量离线比对、复用 `local_file_index` 按需 SHA-1 精检、五分类落库、分页筛选与脱敏 JSON/CSV 导出 | 零网络请求；仅复用 `syncmod.CheckSourceMount` / `NewExcludeMatcher` 与 `transfer.HashFileSinglePass` |
| `internal/insights/naming` | 本地 `:ro` 与云端快照双源 5 大类命名深度体检、安全修复建议生成与 POSIX Shell 修复脚本构建 | 源盘零写入；修复脚本仅限 `local` 体检导出且强制默认 `--dry-run` |
| `internal/insights/storage` | 基于 `remote_tree_cache` 的离线 SHA-1 查重分组、目录容量 Top-N 递归聚合与下钻、7 大类别与扩展名占比、6 档修改时间冷热分布 | 零网络请求；不依赖 `CloudProvider`，严守云端只读审计红线 |
| `internal/modules/insights` | `DeckModule` 注册、REST API 路由与 HTTP 错误码映射（`401`/`409`/`429`）、Cron 定时盘库巡检编排、服务启动自愈与优雅停机 | 复用既有 `github.com/robfig/cron/v3`；巡检摘要仅发送严格脱敏统计 |
| `internal/modules/notify` | 扩展 `insights_patrol` 告警订阅类型，消费 `insights.patrol_completed` / `insights.patrol_failed` 生成严格脱敏摘要 | 严禁泄露任何文件名、相对路径、`local_root` 绝对路径或凭据 |

---

## 二、协议适配与双策略云端元数据快照

协议前置 Spike 核验的完整端点、字段映射与限制分析归档于 `docs/protocol-spike-v0.2.md`。核心工程决策如下：

1. **可选接口 `DirTreeExporter` 与能力精准上报**：
   - `internal/provider` 新增可选接口 `DirTreeExporter`（`StartExportDir` / `PollExportDir`）与错误哨兵 `ErrUnsupportedCapability`；
   - OpenAPI 适配器固定声明 `Capabilities.ExportDir = false`；独立端 Cookie 适配器实现 `POST/GET webapi.115.com/files/export_dir` 及纯 Go `ParseExportDirText`（兼容 UTF-16LE/UTF-16BE/UTF-8 BOM 与无 BOM 文本）并声明 `Capabilities.ExportDir = true`；
   - `provider.Router.Capabilities()` 按路由策略精准计算 `ExportDir`：
     - `openapi_only` → 始终为 `false`（调用 `DirTreeExporter` 直接返回 `ErrUnsupportedCapability`）；
     - `cookie_only` → 已配置 Cookie 时为 `true`；
     - `openapi_preferred` → 仅当 `allow_cookie_fallback == true` 且已配置具备 `ExportDir` 能力的 Cookie 通道时为 `true`；在只读 `DirTreeExporter` 调用时仅当次定向路由至 Cookie，**绝不将常规 OpenAPI 路由永久降级为 `degraded_cookie`**；未开启兜底时返回 `ErrFallbackDisabled`。
   - 所有 `StartExportDir` / `PollExportDir` 调用前强制执行 `waitRiskQuota(ctx)`，遇 HTTP `405`/`429` 或验证码立即触发 `internal/risk` 全局单账号熔断。
2. **双策略快照模式（`mode: auto | export_dir | paged_bfs`）**：
   - 由于 115 原生 `export_dir` 导出文本缺少 `sha1`/`size`/`updated_at` 且会在云端写入临时 `.txt` 文件，`auto`（默认）模式采用低风控持久化队列分页 BFS（`paged_bfs`，默认 `page_size = 1000`，范围 `[50, 1150]`），实现云端 **100% 零写入、零删除** 且一次拉齐全部审计元数据；
   - 当显式请求 `mode = export_dir` 且账号具备 `ExportDir` 能力时优先探测 `DirTreeExporter`：若扩展实现返回含完整 `Entries`（带 `sha1`/`size`）的结构化数据则直接批量入库（`strategy_used = "export_dir"`）；若原生导出仅返回名称树或通道不支持则透明回退至 `paged_bfs` 并记录 `strategy_used = "export_dir_fallback_bfs"`。
3. **O(1) 持久化队列断点续扫与孤儿清理**：
   - 独立表 `tree_snapshot_queue` 以 `(snapshot_id, dir_cid)` 唯一键记录待扫目录、`dir_rel_path` 与 `next_offset`，避免将百万级目录状态写入单个大 JSON 反复序列化；
   - 每页在 `BEGIN IMMEDIATE` 事务内批量 UPSERT 至 `remote_tree_cache`（物化 `snapshot_id`、`rel_path`、规范大写 `sha1`），子目录以 `INSERT OR IGNORE` 入队防循环引用；
   - 取消（`cancelled`）、风控熔断（`paused_risk`）、认证失效（`failed`）或容器重启中断（`interrupted`）均保留未完成队列，调用 `Resume` 即可零重复续扫；
   - 整树扫描完成时执行被删除子目录遗留后代的孤儿清理，释放已完成快照队列，并经 `events.Bus` 节流推送 `insights.snapshot_progress` / `insights.snapshot_updated` SSE 事件。

---

## 三、SQLite `002_insights.sql` 前向无损数据模型

遵循编号前向迁移契约：**严禁修改 `internal/db/migrations/001_init.sql`**，新增 `internal/db/migrations/002_insights.sql` 完成无损扩展。v0.1 既有的 `sync/executor.go` 写入 `remote_tree_cache` 时显式指定列清单，新增带默认值的 `snapshot_id` 与 `rel_path` 列保持 100% 向后兼容。

```mermaid
erDiagram
    accounts ||--o{ tree_snapshots : "runs snapshots"
    tree_snapshots ||--o{ tree_snapshot_queue : "resumes bfs queue"
    accounts ||--o{ remote_tree_cache : "caches tree (+snapshot_id,+rel_path)"
    accounts ||--o{ compare_runs : "compares offline"
    tree_snapshots ||--o{ compare_runs : "baselines (optional)"
    sync_jobs ||--o{ compare_runs : "reuses index (optional)"
    compare_runs ||--o{ compare_items : "5-way diff items"
    accounts ||--o{ naming_audit_runs : "audits naming (optional)"
    naming_audit_runs ||--o{ naming_audit_items : "findings and proposals"
    accounts ||--o{ patrol_schedules : "schedules cron"
    patrol_schedules ||--o{ patrol_runs : "executes patrols"

    tree_snapshots {
        text id PK
        text account_id FK
        text root_cid
        text mode_requested
        text strategy_used
        text channel_used
        text status
        int page_size
        int dirs_scanned
        int files_scanned
        int total_bytes
        int pending_dirs
        int requests_made
    }

    tree_snapshot_queue {
        int id PK
        text snapshot_id FK
        text dir_cid
        text dir_rel_path
        int next_offset
        text state
    }

    compare_runs {
        text id PK
        text account_id FK
        text snapshot_id FK
        text sync_job_id FK
        text local_root
        text source_mount_status
        int source_writable_warning
        text remote_cid
        int verify_sha1
        text status
        int matched_count
        int local_only_count
        int remote_only_count
        int conflict_sha1_count
        int moved_or_renamed_count
    }

    compare_items {
        int id PK
        text run_id FK
        text category
        text rel_path
        text remote_path
        int local_size
        int remote_size
        text local_sha1
        text remote_sha1
    }

    naming_audit_runs {
        text id PK
        text source_type
        text account_id FK
        text local_root
        text source_mount_status
        text status
        int scanned_entries
        int issue_count
        int fixable_count
    }

    naming_audit_items {
        int id PK
        text run_id FK
        text rel_path
        text severity
        text rule_codes_json
        text proposed_rel_path
        int fixable
    }

    patrol_schedules {
        text id PK
        text account_id FK
        text name
        int enabled
        text schedule_cron
        text root_cid
        text snapshot_mode
        int run_compare
        int run_naming_audit
        int run_storage_insights
        int notify_on_complete
        int notify_only_on_issues
    }

    patrol_runs {
        text id PK
        text schedule_id FK
        text account_id FK
        text trigger_type
        text status
        int total_files
        int reclaimable_bytes
        int duplicate_groups
        int local_only_count
        int conflict_count
        int naming_issue_count
    }
```

### 核心表与索引设计要点

1. **`remote_tree_cache`（前向列扩展）**：
   - 新增列：`snapshot_id TEXT NOT NULL DEFAULT ''`、`rel_path TEXT NOT NULL DEFAULT ''`；
   - 新增索引：`idx_remote_tree_cache_account_snapshot(account_id, snapshot_id)`、`idx_remote_tree_cache_account_relpath(account_id, rel_path)`、`idx_remote_tree_cache_account_dir_size(account_id, is_dir, size DESC)`。
2. **`tree_snapshots` 与 `tree_snapshot_queue`**：
   - `mode_requested` CHECK `('auto','export_dir','paged_bfs')`；`strategy_used` CHECK `('export_dir','paged_bfs','export_dir_fallback_bfs')`；`page_size` CHECK `>= 50 AND <= 1150`；
   - `status` CHECK `('pending','running','paused','paused_risk','cancelled','completed','failed','interrupted')`；
   - `tree_snapshot_queue` 以 `UNIQUE(snapshot_id, dir_cid)` 防环去重，`idx_tree_snapshot_queue_next(snapshot_id, state, id ASC)` 实现 O(1) 队首出队。
3. **`compare_runs` 与 `compare_items`**：
   - `compare_runs` 落库 `source_mount_status`（`'ro'|'rw'|'unknown'`）、`source_writable_warning` 与五分类文件数/字节数统计；
   - `compare_items.category` CHECK `('matched','local_only','remote_only','conflict_sha1','moved_or_renamed')`，配套分类、路径与体积筛选索引。
4. **`naming_audit_runs` 与 `naming_audit_items`**：
   - `source_type` CHECK `('local','remote_snapshot')`；`severity` CHECK `('error','warning')`；保存 `rule_codes_json`、`reasons_json`、`proposed_name`、`proposed_rel_path` 与 `fixable`。
5. **`patrol_schedules` 与 `patrol_runs`**：
   - 保存 Cron 调度、联动模块开关（`run_compare` / `run_naming_audit` / `run_storage_insights`）、通知开关（`notify_on_complete` / `notify_only_on_issues`）与每次巡检的脱敏聚合统计及 `summary_json`。

---

## 四、本地 vs 云端零流量离线树比对算法

`internal/insights/compare` 全程零云端下载流量、零本地源盘写入：

1. **源盘只读探测与遍历**：
   - 调用 `syncmod.CheckSourceMount(localRoot)` 仅读取 `/proc/self/mountinfo` 判定挂载态并持久化 `source_mount_status` / `source_writable_warning`；
   - 应用 `syncmod.NewExcludeMatcher(excludeRules)` 过滤默认 NAS 系统垃圾目录与用户自定义规则；仅以 `os.ReadDir`/`os.Stat` 只读遍历普通文件（跳过符号链接与非普通文件）。
2. **云端离线树加载与路径回溯**：
   - 纯读取 SQLite `remote_tree_cache` 中 `(account_id, remote_cid)` 子树文件；若存在 v0.1 同步阶段写入、尚未物化 `rel_path` 的记录，自动沿 `parent_cid` 链回溯拼接相对 `remote_cid` 的标准 `/` 路径；
   - 内存中构建 `remoteByRelPath[relPath]`、`remoteBySHA1[upperSHA1]`（支持同内容多副本）与 `remoteSizes` 体积集合。
3. **零冗余按需 SHA-1 精检（`verify_sha1 = true`）**：
   - 优先命中 `local_file_index` 中同 `sync_job_id`（或同 `local_root`）且 `(size, mtime_ns)` 完全一致的缓存 `full_sha1`；
   - 未命中缓存时，仅当存在同相对路径远端项或云端存在同体积候选文件（可能命中 `moved_or_renamed`）时，才按需调用 `transfer.HashFileSinglePass` 单遍流式计算，大幅降低 NAS 机械盘 I/O 抖动。
4. **五分类精准输出**：
   - `matched`：同相对路径存在，且 `verify_sha1=true` 时 `local_sha1 == remote_sha1`（0 字节文件直接视为一致；`verify_sha1=false` 时 `local_size == remote_size`）；
   - `conflict_sha1`：同相对路径存在，但体积不等或 `local_sha1 != remote_sha1`；
   - `moved_or_renamed`：本地路径在云端同路径不存在，但非空 `local_sha1` 命中 `remoteBySHA1`，记录对应 `remote_path` 与 `remote_file_id`；
   - `local_only`：本地存在且既无同路径也未命中云端同 SHA-1（待备份）；
   - `remote_only`：云端存在且本地同路径不存在（若已被某 `moved_or_renamed` 项命中，在 `note` 中清晰标注关联关系）。
5. **脱敏报告导出**：
   - 支持分页/分类/关键词/最小体积筛选及 `JSON` / `CSV`（UTF-8 带表头 + CSV 公式注入前缀防护）报告导出；
   - 报告元数据**严格剔除宿主机绝对路径 `local_root`**，仅输出挂载态、云端展示路径、聚合统计与各条目相对路径/体积/SHA-1/分类。

---

## 五、115 命名兼容性深度体检与安全 POSIX 修复脚本

`internal/insights/naming` 深化 v0.1 基础命名预检，支持 `local`（`:ro` 本地目录）与 `remote_snapshot`（离线 `remote_tree_cache`）双源只读扫描，同时体检目录与文件自身，覆盖 5 大类规则：

| 规则类别 | 规则代码（`rule_code`） | 严重度 | 检测说明与修复建议策略 |
| --- | --- | --- | --- |
| **1. 首尾空格与撞名** | `leading_trailing_space` | `error` | 路径段含前导或尾随 ASCII 空格；建议去除首尾空格 |
| | `leading_trailing_space_collision` | `error` | 去除首尾空格后与同目录另一项同名；计算无碰撞后缀名或标记需人工确认 |
| **2. 超长与 8.3 短名风险** | `utf8_length_exceeded` | `error` | 单段 UTF-8 字节长度 `> 255`；按 UTF-8 rune 边界安全截断并保留扩展名 + 4 位短哈希后缀，避免截断多字节汉字 |
| | `short_name_8dot3_risk` | `warning` | 识别 SMB/FAT 历史 8.3 短名截断形态（如 `NAME~1.EXT`） |
| | `path_too_long` | `warning` | 全路径 UTF-8 总字节长度 `> 4096` |
| **3. 非法控制字符** | `illegal_control_char` | `error` | 含 `0x00–0x1F`（含 `\t`/`\r`/`\n`）或 `0x7F` 控制字符；建议移除或替换为空格/下划线 |
| **4. 跨平台非法与保留名** | `cross_platform_illegal_char` | `warning` | 含 Windows/SMB 非法字符 `< > : " \ | ? *`；建议替换为 `_` |
| | `trailing_dot` | `warning` | 名称以 `.` 结尾（非 `.`/`..`）；建议移除尾随点号 |
| | `windows_reserved_name` | `warning` | 去扩展名后的基名（忽略大小写）命中 `CON`/`PRN`/`AUX`/`NUL`/`COM1–COM9`/`LPT1–LPT9`；建议附加 `_safe` 后缀 |
| **5. 同目录大小写碰撞** | `case_insensitive_collision` | `warning` | 同父目录下存在 `strings.ToLower(a) == strings.ToLower(b)` 且 `a != b` 的多个项，提示跨平台挂载冲突风险 |

### 安全 POSIX Shell 修复脚本契约

仅限 `source_type == "local"` 且 `fixable == true` 的体检记录支持预览与导出 `.sh` 修复脚本（`remote_snapshot` 体检明确拒绝导出脚本，严守云端只读红线）：

1. 头部固定 `#!/bin/sh` 与 `set -eu`（兼容 BusyBox / Dash / Bash / macOS）；
2. **默认 `DRY_RUN=1` 预演模式**：未显式传入 `--apply` 时仅打印拟执行的重命名计划，不改动任何文件；
3. **不硬编码宿主机敏感路径**：由用户在宿主机执行时经 `--root <源目录>` 传入并校验目标为有效目录；
4. **严格 POSIX 单引号转义**：全部路径通过单引号转义函数包裹（将 `'` 替换为 `'\''`），免疫含空格、`$()`、反引号、双引号、`!` 或换行符的命令注入；
5. **路径深度倒序**：先重命名最深层子文件/子目录，再重命名父目录，避免嵌套违规目录重命名失败；
6. **逐条防覆盖与缺失保护**：执行前校验 `[ ! -e "$SRC" ]`（源缺失跳过）与 `[ -e "$DST" ]`（目标已存在绝不覆盖，记入冲突跳过计数），执行时使用 `mv -n -- "$SRC" "$DST"`，脚本结束汇总输出计划数、已执行数、冲突跳过数与源缺失数。

---

## 六、云端 SHA-1 查重与目录容量 / 类型 / 冷热洞察

`internal/insights/storage` 完全离线读取 SQLite `remote_tree_cache` 与 `tree_snapshots`（零网络请求、不依赖 `CloudProvider`），支持按 `account_id` + 可选 `root_cid`（默认 `"0"` 全盘）限定子树分析范围：

1. **空间与查重总览（`Overview`）**：返回基准快照元信息（`snapshot_id`、`snapshot_finished_at`、`strategy_used`、`channel_used`）、范围内 `total_files`、`total_dirs`、`total_bytes`、`duplicate_groups`、`duplicate_files`、`reclaimable_bytes`（可回收冗余字节 = `SUM((copy_count - 1) * file_size)`）。
2. **按 SHA-1 重复文件分组（`ListDuplicates`）**：仅统计 `is_dir = 0 AND sha1 != '' AND size >= min_size`（默认 `min_size = 1` 排除 0 字节空文件）且 `copy_count >= 2` 的分组，支持关键词过滤与分页，按 `reclaimable_bytes DESC, copy_count DESC, sha1 ASC` 排序，每组返回全部副本路径与 `pick_code`。
3. **目录容量 Top-N 层级聚合（`TopDirs`）**：自底向上递归统计每个目录的 `total_bytes`（子树总字节）、`direct_bytes`（直属文件字节）、`file_count`、`dir_count` 与 `share_ratio`，支持 `parent_cid` 逐层下钻、`max_depth`（`1..5`）与 `limit`（`<= 100`）。
4. **文件类别与扩展名占比（`TypeBreakdown`）**：内置 7 大确定性类别映射——`video`、`audio`、`image`、`archive`、`document`、`disk_image`、`other`，输出类别汇总与 Top-N 扩展名容量占比。
5. **修改时间冷热分布（`TemperatureBreakdown`）**：按 `remote_updated_at` 相对参考时间划入 6 档有序冷热桶——`hot_30d`（`<= 30 天`）、`warm_90d`（`30–90 天`）、`cool_1y`（`90–365 天`）、`cold_3y`（`1–3 年`）、`archive_3y_plus`（`> 3 年`）与 `unknown`（缺失或无效时间）。

---

## 七、定时盘库巡检编排与严格脱敏通知

- **Cron 巡检编排（`internal/modules/insights/patrol.go`）**：复用既有 `github.com/robfig/cron/v3`（5 字段 + Descriptor），支持计划 CRUD 与热重载、同计划防并发冲突（`409`），按序编排「云端快照 → 可选离线比对 → 可选命名深度体检 → 可选空间查重汇总 → 脱敏通知」；服务启动时串行恢复遗留 `running`/`pending` 任务为 `interrupted`（保留快照断点队列），停机时优雅收敛。
- **通知扩展（`internal/modules/notify`）**：
  - 新增订阅事件类型 `insights_patrol`（`EventInsightsPatrol`），消费事件总线 `insights.patrol_completed`（`BusEventInsightsPatrolCompleted`）与 `insights.patrol_failed`（`BusEventInsightsPatrolFailed`）；
  - 告警载荷采用**严格白名单汇总字段**：仅包含巡检计划名、账号 ID、执行批次 ID、巡检状态、总文件数、可回收冗余字节与人类可读容量、重复组数、本地独有数、同名冲突数、命名异常数及经 `redact.SanitizeHostPaths` 脱敏后的错误摘要，**严禁泄露任何隐私文件名、相对路径、`local_root` 绝对路径或凭据**。
- **脱敏诊断导出扩展**：将 `compare_runs.local_root`、`naming_audit_runs.local_root`、`patrol_schedules.local_root` 全部纳入诊断包敏感字面量擦除清单，并附带脱敏后的最近快照与巡检状态摘要。

---

## 八、REST API、SSE 事件流与 WebUI 信息架构

### 8.1 REST API 契约概览（`/api/v1/modules/insights/*`）

全部受管理员 Session 鉴权保护（未登录返回 `401`；上游 115 认证失效统一返回 `409` `upstream_auth_expired`；风控熔断或限流返回 `429`；并发冲突返回 `409`）：

- **总览**：`GET /summary?account_id=`
- **云端快照**：`GET /snapshots`、`POST /snapshots`（`202`）、`GET /snapshots/{id}`、`POST /snapshots/{id}/resume`（`202`）、`POST /snapshots/{id}/cancel`
- **离线比对**：`GET /compares`、`POST /compares`（`202`）、`GET /compares/{id}`、`GET /compares/{id}/items`、`GET /compares/{id}/export?format=json|csv&category=`、`POST /compares/{id}/cancel`
- **命名体检**：`GET /naming/audits`、`POST /naming/audits`（`202`）、`GET /naming/audits/{id}`、`GET /naming/audits/{id}/items`、`GET /naming/audits/{id}/fix-script`（`?preview=1` JSON 预览；默认 `.sh` 附件下载，仅限 `local`）
- **查重与空间（纯只读）**：`GET /storage/overview`、`GET /storage/duplicates`、`GET /storage/top-dirs`、`GET /storage/types`、`GET /storage/temperature`
- **定时巡检**：`GET /patrols`、`POST /patrols`（`201`）、`GET /patrols/{id}`、`PUT /patrols/{id}`、`PATCH /patrols/{id}`、`DELETE /patrols/{id}`、`POST /patrols/{id}/run`（`202`）、`GET /patrols/runs`

### 8.2 SSE 新增实时事件

`insights.snapshot_progress`、`insights.snapshot_updated`、`insights.compare_updated`、`insights.naming_updated`、`insights.patrol_updated`、`insights.patrol_completed`、`insights.patrol_failed`。

### 8.3 WebUI「盘库与治理（Insights）」信息架构

严格遵循仓内固定副本 `docs/frontend-standard/`（`Frontend Standard v1.0.0`），零新增 npm 运行时依赖：

- 基于 `GET /api/v1/capabilities` 动态发现 `insights` 模块并在侧边导航插入一级入口 **盘库与治理（`/insights`）**；
- 顶部提供账号选择器（展示当前路由通道与 `export_dir` 能力徽标）与只读安全声明，下方通过 `?tab=snapshots|compare|naming|storage|patrols` 切换 5 大子视图：
  1. **云端快照**：发起抽屉、SSE 实时进度条与取消/断点续扫操作；
  2. **离线比对**：关联同步任务或 `:ro` 本地路径探测、五分类汇总卡一键筛选、明细分页表与脱敏 JSON/CSV 导出；
  3. **命名体检**：本地 `:ro` 与云端快照双源体检、严重度/规则筛选、仅限本地体检的修复脚本只读预览与 `.sh` 下载弹窗；
  4. **查重与空间**：醒目云端只读审计横幅（严禁云端删改按钮）、SHA-1 重复分组展开副本列表、目录容量 Top-N 逐层下钻、7 类文件占比与 6 档冷热分布原生语义进度条；
  5. **定时巡检**：Cron 计划抽屉、手动触发与脱敏巡检历史表。
- 总览页（`/dashboard`）新增「盘库与空间洞察」快捷摘要卡；设置页（`/settings`）通知渠道表单支持勾选 `insights_patrol`。

---

## 九、主要技术风险与分阶段实施路径

### 9.1 技术风险与缓解策略

| 风险项 | 影响 | 缓解策略 |
| --- | --- | --- |
| 115 原生 `export_dir` 缺少 SHA-1/体积且在云端写入临时导出文件 | 高 | 在 `docs/protocol-spike-v0.2.md` 固化核验结论；协议层支持 `DirTreeExporter` 探测，快照引擎默认 `paged_bfs` 零云端写入采集全量元数据，显式 `export_dir` 缺元数据时透明回退并上报 `strategy_used` |
| 海量云端目录遍历触发 115 频控或中断重跑 | 高 | 默认 `page_size=1000` 压低请求次数；全部请求强经 `internal/risk` 守卫；`tree_snapshot_queue` 表提供 O(1) 持久化断点续扫 |
| 本地大文件离线比对重复计算 SHA-1 拖慢 NAS 机械盘 | 中 | 优先命中 `local_file_index` 的 `(size, mtime_ns, full_sha1)` 缓存，仅在存在同路径或同体积远端候选时按需单遍流式哈希 |
| 修复脚本遇到空格/引号/`$()`/嵌套违规目录引发误操作 | 高 | 强制默认 `DRY_RUN=1` 预演、POSIX 单引号转义、路径深度倒序、每条防覆盖冲突跳过（`mv -n --`），单测中经 `/bin/sh` 实跑验证 |
| 注册新模块导致 E2E 冒烟能力断言漂移 | 中 | 将模块注册、API 集成测试与冒烟模块清单更新安排在同一实施阶段，保持每个 PR 的 CI 全绿 |

### 9.2 分阶段实施路径（Stage 1–5）

| Stage | 里程碑 | 核心产出 |
| --- | --- | --- |
| **Stage 1** | **T1：架构与协议 Spike、目录树协议扩展与 002 迁移** | `docs/design-v0.2.md`、`docs/protocol-spike-v0.2.md`、`internal/provider`（`DirTreeExporter`、Cookie `export_dir` + 解析器、分页限幅、`Router` 能力精准上报与风控联动）、`002_insights.sql` 与 `001 → 002` 无损迁移测试、`CapInsights`、`notify` `insights_patrol` 脱敏订阅 |
| **Stage 2** | **T2：云端快照引擎与离线比对引擎** | `internal/insights/snapshot`（断点续扫/孤儿清理/SSE）、`internal/insights/compare`（五分类离线比对与脱敏 JSON/CSV 导出） |
| **Stage 2** | **T3：命名深度体检与查重空间洞察引擎** | `internal/insights/naming`（5 大类规则与安全 POSIX 修复脚本）、`internal/insights/storage`（SHA-1 查重、目录 Top-N、类别占比、冷热分布） |
| **Stage 3** | **T4：盘库治理 DeckModule、定时巡检与 REST/SSE API** | `internal/modules/insights`、主程序注册与自愈、脱敏诊断扩展、API 端到端集成测试、`docs/api.md` 更新 |
| **Stage 4** | **T5：WebUI「盘库与治理」全功能页面** | 遵循 `Frontend Standard v1.0.0` 的 `/insights` 五大子视图、SSE 进度、总览摘要卡与设置页通知订阅 |
| **Stage 5** | **T6：v0.1→v0.2 升级兼容冒烟、联调与全量文档审计** | `v0.1 → v0.2` 数据库升级容器冒烟、完整 E2E、全量中英文文档/`CHANGELOG`/`THIRD_PARTY_NOTICES` 同步与安全合规审计 |
