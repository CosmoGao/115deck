package download

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

const (
	// 任务来源类型（严格匹配 003_v03_tasks.sql download_tasks.source_type CHECK 约束）。
	SourceTypeFile              = "file"
	SourceTypeDir               = "dir"
	SourceTypeCompareRemoteOnly = "compare_remote_only"

	// 冲突处理策略（严格匹配 003_v03_tasks.sql CHECK 约束，严禁支持 overwrite）。
	ConflictPolicySkipAndRecord    = "skip_and_record"
	ConflictPolicyRenameWithSuffix = "rename_with_suffix"

	// 下载任务状态（严格匹配 003_v03_tasks.sql download_tasks.status CHECK 约束）。
	TaskStatusPending             = "pending"
	TaskStatusRunning             = "running"
	TaskStatusPaused              = "paused"
	TaskStatusPausedRisk          = "paused_risk"
	TaskStatusCancelled           = "cancelled"
	TaskStatusCompleted           = "completed"
	TaskStatusCompletedWithIssues = "completed_with_issues"
	TaskStatusFailed              = "failed"
	TaskStatusInterrupted         = "interrupted"

	// 单文件下载项状态（严格匹配 003_v03_tasks.sql download_items.status CHECK 约束）。
	ItemStatusPending         = "pending"
	ItemStatusDownloading     = "downloading"
	ItemStatusVerifying       = "verifying"
	ItemStatusCompleted       = "completed"
	ItemStatusSkippedVerified = "skipped_verified"
	ItemStatusConflict        = "conflict"
	ItemStatusPaused          = "paused"
	ItemStatusCancelled       = "cancelled"
	ItemStatusFailed          = "failed"

	// 进程内事件总线事件类型（供 SSE 推送）。
	EventDownloadProgress    = "download.progress"
	EventDownloadTaskUpdated = "download.task_updated"

	// 临时分片文件固定后缀。
	PartFileSuffix = ".115deck.part"

	// 低风控默认调度参数。
	DefaultConcurrency    = 1
	MinConcurrency        = 1
	MaxConcurrency        = 4
	DefaultFileIntervalMS = 2000
	DefaultJitterMS       = 500

	// 进度节流与单文件换链重试上限。
	defaultProgressInterval      = 500 * time.Millisecond
	defaultProgressBytesStep     = 2 * 1024 * 1024
	defaultMaxURLRefreshAttempts = 3
	defaultCacheFreshness        = 15 * time.Minute
	defaultListPageSize          = 50
	maxListPageSize              = 200
	defaultDirListPageLimit      = 1000
	maxDirExpandEntries          = 50000

	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrInvalidInput 表示下载请求参数非法。
	ErrInvalidInput = errors.New("invalid download input")
	// ErrUnsupportedConflictPolicy 严禁任何非 skip_and_record / rename_with_suffix 的冲突策略（杜绝 overwrite）。
	ErrUnsupportedConflictPolicy = errors.New("only conflict_policy 'skip_and_record' or 'rename_with_suffix' is allowed")
	// ErrDownloadDirNotConfigured 表示尚未显式配置 DECK_DOWNLOAD_DIR。
	ErrDownloadDirNotConfigured = errors.New("DECK_DOWNLOAD_DIR is not configured")
	// ErrDownloadDirReadOnly 表示下载目录处于只读挂载（ro）态，拒绝写入。
	ErrDownloadDirReadOnly = errors.New("download directory is mounted read-only")
	// ErrDownloadDirUnavailable 表示下载目录不存在、非目录或不可访问。
	ErrDownloadDirUnavailable = errors.New("download directory is unavailable")
	// ErrPathIsolationViolation 表示目标路径或下载目录违反物理隔离红线（与 /sources、/data、DataDir 或已配置 local_root 重叠，或存在路径穿越/符号链接逃逸）。
	ErrPathIsolationViolation = errors.New("download path violates isolation boundary")
	// ErrChecksumUnavailable 表示没有可用于校验的预期 SHA-1，保留已有断点。
	ErrChecksumUnavailable = errors.New("cannot verify download without a valid expected SHA-1")
	// ErrChecksumMismatch 表示下载完成后的全量流式 SHA-1 校验未通过，拒绝落盘。
	ErrChecksumMismatch = errors.New("downloaded file SHA-1 checksum mismatch")
	// ErrSizeMismatch 表示下载完成后的文件体积与预期不符，拒绝落盘。
	ErrSizeMismatch = errors.New("downloaded file size mismatch")
	// ErrAccountNotFound 表示目标 115 账号不存在。
	ErrAccountNotFound = errors.New("account not found")
	// ErrCompareRunNotFound 表示指定的离线比对批次不存在。
	ErrCompareRunNotFound = errors.New("compare run not found")
	// ErrTaskNotFound 表示下载任务不存在。
	ErrTaskNotFound = errors.New("download task not found")
	// ErrTaskAlreadyRunning 表示下载任务当前正在运行中。
	ErrTaskAlreadyRunning = errors.New("download task is already running")
	// ErrTaskNotRunning 表示下载任务当前未在运行，无法暂停。
	ErrTaskNotRunning = errors.New("download task is not running")
	// ErrTaskNotResumable 表示下载任务当前状态不可恢复或已无未完成项。
	ErrTaskNotResumable = errors.New("download task cannot be resumed")
	// ErrTaskNotCancellable 表示下载任务已结束，无法取消。
	ErrTaskNotCancellable = errors.New("download task cannot be cancelled")
	// ErrTaskRunning 表示下载任务正在运行中，禁止删除记录。
	ErrTaskRunning = errors.New("cannot delete a running download task")
)

// AccountRuntime 抽象下载引擎对账号运行时的最小依赖，解耦 accounts.Manager 便于单测与模块装配。
type AccountRuntime interface {
	GetProvider(ctx context.Context, accountID string) (provider.CloudProvider, error)
	MarkAuthExpired(ctx context.Context, accountID, authType, reason string) error
	RiskGuard() *risk.Guard
}

// StorageStatus 描述独立下载卷 DECK_DOWNLOAD_DIR 的启用状态、挂载态与隔离诊断结果。
// 严禁在此结构中暴露宿主机绝对路径。
type StorageStatus struct {
	Configured  bool   `json:"configured"`
	Enabled     bool   `json:"enabled"`
	Isolated    bool   `json:"isolated"`
	MountStatus string `json:"mount_status"` // "rw" | "ro" | "unknown" | ""
	Reason      string `json:"reason,omitempty"`
}

// ResolvedTarget 描述经过 PathGuard 强校验后的安全落盘目标信息。
type ResolvedTarget struct {
	BaseDir      string
	DestSubdir   string
	FinalRelPath string
	PartRelPath  string
	FinalAbsPath string
	PartAbsPath  string
}

// ServiceConfig 配置校验补全下载引擎服务。
type ServiceConfig struct {
	DB               *db.DB
	Accounts         AccountRuntime
	EventBus         events.Bus
	DownloadDir      string
	DataDir          string
	ExtraForbidden   []string
	HTTPClient       *http.Client
	CheckMountFunc   func(path string) syncmod.MountCheckResult
	Clock            func() time.Time
	Sleep            func(ctx context.Context, d time.Duration) error
	ProgressInterval time.Duration
	ProgressBytes    int64
	CacheFreshness   time.Duration
	MaxURLRefreshes  int
}

// CreateTaskInput 创建补全下载任务的入参，支持 file / dir / compare_remote_only 三种来源。
type CreateTaskInput struct {
	AccountID         string  `json:"account_id"`
	Name              string  `json:"name,omitempty"`
	SourceType        string  `json:"source_type"`
	PickCode          string  `json:"pick_code,omitempty"`
	FileID            string  `json:"file_id,omitempty"`
	FileName          string  `json:"file_name,omitempty"`
	RemotePath        string  `json:"remote_path,omitempty"`
	ExpectedSize      int64   `json:"expected_size,omitempty"`
	ExpectedSHA1      string  `json:"expected_sha1,omitempty"`
	RemoteCID         string  `json:"remote_cid,omitempty"`
	RemotePathDisplay string  `json:"remote_path_display,omitempty"`
	UseCache          *bool   `json:"use_cache,omitempty"`
	CompareRunID      string  `json:"compare_run_id,omitempty"`
	ItemIDs           []int64 `json:"item_ids,omitempty"`
	DestSubdir        string  `json:"dest_subdir,omitempty"`
	ConflictPolicy    string  `json:"conflict_policy,omitempty"`
	Concurrency       int     `json:"concurrency,omitempty"`
	FileIntervalMS    *int    `json:"file_interval_ms,omitempty"`
	JitterMS          *int    `json:"jitter_ms,omitempty"`
	RateLimitKBps     int     `json:"rate_limit_kbps,omitempty"`
}

// ListTasksFilter 定义分页筛选下载任务的条件。
type ListTasksFilter struct {
	AccountID string
	Status    string
	Limit     int
	Offset    int
}

// ListItemsFilter 定义分页筛选单任务文件明细的条件。
type ListItemsFilter struct {
	Status   string
	Search   string
	Page     int
	PageSize int
}

// Task 表示持久化在 download_tasks 表中的批量补全下载任务视图。
type Task struct {
	ID                string     `json:"id"`
	AccountID         string     `json:"account_id"`
	Name              string     `json:"name"`
	SourceType        string     `json:"source_type"`
	RemoteCID         string     `json:"remote_cid"`
	RemotePathDisplay string     `json:"remote_path_display"`
	CompareRunID      string     `json:"compare_run_id,omitempty"`
	DestSubdir        string     `json:"dest_subdir"`
	ConflictPolicy    string     `json:"conflict_policy"`
	Concurrency       int        `json:"concurrency"`
	FileIntervalMS    int        `json:"file_interval_ms"`
	JitterMS          int        `json:"jitter_ms"`
	RateLimitKBps     int        `json:"rate_limit_kbps"`
	Status            string     `json:"status"`
	TotalFiles        int64      `json:"total_files"`
	CompletedFiles    int64      `json:"completed_files"`
	SkippedFiles      int64      `json:"skipped_files"`
	ConflictFiles     int64      `json:"conflict_files"`
	FailedFiles       int64      `json:"failed_files"`
	TotalBytes        int64      `json:"total_bytes"`
	DownloadedBytes   int64      `json:"downloaded_bytes"`
	ChannelUsed       string     `json:"channel_used,omitempty"`
	ErrorMessage      string     `json:"error_message,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	StartedAt         *time.Time `json:"started_at,omitempty"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	UpdatedAt         time.Time  `json:"updated_at"`
	Running           bool       `json:"running"`
	Resumable         bool       `json:"resumable"`
}

// Item 表示持久化在 download_items 表中的单文件断点下载与 SHA-1 校验明细。
// 所有路径列仅保存相对 DECK_DOWNLOAD_DIR 的相对路径，绝不持久化宿主机绝对路径或带签名 URL。
type Item struct {
	ID              string     `json:"id"`
	TaskID          string     `json:"task_id"`
	AccountID       string     `json:"account_id"`
	RemoteFileID    string     `json:"remote_file_id,omitempty"`
	RemotePickCode  string     `json:"remote_pick_code"`
	RemotePath      string     `json:"remote_path,omitempty"`
	FileName        string     `json:"file_name"`
	RelPath         string     `json:"rel_path"`
	ExpectedSize    int64      `json:"expected_size"`
	ExpectedSHA1    string     `json:"expected_sha1,omitempty"`
	DownloadedBytes int64      `json:"downloaded_bytes"`
	VerifiedSHA1    string     `json:"verified_sha1,omitempty"`
	PartRelPath     string     `json:"part_rel_path,omitempty"`
	FinalRelPath    string     `json:"final_rel_path,omitempty"`
	ETag            string     `json:"etag,omitempty"`
	Status          string     `json:"status"`
	Attempts        int        `json:"attempts"`
	ConflictReason  string     `json:"conflict_reason,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
}

// ItemsPage 表示分页返回的下载文件明细列表。
type ItemsPage struct {
	Items    []Item `json:"items"`
	Total    int64  `json:"total"`
	Page     int    `json:"page"`
	PageSize int    `json:"page_size"`
}

// Summary 为总览与下载面板提供的汇总统计。
type Summary struct {
	TotalTasks      int64         `json:"total_tasks"`
	ActiveTasks     int64         `json:"active_tasks"`
	PendingTasks    int64         `json:"pending_tasks"`
	PausedTasks     int64         `json:"paused_tasks"`
	CompletedTasks  int64         `json:"completed_tasks"`
	FailedTasks     int64         `json:"failed_tasks"`
	TotalFiles      int64         `json:"total_files"`
	CompletedFiles  int64         `json:"completed_files"`
	SkippedFiles    int64         `json:"skipped_files"`
	ConflictFiles   int64         `json:"conflict_files"`
	FailedFiles     int64         `json:"failed_files"`
	TotalBytes      int64         `json:"total_bytes"`
	DownloadedBytes int64         `json:"downloaded_bytes"`
	Storage         StorageStatus `json:"storage"`
}

// RecoverySummary 记录服务重启自愈时重置的残留下载任务与文件项数量。
type RecoverySummary struct {
	RecoveredTasks int64 `json:"recovered_tasks"`
	ResetItems     int64 `json:"reset_items"`
}

// DeleteTaskResult 描述删除非运行态任务记录的结果。
type DeleteTaskResult struct {
	Deleted          bool  `json:"deleted"`
	LocalOnly        bool  `json:"local_only"`
	CleanedPartFiles int64 `json:"cleaned_part_files"`
}

// ProgressPayload 为 SSE 事件 download.progress 的实时进度载荷。
// 严禁包含签名直链 URL、Cookie 或宿主机绝对路径。
type ProgressPayload struct {
	TaskID              string    `json:"task_id"`
	ItemID              string    `json:"item_id"`
	AccountID           string    `json:"account_id"`
	RelPath             string    `json:"rel_path"`
	Phase               string    `json:"phase"` // "fetching_url" | "downloading" | "verifying" | "committing" | "completed"
	Channel             string    `json:"channel,omitempty"`
	DownloadedBytes     int64     `json:"downloaded_bytes"`
	ExpectedSize        int64     `json:"expected_size"`
	TaskDownloadedBytes int64     `json:"task_downloaded_bytes"`
	TaskTotalBytes      int64     `json:"task_total_bytes"`
	BytesPerSecond      float64   `json:"bytes_per_second"`
	Resumed             bool      `json:"resumed,omitempty"`
	Timestamp           time.Time `json:"timestamp"`
}

// TaskUpdatedPayload 为 SSE 事件 download.task_updated 的任务状态变更载荷。
type TaskUpdatedPayload struct {
	TaskID    string `json:"task_id"`
	AccountID string `json:"account_id"`
	Status    string `json:"status"`
	Task      Task   `json:"task"`
}
