package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/buildinfo"
)

const maxAPIResponseBytes = 16 << 20 // 16 MiB

// ClientConfig 配置 115Deck CLI HTTP 客户端。
type ClientConfig struct {
	ServerURL      string
	APIKey         string
	Timeout        time.Duration
	HTTPClient     *http.Client
	Sanitize       func(string) string
	SanitizeRemote func(string) string
}

// Client 通过标准 HTTP + Authorization: Bearer 与运行中的 115Deck 服务端通信。
// 严禁直连 SQLite，严格遵守单实例 flock 锁与服务端最小权限矩阵边界。
type Client struct {
	baseURL        string
	apiKey         string
	httpClient     *http.Client
	userAgent      string
	sanitize       func(string) string
	sanitizeRemote func(string) string
}

// APIError 表示 115Deck 服务端返回的非预期 HTTP 错误响应。
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	Details    []string
	fileOps    bool
}

func (e *APIError) Error() string {
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("HTTP %d %s: %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("HTTP %d %s", e.StatusCode, http.StatusText(e.StatusCode))
}

// NewClient 校验并构造 HTTP API 客户端。
func NewClient(cfg ClientConfig) (*Client, error) {
	baseURL, err := normalizeServerURL(cfg.ServerURL)
	if err != nil {
		return nil, newUsageError("%v", err)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: timeout}
	}
	san := cfg.Sanitize
	if san == nil {
		san = func(s string) string { return redactKey(s, strings.TrimSpace(cfg.APIKey)) }
	}
	sanRemote := cfg.SanitizeRemote
	if sanRemote == nil {
		sanRemote = san
	}
	info := buildinfo.Current()
	return &Client{
		baseURL:        baseURL,
		apiKey:         strings.TrimSpace(cfg.APIKey),
		httpClient:     hc,
		userAgent:      "115deck-cli/" + info.Version,
		sanitize:       san,
		sanitizeRemote: sanRemote,
	}, nil
}

// NormalizeServerURL 校验服务端 URL 并剥离尾部斜杠与查询/片段。
func normalizeServerURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("--server / DECK_SERVER_URL 不能为空")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return "", fmt.Errorf("无效的服务端地址 %q：必须为 http:// 或 https:// URL", trimmed)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// DoJSON 发起 JSON REST 请求并将 2xx 响应解码至 dst（可为 nil）。
func (c *Client) DoJSON(ctx context.Context, method, path string, query url.Values, reqBody any, dst any) (int, error) {
	return c.DoJSONWithAllowedStatuses(ctx, method, path, query, reqBody, dst)
}

// DoJSONWithAllowedStatuses 发起 JSON REST 请求，除 2xx 外还可显式放行特定状态码（如 /health 的 503 降级响应）。
func (c *Client) DoJSONWithAllowedStatuses(
	ctx context.Context,
	method, path string,
	query url.Values,
	reqBody any,
	dst any,
	extraOKStatuses ...int,
) (int, error) {
	fullURL := c.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}

	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return 0, fmt.Errorf("序列化请求体失败: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return 0, fmt.Errorf("构造 HTTP 请求失败: %s", c.sanitize(err.Error()))
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("请求 115Deck 服务端失败: %s", c.sanitize(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("读取服务端响应失败: %s", c.sanitize(err.Error()))
	}
	if len(rawResp) > maxAPIResponseBytes {
		return resp.StatusCode, fmt.Errorf("服务端响应体超过最大限制 (%d 字节)", maxAPIResponseBytes)
	}

	allowed := resp.StatusCode >= 200 && resp.StatusCode < 300
	if !allowed {
		for _, s := range extraOKStatuses {
			if resp.StatusCode == s {
				allowed = true
				break
			}
		}
	}
	fileOps := strings.HasPrefix(path, fileOpsPlansPath) ||
		strings.HasPrefix(path, "/api/v1/accounts/") && strings.Contains(path, "/files/")
	if !allowed {
		apiErr := c.parseAPIError(resp.StatusCode, rawResp)
		apiErr.fileOps = fileOps
		return resp.StatusCode, apiErr
	}

	if dst != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		// 在表格截断和结构化输出之前统一处理回显的密钥，普通响应直接解码。
		if fileOps || bytes.IndexByte(rawResp, '\\') >= 0 || bytes.Contains(rawResp, []byte("dk_live_")) ||
			(c.apiKey != "" && bytes.Contains(rawResp, []byte(c.apiKey))) {
			value, err := decodeResponse(rawResp)
			if err != nil {
				return resp.StatusCode, err
			}
			if fileOps {
				// 文件名、恢复说明和逐项失败原因也可能回显凭据。仅脱敏字符串，保留路径和确认摘要。
				value = mapResponseStrings(value, c.sanitize)
			} else {
				value = redactResponse(value, c.apiKey)
			}
			rawResp, err = json.Marshal(value)
			if err != nil {
				return resp.StatusCode, err
			}
		}
		if err := json.Unmarshal(rawResp, dst); err != nil {
			return resp.StatusCode, fmt.Errorf("解析服务端 JSON 响应失败: %s", c.sanitize(err.Error()))
		}
	}
	return resp.StatusCode, nil
}

// decodeResponse 仅接受一个完整的 JSON 值。保留数字原文，避免大文件大小或请求 ID 丢失精度。
func decodeResponse(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil || len(bytes.TrimSpace(raw[dec.InputOffset():])) != 0 {
		return nil, errors.New("服务端响应不是有效的单个 JSON 值")
	}
	return value, nil
}

func redactKey(s, key string) string {
	if key != "" {
		s = strings.ReplaceAll(s, key, "[REDACTED]")
	}
	if strings.Contains(s, "dk_live_") {
		s = cliAPIKeyPattern.ReplaceAllString(s, "dk_live_[REDACTED]")
	}
	return s
}

// redactResponse 只在解码后的字符串上替换密钥，避免转义绕过及破坏 JSON 语法。
func redactResponse(value any, key string) any {
	return mapResponseStrings(value, func(s string) string { return redactKey(s, key) })
}

func mapResponseStrings(value any, sanitize func(string) string) any {
	switch v := value.(type) {
	case string:
		return sanitize(v)
	case []any:
		for i, item := range v {
			v[i] = mapResponseStrings(item, sanitize)
		}
	case map[string]any:
		safe := make(map[string]any, len(v))
		for name, item := range v {
			safe[sanitize(name)] = mapResponseStrings(item, sanitize)
		}
		return safe
	}
	return value
}

func (c *Client) parseAPIError(status int, body []byte) *APIError {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Items   []struct {
				Index   int    `json:"index"`
				Message string `json:"message"`
			} `json:"items"`
		} `json:"error"`
	}
	if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &envelope) == nil &&
		(envelope.Error.Code != "" || envelope.Error.Message != "") {
		details := make([]string, 0, len(envelope.Error.Items))
		for _, item := range envelope.Error.Items {
			details = append(details, fmt.Sprintf("url[%d]: %s", item.Index, c.sanitizeRemote(item.Message)))
		}
		return &APIError{
			StatusCode: status,
			Code:       c.sanitizeRemote(envelope.Error.Code),
			Message:    c.sanitizeRemote(envelope.Error.Message),
			Details:    details,
		}
	}
	return &APIError{
		StatusCode: status,
		Message:    http.StatusText(status),
	}
}
