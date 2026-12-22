package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/buildinfo"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	"github.com/CosmoGao/115deck/internal/module"
	insightsmod "github.com/CosmoGao/115deck/internal/modules/insights"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/offline"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/server/fileopsapi"
)

func (s *Server) registerDefaultTools() {
	readOnlyHints := &ToolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   false,
	}
	operateHints := &ToolAnnotations{
		ReadOnlyHint:    false,
		DestructiveHint: false,
		IdempotentHint:  false,
		OpenWorldHint:   true,
	}

	// =========================================================================
	// 一、只读查询与盘库审计工具集（11 个，scope: read）
	// =========================================================================

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_get_status",
		Description: "获取 115Deck 服务健康状态、版本、SQLite/flock 状态、已启用模块、当前认证权限范围与 /downloads 下载卷隔离状态。",
		InputSchema: objectSchema(nil, nil),
		Annotations: readOnlyHints,
	}, s.toolGetStatus)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_list_accounts",
		Description: "列出所有 115 账号的脱敏状态摘要（包含通道、空间配额与风控状态；绝不含 AppID、Token 或 Cookie）。",
		InputSchema: objectSchema(nil, nil),
		Annotations: readOnlyHints,
	}, s.toolListAccounts)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_list_remote_dirs",
		Description: "只读浏览指定 115 账号的远端目录或文件条目列表。",
		InputSchema: objectSchema(map[string]any{
			"account_id": propString("115 账号 ID"),
			"cid":        propString("远端目录 CID，默认 0（根目录）"),
			"offset":     propInt("分页偏移量，默认 0", 0),
			"limit":      propInt("每页数量，默认 100，最大 200", 1),
			"only_dirs":  propBool("是否仅返回目录条目，默认 false"),
		}, []string{"account_id"}),
		Annotations: readOnlyHints,
	}, s.toolListRemoteDirs)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_get_sync_summary",
		Description: "获取单向增量同步汇总统计、脱敏同步任务列表（不含宿主机路径）与近期同步批次。",
		InputSchema: objectSchema(map[string]any{
			"include_jobs":      propBool("是否返回脱敏同步任务列表，默认 true"),
			"recent_runs_limit": propInt("返回近期同步批次条数，默认 10，最大 50", 0),
		}, nil),
		Annotations: readOnlyHints,
	}, s.toolGetSyncSummary)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_list_sync_issues",
		Description: "分页查询同步冲突（同名异哈希）与命名阻断项列表。",
		InputSchema: objectSchema(map[string]any{
			"job_id":               propString("可选按同步任务 ID 过滤"),
			"type":                 propEnum("问题类型筛选", []string{"conflict", "naming_blocked", "all"}),
			"include_acknowledged": propBool("是否包含已标记已知晓项，默认 false"),
			"page":                 propInt("页码，默认 1", 1),
			"page_size":            propInt("每页条数，默认 50，最大 200", 1),
		}, nil),
		Annotations: readOnlyHints,
	}, s.toolListSyncIssues)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_get_insights_summary",
		Description: "获取盘库与治理总览指标、近期云端元数据快照与脱敏巡检计划/批次摘要。",
		InputSchema: objectSchema(map[string]any{
			"account_id": propString("可选按 115 账号 ID 过滤"),
		}, nil),
		Annotations: readOnlyHints,
	}, s.toolGetInsightsSummary)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_get_storage_insights",
		Description: "基于离线元数据缓存只读查询云端空间总览、SHA-1 重复文件分组、目录容量 Top-N、类别占比与冷热分布（零上游网络请求）。",
		InputSchema: objectSchema(map[string]any{
			"account_id": propString("115 账号 ID"),
			"root_cid":   propString("子树根 CID，默认 0"),
			"section":    propEnum("查询板块，默认 all", []string{"all", "overview", "duplicates", "top_dirs", "types", "temperature"}),
			"parent_cid": propString("top_dirs 下钻父目录 CID，默认等于 root_cid"),
			"max_depth":  propInt("top_dirs 递归深度（1..5），默认 2", 1),
			"limit":      propInt("top_dirs 返回条数（1..100），默认 20", 1),
			"min_size":   propInt("duplicates/overview 最小文件字节数，默认 1", 0),
			"search":     propString("duplicates 文件名或路径关键词筛选"),
			"page":       propInt("duplicates 分页页码，默认 1", 1),
			"page_size":  propInt("duplicates 每页分组数，默认 20", 1),
			"ext_limit":  propInt("types Top-N 扩展名数量（1..100），默认 20", 1),
		}, []string{"account_id"}),
		Annotations: readOnlyHints,
	}, s.toolGetStorageInsights)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_get_compare_report",
		Description: "查询离线目录树比对历史批次，或按 run_id 查询单个批次详情与五分类分页筛选明细（已剥离宿主机路径）。",
		InputSchema: objectSchema(map[string]any{
			"run_id":     propString("可选比对批次 ID；提供时返回该批次详情及分页明细，省略时返回历史批次列表"),
			"account_id": propString("列表模式下按账号 ID 过滤"),
			"status":     propString("列表模式下按状态过滤"),
			"category":   propEnum("明细模式下按五分类过滤", []string{"matched", "local_only", "remote_only", "conflict_sha1", "moved_or_renamed"}),
			"search":     propString("明细模式下按相对路径关键词筛选"),
			"min_size":   propInt("明细模式下按最小字节数筛选", 0),
			"page":       propInt("明细分页页码，默认 1", 1),
			"page_size":  propInt("明细每页条数，默认 50，最大 200", 1),
			"limit":      propInt("列表模式返回批次数，默认 20", 1),
		}, nil),
		Annotations: readOnlyHints,
	}, s.toolGetCompareReport)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_get_naming_audit",
		Description: "查询 115 命名兼容性深度体检历史批次，或按 run_id 查询单个批次详情与异常明细（已剥离宿主机路径）。",
		InputSchema: objectSchema(map[string]any{
			"run_id":      propString("可选体检批次 ID；提供时返回批次详情与异常明细，省略时返回历史列表"),
			"account_id":  propString("列表模式下按账号 ID 过滤"),
			"source_type": propEnum("列表模式下按来源过滤", []string{"local", "remote_snapshot"}),
			"status":      propString("列表模式下按状态过滤"),
			"severity":    propEnum("明细模式下按严重级别过滤", []string{"error", "warning"}),
			"rule_code":   propString("明细模式下按规则编码过滤"),
			"fixable":     propBool("明细模式下按是否可自动修复过滤"),
			"search":      propString("明细模式下按路径关键词筛选"),
			"page":        propInt("明细分页页码，默认 1", 1),
			"page_size":   propInt("明细每页条数，默认 50，最大 200", 1),
			"limit":       propInt("列表模式返回批次数，默认 20", 1),
		}, nil),
		Annotations: readOnlyHints,
	}, s.toolGetNamingAudit)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_list_download_tasks",
		Description: "查询校验补全下载任务队列与 /downloads 隔离状态；传入 task_id 时同时返回单文件 SHA-1 校验与断点明细。",
		InputSchema: objectSchema(map[string]any{
			"task_id":    propString("可选下载任务 ID；提供时返回任务详情与单文件明细"),
			"account_id": propString("按 115 账号 ID 过滤"),
			"status":     propString("按任务状态（或明细状态）过滤"),
			"search":     propString("明细模式下按相对路径搜索"),
			"page":       propInt("明细分页页码，默认 1", 1),
			"page_size":  propInt("明细每页条数，默认 50，最大 200", 1),
			"limit":      propInt("列表模式返回任务数，默认 20，最大 100", 1),
		}, nil),
		Annotations: readOnlyHints,
	}, s.toolListDownloadTasks)

	s.registerTool(authweb.ScopeRead, ToolDefinition{
		Name:        "deck_list_offline_tasks",
		Description: "查询本地离线下载编排历史与聚合统计；传入 account_id 时可按需附带远端离线配额与只读远端任务进度（来源 URL 已脱敏）。",
		InputSchema: offlineQuerySchema(objectSchema(map[string]any{
			"account_id":     propString("可选按 115 账号 ID 过滤；查询配额或远端任务时必填"),
			"status":         propString("可选按本地编排状态过滤"),
			"include_quota":  propBool("是否同时查询远端离线配额（需提供 account_id），默认 false"),
			"include_remote": propBool("是否同时只读查询远端离线任务列表（需提供 account_id），默认 false"),
			"remote_page":    propInt("远端任务列表页码，默认 1", 1),
			"page":           propInt("本地历史页码，默认 1", 1),
			"page_size":      propInt("本地历史每页条数，默认 20，最大 100", 1),
		}, nil)),
		Annotations: readOnlyHints,
	}, s.toolListOfflineTasks)

	// =========================================================================
	// 二、受控触发工具集（6 个，scope: operate，严禁云端删改或高敏管理）
	// =========================================================================

	s.registerTool(authweb.ScopeOperate, ToolDefinition{
		Name:        "deck_trigger_sync",
		Description: "受控异步触发指定单向增量同步任务的一次执行批次（需 operate 权限；严格云端只增不删）。",
		InputSchema: objectSchema(map[string]any{
			"job_id": propString("同步任务 ID"),
		}, []string{"job_id"}),
		Annotations: operateHints,
	}, s.toolTriggerSync)

	s.registerTool(authweb.ScopeOperate, ToolDefinition{
		Name:        "deck_start_snapshot",
		Description: "受控异步启动指定 115 账号的云端目录树元数据快照扫描（需 operate 权限；仅读取元数据）。",
		InputSchema: objectSchema(map[string]any{
			"account_id":        propString("115 账号 ID"),
			"root_cid":          propString("扫描根 CID，默认 0"),
			"root_path_display": propString("根目录展示名，默认 /"),
			"mode":              propEnum("扫描策略模式，默认 auto", []string{"auto", "export_dir", "paged_bfs"}),
			"page_size":         propInt("每页目录项数量（50..1150），默认 1000", 50),
		}, []string{"account_id"}),
		Annotations: operateHints,
	}, s.toolStartSnapshot)

	s.registerTool(authweb.ScopeOperate, ToolDefinition{
		Name:        "deck_start_compare",
		Description: "受控异步启动本地 :ro 源目录与云端快照缓存的零流量离线比对（需 operate 权限；严格零写入源盘）。",
		InputSchema: compareSchema(objectSchema(map[string]any{
			"account_id":          propString("115 账号 ID"),
			"snapshot_id":         propString("可选指定云端快照 ID"),
			"sync_job_id":         propString("可选关联既有同步任务 ID 以继承本地源配置"),
			"local_root":          propString("可选本地只读目录（未传 sync_job_id 时必填）"),
			"remote_cid":          propString("远端根 CID，默认 0"),
			"remote_path_display": propString("远端展示路径"),
			"verify_sha1":         propBool("是否开启全量 SHA-1 比对，默认 true"),
			"exclude_rules":       propStringArray("可选自定义排除规则列表"),
		}, []string{"account_id"})),
		Annotations: operateHints,
	}, s.toolStartCompare)

	s.registerTool(authweb.ScopeOperate, ToolDefinition{
		Name:        "deck_start_naming_audit",
		Description: "受控异步启动本地 :ro 目录或云端快照的 115 命名兼容性深度体检（需 operate 权限；只读分析不改文件）。",
		InputSchema: namingSchema(objectSchema(map[string]any{
			"source_type":         propEnum("体检来源类型", []string{"local", "remote_snapshot"}),
			"account_id":          propString("远端体检账号 ID，可从快照或同步任务继承"),
			"snapshot_id":         propString("可选云端快照 ID"),
			"sync_job_id":         propString("可选关联同步任务 ID"),
			"local_root":          propString("可选本地只读目录（local 且未传 sync_job_id 时必填）"),
			"remote_cid":          propString("远端根 CID，默认 0"),
			"remote_path_display": propString("远端展示路径"),
			"exclude_rules":       propStringArray("可选排除规则列表"),
		}, []string{"source_type"})),
		Annotations: operateHints,
	}, s.toolStartNamingAudit)

	s.registerTool(authweb.ScopeOperate, ToolDefinition{
		Name: "deck_create_download_task",
		Description: "创建支持 SHA-1 校验与 Range 断点续传的补全下载任务（需 operate 权限，限独立 /downloads 卷，禁止覆盖同名异哈希文件）。" +
			"source_type 为 file 时必填 account_id、pick_code 和 file_name，为 dir 时必填 account_id 和 remote_cid，为 compare_remote_only 时必填 compare_run_id。",
		InputSchema: downloadTaskSchema(),
		Annotations: operateHints,
	}, s.toolCreateDownloadTask)

	s.registerTool(authweb.ScopeOperate, ToolDefinition{
		Name:        "deck_submit_offline_task",
		Description: "受控批量提交 115 离线下载/转存任务至指定目标目录（支持 magnet/ed2k/http(s)/ftp/thunder，严格云端零删改；需 operate 权限）。",
		InputSchema: offlineSubmitSchema(objectSchema(map[string]any{
			"account_id":          propString("115 账号 ID"),
			"url":                 propString("单条离线下载链接（与 urls 二选一）"),
			"urls":                propStringArray("批量离线下载链接列表（单次上限 50 条）"),
			"target_cid":          propString("目标 115 目录 CID，默认 0"),
			"target_path_display": propString("目标目录展示名，默认 /"),
		}, []string{"account_id"})),
		Annotations: operateHints,
	}, s.toolSubmitOfflineTask)
}

// 复合输入中的必填项取决于来源或查询模式。
func anyRequired(fields ...string) []any {
	branches := make([]any, 0, len(fields))
	for _, field := range fields {
		branches = append(branches, map[string]any{"required": []string{field}})
	}
	return branches
}

func compareSchema(schema map[string]any) map[string]any {
	schema["anyOf"] = anyRequired("local_root", "sync_job_id")
	return schema
}

func namingSchema(schema map[string]any) map[string]any {
	schema["oneOf"] = []any{
		map[string]any{"properties": map[string]any{"source_type": map[string]any{"const": "local"}}, "anyOf": anyRequired("local_root", "sync_job_id")},
		map[string]any{"properties": map[string]any{"source_type": map[string]any{"const": "remote_snapshot"}}, "anyOf": anyRequired("account_id", "snapshot_id", "sync_job_id")},
	}
	return schema
}

func offlineQuerySchema(schema map[string]any) map[string]any {
	var conditions []any
	for _, field := range []string{"include_quota", "include_remote"} {
		conditions = append(conditions, map[string]any{"required": []string{field}, "properties": map[string]any{field: map[string]any{"const": true}}})
	}
	schema["if"] = map[string]any{"anyOf": conditions}
	schema["then"] = map[string]any{"required": []string{"account_id"}}
	return schema
}

func offlineSubmitSchema(schema map[string]any) map[string]any {
	schema["oneOf"] = anyRequired("url", "urls")
	return schema
}

func downloadTaskSchema() map[string]any {
	schema := objectSchema(map[string]any{
		"account_id":          propString("115 账号 ID（file 和 dir 必填，compare_remote_only 可从比对批次继承）"),
		"source_type":         propEnum("下载来源类型", []string{download.SourceTypeFile, download.SourceTypeDir, download.SourceTypeCompareRemoteOnly}),
		"name":                propString("可选任务名称"),
		"pick_code":           propString("115 文件 pick_code（file 必填）"),
		"file_id":             propString("可选云端文件 ID"),
		"file_name":           propString("文件名（file 必填，不能为空或包含路径分隔符）"),
		"remote_path":         propString("可选远端相对路径"),
		"expected_size":       propInt("可选预期文件字节数", 0),
		"expected_sha1":       propString("可选预期 40 位十六进制 SHA-1"),
		"remote_cid":          propString("远端目录 CID（dir 必填）"),
		"remote_path_display": propString("可选远端目录展示路径"),
		"use_cache":           propBool("目录递归下载是否优先复用新鲜元数据缓存，默认 true"),
		"compare_run_id":      propString("比对批次 ID（compare_remote_only 必填）"),
		"item_ids":            propIntArray("compare_remote_only 模式可选限定条目 ID 列表"),
		"dest_subdir":         propString("相对 /downloads 的目标子目录（禁止绝对路径、.. 与 /sources）"),
		"conflict_policy":     propEnum("同名异哈希冲突策略，默认 skip_and_record（严禁覆盖）", []string{"skip_and_record", "rename_with_suffix"}),
		"concurrency":         propInt("低风控并发数（1..4），默认 1", 1),
		"rate_limit_kbps":     propInt("下行限速 KiB/s，0 表示不限速", 0),
	}, []string{"source_type"})
	// 与 OpenAPI 的 CreateDownloadTaskRequest 一致，只有 source_type 在所有模式下必填。
	branch := func(source string, required ...string) map[string]any {
		return map[string]any{
			"properties": map[string]any{"source_type": map[string]any{"const": source}},
			"required":   required,
		}
	}
	schema["oneOf"] = []map[string]any{
		branch(download.SourceTypeFile, "account_id", "pick_code", "file_name"),
		branch(download.SourceTypeDir, "account_id", "remote_cid"),
		branch(download.SourceTypeCompareRemoteOnly, "compare_run_id"),
	}
	return schema
}

// --- 只读工具实现 ---

func (s *Server) toolGetStatus(ctx context.Context, principal authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var empty struct{}
	if err := decodeStrictArgs(rawArgs, &empty); err != nil {
		return nil, err
	}

	info := buildinfo.Current()
	overallStatus := "ok"
	dbResp := map[string]any{"status": "unavailable"}
	if s.deps.DB != nil {
		if err := s.deps.DB.PingContext(ctx); err != nil {
			overallStatus = "degraded"
			dbResp = map[string]any{"status": "error"}
		} else {
			pragmas, pErr := s.deps.DB.InspectPragmas(ctx)
			ver, vErr := s.deps.DB.SchemaVersion(ctx)
			dbResp = map[string]any{
				"status":         "ok",
				"journal_mode":   pragmas.JournalMode,
				"foreign_keys":   pragmas.ForeignKeys,
				"synchronous":    pragmas.Synchronous,
				"schema_version": ver,
			}
			if pErr != nil || vErr != nil {
				overallStatus = "degraded"
				dbResp["status"] = "degraded"
			}
		}
	}

	lockHeld := s.deps.Lock != nil && s.deps.Lock.Held()
	lockStatus := "unlocked"
	if lockHeld {
		lockStatus = "ok"
	}

	mods := []module.ModuleMeta{}
	caps := []module.Capability{}
	if s.deps.Registry != nil {
		mods = s.deps.Registry.ListMeta()
		caps = s.deps.Registry.EnabledCapabilities()
	}

	dlStorage := download.StorageStatus{
		Configured: false,
		Enabled:    false,
		Isolated:   false,
		Reason:     "download module is not configured",
	}
	if s.deps.Download != nil {
		dlStorage = s.deps.Download.InspectStorage(ctx)
		dlStorage.Reason = s.scrubText(ctx, dlStorage.Reason)
	}

	return map[string]any{
		"status":     overallStatus,
		"version":    info.Version,
		"commit":     info.Commit,
		"build_date": info.BuildDate,
		"go_version": info.GoVersion,
		"db":         dbResp,
		"lock": map[string]any{
			"held":   lockHeld,
			"status": lockStatus,
		},
		"auth": map[string]any{
			"kind":     principal.Kind,
			"scopes":   principal.EffectiveScopes(),
			"is_admin": principal.IsAdminSession(),
		},
		"modules":          mods,
		"capabilities":     caps,
		"download_storage": dlStorage,
		"fileops_enabled":  s.deps.FileOps != nil && s.deps.FileOps.Enabled(),
	}, nil
}

func (s *Server) toolListAccounts(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var empty struct{}
	if err := decodeStrictArgs(rawArgs, &empty); err != nil {
		return nil, err
	}
	if s.deps.Accounts == nil {
		return map[string]any{"items": []any{}}, nil
	}
	list, err := s.deps.Accounts.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]accounts.AccountView, 0, len(list))
	for _, item := range list {
		// 严格脱敏：任何 MCP 调用方均不可读取 AppID、Token 或 Cookie。
		item.AppID = ""
		item.OpenAPI.AppID = ""
		item.OpenAPI.LastError = s.scrubText(ctx, item.OpenAPI.LastError)
		item.Cookie.LastError = s.scrubText(ctx, item.Cookie.LastError)
		item.RiskReason = s.scrubText(ctx, item.RiskReason)
		item.Risk.Reason = s.scrubText(ctx, item.Risk.Reason)
		items = append(items, item)
	}
	return map[string]any{"items": items}, nil
}

func (s *Server) toolListRemoteDirs(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		AccountID string `json:"account_id"`
		CID       string `json:"cid"`
		Offset    int64  `json:"offset"`
		Limit     int64  `json:"limit"`
		OnlyDirs  bool   `json:"only_dirs"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	in.AccountID = strings.TrimSpace(in.AccountID)
	if in.AccountID == "" {
		return nil, invalidParams("account_id is required")
	}
	if s.deps.Accounts == nil {
		return nil, errors.New("accounts manager is not configured")
	}
	if strings.TrimSpace(in.CID) == "" {
		in.CID = "0"
	}
	if in.Offset < 0 {
		return nil, invalidParams("offset must be >= 0")
	}
	if in.Limit <= 0 {
		in.Limit = 100
	}
	if in.Limit > 200 {
		in.Limit = 200
	}
	return fileopsapi.ListDirs(ctx, s.deps.Accounts, in.AccountID, in.CID, in.Offset, in.Limit, in.OnlyDirs)
}

func (s *Server) toolGetSyncSummary(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		IncludeJobs     *bool `json:"include_jobs"`
		RecentRunsLimit *int  `json:"recent_runs_limit"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	if s.deps.Sync == nil {
		return nil, errors.New("sync service is not configured")
	}
	includeJobs := true
	if in.IncludeJobs != nil {
		includeJobs = *in.IncludeJobs
	}
	recentLimit := 10
	if in.RecentRunsLimit != nil {
		recentLimit = *in.RecentRunsLimit
		if recentLimit < 0 {
			return nil, invalidParams("recent_runs_limit must be >= 0")
		}
		if recentLimit > 50 {
			recentLimit = 50
		}
	}

	summary, err := s.deps.Sync.Summary(ctx)
	if err != nil {
		return nil, err
	}

	resp := map[string]any{
		"summary": summary,
	}
	if includeJobs {
		jobs, err := s.deps.Sync.ListJobs(ctx)
		if err != nil {
			return nil, err
		}
		sanitizedJobs := make([]map[string]any, 0, len(jobs))
		for _, j := range jobs {
			var latestRun *syncmod.Run
			if j.LatestRun != nil {
				cp := *j.LatestRun
				cp.ErrorMessage = s.scrubText(ctx, cp.ErrorMessage)
				latestRun = &cp
			}
			// 严禁在 MCP 工具输出中泄露宿主机 local_root 或 mount_point 绝对路径。
			sanitizedJobs = append(sanitizedJobs, map[string]any{
				"id":                      j.ID,
				"account_id":              j.AccountID,
				"name":                    j.Name,
				"remote_cid":              j.RemoteCID,
				"remote_path_display":     j.RemotePathDisplay,
				"enabled":                 j.Enabled,
				"schedule_cron":           j.ScheduleCron,
				"concurrency":             j.Concurrency,
				"rate_limit_kbps":         j.RateLimitKBps,
				"conflict_policy":         j.ConflictPolicy,
				"running":                 j.Running,
				"active_run_id":           j.ActiveRunID,
				"source_mount_status":     j.SourceMount.Status,
				"source_writable_warning": j.SourceWritableWarning,
				"pending_count":           j.PendingCount,
				"synced_count":            j.SyncedCount,
				"conflict_count":          j.ConflictCount,
				"naming_blocked_count":    j.NamingBlockedCount,
				"failed_count":            j.FailedCount,
				"latest_run":              latestRun,
				"created_at":              j.CreatedAt,
				"updated_at":              j.UpdatedAt,
			})
		}
		resp["jobs"] = sanitizedJobs
	}
	if recentLimit > 0 {
		runs, totalRuns, err := s.deps.Sync.ListRuns(ctx, "", "", 1, recentLimit)
		if err != nil {
			return nil, err
		}
		for i := range runs {
			runs[i].ErrorMessage = s.scrubText(ctx, runs[i].ErrorMessage)
		}
		resp["recent_runs"] = runs
		resp["total_runs"] = totalRuns
	}
	return resp, nil
}

func (s *Server) toolListSyncIssues(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		JobID               string `json:"job_id"`
		Type                string `json:"type"`
		IncludeAcknowledged bool   `json:"include_acknowledged"`
		Page                int    `json:"page"`
		PageSize            int    `json:"page_size"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	if s.deps.Sync == nil {
		return nil, errors.New("sync service is not configured")
	}
	if in.Page <= 0 {
		in.Page = 1
	}
	if in.PageSize <= 0 {
		in.PageSize = 50
	}
	if in.PageSize > 200 {
		in.PageSize = 200
	}
	items, total, err := s.deps.Sync.ListIssues(ctx, strings.TrimSpace(in.JobID), strings.TrimSpace(in.Type), in.IncludeAcknowledged, in.Page, in.PageSize)
	if err != nil {
		return nil, err
	}
	for i := range items {
		items[i].Reason = s.scrubText(ctx, items[i].Reason)
		items[i].Suggestion = s.scrubText(ctx, items[i].Suggestion)
	}
	return map[string]any{
		"items":     items,
		"total":     total,
		"page":      in.Page,
		"page_size": in.PageSize,
	}, nil
}

func (s *Server) toolGetInsightsSummary(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		AccountID string `json:"account_id"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	if s.deps.Insights == nil {
		return nil, errors.New("insights service is not configured")
	}
	accountID := strings.TrimSpace(in.AccountID)
	summary, err := s.deps.Insights.Summary(ctx, accountID)
	if err != nil {
		return nil, err
	}

	resp := map[string]any{
		"summary": summary,
	}
	if s.deps.Snapshots != nil {
		snaps, err := s.deps.Snapshots.List(ctx, snapshot.ListFilter{
			AccountID: accountID,
			Limit:     10,
		})
		if err == nil {
			for i := range snaps {
				snaps[i].ErrorMessage = s.scrubText(ctx, snaps[i].ErrorMessage)
			}
			resp["recent_snapshots"] = snaps
		}
	}
	if patrols, err := s.deps.Insights.ListPatrols(ctx, insightsmod.ListPatrolsFilter{AccountID: accountID}); err == nil {
		sanitized := make([]map[string]any, 0, len(patrols))
		for _, p := range patrols {
			entry := map[string]any{
				"id":                      p.ID,
				"account_id":              p.AccountID,
				"name":                    p.Name,
				"enabled":                 p.Enabled,
				"schedule_cron":           p.ScheduleCron,
				"root_cid":                p.RootCID,
				"root_path_display":       p.RootPathDisplay,
				"snapshot_mode":           p.SnapshotMode,
				"sync_job_id":             p.SyncJobID,
				"has_local_source":        strings.TrimSpace(p.LocalRoot) != "" || strings.TrimSpace(p.SyncJobID) != "",
				"run_compare":             p.RunCompare,
				"run_naming_audit":        p.RunNamingAudit,
				"run_storage_insights":    p.RunStorageInsights,
				"notify_on_complete":      p.NotifyOnComplete,
				"notify_only_on_issues":   p.NotifyOnlyOnIssues,
				"running":                 p.Running,
				"source_writable_warning": p.SourceWritableWarning,
				"last_run_at":             p.LastRunAt,
			}
			if p.SourceMount != nil {
				entry["source_mount_status"] = p.SourceMount.Status
			}
			sanitized = append(sanitized, entry)
		}
		resp["patrol_schedules"] = sanitized
	}
	if runsPage, err := s.deps.Insights.ListPatrolRuns(ctx, insightsmod.ListPatrolRunsFilter{
		AccountID: accountID,
		Page:      1,
		PageSize:  10,
	}); err == nil && runsPage != nil {
		for i := range runsPage.Items {
			runsPage.Items[i].ErrorMessage = s.scrubText(ctx, runsPage.Items[i].ErrorMessage)
		}
		resp["recent_patrol_runs"] = runsPage.Items
	}
	return resp, nil
}

func (s *Server) toolGetStorageInsights(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		AccountID string `json:"account_id"`
		RootCID   string `json:"root_cid"`
		Section   string `json:"section"`
		ParentCID string `json:"parent_cid"`
		MaxDepth  int    `json:"max_depth"`
		Limit     int    `json:"limit"`
		MinSize   int64  `json:"min_size"`
		Search    string `json:"search"`
		Page      int    `json:"page"`
		PageSize  int    `json:"page_size"`
		ExtLimit  int    `json:"ext_limit"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	in.AccountID = strings.TrimSpace(in.AccountID)
	if in.AccountID == "" {
		return nil, invalidParams("account_id is required")
	}
	if s.deps.Storage == nil {
		return nil, errors.New("storage insights service is not configured")
	}
	section := strings.ToLower(strings.TrimSpace(in.Section))
	if section == "" {
		section = "all"
	}
	rootCID := strings.TrimSpace(in.RootCID)

	switch section {
	case "overview":
		return s.deps.Storage.Overview(ctx, storage.OverviewQuery{
			AccountID:        in.AccountID,
			RootCID:          rootCID,
			MinDuplicateSize: in.MinSize,
		})
	case "duplicates":
		return s.deps.Storage.ListDuplicates(ctx, storage.DuplicatesQuery{
			AccountID: in.AccountID,
			RootCID:   rootCID,
			Search:    in.Search,
			MinSize:   in.MinSize,
			Page:      in.Page,
			PageSize:  in.PageSize,
		})
	case "top_dirs":
		return s.deps.Storage.TopDirs(ctx, storage.TopDirsQuery{
			AccountID: in.AccountID,
			RootCID:   rootCID,
			ParentCID: strings.TrimSpace(in.ParentCID),
			MaxDepth:  in.MaxDepth,
			Limit:     in.Limit,
		})
	case "types":
		return s.deps.Storage.TypeBreakdown(ctx, storage.TypeBreakdownQuery{
			AccountID: in.AccountID,
			RootCID:   rootCID,
			ExtLimit:  in.ExtLimit,
		})
	case "temperature":
		return s.deps.Storage.TemperatureBreakdown(ctx, storage.TemperatureQuery{
			AccountID: in.AccountID,
			RootCID:   rootCID,
		})
	case "all":
		ov, err := s.deps.Storage.Overview(ctx, storage.OverviewQuery{
			AccountID:        in.AccountID,
			RootCID:          rootCID,
			MinDuplicateSize: in.MinSize,
		})
		if err != nil {
			return nil, err
		}
		dups, err := s.deps.Storage.ListDuplicates(ctx, storage.DuplicatesQuery{
			AccountID: in.AccountID,
			RootCID:   rootCID,
			Search:    in.Search,
			MinSize:   in.MinSize,
			Page:      in.Page,
			PageSize:  in.PageSize,
		})
		if err != nil {
			return nil, err
		}
		topDirs, err := s.deps.Storage.TopDirs(ctx, storage.TopDirsQuery{
			AccountID: in.AccountID,
			RootCID:   rootCID,
			ParentCID: strings.TrimSpace(in.ParentCID),
			MaxDepth:  in.MaxDepth,
			Limit:     in.Limit,
		})
		if err != nil {
			return nil, err
		}
		typesRes, err := s.deps.Storage.TypeBreakdown(ctx, storage.TypeBreakdownQuery{
			AccountID: in.AccountID,
			RootCID:   rootCID,
			ExtLimit:  in.ExtLimit,
		})
		if err != nil {
			return nil, err
		}
		tempRes, err := s.deps.Storage.TemperatureBreakdown(ctx, storage.TemperatureQuery{
			AccountID: in.AccountID,
			RootCID:   rootCID,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"overview":    ov,
			"duplicates":  dups,
			"top_dirs":    topDirs,
			"types":       typesRes,
			"temperature": tempRes,
		}, nil
	default:
		return nil, invalidParams("unsupported section %q", section)
	}
}

func (s *Server) toolGetCompareReport(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		RunID     string `json:"run_id"`
		AccountID string `json:"account_id"`
		Status    string `json:"status"`
		Category  string `json:"category"`
		Search    string `json:"search"`
		MinSize   int64  `json:"min_size"`
		Page      int    `json:"page"`
		PageSize  int    `json:"page_size"`
		Limit     int    `json:"limit"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	if s.deps.Compares == nil {
		return nil, errors.New("compare service is not configured")
	}

	runID := strings.TrimSpace(in.RunID)
	if runID != "" {
		run, err := s.deps.Compares.GetRun(ctx, runID)
		if err != nil {
			return nil, err
		}
		page := in.Page
		if page <= 0 {
			page = 1
		}
		pageSize := in.PageSize
		if pageSize <= 0 {
			pageSize = 50
		}
		if pageSize > 200 {
			pageSize = 200
		}
		itemsPage, err := s.deps.Compares.ListItems(ctx, runID, compare.ItemsFilter{
			Category: strings.TrimSpace(in.Category),
			Search:   in.Search,
			MinSize:  in.MinSize,
			Page:     page,
			PageSize: pageSize,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"run":   s.sanitizeCompareRun(ctx, *run),
			"items": itemsPage,
		}, nil
	}

	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	runs, err := s.deps.Compares.ListRuns(ctx, compare.ListRunsFilter{
		AccountID: strings.TrimSpace(in.AccountID),
		Status:    strings.TrimSpace(in.Status),
		Limit:     limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(runs))
	for _, r := range runs {
		out = append(out, s.sanitizeCompareRun(ctx, r))
	}
	return map[string]any{"items": out}, nil
}

func (s *Server) toolGetNamingAudit(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		RunID      string `json:"run_id"`
		AccountID  string `json:"account_id"`
		SourceType string `json:"source_type"`
		Status     string `json:"status"`
		Severity   string `json:"severity"`
		RuleCode   string `json:"rule_code"`
		Fixable    *bool  `json:"fixable"`
		Search     string `json:"search"`
		Page       int    `json:"page"`
		PageSize   int    `json:"page_size"`
		Limit      int    `json:"limit"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	if s.deps.Naming == nil {
		return nil, errors.New("naming audit service is not configured")
	}

	runID := strings.TrimSpace(in.RunID)
	if runID != "" {
		run, err := s.deps.Naming.GetRun(ctx, runID)
		if err != nil {
			return nil, err
		}
		page := in.Page
		if page <= 0 {
			page = 1
		}
		pageSize := in.PageSize
		if pageSize <= 0 {
			pageSize = 50
		}
		if pageSize > 200 {
			pageSize = 200
		}
		itemsPage, err := s.deps.Naming.ListItems(ctx, runID, naming.ItemsFilter{
			Severity: strings.TrimSpace(in.Severity),
			RuleCode: strings.TrimSpace(in.RuleCode),
			Fixable:  in.Fixable,
			Search:   in.Search,
			Page:     page,
			PageSize: pageSize,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"run":   s.sanitizeNamingRun(ctx, *run),
			"items": itemsPage,
		}, nil
	}

	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	runs, err := s.deps.Naming.ListRuns(ctx, naming.ListRunsFilter{
		AccountID:  strings.TrimSpace(in.AccountID),
		SourceType: strings.TrimSpace(in.SourceType),
		Status:     strings.TrimSpace(in.Status),
		Limit:      limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(runs))
	for _, r := range runs {
		out = append(out, s.sanitizeNamingRun(ctx, r))
	}
	return map[string]any{"items": out}, nil
}

func (s *Server) toolListDownloadTasks(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		TaskID    string `json:"task_id"`
		AccountID string `json:"account_id"`
		Status    string `json:"status"`
		Search    string `json:"search"`
		Page      int    `json:"page"`
		PageSize  int    `json:"page_size"`
		Limit     int    `json:"limit"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	if s.deps.Download == nil {
		return nil, errors.New("download service is not configured")
	}

	storageSt := s.deps.Download.InspectStorage(ctx)
	storageSt.Reason = s.scrubText(ctx, storageSt.Reason)

	taskID := strings.TrimSpace(in.TaskID)
	if taskID != "" {
		task, err := s.deps.Download.GetTask(ctx, taskID)
		if err != nil {
			return nil, err
		}
		task.ErrorMessage = s.scrubText(ctx, task.ErrorMessage)
		page := in.Page
		if page <= 0 {
			page = 1
		}
		pageSize := in.PageSize
		if pageSize <= 0 {
			pageSize = 50
		}
		if pageSize > 200 {
			pageSize = 200
		}
		itemsPage, err := s.deps.Download.ListItems(ctx, taskID, download.ListItemsFilter{
			Status:   strings.TrimSpace(in.Status),
			Search:   in.Search,
			Page:     page,
			PageSize: pageSize,
		})
		if err != nil {
			return nil, err
		}
		for i := range itemsPage.Items {
			itemsPage.Items[i].LastError = s.scrubText(ctx, itemsPage.Items[i].LastError)
			itemsPage.Items[i].ConflictReason = s.scrubText(ctx, itemsPage.Items[i].ConflictReason)
		}
		return map[string]any{
			"storage": storageSt,
			"task":    task,
			"items":   itemsPage,
		}, nil
	}

	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	accountID := strings.TrimSpace(in.AccountID)
	summary, err := s.deps.Download.Summary(ctx, accountID)
	if err != nil {
		return nil, err
	}
	summary.Storage = storageSt
	tasks, total, err := s.deps.Download.ListTasks(ctx, download.ListTasksFilter{
		AccountID: accountID,
		Status:    strings.TrimSpace(in.Status),
		Limit:     limit,
	})
	if err != nil {
		return nil, err
	}
	for i := range tasks {
		tasks[i].ErrorMessage = s.scrubText(ctx, tasks[i].ErrorMessage)
	}
	return map[string]any{
		"storage": storageSt,
		"summary": summary,
		"items":   tasks,
		"total":   total,
	}, nil
}

func (s *Server) toolListOfflineTasks(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		AccountID     string `json:"account_id"`
		Status        string `json:"status"`
		IncludeQuota  bool   `json:"include_quota"`
		IncludeRemote bool   `json:"include_remote"`
		RemotePage    int    `json:"remote_page"`
		Page          int    `json:"page"`
		PageSize      int    `json:"page_size"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	if s.deps.Offline == nil {
		return nil, errors.New("offline service is not configured")
	}

	accountID := strings.TrimSpace(in.AccountID)
	status := strings.TrimSpace(in.Status)
	if status != "" && !offline.ValidStatus(status) {
		return nil, invalidParams("invalid offline task status %q", status)
	}
	if (in.IncludeQuota || in.IncludeRemote) && accountID == "" {
		return nil, invalidParams("account_id is required when include_quota or include_remote is true")
	}

	page := in.Page
	if page <= 0 {
		page = 1
	}
	pageSize := in.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}

	summary, err := s.deps.Offline.Summary(ctx, accountID)
	if err != nil {
		return nil, err
	}
	tasksPage, err := s.deps.Offline.ListTasks(ctx, offline.ListTasksFilter{
		AccountID: accountID,
		Status:    status,
		Page:      page,
		PageSize:  pageSize,
	})
	if err != nil {
		return nil, err
	}
	for i := range tasksPage.Items {
		tasksPage.Items[i].ErrorMessage = s.scrubText(ctx, tasksPage.Items[i].ErrorMessage)
	}

	resp := map[string]any{
		"summary": summary,
		"tasks":   tasksPage,
	}
	if in.IncludeQuota {
		quota, err := s.deps.Offline.GetQuota(ctx, accountID)
		if err != nil {
			return nil, err
		}
		resp["quota"] = quota
	}
	if in.IncludeRemote {
		rPage := in.RemotePage
		if rPage <= 0 {
			rPage = 1
		}
		remoteList, err := s.deps.Offline.ListRemoteTasks(ctx, accountID, rPage)
		if err != nil {
			return nil, err
		}
		resp["remote_tasks"] = remoteList
	}
	return resp, nil
}

// --- 受控触发工具实现（scope: operate）---

func (s *Server) toolTriggerSync(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in struct {
		JobID string `json:"job_id"`
	}
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	in.JobID = strings.TrimSpace(in.JobID)
	if in.JobID == "" {
		return nil, invalidParams("job_id is required")
	}
	if s.deps.Sync == nil {
		return nil, errors.New("sync service is not configured")
	}
	run, err := s.deps.Sync.TriggerJob(ctx, in.JobID, syncmod.TriggerManual)
	if err != nil {
		return nil, err
	}
	cp := *run
	cp.ErrorMessage = s.scrubText(ctx, cp.ErrorMessage)
	return map[string]any{"run": cp}, nil
}

func (s *Server) toolStartSnapshot(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in snapshot.StartInput
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	in.AccountID = strings.TrimSpace(in.AccountID)
	if in.AccountID == "" {
		return nil, invalidParams("account_id is required")
	}
	if s.deps.Snapshots == nil {
		return nil, errors.New("snapshot service is not configured")
	}
	if err := s.checkAccountUpstreamReady(ctx, in.AccountID); err != nil {
		return nil, err
	}
	snap, err := s.deps.Snapshots.Start(ctx, in)
	if err != nil {
		return nil, err
	}
	cp := *snap
	cp.ErrorMessage = s.scrubText(ctx, cp.ErrorMessage)
	return map[string]any{"snapshot": cp}, nil
}

func (s *Server) toolStartCompare(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in compare.StartInput
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	in.AccountID = strings.TrimSpace(in.AccountID)
	if in.AccountID == "" {
		return nil, invalidParams("account_id is required")
	}
	if s.deps.Compares == nil {
		return nil, errors.New("compare service is not configured")
	}
	run, err := s.deps.Compares.Start(ctx, in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"run": s.sanitizeCompareRun(ctx, *run)}, nil
}

func (s *Server) toolStartNamingAudit(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in naming.StartAuditInput
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	in.SourceType = strings.TrimSpace(in.SourceType)
	if in.SourceType == "" {
		return nil, invalidParams("source_type is required")
	}
	if s.deps.Naming == nil {
		return nil, errors.New("naming audit service is not configured")
	}
	run, err := s.deps.Naming.StartAudit(ctx, in)
	if err != nil {
		return nil, err
	}
	return map[string]any{"run": s.sanitizeNamingRun(ctx, *run)}, nil
}

func (s *Server) toolCreateDownloadTask(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in download.CreateTaskInput
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	in.SourceType = strings.TrimSpace(in.SourceType)
	if in.SourceType == "" {
		return nil, invalidParams("source_type is required")
	}
	if s.deps.Download == nil {
		return nil, errors.New("download service is not configured")
	}
	task, err := s.deps.Download.CreateTask(ctx, in)
	if err != nil {
		return nil, err
	}
	cp := *task
	cp.ErrorMessage = s.scrubText(ctx, cp.ErrorMessage)
	return map[string]any{"task": cp}, nil
}

func (s *Server) toolSubmitOfflineTask(ctx context.Context, _ authweb.Principal, rawArgs json.RawMessage) (any, error) {
	var in offline.SubmitInput
	if err := decodeStrictArgs(rawArgs, &in); err != nil {
		return nil, err
	}
	in.AccountID = strings.TrimSpace(in.AccountID)
	if in.AccountID == "" {
		return nil, invalidParams("account_id is required")
	}
	if (strings.TrimSpace(in.URL) != "") == (len(in.URLs) > 0) {
		return nil, invalidParams("supply either url or urls")
	}
	if s.deps.Offline == nil {
		return nil, errors.New("offline service is not configured")
	}
	res, err := s.deps.Offline.SubmitTasks(ctx, in)
	if err != nil {
		return nil, err
	}
	for i := range res.Tasks {
		res.Tasks[i].ErrorMessage = s.scrubText(ctx, res.Tasks[i].ErrorMessage)
	}
	return res, nil
}

// --- 辅助脱敏、上游状态预检与错误分类 ---

func (s *Server) checkAccountUpstreamReady(ctx context.Context, accountID string) error {
	if s.deps.DB != nil {
		var (
			status          string
			riskPausedUntil sql.NullString
		)
		err := s.deps.DB.QueryRowContext(ctx, `SELECT status, risk_paused_until FROM accounts WHERE id = ?`, accountID).
			Scan(&status, &riskPausedUntil)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return accounts.ErrAccountNotFound
			}
			return fmt.Errorf("check account status: %w", err)
		}
		if s.deps.Accounts != nil && s.deps.Accounts.RiskGuard() != nil {
			if cErr := s.deps.Accounts.RiskGuard().CheckCircuit(accountID); cErr != nil {
				return cErr
			}
		}
		if status == string(provider.StatusRiskPaused) {
			if !riskPausedUntil.Valid || strings.TrimSpace(riskPausedUntil.String) == "" {
				return risk.ErrCircuitOpen
			}
			if until, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(riskPausedUntil.String)); parseErr != nil || until.After(time.Now().UTC()) {
				return risk.ErrCircuitOpen
			}
		}
		if status == string(provider.StatusAuthExpired) {
			return fmt.Errorf("%w: 115 account credentials expired; please re-authorize", provider.ErrAuthExpired)
		}
	}
	if s.deps.Accounts != nil {
		if _, err := s.deps.Accounts.GetProvider(ctx, accountID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) sanitizeCompareRun(ctx context.Context, r compare.Run) map[string]any {
	// 严格省略 local_root，避免向外部 AI Agent 泄露宿主机绝对路径。
	return map[string]any{
		"id":                      r.ID,
		"account_id":              r.AccountID,
		"snapshot_id":             r.SnapshotID,
		"sync_job_id":             r.SyncJobID,
		"source_mount_status":     r.SourceMountStatus,
		"source_writable_warning": r.SourceWritableWarning,
		"remote_cid":              r.RemoteCID,
		"remote_path_display":     r.RemotePathDisplay,
		"verify_sha1":             r.VerifySHA1,
		"status":                  r.Status,
		"local_files_scanned":     r.LocalFilesScanned,
		"remote_files_loaded":     r.RemoteFilesLoaded,
		"matched_count":           r.MatchedCount,
		"matched_bytes":           r.MatchedBytes,
		"local_only_count":        r.LocalOnlyCount,
		"local_only_bytes":        r.LocalOnlyBytes,
		"remote_only_count":       r.RemoteOnlyCount,
		"remote_only_bytes":       r.RemoteOnlyBytes,
		"conflict_sha1_count":     r.ConflictSHA1Count,
		"conflict_sha1_bytes":     r.ConflictSHA1Bytes,
		"moved_or_renamed_count":  r.MovedOrRenamedCount,
		"moved_or_renamed_bytes":  r.MovedOrRenamedBytes,
		"error_message":           s.scrubText(ctx, r.ErrorMessage),
		"started_at":              r.StartedAt,
		"finished_at":             r.FinishedAt,
		"updated_at":              r.UpdatedAt,
		"running":                 r.Running,
	}
}

func (s *Server) sanitizeNamingRun(ctx context.Context, r naming.AuditRun) map[string]any {
	// 严格省略 local_root，避免向外部 AI Agent 泄露宿主机绝对路径。
	return map[string]any{
		"id":                      r.ID,
		"source_type":             r.SourceType,
		"account_id":              r.AccountID,
		"snapshot_id":             r.SnapshotID,
		"sync_job_id":             r.SyncJobID,
		"source_mount_status":     r.SourceMountStatus,
		"source_writable_warning": r.SourceWritableWarning,
		"remote_cid":              r.RemoteCID,
		"remote_path_display":     r.RemotePathDisplay,
		"status":                  r.Status,
		"scanned_entries":         r.ScannedEntries,
		"issue_count":             r.IssueCount,
		"error_count":             r.ErrorCount,
		"warning_count":           r.WarningCount,
		"fixable_count":           r.FixableCount,
		"error_message":           s.scrubText(ctx, r.ErrorMessage),
		"started_at":              r.StartedAt,
		"finished_at":             r.FinishedAt,
		"updated_at":              r.UpdatedAt,
	}
}

type sensitiveLiterals struct {
	all    []string
	appIDs []string
}

func (s *Server) collectSensitiveLiterals(ctx context.Context) sensitiveLiterals {
	seen := make(map[string]struct{})
	var out sensitiveLiterals
	add := func(raw string, isPath bool) {
		trimmed := strings.TrimSpace(raw)
		if len(trimmed) < 2 {
			return
		}
		candidates := []string{trimmed}
		if isPath {
			if cleaned := filepath.Clean(trimmed); cleaned != "" && cleaned != "." && cleaned != "/" {
				candidates = append(candidates, cleaned)
			}
			if slash := filepath.ToSlash(trimmed); slash != "" && slash != "." && slash != "/" {
				candidates = append(candidates, slash)
			}
		} else {
			out.appIDs = append(out.appIDs, trimmed)
		}
		for _, c := range candidates {
			if _, ok := seen[c]; !ok {
				seen[c] = struct{}{}
				out.all = append(out.all, c)
			}
		}
	}

	add(s.deps.Config.DataDir, true)
	add(s.deps.Config.DownloadDir, true)
	if s.deps.DB != nil {
		if rows, err := s.deps.DB.QueryContext(ctx, `SELECT app_id FROM accounts WHERE app_id <> ''`); err == nil {
			for rows.Next() {
				var v string
				if err := rows.Scan(&v); err == nil {
					add(v, false)
				}
			}
			_ = rows.Close()
		}
		for _, q := range []string{
			`SELECT local_root FROM sync_jobs WHERE local_root <> ''`,
			`SELECT local_root FROM compare_runs WHERE local_root <> ''`,
			`SELECT local_root FROM naming_audit_runs WHERE local_root <> ''`,
			`SELECT local_root FROM patrol_schedules WHERE local_root <> ''`,
		} {
			if rows, err := s.deps.DB.QueryContext(ctx, q); err == nil {
				for rows.Next() {
					var v string
					if err := rows.Scan(&v); err == nil {
						add(v, true)
					}
				}
				_ = rows.Close()
			}
		}
	}
	return out
}

type scrubLiteralsKey struct{}

// 只清洗字符串值。整体替换 JSON 文本会破坏转义、字段名和执行所需的计划摘要。
func (s *Server) scrubPayload(ctx context.Context, payload any) []byte {
	dec := json.NewDecoder(bytes.NewReader(mustMarshalJSON(payload)))
	dec.UseNumber()
	var data any
	if err := dec.Decode(&data); err != nil {
		return mustMarshalJSON(nil)
	}
	var scrub func(string, any) any
	scrub = func(field string, v any) any {
		switch x := v.(type) {
		case string:
			// 云端相对路径中可能恰好含有本机目录字面量。仍需隐藏凭据、AppID 和异常绝对路径。
			switch field {
			case "plan_id", "item_id":
				// 本地标识和摘要中偶然出现的数字串不能替换，否则计划无法查询或确认。
				if len(x) == 36 && uuid.Validate(x) == nil {
					return redact.Text(x)
				}
			case "plan_digest":
				if len(x) == 64 {
					if _, err := hex.DecodeString(x); err == nil {
						return redact.Text(x)
					}
				}
			case "target_rel_path", "rel_dir", "before_path_display":
				if fs.ValidPath(x) && !strings.Contains(x, "\\") && strings.TrimSpace(x) == x {
					return redact.SanitizeHostPaths(x, s.literals(ctx).appIDs...)
				}
			}
			return s.scrubText(ctx, x)
		case []any:
			for j, value := range x {
				x[j] = scrub(field, value)
			}
		case map[string]any:
			for k, value := range x {
				x[k] = scrub(k, value)
			}
		}
		return v
	}
	return mustMarshalJSON(scrub("", data))
}

func (s *Server) literals(ctx context.Context) sensitiveLiterals {
	if cached, ok := ctx.Value(scrubLiteralsKey{}).(func() sensitiveLiterals); ok {
		return cached()
	}
	return s.collectSensitiveLiterals(ctx)
}

func (s *Server) scrubText(ctx context.Context, raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return redact.SanitizeHostPaths(raw, s.literals(ctx).all...)
}

func (s *Server) classifyToolError(ctx context.Context, err error) (string, string) {
	var code fileops.ErrorCode
	if errors.As(err, &code) {
		return string(code), string(code)
	}
	msg := s.scrubText(ctx, err.Error())
	switch {
	case errors.Is(err, provider.ErrAuthExpired):
		return "upstream_auth_expired", msg
	case errors.Is(err, risk.ErrCircuitOpen):
		return "risk_circuit_open", msg
	case errors.Is(err, provider.ErrRateLimited), errors.Is(err, provider.ErrCaptchaRequired):
		return "upstream_rate_limited", msg
	case errors.Is(err, download.ErrPathIsolationViolation):
		return "path_isolation_violation", msg
	case errors.Is(err, download.ErrDownloadDirNotConfigured):
		return "download_dir_not_configured", msg
	case errors.Is(err, download.ErrDownloadDirReadOnly):
		return "download_dir_read_only", msg
	case errors.Is(err, download.ErrDownloadDirUnavailable):
		return "download_dir_unavailable", msg
	case errors.Is(err, provider.ErrChannelNotConfigured):
		return "channel_not_configured", msg
	case errors.Is(err, provider.ErrFallbackDisabled):
		return "fallback_disabled", msg
	case errors.Is(err, provider.ErrUnsupportedCapability):
		return "unsupported_capability", msg
	case errors.Is(err, syncmod.ErrJobAlreadyRunning):
		return "job_already_running", msg
	case errors.Is(err, snapshot.ErrSnapshotAlreadyRunning):
		return "snapshot_already_running", msg
	case errors.Is(err, accounts.ErrAccountNotFound),
		errors.Is(err, syncmod.ErrJobNotFound),
		errors.Is(err, snapshot.ErrAccountNotFound),
		errors.Is(err, snapshot.ErrSnapshotNotFound),
		errors.Is(err, compare.ErrAccountNotFound),
		errors.Is(err, compare.ErrRunNotFound),
		errors.Is(err, naming.ErrAuditNotFound),
		errors.Is(err, download.ErrAccountNotFound),
		errors.Is(err, download.ErrTaskNotFound),
		errors.Is(err, download.ErrCompareRunNotFound),
		errors.Is(err, offline.ErrAccountNotFound),
		errors.Is(err, offline.ErrTaskNotFound):
		return "not_found", msg
	case errors.Is(err, syncmod.ErrInvalidJob),
		errors.Is(err, snapshot.ErrInvalidInput),
		errors.Is(err, compare.ErrInvalidInput),
		errors.Is(err, naming.ErrInvalidInput),
		errors.Is(err, storage.ErrInvalidInput),
		errors.Is(err, download.ErrInvalidInput),
		errors.Is(err, download.ErrUnsupportedConflictPolicy),
		errors.Is(err, offline.ErrInvalidInput):
		return "invalid_input", msg
	default:
		return "internal_error", msg
	}
}

func decodeStrictArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return invalidParams("invalid arguments: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return invalidParams("unexpected trailing JSON in arguments")
	}
	return nil
}

func objectSchema(props map[string]any, required []string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func propString(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func propEnum(desc string, values []string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": values}
}

func propInt(desc string, min int) map[string]any {
	return map[string]any{"type": "integer", "description": desc, "minimum": min}
}

func propBool(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func propStringArray(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": "string"},
	}
}

func propIntArray(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": "integer"},
	}
}
