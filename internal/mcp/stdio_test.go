package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/mcp"
)

func newMCPHTTPServer(t *testing.T, env *mcpTestEnv) (*httptest.Server, string, string) {
	t.Helper()
	ctx := t.Context()

	// 不指定 scope，验证默认只读权限。
	_, readKey, err := env.authSvc.CreateAPIKey(ctx, authweb.CreateAPIKeyInput{
		Name: "MCP Read Bridge Key",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey(read): %v", err)
	}
	_, operateKey, err := env.authSvc.CreateAPIKey(ctx, authweb.CreateAPIKeyInput{
		Name:   "MCP Operate Bridge Key",
		Scopes: []authweb.Scope{authweb.ScopeRead, authweb.ScopeOperate},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey(operate): %v", err)
	}

	router := chi.NewRouter()
	router.Route("/api/v1", func(r chi.Router) {
		r.Use(env.authSvc.RequireAuth)
		r.Use(env.authSvc.RequireScope(authweb.ScopeRead))
		r.Post("/mcp", env.srv.HandleHTTP)
	})
	ts := httptest.NewServer(router)
	t.Cleanup(ts.Close)
	return ts, readKey, operateKey
}

func TestStdioBridgeEndToEndWithHTTPServer(t *testing.T) {
	ctx := context.Background()
	env := newMCPTestEnv(t)
	ts, readKey, operateKey := newMCPHTTPServer(t, env)

	// 1. 使用 read Key 端到端跑通 initialize -> notifications/initialized -> ping -> tools/list -> tools/call(read) -> tools/call(operate denied)。
	inLines := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"stdio-test","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"deck_get_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"deck_trigger_sync","arguments":{"job_id":"x"}}}`,
		"",
	}, "\n")

	var stdout, stderr bytes.Buffer
	bridge, err := mcp.NewStdioBridge(mcp.StdioBridgeConfig{
		ServerURL: ts.URL,
		APIKey:    readKey,
		Stdin:     strings.NewReader(inLines),
		Stdout:    &stdout,
		Stderr:    &stderr,
	})
	if err != nil {
		t.Fatalf("NewStdioBridge: %v", err)
	}
	if err := bridge.Run(ctx); err != nil {
		t.Fatalf("StdioBridge.Run(read): %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on clean stdio session, got %q", stderr.String())
	}

	outLines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	// 5 个有 id 请求 + 1 个无 id 通知 => stdout 严格输出 5 行单行 JSON-RPC 响应。
	if len(outLines) != 5 {
		t.Fatalf("expected 5 stdout JSON-RPC lines, got %d:\n%s", len(outLines), stdout.String())
	}

	var respInit, respPing, respList, respStatus, respDenied mcp.Response
	for i, dst := range []*mcp.Response{&respInit, &respPing, &respList, &respStatus, &respDenied} {
		if err := json.Unmarshal([]byte(outLines[i]), dst); err != nil {
			t.Fatalf("stdout line %d is not valid JSON-RPC: %v (%s)", i, err, outLines[i])
		}
	}
	if respInit.Error != nil || respPing.Error != nil || respList.Error != nil || respStatus.Error != nil {
		t.Fatalf("unexpected errors in read bridge responses: init=%+v ping=%+v list=%+v status=%+v",
			respInit.Error, respPing.Error, respList.Error, respStatus.Error)
	}
	var listRes mcp.ToolsListResult
	rawList, _ := json.Marshal(respList.Result)
	_ = json.Unmarshal(rawList, &listRes)
	if len(listRes.Tools) != 13 {
		t.Fatalf("expected 13 tools over StdioBridge with read key, got %d", len(listRes.Tools))
	}
	if respDenied.Error == nil || respDenied.Error.Code != mcp.ErrCodeForbidden || !strings.Contains(respDenied.Error.Message, "insufficient_scope") {
		t.Fatalf("expected insufficient_scope error over StdioBridge for operate tool with read key, got %+v", respDenied)
	}

	// 2. 使用 operate Key 通过 StdioBridge 验证 tools/list 返回 19 个工具并可执行受控触发。
	opIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":10,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"deck_submit_offline_task","arguments":{"account_id":"` + env.accountID + `","url":"https://files.example.com/demo.bin"}}}`,
		"",
	}, "\n")
	stdout.Reset()
	stderr.Reset()
	opBridge, err := mcp.NewStdioBridge(mcp.StdioBridgeConfig{
		ServerURL: ts.URL + "/api/v1/mcp",
		APIKey:    operateKey,
		Stdin:     strings.NewReader(opIn),
		Stdout:    &stdout,
		Stderr:    &stderr,
	})
	if err != nil {
		t.Fatalf("NewStdioBridge(operate): %v", err)
	}
	if err := opBridge.Run(ctx); err != nil {
		t.Fatalf("StdioBridge.Run(operate): %v", err)
	}
	opLines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(opLines) != 2 {
		t.Fatalf("expected 2 stdout lines for operate bridge, got %d:\n%s", len(opLines), stdout.String())
	}
	var opListResp, opCallResp mcp.Response
	_ = json.Unmarshal([]byte(opLines[0]), &opListResp)
	_ = json.Unmarshal([]byte(opLines[1]), &opCallResp)
	rawOpList, _ := json.Marshal(opListResp.Result)
	var opListRes mcp.ToolsListResult
	_ = json.Unmarshal(rawOpList, &opListRes)
	if len(opListRes.Tools) != 19 {
		t.Fatalf("expected 19 tools over StdioBridge with operate key, got %d", len(opListRes.Tools))
	}
	if opCallResp.Error != nil {
		t.Fatalf("operate bridge tool call failed: %+v", opCallResp.Error)
	}

	// 3. 使用无效 API Key：stderr 记录脱敏错误（严禁泄露明文 Key），stdout 收到规范 JSON-RPC 鉴权错误帧（防止客户端挂起）。
	badKey := "dk_live_invalid_secret_token_should_never_leak"
	stdout.Reset()
	stderr.Reset()
	badBridge, err := mcp.NewStdioBridge(mcp.StdioBridgeConfig{
		ServerURL: ts.URL,
		APIKey:    badKey,
		Stdin:     strings.NewReader(`{"jsonrpc":"2.0","id":99,"method":"ping"}` + "\n"),
		Stdout:    &stdout,
		Stderr:    &stderr,
	})
	if err != nil {
		t.Fatalf("NewStdioBridge(badKey): %v", err)
	}
	if err := badBridge.Run(ctx); err != nil {
		t.Fatalf("StdioBridge.Run(badKey): %v", err)
	}
	if strings.Contains(stderr.String(), badKey) || strings.Contains(stdout.String(), badKey) {
		t.Fatalf("StdioBridge leaked raw API key in stderr=%q stdout=%q", stderr.String(), stdout.String())
	}
	if !strings.Contains(stderr.String(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 diagnostic in stderr, got %q", stderr.String())
	}
	var unauthResp mcp.Response
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &unauthResp); err != nil {
		t.Fatalf("expected JSON-RPC error frame on stdout for 401, got %q (%v)", stdout.String(), err)
	}
	if unauthResp.Error == nil || unauthResp.Error.Code != mcp.ErrCodeUnauthorized {
		t.Fatalf("expected unauthorized JSON-RPC error (-32001), got %+v", unauthResp)
	}
}
