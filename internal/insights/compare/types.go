package compare

import (
	"context"
	"errors"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/transfer"
)

const (
	// 比对任务生命周期状态（严格匹配 002_insights.sql compare_runs.status CHECK 约束）。
	StatusPending     = "pending"
	StatusRunning     = "running"
	StatusCancelled   = "cancelled"
	StatusCompleted   = "completed"
	StatusFailed      = "failed"
	StatusInterrupted = "interrupted"

	// 五分类离线比对结果枚举（严格匹配 002_insights.sql compare_items.category CHECK 约束）。
	CategoryMatched        = "matched"
	CategoryLocalOnly      = "local_only"
	CategoryRemoteOnly     = "remote_only"
	CategoryConflictSHA1   = "conflict_sha1"
	CategoryMovedOrRenamed = "moved_or_renamed"

	// 脱敏比对报告导出格式。
	ExportFormatJSON = "json"
	ExportFormatCSV  = "csv"

	// 进程内事件总线事件类型（供 SSE 实时推送）。
	EventCompareUpdated = "insights.compare_updated"

	defaultPageSize = 50
	maxPageSize     = 500

	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrInvalidInput 表示离线比对入参非法（如本地目录不存在、排除规则非法、账号或快照不匹配）。
	ErrInvalidInput = errors.New("invalid compare input")
	// ErrAccountNotFound 表示目标 115 账号不存在。
	ErrAccountNotFound = errors.New("account not found")
	// ErrRunNotFound 表示指定的离线比对批次不存在。
	ErrRunNotFound = errors.New("compare run not found")
	// ErrRunNotRunning 表示目标离线比对批次当前未在运行，无法取消。
	ErrRunNotRunning = errors.New("compare run is not running")
	// ErrUnsupportedFormat 表示不支持的导出格式（仅允许 json 或 csv）。
	ErrUnsupportedFormat = errors.New("unsupported compare export format")
)

// ServiceConfig 配置本地 vs 云端零流量离线比对引擎。
type ServiceConfig struct {
	DB             *db.DB
	EventBus       events.Bus
	Clock          func() time.Time
	HashFileFunc   func(ctx context.Context, path string) (transfer.FileHashResult, error)
	CheckMountFunc func(localRoot string) syncmod.MountCheckResult
}

// StartInput 定义发起离线树比对任务的入参。
type StartInput struct {
	AccountID         string   `json:"account_id"`
	SnapshotID        string   `json:"snapshot_id,omitempty"`
	SyncJobID         string   `json:"sync_job_id,omitempty"`
	LocalRoot         string   `json:"local_root,omitempty"`
	RemoteCID         string   `json:"remote_cid,omitempty"`
	RemotePathDisplay string   `json:"remote_path_display,omitempty"`
	VerifySHA1        *bool    `json:"verify_sha1,omitempty"`
	ExcludeRules      []string `json:"exclude_rules,omitempty"`
}

// ListRunsFilter 定义查询历史比对批次的筛选条件。
type ListRunsFilter struct {
	AccountID string
	Status    string
	Limit     int
	Offset    int
}

// ItemsFilter 定义查询比对明细的多条件分页筛选参数。
type ItemsFilter struct {
	Category string
	Search   string
	MinSize  int64
	Page     int
	PageSize int
}

// Run 表示持久化在 compare_runs 表中的单次离线比对批次。
type Run struct {
	ID                    string     `json:"id"`
	AccountID             string     `json:"account_id"`
	SnapshotID            string     `json:"snapshot_id,omitempty"`
	SyncJobID             string     `json:"sync_job_id,omitempty"`
	LocalRoot             string     `json:"local_root"`
	SourceMountStatus     string     `json:"source_mount_status"`
	SourceWritableWarning bool       `json:"source_writable_warning"`
	RemoteCID             string     `json:"remote_cid"`
	RemotePathDisplay     string     `json:"remote_path_display"`
	VerifySHA1            bool       `json:"verify_sha1"`
	ExcludeRules          []string   `json:"exclude_rules"`
	Status                string     `json:"status"`
	LocalFilesScanned     int64      `json:"local_files_scanned"`
	RemoteFilesLoaded     int64      `json:"remote_files_loaded"`
	MatchedCount          int64      `json:"matched_count"`
	MatchedBytes          int64      `json:"matched_bytes"`
	LocalOnlyCount        int64      `json:"local_only_count"`
	LocalOnlyBytes        int64      `json:"local_only_bytes"`
	RemoteOnlyCount       int64      `json:"remote_only_count"`
	RemoteOnlyBytes       int64      `json:"remote_only_bytes"`
	ConflictSHA1Count     int64      `json:"conflict_sha1_count"`
	ConflictSHA1Bytes     int64      `json:"conflict_sha1_bytes"`
	MovedOrRenamedCount   int64      `json:"moved_or_renamed_count"`
	MovedOrRenamedBytes   int64      `json:"moved_or_renamed_bytes"`
	ErrorMessage          string     `json:"error_message,omitempty"`
	StartedAt             time.Time  `json:"started_at"`
	FinishedAt            *time.Time `json:"finished_at,omitempty"`
	UpdatedAt             time.Time  `json:"updated_at"`
	Running               bool       `json:"running"`
}

// Item 表示持久化在 compare_items 表中的单条五分类比对明细。
type Item struct {
	ID             int64  `json:"id"`
	RunID          string `json:"run_id"`
	Category       string `json:"category"`
	RelPath        string `json:"rel_path"`
	RemotePath     string `json:"remote_path,omitempty"`
	LocalSize      int64  `json:"local_size"`
	RemoteSize     int64  `json:"remote_size"`
	LocalSHA1      string `json:"local_sha1,omitempty"`
	RemoteSHA1     string `json:"remote_sha1,omitempty"`
	RemoteFileID   string `json:"remote_file_id,omitempty"`
	RemotePickCode string `json:"remote_pick_code,omitempty"`
	Note           string `json:"note,omitempty"`
}

// ItemsPage 表示比对明细的分页查询响应。
type ItemsPage struct {
	Items    []Item `json:"items"`
	Total    int64  `json:"total"`
	Page     int    `json:"page"`
	PageSize int    `json:"page_size"`
}

// UpdatedPayload 为 SSE 事件 insights.compare_updated 的载荷结构。
type UpdatedPayload struct {
	RunID     string `json:"run_id"`
	AccountID string `json:"account_id"`
	Status    string `json:"status"`
	Run       Run    `json:"run"`
}

// ExportReportMeta 为脱敏导出报告的元信息：严格省略宿主机绝对路径 local_root。
type ExportReportMeta struct {
	RunID                 string     `json:"run_id"`
	AccountID             string     `json:"account_id"`
	SnapshotID            string     `json:"snapshot_id,omitempty"`
	SyncJobID             string     `json:"sync_job_id,omitempty"`
	SourceMountStatus     string     `json:"source_mount_status"`
	SourceWritableWarning bool       `json:"source_writable_warning"`
	RemoteCID             string     `json:"remote_cid"`
	RemotePathDisplay     string     `json:"remote_path_display"`
	VerifySHA1            bool       `json:"verify_sha1"`
	Status                string     `json:"status"`
	CategoryFilter        string     `json:"category_filter,omitempty"`
	LocalFilesScanned     int64      `json:"local_files_scanned"`
	RemoteFilesLoaded     int64      `json:"remote_files_loaded"`
	MatchedCount          int64      `json:"matched_count"`
	MatchedBytes          int64      `json:"matched_bytes"`
	LocalOnlyCount        int64      `json:"local_only_count"`
	LocalOnlyBytes        int64      `json:"local_only_bytes"`
	RemoteOnlyCount       int64      `json:"remote_only_count"`
	RemoteOnlyBytes       int64      `json:"remote_only_bytes"`
	ConflictSHA1Count     int64      `json:"conflict_sha1_count"`
	ConflictSHA1Bytes     int64      `json:"conflict_sha1_bytes"`
	MovedOrRenamedCount   int64      `json:"moved_or_renamed_count"`
	MovedOrRenamedBytes   int64      `json:"moved_or_renamed_bytes"`
	ErrorMessage          string     `json:"error_message,omitempty"`
	StartedAt             time.Time  `json:"started_at"`
	FinishedAt            *time.Time `json:"finished_at,omitempty"`
	ExportedAt            time.Time  `json:"exported_at"`
}

// ExportItem 为脱敏导出报告中的单条比对项（仅含相对路径与哈希统计）。
type ExportItem struct {
	Category       string `json:"category"`
	RelPath        string `json:"rel_path"`
	RemotePath     string `json:"remote_path,omitempty"`
	LocalSize      int64  `json:"local_size"`
	RemoteSize     int64  `json:"remote_size"`
	LocalSHA1      string `json:"local_sha1,omitempty"`
	RemoteSHA1     string `json:"remote_sha1,omitempty"`
	RemoteFileID   string `json:"remote_file_id,omitempty"`
	RemotePickCode string `json:"remote_pick_code,omitempty"`
	Note           string `json:"note,omitempty"`
}

// ExportReportDocument 为 JSON 格式脱敏比对报告完整结构。
type ExportReportDocument struct {
	Meta  ExportReportMeta `json:"meta"`
	Items []ExportItem     `json:"items"`
}
