package notify

import (
	"errors"
	"net/url"
	"strings"
	"time"
)

const (
	ChannelFeishu  = "feishu"
	ChannelWebhook = "webhook"

	EventAuthExpired    = "auth_expired"
	EventRiskCircuit    = "risk_circuit"
	EventSyncFailed     = "sync_failed"
	EventSyncConflict   = "sync_conflict"
	EventInsightsPatrol = "insights_patrol"
	EventDownloadTask   = "download_task"
	EventOfflineTask    = "offline_task"
	EventFileOps        = "fileops"
	EventTest           = "test"

	// 进程内同步模块向事件总线广播的告警事件类型。
	BusEventSyncRunFailed   = "sync.run_failed"
	BusEventSyncRunConflict = "sync.run_conflict"

	// 进程内盘库治理模块向事件总线广播的巡检脱敏摘要事件类型。
	BusEventInsightsPatrolCompleted = "insights.patrol_completed"
	BusEventInsightsPatrolFailed    = "insights.patrol_failed"

	// 进程内下载与离线模块向事件总线广播的脱敏摘要事件类型（v0.3）。
	BusEventDownloadTaskCompleted = "download.task_completed"
	BusEventDownloadTaskFailed    = "download.task_failed"
	BusEventOfflineTaskCompleted  = "offline.task_completed"
	BusEventOfflineTaskFailed     = "offline.task_failed"

	BusEventFileOpsPlanCompleted = "fileops.plan_completed"
	BusEventFileOpsPlanFailed    = "fileops.plan_failed"
	BusEventFileOpsItemReverted  = "fileops.item_reverted"

	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	// ErrChannelNotFound 表示指定通知渠道不存在。
	ErrChannelNotFound = errors.New("notification channel not found")
	// ErrInvalidChannel 表示通知渠道配置参数非法。
	ErrInvalidChannel = errors.New("invalid notification channel input")
)

// ChannelSecretConfig 加密存储于 notification_channels.encrypted_config 的敏感配置。
type ChannelSecretConfig struct {
	WebhookURL    string            `json:"webhook_url"`
	Secret        string            `json:"secret,omitempty"`
	CustomHeaders map[string]string `json:"custom_headers,omitempty"`
}

// ChannelView 对外安全返回的通知渠道视图（绝不泄露 Webhook 令牌、加签 Secret 或敏感 Header 值）。
type ChannelView struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	ChannelType      string    `json:"channel_type"`
	Enabled          bool      `json:"enabled"`
	Events           []string  `json:"events"`
	WebhookURLMasked string    `json:"webhook_url_masked"`
	HasSecret        bool      `json:"has_secret"`
	CustomHeaderKeys []string  `json:"custom_header_keys"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// CreateChannelInput 创建通知渠道的请求入参。
type CreateChannelInput struct {
	Name          string            `json:"name"`
	ChannelType   string            `json:"channel_type"`
	Enabled       *bool             `json:"enabled,omitempty"`
	WebhookURL    string            `json:"webhook_url"`
	Secret        string            `json:"secret,omitempty"`
	CustomHeaders map[string]string `json:"custom_headers,omitempty"`
	Events        []string          `json:"events,omitempty"`
}

// UpdateChannelInput 更新通知渠道的请求入参（省略敏感字段时保留既有加密值）。
type UpdateChannelInput struct {
	Name          *string           `json:"name,omitempty"`
	ChannelType   *string           `json:"channel_type,omitempty"`
	Enabled       *bool             `json:"enabled,omitempty"`
	WebhookURL    *string           `json:"webhook_url,omitempty"`
	Secret        *string           `json:"secret,omitempty"`
	ClearSecret   bool              `json:"clear_secret,omitempty"`
	CustomHeaders map[string]string `json:"custom_headers,omitempty"`
	Events        *[]string         `json:"events,omitempty"`
}

// Alert 描述一条结构化告警消息（在发送前强制执行严格脱敏）。
type Alert struct {
	fileOpsEvent string
	EventType    string         `json:"event_type"`
	Severity     string         `json:"severity"`
	Title        string         `json:"title"`
	Message      string         `json:"message"`
	AccountID    string         `json:"account_id,omitempty"`
	JobID        string         `json:"job_id,omitempty"`
	RunID        string         `json:"run_id,omitempty"`
	Details      map[string]any `json:"details,omitempty"`
	OccurredAt   time.Time      `json:"occurred_at"`
}

// DeliveryResult 表示单次通知发送的结果。
type DeliveryResult struct {
	ChannelID   string    `json:"channel_id"`
	ChannelName string    `json:"channel_name"`
	ChannelType string    `json:"channel_type"`
	OK          bool      `json:"ok"`
	StatusCode  int       `json:"status_code,omitempty"`
	Error       string    `json:"error,omitempty"`
	SentAt      time.Time `json:"sent_at"`
}

// InsightsPatrolEventPayload 为盘库定时巡检完成/异常时发布至事件总线的脱敏摘要载荷。
// 仅承载聚合统计指标，严禁写入真实文件名、相对路径、宿主机绝对路径或凭据。
type InsightsPatrolEventPayload struct {
	ScheduleID       string `json:"schedule_id,omitempty"`
	ScheduleName     string `json:"schedule_name,omitempty"`
	RunID            string `json:"run_id,omitempty"`
	AccountID        string `json:"account_id,omitempty"`
	Status           string `json:"status,omitempty"`
	TotalFiles       int64  `json:"total_files"`
	TotalBytes       int64  `json:"total_bytes,omitempty"`
	ReclaimableBytes int64  `json:"reclaimable_bytes"`
	DuplicateGroups  int64  `json:"duplicate_groups"`
	LocalOnlyCount   int64  `json:"local_only_count"`
	ConflictCount    int64  `json:"conflict_count"`
	NamingIssueCount int64  `json:"naming_issue_count"`
	ErrorMessage     string `json:"error_message,omitempty"`
}

// DownloadTaskEventPayload 为校验补全下载任务完成/失败时发布至事件总线的脱敏摘要载荷。
// 仅承载任务名与聚合统计，严禁写入宿主机绝对路径、隐私文件名、带签名直链 URL、Cookie 或 API Key。
type DownloadTaskEventPayload struct {
	TaskID          string `json:"task_id,omitempty"`
	TaskName        string `json:"task_name,omitempty"`
	AccountID       string `json:"account_id,omitempty"`
	Status          string `json:"status,omitempty"`
	TotalFiles      int64  `json:"total_files"`
	CompletedFiles  int64  `json:"completed_files"`
	SkippedFiles    int64  `json:"skipped_files"`
	ConflictFiles   int64  `json:"conflict_files"`
	FailedFiles     int64  `json:"failed_files"`
	TotalBytes      int64  `json:"total_bytes,omitempty"`
	DownloadedBytes int64  `json:"downloaded_bytes,omitempty"`
	ErrorMessage    string `json:"error_message,omitempty"`
}

// OfflineTaskEventPayload 为离线下载编排任务完成/失败时发布至事件总线的脱敏摘要载荷。
// 仅承载任务标识、状态与聚合统计，严禁写入原始离线链接、私有 tracker passkey、隐私文件名或凭据。
type OfflineTaskEventPayload struct {
	TaskID          string  `json:"task_id,omitempty"`
	AccountID       string  `json:"account_id,omitempty"`
	Status          string  `json:"status,omitempty"`
	URLScheme       string  `json:"url_scheme,omitempty"`
	ProgressPercent float64 `json:"progress_percent,omitempty"`
	SizeBytes       int64   `json:"size_bytes,omitempty"`
	CompletedCount  int64   `json:"completed_count,omitempty"`
	FailedCount     int64   `json:"failed_count,omitempty"`
	ErrorMessage    string  `json:"error_message,omitempty"`
}

// ValidateChannelType 校验渠道类型。
func ValidateChannelType(t string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(t))
	switch norm {
	case ChannelFeishu, ChannelWebhook:
		return norm, nil
	default:
		return "", errors.New("channel_type must be 'feishu' or 'webhook'")
	}
}

// ValidateWebhookURL 校验通知 Webhook URL 格式。
func ValidateWebhookURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("webhook_url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return "", errors.New("webhook_url must be a valid http or https URL")
	}
	return trimmed, nil
}

// NormalizeEvents 归一化并校验订阅事件列表；空切片表示订阅全部告警事件。
func NormalizeEvents(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, ev := range raw {
		norm := strings.ToLower(strings.TrimSpace(ev))
		if norm == "" {
			continue
		}
		switch norm {
		case EventAuthExpired, EventRiskCircuit, EventSyncFailed, EventSyncConflict, EventInsightsPatrol, EventDownloadTask, EventOfflineTask, EventFileOps:
		default:
			return nil, errors.New("unsupported alert event type: " + ev)
		}
		if _, dup := seen[norm]; !dup {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	return out, nil
}
