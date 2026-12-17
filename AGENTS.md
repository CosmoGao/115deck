# 115Deck Agent 开发与维护约定

本文档定义 **115Deck**（公开开源仓库，`Apache-2.0`，默认分支 `main`）的硬性工程红线、常用校验命令与前端规范接入条款。所有贡献者与开发 Agent 必须严格遵守。

## 1. 仓库合规与安全红线（最高优先级）

1. **开源协议与依赖白名单（Apache-2.0）**：
   - 本仓库固定采用 `Apache-2.0` 许可证。
   - Go（`go.mod`）与前端（`web/package-lock.json`）的全部直接及传递依赖仅允许宽松开源许可：`Apache-2.0`、`MIT`、`BSD-2-Clause`、`BSD-3-Clause`、`ISC` 及等效公共领域宽松许可（`0BSD`、`CC0-1.0`、`Unlicense`、`BlueOak-1.0.0`、`MIT-0`）。
   - **严禁引入**任何 `GPL`、`AGPL`、`LGPL`、`SSPL`、`EUPL` 或未知许可证依赖，严禁拷贝未明确授权的上游源码。
2. **公开仓库净空红线**：
   - 严禁提交私网 IP（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`100.64.0.0/10`；示例统一使用 `127.0.0.1`、RFC 5737 测试网段或 `example.com`）与内部域名。
   - 严禁提交本机绝对路径、真实 NAS 目录结构或隐私文件名。
   - 严禁提交任何密钥、密码、Cookie、Token、私钥或内部工单链接。
   - **严禁硬编码任何第三方公共 115 `AppID`**：OpenAPI `AppID` 必须由用户在运行时自行配置。
3. **源盘 `:ro` 零写入与云端只增不删红线**：
   - 本地同步源目录一律按只读（`:ro`）假设设计，同步逻辑严禁对源目录执行任何创建、修改、重命名或删除操作（包括禁止通过写临时文件探测只读态）。
   - 同步模块对 115 云端坚持**只增不删、绝不覆盖**：同名异 SHA-1 文件仅记录至冲突队列（`conflict_policy = 'skip_and_record'`），严禁覆盖、删除或静默重命名远端已有文件。
4. **单实例与滚动令牌保护红线**：
   - 启动必须独占 `/data/115deck.lock` 文件锁（`flock`），禁止多实例共享同一 `/data`。
   - OpenAPI `refresh_token` 为一次性滚动令牌，必须通过账号级互斥锁、单调递增 `token_version` 校验、SQLite 事务原子回写与加密备份双写保障零作废。
   - 凭据与主密钥必须加密存储（AES-256-GCM），自动生成的 `/data/.master.key` 权限必须为 `0600`。

## 2. 仓库目录结构与常用命令

- `cmd/115deck/`：单二进制入口（含服务启动与 `healthcheck` 子命令）
- `internal/buildinfo/`：构建版本与元信息
- `internal/config/`：环境变量解析与配置校验
- `internal/lock/`：进程级 `flock` 独占锁
- `internal/crypto/`：AES-256-GCM 凭证加解密与主密钥原子生成
- `internal/db/`：SQLite WAL 连接初始化与前向编号 SQL 迁移器（`migrations/`）
- `internal/authweb/`：管理员初始化、Argon2id 密码哈希、Session Cookie 与鉴权中间件
- `internal/module/`：`DeckModule` 强类型扩展接口与注册表
- `internal/events/`：进程内轻量事件总线（支撑 SSE 实时事件流）
- `internal/server/`：`chi` HTTP 路由与内嵌前端静态托管
- `web/`：React 19 + TypeScript + Vite + Tailwind CSS v4 前端工程及 Go `embed` 入口
- `docs/design.md`：已确认的总体架构设计文档
- `docs/frontend-standard/`：`Frontend Standard v1.0.0` 固定副本
- `scripts/check-licenses.sh`：Go + npm 全依赖许可证白名单门禁
- `scripts/check-hygiene.sh`：公开仓库敏感信息与净空检查

提交 PR 前必须在本地依次跑通以下检查：

```bash
python3 docs/frontend-standard/validate.py
bash scripts/check-hygiene.sh
(cd web && npm ci && npm run typecheck && npm run build)
go mod download
bash scripts/check-licenses.sh
go vet ./...
go test -race -count=1 ./...
go build ./cmd/115deck
```

## 3. 前端与 VI 基线

涉及 UI/前端页面、主题、组件或品牌呈现的任务时：
1. 完整读取 `docs/frontend-standard/FRONTEND-SPEC.md`（v1.0）。
2. 读取 `docs/frontend-standard/AI-INSTRUCTIONS.md` 和 `docs/frontend-standard/CHECKLIST.md`。
3. 以 `docs/frontend-standard/tokens.json` 为机器值来源，`docs/frontend-standard/tokens.css` 为可直接导入的变量；主规范是解释与验收来源。不一致时报告并修复，不随意择一。
4. 先复用本项目组件与业务结构，使用语义 token（严禁 `hsl(var(...))`、严禁硬编码色值、严禁 `backdrop-blur` 玻璃拟态）、统一状态；严格使用 `web/project-brand.json` 中的 `115Deck` 品牌配置与图标，禁止未经批准更改产品名、logo、主色或自行新增品牌风格。
5. 保持固定应用壳与独立主内容滚动（严禁双纵向滚动条）、位置表达去重、桌面正文 `14/22`、默认控件 `36px`、compact `32px`、触控主要操作至少 `44px`。
6. 浅深主题（`html[data-theme="light"|"dark"]` 为唯一主题真源）都实现 `hover`/`active`/`focus`/`disabled`/`loading`/`selected`/`invalid`，必要控件轮廓用 `--color-control-border`，不拿装饰 `--color-border` 代替；严禁通过统一 `opacity` 制造 `disabled`/`placeholder`。
7. 项目品牌配置与现有项目指令优先级按仓库约定执行；本规范不覆盖更高优先级的安全、业务及开发规则。冲突须明确报告。
8. 完成后逐条执行 `docs/frontend-standard/CHECKLIST.md`；报告路由、视口、测试结果与截图，未执行的项写“未验证”，不得把 token 校验当整站认证。
