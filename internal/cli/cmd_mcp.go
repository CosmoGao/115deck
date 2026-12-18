package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/CosmoGao/115deck/internal/mcp"
)

func (r *runner) runMCP(ctx context.Context, args []string) error {
	fs := r.newFlagSet("mcp")
	var transport string
	fs.StringVar(&transport, "transport", "stdio", "MCP 传输协议（当前仅支持 stdio）")
	if err := r.parseSubcommandFlags(fs, args, mcpHelpText()); err != nil {
		return err
	}

	transport = strings.ToLower(strings.TrimSpace(transport))
	if transport == "" {
		transport = "stdio"
	}
	if transport != "stdio" {
		return newUsageError("不支持的 MCP 传输模式 %q；`115deck mcp` 仅支持 --transport stdio（如需 Streamable HTTP 请直接连接 POST <server>/api/v1/mcp）", transport)
	}

	apiKey := strings.TrimSpace(r.globals.APIKey)
	if apiKey == "" {
		return newAuthError("启动 `115deck mcp` 必须提供 API Key：请先在 WebUI「设置 → API Key 与 CLI / MCP」创建密钥，再通过 `--api-key <key>` 或环境变量 `DECK_API_KEY` 传入（默认推荐只读 `read` 密钥）")
	}

	baseURL, err := normalizeServerURL(r.globals.ServerURL)
	if err != nil {
		return newUsageError("%v", err)
	}

	hc := http.Client{Timeout: r.globals.Timeout}
	if r.io.HTTPClient != nil {
		hc = *r.io.HTTPClient
	}
	hc.Transport = mcpTransport{next: hc.Transport, key: apiKey, stderr: r.io.Stderr}

	stdin := r.io.Stdin
	if ctx != nil && ctx.Done() != nil {
		pr, pw := io.Pipe()
		done := make(chan struct{})

		// 当收到 SIGINT/SIGTERM 或调用方取消 ctx 时，主动关闭管道写端触发干净 io.EOF，
		// 立即解除 StdioBridge 在 stdin.Read 上的阻塞，同时避免 stderr 打印多余错误日志。
		go func() {
			select {
			case <-ctx.Done():
				_ = pw.Close()
			case <-done:
			}
		}()

		go func(src io.Reader) {
			_, copyErr := io.Copy(pw, src)
			_ = pw.CloseWithError(copyErr)
		}(stdin)

		defer func() {
			close(done)
			_ = pr.Close()
		}()
		stdin = pr
	}

	bridge, err := mcp.NewStdioBridge(mcp.StdioBridgeConfig{
		ServerURL:  baseURL,
		APIKey:     apiKey,
		HTTPClient: &hc,
		Stdin:      stdin,
		Stdout:     r.io.Stdout,
		Stderr:     r.io.Stderr,
	})
	if err != nil {
		return newUsageError("%s", r.sanitize(err.Error()))
	}

	if err := bridge.Run(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	return nil
}
