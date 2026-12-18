package offline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

const (
	// 本地离线任务追踪状态枚举（严格匹配 003_v03_tasks.sql offline_tasks.status CHECK 约束）。
	StatusSubmitted   = "submitted"
	StatusPending     = "pending"
	StatusDownloading = "downloading"
	StatusCompleted   = "completed"
	StatusFailed      = "failed"
	StatusUnknown     = "unknown"

	// 进程内事件总线事件类型（供 SSE 实时推送；完成/失败通知事件常量复用 notify 包定义）。
	EventTaskUpdated = "offline.task_updated"

	// 批量提交与链接校验约束。
	MaxBatchURLs = 50
	MaxURLLength = 4096

	// 低频轮询与远端分页同步默认参数。
	DefaultPollInterval = 60 * time.Second
	DefaultPollJitter   = 10 * time.Second
	DefaultMaxSyncPages = 5

	// 本地历史列表分页默认与上限。
	DefaultPageSize = 20
	MaxPageSize     = 200

	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrInvalidInput 表示离线任务提交或查询入参非法（如非法协议、空链接、分页越界）。
	ErrInvalidInput = errors.New("invalid offline task input")
	// ErrAccountNotFound 表示目标 115 账号不存在。
	ErrAccountNotFound = errors.New("account not found")
	// ErrTaskNotFound 表示指定的本地离线任务记录不存在。
	ErrTaskNotFound = errors.New("offline task not found")
)

// URLValidationError 描述批量提交中单条离线链接的脱敏校验错误（严禁回显原始敏感链接）。
type URLValidationError struct {
	Index   int    `json:"index"`
	Message string `json:"message"`
}

// ValidationError 汇总批量链接校验失败明细，可通过 errors.Is(..., ErrInvalidInput) 识别。
type ValidationError struct {
	Message string               `json:"message"`
	Items   []URLValidationError `json:"items,omitempty"`
}

func (e *ValidationError) Error() string {
	if e == nil {
		return ErrInvalidInput.Error()
	}
	if len(e.Items) == 0 {
		if strings.TrimSpace(e.Message) != "" {
			return fmt.Sprintf("%s: %s", ErrInvalidInput.Error(), e.Message)
		}
		return ErrInvalidInput.Error()
	}
	first := e.Items[0]
	if len(e.Items) == 1 {
		return fmt.Sprintf("%s: url[%d]: %s", ErrInvalidInput.Error(), first.Index, first.Message)
	}
	return fmt.Sprintf("%s: %d urls failed validation (first url[%d]: %s)", ErrInvalidInput.Error(), len(e.Items), first.Index, first.Message)
}

func (e *ValidationError) Unwrap() error {
	return ErrInvalidInput
}

// ValidStatus 校验状态字符串是否为合法的 offline_tasks.status 枚举值。
func ValidStatus(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case StatusSubmitted, StatusPending, StatusDownloading, StatusCompleted, StatusFailed, StatusUnknown:
		return true
	default:
		return false
	}
}

// IsActiveStatus 判断任务是否处于需要低频同步对账的活跃状态。
func IsActiveStatus(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case StatusSubmitted, StatusPending, StatusDownloading:
		return true
	default:
		return false
	}
}

// AccountRuntime 为离线下载编排引擎提供最小账号运行时依赖，解耦 accounts.Manager 便于单测与装配。
type AccountRuntime interface {
	GetProvider(ctx context.Context, accountID string) (provider.CloudProvider, error)
	MarkAuthExpired(ctx context.Context, accountID, authType, reason string) error
	RiskGuard() *risk.Guard
}

// ServiceConfig 配置离线下载编排服务与后台低频轮询器。
type ServiceConfig struct {
	DB           *db.DB
	Accounts     AccountRuntime
	EventBus     events.Bus
	Clock        func() time.Time
	PollInterval time.Duration
	PollJitter   time.Duration
	MaxSyncPages int
	JitterInt64  func(maxExclusive int64) int64
}

// ParsedURL 表示经过协议校验、脱敏与规范化哈希处理后的单条离线链接。
// RawURL 仅用于当次向 115 上游提交，严禁落盘、写入日志或对外响应返回。
type ParsedURL struct {
	RawURL    string `json:"-"`
	Scheme    string `json:"scheme"`
	MaskedURL string `json:"masked_url"`
	Hash      string `json:"hash"`
	InfoHash  string `json:"info_hash,omitempty"`
}

// SubmitInput 定义提交离线下载任务的入参（支持单条 url 或批量 urls）。
type SubmitInput struct {
	AccountID         string   `json:"account_id"`
	URL               string   `json:"url,omitempty"`
	URLs              []string `json:"urls,omitempty"`
	TargetCID         string   `json:"target_cid,omitempty"`
	TargetPathDisplay string   `json:"target_path_display,omitempty"`
}

// SubmitResult 返回一次批量提交离线任务后的逐条持久化摘要。
type SubmitResult struct {
	AccountID      string               `json:"account_id"`
	TargetCID      string               `json:"target_cid"`
	ChannelUsed    provider.ChannelType `json:"channel_used,omitempty"`
	SubmittedCount int                  `json:"submitted_count"`
	FailedCount    int                  `json:"failed_count"`
	Tasks          []Task               `json:"tasks"`
}

// Task 表示持久化在 offline_tasks 表中的单条本地离线编排追踪记录（来源链接严格脱敏）。
type Task struct {
	ID                string     `json:"id"`
	AccountID         string     `json:"account_id"`
	SourceURLMasked   string     `json:"source_url_masked"`
	SourceURLHash     string     `json:"source_url_hash"`
	URLScheme         string     `json:"url_scheme"`
	TargetCID         string     `json:"target_cid"`
	TargetPathDisplay string     `json:"target_path_display"`
	RemoteInfoHash    string     `json:"remote_info_hash,omitempty"`
	RemoteFileID      string     `json:"remote_file_id,omitempty"`
	RemoteName        string     `json:"remote_name,omitempty"`
	SizeBytes         int64      `json:"size_bytes"`
	Status            string     `json:"status"`
	RemoteStatusCode  int        `json:"remote_status_code"`
	ProgressPercent   float64    `json:"progress_percent"`
	ChannelUsed       string     `json:"channel_used,omitempty"`
	NotifySent        bool       `json:"notify_sent"`
	ErrorMessage      string     `json:"error_message,omitempty"`
	SubmittedAt       time.Time  `json:"submitted_at"`
	LastSyncedAt      *time.Time `json:"last_synced_at,omitempty"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

// ListTasksFilter 定义分页查询本地离线任务编排历史的筛选条件。
type ListTasksFilter struct {
	AccountID string
	Status    string
	Page      int
	PageSize  int
}

// TaskListPage 为本地离线任务编排历史的分页响应结构。
type TaskListPage struct {
	Items    []Task `json:"items"`
	Total    int64  `json:"total"`
	Page     int    `json:"page"`
	PageSize int    `json:"page_size"`
}

// Summary 为 GET /api/v1/modules/offline/summary 返回的脱敏聚合统计。
type Summary struct {
	AccountID        string     `json:"account_id,omitempty"`
	TotalTasks       int64      `json:"total_tasks"`
	ActiveTasks      int64      `json:"active_tasks"`
	SubmittedTasks   int64      `json:"submitted_tasks"`
	PendingTasks     int64      `json:"pending_tasks"`
	DownloadingTasks int64      `json:"downloading_tasks"`
	CompletedTasks   int64      `json:"completed_tasks"`
	FailedTasks      int64      `json:"failed_tasks"`
	UnknownTasks     int64      `json:"unknown_tasks"`
	LastSyncedAt     *time.Time `json:"last_synced_at,omitempty"`
}

// QuotaResult 为离线下载配额只读查询结果；若某通道暂不提供配额则平滑降级返回 Available=false。
type QuotaResult struct {
	AccountID   string               `json:"account_id"`
	Available   bool                 `json:"available"`
	Total       int                  `json:"total"`
	Used        int                  `json:"used"`
	Remain      int                  `json:"remain"`
	ChannelUsed provider.ChannelType `json:"channel_used,omitempty"`
	Message     string               `json:"message,omitempty"`
}

// RemoteTask 为远端 115 离线任务列表的单条脱敏只读视图（来源链接已脱敏）。
type RemoteTask struct {
	InfoHash    string                     `json:"info_hash"`
	Name        string                     `json:"name"`
	Size        int64                      `json:"size"`
	URLMasked   string                     `json:"url_masked,omitempty"`
	TargetCID   string                     `json:"target_cid,omitempty"`
	FileID      string                     `json:"file_id,omitempty"`
	StatusCode  int                        `json:"status_code"`
	Status      provider.OfflineTaskStatus `json:"status"`
	PercentDone float64                    `json:"percent_done"`
	AddedAt     *time.Time                 `json:"added_at,omitempty"`
	UpdatedAt   *time.Time                 `json:"updated_at,omitempty"`
}

// RemoteTaskList 为分页只读查询得到的远端离线任务脱敏列表。
type RemoteTaskList struct {
	AccountID   string               `json:"account_id"`
	Page        int                  `json:"page"`
	PageCount   int                  `json:"page_count"`
	PageSize    int                  `json:"page_size"`
	Total       int                  `json:"total"`
	QuotaTotal  int                  `json:"quota_total,omitempty"`
	QuotaRemain int                  `json:"quota_remain,omitempty"`
	Tasks       []RemoteTask         `json:"tasks"`
	ChannelUsed provider.ChannelType `json:"channel_used,omitempty"`
}

// SyncResult 记录一次单账号远端离线任务对账同步的执行摘要。
type SyncResult struct {
	AccountID      string               `json:"account_id"`
	ChannelUsed    provider.ChannelType `json:"channel_used,omitempty"`
	PagesFetched   int                  `json:"pages_fetched"`
	RemoteCount    int                  `json:"remote_count"`
	CheckedLocal   int                  `json:"checked_local"`
	UpdatedCount   int                  `json:"updated_count"`
	CompletedCount int                  `json:"completed_count"`
	FailedCount    int                  `json:"failed_count"`
	NotifiedCount  int                  `json:"notified_count"`
	SyncedAt       time.Time            `json:"synced_at"`
}

// TaskUpdatedPayload 为 SSE 事件 offline.task_updated 的脱敏状态变更载荷。
type TaskUpdatedPayload struct {
	TaskID    string `json:"task_id"`
	AccountID string `json:"account_id"`
	Status    string `json:"status"`
	Task      Task   `json:"task"`
}
