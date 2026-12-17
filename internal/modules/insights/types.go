package insights

import (
	"errors"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
)

const (
	// 巡检触发方式（严格匹配 002_insights.sql patrol_runs.trigger_type CHECK 约束）。
	TriggerManual   = "manual"
	TriggerCron     = "cron"
	TriggerRecovery = "recovery"

	// 巡检批次状态（严格匹配 002_insights.sql patrol_runs.status CHECK 约束）。
	PatrolStatusPending     = "pending"
	PatrolStatusRunning     = "running"
	PatrolStatusPausedRisk  = "paused_risk"
	PatrolStatusCancelled   = "cancelled"
	PatrolStatusCompleted   = "completed"
	PatrolStatusFailed      = "failed"
	PatrolStatusInterrupted = "interrupted"

	// 进程内事件总线事件类型（供 SSE 实时推送；完成/失败通知事件常量复用 notify 包定义）。
	EventPatrolUpdated = "insights.patrol_updated"

	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrInvalidPatrol 表示定时盘库巡检计划或入参非法。
	ErrInvalidPatrol = errors.New("invalid patrol schedule input")
	// ErrAccountNotFound 表示目标 115 账号不存在。
	ErrAccountNotFound = errors.New("account not found")
	// ErrPatrolNotFound 表示指定的定时巡检计划不存在。
	ErrPatrolNotFound = errors.New("patrol schedule not found")
	// ErrPatrolRunNotFound 表示指定的巡检执行记录不存在。
	ErrPatrolRunNotFound = errors.New("patrol run not found")
	// ErrPatrolAlreadyRunning 表示同一巡检计划已有活跃执行批次。
	ErrPatrolAlreadyRunning = errors.New("patrol schedule is already running")
)

// Config 聚合盘库与治理 DeckModule 装配所需的全部核心领域引擎与基础设施。
type Config struct {
	DB             *db.DB
	Accounts       snapshot.AccountRuntime
	Snapshots      *snapshot.Service
	Compares       *compare.Service
	Naming         *naming.Service
	Storage        *storage.Service
	EventBus       events.Bus
	Clock          func() time.Time
	CheckMountFunc func(localRoot string) syncmod.MountCheckResult
}

// RecoverySummary 记录服务启动自愈阶段恢复的盘库治理中断任务数。
type RecoverySummary struct {
	RecoveredSnapshots    int64 `json:"recovered_snapshots"`
	RecoveredCompares     int64 `json:"recovered_compares"`
	RecoveredNamingAudits int64 `json:"recovered_naming_audits"`
	RecoveredPatrolRuns   int64 `json:"recovered_patrol_runs"`
}

// Total 返回全部被标记为 interrupted 的盘库治理遗留任务总数。
func (r RecoverySummary) Total() int64 {
	return r.RecoveredSnapshots + r.RecoveredCompares + r.RecoveredNamingAudits + r.RecoveredPatrolRuns
}

// Summary 为 GET /api/v1/modules/insights/summary 返回的盘库与空间洞察总览指标。
type Summary struct {
	AccountID              string     `json:"account_id,omitempty"`
	ActiveSnapshots        int64      `json:"active_snapshots"`
	ActiveCompares         int64      `json:"active_compares"`
	ActiveNamingAudits     int64      `json:"active_naming_audits"`
	ActivePatrolRuns       int64      `json:"active_patrol_runs"`
	PatrolSchedulesTotal   int64      `json:"patrol_schedules_total"`
	PatrolSchedulesEnabled int64      `json:"patrol_schedules_enabled"`
	LatestSnapshotID       string     `json:"latest_snapshot_id,omitempty"`
	LatestSnapshotAt       *time.Time `json:"latest_snapshot_at,omitempty"`
	LatestSnapshotStatus   string     `json:"latest_snapshot_status,omitempty"`
	CachedFiles            int64      `json:"cached_files"`
	CachedDirs             int64      `json:"cached_dirs"`
	CachedBytes            int64      `json:"cached_bytes"`
	DuplicateGroups        int64      `json:"duplicate_groups"`
	DuplicateFiles         int64      `json:"duplicate_files"`
	ReclaimableBytes       int64      `json:"reclaimable_bytes"`
	LatestCompareRunID     string     `json:"latest_compare_run_id,omitempty"`
	LatestCompareAt        *time.Time `json:"latest_compare_at,omitempty"`
	LatestConflictCount    int64      `json:"latest_conflict_count"`
	LatestLocalOnlyCount   int64      `json:"latest_local_only_count"`
	LatestNamingRunID      string     `json:"latest_naming_run_id,omitempty"`
	LatestNamingAt         *time.Time `json:"latest_naming_at,omitempty"`
	LatestNamingIssueCount int64      `json:"latest_naming_issue_count"`
	LatestPatrolRunID      string     `json:"latest_patrol_run_id,omitempty"`
	LatestPatrolAt         *time.Time `json:"latest_patrol_at,omitempty"`
	LatestPatrolStatus     string     `json:"latest_patrol_status,omitempty"`
}

// PatrolSchedule 表示持久化在 patrol_schedules 表中的定时盘库巡检计划。
type PatrolSchedule struct {
	ID                 string     `json:"id"`
	AccountID          string     `json:"account_id"`
	Name               string     `json:"name"`
	Enabled            bool       `json:"enabled"`
	ScheduleCron       string     `json:"schedule_cron"`
	RootCID            string     `json:"root_cid"`
	RootPathDisplay    string     `json:"root_path_display"`
	SnapshotMode       string     `json:"snapshot_mode"`
	SyncJobID          string     `json:"sync_job_id,omitempty"`
	LocalRoot          string     `json:"local_root,omitempty"`
	ExcludeRules       []string   `json:"exclude_rules"`
	RunCompare         bool       `json:"run_compare"`
	RunNamingAudit     bool       `json:"run_naming_audit"`
	RunStorageInsights bool       `json:"run_storage_insights"`
	NotifyOnComplete   bool       `json:"notify_on_complete"`
	NotifyOnlyOnIssues bool       `json:"notify_only_on_issues"`
	LastRunAt          *time.Time `json:"last_run_at,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// PatrolScheduleView 为对外返回的巡检计划完整视图，附带实时只读挂载探测与运行态。
type PatrolScheduleView struct {
	PatrolSchedule
	SourceMount           *syncmod.MountCheckResult `json:"source_mount,omitempty"`
	SourceWritableWarning bool                      `json:"source_writable_warning"`
	Running               bool                      `json:"running"`
	LastRun               *PatrolRun                `json:"last_run,omitempty"`
}

// CreatePatrolInput 定义创建定时盘库巡检计划的请求入参。
type CreatePatrolInput struct {
	AccountID          string   `json:"account_id"`
	Name               string   `json:"name"`
	Enabled            *bool    `json:"enabled,omitempty"`
	ScheduleCron       string   `json:"schedule_cron"`
	RootCID            string   `json:"root_cid,omitempty"`
	RootPathDisplay    string   `json:"root_path_display,omitempty"`
	SnapshotMode       string   `json:"snapshot_mode,omitempty"`
	SyncJobID          string   `json:"sync_job_id,omitempty"`
	LocalRoot          string   `json:"local_root,omitempty"`
	ExcludeRules       []string `json:"exclude_rules,omitempty"`
	RunCompare         *bool    `json:"run_compare,omitempty"`
	RunNamingAudit     *bool    `json:"run_naming_audit,omitempty"`
	RunStorageInsights *bool    `json:"run_storage_insights,omitempty"`
	NotifyOnComplete   *bool    `json:"notify_on_complete,omitempty"`
	NotifyOnlyOnIssues *bool    `json:"notify_only_on_issues,omitempty"`
}

// UpdatePatrolInput 定义更新定时盘库巡检计划的请求入参（account_id 创建后不可变更）。
type UpdatePatrolInput struct {
	Name               *string   `json:"name,omitempty"`
	Enabled            *bool     `json:"enabled,omitempty"`
	ScheduleCron       *string   `json:"schedule_cron,omitempty"`
	RootCID            *string   `json:"root_cid,omitempty"`
	RootPathDisplay    *string   `json:"root_path_display,omitempty"`
	SnapshotMode       *string   `json:"snapshot_mode,omitempty"`
	SyncJobID          *string   `json:"sync_job_id,omitempty"`
	LocalRoot          *string   `json:"local_root,omitempty"`
	ExcludeRules       *[]string `json:"exclude_rules,omitempty"`
	RunCompare         *bool     `json:"run_compare,omitempty"`
	RunNamingAudit     *bool     `json:"run_naming_audit,omitempty"`
	RunStorageInsights *bool     `json:"run_storage_insights,omitempty"`
	NotifyOnComplete   *bool     `json:"notify_on_complete,omitempty"`
	NotifyOnlyOnIssues *bool     `json:"notify_only_on_issues,omitempty"`
}

// PatrolSummary 为落库在 patrol_runs.summary_json 中的严格脱敏聚合摘要（绝不含任何路径或文件名）。
type PatrolSummary struct {
	SnapshotStatus   string `json:"snapshot_status,omitempty"`
	SnapshotStrategy string `json:"snapshot_strategy,omitempty"`
	SnapshotChannel  string `json:"snapshot_channel,omitempty"`
	CompareExecuted  bool   `json:"compare_executed"`
	NamingExecuted   bool   `json:"naming_executed"`
	NamingSourceType string `json:"naming_source_type,omitempty"`
	StorageExecuted  bool   `json:"storage_executed"`
	TotalFiles       int64  `json:"total_files"`
	TotalBytes       int64  `json:"total_bytes"`
	DuplicateGroups  int64  `json:"duplicate_groups"`
	ReclaimableBytes int64  `json:"reclaimable_bytes"`
	LocalOnlyCount   int64  `json:"local_only_count"`
	ConflictCount    int64  `json:"conflict_count"`
	NamingIssueCount int64  `json:"naming_issue_count"`
	HasIssues        bool   `json:"has_issues"`
}

// PatrolRun 表示持久化在 patrol_runs 表中的单次盘库巡检执行记录（脱敏汇总指标）。
type PatrolRun struct {
	ID               string         `json:"id"`
	ScheduleID       string         `json:"schedule_id"`
	ScheduleName     string         `json:"schedule_name,omitempty"`
	AccountID        string         `json:"account_id"`
	TriggerType      string         `json:"trigger_type"`
	Status           string         `json:"status"`
	SnapshotID       string         `json:"snapshot_id,omitempty"`
	CompareRunID     string         `json:"compare_run_id,omitempty"`
	NamingRunID      string         `json:"naming_run_id,omitempty"`
	TotalFiles       int64          `json:"total_files"`
	TotalBytes       int64          `json:"total_bytes"`
	ReclaimableBytes int64          `json:"reclaimable_bytes"`
	DuplicateGroups  int64          `json:"duplicate_groups"`
	LocalOnlyCount   int64          `json:"local_only_count"`
	ConflictCount    int64          `json:"conflict_count"`
	NamingIssueCount int64          `json:"naming_issue_count"`
	Summary          *PatrolSummary `json:"summary,omitempty"`
	ErrorMessage     string         `json:"error_message,omitempty"`
	StartedAt        time.Time      `json:"started_at"`
	FinishedAt       *time.Time     `json:"finished_at,omitempty"`
	UpdatedAt        time.Time      `json:"updated_at"`
	Running          bool           `json:"running"`
}

// ListPatrolsFilter 定义查询巡检计划列表的筛选参数。
type ListPatrolsFilter struct {
	AccountID string
}

// ListPatrolRunsFilter 定义分页查询巡检执行历史的筛选参数。
type ListPatrolRunsFilter struct {
	ScheduleID string
	AccountID  string
	Status     string
	Page       int
	PageSize   int
}

// PatrolRunsPage 为巡检执行历史分页返回结构。
type PatrolRunsPage struct {
	Items    []PatrolRun `json:"items"`
	Total    int64       `json:"total"`
	Page     int         `json:"page"`
	PageSize int         `json:"page_size"`
}

// PatrolUpdatedPayload 为 SSE 事件 insights.patrol_updated 的脱敏载荷（严禁包含任何路径或文件名）。
type PatrolUpdatedPayload struct {
	ScheduleID   string    `json:"schedule_id"`
	ScheduleName string    `json:"schedule_name"`
	RunID        string    `json:"run_id"`
	AccountID    string    `json:"account_id"`
	Status       string    `json:"status"`
	Run          PatrolRun `json:"run"`
}
