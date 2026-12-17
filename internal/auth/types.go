package auth

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/provider/cookie"
)

const (
	AuthTypeOpenAPI = "openapi"
	AuthTypeCookie  = "cookie"

	RefreshStatusIdle       = "idle"
	RefreshStatusRefreshing = "refreshing"
	RefreshStatusFailed     = "failed"
	RefreshStatusExpired    = "expired"

	// 支持的独立端扫码登录渠道（默认推荐 alipaymini，避免与主端互踢）。
	ChannelAlipayMini = "alipaymini"
	ChannelWechatMini = "wechatmini"
	ChannelTV         = "tv"
	ChannelQAndroid   = "qandroid"

	// 认证相关进程内事件类型（供通知与 SSE 消费）。
	EventAuthExpired     = "auth.expired"
	EventCookieExpired   = "auth.cookie_expired"
	EventTokenRefreshed  = "auth.token_refreshed"
	EventTokenReconciled = "auth.token_reconciled"
)

// QRStatus 表示二维码扫码授权会话的状态枚举。
type QRStatus string

const (
	QRStatusWaiting    QRStatus = "waiting"
	QRStatusScanned    QRStatus = "scanned"
	QRStatusAuthorized QRStatus = "authorized"
	QRStatusExpired    QRStatus = "expired"
	QRStatusCancelled  QRStatus = "cancelled"
)

var (
	ErrCredentialNotFound  = errors.New("auth credential not found")
	ErrQRSessionNotFound   = errors.New("qr auth session not found")
	ErrInvalidAppID        = errors.New("openapi app_id is required and must be configured by user")
	ErrInvalidCookieFormat = errors.New("invalid 115 cookie format: UID, CID and SEID are required")
	ErrUnsupportedChannel  = errors.New("unsupported independent cookie channel")
	ErrProcessLockNotHeld  = errors.New("process flock is not held; refusing rolling token refresh")
	ErrStaleTokenVersion   = errors.New("expected token_version is ahead of persisted state")
)

// OpenAPITokenPayload 为加密存储在 auth_credentials.encrypted_payload 中的 OpenAPI 令牌载荷。
type OpenAPITokenPayload struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	TTLSeconds   int64     `json:"ttl_seconds"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// CookieCredentialPayload 为加密存储在 auth_credentials.encrypted_payload 中的独立端 Cookie 载荷。
type CookieCredentialPayload struct {
	UID           string    `json:"uid"`
	CID           string    `json:"cid"`
	SEID          string    `json:"seid"`
	KID           string    `json:"kid,omitempty"`
	ClientChannel string    `json:"client_channel"`
	UserID        string    `json:"user_id,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// TokenSnapshot 为对外暴露的安全令牌快照（不含 refresh_token）。
type TokenSnapshot struct {
	AccountID       string    `json:"account_id"`
	AccessToken     string    `json:"-"`
	TokenVersion    int64     `json:"token_version"`
	ExpiresAt       time.Time `json:"expires_at"`
	TTLSeconds      int64     `json:"ttl_seconds"`
	RefreshStatus   string    `json:"refresh_status"`
	LastRefreshedAt time.Time `json:"last_refreshed_at,omitempty"`
}

// AlertPayload 为认证失效或令牌自愈事件的结构化脱敏载荷（严禁含凭据原文）。
type AlertPayload struct {
	AccountID    string    `json:"account_id"`
	AuthType     string    `json:"auth_type"`
	TokenVersion int64     `json:"token_version,omitempty"`
	Reason       string    `json:"reason"`
	OccurredAt   time.Time `json:"occurred_at"`
}

// ValidateClientChannel 校验独立端扫码渠道；空值默认使用 alipaymini。
func ValidateClientChannel(channel string) (string, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	if ch == "" {
		return ChannelAlipayMini, nil
	}
	switch ch {
	case ChannelAlipayMini, ChannelWechatMini, ChannelTV, ChannelQAndroid:
		return ch, nil
	default:
		return "", fmt.Errorf("%w: %q (allowed: alipaymini, wechatmini, tv, qandroid)", ErrUnsupportedChannel, channel)
	}
}

// ParseRawCookie 解析并校验应急导入的 Cookie 字符串（要求包含 UID、CID、SEID）。
func ParseRawCookie(raw string) (cookie.CookieSet, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return cookie.CookieSet{}, ErrInvalidCookieFormat
	}
	// 允许粘贴带 "Cookie:" 前缀的头部内容。
	if len(trimmed) > 7 && strings.EqualFold(trimmed[:7], "cookie:") {
		trimmed = strings.TrimSpace(trimmed[7:])
	}

	var cs cookie.CookieSet
	parts := strings.Split(trimmed, ";")
	for _, part := range parts {
		kv := strings.TrimSpace(part)
		if kv == "" {
			continue
		}
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		k := strings.ToUpper(strings.TrimSpace(kv[:eq]))
		v := strings.TrimSpace(kv[eq+1:])
		if v == "" || strings.ContainsAny(v, "\r\n") {
			continue
		}
		switch k {
		case "UID":
			cs.UID = v
		case "CID":
			cs.CID = v
		case "SEID":
			cs.SEID = v
		case "KID":
			cs.KID = v
		}
	}

	if cs.UID == "" || cs.CID == "" || cs.SEID == "" {
		return cookie.CookieSet{}, ErrInvalidCookieFormat
	}
	if ExtractUserIDFromUID(cs.UID) == "" {
		return cookie.CookieSet{}, fmt.Errorf("%w: UID must start with numeric user id", ErrInvalidCookieFormat)
	}
	return cs, nil
}

// ExtractUserIDFromUID 从 115 UID Cookie（形如 "<user_id>_<device>_<ts>"）提取数字用户 ID。
func ExtractUserIDFromUID(uid string) string {
	trimmed := strings.TrimSpace(uid)
	if trimmed == "" {
		return ""
	}
	head := trimmed
	if idx := strings.IndexByte(trimmed, '_'); idx > 0 {
		head = trimmed[:idx]
	}
	for i := 0; i < len(head); i++ {
		if head[i] < '0' || head[i] > '9' {
			return ""
		}
	}
	return head
}

// ValidateAccountIDForFilename 校验 accountID 可安全拼入 auth_state.<account_id>.enc 文件名。
func ValidateAccountIDForFilename(accountID string) error {
	trimmed := strings.TrimSpace(accountID)
	if trimmed == "" || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\\x00") {
		return fmt.Errorf("invalid account_id %q", accountID)
	}
	return nil
}
