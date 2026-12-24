# 115Deck Agent 开发与维护约定

本文档定义 **115Deck**（公开开源仓库，`Apache-2.0`，默认分支 `main`）的硬性工程红线、完整代码库索引、本地校验命令与前端规范接入条款。所有贡献者与开发 Agent 必须严格遵守。

## 1. 仓库合规与安全红线（最高优先级）

1. **开源协议与依赖白名单（Apache-2.0）**：
   - 本仓库固定采用 `Apache-2.0` 许可证。
   - Go（`go.mod` 与 `go list -m all`）及前端运行时（`web/package-lock.json` 非 `dev` 包）的全部直接及传递依赖仅允许宽松开源许可：`Apache-2.0`、`MIT`、`BSD-2-Clause`、`BSD-3-Clause`、`ISC` 及等效公共领域宽松许可（`0BSD`、`CC0-1.0`、`Unlicense`、`BlueOak-1.0.0`、`MIT-0`）。
   - 前端构建期 `devDependencies`（`dev: true`，绝不进入 `web/dist` 或容器运行时镜像）仅允许经 `scripts/check-licenses.sh` 显式审计登记的窄口径工具链例外（`lightningcss*` `MPL-2.0`、`caniuse-lite` `CC-BY-4.0`）。
   - **严禁引入**任何 `GPL`、`AGPL`、`LGPL`、`SSPL`、`EUPL` 或未知许可证依赖，严禁拷贝未明确授权的上游源码；任何依赖变更必须同步更新 `THIRD_PARTY_NOTICES.md` 并通过 `scripts/check-licenses.sh` 校验。
2. **公开仓库净空红线**：
   - 严禁提交私网 IP（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`100.64.0.0/10` 及 IPv6 ULA `fc00::/7`；示例统一使用 `127.0.0.1`、RFC 5737 测试网段或 `example.com`）与内部域名。
   - 严禁提交本机绝对路径、真实 NAS 底层卷路径或隐私文件名。
   - 严禁提交任何密钥、密码、Cookie、Token、Webhook 真实密钥、私钥或内部工单/mention 链接。
   - **严禁硬编码任何第三方公共 115 `AppID`**：OpenAPI `AppID` 必须由用户在运行时自行配置。
3. **源盘 `:ro` 零写入、同步只增不删与盘库只读审计红线**：
   - 本地同步源目录、离线比对源目录与本地命名体检目录一律按只读（`:ro`）假设设计，应用层严禁对源目录执行任何创建、修改、重命名或删除操作（包括禁止通过写临时文件探测只读态；挂载态仅通过读取 `/proc/self/mountinfo` 判断，扫描仅使用只读 `os.ReadDir`/`os.Stat` 与单遍流式哈希）。
   - 命名兼容性深度体检生成的安全 POSIX 修复脚本仅限 `source_type="local"` 体检导出（云端快照体检必须拒绝返回 `400 fix_script_local_only`），脚本不硬编码宿主机路径且默认 `DRY_RUN=1` 预演，绝不由容器自动执行。
   - 同步模块对 115 云端坚持**只增不删、绝不覆盖**：数据库 `CHECK` 约束与 API 层均仅允许 `conflict_policy = 'skip_and_record'`；同名异 SHA-1 文件仅记录至冲突队列，严禁提供覆盖、删除或静默重命名远端已有文件的接口或按钮。
   - 盘库治理（`insights`）模块全程坚持**云端只读审计红线**：不得为盘库新增云端写入或删除方法，`internal/insights/storage` 与 `internal/insights/compare` 不依赖 `CloudProvider`、零网络请求，比对页仅将用户显式勾选的条目交给独立的 `fileops` 模块预览。
4. **单实例与滚动令牌保护红线**：
   - 启动必须独占 `/data/115deck.lock` 文件锁（`flock`），禁止多实例共享同一 `/data`。
   - OpenAPI `refresh_token` 为一次性滚动令牌，必须通过进程锁 `flock`、账号级内存互斥锁、单调递增 `token_version` Double-Check、SQLite `BEGIN IMMEDIATE` 事务原子回写与 `/data/auth_state.<account_id>.enc` 加密备份双写保障零作废。
   - 凭据与通知渠道敏感配置必须使用 AES-256-GCM 加密存储，自动生成的 `/data/.master.key` 权限必须为 `0600`。
   - 上游 115 账号凭据失效统一返回 HTTP `409`（`code: "upstream_auth_expired"`），严禁返回 `401` 以免误判管理员会话失效。

5. **v0.3 下载隔离**。默认不设置 `DECK_DOWNLOAD_DIR`。启用时必须单独挂载可写的 `/downloads`，宿主机和容器中均不得与 `/sources`、`/data`、实际数据目录、任何 `local_root` 互相包含。任务创建、写分片和提交前复检路径与符号链接。只允许在全量 SHA-1 校验成功后提交，禁止静默覆盖。
6. **API Key 与 MCP 最小权限**。默认 `read` 仅开放 13 个只读工具，显式 `operate` 才增加 6 个受控触发工具。服务端按权限过滤列表并复检调用。Bearer 失败不得回退到 Session，管理凭据、密码、通知配置与密钥仅限管理员会话。明文只在签发时返回一次，不记录到日志或诊断。
7. **离线编排**仅新增任务、查询配额和进度。删除历史仅操作本地 SQLite，禁止删除云端任务或修改既有文件。
8. **受控云端文件管理**仅限独立 `fileops` 模块。所有入口共用以下边界。
   - `DECK_ENABLE_CLOUD_FILEOPS` 默认关闭。仅管理员会话能修改账号策略，限制根 CID、动作和批量上限，根目录 `0` 需额外确认。回收须单独开启。
   - `cloud_organize` 和 `cloud_recycle` 各自只隐含 `read`，旧 `read` / `operate` 密钥零提权。云端密钥绑定单账号和根 CID，源和目标必须同时满足账号策略与密钥授权。MCP 同时检查工具发现和调用权限。
   - 预览零云端写入。仅原主体能用未过期的计划摘要和幂等键确认。只操作选中文件，缺目录须明示拟建清单，禁止整目录改名、静默覆盖和连带操作。写前实时复核祖先链、ID、父目录、名称、大小、可用 SHA-1 与重名情况，缺 SHA-1 才使用前四项。
   - 锁定预览通道，风控熔断后不得换通道。仅重试失败或中断步骤，保留脱敏审计。回收须二次确认数量，回收站不可查或 `rb_pass=1` 必须拒绝。仅凭本地审计项复核原目录授权、冲突和回收凭据后单条还原。严禁永久删除和清空回收站。

## 2. 仓库目录结构索引

### 核心入口、部署与文档
- `cmd/115deck/main.go`：单二进制入口（服务启动、优雅停机、`healthcheck` 与 `version` 子命令）
- `Dockerfile` / `.dockerignore`：多阶段、多架构（`linux/amd64`、`linux/arm64`）非 root（`10001:10001`）单容器构建配置
- `compose.yaml`：标准 Docker Compose 部署模板
- `deploy/qnap-portainer-compose.yaml`：QNAP Portainer Stack 专用部署模板（含 `:ro` 源卷与 UID/GID 说明）
- `README.md` / `README.zh-CN.md`：中英文主文档（部署、环境变量、双模接入、冷备份升级/回退、本地构建）
- `CHANGELOG.md`：版本变更记录（`v0.1.0` 起）
- `THIRD_PARTY_NOTICES.md`：基于 `go.mod` 与 `web/package-lock.json` 的全量第三方依赖与 SPDX 许可证清单
- `docs/design.md`：已确认的总体架构设计文档（D1–D5 基线与三期演进索引）
- `docs/design-v0.2.md`：v0.2 盘库治理详细技术架构设计（子包边界、`002_insights.sql` 数据模型、五分类离线比对、5 大类命名深度体检、SHA-1 查重空间洞察与定时巡检）
- `docs/api.md`：REST、SSE、分级鉴权与 MCP 契约
- `docs/design-v0.3.md`、`docs/protocol-spike-v0.3.md`、`docs/openapi.yaml` 分别记录下载与离线架构、双模协议验证、OpenAPI 3.1 路由及权限
- `docs/design-v0.4.md` 和 `docs/protocol-spike-v0.4.md` 记录云端文件管理架构、通道差异及回收门禁
- `docs/protocol-spike.md`：v0.1 115 OpenAPI 与独立端扫码 Cookie 协议核验与选型报告
- `docs/protocol-spike-v0.2.md`：v0.2 目录树快照协议 Spike 核验报告（OpenAPI/Cookie 分页上限 `1150`、原生 `export_dir` 限制与双策略回退决策）
- `docs/releases/v0.1.0.md`：`v0.1.0` 发布归档记录
- `docs/releases/v0.2.0.md`：`v0.2.0` 发布归档记录
- `docs/releases/v0.3.0.md`：`v0.3.0` 发布归档记录
- `docs/releases/v0.4.0.md`：`v0.4.0` 发布归档记录
- `docs/releases/v0.4.1.md` 记录 `v0.4.1` 发布产物、密钥权限回归与升级回退验证。
- `docs/releases/v0.4.2.md` 记录 `v0.4.2` 双架构产物、目录和单文件选择器对齐测试与升级回退验证。
- `docs/releases/v0.4.3.md` 记录 `v0.4.3` 双架构产物、Cookie 目录链补查、MCP stdio 超时与升级回退验证。
- `docs/releases/v0.4.4.md` 记录 `v0.4.4` 双架构产物、Cookie 回收核验与旧计划回执补查测试。
- `docs/frontend-standard/`：`Frontend Standard v1.0.0` 仓内固定副本（含 `MANIFEST.sha256`、`validate.py`）

### Go 后端模块（`internal/`）
- `internal/buildinfo/`：构建期版本、Commit、构建时间与 Go 运行时信息
- `internal/config/`：环境变量解析（`DECK_*`）与健康检查探测地址构造
- `internal/lock/`：进程级非阻塞独占文件锁 `flock`（`/data/115deck.lock`）
- `internal/crypto/`：AES-256-GCM 凭证加解密与 `0600` 主密钥原子生成
- `internal/db/`：SQLite WAL 连接管理（`modernc.org/sqlite`）与编号前向 SQL 迁移器（`migrations/001_init.sql`、`migrations/002_insights.sql`、`migrations/003_v03_tasks.sql`、`migrations/004_v04_fileops.sql`；严禁修改既有迁移文件）
- `internal/authweb/`：管理员初始化、Argon2id 密码哈希、Session Cookie、分级 API Key 生命周期与鉴权中间件
- `internal/auth/`：OpenAPI PKCE 会话、一次性 `refresh_token` 四重锁控与双写自愈、独立端扫码 Cookie 守护
- `internal/provider/`：统一 `CloudProvider` 抽象、可选 `DirTreeExporter` 协议扩展、错误体系与双模路由（`router.go`），含 `openapi/` 与 `cookie/`（含纯 Go `export_dir` UTF-16LE/UTF-8 解析器）两个独立适配器
- `internal/risk/`：全局单账号令牌桶限流、随机文件间隔抖动、405/429/验证码熔断与指数退避守卫
- `internal/accounts/`：115 账号生命周期管理、活体双模路由器注册表、定时探活与状态持久化
- `internal/transfer/`：单遍流式 SHA-1（`preid`+`fileid`）与区间二次校验、阿里云 OSS SDK v2 自适应分片续传、`upload_checkpoints`、STS 续签、`x-oss-callback` 严格校验与上行限速
- `internal/redact/`：面向通知、错误摘要与诊断导出的敏感凭据/路径脱敏器
- `internal/module/`：`DeckModule` 强类型模块扩展接口与注册表
- `internal/events/`：进程内轻量事件总线（支撑 SSE 实时事件流与告警订阅）
- `internal/insights/`：v0.2 盘库治理四大零循环依赖领域引擎：
  - `internal/insights/snapshot/`：云端目录树元数据快照引擎（`tree_snapshot_queue` O(1) 持久化断点续扫、双策略回退、孤儿清理与 SSE 进度）
  - `internal/insights/compare/`：本地 `:ro` 源目录 vs `remote_tree_cache` 零流量五分类离线比对引擎与脱敏 JSON/CSV 报告导出
  - `internal/insights/naming/`：本地 `:ro` 与云端快照双源 5 大类命名兼容性深度体检与本地安全 POSIX Shell 修复脚本生成器
  - `internal/insights/storage/`：基于 `remote_tree_cache` 的纯离线只读云端 SHA-1 查重、目录容量 Top-N 递归下钻、7 大类别/扩展名占比与 6 档冷热分布引擎
- `internal/modules/sync/`：单向增量同步 `DeckModule`（`:ro` 挂载检测 `mountinfo.go`、默认排除 `exclude.go`、命名预检 `naming.go`、扫描器 `scanner.go`、执行器 `executor.go`、Cron 与重启恢复调度器 `scheduler.go`）
- `internal/modules/notify/`：通知告警 `DeckModule`（飞书 v2 加签、通用 Webhook 加签、脱敏与测试发送，支持 `auth_expired`/`risk_circuit`/`sync_failed`/`sync_conflict`/`insights_patrol`/`download_task`/`offline_task`/`fileops` 订阅）
- `internal/modules/insights/`：盘库与治理 `DeckModule`（`/api/v1/modules/insights/*` REST 路由、Cron 定时五步巡检编排、脱敏汇总事件与服务启动自愈/优雅停机）
- `internal/download/` 和 `internal/modules/download/` 实现下载路径隔离、断点续传、校验落盘及任务 REST 接口
- `internal/offline/` 和 `internal/modules/offline/` 实现离线链接校验、提交、低频对账、通知去重与本地历史管理
- `internal/fileops/` 和 `internal/modules/fileops/` 实现策略、预览、绑定确认、逐步复核、回收与还原引擎及 REST 路由
- `internal/mcp/` 实现 JSON-RPC 2.0、按权限筛选的工具目录、Streamable HTTP 与 stdio 桥
- `internal/cli/` 和 `cmd/115deck/main.go` 实现同二进制命令分发与 HTTP 客户端，CLI 和 stdio 不直连 SQLite
- `internal/server/`：`chi` HTTP 路由、账号/设置/SSE/脱敏诊断导出处理器（含 `insights` 脱敏摘要与全表 `local_root` 擦除）与内嵌前端 SPA 静态托管

### 前端与校验脚本
- `web/`：React 19 + TypeScript + Vite + Tailwind CSS v4 前端工程（`project-brand.json`、`public/brand/`、`src/pages/{Auth,Dashboard,Sync,Insights,Connections,Settings}Page.tsx`、`src/components/insights/{Snapshots,Compare,Naming,Storage,Patrols}Tab.tsx` 及 Go `embed.go` 入口）
- `web/src/pages/TasksPage.tsx` 装配 `web/src/components/tasks/{Download,Offline,FileOps}Tab.tsx`，`web/src/components/settings/{FileOpsPolicy,ApiKeys}Tab.tsx` 管理账号策略、密钥与接入示例
- `scripts/check-licenses.sh`：Go + npm 全依赖许可证白名单、`node_modules` `LICENSE` 扫描与 `THIRD_PARTY_NOTICES.md` 同步门禁
- `scripts/check-hygiene.sh`：公开仓库敏感信息、私网地址、真实路径与硬编码凭据净空门禁
- `scripts/seed_v01_fixture.go` 生成 schema 1 数据，`scripts/seed_v02_fixture.go` 在此基础上运行真实 002 迁移、写入盘库历史并提供容器内回环 HTTPS 测试服务
- `scripts/seed_v03_fixture.go` 运行真实 003 迁移并生成旧版密钥、下载与离线历史，另提供双通道回环 HTTPS 模拟服务
- `scripts/smoke-e2e.sh` 和 `.github/workflows/ci.yml` 覆盖非 root 单容器冷启动、只读源、flock、六模块、下载隔离、密钥与 CLI/MCP 双传输、云端整理与回收、三代数据库升级和重启恢复

## 3. 提交 PR 前必跑校验命令

提交 PR 前必须在本地依次跑通以下检查：

```bash
(cd docs/frontend-standard && sha256sum -c MANIFEST.sha256)
python3 docs/frontend-standard/validate.py
bash scripts/check-hygiene.sh
(cd web && npm ci && npm run typecheck && npm run build)
go mod download
bash scripts/check-licenses.sh
go vet ./...
go vet scripts/seed_v03_fixture.go
go test -race -count=1 ./...
CGO_ENABLED=0 go build ./cmd/115deck
```

如涉及 Compose 或容器改动，另验证：

```bash
docker compose -f compose.yaml config -q
docker compose -f deploy/qnap-portainer-compose.yaml config -q
```

涉及服务装配、数据库升级、容器冒烟或权限矩阵的改动，使用独立测试镜像执行与 CI 一致的验证。Linux 主机需 Docker、Go、GNU tar、OpenSSL 和 Python 3。新增两种模式需主机可直连 Docker 内部网桥。仅使用虚构数据和临时卷，测试程序和证书在容器创建后复制，禁止打入正式镜像。

```bash
docker build -t 115deck:smoke --build-arg VERSION=dev .
for mode in full downloads upgrade-v01 upgrade-v02 upgrade-v03 fileops; do
  bash scripts/smoke-e2e.sh --image 115deck:smoke --mode "$mode" || exit 1
done
```

## 4. 前端与 VI 基线

涉及 UI/前端页面、主题、组件或品牌呈现的任务时：
1. 完整读取 `docs/frontend-standard/FRONTEND-SPEC.md`（v1.0）。
2. 读取 `docs/frontend-standard/AI-INSTRUCTIONS.md` 和 `docs/frontend-standard/CHECKLIST.md`。
3. 以 `docs/frontend-standard/tokens.json` 为机器值来源，`docs/frontend-standard/tokens.css` 为可直接导入的变量；主规范是解释与验收来源。不一致时报告并修复，不随意择一。
4. 先复用本项目组件与业务结构，使用语义 token（严禁 `hsl(var(...))`、严禁硬编码色值、严禁 `backdrop-blur` 玻璃拟态）、统一状态；严格使用 `web/project-brand.json` 中的 `115Deck` 品牌配置与图标，禁止未经批准更改产品名、logo、主色或自行新增品牌风格。
5. 保持固定应用壳与独立主内容滚动（严禁双纵向滚动条）、位置表达去重、桌面正文 `14/22`、默认控件 `36px`、compact `32px`、触控主要操作至少 `44px`。
6. 浅深主题（`html[data-theme="light"|"dark"]` 为唯一主题真源）都实现 `hover`/`active`/`focus`/`disabled`/`loading`/`selected`/`invalid`，必要控件轮廓用 `--color-control-border`，不拿装饰 `--color-border` 代替；严禁通过统一 `opacity` 制造 `disabled`/`placeholder`。
7. 项目品牌配置与现有项目指令优先级按仓库约定执行；本规范不覆盖更高优先级的安全、业务及开发规则。冲突须明确报告。
8. 完成后逐条执行 `docs/frontend-standard/CHECKLIST.md`；报告路由、视口、测试结果与截图，未执行的项写“未验证”，不得把 token 校验当整站认证。
