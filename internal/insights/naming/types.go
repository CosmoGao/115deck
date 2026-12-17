package naming

import (
	"errors"
	"time"
)

const (
	// SourceTypeLocal 表示对本地 :ro 源目录执行只读命名深度体检。
	SourceTypeLocal = "local"
	// SourceTypeRemoteSnapshot 表示对 SQLite remote_tree_cache 云端快照执行零流量只读命名体检。
	SourceTypeRemoteSnapshot = "remote_snapshot"

	// StatusPending 等状态常量严格匹配 002_insights.sql naming_audit_runs.status CHECK 约束。
	StatusPending     = "pending"
	StatusRunning     = "running"
	StatusCancelled   = "cancelled"
	StatusCompleted   = "completed"
	StatusFailed      = "failed"
	StatusInterrupted = "interrupted"

	// SeverityError 与 SeverityWarning 严格匹配 naming_audit_items.severity CHECK 约束。
	SeverityError   = "error"
	SeverityWarning = "warning"

	// 5 大类 9 项命名兼容性体检规则代码。
	RuleLeadingTrailingSpace          = "leading_trailing_space"
	RuleLeadingTrailingSpaceCollision = "leading_trailing_space_collision"
	RuleUTF8LengthExceeded            = "utf8_length_exceeded"
	RuleShortName8Dot3Risk            = "short_name_8dot3_risk"
	RulePathTooLong                   = "path_too_long"
	RuleIllegalControlChar            = "illegal_control_char"
	RuleCrossPlatformIllegalChar      = "cross_platform_illegal_char"
	RuleTrailingDot                   = "trailing_dot"
	RuleWindowsReservedName           = "windows_reserved_name"
	RuleCaseInsensitiveCollision      = "case_insensitive_collision"

	// MaxSegmentUTF8Bytes 为 115 / POSIX 单路径段 UTF-8 字节长度上限。
	MaxSegmentUTF8Bytes = 255
	// MaxFullPathUTF8Bytes 为跨平台相对全路径 UTF-8 总字节安全预警上限。
	MaxFullPathUTF8Bytes = 4096

	// EventNamingUpdated 为进程内事件总线广播的命名体检状态更新事件。
	EventNamingUpdated = "insights.naming_updated"

	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrAuditNotFound 表示指定的命名体检批次不存在。
	ErrAuditNotFound = errors.New("naming audit run not found")
	// ErrInvalidInput 表示命名体检参数非法。
	ErrInvalidInput = errors.New("invalid naming audit input")
	// ErrFixScriptLocalOnly 表示安全修复脚本仅允许针对本地源目录体检导出，严禁对云端快照生成修复脚本。
	ErrFixScriptLocalOnly = errors.New("fix script export is only allowed for local naming audits")
	// ErrAuditNotCompleted 表示体检尚未完成，暂不可导出修复脚本。
	ErrAuditNotCompleted = errors.New("naming audit run is not completed")
)

// StartAuditInput 定义发起命名兼容性深度体检的入参。
type StartAuditInput struct {
	SourceType        string   `json:"source_type"`
	AccountID         string   `json:"account_id,omitempty"`
	SnapshotID        string   `json:"snapshot_id,omitempty"`
	SyncJobID         string   `json:"sync_job_id,omitempty"`
	LocalRoot         string   `json:"local_root,omitempty"`
	RemoteCID         string   `json:"remote_cid,omitempty"`
	RemotePathDisplay string   `json:"remote_path_display,omitempty"`
	ExcludeRules      []string `json:"exclude_rules,omitempty"`
}

// AuditRun 表示持久化在 naming_audit_runs 表中的命名体检批次。
type AuditRun struct {
	ID                    string     `json:"id"`
	SourceType            string     `json:"source_type"`
	AccountID             string     `json:"account_id,omitempty"`
	SnapshotID            string     `json:"snapshot_id,omitempty"`
	SyncJobID             string     `json:"sync_job_id,omitempty"`
	LocalRoot             string     `json:"local_root,omitempty"`
	SourceMountStatus     string     `json:"source_mount_status"`
	SourceWritableWarning bool       `json:"source_writable_warning"`
	RemoteCID             string     `json:"remote_cid"`
	RemotePathDisplay     string     `json:"remote_path_display"`
	ExcludeRules          []string   `json:"exclude_rules"`
	Status                string     `json:"status"`
	ScannedEntries        int64      `json:"scanned_entries"`
	IssueCount            int64      `json:"issue_count"`
	ErrorCount            int64      `json:"error_count"`
	WarningCount          int64      `json:"warning_count"`
	FixableCount          int64      `json:"fixable_count"`
	ErrorMessage          string     `json:"error_message,omitempty"`
	StartedAt             time.Time  `json:"started_at"`
	FinishedAt            *time.Time `json:"finished_at,omitempty"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// AuditItem 表示持久化在 naming_audit_items 表中的单条命名异常与安全修复建议。
type AuditItem struct {
	ID              int64    `json:"id"`
	RunID           string   `json:"run_id"`
	RelPath         string   `json:"rel_path"`
	ParentRelPath   string   `json:"parent_rel_path"`
	Name            string   `json:"name"`
	IsDir           bool     `json:"is_dir"`
	Severity        string   `json:"severity"`
	RuleCodes       []string `json:"rule_codes"`
	Reasons         []string `json:"reasons"`
	Suggestion      string   `json:"suggestion"`
	ProposedName    string   `json:"proposed_name,omitempty"`
	ProposedRelPath string   `json:"proposed_rel_path,omitempty"`
	Fixable         bool     `json:"fixable"`
	RemoteFileID    string   `json:"remote_file_id,omitempty"`
}

// ListRunsFilter 为查询命名体检批次列表的筛选参数。
type ListRunsFilter struct {
	AccountID  string
	SourceType string
	Status     string
	Limit      int
	Offset     int
}

// ItemsFilter 为分页筛选命名体检明细的查询条件。
type ItemsFilter struct {
	Severity string
	RuleCode string
	Fixable  *bool
	Search   string
	Page     int
	PageSize int
}

// ItemsPage 为分页返回的命名体检明细结果。
type ItemsPage struct {
	Items    []AuditItem `json:"items"`
	Total    int64       `json:"total"`
	Page     int         `json:"page"`
	PageSize int         `json:"page_size"`
}

// EntryInput 表示供纯函数命名规则引擎检测的单个目录或文件节点。
type EntryInput struct {
	RelPath       string
	ParentRelPath string
	Name          string
	IsDir         bool
	RemoteFileID  string
}

// FixOperation 描述安全 POSIX 修复脚本中的单条重命名操作（已按路径深度倒序排列）。
type FixOperation struct {
	RelPath         string   `json:"rel_path"`
	ProposedRelPath string   `json:"proposed_rel_path"`
	IsDir           bool     `json:"is_dir"`
	Depth           int      `json:"depth"`
	RuleCodes       []string `json:"rule_codes"`
}

// FixScript 包含修复脚本预览信息、完整脚本正文与防误操作提示。
type FixScript struct {
	RunID           string         `json:"run_id"`
	Filename        string         `json:"filename"`
	ContentType     string         `json:"content_type"`
	OperationsCount int            `json:"operations_count"`
	Operations      []FixOperation `json:"operations"`
	Script          string         `json:"script"`
	Warning         string         `json:"warning"`
}
