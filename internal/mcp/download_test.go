package mcp_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/CosmoGao/115deck/internal/cli"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/mcp"
)

const createDownloadTool = "deck_create_download_task"

type mcpTestClient struct {
	server    *httptest.Server
	transport string
}

func (c mcpTestClient) rpc(t *testing.T, key, method string, params, result any) *mcp.Response {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if c.transport == "stdio" {
		// 走实际命令分发，覆盖 CLI 创建的 HTTP 客户端、超时和响应校验。
		var diag bytes.Buffer
		code := cli.Run(t.Context(), []string{"mcp", "--server", c.server.URL, "--api-key", key}, cli.IO{
			Stdin: bytes.NewReader(append(frame, '\n')), Stdout: &out, Stderr: &diag,
			Getenv: func(string) string { return "" },
		})
		if code != cli.ExitOK || diag.Len() != 0 {
			t.Fatalf("mcp stdio 退出码 %d，诊断 %s", code, diag.String())
		}
	} else {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, c.server.URL+"/api/v1/mcp", bytes.NewReader(frame))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		res, err := c.server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: HTTP %d", method, res.StatusCode)
		}
		if _, err := out.ReadFrom(res.Body); err != nil {
			t.Fatal(err)
		}
	}
	resp := &mcp.Response{Result: result}
	if err := json.Unmarshal(out.Bytes(), resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// 从 tools/list 读取各来源的必填字段，同时核对默认只读和显式授权时的可见性。
func (c mcpTestClient) downloadRequirements(t *testing.T, readKey, operateKey string) map[string][]string {
	t.Helper()
	var readList mcp.ToolsListResult
	if resp := c.rpc(t, readKey, "tools/list", nil, &readList); resp.Error != nil || len(readList.Tools) != 13 {
		t.Fatalf("read tools/list: %v, tools=%d", resp.Error, len(readList.Tools))
	}
	for _, tool := range readList.Tools {
		if tool.Name == createDownloadTool {
			t.Fatal("read tools/list exposed download creation")
		}
	}

	type schema struct {
		Description string
		Enum        []string
		Const       string
		Properties  map[string]schema
		Required    []string
		OneOf       []schema
	}
	var catalog struct {
		Tools []struct {
			Name        string
			InputSchema schema
		}
	}
	if resp := c.rpc(t, operateKey, "tools/list", nil, &catalog); resp.Error != nil || len(catalog.Tools) != 19 {
		t.Fatalf("operate tools/list: %v, tools=%d", resp.Error, len(catalog.Tools))
	}
	for _, tool := range catalog.Tools {
		if tool.Name != createDownloadTool {
			continue
		}
		input := tool.InputSchema
		if !slices.Equal(input.Required, []string{"source_type"}) || len(input.OneOf) != 3 {
			t.Fatalf("required=%v, oneOf=%v", input.Required, input.OneOf)
		}
		desc := input.Properties["file_name"].Description
		if !strings.Contains(desc, "必填") || strings.Contains(desc, "建议") {
			t.Errorf("file_name description: %q", desc)
		}
		required := make(map[string][]string)
		for _, branch := range input.OneOf {
			source := branch.Properties["source_type"].Const
			for _, field := range branch.Required {
				if _, ok := input.Properties[field]; !ok {
					t.Fatalf("%s requires undeclared field %q", source, field)
				}
			}
			slices.Sort(branch.Required)
			required[source] = branch.Required
		}
		sources := input.Properties["source_type"].Enum
		slices.Sort(sources)
		if !slices.Equal(sources, slices.Sorted(maps.Keys(required))) {
			t.Fatal("source_type enum and oneOf disagree")
		}
		return required
	}
	t.Fatal("operate tools/list missing download creation")
	return nil
}

func TestDownloadTaskContract(t *testing.T) {
	for _, transport := range []string{"HTTP", "stdio"} {
		t.Run(transport, func(t *testing.T) {
			env := newMCPTestEnv(t)
			ts, readKey, operateKey := newMCPHTTPServer(t, env)
			client := mcpTestClient{server: ts, transport: transport}
			required := client.downloadRequirements(t, readKey, operateKey)
			call := func(key string, args map[string]string) *mcp.Response {
				t.Helper()
				return client.rpc(t, key, "tools/call", map[string]any{"name": createDownloadTool, "arguments": args}, nil)
			}
			if err := call(operateKey, nil).Error; err == nil || err.Code != mcp.ErrCodeInvalidParams || !strings.Contains(err.Message, "source_type") {
				t.Fatalf("missing source_type: %v", err)
			}

			// 最小请求必须成功。逐个去掉声明的字段，确认调用方能定位缺失项。
			for source, fields := range map[string]map[string]string{
				"file":                {"account_id": env.accountID, "pick_code": "pc-archive", "file_name": "single.bin"},
				"dir":                 {"account_id": env.accountID, "remote_cid": "d-100"},
				"compare_remote_only": {"compare_run_id": env.compareID},
			} {
				if want := slices.Sorted(maps.Keys(fields)); !slices.Equal(required[source], want) {
					t.Fatalf("%s required=%v, want %v", source, required[source], want)
				}
				fields["source_type"] = source
				if err := call(readKey, fields).Error; err == nil || err.Code != mcp.ErrCodeForbidden || !strings.Contains(err.Message, "insufficient_scope") {
					t.Fatalf("read %s: expected insufficient_scope, got %v", source, err)
				}
				for _, field := range required[source] {
					args := maps.Clone(fields)
					delete(args, field)
					result, text := decodeToolResult(t, call(operateKey, args))
					var failure struct {
						Error struct{ Code, Message string }
					}
					if err := json.Unmarshal([]byte(text), &failure); err != nil || !result.IsError ||
						failure.Error.Code != "invalid_input" || !strings.Contains(failure.Error.Message, field) {
						t.Fatalf("%s missing %s: %s", source, field, text)
					}
				}
				result, text := decodeToolResult(t, call(operateKey, fields))
				var created struct{ Task download.Task }
				if err := json.Unmarshal([]byte(text), &created); err != nil || result.IsError ||
					created.Task.ID == "" || created.Task.SourceType != source || created.Task.AccountID != env.accountID {
					t.Fatalf("operate %s: %s", source, text)
				}
			}
		})
	}
}
