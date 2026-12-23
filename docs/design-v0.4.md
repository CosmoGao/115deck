# 115Deck v0.4 受控云端文件管理

## 范围与默认行为

`fileops` 是独立的 `DeckModule`，声明 `CapCloudFileOps`（`cloud_fileops`）。v0.4.0 默认关闭云端整理。模块已注册，仍可查询文件详情和历史计划。请登录后通过 `GET /api/v1/capabilities` 的 `fileops_enabled` 核对部署开关。模块元数据中的 `enabled` 仅表示路由已挂载。

本地源盘始终以 `:ro` 使用。同步 `sync` 仍只增不删、冲突只记录，`insights` 仍只读，离线比对不访问网络。`download` 仍写独立下载卷并校验 SHA-1，`offline` 仍只新增和查询任务。这些模块都不会自动提交整理计划。文件管理不重新上传、不覆盖、不批量改目录名，不提供永久删除或清空回收站能力。沿用 Go 1.24、无 CGO 的 SQLite WAL 和现有前端工具链，不引入新依赖。

## 四层授权

| 检查点 | 允许条件 | 拒绝行为 |
| --- | --- | --- |
| 部署 | 显式启用 `DECK_ENABLE_CLOUD_FILEOPS=true` | 默认关闭，已具备相应权限的调用方预览、执行、重试、还原返回 `409 fileops_disabled`，只读详情和历史仍可查询 |
| 账号 | 管理员启用 `cloud_fileops_policies`，设置数字根 CID、动作和批量上限。根 `0` 必须额外提交 `confirm_root_cid_zero=true` | 缺失、禁用、空白名单、解析失败或超限均拒绝。回收必须另外设置 `allow_recycle` |
| 调用方 | 管理员会话或绑定到单一账号和授权子树的 API Key。整理需要 `cloud_organize`，回收和还原需要 `cloud_recycle`，混合计划同时要求两者 | 旧 `read` / `operate` 零提权。校验凭据、账号、目录和逐项动作，任一授权缺失即拒绝，Bearer 失败不回退到会话 |
| 单次确认 | 预览与执行分离，确认绑定调用方、计划、摘要、有效期和幂等键。回收另核对确认标志和数量 | 不接受改写后的动作、换账号、换通道、过期计划或越权重试 |

管理员也要遵守总开关、账号边界和确认规则。策略只能由管理员会话设置。密钥授权与账号策略取动作和**子树交集**，例如策略允许根 `10`，密钥允许其下的 `12`，仅 `12` 子树有效。源文件和目标父目录分别检查真实 CID 链，目标目录自身也可命中授权根。严禁按显示路径前缀授权。缺少从 `0` 到直属父目录的可信链、链冲突或无法证明包含关系时，拒写并报告 `ancestor_verification_unavailable`。在每次执行、重试和还原时重查当前授权，预览快照不能替代授权。

## 数据模型与升级

`internal/db/migrations/004_v04_fileops.sql` 只新增下列五张表和对应索引。按版本在事务中应用，保留既有凭据、密钥、比对、下载与离线记录，不生成任何默认授权。新库和版本 1、2、3 的库最终均为版本 4，重复迁移跳过已应用版本。

```mermaid
erDiagram
    accounts ||--o| cloud_fileops_policies : "账号策略"
    accounts ||--o{ api_key_fileops_grants : "限定账号"
    api_keys ||--o| api_key_fileops_grants : "密钥授权"
    accounts ||--o{ fileops_plans : "执行账号"
    compare_runs o|--o{ fileops_plans : "可选来源"
    fileops_plans ||--o{ fileops_plan_dirs : "逐级建目录"
    fileops_plans ||--o{ fileops_plan_items : "逐项复核"
```

| 表 | 持久化内容与约束 |
| --- | --- |
| `cloud_fileops_policies` | 账号即主键，两项开关只接收 0 或 1，均默认 0。根、动作默认为空数组。批量默认 200，范围 1 至 2000 |
| `api_key_fileops_grants` | 密钥即主键，账号必填并建索引。记录目录、动作和时间，不存明文密钥。删除账号或密钥均级联清理 |
| `fileops_plans` | 记录调用方、摘要、锁定与实际通道、能力快照、保留项、回收标志、有效期、各阶段时间及七个非负计数。按账号时间、状态建索引。非空预览键和执行键分别在账号、调用方类型与 ID 内唯一。删除比对批次仅置空 `compare_run_id` |
| `fileops_plan_dirs` | 按深度排序，计划、根 CID 和相对目录联合唯一。存父 CID、目录名、建成 CID 和原因。状态限于 `planned / reused_existing / created / skipped / failed` |
| `fileops_plan_items` | 动作限于 `mkdir / rename / move / move_and_rename / recycle`。存来源编号、前像、目标、步骤、实况、通道与回收凭据。目录标志和校验值可用标志为布尔值，大小和尝试次数非负。按计划与序号、计划与状态建索引 |

账号删除级联清理策略与计划，计划删除级联清理目录与条目，仅涉及本地记录。条目的 `compare_item_id` 为来源快照编号，不依赖比对记录常驻。计划状态初始为 `previewed`，可进入 `running` 或 `expired`。执行可暂停为 `paused_risk`、取消为 `cancelled`、重启时标记 `interrupted`，正常终态为 `completed / completed_with_issues / failed`。条目从 `planned` 经 `running` 到 `succeeded / skipped / failed / needs_manual`，已成功回收项经核对还原后为 `reverted`。

升级前停服冷备完整数据卷及主密钥。回退程序版本时恢复同一时点的冷备，禁止修改历史迁移或删除版本记录。恢复本地库无法撤销上游操作，需另行核实云端现状。

## 从预览到执行

1. 接收显式 `items[]`，或从 `compare_run_id + compare_item_ids[] + target_root_cid` 读取**用户选中的**远端 ID 和已核实的本地相对路径。仅明确选择的多余文件可以回收。拒绝路径穿越、空名、非法分隔符和控制字符。
2. 取 `Router.ActiveChannel()`，用 `Router.PinnedChannel(ch)` 检查该通道能否覆盖整份计划，记录 `channel_planned`。聚合能力仅用于展示。预览只调用锁定通道的 `GetFileInfo`、分页 `ListDir` 和必要的 `ListRecycleBin`。仅将计划写入本地数据库，云端零写入。
3. 逐级列出缺失目录 `planned_mkdirs`，按根与相对路径去重。列出前后位置、动作、冲突、需人工处理原因和 `preserved_siblings` 保留摘要。只选 `ep01_cutA.mkv` 移至 `Season 01/ep01.mkv` 时，`ep01_cutB.mkv`、`ep01_cutA.srt`、`poster.jpg`、`tvshow.nfo` 全留原位。禁止按同集号、大小或相似度追加文件，禁止通过改名或移动整目录实现单文件整理。
4. 对账号、调用方、通道、有效期、有序条目及前像、目标、步骤、拟建目录、回收数量等不可变内容规范序列化，计算 `plan_digest = hex(SHA256(canonical_plan_json))`。动态进度不参与计算。默认 30 分钟过期。预览幂等键重复时核实输入一致再返回原计划。
5. 执行要求 `plan_id`、一致的 `plan_digest`、非空 `idempotency_key`。含回收时还要求 `confirm_recycle=true` 和与待回收项相等的 `expected_recycle_count`。用 `BEGIN IMMEDIATE` 原子校验状态和有效期，只有一人能将未过期计划从 `previewed` 改为 `running`。重复提交同一确认返回当前状态，幂等键不得复用于不同计划。提交事务后才发网络请求。
6. 按账号串行执行，默认并发为 1，遵守文件间隔和抖动。逐级复核目录，已有合法目录可复用，缺失目录逐级 `Mkdir` 后复查 CID。每一步写入前都在锁定通道重新获取源和目标，核实类型、授权链与同名占用。预览有 SHA-1 时严格匹配 `file_id + parent_cid + name + size + sha1` 五元组，校验值消失也跳过。仅当预览就缺 SHA-1 时才允许四元组复核。变化记 `source_changed`，越界记 `out_of_scope`。不以空值替代未知大小。

### 移动与改名

先检查最终目标。已存在同名文件或目录时跳过并记 `target_name_exists`，批次内多个动作指向同一目标时双方都记 `needs_manual / batch_duplicate_target`。对最终目标空闲的 `move_and_rename` 采取下表顺序。

| 中间位置占用 | 步骤 | 完成第一步后的断点 |
| --- | --- | --- |
| 目标目录无源名 | `move_then_rename` | `moved_pending_rename` |
| 目标目录已有源名，源目录无目标名 | `rename_then_move` | `renamed_pending_move` |
| 目标目录已有源名，源目录已有目标名 | 双碰撞，记 `needs_manual / double_name_collision` | 不执行，不造临时名 |

每步完成立即保存 `step_state`、`actual_parent_cid` 和 `actual_name`。第二步以已验证的中间态为复核基准。超时、崩溃或回执不明时先读实际位置，无法唯一判定则转人工处理。上游没有跨请求事务，写前检查仍有竞态窗口，遇重名直接停止。取消只停止后续动作。重试仅补跑失败项或风控、重启中断的未完成步骤，绝不重放成功、跳过或已还原的条目。

### 回收与受控还原

预览和每次移入前，使用原通道执行 `ListRecycleBin(0, 1)`。能力不足、探测失败或锁状态不明，返回 `recycle_recoverability_unconfirmed`。`rb_pass=1` 返回 `recycle_bin_password_locked`，禁止绕过。移入前记录回收站全量 ID 摘要、已匹配的旧项和请求时间。回收后须先确认原文件按 ID 未命中，再遍历回收站全量列表，用原父 CID、名称、大小、可用 SHA-1 和时间窗口排除旧项并唯一匹配。核对已知回执，剔除唯一候选后全量 ID 摘要须与原摘要相同，才记录 `recycle_item_id` 与 `recovery_hint`。无法唯一匹配时标记需人工处理，不重复回收。提示用户保留期取决于上游，到期前可在官方客户端回收站核对原位置并还原。

受控还原只接收本地计划和条目 ID。要求 `action=recycle`、`status=succeeded`、已核实的回收项 ID。重验开关、独立回收权限、账号策略、原目录授权链、同名冲突、回收站锁和入站记录。锁定原通道调用 `RevertRecycleBin`（`rb/revert`），核对结果与原位置，成功才记 `reverted_at`。禁止任意传入上游回收项 ID。整理回退依据为前像与实际位置，需要逆向操作时生成新计划重新确认。

## 统一入口与审计

除账号详情外，REST 路径均相对 `/api/v1/modules/fileops`。CLI 使用 `115deck fileops`，MCP 的 HTTP 和 stdio 复用同一服务端权限检查。WebUI 通过比对结果多选或工作台创建计划，在确认窗口展示摘要、数量与风险，订阅进度并分页核对明细。

| REST | MCP | CLI | 权限 |
| --- | --- | --- | --- |
| `GET /api/v1/accounts/{id}/files/{file_id}` | `deck_inspect_remote_file` | `inspect` | read，返回详情、通道、可执行动作和不可用原因 |
| `GET /policies/{account_id}`、`PUT /policies/{account_id}` | 无 | 无 | 读需 read，修改仅管理员会话 |
| `POST /plans` | `deck_preview_cloud_fileops` | `preview` | 对应动作权限 |
| `GET /plans`、`GET /plans/{id}`、`GET /plans/{id}/items` | `deck_get_fileops_plan` | `list / status` | read |
| `POST /plans/{id}/execute` | `deck_execute_cloud_fileops` | `execute --confirm` | 逐项权限与摘要确认 |
| `POST /plans/{id}/retry-failed`、`POST /plans/{id}/cancel` | `deck_retry_cloud_fileops_failed`、`deck_cancel_cloud_fileops` | `retry-failed --confirm / cancel` | 检查计划动作权限 |
| `POST /plans/{id}/recycle-receipt` | `deck_verify_cloud_recycle_receipt` | 无 | 原主体和独立回收权限，[只读检查或补齐本地回执](api.md#已有计划的安全补查) |
| `POST /plans/{id}/items/{item_id}/revert` | `deck_revert_cloud_recycle_item` | `revert --confirm` | 独立回收权限 |

未授权工具不出现在 MCP 列表，调用时再次校验。REST 权限不足返回 `403 insufficient_scope`，上游登录失效沿用 `409 upstream_auth_expired`。每次授权、确认、步骤和还原写脱敏 `audit_events`。受控计划明细保存核对所需的前像和回执，日志、诊断和通知均不复制明细。SSE 订阅 `fileops.plan_updated`。通知订阅键 `fileops` 对应 `fileops.plan_completed`、`fileops.plan_failed`、`fileops.item_reverted`，只输出固定文案和七项数值计数，不转发账号、文件名、路径、密钥、摘要或错误原文。

## 实施与验证顺序

1. 归档设计及[双通道模拟核验](protocol-spike-v0.4.md)，提供默认关闭开关、004 迁移、协议与通知。
2. 并行实现细粒度密钥授权和计划引擎、模块。通过调用方权限模型解耦。
3. 接入服务端、权限矩阵、MCP、诊断和 OpenAPI 3.1。
4. 并行实现 CLI 和 WebUI，验证两种主题与多视口交互。
5. 使用模拟上游验证单容器升级、重复提交、部分失败、风控及还原，更新部署模板、文档与合规检查。
