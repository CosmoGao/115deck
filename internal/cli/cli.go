package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/mcp"
	"github.com/CosmoGao/115deck/internal/redact"
)

const (
	// DefaultServerURL 为 CLI 与 MCP stdio 桥接默认连接的服务端地址。
	DefaultServerURL = "http://127.0.0.1:8115"
	// DefaultTimeout 为除 mcp 外的 CLI 命令单次 HTTP 请求默认超时。
	DefaultTimeout = 30 * time.Second

	// EnvServerURL 为服务端地址环境变量名。
	EnvServerURL = "DECK_SERVER_URL"
	// EnvAPIKey 为分级 API Key 环境变量名。
	EnvAPIKey = "DECK_API_KEY"

	// 退出码约定（严格区分运行错误、参数非法与认证/权限不足）。
	ExitOK    = 0
	ExitError = 1
	ExitUsage = 2
	ExitAuth  = 3
)

var (
	cliAPIKeyPattern  = regexp.MustCompile(`dk_live_[A-Za-z0-9_-]+`)
	cliBearerPattern  = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
	cliCookiePattern  = regexp.MustCompile(`(?i)\b(UID|CID|SEID|KID)\s*=\s*[^;\s,'"]+`)
	cliCookieHeader   = regexp.MustCompile(`(?i)\bcookie\s*[:=][^\r\n]*`)
	cliKVTokenPattern = regexp.MustCompile(`(?i)\b(access_token|refresh_token|api_key|api-key|secret_key|password|token|idempotency_key|preview_idempotency_key)["']?\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s;,&"']+)`)
)

// GlobalOptions 保存所有业务子命令与 mcp 入口共享的全局参数。
type GlobalOptions struct {
	ServerURL string
	APIKey    string
	JSON      bool
	Timeout   time.Duration
}

// IO 封装命令行标准流、环境变量查找及服务端/健康检查回调，便于单元测试与集成测试注入。
type IO struct {
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
	Getenv          func(string) string
	HTTPClient      *http.Client
	ServeFunc       func() error
	HealthcheckFunc func() int
}

func (i IO) withDefaults() IO {
	out := i
	if out.Stdin == nil {
		out.Stdin = os.Stdin
	}
	if out.Stdout == nil {
		out.Stdout = os.Stdout
	}
	if out.Stderr == nil {
		out.Stderr = os.Stderr
	}
	if out.Getenv == nil {
		out.Getenv = os.Getenv
	}
	return out
}

type usageError struct {
	msg string
}

func (e *usageError) Error() string { return e.msg }

func newUsageError(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}

type authError struct {
	msg string
}

func (e *authError) Error() string { return e.msg }

func newAuthError(format string, args ...any) error {
	return &authError{msg: fmt.Sprintf(format, args...)}
}

type helpRequestedError struct {
	text string
}

func (e *helpRequestedError) Error() string { return "help requested" }

type runner struct {
	io      IO
	globals GlobalOptions
	secrets []string
}

// Run 执行 115deck 顶层命令行分发并返回规范退出码（0/1/2/3）。
// 当 args 为空时保持 100% 向后兼容，直接启动服务端（兼容 Dockerfile ENTRYPOINT）。
func Run(ctx context.Context, args []string, ioCfg IO) int {
	if ctx == nil {
		ctx = context.Background()
	}
	ioCfg = ioCfg.withDefaults()

	if len(args) == 0 {
		return runServeCallback(ioCfg)
	}

	r := &runner{
		io:      ioCfg,
		globals: defaultGlobalOptions(ioCfg.Getenv),
		secrets: collectPotentialSecrets(args, ioCfg.Getenv),
	}

	rest, helpReq, err := consumeLeadingGlobalFlags(args, &r.globals)
	if err != nil {
		r.printErr(err)
		return ExitUsage
	}
	if helpReq {
		_, _ = io.WriteString(r.io.Stdout, rootHelpText())
		return ExitOK
	}
	if len(rest) == 0 {
		r.printErr(newUsageError("缺少子命令；运行 `115deck help` 查看完整命令帮助"))
		return ExitUsage
	}

	cmd := strings.ToLower(strings.TrimSpace(rest[0]))
	cmdArgs := rest[1:]

	switch cmd {
	case "serve":
		return r.runServe(cmdArgs)
	case "healthcheck":
		return r.runHealthcheck(cmdArgs)
	case "version":
		return r.finish(r.runVersion(cmdArgs))
	case "help":
		return r.runHelp(cmdArgs)
	case "status":
		return r.finish(r.runStatus(ctx, cmdArgs))
	case "accounts":
		return r.finish(r.runAccounts(ctx, cmdArgs))
	case "sync":
		return r.finish(r.runSync(ctx, cmdArgs))
	case "insights":
		return r.finish(r.runInsights(ctx, cmdArgs))
	case "download":
		return r.finish(r.runDownload(ctx, cmdArgs))
	case "offline":
		return r.finish(r.runOffline(ctx, cmdArgs))
	case "fileops":
		return r.finish(r.runFileOps(ctx, cmdArgs))
	case "mcp":
		return r.finish(r.runMCP(ctx, cmdArgs))
	default:
		r.printErr(newUsageError("未知命令 %q；运行 `115deck help` 查看支持的命令", rest[0]))
		return ExitUsage
	}
}

func defaultGlobalOptions(getenv func(string) string) GlobalOptions {
	serverURL := strings.TrimSpace(getenv(EnvServerURL))
	if serverURL == "" {
		serverURL = DefaultServerURL
	}
	apiKey := strings.TrimSpace(getenv(EnvAPIKey))
	return GlobalOptions{
		ServerURL: serverURL,
		APIKey:    apiKey,
	}
}

func runServeCallback(ioCfg IO) int {
	if ioCfg.ServeFunc == nil {
		_, _ = fmt.Fprintln(ioCfg.Stderr, "错误: 未注册服务端启动入口")
		return ExitError
	}
	if err := ioCfg.ServeFunc(); err != nil {
		_, _ = fmt.Fprintf(ioCfg.Stderr, "115deck fatal: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func (r *runner) runServe(args []string) int {
	for _, a := range args {
		if isHelpFlag(a) {
			_, _ = io.WriteString(r.io.Stdout, serveHelpText())
			return ExitOK
		}
	}
	if len(args) > 0 {
		r.printErr(newUsageError("`115deck serve` 不接受多余参数 %q（服务端配置请通过 DECK_* 环境变量传入）", args[0]))
		return ExitUsage
	}
	return runServeCallback(r.io)
}

func (r *runner) runHealthcheck(args []string) int {
	for _, a := range args {
		if isHelpFlag(a) {
			_, _ = io.WriteString(r.io.Stdout, healthcheckHelpText())
			return ExitOK
		}
	}
	if len(args) > 0 {
		r.printErr(newUsageError("`115deck healthcheck` 不接受多余参数 %q", args[0]))
		return ExitUsage
	}
	if r.io.HealthcheckFunc == nil {
		_, _ = fmt.Fprintln(r.io.Stderr, "错误: 未注册健康检查入口")
		return ExitError
	}
	return r.io.HealthcheckFunc()
}

func (r *runner) runHelp(args []string) int {
	if len(args) == 0 {
		_, _ = io.WriteString(r.io.Stdout, rootHelpText())
		return ExitOK
	}
	topic := strings.ToLower(strings.TrimSpace(args[0]))
	text, ok := helpTextForTopic(topic)
	if !ok {
		r.printErr(newUsageError("未知帮助主题 %q；运行 `115deck help` 查看全部命令", args[0]))
		return ExitUsage
	}
	_, _ = io.WriteString(r.io.Stdout, text)
	return ExitOK
}

func (r *runner) finish(err error) int {
	if err == nil {
		return ExitOK
	}
	var helpErr *helpRequestedError
	if errors.As(err, &helpErr) {
		_, _ = io.WriteString(r.io.Stdout, helpErr.text)
		return ExitOK
	}
	code, msg := formatCommandError(err, r.sanitize)
	if msg != "" {
		_, _ = fmt.Fprintln(r.io.Stderr, msg)
	}
	return code
}

func (r *runner) printErr(err error) {
	if err == nil {
		return
	}
	_, msg := formatCommandError(err, r.sanitize)
	if msg != "" {
		_, _ = fmt.Fprintln(r.io.Stderr, msg)
	}
}

func (r *runner) addSecret(s string) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return
	}
	for _, existing := range r.secrets {
		if existing == trimmed {
			return
		}
	}
	r.secrets = append(r.secrets, trimmed)
}

// sanitize 擦除任意明文 API Key、Bearer 令牌与凭据片段，确保绝不回显至 stderr 或 stdout。
func (r *runner) sanitize(msg string) string {
	out := msg
	for _, sec := range r.secrets {
		if sec == "" {
			continue
		}
		repl := "[REDACTED]"
		if strings.HasPrefix(sec, "dk_live_") {
			repl = "dk_live_[REDACTED]"
		}
		out = strings.ReplaceAll(out, sec, repl)
	}
	out = cliAPIKeyPattern.ReplaceAllString(out, "dk_live_[REDACTED]")
	out = cliBearerPattern.ReplaceAllString(out, "Bearer [REDACTED]")
	out = cliCookieHeader.ReplaceAllString(out, "Cookie: [REDACTED]")
	out = cliCookiePattern.ReplaceAllString(out, "$1=[REDACTED]")
	out = cliKVTokenPattern.ReplaceAllString(out, "$1=[REDACTED]")
	return out
}

func (r *runner) sanitizeRemote(msg string) string {
	return r.sanitize(redact.Text(msg))
}

func (r *runner) newClient() (*Client, error) {
	r.addSecret(r.globals.APIKey)
	if r.globals.Timeout <= 0 {
		return nil, newUsageError("--timeout 必须为正数时间间隔（例如 30s）")
	}
	return NewClient(ClientConfig{
		ServerURL:      r.globals.ServerURL,
		APIKey:         r.globals.APIKey,
		Timeout:        r.globals.Timeout,
		HTTPClient:     r.io.HTTPClient,
		Sanitize:       r.sanitize,
		SanitizeRemote: r.sanitizeRemote,
	})
}

func (r *runner) newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&r.globals.ServerURL, "server", r.globals.ServerURL, "115Deck 服务端地址（环境变量 DECK_SERVER_URL）")
	fs.StringVar(&r.globals.APIKey, "api-key", r.globals.APIKey, "115Deck 分级 API Key（环境变量 DECK_API_KEY）")
	fs.BoolVar(&r.globals.JSON, "json", r.globals.JSON, "以结构化 JSON 输出至 stdout")
	// 前置 --timeout 已校验为正值。仅在未指定时按命令选默认值，后置参数仍可覆盖。
	timeout := r.globals.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
		if name == "mcp" {
			timeout = mcp.DefaultBridgeHTTPTimeout
		}
	}
	fs.DurationVar(&r.globals.Timeout, "timeout", timeout, "HTTP 请求超时时间")
	return fs
}

func (r *runner) parseSubcommandFlags(fs *flag.FlagSet, args []string, helpText string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return &helpRequestedError{text: helpText}
		}
		return newUsageError("%s", r.sanitize(err.Error()))
	}
	r.addSecret(r.globals.APIKey)
	if r.globals.Timeout <= 0 {
		return newUsageError("--timeout 必须为正数时间间隔（例如 30s）")
	}
	if fs.NArg() > 0 {
		return newUsageError("存在未识别的位置参数 %q；请使用具名标志并运行 `--help` 查看用法", fs.Arg(0))
	}
	return nil
}

// consumeGroupSubcommand 允许在分组名与子命令名之间穿插全局参数（如 `115deck accounts --json list`）。
func (r *runner) consumeGroupSubcommand(args []string, groupName, helpText string) (string, []string, error) {
	rest, helpReq, err := consumeLeadingGlobalFlags(args, &r.globals)
	if err != nil {
		return "", nil, err
	}
	r.addSecret(r.globals.APIKey)
	if helpReq || len(rest) == 0 {
		if helpReq {
			return "", nil, &helpRequestedError{text: helpText}
		}
		return "", nil, newUsageError("`115deck %s` 缺少子命令；运行 `115deck %s --help` 查看用法", groupName, groupName)
	}
	if strings.EqualFold(rest[0], "help") {
		return "", nil, &helpRequestedError{text: helpText}
	}
	return strings.ToLower(strings.TrimSpace(rest[0])), rest[1:], nil
}

// consumeLeadingGlobalFlags 解析出现在命令/子命令之前的全局参数（--server/--api-key/--json/--timeout/-h）。
func consumeLeadingGlobalFlags(args []string, g *GlobalOptions) ([]string, bool, error) {
	i := 0
	for i < len(args) {
		tok := args[i]
		if tok == "--" {
			return args[i+1:], false, nil
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			return args[i:], false, nil
		}
		if isHelpFlag(tok) {
			return nil, true, nil
		}

		name, hasVal, val := splitFlagToken(tok)
		switch name {
		case "server":
			if !hasVal {
				if i+1 >= len(args) {
					return nil, false, newUsageError("参数 --server 缺少取值")
				}
				i++
				val = args[i]
			}
			g.ServerURL = strings.TrimSpace(val)
		case "api-key":
			if !hasVal {
				if i+1 >= len(args) {
					return nil, false, newUsageError("参数 --api-key 缺少取值")
				}
				i++
				val = args[i]
			}
			g.APIKey = strings.TrimSpace(val)
		case "json":
			if !hasVal {
				g.JSON = true
			} else {
				b, err := strconv.ParseBool(strings.TrimSpace(val))
				if err != nil {
					return nil, false, newUsageError("参数 --json 取值非法 %q（应为 true 或 false）", val)
				}
				g.JSON = b
			}
		case "timeout":
			if !hasVal {
				if i+1 >= len(args) {
					return nil, false, newUsageError("参数 --timeout 缺少取值")
				}
				i++
				val = args[i]
			}
			d, err := time.ParseDuration(strings.TrimSpace(val))
			if err != nil || d <= 0 {
				return nil, false, newUsageError("参数 --timeout 取值非法 %q（应为正数时间间隔，例如 30s）", val)
			}
			g.Timeout = d
		default:
			return nil, false, newUsageError("未知全局参数 %q；运行 `115deck help` 查看支持的参数", tok)
		}
		i++
	}
	return nil, false, nil
}

func splitFlagToken(tok string) (name string, hasVal bool, val string) {
	trimmed := strings.TrimPrefix(tok, "--")
	if trimmed == tok {
		trimmed = strings.TrimPrefix(tok, "-")
	}
	if idx := strings.IndexByte(trimmed, '='); idx >= 0 {
		return trimmed[:idx], true, trimmed[idx+1:]
	}
	return trimmed, false, ""
}

func isHelpFlag(tok string) bool {
	return tok == "-h" || tok == "--help" || tok == "-help"
}

// collectPotentialSecrets 在参数解析前预扫描所有 --api-key 值及环境变量，
// 确保即使在参数解析失败的极端路径下也不会向 stderr 回显明文密钥。
func collectPotentialSecrets(args []string, getenv func(string) string) []string {
	var out []string
	appendUnique := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		for _, item := range out {
			if item == v {
				return
			}
		}
		out = append(out, v)
	}
	if getenv != nil {
		appendUnique(getenv(EnvAPIKey))
	}
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			break
		}
		name, hasVal, val := splitFlagToken(tok)
		if name == "api-key" {
			if hasVal {
				appendUnique(val)
			} else if i+1 < len(args) {
				appendUnique(args[i+1])
				i++
			}
		}
	}
	return out
}

func formatCommandError(err error, sanitize func(string) string) (int, string) {
	if sanitize == nil {
		sanitize = func(s string) string { return s }
	}
	if err == nil {
		return ExitOK, ""
	}
	var uErr *usageError
	if errors.As(err, &uErr) {
		return ExitUsage, "参数错误: " + sanitize(uErr.Error())
	}
	var aErr *authError
	if errors.As(err, &aErr) {
		return ExitAuth, "认证/权限错误: " + sanitize(aErr.Error())
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return formatAPIError(apiErr, sanitize)
	}
	return ExitError, "错误: " + sanitize(err.Error())
}

func formatAPIError(apiErr *APIError, sanitize func(string) string) (int, string) {
	detail := sanitize(apiErr.Message)
	code := sanitize(apiErr.Code)

	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		return ExitAuth, fmt.Sprintf(
			"认证失败 (HTTP 401 %s): %s。请通过 `--api-key` 或环境变量 `DECK_API_KEY` 提供有效且未过期/未吊销的 API Key。",
			fallbackDash(code), fallbackDash(detail),
		)
	case http.StatusForbidden:
		switch apiErr.Code {
		case "insufficient_scope":
			if apiErr.fileOps {
				return ExitAuth, fmt.Sprintf(
					"权限不足 (HTTP 403 insufficient_scope): %s。请检查密钥的账号和目录绑定，整理需要 cloud_organize，回收及还原需要 cloud_recycle。执行计划时须使用预览时的密钥。",
					fallbackDash(detail),
				)
			}
			return ExitAuth, fmt.Sprintf(
				"权限不足 (HTTP 403 insufficient_scope): %s。当前 API Key 仅具备只读权限，执行该操作需要 `operate` 权限（请在 WebUI「设置 → API Key 与 CLI / MCP」签发含 `operate` 权限的密钥）。",
				fallbackDash(detail),
			)
		case "admin_session_required":
			return ExitAuth, fmt.Sprintf(
				"权限不足 (HTTP 403 admin_session_required): %s。该高敏管理操作仅限通过 WebUI 管理员会话执行，API Key 无权调用。",
				fallbackDash(detail),
			)
		default:
			return ExitAuth, fmt.Sprintf(
				"权限不足 (HTTP 403 %s): %s。",
				fallbackDash(code), fallbackDash(detail),
			)
		}
	case http.StatusConflict:
		if apiErr.Code == "fileops_disabled" {
			return ExitError, "云端文件管理已关闭 (HTTP 409 fileops_disabled)。服务端默认 DECK_ENABLE_CLOUD_FILEOPS=false，仍可核对文件和查询历史计划。"
		}
		if apiErr.Code == "recycle_confirmation_required" {
			return ExitError, "回收确认不匹配 (HTTP 409 recycle_confirmation_required)。请核对预览中的回收项，传入 --confirm-recycle 和对应的 --recycle-count。"
		}
		if apiErr.Code == "upstream_auth_expired" {
			return ExitError, fmt.Sprintf(
				"115 上游凭据已失效 (HTTP 409 upstream_auth_expired): %s。请前往 WebUI「连接与凭证」重新扫码授权。",
				fallbackDash(detail),
			)
		}
	case http.StatusTooManyRequests:
		return ExitError, fmt.Sprintf(
			"触发风控或限流保护 (HTTP 429 %s): %s。请等待冷却窗口结束或在 WebUI 检查风控状态。",
			fallbackDash(code), fallbackDash(detail),
		)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "服务端返回错误 (HTTP %d", apiErr.StatusCode)
	if code != "" {
		fmt.Fprintf(&b, " %s", code)
	}
	fmt.Fprintf(&b, "): %s", fallbackDash(detail))
	for _, item := range apiErr.Details {
		fmt.Fprintf(&b, "\n  - %s", sanitize(item))
	}
	return ExitError, b.String()
}
