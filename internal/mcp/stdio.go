package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/redact"
)

const (
	// DefaultBridgeHTTPTimeout 是 stdio 桥接器转发单帧的默认 HTTP 超时。
	DefaultBridgeHTTPTimeout = 60 * time.Second
	maxStdioFrameBytes       = 4 << 20 // 4 MiB
)

// StdioBridgeConfig 配置 stdio 到 Streamable HTTP MCP 端点的透明桥接器。
// 供同二进制 `115deck mcp` 命令复用，严格经 HTTP + Bearer API Key 与运行中服务端通信，绝不争抢 /data/115deck.lock。
type StdioBridgeConfig struct {
	ServerURL  string
	APIKey     string
	HTTPClient *http.Client
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
}

// StdioBridge 从 stdin 逐行读取 JSON-RPC 2.0 帧，携带 Bearer API Key 转发至 `<server>/api/v1/mcp`，
// 并将服务端返回的 JSON-RPC 响应帧逐行写向 stdout；诊断日志与错误仅输出至 stderr 且永不回显明文 Key。
type StdioBridge struct {
	endpoint   string
	apiKey     string
	httpClient *http.Client
	stdin      io.Reader
	stdout     io.Writer
	stderr     io.Writer
}

// NewStdioBridge 校验参数并构造 StdioBridge。
func NewStdioBridge(cfg StdioBridgeConfig) (*StdioBridge, error) {
	endpoint, err := resolveMCPEndpoint(cfg.ServerURL)
	if err != nil {
		return nil, err
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("api key is required for MCP stdio bridge")
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: DefaultBridgeHTTPTimeout}
	}
	stdin := cfg.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	stdout := cfg.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := cfg.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	return &StdioBridge{
		endpoint:   endpoint,
		apiKey:     apiKey,
		httpClient: hc,
		stdin:      stdin,
		stdout:     stdout,
		stderr:     stderr,
	}, nil
}

// Endpoint 返回解析后的目标 Streamable HTTP MCP URL（例如 http://127.0.0.1:8115/api/v1/mcp）。
func (b *StdioBridge) Endpoint() string {
	return b.endpoint
}

// Run 阻塞循环转发 stdin -> POST /api/v1/mcp -> stdout，直至 stdin EOF 或 ctx 取消。
func (b *StdioBridge) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	reader := bufio.NewReaderSize(b.stdin, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := readLineLimited(reader, maxStdioFrameBytes)
		if len(bytes.TrimSpace(line)) > 0 {
			if err := b.forwardFrame(ctx, bytes.TrimSpace(line)); err != nil {
				b.logStderr("forward MCP frame failed: %v", err)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			b.logStderr("read stdin frame failed: %v", readErr)
			return readErr
		}
	}
}

func (b *StdioBridge) forwardFrame(ctx context.Context, frame []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.endpoint, bytes.NewReader(frame))
	if err != nil {
		b.writeSynthesizedErrorIfRequest(frame, ErrCodeInternalError, "failed to construct upstream MCP request")
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.apiKey)

	resp, err := b.httpClient.Do(req)
	if err != nil {
		b.writeSynthesizedErrorIfRequest(frame, ErrCodeInternalError, "failed to reach 115Deck MCP endpoint")
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxStdioFrameBytes+1))
	if err != nil {
		b.writeSynthesizedErrorIfRequest(frame, ErrCodeInternalError, "failed to read MCP response body")
		return err
	}
	if len(respBody) > maxStdioFrameBytes {
		b.writeSynthesizedErrorIfRequest(frame, ErrCodeInternalError, "MCP response exceeded maximum frame size")
		return errors.New("response body too large")
	}

	// 通知类消息服务端返回 202 Accepted / 204 No Content，无需向 stdout 输出任何内容。
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil
	}

	trimmed := bytes.TrimSpace(respBody)
	if resp.StatusCode == http.StatusOK {
		if len(trimmed) == 0 {
			return nil
		}
		return b.writeLine(trimmed)
	}

	// 非 2xx HTTP 状态（例如 401 API Key 失效 / 403 权限不足 / 5xx）：
	// 1. 诊断信息脱敏写至 stderr；
	// 2. 若入站帧是带 id 的请求，向 stdout 输出规范 JSON-RPC 错误帧，防止客户端永久挂起等待。
	errMsg := extractHTTPErrorMessage(resp.StatusCode, trimmed)
	b.logStderr("MCP endpoint returned HTTP %d: %s", resp.StatusCode, errMsg)

	rpcCode := ErrCodeInternalError
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		rpcCode = ErrCodeUnauthorized
	case http.StatusForbidden:
		rpcCode = ErrCodeForbidden
	}
	b.writeSynthesizedErrorIfRequest(frame, rpcCode, errMsg)
	return nil
}

func (b *StdioBridge) writeLine(payload []byte) error {
	var compact bytes.Buffer
	if err := json.Compact(&compact, payload); err == nil {
		payload = compact.Bytes()
	}
	if _, err := b.stdout.Write(payload); err != nil {
		return err
	}
	_, err := b.stdout.Write([]byte("\n"))
	return err
}

func (b *StdioBridge) writeSynthesizedErrorIfRequest(frame []byte, code int, msg string) {
	var parsed Request
	if err := json.Unmarshal(frame, &parsed); err != nil {
		return
	}
	if parsed.IsNotification() {
		return
	}
	errResp := newErrorResponse(parsed.ID, code, b.sanitizeMessage(msg), nil)
	_ = b.writeLine(mustMarshalJSON(errResp))
}

func (b *StdioBridge) logStderr(format string, args ...any) {
	if b.stderr == nil {
		return
	}
	raw := fmt.Sprintf(format, args...)
	_, _ = fmt.Fprintf(b.stderr, "[115deck-mcp] %s\n", b.sanitizeMessage(raw))
}

func (b *StdioBridge) sanitizeMessage(msg string) string {
	out := msg
	if b.apiKey != "" {
		out = strings.ReplaceAll(out, b.apiKey, "dk_live_[REDACTED]")
	}
	return redact.Text(out)
}

func resolveMCPEndpoint(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("server URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return "", fmt.Errorf("invalid server URL %q: must be http or https", trimmed)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(u.Path, "/api/v1/mcp") {
		u.Path += "/api/v1/mcp"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func extractHTTPErrorMessage(status int, body []byte) string {
	var apiErr struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if len(body) > 0 && json.Unmarshal(body, &apiErr) == nil && (apiErr.Error.Code != "" || apiErr.Error.Message != "") {
		if apiErr.Error.Code != "" && apiErr.Error.Message != "" {
			return fmt.Sprintf("%s: %s", apiErr.Error.Code, apiErr.Error.Message)
		}
		if apiErr.Error.Message != "" {
			return apiErr.Error.Message
		}
		return apiErr.Error.Code
	}
	return fmt.Sprintf("HTTP %d %s", status, http.StatusText(status))
}

func readLineLimited(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > maxBytes {
			return nil, fmt.Errorf("JSON-RPC frame exceeded maximum size of %d bytes", maxBytes)
		}
		if err == nil {
			return buf, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}
