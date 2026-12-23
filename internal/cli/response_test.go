package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/cli"
	"github.com/CosmoGao/115deck/internal/mcp"
)

func TestDownloadCompareItemSelection(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			IDs []int64 `json:"item_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		switch calls.Add(1) {
		case 1:
			if input.IDs != nil {
				t.Error("省略筛选时不应设置明细 ID")
			}
		case 2:
			if !slices.Equal(input.IDs, []int64{7, 8, 9}) {
				t.Errorf("明细 ID 不匹配 %v", input.IDs)
			}
		}
		_, _ = io.WriteString(w, `{"task":{"id":"fixture"}}`)
	}))
	defer srv.Close()

	args := []string{"download", "from-compare", "--run", "fixture", "--json"}
	for _, invalid := range []string{"", " ", ", ,", "7,,8", "7,", ",8", "0"} {
		code, out, diag := runCLI(t, srv.URL, "", append(args, "--item-id", invalid)...)
		if code != cli.ExitUsage || out != "" || !strings.Contains(diag, "item-id") || calls.Load() != 0 {
			t.Fatalf("非法筛选 %q 应在请求前被拒绝，退出码 %d，请求数 %d", invalid, code, calls.Load())
		}
	}
	for _, extra := range [][]string{nil, {"--item-id", "7, 8", "--item-id", "9"}} {
		if code, _, _ := runCLI(t, srv.URL, "", append(args, extra...)...); code != cli.ExitOK {
			t.Fatalf("合法筛选 %v 失败，退出码 %d", extra, code)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("应只提交两次合法请求")
	}
}

func TestSuccessResponseRedaction(t *testing.T) {
	const key = "fixture-secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("请求未携带原始测试密钥")
		}
		_, _ = io.WriteString(w, `{"items":[{"id":"a","name":"before fixture\u002dsecret after","space_total":9007199254740993}]}`)
	}))
	defer srv.Close()

	for _, jsonMode := range []bool{false, true} {
		args := []string{"accounts", "list", "--server", srv.URL}
		if jsonMode {
			args = append(args, "--json")
		}
		var out, diag bytes.Buffer
		code := cli.Run(context.Background(), args, cli.IO{
			Stdout: &out, Stderr: &diag, Getenv: envLookup(map[string]string{cli.EnvAPIKey: key}),
		})
		if code != cli.ExitOK || diag.Len() != 0 || !strings.Contains(out.String(), "before [REDACTED] after") {
			t.Fatalf("账号成功响应应脱敏且保留上下文，退出码 %d", code)
		}
		if jsonMode && (!json.Valid(out.Bytes()) || !strings.Contains(out.String(), "9007199254740993")) {
			t.Fatal("脱敏破坏了 JSON 或大整数精度")
		}
	}
}

func runMCPFixture(t *testing.T, input, response string) (string, string) {
	t.Helper()
	const key = "fixture-secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("请求未携带原始测试密钥")
		}
		_, _ = io.WriteString(w, response)
	}))
	defer srv.Close()
	var out, diag bytes.Buffer
	code := cli.Run(context.Background(), []string{"mcp", "--server", srv.URL, "--api-key", key}, cli.IO{
		Stdin: strings.NewReader(input + "\n"), Stdout: &out, Stderr: &diag, Getenv: envLookup(nil),
	})
	if code != cli.ExitOK || strings.Contains(out.String(), key) || strings.Contains(diag.String(), key) {
		t.Fatalf("MCP 退出异常或输出泄露测试密钥，退出码 %d", code)
	}
	return out.String(), diag.String()
}

func TestMCPRequestTimeoutAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		cancel bool
	}{
		{"前置超时", []string{"--timeout", "200ms", "mcp"}, false},
		{"后置超时覆盖前置参数", []string{"--timeout=30s", "mcp", "--timeout=200ms"}, false},
		{"主动取消", []string{"mcp"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if tc.cancel {
					cancel()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
					t.Error("等待中的 HTTP 请求未被取消")
				}
			}))
			defer srv.Close()

			var out, diag bytes.Buffer
			code := cli.Run(ctx, tc.args, cli.IO{
				Stdin:  strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"),
				Stdout: &out, Stderr: &diag,
				Getenv: envLookup(map[string]string{cli.EnvServerURL: srv.URL, cli.EnvAPIKey: "fixture-secret"}),
			})
			var resp mcp.Response
			if code != cli.ExitOK || ctx.Err() == context.DeadlineExceeded || json.Unmarshal(out.Bytes(), &resp) != nil ||
				string(resp.ID) != "1" || resp.Error == nil || resp.Error.Code != mcp.ErrCodeInternalError {
				t.Fatalf("中断后应返回对应的错误帧并退出，退出码 %d，诊断 %s", code, diag.String())
			}
		})
	}
}

func TestMCPRejectsInvalidResponses(t *testing.T) {
	const request = `{"jsonrpc":"2.0","id":"ping-1","method":"ping"}`
	for name, body := range map[string]string{
		"html":       "<html>\nfixture-secret</html>",
		"empty":      "",
		"plain":      `{"status":"login"}`,
		"wrong id":   `{"jsonrpc":"2.0","id":"other","result":{}}`,
		"invalid id": `{"jsonrpc":"2.0","id":[],"result":{}}`,
		"both":       `{"jsonrpc":"2.0","id":"ping-1","result":{},"error":{"code":-1,"message":"invalid"}}`,
		"bad error":  `{"jsonrpc":"2.0","id":"ping-1","error":{"code":"bad"}}`,
		"trailing":   `{"jsonrpc":"2.0","id":"ping-1","result":{}} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, diag := runMCPFixture(t, request, body)
			var resp mcp.Response
			if diag == "" || strings.Count(out, "\n") != 1 || json.Unmarshal([]byte(out), &resp) != nil ||
				resp.JSONRPC != "2.0" || string(resp.ID) != `"ping-1"` || resp.Result != nil ||
				resp.Error == nil || resp.Error.Code != mcp.ErrCodeInternalError {
				t.Fatal("应仅返回一条与请求 ID 匹配的错误帧，并将诊断写到 stderr")
			}
		})
	}
}

func TestMCPResponsesAndNotifications(t *testing.T) {
	const (
		notify = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
		first  = `{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`
		second = `{"jsonrpc":"2.0","id":"b","method":"ping"}`
		batch  = "[" + first + "," + notify + "," + second + "]"
		result = `{"jsonrpc":"2.0","id":9007199254740993,"result":{"fixture-secret":["fixture\u002dsecret"]}}`
		failed = `{"jsonrpc":"2.0","id":"b","error":{"code":-32003,"message":"fixture-secret"}}`
	)
	if out, diag := runMCPFixture(t, notify, "<html>Login</html>"); out != "" || diag != "" {
		t.Fatal("通知不应产生输出")
	}
	out, diag := runMCPFixture(t, batch, "["+failed+","+result+"]")
	var frames []mcp.Response
	if diag != "" || strings.Count(out, "\n") != 1 || json.Unmarshal([]byte(out), &frames) != nil ||
		len(frames) != 2 || string(frames[0].ID) != `"b"` || frames[0].Error == nil || frames[0].Error.Code != -32003 ||
		string(frames[1].ID) != "9007199254740993" || strings.Count(out, "[REDACTED]") != 3 {
		t.Fatal("乱序批量响应应保留原始 ID、错误码和结果结构，并脱敏嵌套值")
	}
	out, diag = runMCPFixture(t, batch, "["+failed+","+failed+"]")
	if diag == "" || json.Unmarshal([]byte(out), &frames) != nil || len(frames) != 2 ||
		string(frames[0].ID) != "9007199254740993" || string(frames[1].ID) != `"b"` ||
		frames[0].Error == nil || frames[1].Error == nil {
		t.Fatal("响应 ID 重复时应为每个非通知请求生成对应的错误")
	}
}
