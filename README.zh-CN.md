# 115Deck

[English](README.md) | **简体中文**

[![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)

**115Deck** 是一款公开开源（`Apache-2.0`）、面向个人服务器与家庭 NAS（如 QNAP Portainer）自托管的 **115 网盘统一增值工作台**。项目以单容器轻量形态交付（**Go 1.24 + 纯 Go SQLite WAL + 内嵌 React 19 / TypeScript WebUI**），整合 115 OpenAPI 与独立端扫码 Cookie 双模认证守护、低风控原生 SHA-1 秒传与阿里云 OSS v2 分片续传同步引擎，以及零下载流量的 **盘库与治理（Insights）** 能力（云端目录树元数据快照、本地 vs 云端离线树比对、命名兼容性深度体检与安全 POSIX 修复脚本、云端 SHA-1 查重与空间冷热洞察、定时巡检与脱敏摘要通知）。

---

## 核心安全红线

1. **源目录强制只读挂载（`:ro`）与零写入红线**：所有本地源目录（覆盖单向同步、离线树比对与本地命名深度体检）均按只读（`:ro`）前提设计，115Deck 绝不在源目录执行创建、修改、重命名或删除操作。挂载状态仅通过读取 `/proc/self/mountinfo` 判定（零写文件探测）；若检测到源目录以可写（`rw`）挂载，WebUI 将醒目告警。命名体检生成的安全 POSIX 修复脚本仅限本地体检导出，绝不由容器自动执行，不硬编码宿主机路径，且默认处于 `--dry-run`（`DRY_RUN=1`）预演模式供宿主机人工核对。
2. **云端只增不删与云端只读审计红线**：同步引擎在 API 层与 SQLite `CHECK` 约束层双保险锁定 `conflict_policy = skip_and_record`；盘库治理（`Insights`）模块全程坚持纯只读审计，严禁暴露任何删除、移动、覆盖或静默重命名 115 云端文件的后端接口、协议方法或前端按钮。远端存在同名但 SHA-1 不同的文件时，仅非破坏性记入冲突队列供人工确认。
3. **零硬编码第三方公共 `AppID`**：仓库与镜像绝不内置任何第三方公共 `AppID`。使用 115 OpenAPI 通道时，由用户在运行时自行填写个人在 115 开放平台申请的 `AppID`。
4. **单实例 `flock` 与滚动 `refresh_token` 四重防作废**：115 OpenAPI 的 `refresh_token` 刷新后旧令牌立即作废。115Deck 通过进程级独占锁 `flock`（`/data/115deck.lock`，拒绝多实例共享同一 `/data`）、账号级内存互斥锁、单调递增 `token_version` Double-Check、SQLite `BEGIN IMMEDIATE` 事务原子回写与 `/data/auth_state.<account_id>.enc` 加密双写自愈四重防护确保零掉线。
5. **AES-256-GCM 凭据加密与宽松开源许可基线**：全部 115 令牌、Cookie 与通知密钥均使用 32 字节主密钥（`DECK_MASTER_KEY` 或首次启动原子生成的 `0600` 权限 `/data/.master.key`）加密存储。Go 与前端运行时依赖 100% 遵循宽松开源白名单，零 `GPL`/`AGPL`/`LGPL`/`SSPL` 残留（完整清单见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)）。

---

## 核心特性与演进路线

### v0.1.0（MVP）已发布能力
- **单容器轻量化底座**：Go 1.24 静态二进制（`CGO_ENABLED=0`）、无 CGO SQLite（`modernc.org/sqlite`，强制 `WAL` 模式）、Go `embed` 内嵌 React 19 / TS WebUI（遵循 `Frontend Standard v1.0.0` 浅/深双主题）、非 root 运行（`10001:10001`）与内置 `HEALTHCHECK`。
- **115 双模认证守护**：
  - **115 OpenAPI**：用户自配 `AppID` + RFC 7636 PKCE 扫码授权 + 滚动 `refresh_token` 四重防作废与主动保活。
  - **独立端扫码 Cookie**：支持 `alipaymini`（推荐）、`wechatmini`、`tv`、`qandroid` 独立端二维码扫码与应急 Cookie 导入，避免与手机/浏览器主端互踢。
  - 账号级显式双模路由策略：`openapi_preferred`（可选显式开启 `allow_cookie_fallback` 降级与定期探测恢复）、`openapi_only`、`cookie_only`。
- **原生 SHA-1 秒传与阿里云 OSS v2 分片续传引擎**：
  - 单遍流式读取同时计算 `preid`（前 `128 KiB`）与全量 `fileid`，按需执行 `>= 1 MiB` 区间二次校验（`sign_check`），不走 WebDAV 中转。
  - 基于阿里云 OSS SDK v2（`Apache-2.0`）实现 SQLite 分片断点续传、`> 80 GiB` 超大文件分片自适应（确保总分片数 `<= 10000`）、STS 过期自动续签、`x-oss-callback` 回调严格校验与热可调上行限速（`KB/s`）。
- **低风控单向增量同步与命名预检**：
  - 大文件优先出队（`size DESC, rel_path ASC`）、`local_file_index` 增量哈希缓存、默认并发 `= 1`、全局单账号令牌桶与随机文件间隔抖动、HTTP `405`/`429`/验证码熔断与指数退避（`1m → 5m → 15m → 60m`）。
  - 内置 NAS 垃圾目录与临时文件默认排除（`@Recycle`、`#recycle`、`.@__thumb`、`@eaDir`、`@Transcode`、`.DS_Store`、`*.tmp`、`*.part`、`*.!qB` 等）、最小文件体积门槛、单目录小文件密度预警，以及上传前只读命名兼容预检（前导/尾随空格与同级撞名、超 `255` UTF-8 字节、控制字符）。
  - Cron 定时调度、手动触发/暂停/取消与容器重启自动恢复。
- **脱敏告警、SSE 实时流与脱敏诊断导出**：
  - 支持飞书自定义机器人（v2 HMAC-SHA256 加签）与通用 Webhook（`X-115Deck-Signature` / `X-115Deck-Timestamp`），覆盖凭据过期、风控熔断、同步失败与冲突摘要告警。
  - 提供 `/api/v1/events` SSE 实时进度推送，以及严格脱敏的 `/api/v1/diagnostics/export` 诊断快照导出（彻底剔除令牌、Cookie、`AppID`、Webhook 密钥与宿主机路径）。

### v0.2（盘库与治理 / `main` 已落地，待正式发版）
- **零下载流量云端元数据快照（`remote_tree_cache`）**：
  - 双策略采集引擎（`mode: auto | export_dir | paged_bfs`），全部请求严格经 `internal/risk` 守卫：默认走低风控持久化队列分页 BFS（`page_size=1000`，客户端上限 `<= 1150`），实现**云端零写入、零删除**并一次获取完整 `sha1`/`size`/`updated_at` 元数据；支持 Cookie 通道 `DirTreeExporter` 能力探测与透明回退（`strategy_used = export_dir_fallback_bfs`）。
  - 基于独立 `tree_snapshot_queue` 表实现 O(1) 持久化断点续扫，支持取消、风控熔断暂停、容器重启自愈与零重复续扫，并通过 SSE 节流推送实时进度（`insights.snapshot_progress` / `insights.snapshot_updated`）。
- **本地 `:ro` vs 云端零流量离线五分类比对**：
  - 复用既有 `local_file_index` 哈希缓存与按需单遍流式 SHA-1 精检，零网络请求完成五分类输出：「完全一致（`matched`）」「本地独有（`local_only`）」「云端独有（`remote_only`）」「同名异 SHA-1（`conflict_sha1`）」「异路径同 SHA-1（`moved_or_renamed`）」。
  - 支持多条件分页筛选与严格脱敏 JSON / CSV 报告导出（彻底剔除宿主机 `local_root` 路径，CSV 内置电子表格公式注入防护）。
- **115 命名兼容性深度体检与安全 POSIX 修复脚本**：
  - 支持本地 `:ro` 源目录与云端快照双源只读深度体检，覆盖 5 大类规则（前导/尾随空格及同级撞名、超 `255` UTF-8 字节 / 8.3 短名 / 超 `4096` 字节路径、非法控制字符、跨平台非法字符 / 末尾句点 / Windows 保留名、同目录大小写碰撞）。
  - 仅限 `local` 体检支持预览与下载安全 POSIX `/bin/sh` 修复脚本（云端快照体检强制拒绝返回 `400 fix_script_local_only`）：采用 POSIX 单引号转义、路径深度倒序、不硬编码宿主机路径（通过 `--root` 传入）、默认 `DRY_RUN=1` 预演模式及每条防覆盖冲突跳过（`mv -n --`）。
- **云端 SHA-1 查重与目录容量 / 类别 / 冷热空间洞察（纯离线只读）**：
  - 直接基于本地 SQLite `remote_tree_cache` 零网络输出：按 SHA-1 聚合重复文件分组与可回收冗余空间、目录容量 Top-N 递归汇总与逐层下钻、7 大文件类别与 Top-N 扩展名容量占比、按修改时间划分的 6 档冷热分布。
  - **云端只读审计红线**：绝不提供任何删除、移动、覆盖或重命名云端文件的接口或按钮。
- **定时盘库巡检编排与飞书 / Webhook 脱敏摘要**：
  - 支持 Cron 定时盘库巡检计划（串联云端快照 → 可选离线比对 → 可选命名体检 → 可选空间洞察 → 脱敏通知）与热重载、重启自愈。
  - 通知渠道新增 `insights_patrol` 订阅，仅推送脱敏后的聚合计数与可回收容量，绝不泄露真实文件名、相对路径、`local_root` 路径或凭据。
- **WebUI「盘库与治理（Insights）」全功能页面**：
  - 通过 `/api/v1/capabilities` 动态发现，新增一级导航 `/insights`（快照 / 离线比对 / 命名体检 / 查重空间 / 定时巡检 5 大子视图）、总览盘库摘要卡与设置页巡检通知开关；v0.2 全程**零新增 Go/npm 依赖**，严格通过 `Frontend Standard v1.0.0` 静态与多视口浅深主题验收。

### 后续演进路线
- **v0.3（双向与开放接口）**：带 SHA-1 校验的断点补全下载（独立 `/downloads` 卷，与 `/sources` 隔离）、离线下载编排、同二进制 CLI / 分级 API Key / MCP Server。

---

## 快速上手（Docker Compose）

1. 在宿主机准备持久化数据目录与只读同步源目录，并赋予非 root 运行用户（`10001:10001`）对 `/data` 的写权限：

```bash
mkdir -p ./data ./sources/example
chown -R 10001:10001 ./data
```

2. 检查并按需修改根目录 [`compose.yaml`](compose.yaml)，务必确保所有待同步源目录均以 `:ro` 只读挂载：

```yaml
services:
  115deck:
    image: ghcr.io/cosmogao/115deck:latest
    container_name: 115deck
    restart: unless-stopped
    stop_grace_period: 20s
    user: "10001:10001"
    ports:
      - "127.0.0.1:8115:8115"
    environment:
      TZ: "Asia/Shanghai"
      DECK_DATA_DIR: "/data"
      DECK_LISTEN_ADDR: ":8115"
      DECK_ALLOW_INSECURE_HTTP: "false"
      DECK_SHUTDOWN_TIMEOUT: "15s"
      DECK_LOG_LEVEL: "info"
    volumes:
      - ./data:/data
      - ./sources/example:/sources/example:ro
    healthcheck:
      test: ["CMD", "/usr/local/bin/115deck", "healthcheck"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 10s
```

3. 启动服务（若需从本地源码构建，可取消注释 `compose.yaml` 中的 `build: .`）：

```bash
docker compose up -d
docker compose ps
```

4. 通过 HTTPS 反向代理（如 `https://deck.example.com`）打开 WebUI（若已针对纯局域网显式开启 `DECK_ALLOW_INSECURE_HTTP=true`，可直接访问 `http://127.0.0.1:8115`），完成首次管理员账号初始化。

---

## 环境变量说明

| 环境变量 | 默认值 | 必填 | 说明 |
| --- | --- | --- | --- |
| `DECK_DATA_DIR` | `/data` | 否 | 读写持久化目录，存放 `115deck.db`（WAL）、`115deck.lock`、`.master.key` 与 `auth_state.*.enc`。严禁被多个活跃实例同时挂载。 |
| `DECK_LISTEN_ADDR` | `:8115` | 否 | 容器内 HTTP 监听地址（内置 `115deck healthcheck` 同步读取此配置）。 |
| `DECK_MASTER_KEY` | *（自动生成）* | 否 | 可选 32 字节 AES-256-GCM 主密钥（64 位十六进制或 Base64）。未提供时，首次启动会在 `/data/.master.key` 原子生成并设权限 `0600`。 |
| `DECK_ALLOW_INSECURE_HTTP` | `false` | 否 | 为 `false` 时，管理员会话 Cookie 强制 `Secure=true`（须经 HTTPS 反向代理访问）。**仅限**在受信任局域网通过明文 HTTP 直接访问时显式设为 `true`。 |
| `DECK_ADMIN_USER` | *（空）* | 否 | 可选首次启动自动引导管理员用户名（3–64 字符，不含空白），须与 `DECK_ADMIN_PASSWORD` 成对设置；数据库已有管理员后自动忽略。 |
| `DECK_ADMIN_PASSWORD` | *（空）* | 否 | 可选首次启动管理员密码（不少于 8 位），须与 `DECK_ADMIN_USER` 成对设置；完成初始化后建议从配置中移除。 |
| `DECK_SHUTDOWN_TIMEOUT` | `15s` | 否 | 收到 `SIGINT`/`SIGTERM` 后的优雅停机排空超时（正数 Go 时长，如 `15s`、`30s`），建议将容器 `stop_grace_period` 设得略大（如 `20s`）。 |
| `DECK_LOG_LEVEL` | `info` | 否 | 日志输出级别：`debug`、`info`、`warn`、`error`。 |
| `TZ` | `UTC` | 否 | 容器时区（如 `Asia/Shanghai`），影响 Cron 定时调度与日志时间；镜像已预装 `tzdata`。 |

---

## QNAP Portainer 单容器部署指引

仓库已提供彻底脱敏、开箱即用的 QNAP Portainer Stack 模板：[`deploy/qnap-portainer-compose.yaml`](deploy/qnap-portainer-compose.yaml)。

### 第一步：在 QNAP NAS 准备数据目录与权限
通过 SSH 登录 QNAP NAS，提前创建持久化目录并赋权给默认非 root 用户 `10001:10001`：

```bash
mkdir -p /share/Container/115deck/data
chown -R 10001:10001 /share/Container/115deck/data
```

> **UID/GID 与共享目录只读权限说明**：容器默认以 `10001:10001` 非 root 运行。如果你的 NAS 共享目录设置了严格属主/ACL 权限，可将模板中的 `user: "10001:10001"` 改为具备该共享目录**只读**权限的 `UID:GID`，并同步将 `/share/Container/115deck/data` 的属主改为同一 `UID:GID`。

### 第二步：在 Portainer 中创建 Stack
1. 打开 **Portainer → Stacks → Add stack**，名称填写 `115deck`。
2. 将 [`deploy/qnap-portainer-compose.yaml`](deploy/qnap-portainer-compose.yaml) 粘贴到 Web editor。
3. 将 `/sources/*` 卷路径替换为你的 NAS 共享目录，**务必保留末尾 `:ro` 只读标记**（例如 `/share/Public/example-archive:/sources/example-archive:ro`）。
4. 点击 **Deploy the stack**，等待容器健康状态变为 `healthy`。

### 第三步：访问安全配置（HTTPS 反代 vs. 纯局域网 HTTP）

- **推荐方案 — HTTPS 反向代理**：
  保持 `ports: ["127.0.0.1:8115:8115"]` 与 `DECK_ALLOW_INSECURE_HTTP: "false"`，通过 QNAP 反向代理、Nginx、Caddy 或 Traefik 提供 HTTPS 入口并转发至 `http://127.0.0.1:8115`。
  由于 115Deck 使用 **SSE（`GET /api/v1/events`）** 实时推送同步进度，Nginx 反代请务必关闭代理缓冲并适当延长读超时：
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
- **仅受信任局域网明文 HTTP 方案**（无 HTTPS 反向代理）：
  如仅在受信任局域网内通过明文 HTTP 直接访问（例如 `http://192.0.2.10:8115`），请将端口映射改为 `"8115:8115"` 并显式设置 `DECK_ALLOW_INSECURE_HTTP: "true"`。切勿将明文 HTTP 端口直接暴露至公网。

---

## 115 双模账号接入步骤

登录 WebUI 后进入 **连接与凭证（Connections）** 页面，点击 **新增账号**。

### 方式一：115 OpenAPI（用户自申请 `AppID` + PKCE 扫码）
1. 前往 115 开放平台注册个人应用并获取专属 `AppID`（115Deck 严禁内置任何第三方公共 `AppID`）。
2. 在 **连接与凭证** 中填写该 `AppID` 并点击 **OpenAPI 扫码授权**。
3. 服务端在内存中生成高熵 `code_verifier`（不落盘，换票完成后立即擦除）并展示授权二维码。
4. 使用官方 115 App 扫码确认后，115Deck 自动完成 PKCE 换票、AES-256-GCM 加密写入 SQLite 并双写 `/data/auth_state.<account_id>.enc`，后续由后台守护协程加锁保活。

### 方式二：独立端扫码 Cookie（`alipaymini` / `wechatmini` / `tv` / `qandroid`）
1. 在目标账号卡片点击 **独立端扫码**。
2. 选择独立登录端——默认推荐 **`alipaymini`**，也可选 `wechatmini`、`tv` 或 `qandroid`，避免与手机/网页主端互相踢下线。
3. 使用 115 App 扫码确认即可加密保存 Cookie；如扫码通道临时不可用，也可使用 **应急导入 Cookie** 粘贴 `UID=...; CID=...; SEID=...`。
4. 按需设置账号级 **双模路由策略**：
   - `openapi_preferred` *（默认推荐）*：优先使用 OpenAPI；可显式开启 `allow_cookie_fallback` 降级开关，在 OpenAPI 持续不可用时自动切至独立端 Cookie，并定期探测 OpenAPI 恢复。
   - `openapi_only`：严格仅走 OpenAPI。
   - `cookie_only`：严格仅走独立端 Cookie。

---

## 数据库前向迁移契约与升级/回退冷备份指南

115Deck 采用 **编号前向迁移契约**（`schema_migrations`，从 `v0.1` 的 `001_init.sql` 平滑演进至 `v0.2` 的 `002_insights.sql`），强制开启 `WAL`、`foreign_keys = ON`、`busy_timeout = 5000` 与 `synchronous = FULL`。从 `v0.1` 升级至 `v0.2` 时，容器启动自动完成无损迁移，既有管理员账号、115 账号与加密凭据、同步任务、`local_file_index`、`remote_tree_cache`、通知渠道与全局配置 100% 完整保留，新版「盘库与治理」可直接读取迁移后的 `remote_tree_cache` 输出空间洞察与命名体检。为保证数据一致性，数据库不执行破坏性降级脚本；版本回退遵循标准的 **停服冷备份 `/data`** 流程。

### `/data` 目录关键文件清单
- `115deck.db`、`115deck.db-wal`、`115deck.db-shm`：SQLite 主库与 WAL 日志/共享内存文件。
- `.master.key`（权限 `0600`）：未配置 `DECK_MASTER_KEY` 时自动生成的 32 字节 AES-256-GCM 主密钥。**切勿丢失**——丢失主密钥将导致数据库中已加密凭据与 `.enc` 备份无法解密。
- `auth_state.<account_id>.enc`：OpenAPI 滚动令牌应急密文双写备份。
- `115deck.lock`：单实例 `flock` 锁文件（重启时自动重建）。

### 标准升级步骤
1. **先优雅停服**，确保 SQLite WAL 落盘、正在进行的传输保存分片断点并释放 `flock`：
   ```bash
   docker compose stop 115deck
   ```
2. **停服状态下完整冷备份整个 `/data` 目录**（包含 `115deck.db`、`-wal`、`-shm`、`.master.key` 与 `auth_state.*.enc`）：
   ```bash
   tar -cpzf "115deck-data-backup-$(date +%Y%m%d-%H%M%S).tar.gz" -C ./data .
   ```
3. **拉取新版本镜像并启动验证**：
   ```bash
   docker compose pull 115deck
   docker compose up -d 115deck
   docker compose exec 115deck /usr/local/bin/115deck healthcheck
   ```

### 确定性回退步骤
如需回退至升级前的历史版本：
1. 停止容器：`docker compose stop 115deck`
2. 完整恢复升级前的 `/data` 冷备份（保留权限与属主，特别是 `.master.key` 的 `0600` 权限）：
   ```bash
   rm -rf ./data/* ./data/.master.key
   tar -xpzf 115deck-data-backup-<时间戳>.tar.gz -C ./data
   chown -R 10001:10001 ./data
   chmod 0600 ./data/.master.key 2>/dev/null || true
   ```
3. 将 `compose.yaml` 中的镜像标签改回旧版本，执行 `docker compose up -d 115deck`。

---

## 本地构建、测试与合规检查

### 环境要求
- Go `1.24+`
- Node.js `22+` 与 `npm`
- Python `3.11+`（仅使用标准库，用于规范与合规门禁脚本）
- Docker 与 Buildx（用于单容器与多架构构建）

### 全量构建与校验命令

```bash
# 1. 校验仓内固定的 Frontend Standard v1.0.0 完整性与对比度/结构断言
(cd docs/frontend-standard && sha256sum -c MANIFEST.sha256)
python3 docs/frontend-standard/validate.py

# 2. 公开仓库敏感信息与净空扫描
bash scripts/check-hygiene.sh

# 3. 前端依赖安装、类型检查与生产构建（将由 Go embed 内嵌）
(cd web && npm ci && npm run typecheck && npm run build)

# 4. 第三方许可证白名单与 THIRD_PARTY_NOTICES.md 同步门禁
go mod download
bash scripts/check-licenses.sh

# 5. Go 静态检查、竞态单元测试与单二进制静态构建
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go build -trimpath -o ./115deck ./cmd/115deck

# 6. 校验 Compose 模板并验证多架构容器构建
docker compose -f compose.yaml config -q
docker compose -f deploy/qnap-portainer-compose.yaml config -q
docker buildx build --platform linux/amd64,linux/arm64 .
```

如需对运行中的单容器或本地二进制执行端到端冷启动冒烟验收：

```bash
bash scripts/smoke-e2e.sh \
  --base-url http://127.0.0.1:8115 \
  --source-dir /sources/sample \
  --expect-mount-status ro
```

---

## 项目文档索引

- [技术架构设计方案](docs/design.md) — 已确认的 D1–D5 架构基线、六层架构与 SQLite 数据模型。
- [v0.2 盘库治理技术架构设计](docs/design-v0.2.md) — `002_insights.sql` 数据模型、双策略快照、五分类离线比对、命名深度体检与安全脚本、查重空间洞察与定时巡检设计。
- [REST API 与 SSE 契约](docs/api.md) — 完整 `/api/v1` 接口（含 `/api/v1/modules/insights/*`）、错误码边界与 SSE 事件流定义。
- [现网协议 Spike 核验报告（v0.1）](docs/protocol-spike.md) — 115 OpenAPI 与独立端 Cookie 协议细节与选型结论。
- [目录树快照协议 Spike 核验报告（v0.2）](docs/protocol-spike-v0.2.md) — `ListDir` 单页上限（`<= 1150`）、原生 `export_dir` 限制与双策略回退决策。
- [变更日志](CHANGELOG.md) — `v0.1.0` 正式记录与 `Unreleased`（v0.2）变更汇总。
- [第三方开源许可清单](THIRD_PARTY_NOTICES.md) — 基于 `go.mod` 与 `web/package-lock.json` 的全量依赖 SPDX 清单（v0.2 零新增依赖）。
- [Agent 与贡献者维护约定](AGENTS.md) — 仓库索引、安全红线与 Frontend Standard 约束。

---

## 开源协议

本项目基于 **[Apache License 2.0](LICENSE)** 开源发布。第三方依赖许可声明详见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。
