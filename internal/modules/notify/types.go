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

	EventAuthExpired  = "auth_expired"
	EventRiskCircuit  = "risk_circuit"
	EventSyncFailed   = "sync_failed"
	EventSyncConflict = "sync_conflict"
	EventTest         = "test"

	// 进程内同步模块向事件总线广播的告警事件类型。
	BusEventSyncRunFailed   = "sync.run_failed"
	BusEventSyncRunConflict = "sync.run_conflict"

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
	EventType  string         `json:"event_type"`
	Severity   string         `json:"severity"`
	Title      string         `json:"title"`
	Message    string         `json:"message"`
	AccountID  string         `json:"account_id,omitempty"`
	JobID      string         `json:"job_id,omitempty"`
	RunID      string         `json:"run_id,omitempty"`
	Details    map[string]any `json:"details,omitempty"`
	OccurredAt time.Time      `json:"occurred_at"`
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
		case EventAuthExpired, EventRiskCircuit, EventSyncFailed, EventSyncConflict:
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
