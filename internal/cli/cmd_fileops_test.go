package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CosmoGao/115deck/internal/cli"
)

func fileOpsItemsFile(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "items.json")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFileOpsValidation(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer srv.Close()
	digest := strings.Repeat("b", 64)
	file := fileOpsItemsFile(t, `[{"action":"rename","file_id":"21","target_name":"demo"}]`)
	cases := [][]string{
		{}, {"unknown"}, {"inspect", "--file-id", "21"}, {"inspect", "--account-id", "demo", "--file-id", "../21"},
		{"execute", "--plan-id", "demo", "--digest", digest},
		{"execute", "--plan-id", "demo", "--confirm"},
		{"execute", "--plan-id", "demo", "--confirm", "--digest", "invalid"},
		{"execute", "--plan-id", "demo", "--confirm", "--digest", digest, "--recycle-count", "1"},
		{"execute", "--plan-id", "demo", "--confirm", "--digest", digest, "--confirm-recycle"},
		{"execute", "--plan-id", "demo", "--confirm", "--digest", digest, "--confirm-recycle", "--recycle-count", "0"},
		{"retry-failed", "--plan-id", "demo", "--confirm=false"},
		{"retry-failed", "--plan-id", "demo", "--confirm", "--idempotency-key", strings.Repeat("x", 257)},
		{"revert", "--plan-id", "demo", "--item-id", "item"},
		{"revert", "--plan-id", "demo", "--confirm"},
		{"cancel", "--plan-id", "../demo"},
		{"list", "--limit", "201"},
		{"status", "--plan-id", "demo", "--items", "--page", "0"},
		{"status", "--plan-id", "demo", "--items", "--page-size", "-1"},
		{"status", "--plan-id", "demo", "--status", "failed"},
		{"preview", "--items-file", file},
		{"preview", "--account-id", "demo"},
		{"preview", "--account-id", "demo", "--items-file", file, "--action", "organize"},
		{"preview", "--account-id", "demo", "--items-file", file, "--compare-run", "batch"},
		{"preview", "--account-id", "demo", "--compare-run", "batch", "--item-ids", "7"},
		{"preview", "--account-id", "demo", "--compare-run", "batch", "--item-ids", "7", "--target-root-cid", "10", "--action", "rename"},
	}
	for _, ids := range []string{"", "0", "7,", "7,,8", "7,7", "7,a", "-8"} {
		cases = append(cases, []string{"preview", "--account-id", "demo", "--compare-run", "batch", "--item-ids", ids, "--target-root-cid", "0"})
	}
	for _, data := range []string{
		`null`, `[]`, `{}`, `[{"action":"recycle","file_id":"21"}] []`,
		`[{"action":"unknown","file_id":"21"}]`, `[{"action":"recycle","file_id":"21","target_parent_cid":"10"}]`,
		`[{"action":"move","file_id":"21","target_parent_cid":"10","target_root_cid":"11"}]`,
		`[{"action":"rename","file_id":"21","target_name":"demo","extra":"demo"}]`,
		`[{"action":"move_and_rename","file_id":"0","target_root_cid":"10","target_rel_path":"episode.mkv"}]`,
		`[{"action":"mkdir","target_name":"demo"}]`, `[{"action":"recycle","file_id":"21"},{"action":"recycle","file_id":"21"}]`,
	} {
		cases = append(cases, []string{"preview", "--account-id", "demo", "--items-file", fileOpsItemsFile(t, data)})
	}
	for _, args := range cases {
		code, out, diag := runCLI(t, srv.URL, "fixture-key", append([]string{"fileops"}, args...)...)
		if code != cli.ExitUsage || out != "" || diag == "" || calls.Load() != 0 {
			t.Fatalf("应在发请求前拒绝 %v，退出码 %d，错误 %q", args, code, diag)
		}
	}
	if code, _, _ := runCLI(t, srv.URL, "", "fileops", "list"); code != cli.ExitAuth || calls.Load() != 0 {
		t.Fatal("缺少密钥时不应发送请求")
	}
	code, _, diag := runCLI(t, srv.URL, "fixture-key", "fileops", "retry-failed", "--plan-id", "demo", "--confirm", "--idempotency-key", " private-example")
	if code != cli.ExitUsage || strings.Contains(diag, "private-example") || !strings.Contains(diag, "idempotency-key") {
		t.Fatal("幂等键校验应提示参数名且不得回显值")
	}
	for _, sub := range []string{"inspect", "preview", "list", "status", "execute", "retry-failed", "cancel", "revert"} {
		code, out, diag := runCLI(t, srv.URL, "", "fileops", sub, "--help")
		if code != cli.ExitOK || !strings.Contains(out, sub+" ") || diag != "" || calls.Load() != 0 {
			t.Fatalf("%s 帮助错误", sub)
		}
	}
}

func TestFileOpsRequests(t *testing.T) {
	const key = "fixture-request"
	const plans = "/api/v1/modules/fileops/plans"
	items := `[{"action":"rename","file_id":"21","target_name":"a"},
		{"action":"move","file_id":"22","target_parent_cid":"10"},
		{"action":"mkdir","target_root_cid":"10","target_rel_path":"season"}]`
	file := fileOpsItemsFile(t, items)
	digest := strings.Repeat("c", 64)
	for _, tc := range []struct {
		args       []string
		path, body string
	}{
		{[]string{"preview", "--account-id", "demo", "--items-file", file, "--idempotency-key", "example"},
			plans, `{"account_id":"demo","preview_idempotency_key":"example","items":` + items + `}`},
		{[]string{"preview", "--account-id", "demo", "--compare-run", "batch", "--item-ids", "8, 9", "--target-root-cid", "10", "--action", "recycle"},
			plans, `{"account_id":"demo","compare_run_id":"batch","compare_item_ids":[8,9],"target_root_cid":"10","action":"recycle"}`},
		{[]string{"execute", "--plan-id", "demo", "--digest", digest, "--confirm", "--idempotency-key", "example", "--confirm-recycle", "--recycle-count", "2"},
			plans + "/demo/execute", `{"plan_digest":"` + digest + `","confirm_recycle":true,"expected_recycle_count":2,"idempotency_key":"example"}`},
		{[]string{"retry-failed", "--plan-id", "demo", "--confirm", "--idempotency-key", "retry"},
			plans + "/demo/retry-failed", `{"idempotency_key":"retry"}`},
		{[]string{"list", "--status", "running", "--account-id", "demo", "--limit", "7"}, plans + "?account_id=demo&limit=7&status=running", ""},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				method := http.MethodPost
				if tc.body == "" {
					method = http.MethodGet
				}
				if r.Method != method || r.URL.RequestURI() != tc.path || r.Header.Get("Authorization") != "Bearer "+key {
					t.Errorf("请求方法、路径或密钥错误 %s %s", r.Method, r.URL)
				}
				data, err := io.ReadAll(r.Body)
				var got, want any
				if err != nil {
					t.Error(err)
				} else if tc.body == "" {
					if len(data) != 0 {
						t.Error("查询请求应无正文")
					}
				} else if json.Unmarshal(data, &got) != nil || json.Unmarshal([]byte(tc.body), &want) != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("请求体错误 %s", data)
				}
				_, _ = io.WriteString(w, `{"plan_id":"demo","items":[],"status":"previewed"}`)
			}))
			defer srv.Close()
			var stdout, stderr bytes.Buffer
			code := cli.Run(t.Context(), append([]string{"fileops", "--json"}, tc.args...), cli.IO{
				Stdout: &stdout, Stderr: &stderr, Getenv: envLookup(map[string]string{cli.EnvServerURL: srv.URL, cli.EnvAPIKey: key}),
			})
			if code != cli.ExitOK || !json.Valid(stdout.Bytes()) || stderr.Len() != 0 || calls.Load() != 1 {
				t.Fatalf("预期一次 HTTP 请求，退出码 %d，错误 %q", code, stderr.String())
			}
		})
	}
}

func TestFileOpsRedaction(t *testing.T) {
	for _, status := range []int{200, 401, 403, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				secret := "dk_live_hidden_0 Bearer hidden_1 UID=hidden_2; CID=hidden_3; SEID=hidden_4; KID=hidden_5; refresh_token=hidden_6 access_token=hidden_7 token=hidden_8 Cookie: session=hidden_9; extra=hidden_10"
				if status == 200 {
					_ = json.NewEncoder(w).Encode(map[string]any{"file_id": "21", "name": secret, "size": int64(9007199254740993), "channel_used": "cookie"})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "example", "message": secret, "items": []any{map[string]string{"message": "preview_idempotency_key=hidden_11"}}}})
				}
			}))
			defer srv.Close()
			want := cli.ExitError
			switch status {
			case 200:
				want = cli.ExitOK
			case 401, 403:
				want = cli.ExitAuth
			}
			for _, jsonMode := range []bool{false, true} {
				args := []string{"fileops", "inspect", "--account-id", "demo", "--file-id", "21"}
				if jsonMode {
					args = append(args, "--json")
				}
				code, out, diag := runCLI(t, srv.URL, "fixture-redact", args...)
				if code != want || strings.Contains(out+diag, "hidden_") || !strings.Contains(out+diag, "[REDACTED]") {
					t.Fatalf("退出码或脱敏错误 %d %q %q", code, out, diag)
				}
				if status == 200 && (!strings.Contains(out, "9007199254740993") || jsonMode && !json.Valid([]byte(out))) {
					t.Fatal("脱敏不应破坏 JSON 或大整数精度")
				}
			}
		})
	}
}
