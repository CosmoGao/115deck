package syncmod

import (
	"errors"
	"time"
)

const (
	// ConflictPolicySkipAndRecord 为唯一允许的冲突策略：同名异哈希绝不覆盖、绝不删除，只记队列。
	ConflictPolicySkipAndRecord = "skip_and_record"

	// 默认小文件体积阈值（64 KiB）与单目录小文件密度预警阈值。
	DefaultSmallFileBytes            int64 = 64 * 1024
	DefaultSmallFileDensityThreshold int   = 500

	// 同步任务状态与文件索引状态常量（严格匹配 001_init.sql CHECK 约束）。
	RunStatusPending     = "pending"
	RunStatusRunning     = "running"
	RunStatusPaused      = "paused"
	RunStatusPausedRisk  = "paused_risk"
	RunStatusCancelled   = "cancelled"
	RunStatusCompleted   = "completed"
	RunStatusFailed      = "failed"
	RunStatusInterrupted = "interrupted"

	TriggerManual   = "manual"
	TriggerCron     = "cron"
	TriggerRecovery = "recovery"

	FileStatePending       = "pending"
	FileStateUploading     = "uploading"
	FileStateSynced        = "synced"
	FileStateConflict      = "conflict"
	FileStateNamingBlocked = "naming_blocked"
	FileStateFailed        = "failed"
	FileStateAcknowledged  = "acknowledged"
	FileStateSkipped       = "skipped"

	// 进程内事件总线事件类型（供 SSE 与通知模块订阅）。
	EventTransferProgress = "sync.transfer_progress"
	EventRunUpdated       = "sync.run_updated"
	EventIssueDetected    = "sync.issue_detected"

	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrJobNotFound 表示同步任务不存在。
	ErrJobNotFound = errors.New("sync job not found")
	// ErrRunNotFound 表示同步批次不存在。
	ErrRunNotFound = errors.New("sync run not found")
	// ErrIssueNotFound 表示冲突或命名异常记录不存在。
	ErrIssueNotFound = errors.New("sync issue not found")
	// ErrInvalidJob 表示同步任务配置非法。
	ErrInvalidJob = errors.New("invalid sync job configuration")
	// ErrJobAlreadyRunning 表示该任务已有运行中的同步批次。
	ErrJobAlreadyRunning = errors.New("sync job is already running")
	// ErrJobNotRunning 表示该任务当前未在运行。
	ErrJobNotRunning = errors.New("sync job is not running")
	// ErrUnsupportedConflictPolicy 严禁任何非 skip_and_record 的冲突策略。
	ErrUnsupportedConflictPolicy = errors.New("only conflict_policy='skip_and_record' is allowed")
)

// MountCheckResult 描述通过 /proc/self/mountinfo 只读检测源目录挂载状态的结论。
type MountCheckResult struct {
	Path                  string `json:"path"`
	ResolvedPath          string `json:"resolved_path,omitempty"`
	Exists                bool   `json:"exists"`
	IsDir                 bool   `json:"is_dir"`
	MountPoint            string `json:"mount_point,omitempty"`
	FSType                string `json:"fs_type,omitempty"`
	Status                string `json:"status"` // "ro" | "rw" | "unknown"
	ReadOnly              bool   `json:"read_only"`
	SourceWritableWarning bool   `json:"source_writable_warning"`
	Message               string `json:"message,omitempty"`
}

// Job 表示持久化在 sync_jobs 表中的单向增量同步任务。
type Job struct {
	ID                string    `json:"id"`
	AccountID         string    `json:"account_id"`
	Name              string    `json:"name"`
	LocalRoot         string    `json:"local_root"`
	RemoteCID         string    `json:"remote_cid"`
	RemotePathDisplay string    `json:"remote_path_display"`
	Enabled           bool      `json:"enabled"`
	ScheduleCron      string    `json:"schedule_cron"`
	Concurrency       int       `json:"concurrency"`
	FileIntervalMS    int       `json:"file_interval_ms"`
	JitterMS          int       `json:"jitter_ms"`
	RateLimitKBps     int       `json:"rate_limit_kbps"`
	MinFileSizeBytes  int64     `json:"min_file_size_bytes"`
	ExcludeRules      []string  `json:"exclude_rules"`
	ConflictPolicy    string    `json:"conflict_policy"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// JobView 为 REST API 输出的任务视图，附带只读挂载检测告警、运行态与最近批次摘要。
type JobView struct {
	Job
	Running               bool             `json:"running"`
	ActiveRunID           string           `json:"active_run_id,omitempty"`
	SourceMount           MountCheckResult `json:"source_mount"`
	SourceWritableWarning bool             `json:"source_writable_warning"`
	LatestRun             *Run             `json:"latest_run,omitempty"`
	PendingCount          int64            `json:"pending_count"`
	SyncedCount           int64            `json:"synced_count"`
	ConflictCount         int64            `json:"conflict_count"`
	NamingBlockedCount    int64            `json:"naming_blocked_count"`
	FailedCount           int64            `json:"failed_count"`
}

// CreateJobInput 创建同步任务的请求入参。
type CreateJobInput struct {
	AccountID         string   `json:"account_id"`
	Name              string   `json:"name"`
	LocalRoot         string   `json:"local_root"`
	RemoteCID         string   `json:"remote_cid"`
	RemotePathDisplay string   `json:"remote_path_display,omitempty"`
	Enabled           *bool    `json:"enabled,omitempty"`
	ScheduleCron      string   `json:"schedule_cron,omitempty"`
	Concurrency       int      `json:"concurrency,omitempty"`
	FileIntervalMS    *int     `json:"file_interval_ms,omitempty"`
	JitterMS          *int     `json:"jitter_ms,omitempty"`
	RateLimitKBps     int      `json:"rate_limit_kbps,omitempty"`
	MinFileSizeBytes  int64    `json:"min_file_size_bytes,omitempty"`
	ExcludeRules      []string `json:"exclude_rules,omitempty"`
	ConflictPolicy    string   `json:"conflict_policy,omitempty"`
}

// UpdateJobInput 更新同步任务的请求入参。
type UpdateJobInput struct {
	Name              *string   `json:"name,omitempty"`
	LocalRoot         *string   `json:"local_root,omitempty"`
	RemoteCID         *string   `json:"remote_cid,omitempty"`
	RemotePathDisplay *string   `json:"remote_path_display,omitempty"`
	Enabled           *bool     `json:"enabled,omitempty"`
	ScheduleCron      *string   `json:"schedule_cron,omitempty"`
	Concurrency       *int      `json:"concurrency,omitempty"`
	FileIntervalMS    *int      `json:"file_interval_ms,omitempty"`
	JitterMS          *int      `json:"jitter_ms,omitempty"`
	RateLimitKBps     *int      `json:"rate_limit_kbps,omitempty"`
	MinFileSizeBytes  *int64    `json:"min_file_size_bytes,omitempty"`
	ExcludeRules      *[]string `json:"exclude_rules,omitempty"`
	ConflictPolicy    *string   `json:"conflict_policy,omitempty"`
}

// Run 表示持久化在 sync_runs 表中的一次同步执行批次。
type Run struct {
	ID                 string     `json:"id"`
	JobID              string     `json:"job_id"`
	TriggerType        string     `json:"trigger_type"`
	AuthChannelUsed    string     `json:"auth_channel_used"`
	Status             string     `json:"status"`
	ScannedFiles       int64      `json:"scanned_files"`
	SkippedFiles       int64      `json:"skipped_files"`
	UploadedRapid      int64      `json:"uploaded_rapid"`
	UploadedOSS        int64      `json:"uploaded_oss"`
	ConflictCount      int64      `json:"conflict_count"`
	NamingBlockedCount int64      `json:"naming_blocked_count"`
	FailedCount        int64      `json:"failed_count"`
	BytesUploaded      int64      `json:"bytes_uploaded"`
	ErrorMessage       string     `json:"error_message,omitempty"`
	StartedAt          time.Time  `json:"started_at"`
	FinishedAt         *time.Time `json:"finished_at,omitempty"`
}

// FileIndexItem 表示 local_file_index 表中的本地文件索引与队列项。
type FileIndexItem struct {
	ID             string     `json:"id"`
	JobID          string     `json:"job_id"`
	RelPath        string     `json:"rel_path"`
	Size           int64      `json:"size"`
	MtimeNS        int64      `json:"mtime_ns"`
	PreSHA1        string     `json:"pre_sha1,omitempty"`
	FullSHA1       string     `json:"full_sha1,omitempty"`
	SyncState      string     `json:"sync_state"`
	RemoteFileID   string     `json:"remote_file_id,omitempty"`
	RemotePickCode string     `json:"remote_pick_code,omitempty"`
	ConflictReason string     `json:"conflict_reason,omitempty"`
	NamingIssue    string     `json:"naming_issue,omitempty"`
	LastError      string     `json:"last_error,omitempty"`
	LastSyncedAt   *time.Time `json:"last_synced_at,omitempty"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// IssueItem 为冲突与命名异常待处理清单项（仅允许非破坏性的标记已知晓操作）。
type IssueItem struct {
	ID             string    `json:"id"`
	JobID          string    `json:"job_id"`
	JobName        string    `json:"job_name"`
	RelPath        string    `json:"rel_path"`
	Size           int64     `json:"size"`
	IssueType      string    `json:"issue_type"` // "conflict" | "naming_blocked"
	SyncState      string    `json:"sync_state"`
	Reason         string    `json:"reason"`
	Suggestion     string    `json:"suggestion"`
	RemoteFileID   string    `json:"remote_file_id,omitempty"`
	RemotePickCode string    `json:"remote_pick_code,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Summary 为总览页提供累计秒传率、待处理冲突数与命名异常数等汇总指标。
type Summary struct {
	TotalJobs          int64   `json:"total_jobs"`
	ActiveRuns         int64   `json:"active_runs"`
	TotalUploadedRapid int64   `json:"total_uploaded_rapid"`
	TotalUploadedOSS   int64   `json:"total_uploaded_oss"`
	RapidHitRate       float64 `json:"rapid_hit_rate"`
	TotalBytesUploaded int64   `json:"total_bytes_uploaded"`
	PendingFiles       int64   `json:"pending_files"`
	ConflictCount      int64   `json:"conflict_count"`
	NamingBlockedCount int64   `json:"naming_blocked_count"`
	FailedCount        int64   `json:"failed_count"`
}

// TransferProgressPayload 为通过 SSE 广播的实时文件传输进度载荷。
type TransferProgressPayload struct {
	JobID            string    `json:"job_id"`
	RunID            string    `json:"run_id"`
	AccountID        string    `json:"account_id"`
	FileIndexID      string    `json:"file_index_id"`
	RelPath          string    `json:"rel_path"`
	Phase            string    `json:"phase"` // "hashing" | "init" | "uploading" | "rapid_hit" | "completed"
	Channel          string    `json:"channel,omitempty"`
	BytesTransferred int64     `json:"bytes_transferred"`
	TotalBytes       int64     `json:"total_bytes"`
	BytesPerSecond   float64   `json:"bytes_per_second"`
	CurrentPart      int32     `json:"current_part,omitempty"`
	TotalParts       int32     `json:"total_parts,omitempty"`
	CompletedParts   int32     `json:"completed_parts,omitempty"`
	Resumed          bool      `json:"resumed,omitempty"`
	Timestamp        time.Time `json:"timestamp"`
}

// RecoverySummary 记录服务重启自愈时清理的中断批次与文件数量。
type RecoverySummary struct {
	RecoveredRuns      int64 `json:"recovered_runs"`
	ResetUploading     int64 `json:"reset_uploading_files"`
	ExpiredCheckpoints int64 `json:"expired_checkpoints_cleaned"`
}
