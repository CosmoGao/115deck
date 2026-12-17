# 115Deck 现网协议 Spike 核验报告

> 状态：**已完成核验（v0.1 基线）** · 许可证边界：全链路仅允许 D1 宽松白名单（`Apache-2.0` / `MIT` / `BSD-2-Clause` / `BSD-3-Clause` / `ISC` 及公共领域许可）

## 1. 核验目标

在落地 115Deck 双模认证与统一 `CloudProvider` 协议层之前，对 115 开放平台（OpenAPI）与独立端扫码 Cookie 两条协议通道进行前置 Spike 核验，重点回答四个问题：

1. `OpenListTeam/115-sdk-go`（`Apache-2.0`）对当前 115 OpenAPI 接口的覆盖度、传递依赖许可证及并发刷新安全性是否满足 115Deck 的 `refresh_token` 四重防作废红线；
2. 现有 Go 115 Cookie 开源库（`deadblue/elevengo`、`SheltonZhu/115driver`）在许可证纯粹性、依赖体量、独立端扫码（`alipaymini`/`wechatmini`/`tv`/`qandroid`）与 `uplb.115.com/4.0/initupload.php` 兼容性上的取舍，与精简纯 Go 实现对比的工程性价比；
3. 115 OpenAPI 与 Cookie 通道在秒传初始化、二次区间校验（`sign_check`）、OSS STS / Callback 参数返回及限流错误码上的协议差异与统一映射方案；
4. 新增 Go 依赖的完整许可证核验结论。

---

## 2. 115 OpenAPI 通道与 `OpenListTeam/115-sdk-go` 核验

### 2.1 接口匹配度核验

对 `OpenListTeam/115-sdk-go`（最新标签 `v0.2.6`，`main` 分支最近提交日期 2026-07，`Apache-2.0` 协议）源码与 115 开放平台现行接口规范逐项比对：

| 业务能力 | 115 OpenAPI 现网端点 | `115-sdk-go` 覆盖情况 | 协议细节与解析注意事项 |
| --- | --- | --- | --- |
| PKCE 发起扫码 | `POST https://passportapi.115.com/open/authDeviceCode` | 已覆盖（`AuthDeviceCode`） | **差异点**：RFC 7636 与 115 开放平台规范要求 `code_challenge = base64url_nopad(SHA256(code_verifier))`；`115-sdk-go` 当前实现使用了 `base64.StdEncoding`（含 `+`/`/`/`=`） |
| 扫码状态轮询 | `GET https://qrcodeapi.115.com/get/status/` | 已覆盖（`QrCodeStatus`） | `status`: `0`=待扫码、`1`=已扫码待确认、`2`=已确认、`-1`=已过期、`-2`=已取消 |
| PKCE 换票 | `POST https://passportapi.115.com/open/deviceCodeToToken` | 已覆盖（`CodeToToken`） | 返回一次性滚动 `refresh_token`、`access_token`、`expires_in` |
| 刷新令牌 | `POST https://passportapi.115.com/open/refreshToken` | 已覆盖（`RefreshToken`） | `refresh_token` 刷新后旧令牌立即作废，必须由调用方单进程串行锁控 |
| 用户与空间配额 | `GET https://proapi.115.com/open/user/info` | 已覆盖（`UserInfo`） | `rt_space_info.all_total.size` / `all_use.size` 可能为数字或字符串，须用 `json.Number` 兼容解析 |
| 分页列目录 | `GET https://proapi.115.com/open/ufile/files` | 已覆盖（`GetFiles`） | `fc="0"` 表示目录、`fc="1"` 表示文件；返回含 `fid`、`fn`、`fs`、`sha1`、`pc`、`upt`/`uet` |
| 创建目录 | `POST https://proapi.115.com/open/folder/add` | 已覆盖（`Mkdir`） | 参数 `pid` + `file_name`；返回 `file_id` 与 `file_name` |
| 上传初始化（秒传/二次校验） | `POST https://proapi.115.com/open/upload/init` | 已覆盖（`UploadInit`） | `target` 格式为 `U_1_<cid>`；三态 `status`：`2`=秒传命中、`7`=需 `sign_key`/`sign_check` 二次区间 SHA-1 校验、`1`=需 OSS 上传；`callback` 字段无回调时可能返回空数组 `[]` 而非对象 `{}` |
| 获取上传 OSS STS | `GET https://proapi.115.com/open/upload/get_token` | 已覆盖（`UploadGetToken`） | 返回 `endpoint`、`AccessKeyId`、`AccessKeySecret`、`SecurityToken`、`expiration` |
| 断点续传换签 | `POST https://proapi.115.com/open/upload/resume` | 已覆盖（`UploadResume`） | 参数 `file_size`、`target`、`fileid`、`pick_code`，配合 `/open/upload/get_token` 续签 STS |

### 2.2 `OpenListTeam/115-sdk-go` 传递依赖许可证核验

| 模块 | 版本 | 许可证 | 是否符合 D1 白名单 |
| --- | --- | --- | --- |
| `github.com/OpenListTeam/115-sdk-go` | `v0.2.6` | `Apache-2.0` | 是 |
| `resty.dev/v3` | `v3.0.0-beta.1` | `MIT` | 是（但为 beta 预发布版） |
| `golang.org/x/net` | `v0.33.0` | `BSD-3-Clause` | 是 |

### 2.3 为何不直接以 `115-sdk-go` 作为运行时客户端

尽管 `OpenListTeam/115-sdk-go` 的接口映射与许可证均合规，但在 115Deck 场景下直接复用其 `Client` 存在四项工程缺陷：

1. **一次性 `refresh_token` 并发作废隐患（最严重）**：`sdk.Client` 将 `accessToken` 与 `refreshToken` 存为无锁结构体字段，且在 `authRequest()` 遇到业务码 `99` 或 `401*` 时自动并发调用 `c.RefreshToken(ctx)`。在高并发场景下不仅触发 Go data race，还会导致多个协程重复提交同一个一次性 `refresh_token` 造成账号掉线，与 115Deck 的四重防作废架构直接冲突。
2. **HTTP 状态码丢失，破坏风控熔断判定**：`sdk.Client` 仅基于 JSON 响应体中的 `state`/`code` 报错，未区分 HTTP `405` / `429`（应触发 `ErrRateLimited` 与全局熔断）及 HTTP `502` / `503` / `504`（应触发 `ErrOpenAPIUnavailable` 与双模降级）。
3. **PKCE `code_challenge` 编码偏差**：使用 `base64.StdEncoding` 而非 RFC 7636 标准 `base64.RawURLEncoding`。
4. **预发布依赖与测试注入不便**：依赖 `resty.dev/v3 v3.0.0-beta.1`，且全部 URL 为包级常量，不支持直接注入自定义 BaseURL 进行确定性 `httptest.Server` 测试。

**OpenAPI 选型结论**：参考上述已核验的官方 OpenAPI 契约，在 `internal/provider/openapi/` 中使用 Go 标准库 `net/http` 实现精简、无额外第三方依赖的原生 OpenAPI 适配器：
- 严格采用 RFC 7636 `base64url` 无填充 PKCE 计算；
- 适配器自身**不持有可写 `refresh_token`**，所有访问令牌获取与 401 单次受控刷新全部委托 `internal/auth.TokenManager`（经账号级互斥锁 + `token_version` Double-Check 串行执行）；
- 完整保留并映射 HTTP 状态码与业务错误码至统一错误体系。

---

## 3. 独立端扫码 Cookie 通道方案对比评估

对候选 MIT Go 库与精简纯 Go 协议实现进行逐项评估：

| 评估维度 | `SheltonZhu/115driver` | `deadblue/elevengo` (`v0.7.8`) | 精简纯 Go 协议实现（`internal/provider/cookie/`） |
| --- | --- | --- | --- |
| **许可证合规性** | **存在摩擦**：`LICENSE` 文件顶部附加针对特定组织的自定义 `SPECIAL NOTICE - POLICY STATEMENT`，GitHub SPDX 识别为 `NOASSERTION` | 纯 `MIT`（无附加条款） | 仓库原生 `Apache-2.0` |
| **依赖轻重** | **过重**：引入 30+ 直接/间接依赖（含 `cobra`、`viper`、`aliyun-oss-go-sdk` v3、`go-resty/v2`、`modelcontextprotocol/go-sdk`、`skip2/go-qrcode`、`pb/v3` 等） | 极轻：仅 1 个依赖 `filippo.io/nistec`（`BSD-3-Clause`） | 极轻：仅 Go 标准库 + `filippo.io/nistec`（`BSD-3-Clause`，用于常量时间 NIST P-224 ECDH） |
| **维护活跃度** | 活跃（2026-12 仍有提交） | 长期停更（最近提交 2024-12） | 随 115Deck 仓库内自维护，协议变更隔离于单包内 |
| **独立端扫码支持** | 支持 `alipaymini`/`wechatmini`/`tv`/`qandroid` | 支持 `alipaymini`/`wechatmini`/`tv`/`qandroid` | 原生支持 `alipaymini`（默认推荐）、`wechatmini`、`tv`、`qandroid` 及应急 Cookie 导入 |
| **`uplb/4.0/initupload.php` 兼容性** | 支持 `k_ec` 加密、`sign_check` 与 OSS 凭证 | 支持 `k_ec` 加密与 `sign_check`，但未传 `preid` 且 `status=2` 未回传 `file_id` | 完整支持 `preid` + `fileid` + `sig` + `token` + `k_ec`（P-224 ECDH / AES-128-CBC / 边界安全 LZ4 块解压）+ `sign_check` + OSS STS/Callback 提取与 `${sha1}` 占位符替换 |
| **无人值守守护可靠性** | 受庞大依赖与内部重试策略耦合 | **存在隐患**：1) `internal/impl/common.go` 对超时错误执行无上限死循环重试；2) 忽略 HTTP `405`/`429`/`5xx` 状态码；3) `New()` 构造时隐式发起线上版本请求；4) `ec115` 解密未校验 AES 块对齐与 LZ4 切片边界 | 完全受控：严格遵守 `context.Context` 取消、精准区分 HTTP `405`/`429`/`401`/`5xx`、构造零网络副作用、解密全链路严格长度与边界检查（零 panic） |

**Cookie 通道选型结论**：
- **否决 `SheltonZhu/115driver`**：因 `LICENSE` 自定义声明导致 `NOASSERTION` 风险及 30+ 重依赖膨胀，与 D1 轻量合规基线不符。
- **不直接引入 `deadblue/elevengo` 运行时**：避免其超时无限重试循环、HTTP 状态码丢失、长期停更及解密边界缺口带来的线上稳定性风险。
- **采用精简纯 Go 协议实现（`internal/provider/cookie/`）**：仅引入 `filippo.io/nistec`（`BSD-3-Clause`，零传递依赖）执行常量时间 NIST P-224 ECDH，其余 HTTP 传输、AES-128-CBC、CRC32 与严格边界检查的 LZ4 原始块解压全部基于 Go 标准库独立实现。

---

## 4. 关键协议细节备忘

### 4.1 独立端 Cookie 通道端点映射

| 原子能力 | 端点 | 核心参数与返回约定 |
| --- | --- | --- |
| 发起独立端扫码 | `GET https://qrcodeapi.115.com/api/1.0/{channel}/1.0/token` | `channel` 限定为 `alipaymini` / `wechatmini` / `tv` / `qandroid`；返回 `uid`、`time`、`sign`、`qrcode` |
| 轮询扫码状态 | `GET https://qrcodeapi.115.com/get/status/` | 查询参数 `uid`、`time`、`sign`、`_`；`data.status` 同 OpenAPI |
| 扫码换取 Cookie | `POST https://passportapi.115.com/app/1.0/{channel}/1.0/login/qrcode` | 表单 `account={uid}&app={channel}`；返回 `data.cookie`（`UID`、`CID`、`SEID`、可选 `KID`） |
| 用户信息与空间配额 | `GET https://my.115.com/?ct=ajax&ac=nav` + `GET https://webapi.115.com/files/index_info` | 分别获取 `user_id`/`user_name` 与 `space_info.all_total.size` / `all_use.size` |
| 分页列目录 | `GET https://webapi.115.com/files` | `aid=1&cid=<cid>&show_dir=1&fc_mix=0&o=user_ptime&asc=0&offset=<off>&limit=<lim>&format=json`；目录项 `fid` 为空且以 `cid` 标识目录 ID，文件项以 `fid` 标识文件 ID、`sha` 为 SHA-1 |
| 创建目录 | `POST https://webapi.115.com/files/add` | 表单 `pid`、`cname`；返回 `cid` 与 `cname` |
| 获取上传密钥 | `GET https://proapi.115.com/app/uploadinfo` | 返回 `user_id` 与 `userkey`（按账号内存缓存） |
| 上传初始化（秒传/二次校验） | `POST https://uplb.115.com/4.0/initupload.php?k_ec=<token>` | 表单含 `appid=0`、`appversion`、`userid`、`filename`、`filesize`、`fileid`、`preid`、`target=U_1_<cid>`、`sig`、`t`、`token` 及二次校验 `sign_key`/`sign_val`；请求体 AES-128-CBC 加密，响应体 CRC32 校验 + AES-128-CBC 解密 + LZ4 分块解压；返回 `status` `2`（秒传）/ `7`（二次校验）/ `1`（OSS 上传，需将 `callbackBody` 中 `${sha1}` 替换为大写全量 SHA-1） |
| 获取/续签 OSS STS | `GET https://uplb.115.com/3.0/gettoken.php` | 返回 `AccessKeyId`、`AccessKeySecret`、`SecurityToken`、`Expiration`，默认 Endpoint 为 `https://oss-cn-shenzhen.aliyuncs.com` |

### 4.2 双通道统一错误码映射

| 标准化错误 | OpenAPI 触发条件 | Cookie 触发条件 | 上层响应动作 |
| --- | --- | --- | --- |
| `provider.ErrAuthExpired` | HTTP `401`（受控刷新仍失败）、业务码 `99` / `401*` | HTTP `401`、业务码 `99` / `990001` / `40101017` | 标记对应凭据失效，通知告警；OpenAPI 模式视策略决定是否降级 |
| `provider.ErrRateLimited` | HTTP `405` / `429`、业务频控码 | HTTP `405` / `429`、业务频控码 | 触发 `internal/risk` 全局单账号熔断与指数退避（`1m → 5m → 15m → 60m`） |
| `provider.ErrCaptchaRequired` | 业务验证码/安全校验提示码 | 业务码 `911` 或风控验证提示 | 立即触发 `internal/risk` 全局熔断并发送告警 |
| `provider.ErrOpenAPIUnavailable` | HTTP `5xx`、连接超时/网络中断、开放平台维护码 | 不适用（仅 OpenAPI 通道触发） | 在 `openapi_preferred` 且 `allow_cookie_fallback=true` 时达到连续失败阈值后显式降级至 Cookie |
| `provider.ErrNameConflict` | 业务码 `20004`（同名已存在） | 业务码 `20004` | 由上层按冲突只记不覆盖策略处理 |
| `provider.ErrInvalidName` | 业务码 `20003` / `20022`（非法文件名） | 业务码 `20003` / `20022` | 阻断上传并记录命名问题 |

---

## 5. 本阶段新增 Go 依赖与许可证白名单审计

| 新增直接依赖 | 拟用版本 | 许可证 | 传递依赖 | 用途 | D1 合规判定 |
| --- | --- | --- | --- | --- | --- |
| `golang.org/x/time` | `v0.11.0` | `BSD-3-Clause` | 无 | `internal/risk` 全局单账号令牌桶限流（`rate.Limiter`） | **通过** |
| `filippo.io/nistec` | `v0.0.3` | `BSD-3-Clause` | 无 | `internal/provider/cookie` 常量时间 NIST P-224 ECDH 密钥交换 | **通过** |

### 合规红线核查确认
- 零 GPL / AGPL / LGPL / SSPL / MPL / `NOASSERTION` 运行时依赖；
- 全仓零硬编码第三方公共 `AppID`（OpenAPI `AppID` 仅由用户在运行时配置）；
- 文档与测试夹具零真实账号 Cookie / Token / 隐私文件名 / 私网地址。
