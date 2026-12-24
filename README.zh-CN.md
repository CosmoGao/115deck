# 115Deck

[English](README.md) | **简体中文**

[![License: Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-blue.svg)](LICENSE)

**115Deck** 是一款公开开源（`Apache-2.0`）、面向个人服务器与家庭 NAS（如 QNAP Portainer）自托管的 **115 网盘统一增值工作台**。项目以单容器轻量形态交付（**Go 1.24 + 纯 Go SQLite WAL + 内嵌 React 19 / TypeScript WebUI**），整合 115 OpenAPI 与独立端扫码 Cookie 双模认证守护、低风控原生 SHA-1 秒传与阿里云 OSS v2 分片续传同步引擎，以及零下载流量的 **盘库与治理（Insights）** 能力（云端目录树元数据快照、本地 vs 云端离线树比对、命名兼容性深度体检与安全 POSIX 修复脚本、云端 SHA-1 查重与空间冷热洞察、定时巡检与脱敏摘要通知）。

---

## 核心安全红线

1. **源目录强制只读挂载（`:ro`）与零写入红线**：所有本地源目录（覆盖单向同步、离线树比对与本地命名深度体检）均按只读（`:ro`）前提设计，115Deck 绝不在源目录执行创建、修改、重命名或删除操作。挂载状态仅通过读取 `/proc/self/mountinfo` 判定（零写文件探测）；若检测到源目录以可写（`rw`）挂载，WebUI 将醒目告警。命名体检生成的安全 POSIX 修复脚本仅限本地体检导出，绝不由容器自动执行，不硬编码宿主机路径，且默认处于 `--dry-run`（`DRY_RUN=1`）预演模式供宿主机人工核对。
2. **同步只增不删，盘库只读审计**。同步在 API 和 SQLite 两层锁定 `conflict_policy = skip_and_record`，同名异 SHA-1 文件只记入冲突队列。盘库基于元数据缓存审计。只有单独授权的[云端整理模块](#云端整理v04)可以在确认后修改选定的云端文件。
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

### v0.2.0（盘库与治理）已发布能力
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
  - **只读审计**。勾选比对条目仅向独立预览入口传递选中的条目 ID，审计本身不修改云端文件。
- **定时盘库巡检编排与飞书 / Webhook 脱敏摘要**：
  - 支持 Cron 定时盘库巡检计划（串联云端快照 → 可选离线比对 → 可选命名体检 → 可选空间洞察 → 脱敏通知）与热重载、重启自愈。
  - 通知渠道新增 `insights_patrol` 订阅，仅推送脱敏后的聚合计数与可回收容量，绝不泄露真实文件名、相对路径、`local_root` 路径或凭据。
- **WebUI「盘库与治理（Insights）」全功能页面**：
  - 通过 `/api/v1/capabilities` 动态发现，新增一级导航 `/insights`（快照 / 离线比对 / 命名体检 / 查重空间 / 定时巡检 5 大子视图）、总览盘库摘要卡与设置页巡检通知开关；v0.2 全程**零新增 Go/npm 依赖**，严格通过 `Frontend Standard v1.0.0` 静态与多视口浅深主题验收。

### v0.3.0 双向与开放

- **校验补全下载**。在 `/tasks` 选择单文件、远端目录，或从盘库比对结果导入「云端独有」项。队列默认并发 1、大文件优先，支持限速、暂停、断点续传与逐文件 SHA-1 复核。写入同一目标的任务各自保存断点，避免改写已通过校验的文件。
- **离线下载编排**。在 `/tasks?tab=offline` 选择账号与云端目录，逐行粘贴链接，提交后查看配额和远端进度。清理本地历史不会取消云端任务或删除文件。
- **自动化接入**。在 `/settings?tab=api-keys` 创建分级 API Key。CLI 和 MCP 复用同一个 `115deck` 程序，通过 HTTP 连接运行中的服务。两种 MCP 传输均按来源列出[创建下载任务的必填参数](docs/api.md#创建下载任务的参数)。

本地下载默认关闭，启用时需单独挂载可写卷。v0.3.0 的传输测试使用模拟上游，尚未验证真实 115 账号传输。

### v0.4.0 受控云端文件管理

[云端整理](#云端整理v04)默认关闭。在盘库比对结果或任务页选择文件，预览并确认计划后才能建目录、改名或移动。回收需单独授权并二次确认。原有 `read` 和 `operate` 密钥不会自动获得云端整理或回收权限。

### v0.4.1 修改已签发的 API Key 权限

管理员可在设置中调整密钥的权限、绑定账号和授权目录。客户端沿用原密钥，从下一次请求起使用新权限。升级本身不会扩大已有授权。

### v0.4.2 修复两个选择器中的目录对齐问题

远端目录选择器和下载单文件选择器中的文件夹图标与目录名现在都在名称列左侧对齐。长目录名、面包屑路径和确认按钮中的目录 ID（CID）可按需换行。选择逻辑保持不变。

### v0.4.3 修复 Cookie 通道目录链缺失与 MCP 预览超时

文件或目录详情缺少路径时，Cookie 通道会通过只读请求实时补查父目录。若仍无法核实目录归属，整理和回收预览会继续拒绝该项。`115deck mcp` 的 stdio 桥接每帧默认等待 60 秒，避免预览在限流等待期间被 CLI 的 30 秒默认超时提前中断。

### v0.4.4 修复 Cookie 通道回收核验，支持补查回执

Cookie 通道分别保留移入回执、按 ID 查询原文件和补查同 ID 目录的脱敏原因码。只有明确的未命中响应才能证明原文件不存在。单项回收计划若在记录回执前中断，可用原身份[在原计划上补查](docs/api.md#已有计划的安全补查)，核验通过后在本地补齐回执。两步均不写云端、不进入批次执行队列，也不会自动还原文件。

---

## 快速上手（Docker Compose）

**已有实例请先停服并[冷备份整个 `/data` 卷](#升级)。** 从 v0.4.3、v0.4.2、v0.4.1 或 v0.4.0 升级时仍使用 schema 4。请保留现有配置和挂载，仅替换镜像引用。

两份公开 Compose 模板默认使用 `latest`，云端文件管理默认关闭。下方新装示例使用 `v0.4.4` 标签。待 v0.4.4 正式发布后，升级时请从 [GitHub Releases](https://github.com/CosmoGao/115deck/releases) 对应的发布说明中复制 **Pinned multi-arch image** 一项的完整镜像引用，其中包含不可变摘要。

1. 在宿主机准备持久化数据目录与只读同步源目录，并赋予非 root 运行用户（`10001:10001`）对 `/data` 的写权限：

```bash
mkdir -p ./data ./sources/example
chown -R 10001:10001 ./data
```

2. 检查并按需修改根目录 [`compose.yaml`](compose.yaml)，务必确保所有待同步源目录均以 `:ro` 只读挂载：

```yaml
services:
  115deck:
    image: ghcr.io/cosmogao/115deck:v0.4.4
    container_name: 115deck
    restart: unless-stopped
    stop_grace_period: 20s
    user: "10001:10001"
    ports:
      - "127.0.0.1:8115:8115"
    environment:
      TZ: "Asia/Shanghai"
      DECK_DATA_DIR: "/data"
      # DECK_DOWNLOAD_DIR: "/downloads"
      # DECK_ENABLE_CLOUD_FILEOPS: "false"
      DECK_LISTEN_ADDR: ":8115"
      DECK_ALLOW_INSECURE_HTTP: "false"
      DECK_SHUTDOWN_TIMEOUT: "15s"
      DECK_LOG_LEVEL: "info"
    volumes:
      - ./data:/data
      - ./sources/example:/sources/example:ro
      # - ./downloads:/downloads:rw
    healthcheck:
      test: ["CMD", "/usr/local/bin/115deck", "healthcheck"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 10s
```

3. 启动容器并检查运行状态。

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
| `DECK_DOWNLOAD_DIR` | *（空）* | 否 | 仅启用校验补全下载时配置为独立读写挂载点 `/downloads`。 |
| `DECK_ENABLE_CLOUD_FILEOPS` | `false` | 否 | 开启云端文件管理流程，仍须配置账号策略并逐份确认计划。 |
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

即使启用了降级，云端整理计划也始终锁定预览时的通道。

---

## 校验补全下载与离线任务快速上手

1. **按需开启本地落盘**。先在宿主机创建空目录（标准模板使用 `./downloads`），并给运行用户（默认 `10001:10001`）读写权限。在标准或 [QNAP 模板](deploy/qnap-portainer-compose.yaml) 中同时取消 `DECK_DOWNLOAD_DIR: "/downloads"` 与 `:/downloads:rw` 卷的注释。始终保持 `/sources/*:ro`。在宿主机和容器内分别确认下载目录与 `/data`、`/sources` 及所有同步源均无重叠、嵌套或别名指向同一目录的情况。
2. 执行 `docker compose config -q && docker compose up -d`。在「下载与离线」确认卷已启用且隔离。漏挂独立卷时下载保持关闭，创建任务返回 `409 download_dir_unavailable`。未设置 `DECK_DOWNLOAD_DIR` 时返回 `409 download_dir_not_configured`。目标子目录只填相对路径，绝对路径、`..` 与逃逸符号链接会触发 `400 path_isolation_violation`。
3. 先用一个文件验证。下载通过 HTTP Range 从 `.115deck.part` 续传，只有完整文件的 SHA-1 与任务或上游提供的预期值一致时才原子提交。无法取得有效摘要时，文件项在请求 CDN 前以 `checksum_unavailable` 失败，保留已有断点。可等上游提供摘要后恢复任务，或带可信的 `--expected-sha1` 新建单文件任务。摘要不匹配时报告 `checksum_mismatch` 并清理损坏断点，重试从零开始。同名异哈希默认跳过并记录冲突，可改为带后缀保留副本。重启后可恢复中断任务。订阅 `download_task` 和 `offline_task` 可接收脱敏通知。
4. 只使用云端离线下载时无需启用本地卷。一次最多提交 50 条 `magnet:`、`ed2k://`、`http(s)://`、`ftp://` 或 `thunder://` 链接。服务仅在有活跃任务时低频查询远端进度，也可手动同步。

### 分级 API Key 与同二进制 CLI

在「设置 → API Key 与 CLI / MCP」签发默认 `read` 密钥，选好有效期并立即将一次性明文存入密钥管理器。每个调用方使用独立密钥，丢失时吊销并重新签发。

仅管理员可在列表中选择「修改权限」，且只能修改生效中的密钥。已吊销、已过期或绑定失效的密钥无法修改。保存后，新权限从下次请求起生效，变更会记入安全审计日志。密钥和到期时间不变，客户端无需重新配置。

通过密钥管理器将 `DECK_API_KEY` 注入当前客户端进程。以下命令可使用本机二进制，或在命令前加 `docker compose exec -T -e DECK_API_KEY 115deck` 并将程序名换为 `/usr/local/bin/115deck`。

```bash
export DECK_SERVER_URL=http://127.0.0.1:8115
115deck status --json
115deck accounts list --json
115deck download storage-status --json
115deck offline list --json
```

仅在受信任的自动化进程中换用显式授权的 `operate` 密钥。下列命令会创建任务，先将 `ACCOUNT_ID`、`PICK_CODE` 和 `LINK` 替换为自己的输入。`EXPECTED_SHA1` 应取自可信的原文件摘要，格式为 40 位十六进制。

```bash
115deck download create --account "$ACCOUNT_ID" --source file --pick-code "$PICK_CODE" --file-name sample.txt --expected-sha1 "$EXPECTED_SHA1" --dest-subdir restore
115deck offline submit --account "$ACCOUNT_ID" --cid 0 --url "$LINK"
```

### MCP Server

推荐默认使用 `read`。下例是支持 `mcpServers` 的客户端 stdio 配置，程序需在 `PATH` 中。占位符由客户端的安全配置替换，勿将真实密钥提交到仓库。

```json
{
  "mcpServers": {
    "deck-read": {
      "command": "115deck",
      "args": ["mcp", "--server", "http://127.0.0.1:8115"],
      "env": { "DECK_API_KEY": "<READ_KEY>" }
    }
  }
}
```

Streamable HTTP 客户端可直接配置下列地址与请求头。跨主机请使用 HTTPS。默认接入填 `Bearer <READ_KEY>`。仅当确需受控触发时，给独立客户端配置如下 `operate` 示例。

```json
{
  "url": "http://127.0.0.1:8115/api/v1/mcp",
  "headers": { "Authorization": "Bearer <OPERATE_KEY>" }
}
```

两种传输共用权限检查。`initialize` 后用 `tools/list` 检查工具范围。v0.4 中 `read` 可见 13 个只读工具，包括 `deck_get_status`，直接调用写工具返回 `-32003 insufficient_scope`。`operate` 增加 6 个触发工具，包括 `deck_submit_offline_task`。两级均不能改密、管理凭据、通知配置或 API Key，均无云端删改工具。吊销后下一次请求即返回 HTTP 401。

---

## 云端整理（v0.4）

[云端整理模块](docs/design-v0.4.md)在 WebUI、REST API、CLI 与 MCP 中使用相同的权限规则。集成测试使用临时数据库和模拟上游，覆盖 OpenAPI 与 Cookie 两个通道，**尚未在真实 115 网盘验证云端文件操作**。

### 按需开启四层授权

1. **部署开关**。默认不设置 `DECK_ENABLE_CLOUD_FILEOPS` 或保持 `false`，此时可只读核对文件和查看历史计划。启用时在 Compose 环境变量中设为 `"true"`，执行 `docker compose up -d 115deck` 重建服务。登录后查看 `GET /api/v1/capabilities` 的 `fileops_enabled`。改回 `"false"` 并重建即可关闭写入。
2. **账号策略**。管理员在「设置 → 云端整理策略」打开 `/settings?tab=fileops`，启用指定账号，限定授权根目录 ID（CID）、动作和单批上限。根目录 `0` 覆盖整个网盘，需额外确认。回收与还原需单独开启 `allow_recycle`，默认关闭。
3. **调用方权限**。管理员在 `/settings?tab=api-keys` 为自动化客户端签发密钥，或从 v0.4.1 起修改生效中密钥的权限。将密钥绑定到单个账号和必要的目录。源和目标均须同时满足策略与密钥授权。建目录、改名和移动用 `cloud_organize`，回收和还原用 `cloud_recycle`，两者各自只隐含 `read`。仅有 `read` 或 `operate` 的密钥无法通过本模块写入（REST `403`，MCP `-32003 insufficient_scope`）。
4. **逐份确认**。在比对报告中明确勾选条目，或打开 `/tasks?tab=fileops`。预览仅在本地保存计划，不写云端。核对源、目标、冲突、拟建目录 `planned_mkdirs`、同目录保留项 `preserved_siblings` 和锁定通道 `channel_planned`。仅原调用方可在有效期内（默认 30 分钟）用原摘要 `plan_digest` 确认。重复提交同一次确认时沿用相同幂等键。

### 用 CLI 或 MCP 预览单个文件

按上文方式注入具有对应权限的 `DECK_API_KEY`。将以下虚构示例保存为 `items.json`。只移动文件 `1001`（`ep01_cutA.mkv`），另一版本、字幕、海报和元数据均保留原位。若目标目录缺失，策略还需允许 `mkdir`。

```json
[
  {"action":"move_and_rename","file_id":"1001","target_root_cid":"10","target_rel_path":"Season 01/Demo Show - S01E01.mkv"}
]
```

```bash
115deck fileops inspect --account-id demo --file-id 1001 --json
115deck fileops preview --account-id demo --items-file items.json --json
```

**下一条命令会写入云端。** 核对预览后，将返回的计划 ID 和摘要分别赋给 `PLAN_ID` 和 `PLAN_DIGEST`。CLI 会根据摘要生成可复用的执行幂等键。

```bash
115deck fileops execute --plan-id "$PLAN_ID" --digest "$PLAN_DIGEST" --confirm --json
115deck fileops status --plan-id "$PLAN_ID" --items --json
```

Cookie 通道可能需要逐级核实目录归属，每次补查都计入账号限流。`115deck mcp` 的 stdio 桥接每帧默认等待服务端响应 60 秒，其他 CLI 命令默认 30 秒。目录较深或批量较大时，可用 `115deck mcp --timeout 2m` 延长等待时间，并检查 MCP 客户端自身的超时设置。

使用 Streamable HTTP 或 `115deck mcp` stdio 桥接时，初始化后发送以下请求即可预览相同操作。

```json
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"deck_preview_cloud_fileops","arguments":{"account_id":"demo","items":[{"action":"move_and_rename","file_id":"1001","target_root_cid":"10","target_rel_path":"Season 01/Demo Show - S01E01.mkv"}]}}}
```

用 `deck_get_fileops_plan` 逐页读完清单，直到 `has_more=false`。确认后将 `plan_id`、`plan_digest` 和 `idempotency_key` 传给 `deck_execute_cloud_fileops`。REST 入口为 `POST /api/v1/modules/fileops/plans`，再用摘要和幂等键调用 `POST /api/v1/modules/fileops/plans/{id}/execute`。分页、取消和逐项结果见 [API 契约](docs/api.md)。

### 写前复核、回收还原与重试

- OpenAPI 使用开放平台文件和回收站接口。Cookie 在文件查询未命中时补查目录，批量接口每次只传一个文件。[两个通道](docs/protocol-spike-v0.4.md)均锁定预览通道，缺少能力时拒绝操作，限流时计划进入 `paused_risk`，不会自动切换通道。
- 每次写入前复核祖先链、文件 ID、父目录 CID、名称、大小与可用的 SHA-1。若 `checksum_available=false`，则要求前四项文件属性一致。来源变化或目标重名时跳过。核对逐项结果后，用 `115deck fileops retry-failed --plan-id "$PLAN_ID" --confirm` 仅补跑失败或中断的步骤。移动成功后改名失败，重试只补改名。
- **回收**另需 `confirm_recycle=true` 和与预览一致的 `expected_recycle_count`（CLI 使用 `--confirm-recycle --recycle-count N`）。回收站不可读或有密码锁（`rb_pass=1`）时拒绝回收。成功后及时核对 `recycle_item_id` 和 `recovery_hint`。禁止永久删除和清空回收站。
- **回收后缺少还原入口**时，请保留原计划。用原主体调用 MCP 工具 `deck_verify_cloud_recycle_receipt`，传入 `plan_id` 和 `mode=check`。仅在 `can_apply=true` 时用 `mode=apply` 重新核验并补齐本地回执。两步均不写云端。证据不足时，请在保留期内通过官方客户端核对，避免重复移入或用通用重试试探。详见[已有计划的安全补查](docs/api.md#已有计划的安全补查)。
- **单项还原**使用**本地计划明细**的 `item_id` 执行 `115deck fileops revert --plan-id "$PLAN_ID" --item-id "$ITEM_ID" --confirm`。服务会重新核验本地回收凭据与回收站记录是否匹配、原目录是否仍获授权、原文件名是否可用。全部通过后才能还原。

---

## v0.4.4 停服冷备份、升级与回退

- **从 v0.4.3、v0.4.2、v0.4.1 或 v0.4.0 升级**时，数据库保持 schema 4，保留已有断点。无新增迁移或依赖，不扩大权限，也不改变默认开关。已有密钥的权限、账号和目录绑定保持不变。
- **从 v0.3 或更早版本升级**。启动时按序补齐缺失的迁移。即使云端整理关闭，`004_v04_fileops.sql` 仍会将 schema 3 升级到 4。账号、加密凭据、同步任务、比对、下载、离线历史与 API Key 均保留。数据库仅支持前向迁移。

### `/data` 目录关键文件清单
- `115deck.db`、`115deck.db-wal`、`115deck.db-shm`：SQLite 主库与 WAL 日志/共享内存文件。
- `.master.key`（权限 `0600`）：未配置 `DECK_MASTER_KEY` 时自动生成的 32 字节 AES-256-GCM 主密钥。**切勿丢失**——丢失主密钥将导致数据库中已加密凭据与 `.enc` 备份无法解密。
- `auth_state.<account_id>.enc`：OpenAPI 滚动令牌应急密文双写备份。
- `115deck.lock`：单实例 `flock` 锁文件（重启时自动重建）。

### 升级

先暂停传输和定时调度，妥善保存原 Compose 配置、镜像摘要与外部 `DECK_MASTER_KEY`（如有）。以下示例使用 `./data` 绑定挂载和 GNU tar，需使用可保留属主的账号。将备份存放到仓库外受保护的位置。停服后备份整个卷，包括隐藏文件和仍存在的 WAL/SHM，再将归档与停服后的数据卷逐项比对。如有差异，先排查再升级。

```bash
set -e
umask 077
backup="../115deck-data-$(date +%Y%m%d-%H%M%S).tar.gz"
docker compose stop 115deck
tar -cpzf "$backup" -C ./data .
tar -dzf "$backup" -C ./data
```

在现有 Compose 配置中仅修改 `image`，使用正式发布的多架构镜像不可变摘要固定 v0.4.4（`ghcr.io/cosmogao/115deck:v0.4.4@sha256:<digest>`）。保留原来的主密钥、网络、环境变量（包括 `DECK_ENABLE_CLOUD_FILEOPS` 原设置）、`/data` 卷、所有只读源挂载（`:ro`）和已配置的独立下载卷。两份公开模板均默认关闭云端文件管理，请勿用模板覆盖现有配置。

```bash
docker compose config -q
docker compose pull 115deck
docker compose up -d --wait 115deck
docker compose exec -T 115deck /usr/local/bin/115deck healthcheck
curl -fsS http://127.0.0.1:8115/api/v1/health
```

确认健康接口返回 `status=ok`、`version=0.4.4`、`db.schema_version=4`、`db.journal_mode=wal` 和 `lock.held=true`。登录后核对 `GET /api/v1/capabilities` 返回的 `fileops_enabled` 与原配置一致（默认 `false`）。核对账号、同步任务、比对、下载、离线历史和密钥权限后再恢复调度。

**如果旧版单项回收计划缺少回执**，先核对原计划是否已确认执行、状态为 `failed` 或 `interrupted`，且保留 `recycle_requested` 或 `recycled_pending_verification` 断点。

1. 用仍有回收权限的原管理员身份或原密钥，通过[补查接口或 MCP 工具](docs/api.md#已有计划的安全补查)对原计划执行只读检查 `mode=check`。
2. 仅在 `can_apply=true` 时用 `mode=apply` 重新核验。确认返回 `applied=true` 后，重读原计划，核对 `recycle_item_id` 和 `recovery_hint.revert_endpoint`。两步均不写云端，还原须另行确认。
3. 核验未通过时保留原断点。即使只有一个候选项，后续回收也可能改变剔除该项后的全量 ID 摘要。请在保留期内通过 115 官方客户端核对，避免重复移入或用通用重试试探。

### 确定性回退

恢复冷备会撤销备份后的权限修改和密钥吊销操作，也会丢失这段时间内新增的单项还原记录。将 `backup` 指向升级前的完整归档。先暂停客户端访问并停服，移开并保留升级后的数据，再将归档完整还原到空目录。回退到 v0.3 或更早版本时，禁止用旧程序打开 schema 4 数据库。

```bash
set -e
docker compose stop 115deck
tar -tzf "${backup:?}" >/dev/null
saved="../data-after-upgrade-$(date +%Y%m%d-%H%M%S)"
test ! -e "$saved"
mv ./data "$saved"
mkdir ./data
tar --numeric-owner -xpzf "$backup" -C ./data
tar -dzf "$backup" -C ./data
```

恢复原 Compose 配置，固定旧镜像摘要，恢复与备份匹配的主密钥。启动前核对属主和自动生成的 `.master.key` 权限（如有，应为 `0600`）。

```bash
set -e
docker compose config -q
docker compose up -d --wait 115deck
docker compose exec -T 115deck /usr/local/bin/115deck healthcheck
curl -fsS http://127.0.0.1:8115/api/v1/health
```

核对原版本、原 schema 和历史任务。回退至 v0.4.3、v0.4.2、v0.4.1 或 v0.4.0 时，健康接口应返回对应的原版本和 `db.schema_version=4`。恢复客户端访问前，复核密钥权限和吊销状态，必要时重新吊销密钥。单独保留 `/downloads` 卷，回退不会撤销已提交的云端任务或已执行的云端文件操作。如升级后滚动令牌已刷新，需重新授权对应账号。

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
go vet scripts/seed_v03_fixture.go
go test -race -count=1 ./...
CGO_ENABLED=0 go build -trimpath -o ./115deck ./cmd/115deck

# 6. 校验 Compose 模板并验证多架构容器构建
docker compose -f compose.yaml config -q
docker compose -f deploy/qnap-portainer-compose.yaml config -q
docker buildx build --platform linux/amd64,linux/arm64 .
```

在 Linux 上使用临时容器验证冷启动、卷隔离、CLI、MCP、升级及重启。需要 Python 3、GNU tar 和 OpenSSL。测试使用模拟上游和独立数据卷，禁止指向在用实例。`upgrade-v03` 和 `fileops` 模式要求 Linux 主机可直连 Docker 内部网桥。

```bash
docker build --build-arg VERSION=dev -t 115deck:smoke .
for mode in full downloads upgrade-v01 upgrade-v02 upgrade-v03 fileops; do
  bash scripts/smoke-e2e.sh --image 115deck:smoke --mode "$mode" || exit 1
done
```

---

## 项目文档索引

- [技术架构设计方案](docs/design.md) — 已确认的 D1–D5 架构基线、六层架构与 SQLite 数据模型。
- [v0.2 盘库治理技术架构设计](docs/design-v0.2.md) — `002_insights.sql` 数据模型、双策略快照、五分类离线比对、命名深度体检与安全脚本、查重空间洞察与定时巡检设计。
- [v0.3 技术架构](docs/design-v0.3.md) · [下载与离线协议核验](docs/protocol-spike-v0.3.md)
- [v0.4 云端文件管理架构](docs/design-v0.4.md) · [双通道协议核验](docs/protocol-spike-v0.4.md) · [OpenAPI 3.1](docs/openapi.yaml)
- [REST API、MCP 与 SSE 契约](docs/api.md) — 完整 `/api/v1` 接口（含 `/api/v1/modules/insights/*`）、错误码边界与 SSE 事件流定义。
- [现网协议 Spike 核验报告（v0.1）](docs/protocol-spike.md) — 115 OpenAPI 与独立端 Cookie 协议细节与选型结论。
- [目录树快照协议 Spike 核验报告（v0.2）](docs/protocol-spike-v0.2.md) — `ListDir` 单页上限（`<= 1150`）、原生 `export_dir` 限制与双策略回退决策。
- [变更日志](CHANGELOG.md) — 历次版本说明与变更对比。
- [v0.4.4 发布核验记录](docs/releases/v0.4.4.md) — 固定镜像摘要、双架构下载校验、Cookie 回收核验及通过 REST 和 MCP 补查 v0.4.3 计划回执的测试结果。
- [v0.4.3 发布核验记录](docs/releases/v0.4.3.md) — 固定镜像摘要、双架构下载校验、Cookie 目录链补查、MCP stdio 超时及升级回退测试结果。
- [v0.4.2 发布核验记录](docs/releases/v0.4.2.md) — 固定镜像摘要、双架构下载校验、目录与单文件选择器对齐及升级回退测试结果。
- [v0.4.1 发布核验记录](docs/releases/v0.4.1.md) — 固定镜像摘要、双架构下载校验、密钥权限与升级回退测试结果。
- [v0.4.0 发布核验记录](docs/releases/v0.4.0.md) — 固定镜像摘要、双架构下载校验与升级测试结果。
- [第三方开源许可清单](THIRD_PARTY_NOTICES.md) — 基于 `go.mod` 与 `web/package-lock.json` 的全量依赖 SPDX 清单（v0.4 零新增依赖）。
- [Agent 与贡献者维护约定](AGENTS.md) — 仓库索引、安全红线与 Frontend Standard 约束。

---

## 开源协议

本项目基于 **[Apache License 2.0](LICENSE)** 开源发布。第三方依赖许可声明详见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。
