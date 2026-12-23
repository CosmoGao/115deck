# v0.4 云端文件管理双通道协议核验

## 核验边界

本记录用于实现和复测 [fileops 设计](design-v0.4.md)。使用 Go `httptest`、合成响应和虚构 ID，未登录、读写或探测真实网盘。表中列出客户端实际发送和接受的契约，无法据此保证真实账号的授权、服务端保留期或未公开端点稳定性。

公开资料用于交叉检查路径与字段。[OpenAPI 接口目录](https://github.com/OpenListTeam/115-sdk-go/blob/main/const.go)和[回收站响应类型](https://pkg.go.dev/github.com/OpenListTeam/115-sdk-go#RbListResp)列出了开放平台路径、数字键回收项和分项还原状态。[按 ID 与按路径查询的区别](https://github.com/lzj0223/115-openapi-typescript/blob/main/src/api/file.ts)与[空数组兼容记录](https://github.com/OpenListTeam/OpenList/issues/2562)提示应区分查询方式和数据形态。[独立端接口目录](https://pkg.go.dev/github.com/jianxcao/115driver/pkg/driver#pkg-constants)用于比对 Web 端路径。工程不引入这些 SDK 或其代码。未获真实账号验证的部分以模拟契约为限，异常必须可识别并停止。

## 请求差异

OpenAPI 以 `proapi.115.com` 为基址，使用账号的 Bearer 访问令牌。独立端 Cookie 以 `webapi.115.com` 为基址，复用既有独立端凭据。GET 参数放查询串，POST 使用 `application/x-www-form-urlencoded`。单次写调用只接受一个十进制 ID。即便上游允许数组或逗号分隔，批次也由执行器逐条编排。

| 操作与能力位 | OpenAPI | 独立端 Cookie |
| --- | --- | --- |
| 详情 `FileInfo` | `GET /open/folder/get_info?file_id=<id>` | `GET /files/get_info?file_id=<id>`，明确未命中时查同 ID 目录，命中但缺少祖先时按下节实时补查 |
| 创建目录 `Mkdir` | 复用 `POST /open/folder/add`，`pid`、`file_name` | 复用 `POST /files/add`，`pid`、`cname` |
| 改名 `Rename` | `POST /open/ufile/update`，`file_id`、`file_name` | `POST /files/batch_rename`，`files_new_name[<file_id>]=<new_name>` |
| 移动 `Move` | `POST /open/ufile/move`，`file_ids`、目标 `to_cid` | `POST /files/move`，目标 `pid`、`fid[0]` |
| 移入回收站 `Recycle` | `POST /open/ufile/delete`，`file_ids`、原 `parent_id`，仅软删 | `POST /rb/delete`，原 `pid`、`fid[0]`，不传任何忽略警告参数 |
| 探测与列表 `RecycleList` | `GET /open/rb/list`，`offset`、`limit` | `GET /rb`，`offset`、`limit` |
| 单项还原 `RecycleRevert` | `POST /open/rb/revert`，`tid` | `POST /rb/revert`，`rid[0]` |

**永久禁止**实现或调用 `/open/rb/del`、`webapi.115.com/rb/del`、`webapi.115.com/rb/clean`，以及任何其他永久删除或清空回收站端点。单测递归扫描协议包生产源码，按路径段匹配并区分合法的软删路径。遇警告、锁定或能力缺失时不得换用破坏性端点。

## 详情与身份核对

OpenAPI 按 ID 的模拟成功响应如下，所有名称均为虚构。

```json
{
  "state": true,
  "data": {
    "file_id": "9007199254740993",
    "file_name": "demo.mkv",
    "file_category": "1",
    "size_byte": "24",
    "sha1": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
    "pick_code": "demo",
    "utime": "1700000010",
    "ptime": "1700000000",
    "paths": [
      {"file_id": "0", "file_name": "root"},
      {"file_id": "12", "file_name": "demo"}
    ]
  }
}
```

- `file_category=0` 表示目录，`1` 表示文件。优先读取 `utime`，无值时使用 `ptime`，按 Unix 秒转 UTC。ID 允许字符串或整数，始终保留十进制精度。不能以浮点数或显示路径代替身份。
- Cookie 兼容 `data` 单元素数组、对象以及目录详情顶层字段。文件读取 `file_id`、`cid`、`file_name`、`file_size`、`sha1`、`pick_code`、`path`。目录可用 `cid` 表示自身、`pid` 表示父目录。兼容短字段 `fid/n/s/sha/pc`。
- `paths[]` 或 `path[]` 归一为有序 `ancestors[]`，末尾若为自身则剔除。先比对所有显式父目录字段，再核对祖先链末项。Cookie 文件的 `cid` 必须与同时出现的 `parent_id`、`parent_cid` 和 `pid` 一致，目录的 `cid` 表示自身，必须与同时给出的 `file_id`、`fid`、`category_id`、`id` 以及外层回显的目录身份一致。多对象响应、身份不符、循环、父目录矛盾和未知文件大小均报错。单响应解析不推算祖先。OpenAPI 缺链时仍仅供查看，Cookie 补查后仍缺链时同样拒绝授权。
- 读取文件或目录详情时，先核对外层与单项对象的状态和业务码，单元素数组也逐项核对。即使文件字段完整，单项失败也不返回详情。遇风控码立即熔断，禁止继续补查或用于写前复核。
- 按 ID 查询时，明确成功且无冲突的空列表、已知缺失码（`430004` 或 `20018`）才归一为 `ErrNotFound`。Cookie 在文件未命中后仍须核对同 ID 的目录结果。无标识的空统计对象、空串、空对象、`null`、错误 ID、普通 HTTP 404、文本提示和目录列表未列出文件均不能证明目标缺失。空列表或缺失码伴随查询失败提示、未知错误结构时拒绝判定缺失。认证失效和风控提示优先处理，超时也不能视为缺失。
- 仅在明确成功的 Cookie 文件详情、目录详情或移入响应中兼容空串 `errno`，其他业务码仍须核对。移入的空串 `data` 仅代表无分项载荷，仍检查顶层回执 ID 和警告。HTTP 5xx 或传输失败保留请求断点并按同一标准读回。响应解析失败、警告或身份矛盾时停止，保留人工核对途径。
- SHA-1 去空白并转大写，缺失时 `checksum_available=false`。仅预览就缺失时可按文件 ID、父 CID、原名和字节数四元组复核。预览有 SHA-1 则写前必须五元组相符，另核对类型、祖先链与目标重名。

### Cookie 详情缺少目录链时的实时补查

`/files/get_info` 可以同时返回文件和目录，但只给直属父目录。旧版在此直接返回，导致即使逐层列目录能看到文件，详情与预览依然无法核实归属。以下两条虚构响应分别来自文件详情和同 ID 的 `/category/get`。

```json
{"state":true,"data":[{"fid":"21","cid":"11","n":"one.txt","s":24}]}
```

```json
{"state":true,"file_category":1,"file_name":"one.txt","size":"24 B","paths":[{"cid":"0"},{"cid":"10","name":"demo"},{"cid":"11","name":"input"}]}
```

该例用文件名交叉核对身份，目录链为 `0 → 10 → 11`，字节数取自首条响应。根对象、已有链的详情和查询失败均不启动补链。其余情况按以下顺序读取，取得有效链即停止。

1. 若详情尚未使用 `GET /category/get?cid=<id>`，先查该接口。文件和目录均可省略顶层 ID，`size` 可以是展示字符串。逐层核对业务状态、类型、ID、名称、已知提取码和 SHA-1，以及父目录。非空路径至少需 ID、名称、提取码、SHA-1 之一吻合，或尾项为自身。仅返回类型与父目录不足以印证身份。明确未命中或字段一致但无路径时继续。
2. 用列目录的相同参数请求 `GET /files`，指定直属父目录 `cid`、`offset=0`、`limit=1`。只读取面包屑。若回显 `cid` 或 `category_id`，必须与请求一致。目标自身不得出现在面包屑中。仅缺少路径或明确收到自然排序错误 `errNo=20130827` 且无风控、认证错误时继续。
3. 从直属父目录逐级读取实时详情，最多核对 128 个非根目录。每层必须是所查 ID 的目录。若中途获得完整上段，检查首尾及其与已访问节点没有交集后拼接。否则追溯到 `0` 后按根到父目录的顺序返回。

路径字段按单项 `paths`、单项 `path`、外层 `path`、外层 `paths` 的顺序取首个非空数组。跳过缺失、`null` 和空数组，遇非法类型即拒绝。节点 ID 不得重复，根只能在首位。节点显式给出的 `pid`、`parent_id`、`parent_cid` 须一致，根的父 ID 为 `0`，其余各跳须指向上一项。忽略不表示父目录的 `p_cid`。详情末项为自身时，先核对父子关系再剔除，允许目标文件自身标注为文件。保留的每个祖先节点可以省略类型，若提供 `file_category` 或 `fc`，各字段必须均为目录类型 `0`。补查得到的链必须从 `0` 到已知直属父目录。

父目录或更高祖先不存在时保留目标详情和空数组，由授权层返回 `ancestor_verification_unavailable`，避免回收流程误判目标已删除。身份冲突、跳变、循环或超限返回 `ErrInvalidFileResponse`。每次追加读取均在原 Cookie 通道用 `WaitExtra` 申请账号配额，发前复查熔断，锁定计划还复查原通道。认证失效、风控、取消、重定向及其他请求错误立即中止。客户端路径和本地快照均不参与归属校验。

在仓库根目录运行 `go test -race -count=1 ./internal/mcp -run 'Test(CookieAncestorTransports|CookieFileAncestorRejectsPreview|AncestorDenials|CookieMoveAfterPreview)'`，可复测七项详情、两批预览、未选文件保留、回收站锁定、授权越界及预览后源文件移动。REST、MCP HTTP 和 stdio 共用同一模拟上游，预期上游写请求为零。

## 回收站和写回执

模拟列表可在顶层携带 `rb_pass`、`count` 与 `data` 数组，也可在 `data` 对象内提供元数据和数字键或 `list` 数组。例如：

```json
{
  "state": true,
  "data": {
    "rb_pass": 0,
    "count": "1",
    "0": {
      "id": "55",
      "cid": "12",
      "parent_name": "demo",
      "file_name": "demo.mkv",
      "file_size": "24",
      "sha1": "",
      "pick_code": "demo",
      "dtime": "1700000000"
    }
  }
}
```

1. 预览和每次回收前在原通道查首页一项。外层或列表元数据须给出 `rb_pass`，同时核验每条分项中出现的 `rb_pass`。单项解锁不能代替列表解锁。任一层为 `1` 即视为锁定，完全缺失或任一层非法均拒绝探测，内层 `0` 无法覆盖外层异常。先校验外层与内层状态和业务码。内层失败时即使返回空列表和 `rb_pass=0` 也拒绝操作，遇风控码立即熔断。
2. Cookie 回收分别检查顶层、`data` 和回执分项中的 `warn`、`warning`、`warn_code`。任何一项警告都不受其他零值影响。出现警告或未分类的业务拒绝时返回 `ErrRecycleWarning`，保留业务码，不自动重发。仅当外层明确成功且未见单项错误才返回写回执。两通道均逐层核对显式源文件 ID、原父 CID 和回收项 ID。只接受外层、单项 `data` 载荷和对应源文件 ID 的分项，额外嵌套或身份冲突须人工核对。请求返回成功仍需执行器回读实际位置。
3. 回收项 `id` 与源文件 ID 分离。分项中的 `file_id`、`fid` 可缺省，若给出则须为有效且相互一致的非零 ID。候选的源标识必须与原计划相符，不能代替回收项 ID。列表级源标识、多值标识和分项中的嵌套载荷均无法安全归属，拒绝核验。回执不含回收项 ID 时保持空值。未锁定的列表必须提供总数。同一层只能有 `data`、`list`、数字键中的一种列表来源。重复键、名称或大小别名冲突、分页与总数矛盾时拒绝生成摘要。完整翻页后以原父 CID、名称、大小、可用 SHA-1 和原请求时间窗口核实唯一新增匹配，并验证剔除该项后的全量 ID 摘要。无法唯一定位或超过上游保留期时交人工核对。
4. 还原只使用已记录并重新核实的回收项 ID。OpenAPI 要求该 ID 对应的单项对象明确成功，拒绝布尔值、空值、缺失状态和错误 ID。Cookie 可只返回顶层成功标志，若提供分项回执则按相同规则校验。即使顶层成功，形如 `{"state":true,"data":{"55":{"state":false,"errno":20004}}}` 的内层失败也必须上报。执行器复查原目录和名称，禁止强制覆盖。

## 通道路由与故障处理

`CloudProvider` 仍为六个方法。适配器另实现 `FileInfoProvider`、`CloudFileMutator` 与 `CloudRecycleProvider`。普通只读详情经 `accounts.InspectRemoteFile`、`Router.GetFileInfo` 和 `executeCapability` 执行，允许按原账号策略降级，最终凭据失效时调用 `MarkAuthExpired`。

计划使用 `Router.PinnedChannel(channel_planned)`。检查锁定通道的能力位和接口实现，列表、详情、建目录、改名、移动、移入、探测和还原全部使用同一执行器。首次调用经 `waitRiskQuota` 申请配额，目录补查与令牌刷新后的重试分别再申请一次。每次凭据就绪、HTTP 发送前都复查账号熔断状态、原通道及其能力。复查不重复扣减配额。取凭据期间若另一端触发熔断或原通道已失效，本次请求不会发出。账号路由被替换或移除后，旧通道引用失效。文件管理请求拒绝 HTTP 重定向，避免向计划外端点重放请求。遇错经 `handleRiskIfNeeded`。该执行器不运行恢复探测、不切通道、不重放不明结果。账号授权与计划确认由上层负责。

| 模拟条件 | 预期行为 |
| --- | --- |
| 未配置或策略已禁用，缺少具体能力 | 分别返回 `ErrChannelNotConfigured`、`ErrUnsupportedCapability`，不发出请求 |
| OpenAPI HTTP 401 或明确令牌过期 | 使用既有版本化令牌源在同一端刷新一次并重试，仍失效返回 `ErrAuthExpired`。Cookie 不复用此刷新流程 |
| HTTP 405、429，业务 911 | 映射为 `ErrRateLimited` 或 `ErrCaptchaRequired`，收到限流响应头即熔断，无需等待响应体。建目录等操作的风控业务码优先于成功标志。记录原因前移除上游原文，后续两端均被拦截 |
| 同名冲突、非法名称 | `ErrNameConflict`、`ErrInvalidName`，不覆盖、不自动改名 |
| 网络中断、协议不完整 | 保留故障分类，不透传上游私密文本。核对实际状态后才能决策是否补跑 |

在仓库根目录运行 `go test -race -count=1 ./internal/provider/... ./internal/accounts` 可复测两端请求参数、刷新次数、字段归一、异常分支、锁定通道、全局熔断、凭据过期处理和静态禁止端点断言。
