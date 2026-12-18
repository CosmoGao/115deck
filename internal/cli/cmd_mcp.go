package cli

import (
	"context"
	"errors"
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

	hc := r.io.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: r.globals.Timeout}
	}

	bridge, err := mcp.NewStdioBridge(mcp.StdioBridgeConfig{
		ServerURL:  baseURL,
		APIKey:     apiKey,
		HTTPClient: hc,
		Stdin:      r.io.Stdin,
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
