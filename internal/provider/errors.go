package provider

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrRecycleWarning 表示上游警告或拒绝回收，不允许绕过警告重试。
	ErrRecycleWarning      = errors.New("115 recycle request rejected or requires confirmation")
	ErrInvalidFileID       = errors.New("115 invalid file or directory ID")
	ErrInvalidFileResponse = errors.New("115 incomplete or inconsistent file operation response")
	// ErrAuthExpired 表示访问令牌或 Cookie 凭据已失效，需要重新授权。
	ErrAuthExpired = errors.New("115 authentication expired")
	// ErrRateLimited 表示触发 HTTP 405/429 或业务频率限制。
	ErrRateLimited = errors.New("115 rate limited")
	// ErrCaptchaRequired 表示账号触发风控验证码或安全验证。
	ErrCaptchaRequired = errors.New("115 captcha verification required")
	// ErrOpenAPIUnavailable 表示 115 开放平台服务暂不可用、维护中或网络超时。
	ErrOpenAPIUnavailable = errors.New("115 openapi service unavailable")
	// ErrNameConflict 表示远端目标目录已存在同名文件或目录。
	ErrNameConflict = errors.New("115 target name conflict")
	// ErrInvalidName 表示文件名或目录名不符合 115 命名规则。
	ErrInvalidName = errors.New("115 invalid file or directory name")
	// ErrChannelNotConfigured 表示所请求的认证通道尚未配置。
	ErrChannelNotConfigured = errors.New("115 provider channel is not configured")
	// ErrFallbackDisabled 表示 OpenAPI 不可用但账号未开启 Cookie 自动降级。
	ErrFallbackDisabled = errors.New("cookie fallback is disabled for account")
	// ErrNotFound 表示远端目录或文件不存在。
	ErrNotFound = errors.New("115 remote object not found")
	// ErrUnsupportedCapability 表示当前通道或路由策略不支持所请求的可选能力（如 export_dir）。
	ErrUnsupportedCapability = errors.New("115 provider capability not supported")
)

// APIError 封装 115 上游协议返回的标准化错误，同时保留 HTTP 状态码与业务码用于排障。
// 注意：Message 中严禁包含 Cookie、AccessToken、RefreshToken 等敏感字段。
type APIError struct {
	Sentinel   error
	Channel    ChannelType
	Operation  string
	HTTPStatus int
	Code       int64
	Message    string
	RetryAfter time.Duration
	Cause      error
}

func (e *APIError) Error() string {
	base := "115 api error"
	if e.Sentinel != nil {
		base = e.Sentinel.Error()
	}
	if e.Message != "" {
		return fmt.Sprintf("%s (channel=%s op=%s http=%d code=%d msg=%s)",
			base, e.Channel, e.Operation, e.HTTPStatus, e.Code, e.Message)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s (channel=%s op=%s http=%d code=%d): %v",
			base, e.Channel, e.Operation, e.HTTPStatus, e.Code, e.Cause)
	}
	return fmt.Sprintf("%s (channel=%s op=%s http=%d code=%d)",
		base, e.Channel, e.Operation, e.HTTPStatus, e.Code)
}

func (e *APIError) Unwrap() error {
	if e.Sentinel != nil {
		return e.Sentinel
	}
	return e.Cause
}

// Is 支持 errors.Is 同时匹配 Sentinel 与底层 Cause。
func (e *APIError) Is(target error) bool {
	if e == nil {
		return false
	}
	if e.Sentinel != nil && errors.Is(e.Sentinel, target) {
		return true
	}
	if e.Cause != nil && errors.Is(e.Cause, target) {
		return true
	}
	return false
}

// IsAuthExpired 判断错误是否属于认证失效。
func IsAuthExpired(err error) bool {
	return errors.Is(err, ErrAuthExpired)
}

// IsRateLimited 判断错误是否属于限流。
func IsRateLimited(err error) bool {
	return errors.Is(err, ErrRateLimited)
}

// IsCaptchaRequired 判断错误是否属于验证码风控。
func IsCaptchaRequired(err error) bool {
	return errors.Is(err, ErrCaptchaRequired)
}

// IsOpenAPIUnavailable 判断错误是否属于 OpenAPI 不可用。
func IsOpenAPIUnavailable(err error) bool {
	return errors.Is(err, ErrOpenAPIUnavailable)
}

// IsRiskTrigger 判断错误是否应立即触发全局单账号风控熔断。
func IsRiskTrigger(err error) bool {
	return IsRateLimited(err) || IsCaptchaRequired(err)
}

// IsUnsupportedCapability 判断错误是否属于通道或路由策略不支持的能力。
func IsUnsupportedCapability(err error) bool {
	return errors.Is(err, ErrUnsupportedCapability)
}

// SafeFileOpError 保留分类、状态码和退避时间，避免透传上游回显的文件名、请求地址或认证信息。
func SafeFileOpError(err error, ch ChannelType, op string) error {
	if err == nil {
		return nil
	}
	var api *APIError
	if errors.As(err, &api) {
		// 外层固定通道再次脱敏时保留目录补查阶段。
		if op == "getFileInfo" && api.Operation == "getCategory" {
			op = "getCategory"
		}
		sentinel := api.Sentinel
		switch {
		case api.HTTPStatus == 405 || api.HTTPStatus == 429:
			sentinel = ErrRateLimited
		case api.HTTPStatus == 911 || api.Code == 911:
			sentinel = ErrCaptchaRequired
		case api.Code == 405 || api.Code == 429 || api.Code == 700001:
			sentinel = ErrRateLimited
		case IsRiskTrigger(err), IsAuthExpired(err):
			// 风控和认证分类优先于文本匹配。
		case api.Code == 430004 || api.Code == 20018:
			sentinel = ErrNotFound
		case op != "getFileInfo" && op != "getCategory" && (api.HTTPStatus == 404 || strings.Contains(api.Message, "不存在") || strings.Contains(strings.ToLower(api.Message), "not found")):
			sentinel = ErrNotFound
		case op == "recycle" && ch == ChannelCookie && sentinel == nil && api.HTTPStatus == 200:
			sentinel = ErrRecycleWarning
		}
		safe := &APIError{Channel: ch, Operation: op, HTTPStatus: api.HTTPStatus, Code: api.Code, Sentinel: sentinel, RetryAfter: api.RetryAfter}
		// 非业务错误保留取消、熔断等错误链，错误摘要始终使用固定文案。
		if sentinel == nil && api.Cause != nil {
			safe.Message = "file operation request failed"
			safe.Cause = api.Cause
		}
		return safe
	}
	return &APIError{Channel: ch, Operation: op, Message: "file operation request failed", Cause: err}
}
