package snapshot

import (
	"context"
	"errors"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

const (
	// 快照采集请求模式（严格匹配 002_insights.sql tree_snapshots.mode_requested CHECK 约束）。
	ModeAuto      = "auto"
	ModeExportDir = "export_dir"
	ModePagedBFS  = "paged_bfs"

	// 快照实际执行策略（严格匹配 002_insights.sql tree_snapshots.strategy_used CHECK 约束）。
	StrategyExportDir            = "export_dir"
	StrategyPagedBFS             = "paged_bfs"
	StrategyExportDirFallbackBFS = "export_dir_fallback_bfs"

	// 快照生命周期状态（严格匹配 002_insights.sql tree_snapshots.status CHECK 约束）。
	StatusPending     = "pending"
	StatusRunning     = "running"
	StatusPaused      = "paused"
	StatusPausedRisk  = "paused_risk"
	StatusCancelled   = "cancelled"
	StatusCompleted   = "completed"
	StatusFailed      = "failed"
	StatusInterrupted = "interrupted"

	// 分页目录列举条数范围与默认值（匹配 002_insights.sql page_size CHECK 约束）。
	DefaultPageSize = 1000
	MinPageSize     = 50
	MaxPageSize     = 1150

	// 进程内事件总线事件类型（供 SSE 实时推送）。
	EventSnapshotProgress = "insights.snapshot_progress"
	EventSnapshotUpdated  = "insights.snapshot_updated"

	defaultProgressThrottle = 300 * time.Millisecond
	defaultExportPollDelay  = 1 * time.Second
	defaultExportMaxPolls   = 10

	queueStatePending    = "pending"
	queueStateInProgress = "in_progress"
	queueStateDone       = "done"

	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrInvalidInput 表示快照请求参数非法（如缺失账号 ID、非法模式或分页大小越界）。
	ErrInvalidInput = errors.New("invalid snapshot input")
	// ErrAccountNotFound 表示目标 115 账号不存在。
	ErrAccountNotFound = errors.New("account not found")
	// ErrSnapshotNotFound 表示指定云端元数据快照记录不存在。
	ErrSnapshotNotFound = errors.New("tree snapshot not found")
	// ErrSnapshotAlreadyRunning 表示同一账号已存在运行中的快照任务。
	ErrSnapshotAlreadyRunning = errors.New("tree snapshot is already running for this account")
	// ErrSnapshotNotRunning 表示目标快照当前未在运行，无法取消。
	ErrSnapshotNotRunning = errors.New("tree snapshot is not running")
	// ErrSnapshotNotResumable 表示目标快照状态不允许续扫或已无未完成队列项。
	ErrSnapshotNotResumable = errors.New("tree snapshot cannot be resumed")
)

// AccountRuntime 为云端元数据快照引擎提供最小账号运行时依赖，解耦 accounts.Manager 便于单测与 T4 装配。
type AccountRuntime interface {
	GetProvider(ctx context.Context, accountID string) (provider.CloudProvider, error)
	MarkAuthExpired(ctx context.Context, accountID, authType, reason string) error
	RiskGuard() *risk.Guard
}

// ServiceConfig 配置云端元数据快照引擎。
type ServiceConfig struct {
	DB               *db.DB
	Accounts         AccountRuntime
	EventBus         events.Bus
	Clock            func() time.Time
	ProgressThrottle time.Duration
	ExportPollDelay  time.Duration
	ExportMaxPolls   int
}

// StartInput 定义发起云端元数据快照的入参。
type StartInput struct {
	AccountID       string `json:"account_id"`
	RootCID         string `json:"root_cid,omitempty"`
	RootPathDisplay string `json:"root_path_display,omitempty"`
	Mode            string `json:"mode,omitempty"`
	PageSize        int    `json:"page_size,omitempty"`
}

// ListFilter 定义查询快照历史记录的筛选条件。
type ListFilter struct {
	AccountID string
	RootCID   string
	Status    string
	Limit     int
	Offset    int
}

// Snapshot 表示持久化在 tree_snapshots 表中的单次云端目录树快照视图。
type Snapshot struct {
	ID              string     `json:"id"`
	AccountID       string     `json:"account_id"`
	RootCID         string     `json:"root_cid"`
	RootPathDisplay string     `json:"root_path_display"`
	ModeRequested   string     `json:"mode_requested"`
	StrategyUsed    string     `json:"strategy_used"`
	ChannelUsed     string     `json:"channel_used,omitempty"`
	Status          string     `json:"status"`
	PageSize        int        `json:"page_size"`
	DirsScanned     int64      `json:"dirs_scanned"`
	FilesScanned    int64      `json:"files_scanned"`
	TotalBytes      int64      `json:"total_bytes"`
	PendingDirs     int64      `json:"pending_dirs"`
	RequestsMade    int64      `json:"requests_made"`
	ExportID        string     `json:"export_id,omitempty"`
	CursorJSON      string     `json:"cursor_json,omitempty"`
	ErrorMessage    string     `json:"error_message,omitempty"`
	StartedAt       time.Time  `json:"started_at"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	UpdatedAt       time.Time  `json:"updated_at"`
	Running         bool       `json:"running"`
	Resumable       bool       `json:"resumable"`
}

// ProgressPayload 为 SSE 事件 insights.snapshot_progress 的实时进度载荷。
type ProgressPayload struct {
	SnapshotID      string    `json:"snapshot_id"`
	AccountID       string    `json:"account_id"`
	RootCID         string    `json:"root_cid"`
	RootPathDisplay string    `json:"root_path_display"`
	Status          string    `json:"status"`
	StrategyUsed    string    `json:"strategy_used"`
	ChannelUsed     string    `json:"channel_used,omitempty"`
	DirsScanned     int64     `json:"dirs_scanned"`
	FilesScanned    int64     `json:"files_scanned"`
	TotalBytes      int64     `json:"total_bytes"`
	PendingDirs     int64     `json:"pending_dirs"`
	RequestsMade    int64     `json:"requests_made"`
	CurrentDir      string    `json:"current_dir,omitempty"`
	Timestamp       time.Time `json:"timestamp"`
}

// UpdatedPayload 为 SSE 事件 insights.snapshot_updated 的状态变更载荷。
type UpdatedPayload struct {
	SnapshotID string   `json:"snapshot_id"`
	AccountID  string   `json:"account_id"`
	Status     string   `json:"status"`
	Snapshot   Snapshot `json:"snapshot"`
}
