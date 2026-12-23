package cli

func rootHelpText() string {
	return `115Deck — 个人与家庭 NAS 115 网盘统一增值工作台 (CLI & MCP)

用法 (Usage):
  115deck                              启动 115Deck 服务端（兼容容器默认 ENTRYPOINT）
  115deck serve                        启动 115Deck 服务端
  115deck healthcheck                  执行容器健康检查
  115deck version [--json]             输出构建版本信息
  115deck [全局参数] <命令> [子命令] [参数]
  115deck <命令> [子命令] [全局参数] [参数]

全局参数 (Global Flags，可写在子命令前或后):
  --server <url>        服务端地址（环境变量 DECK_SERVER_URL，默认 http://127.0.0.1:8115）
  --api-key <key>       分级 API Key（环境变量 DECK_API_KEY，通过 Bearer 头发送，永不回显）
  --json                以结构化 JSON 输出至 stdout（便于脚本与 jq 管道消费）
  --timeout <duration>  单次 HTTP 请求超时（mcp 默认 60s，其他命令默认 30s）
  -h, --help            显示命令帮助

命令分组 (Commands):
  status                查看服务健康、SQLite WAL/Schema、当前 Key 权限、启用模块与 /downloads 隔离态
  accounts              账号摘要查询、远端目录浏览与探活（list / get / dirs / probe）
  sync                  单向增量同步查询与受控触发（summary / jobs / runs / issues / run / pause / cancel）
  insights              盘库治理：快照、离线比对、命名体检、查重空间与巡检
  download              校验补全下载：卷隔离态、任务队列与创建/暂停/恢复/取消
  offline               离线下载编排：汇总、配额、本地历史、远端只读列表、提交与同步（云端零删改）
  fileops               核对云端文件、预览整理与回收计划、确认执行、查询进度、重试、取消和还原
  mcp                   启动 stdio MCP 桥接（转发 stdin/stdout JSON-RPC 2.0 至 POST /api/v1/mcp）
  version               查看构建版本信息
  help [命令]           查看指定命令分组的详细帮助

退出码约定 (Exit Codes):
  0  成功
  1  运行错误或服务端错误
  2  命令行参数非法
  3  认证失败或权限不足（HTTP 401/403，例如需要 operate 权限或 WebUI 管理员会话）

安全说明:
  CLI 与 115deck mcp 严格经 HTTP + Bearer API Key 与运行中服务端通信，不直连 SQLite 数据库；
  云端文件管理默认关闭，仅 fileops 支持单独授权后的整理、回收与还原。read 和 operate 不含这些写权限。
`
}

func serveHelpText() string {
	return `用法: 115deck [serve]

启动 115Deck HTTP 服务与内嵌 WebUI，所有运行参数通过 DECK_* 环境变量配置。
无参数直接运行 115deck 与运行 115deck serve 行为完全一致。
`
}

func healthcheckHelpText() string {
	return `用法: 115deck healthcheck

根据 DECK_LISTEN_ADDR 探测本机 /api/v1/health 接口：
  - 返回 HTTP 200 时退出码为 0
  - 请求失败或返回非 200 时向 stderr 输出错误并退出 1
`
}

func versionHelpText() string {
	return `用法: 115deck version [--json]

输出 115Deck 构建版本、Git Commit、构建时间与 Go 运行时版本。
  --json  以 JSON 对象输出版本信息
`
}

func statusHelpText() string {
	return `用法: 115deck status [全局参数]

查询 /api/v1/health 与 /api/v1/capabilities，展示服务版本、数据库 WAL/schema 状态、
当前 API Key 权限范围（read / operate）、已启用模块与 /downloads 独立卷隔离状态。
`
}

func accountsHelpText() string {
	return `用法: 115deck accounts <子命令> [参数] [全局参数]

子命令 (Subcommands):
  list                                                                 列出所有 115 账号脱敏状态摘要 (read)
  get   --id <account_id>                                              查看单个账号脱敏详情 (read)
  dirs  --account <id> [--cid 0] [--offset 0] [--limit 100] [--only-dirs]  只读浏览远端 115 目录 (read)
  probe --account <id>                                                 触发账号探活并刷新配额 (operate)
`
}

func syncHelpText() string {
	return `用法: 115deck sync <子命令> [参数] [全局参数]

子命令 (Subcommands):
  summary                                                              查看同步汇总指标 (read)
  jobs                                                                 列出单向增量同步任务 (read)
  runs   [--job <id>] [--status <status>] [--page 1] [--page-size 20]  查看同步执行批次历史 (read)
  issues [--job <id>] [--type conflict|naming_blocked] [--include-acknowledged] [--page 1] [--page-size 50]
                                                                       查看同名冲突与命名阻断项 (read)
  run    --job <id>                                                    异步触发同步任务批次 (operate)
  pause  --job <id>                                                    暂停运行中的同步任务 (operate)
  cancel --job <id>                                                    取消运行中的同步任务 (operate)
`
}

func insightsHelpText() string {
	return `用法: 115deck insights <子命令> [参数] [全局参数]

子命令 (Subcommands):
  summary          [--account <id>]                                    查看盘库与治理总览摘要 (read)
  snapshots        [--account <id>] [--cid <cid>] [--status <st>] [--limit 50] [--offset 0]
                                                                       列出云端目录树快照历史 (read)
  snapshot-start   --account <id> [--cid 0] [--mode auto|paged_bfs|export_dir] [--root-path-display /] [--page-size 0]
                                                                       发起云端元数据快照 (operate)
  compares         [--account <id>] [--status <st>] [--limit 50] [--offset 0]
                                                                       列出离线目录树比对历史 (read)
  compare-items    --run <id> [--category matched|local_only|remote_only|conflict_sha1|moved_or_renamed] [--page 1] [--page-size 50] [--search <kw>] [--min-size 0]
                                                                       分页查看离线比对明细 (read)
  compare-start    --account <id> [--local-root <dir>] [--sync-job <id>] [--snapshot <id>] [--cid 0] [--remote-path-display /] [--verify-sha1=true] [--exclude <rule>]
                                                                       发起本地 :ro 与云端离线比对 (operate)
  naming           [--account <id>] [--source-type local|remote_snapshot] [--status <st>] [--limit 50] [--offset 0]
                                                                       列出 115 命名体检历史 (read)
  naming-start     --source-type local|remote_snapshot [--account <id>] [--local-root <dir>] [--sync-job <id>] [--snapshot <id>] [--cid 0] [--remote-path-display /] [--exclude <rule>]
                                                                       发起本地或云端命名深度体检 (operate)
  storage-overview --account <id> [--cid 0] [--min-size 0]             纯离线查询空间与 SHA-1 查重总览 (read)
  duplicates       --account <id> [--cid 0] [--min-size 0] [--page 1] [--page-size 20] [--search <kw>]
                                                                       纯离线分页查询 SHA-1 重复文件分组 (read)
  patrols          [--account <id>]                                    列出定时盘库巡检计划 (read)
  patrol-run       --id <patrol_id>                                    手动触发定时盘库巡检流水线 (operate)
`
}

func downloadHelpText() string {
	return `用法: 115deck download <子命令> [参数] [全局参数]

子命令 (Subcommands):
  storage-status                                                       查看独立 /downloads 卷隔离状态 (read)
  list         [--account <id>] [--status <st>] [--limit 50] [--offset 0]
                                                                       列出校验补全下载任务 (read)
  get          --id <task_id>                                          查看单个下载任务详情 (read)
  items        --id <task_id> [--status <st>] [--search <kw>] [--page 1] [--page-size 50]
                                                                       分页查看下载文件断点与 SHA-1 校验明细 (read)
  create       --account <id> --source file|dir [--pick-code <pc>] [--file-name <name>] [--cid <cid>] [--dest-subdir <dir>] [--conflict-policy skip_and_record|rename_with_suffix] [--rate-limit-kbps 0] [--concurrency 0] [--name <name>]
                                                                       创建单文件或云端目录校验补全下载任务 (operate)
  from-compare --run <compare_run_id> [--dest-subdir <dir>] [--conflict-policy skip_and_record|rename_with_suffix] [--rate-limit-kbps 0] [--concurrency 0] [--account <id>] [--name <name>] [--item-id <id>]
    省略 --item-id 时下载整批云端独有项。指定时须为正整数，可重复或用逗号分隔，不能留空。
                                                                       基于离线比对 remote_only 项创建批量补全下载任务 (operate)
  pause        --id <task_id>                                          暂停运行中的下载任务（保留 .115deck.part 断点） (operate)
  resume       --id <task_id>                                          从断点恢复暂停/中断/失败的下载任务 (operate)
  cancel       --id <task_id>                                          取消下载任务 (operate)
`
}

func offlineHelpText() string {
	return `用法: 115deck offline <子命令> [参数] [全局参数]

子命令 (Subcommands，严格遵循云端零删改红线):
  summary [--account <id>]                                             查看本地离线编排状态汇总 (read)
  quota   --account <id>                                               查询账号离线下载配额 (read)
  list    [--account <id>] [--status <st>] [--page 1] [--page-size 20] 分页列出本地离线编排历史（URL 已脱敏） (read)
  remote  --account <id> [--page 1]                                    只读查询 115 远端实时离线任务列表 (read)
  submit  --account <id> [--cid 0] [--target-path-display /] --url <u1> [--url <u2> ...] [--url-file <path>]
                                                                       批量提交离线下载链接（支持重复 --url 与 --url-file） (operate)
  sync    --account <id>                                               手动触发单账号远端离线状态对账同步 (operate)
`
}

func fileOpsHelpText() string {
	return `用法: 115deck fileops <子命令> [参数] [--json] [--server <url>] [--api-key <key>] [--timeout <duration>]

只读查询 (read)
  inspect --account-id <id> --file-id <fid>                实时核对详情、祖先目录、通道与可用操作
  list [--account-id <id>] [--status <状态>] [--limit <n>]  列出计划摘要
  status --plan-id <id> [--items [--status <状态>] [--page <n>] [--page-size <n>]]
    --items 同时查询明细和恢复指引，筛选只影响明细。页码从 1 开始，limit 和 page-size 默认 50，范围 1 至 200。
    status --json 返回计划摘要，加 --items 时返回 {plan, items, total, page, page_size}。

预览 (不写入云端，以下两种输入任选其一)
  preview --account-id <id> --items-file <path> [--idempotency-key <key>]
  preview --account-id <id> --compare-run <run_id> --item-ids <id1,id2,...> --target-root-cid <cid> [--action organize|recycle] [--idempotency-key <key>]
    比对只使用选中的正整数明细 ID，默认 organize。recycle 仅适用于 remote_only 条目。
    清单为 UTF-8 JSON 数组，最大 2 MiB，每批最多 2000 项，实际受账号上限约束。支持 mkdir、rename、move、move_and_rename、recycle。例如
    [{"action":"move_and_rename","file_id":"21","target_root_cid":"10","target_rel_path":"Season 01/demo.mkv"},
     {"action":"recycle","file_id":"22"}]
    也可用 target_parent_cid 和 target_name 指定目标。就地改名仅需 file_id 和 target_name。

确认和后续操作
  execute --plan-id <id> --digest <sha256> --confirm [--confirm-recycle --recycle-count <n>] [--idempotency-key <key>]
    先核对整份预览，使用原密钥和 64 位小写十六进制 plan_digest。涉及回收时须另行确认并填入预览的回收数。
    省略执行幂等键时按计划摘要生成。自定义幂等键为 1 至 256 字节，不含控制字符或首尾空白。
  retry-failed --plan-id <id> --confirm [--idempotency-key <key>]    仅重试失败或中断的步骤
  cancel --plan-id <id>                                             停止后续步骤，保留已完成的操作
  revert --plan-id <id> --item-id <item_id> --confirm                按计划明细 ID 将单项还原到原目录

通过 DECK_API_KEY 提供密钥。服务端默认 DECK_ENABLE_CLOUD_FILEOPS=false，关闭时仍可执行只读查询。
整理需要 cloud_organize，回收与还原需要 cloud_recycle，均受账号和目录授权限制。
`
}

func mcpHelpText() string {
	return `用法: 115deck mcp [--transport stdio] [--server <url>] [--api-key <key>] [--timeout <duration>]

启动纯 Go stdio MCP 桥接器（internal/mcp.StdioBridge），将 stdin/stdout 上的
JSON-RPC 2.0 帧经 Authorization: Bearer <key> 转发至目标 115Deck 服务端的
POST /api/v1/mcp 端点。

参数 (Flags):
  --transport <mode>    传输协议，仅支持 stdio（默认 stdio）
  --server <url>        115Deck 服务端地址（环境变量 DECK_SERVER_URL，默认 http://127.0.0.1:8115）
  --api-key <key>       分级 API Key（必填，或通过 DECK_API_KEY 提供；read 默认仅暴露只读工具）
  --timeout <duration>  每帧转发至 115Deck 服务端的 HTTP 超时（默认 60s）

约束:
  - stdout 严格仅输出合法单行 JSON-RPC 2.0 响应帧；
  - 所有启动检查、连接与鉴权错误均脱敏输出至 stderr，绝不回显明文 API Key。
`
}

func helpTextForTopic(topic string) (string, bool) {
	switch topic {
	case "serve":
		return serveHelpText(), true
	case "healthcheck":
		return healthcheckHelpText(), true
	case "version":
		return versionHelpText(), true
	case "status":
		return statusHelpText(), true
	case "accounts":
		return accountsHelpText(), true
	case "sync":
		return syncHelpText(), true
	case "insights":
		return insightsHelpText(), true
	case "download":
		return downloadHelpText(), true
	case "offline":
		return offlineHelpText(), true
	case "fileops":
		return fileOpsHelpText(), true
	case "mcp":
		return mcpHelpText(), true
	default:
		return "", false
	}
}
