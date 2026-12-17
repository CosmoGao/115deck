# 115Deck v0.2 目录树快照协议 Spike 核验报告

> 状态：**已完成核验（v0.2 盘库治理基线）** · 许可证边界：全链路仅允许 D1 宽松白名单（`Apache-2.0` / `MIT` / `BSD-2-Clause` / `BSD-3-Clause` / `ISC` 及公共领域许可） · 依赖增量：**零新增第三方依赖**

## 1. 核验背景与目标

115Deck v0.2（盘库治理）需要在**零文件下载流量**、**云端只读零删除/零写入**与**低风控**三大前提下，将用户 115 云端目录树元数据持久化至本地 SQLite `remote_tree_cache`，以离线支撑本地-云端 SHA-1 比对、命名兼容性体检、云端 SHA-1 查重及目录容量/冷热洞察。

本报告在实现快照引擎之前，对 115 开放平台（OpenAPI）与独立端 Cookie 两条通道的目录树采集与导出协议进行前置 Spike 核验，重点明确四项工程结论：

1. OpenAPI 通道分页列目录的完整元数据字段、单页条数上限及 `export_dir` 支持现状；
2. 独立端 Cookie 通道分页列目录与原生 `export_dir` 异步导出机制的协议细节、导出产物格式及两项客观限制；
3. 兼顾协议能力扩展、完整 SHA-1/体积审计元数据与云端零写入红线的双策略工程架构与路由语义；
4. 本阶段依赖与许可证合规审计结论。

---

## 2. OpenAPI 通道核验（`proapi.115.com`）

### 2.1 分页列目录端点与参数上限

- **端点**：`GET https://proapi.115.com/open/ufile/files`
- **认证**：`Authorization: Bearer <access_token>`（经 `internal/auth.TokenManager` 单进程受控读取与 401 单次刷新）
- **关键查询参数**：
  - `cid`：目标父目录 ID（根目录为 `"0"`）
  - `offset`：分页偏移量（`>= 0`）
  - `limit`：单页最大返回条数，**115 开放平台硬上限为 `1150`**；超限请求可能被上游拒绝或截断，因此 `internal/provider/openapi.Client.ListDir` 必须在客户端侧对 `limit > 1150` 自动夹逼至 `1150`（`provider.MaxListDirLimit`）
  - `show_dir=1`：包含子目录项
  - `cur=1`：仅返回当前目录直属子节点，避免意外跨层级展开

### 2.2 返回元数据字段核验

| 字段 | 类型（兼容形态） | 业务语义 | 映射至 `provider.DirEntry` |
| --- | --- | --- | --- |
| `fid` | string / int | 文件或子目录唯一 ID | `FileID` |
| `pid` | string / int | 父目录 ID | `ParentCID` |
| `fc` | string / int | `"0"` 表示目录，`"1"` 表示文件 | `IsDir = (fc == "0")` |
| `fn` | string | 文件或目录名称 | `Name` |
| `fs` | int64 / string | 文件体积（字节），目录为 `0` | `Size` |
| `sha1` | string | 40 位十六进制文件全量 SHA-1（目录为空） | `SHA1`（规范为大写） |
| `pc` | string | 115 PickCode 标识 | `PickCode` |
| `upt` / `uet` | int64 / string | 文件更新/修改时间（Unix 秒） | `UpdatedAt`（优先 `upt`，兜底 `uet`） |
| `count` / `offset` / `limit` | int64 | 目录总条目数与分页元信息 | `Total` / `Offset` / `Limit` / `HasMore` |

### 2.3 OpenAPI `export_dir` 支持结论

- 115 开放平台（`proapi.115.com/open/*`）当前**不提供**原生目录树导出（`export_dir`）接口。
- 因此 `internal/provider/openapi.Client` 固定声明 **`Capabilities().ExportDir = false`**，且不实现 `provider.DirTreeExporter` 接口。

---

## 3. 独立端 Cookie 通道核验（`webapi.115.com`）

### 3.1 分页列目录（严格零云端写入/删除）

- **端点**：`GET https://webapi.115.com/files`
- **关键查询参数**：`format=json&aid=1&cid=<cid>&show_dir=1&fc_mix=0&o=user_ptime&asc=0&offset=<off>&limit=<lim>`
  - `limit` 单页上限同样为 **`1150`**，`internal/provider/cookie.Client.ListDir` 对超限值自动夹逼至 `1150`；
  - `show_dir=1` 与 `fc_mix=0` 确保目录与文件按稳定分页结构返回，且全程为纯只读查询（**严格零云端写入/删除**）。
- **返回元数据字段核验**：
  - 文件项：`fid` 非空（文件 ID）、`cid`（父目录 ID）、`n`（名称）、`s`（体积字节）、`sha`（SHA-1，规范大写）、`pc`（PickCode）、`te`/`t`（修改时间 Unix 秒）；
  - 目录项：`fid` 为空、`cid`（该子目录自身 ID）、`pid`（父目录 ID）、`n`（名称）、`pc`（PickCode）、`te`/`t`（时间）。
- **错误码映射一致性**：统一复用既有 `mapCookieHTTPStatus` 与 `mapCookieBusinessError`，严格保留 HTTP `405`/`429`（`ErrRateLimited`）、业务码 `911`（`ErrCaptchaRequired`）与 HTTP `401` / 业务码 `99` / `990001` / `40101017`（`ErrAuthExpired`）语义。

### 3.2 异步目录树导出机制（`export_dir`）核验

| 步骤 | 端点与方法 | 请求参数 | 响应结构与状态语义 |
| --- | --- | --- | --- |
| **1. 提交导出任务** | `POST https://webapi.115.com/files/export_dir` | 表单 `file_ids=<root_cid>`、`target=U_1_<target_cid>`、可选 `layer_limit=<N>` | 返回 `{"state": true, "data": {"export_id": "<id>"}}`（兼容字符串或整型 `export_id`） |
| **2. 轮询导出状态** | `GET https://webapi.115.com/files/export_dir?export_id=<id>` | 查询参数 `export_id` | 进行中时 `data` 常返回空数组 `[]`、空对象 `{}` 或 `null`（`Completed: false`）；完成后返回 `data: {"export_id", "file_id", "file_name", "pick_code"}`（`Completed: true`） |
| **3. 导出产物文本格式** | 云端生成的 `.txt` 目录树文件 | UTF-16LE（带 `0xFF 0xFE` BOM），以 `|——` / `|—` 与 `|  ` 层级缩进表示父子目录关系 | 纯文本层级树，兼容 UTF-16LE BOM、UTF-16BE BOM、UTF-8 BOM 与无 BOM 文本及 `|—` / `|- ` 缩进格式 |

### 3.3 原生 `export_dir` 的两项客观限制（如实评估）

经过协议核验，115 原生 `export_dir` 存在两项不可回避的客观限制：

1. **元数据不完整，无法单独支撑 v0.2 核心治理场景**：
   - 导出的目录树纯文本仅包含层级文件名/目录名，**不包含 `sha1`、`size`（文件体积）、`mtime`/`updated_at`（修改时间）、`file_id` 与 `pick_code`**，且 115 服务端导出时通常会**跳过空目录**；
   - 因此仅靠原生导出文本无法完成本地 vs 云端 SHA-1 精检比对、云端按 SHA-1 查重分组、目录容量 Top-N 聚合以及按修改时间划分的冷热分布统计。
2. **存在云端写入副作用，与云端只读审计红线冲突**：
   - 触发 `POST /files/export_dir` 会在用户 115 云端 `target` 目录下**实际写入一份临时导出 `.txt` 文件**；
   - 其他第三方工具通常在下载解析后调用删除接口清理该临时文件，但 115Deck v0.2 恪守**云端零删除/零写入红线**——绝不实现或调用任何云端删除、移动、覆盖或重命名接口，也绝不在默认路径下向用户网盘静默制造垃圾文件。

---

## 4. 双策略工程决策与协议路由契约

基于上述核验结论，115Deck v0.2 采用「**协议层完整支持能力探测 + 快照引擎双策略与安全回退**」的务实设计：

### 4.1 `internal/provider` 协议层设计

1. **零破坏向后兼容**：保持 `CloudProvider` 现有 6 个方法签名 100% 不变；新增可选扩展接口：
   ```go
   type DirTreeExporter interface {
       StartExportDir(ctx context.Context, req ExportDirRequest) (*ExportDirTask, error)
       PollExportDir(ctx context.Context, exportID string) (*ExportDirStatus, error)
   }
   ```
   同时新增 `ErrUnsupportedCapability` 与 `IsUnsupportedCapability(err)`，以及 `ExportDirRequest`、`ExportDirTask`、`ExportDirStatus`（支持可选结构化 `Entries []DirEntry` 供扩展实现或测试夹具直通）和 `ExportedTreeNode`。
   **协议层红线**：严禁在 `internal/provider` 新增任何云端删除、移动、覆盖或重命名方法。
2. **纯 Go Cookie 适配器与文本解析器**：
   - `internal/provider/cookie/export_dir.go` 实现 `StartExportDir`、`PollExportDir` 及纯 Go `ParseExportDirText(raw []byte) ([]provider.ExportedTreeNode, error)`；
   - `ParseExportDirText` 基于 Go 标准库 `encoding/binary` 与 `unicode/utf16` 实现，自动识别 UTF-16LE BOM、UTF-16BE BOM、UTF-8 BOM 及无 BOM UTF-8，通过标记列宽栈精准解析 `|——` / `|—` / `|- ` / `├─` / `└─` 多层级缩进与多字节中文路径，边界安全零 panic。
3. **双模 `Router` 能力矩阵与定向路由**：

| 账号 `routing_mode` | `allow_cookie_fallback` | Cookie 凭据 | `Router.Capabilities().ExportDir` | `Router.StartExportDir` / `PollExportDir` 行为 |
| --- | --- | --- | --- | --- |
| `openapi_only` | 任意 | 任意 | **`false`** | 直接返回 `ErrUnsupportedCapability`（绝不触碰 Cookie） |
| `cookie_only` | 任意 | 已配置 | **`true`** | 经 `internal/risk` 守卫调用 Cookie `DirTreeExporter` |
| `cookie_only` | 任意 | 未配置 | **`false`** | 返回 `ErrChannelNotConfigured` |
| `openapi_preferred` | `false` | 任意 | **`false`** | 返回 `ErrFallbackDisabled`（严禁越权调用 Cookie） |
| `openapi_preferred` | `true` | 未配置 | **`false`** | 返回 `ErrUnsupportedCapability` |
| `openapi_preferred` | `true` | 已配置 | **`true`** | 经 `internal/risk` 守卫**仅当次只读能力定向路由至 Cookie**，不将常规 OpenAPI 状态永久降级为 `degraded_cookie` |

   所有 `StartExportDir` / `PollExportDir` 调用前均强制执行 `waitRiskQuota(ctx)`；若遭遇 HTTP `405`/`429` 或验证码风控，立即触发 `handleRiskIfNeeded(err)` 进入全局单账号熔断（`StatusRiskPaused`），绝不绕过 `internal/risk`。

### 4.2 快照引擎采集策略决策（`mode: auto | export_dir | paged_bfs`）

| 用户请求 `mode` | 实际执行路径 | `strategy_used` 上报值 | 云端写入副作用 | 完整 SHA-1 / 体积 / 时间 |
| --- | --- | --- | --- | --- |
| `auto`（默认推荐） | 直接走低风控持久化队列分页 BFS（`page_size=1000`，支持 O(1) 断点续扫） | `paged_bfs` | **零写入、零删除** | **完整** |
| `paged_bfs` | 显式走低风控持久化队列分页 BFS | `paged_bfs` | **零写入、零删除** | **完整** |
| `export_dir`（具备完整结构化 `Entries`） | 探测 `DirTreeExporter` 成功且返回完整元数据条目，直接批量入库 | `export_dir` | 视底层实现而定 | **完整** |
| `export_dir`（原生仅返回名称树或通道不支持） | 探测 `DirTreeExporter` 缺 `sha1`/`size` 或遇 `ErrUnsupportedCapability`/`ErrFallbackDisabled`，透明回退至分页 BFS | `export_dir_fallback_bfs` | 回退路径零写入 | **完整** |

---

## 5. 依赖与许可证合规审计结论

| 审计维度 | 核验结果 | 说明 |
| --- | --- | --- |
| **新增 Go 第三方依赖** | **0 个** | 全部扩展能力（`DirTreeExporter`、`export_dir` HTTP 适配、UTF-16LE/UTF-16BE/UTF-8 目录树解析、SQLite `002_insights.sql` 迁移、`notify` 脱敏巡检订阅）均基于 Go 1.24 标准库与既有依赖完成 |
| **新增 npm 运行时依赖** | **0 个** | WebUI 保持现有 React 19 + TypeScript + Vite + Tailwind CSS v4 精简基线 |
| **D1 宽松白名单合规性** | **100% 通过** | 零 `GPL` / `AGPL` / `LGPL` / `SSPL` / `EUPL` / `NOASSERTION` 依赖；不引入 `p115client` 或含自定义附加条款的第三方驱动；`scripts/check-licenses.sh` 维持全绿 |
| **公开仓净空合规性** | **100% 通过** | 零硬编码第三方公共 `AppID`、零真实凭据/私网地址/内部链接/真实路径，`scripts/check-hygiene.sh` 全绿 |
