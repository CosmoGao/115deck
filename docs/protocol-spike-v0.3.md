# 115Deck v0.3 协议与技术选型 Spike 核验报告

> 状态：**已完成核验（v0.3 双向与开放基线）** · 许可证边界：全链路仅允许 D1 宽松白名单（`Apache-2.0` / `MIT` / `BSD-2-Clause` / `BSD-3-Clause` / `ISC` 及公共领域许可） · 依赖增量：**零新增第三方依赖**

## 1. 核验背景与目标

115Deck v0.3 引入「校验补全下载（`download`）」、「离线下载/转存编排（`offline`）」与「分级 API Key / 同二进制 CLI / MCP Server」三大能力域。本报告记录四项协议选型与实现核验：

1. **115 OpenAPI 通道（`proapi.115.com`）** 的直链获取与离线任务新增/查询/配额协议细节、返回体兼容形态与零云端删改约束；
2. **115 独立端 Cookie 通道（`proapi.115.com` / `webapi.115.com` / `115.com`）** 的净室纯 Go M115 RSA/XOR 直链获取协议、`webapi` 兼容直链解析、`User-Agent` 签名绑定机制与离线任务签名/提交/列表协议；
3. **MCP Server 协议栈与双传输形态（Streamable HTTP + `stdio` 桥接）** 的技术选型与最小权限裁决结论；
4. **全链路依赖与 D1 宽松许可证白名单审计结论**。

---

## 2. OpenAPI 通道核验（`proapi.115.com`）

OpenAPI 通道全部业务请求沿用 `internal/provider/openapi.Client` 的受控鉴权管线：经 `internal/auth.TokenManager` 单进程串行读取 `Authorization: Bearer <access_token>`，遇 HTTP `401` 或业务令牌过期码（`99` / `401*`）单次持锁刷新重试；统一映射 HTTP `405`/`429`（`ErrRateLimited`）、业务码 `911`（`ErrCaptchaRequired`）与 `5xx`/超时（`ErrOpenAPIUnavailable`）。

### 2.1 直链下载（`GetDownloadURL`）

| 维度 | 协议规格与工程适配要点 |
| --- | --- |
| **端点与方法** | `POST https://proapi.115.com/open/ufile/downurl` |
| **请求头与表单** | `Authorization: Bearer <access_token>`、一致的 `User-Agent`；`application/x-www-form-urlencoded` 表单字段 `pick_code=<pick_code>` |
| **响应结构兼容** | 115 开放平台标准返回为 `data` 内以 `file_id` 为键的 map 嵌套结构：`{"<file_id>": {"file_name": "...", "file_size": 1024, "pick_code": "...", "sha1": "...", "url": {"url": "https://..."}}}`；适配器同时兼容 `url` 为纯字符串与扁平 `data: {"url": "...", "file_name": ...}` 形态 |
| **CDN 时效解析** | 解析下载直链查询参数中的 Unix 秒级过期时间戳（如 `t` / `Expires` / `expires`）填充至 `DownloadURLResult.ExpiresAt`，下载器在发起请求前检查剩余有效期，临近过期（5 秒内）重新取链 |
| **UA 强绑定与内存隔离** | **115 CDN 签名与取链 `User-Agent` 强绑定**（取链与后续 HTTP `GET`/`Range` 下载必须复用同一 `User-Agent`，否则上游返回 `403`）。适配器将请求所用 `User-Agent` 精确写入 `DownloadURLResult.Headers`；`Headers` 字段声明 `json:"-"`，**仅驻留内存、严禁落盘、入日志或序列化输出** |

### 2.2 离线下载（`AddOfflineTasks` / `ListOfflineTasks` / `OfflineQuota`）

| 能力 | 端点与方法 | 请求参数 | 响应解析要点 |
| --- | --- | --- | --- |
| **批量提交离线链接** | `POST https://proapi.115.com/open/offline/add_task_urls` | 表单 `urls`（多条链接以 `\n` 换行分隔）、可选 `wp_path_id`（目标目录 `cid`） | 解析 `data` 逐条结果数组 `[{state, code, message, info_hash, url}]`，同时兼容对象包装形态；原样返回逐条成功/失败明细供上层落库 |
| **分页查询离线任务** | `GET https://proapi.115.com/open/offline/get_task_list?page=<N>` | 查询参数 `page`（`>= 1`） | 解析 `page`、`page_count`、`count`、`tasks[]`（含 `info_hash`、`name`、`size`、`url`、`status`、`percentDone`、`file_id`、`wp_path_id`、`add_time`、`last_update`），支持 `data` 嵌套与顶层平铺两种形态 |
| **查询离线配额** | `GET https://proapi.115.com/open/offline/get_quota_info` | 无额外参数 | 解析 `count`（总量，兼容 `total`）、`used`（已用）、`surplus`（剩余，兼容 `remain`），缺失单一汇总字段时按 `total = used + remain` 一致性补齐 |

### 2.3 远端离线任务状态码统一映射

115 OpenAPI 与 Cookie 通道离线任务 `status` 整型状态码语义一致，统一由 `provider.NormalizeOfflineStatus` 规范化：

| 上游 `status` | `provider.OfflineTaskStatus` | 语义 |
| --- | --- | --- |
| `0` | `pending` | 已入队 / 分配中 |
| `1` | `downloading` | 离线下载进行中 |
| `2` | `completed` | 离线下载已完成 |
| `-1` | `failed` | 离线下载失败 |
| 其他值 | `unknown` | 未知状态（保留 `remote_status_code` 原值供排障） |

### 2.4 云端零删改红线声明（OpenAPI）

115 开放平台虽存在 `/open/offline/del_task`、`/open/offline/clear_task`、`/open/ufile/delete` 等删改端点，**115Deck 严禁在任何代码路径中声明、实现或调用此类端点**；`OfflineTaskProvider` 仅包含只读查询与新增提交三个方法，从接口层杜绝云端删改。

---

## 3. 独立端 Cookie 通道核验（`proapi.115.com` / `webapi.115.com` / `115.com`）

Cookie 通道继续沿用 `internal/provider/cookie.Client` 的独立端扫码凭据体系与统一错误码映射（HTTP `401` / 业务码 `99`/`990001`/`40101017` → `ErrAuthExpired`；HTTP `405`/`429` / 业务频控 → `ErrRateLimited`；业务码 `911` / 验证码提示 → `ErrCaptchaRequired`）。

### 3.1 直链下载与净室纯 Go M115 RSA/XOR 编解码

1. **主协议路径（`POST https://proapi.115.com/app/chrome/downurl?t=<unix>`）**：
   - 明文请求载荷为 `{"pickcode":"<pick_code>"}`，通过表单字段 `data=<encoded>` 发送，携带有效 `Cookie` 与固定 `User-Agent`（默认 `Mozilla/5.0 115Browser/27.0.5.7`）。
   - **M115 净室纯 Go 编解码（`internal/provider/cookie/m115.go`）**：
     - 全部基于 Go 标准库 `crypto/rsa`、`crypto/rand`、`math/big`、`encoding/base64` 净室实现，绝不拷贝非白名单上游源码；
     - **请求编码（`Encode`）**：生成 16 字节随机密钥 `K`，由 144 字节协议常量表派生 4 字节短密钥对明文执行按长度模 4 对齐的 XOR 变换 → 字节反转 → 以 12 字节客户端协议常量密钥执行第二轮 XOR → 将 `K || masked_plain` 按 117 字节分块使用 115 公开 1024-bit RSA 公钥（`e = 65537`）执行标准 `rsa.EncryptPKCS1v15` → Base64 编码；
     - **响应解码（`Decode`）**：对响应 `data` 字段 Base64 解码 → 严格校验密文长度与 128 字节 RSA 块边界 → 经 `math/big` 对每块执行公钥模幂运算 `c^e mod n` 并严格剥离 PKCS#1 填充 → 提取前 16 字节服务端随机种子 `S` 并校验剩余长度非负 → 派生 12 字节密钥执行 XOR → 字节反转 → 使用请求随机密钥 `K` 派生的 4 字节密钥执行还原 XOR，得到明文 JSON；
     - **安全与可测性**：全链路零 panic 边界检查（畸形 Base64、截断密文、非法填充、长度不足 `< 16` 均返回明确 error）；支持通过 `Config.M115Cipher` 注入测试 RSA 密钥对验证真实加解密往返，并通过 `Config.DisableDownloadCrypto` 开关支持明文 JSON 单元测试。
   - **响应结构解析**：明文 JSON 为 map 嵌套结构 `{"<file_id>": {"file_name": "...", "file_size": 1024, "pick_code": "...", "sha1": "...", "url": {"url": "https://..."}}}`（同时兼容 `url` 为纯字符串与扁平结构）。
2. **兼容协议路径（`GET https://webapi.115.com/files/download?pickcode=<pc>`）**：
   - 通过可配置开关 `Config.UseWebAPIDownload` 支持走 `webapi.115.com/files/download`，兼容解析 `file_url` / `url`（顶层或 `data` 嵌套）、`file_name`、`file_size`、`pick_code`、`sha1` 字段。
3. **CDN 签名 UA 强绑定与内存态 Header 隔离**：
   - Cookie 通道返回的 `DownloadURLResult.Headers` 精确携带取链所用的 `User-Agent` 及按需附带的内存态 `Cookie`；
   - 下载器在直接拉取 CDN 分片时必须原样复用 `User-Agent`（跨域重定向时保留 `User-Agent` 并剥离 `Cookie`），且 `Headers` 通过 `json:"-"` 杜绝落盘或泄露至日志/接口响应。

### 3.2 离线下载（`115.com` 签名握手 + `web/lixian` 接口）

| 步骤 | 端点与方法 | 请求参数 | 响应与协议要点 |
| --- | --- | --- | --- |
| **1. 获取签名与配额** | `GET https://115.com/?ct=offline&ac=space&_=<unix_ms>` | 查询参数 `ct=offline`、`ac=space`、`_=<ms>` | 返回 `sign`、`time`、可选 `uid`（缺失时安全回退提取 `CookieSet.UID` 中 `_` 前缀用户 ID）及离线配额字段（`quota`/`surplus`、`total`/`count`、`used`）；`OfflineQuota` 直接复用该端点 |
| **2. 批量提交离线链接** | `POST https://115.com/web/lixian/?ct=lixian&ac=add_task_urls` | 表单 `uid`、`sign`、`time`、可选 `wp_path_id`、`url[0]`..`url[n-1]` | 解析 `result[]` 逐条返回 `{state, errno/errcode, error_msg, info_hash, name, url}`，兼容单条响应与顶层错误码映射 |
| **3. 分页查询任务列表** | `POST https://115.com/web/lixian/?ct=lixian&ac=task_lists` | 表单 `uid`、`sign`、`time`、`page`（`>= 1`） | 解析 `page`、`page_count`、`page_row`/`page_size`、`count`、`total`（总配额）、`quota`（剩余配额）与 `tasks[]`（与 OpenAPI 统一归一化为 `provider.OfflineTask`） |

### 3.3 云端零删改红线声明（Cookie）

Cookie 通道同样**严禁实现或调用 `ac=task_del`、`ac=task_clear` 或任何云端文件删除/重命名端点**。

---

## 4. `Router` 双模能力聚合与风控收口契约

1. **`Capabilities()` 精准聚合**：
   - `openapi_only`：仅反映 OpenAPI 通道能力（`DownloadURL: true, OfflineTask: true, ExportDir: false`）；
   - `cookie_only`：仅反映 Cookie 通道能力（`DownloadURL: true, OfflineTask: true, ExportDir: true`）；
   - `openapi_preferred`：常规态以 OpenAPI 能力为基准，当且仅当 `allow_cookie_fallback == true` 且 Cookie 通道已配置时，合入 Cookie 的可选扩展能力（如 `ExportDir` 及任一主通道缺失的能力）；处于 `degraded_cookie` 降级态时返回 Cookie 通道能力。
2. **风控与降级纪律**：
   - `GetDownloadURL`、`AddOfflineTasks`、`ListOfflineTasks`、`OfflineQuota` 全部强制经 `waitRiskQuota(ctx)` 与 `handleRiskIfNeeded(err)`；
   - 遇到 `ErrRateLimited`（405/429）或 `ErrCaptchaRequired`（911）时立即触发全局单账号熔断（`StatusRiskPaused`），**严禁通过切换 Cookie 通道规避账号级风控**；
   - 仅当 `routing_mode == openapi_preferred` 且显式开启 `allow_cookie_fallback == true` 时，遇到 `ErrOpenAPIUnavailable`（达阈值）或 `ErrAuthExpired` 才允许显式降级至 Cookie，并定期探测 OpenAPI 恢复。

---

## 5. MCP Server 协议选型结论

对比引入外部 Go MCP SDK 与基于 Go 1.24 标准库净室实现 JSON-RPC 2.0 MCP Server：

| 评估维度 | 引入第三方 Go MCP SDK | 纯 Go 标准库实现（`internal/mcp`） |
| --- | --- | --- |
| **依赖与许可证增量** | 引入多项外部传递依赖，需持续跟踪协议演进与许可证合规 | **零新增第三方依赖**，100% 仓库原生 `Apache-2.0` |
| **协议覆盖与体量** | 包含大量资源/提示词/采样等 115Deck 暂不需要的抽象 | 精准覆盖 `initialize`、`notifications/initialized`、`ping`、`tools/list`、`tools/call`，兼容 `2025-03-26` 与 `2024-11-05` |
| **最小权限与安全审计** | 需额外适配中间件与工具裁剪钩子 | 原生与 `internal/authweb.Principal` 强绑定，`tools/list` 按 `read`/`operate` 精确裁剪，`tools/call` 服务端二次强检 |
| **双传输与 `flock` 兼容** | `stdio` 进程易陷入直连本地数据库竞争锁 | 服务端暴露 Streamable HTTP（`POST /api/v1/mcp`），同二进制 `115deck mcp` 通过 `StdioBridge` 转发至服务端，单真源权限裁决且彻底避免 `flock` 冲突 |

**选型结论**：采用**纯 Go 标准库实现 MCP JSON-RPC 2.0 Server**（服务端 Streamable HTTP + 同二进制 `115deck mcp` `StdioBridge`），零外部依赖、最小攻击面、权限单真源。

---

### 5.1 最终接入与可复现测试

- CLI 的 `DECK_SERVER_URL` 默认指向 `http://127.0.0.1:8115`。`115deck mcp` 要求提供 API Key，按行桥接 JSON-RPC。HTTP 通知返回空体 `202`，stdio 不输出通知响应。已鉴权的 `read` 调用写工具在 HTTP `200` 的 JSON-RPC 错误中返回 `-32003` 和 `data.code=insufficient_scope`。工具清单见[接口契约](api.md)。
- `go test ./internal/provider/... ./internal/download ./internal/offline` 覆盖双通道模拟响应、换链、Range、校验失败拒绝落盘和清理本地记录零上游调用。
- `bash scripts/smoke-e2e.sh --image 115deck:smoke --mode upgrade-v02` 使用[本地构建的镜像](../AGENTS.md)及临时 TLS 证书，将测试容器的 `proapi.115.com` 解析到回环。模拟端只接受预设接口，核对 6 字节断点续传、完整文件哈希与远端任务列表。上游返回 `sha1` 时，正确断点通过，损坏断点被清理。上游省略 `sha1` 时，任务显式指定可信摘要仍可续传，缺少预期摘要则在请求 CDN 前失败并保留断点。测试不访问真实账号，无法证明实时上游可用性。

## 6. 依赖与许可证合规审计结论

| 审计维度 | 核验结果 | 说明 |
| --- | --- | --- |
| **新增 Go 第三方依赖** | **0 个** | M115 RSA/XOR、双模下载/离线适配器、`003_v03_tasks.sql`、Range 下载器、离线编排器、分级 API Key、纯 Go MCP Server 与结构化 CLI 全部基于 Go 1.24 标准库与既有依赖实现 |
| **新增 npm 依赖** | **0 个** | WebUI 延续 React 19 + TypeScript + Vite + Tailwind CSS v4 精简基线 |
| **D1 宽松白名单合规性** | **100% 通过** | 零 `GPL` / `AGPL` / `LGPL` / `SSPL` / `EUPL` / `NOASSERTION` 依赖；`scripts/check-licenses.sh` 维持全绿 |
| **公开仓净空合规性** | **100% 通过** | 零硬编码公共 `AppID`、零私网地址、零本机绝对路径、零真实凭据或内部链接；`scripts/check-hygiene.sh` 全绿 |
