package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/buildinfo"
	"github.com/CosmoGao/115deck/internal/cli"
)

func envLookup(m map[string]string) func(string) string {
	return func(k string) string {
		if m == nil {
			return ""
		}
		return m[k]
	}
}

func TestBackwardCompatibleDispatch(t *testing.T) {
	t.Run("no args starts server", func(t *testing.T) {
		served := false
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), nil, cli.IO{
			Stdout: &stdout,
			Stderr: &stderr,
			Getenv: envLookup(nil),
			ServeFunc: func() error {
				served = true
				return nil
			},
		})
		if code != cli.ExitOK || !served {
			t.Fatalf("expected ExitOK and ServeFunc invoked, got code=%d served=%v stderr=%q", code, served, stderr.String())
		}
	})

	t.Run("serve subcommand starts server and propagates error", func(t *testing.T) {
		served := false
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"serve"}, cli.IO{
			Stdout: &stdout,
			Stderr: &stderr,
			Getenv: envLookup(nil),
			ServeFunc: func() error {
				served = true
				return nil
			},
		})
		if code != cli.ExitOK || !served {
			t.Fatalf("expected ExitOK for serve, got code=%d served=%v", code, served)
		}

		stdout.Reset()
		stderr.Reset()
		code = cli.Run(context.Background(), []string{"serve"}, cli.IO{
			Stdout: &stdout,
			Stderr: &stderr,
			Getenv: envLookup(nil),
			ServeFunc: func() error {
				return errors.New("lock busy")
			},
		})
		if code != cli.ExitError || !strings.Contains(stderr.String(), "lock busy") {
			t.Fatalf("expected ExitError with fatal message, got code=%d stderr=%q", code, stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = cli.Run(context.Background(), []string{"serve", "--unknown"}, cli.IO{
			Stdout: &stdout,
			Stderr: &stderr,
			Getenv: envLookup(nil),
		})
		if code != cli.ExitUsage {
			t.Fatalf("expected ExitUsage for serve --unknown, got %d", code)
		}
	})

	t.Run("healthcheck preserves exit code", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"healthcheck"}, cli.IO{
			Stdout:          &stdout,
			Stderr:          &stderr,
			Getenv:          envLookup(nil),
			HealthcheckFunc: func() int { return 0 },
		})
		if code != 0 {
			t.Fatalf("expected 0, got %d", code)
		}

		code = cli.Run(context.Background(), []string{"healthcheck"}, cli.IO{
			Stdout:          &stdout,
			Stderr:          &stderr,
			Getenv:          envLookup(nil),
			HealthcheckFunc: func() int { return 1 },
		})
		if code != 1 {
			t.Fatalf("expected 1, got %d", code)
		}
	})

	t.Run("version text and json before/after flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"version"}, cli.IO{
			Stdout: &stdout,
			Stderr: &stderr,
			Getenv: envLookup(nil),
		})
		if code != cli.ExitOK {
			t.Fatalf("version failed: code=%d stderr=%q", code, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != buildinfo.Current().String() {
			t.Fatalf("version text mismatch: got %q want %q", strings.TrimSpace(stdout.String()), buildinfo.Current().String())
		}

		for _, args := range [][]string{{"version", "--json"}, {"--json", "version"}} {
			stdout.Reset()
			stderr.Reset()
			code = cli.Run(context.Background(), args, cli.IO{
				Stdout: &stdout,
				Stderr: &stderr,
				Getenv: envLookup(nil),
			})
			if code != cli.ExitOK {
				t.Fatalf("args=%v failed: code=%d stderr=%q", args, code, stderr.String())
			}
			var info buildinfo.Info
			if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
				t.Fatalf("args=%v output not valid JSON: %v (%s)", args, err, stdout.String())
			}
			if info.Version != buildinfo.Current().Version || info.GoVersion == "" {
				t.Fatalf("unexpected version JSON: %+v", info)
			}
		}
	})

	t.Run("help topics", func(t *testing.T) {
		cases := [][]string{
			{"help"},
			{"-h"},
			{"--help"},
			{"help", "status"},
			{"help", "accounts"},
			{"help", "sync"},
			{"help", "insights"},
			{"help", "download"},
			{"help", "offline"},
			{"help", "mcp"},
			{"help", "serve"},
			{"help", "healthcheck"},
			{"help", "version"},
			{"accounts", "--help"},
			{"accounts", "dirs", "--help"},
			{"sync", "--help"},
			{"insights", "--help"},
			{"download", "--help"},
			{"offline", "--help"},
			{"mcp", "--help"},
		}
		for _, args := range cases {
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), args, cli.IO{
				Stdout: &stdout,
				Stderr: &stderr,
				Getenv: envLookup(nil),
			})
			if code != cli.ExitOK || stdout.Len() == 0 {
				t.Fatalf("help args=%v failed: code=%d stdout=%q stderr=%q", args, code, stdout.String(), stderr.String())
			}
		}
	})
}

func TestGlobalFlagPositionsAndEnvPrecedence(t *testing.T) {
	var seenAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer ts.Close()

	keyEnv := "dk_live_env_test_key_0001"
	keyFlag := "dk_live_flag_test_key_0002"

	cases := []struct {
		name     string
		args     []string
		env      map[string]string
		wantAuth string
		wantJSON bool
	}{
		{
			name:     "from env vars",
			args:     []string{"accounts", "list"},
			env:      map[string]string{cli.EnvServerURL: ts.URL, cli.EnvAPIKey: keyEnv},
			wantAuth: "Bearer " + keyEnv,
			wantJSON: false,
		},
		{
			name:     "flags before command override env",
			args:     []string{"--server", ts.URL, "--api-key", keyFlag, "--json", "--timeout", "10s", "accounts", "list"},
			env:      map[string]string{cli.EnvServerURL: "http://127.0.0.1:1", cli.EnvAPIKey: keyEnv},
			wantAuth: "Bearer " + keyFlag,
			wantJSON: true,
		},
		{
			name:     "flags between group and subcommand",
			args:     []string{"accounts", "--server=" + ts.URL, "--api-key=" + keyFlag, "--json=true", "list"},
			env:      nil,
			wantAuth: "Bearer " + keyFlag,
			wantJSON: true,
		},
		{
			name:     "flags after subcommand",
			args:     []string{"accounts", "list", "--server", ts.URL, "--api-key", keyFlag, "--json", "--timeout", "5s"},
			env:      nil,
			wantAuth: "Bearer " + keyFlag,
			wantJSON: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seenAuth = ""
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), tc.args, cli.IO{
				Stdout: &stdout,
				Stderr: &stderr,
				Getenv: envLookup(tc.env),
			})
			if code != cli.ExitOK {
				t.Fatalf("expected ExitOK, got %d stderr=%q", code, stderr.String())
			}
			if seenAuth != tc.wantAuth {
				t.Fatalf("Authorization header mismatch: got %q want %q", seenAuth, tc.wantAuth)
			}
			if tc.wantJSON {
				var parsed map[string]any
				if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
					t.Fatalf("expected valid JSON output, got %q (%v)", stdout.String(), err)
				}
			}
		})
	}
}

func TestValidationAndRedlines(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantCode int
	}{
		{"unknown top command", []string{"nonexistent"}, cli.ExitUsage},
		{"only global flags without command", []string{"--json"}, cli.ExitUsage},
		{"no api-keys admin command exposed", []string{"api-keys"}, cli.ExitUsage},
		{"no accounts delete command exposed", []string{"accounts", "delete", "--id", "a1"}, cli.ExitUsage},
		{"no offline delete command exposed", []string{"offline", "delete", "--id", "t1"}, cli.ExitUsage},
		{"invalid timeout", []string{"--timeout", "0s", "status"}, cli.ExitUsage},
		{"invalid mcp timeout", []string{"mcp", "--timeout=0s"}, cli.ExitUsage},
		{"invalid server scheme", []string{"--server", "ftp://127.0.0.1:8115", "accounts", "list"}, cli.ExitUsage},
		{"download create overwrite forbidden", []string{"download", "create", "--account", "a1", "--source", "file", "--pick-code", "pc1", "--file-name", "a.bin", "--conflict-policy", "overwrite"}, cli.ExitUsage},
		{"download create missing pick-code", []string{"download", "create", "--account", "a1", "--source", "file", "--file-name", "a.bin"}, cli.ExitUsage},
		{"download create missing cid for dir", []string{"download", "create", "--account", "a1", "--source", "dir"}, cli.ExitUsage},
		{"download from-compare missing run", []string{"download", "from-compare"}, cli.ExitUsage},
		{"sync issues invalid type", []string{"sync", "issues", "--type", "invalid"}, cli.ExitUsage},
		{"insights snapshot-start invalid mode", []string{"insights", "snapshot-start", "--account", "a1", "--mode", "fast"}, cli.ExitUsage},
		{"insights compare-items invalid category", []string{"insights", "compare-items", "--run", "r1", "--category", "other"}, cli.ExitUsage},
		{"insights naming-start missing source-type", []string{"insights", "naming-start", "--account", "a1"}, cli.ExitUsage},
		{"offline submit missing urls", []string{"offline", "submit", "--account", "a1"}, cli.ExitUsage},
		{"mcp unsupported transport", []string{"mcp", "--transport", "http", "--api-key", "dk_live_test_12345"}, cli.ExitUsage},
		{"mcp missing api key returns auth error", []string{"mcp", "--server", "http://127.0.0.1:8115"}, cli.ExitAuth},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), tc.args, cli.IO{
				Stdout: &stdout,
				Stderr: &stderr,
				Getenv: envLookup(nil),
			})
			if code != tc.wantCode {
				t.Fatalf("args=%v: got exit code %d, want %d (stdout=%q stderr=%q)", tc.args, code, tc.wantCode, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("expected empty stdout on error, got %q", stdout.String())
			}
			if stderr.Len() == 0 {
				t.Fatalf("expected diagnostic message on stderr for args=%v", tc.args)
			}
		})
	}
}

func TestAPIKeyNeverLeaksInErrorOutput(t *testing.T) {
	secretKey := "dk_live_super_secret_key_never_echo_99887766"
	customSecret := "custom_plain_secret_token_99887766"

	// 服务端故意在 401/403/500 错误体中回显敏感文本，验证 CLI 层严格脱敏。
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/accounts":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"rejected ` + secretKey + ` and Bearer ` + customSecret + `"}}`))
		case "/api/v1/modules/sync/summary":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"admin_session_required","message":"forbidden for ` + secretKey + `"}}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"internal_error","message":"boom ` + customSecret + ` ` + secretKey + `"}}`))
		}
	}))
	defer ts.Close()

	scenarios := []struct {
		name     string
		args     []string
		wantCode int
	}{
		{
			name:     "401 response echoing api key",
			args:     []string{"accounts", "list", "--server", ts.URL, "--api-key", secretKey},
			wantCode: cli.ExitAuth,
		},
		{
			name:     "403 admin_session_required echoing api key",
			args:     []string{"sync", "summary", "--server", ts.URL, "--api-key", secretKey},
			wantCode: cli.ExitAuth,
		},
		{
			name:     "500 response echoing custom secret",
			args:     []string{"download", "storage-status", "--server", ts.URL, "--api-key", customSecret},
			wantCode: cli.ExitError,
		},
		{
			name:     "usage error with api key present in args",
			args:     []string{"accounts", "list", "--api-key", customSecret, "--bogus-flag=" + customSecret},
			wantCode: cli.ExitUsage,
		},
		{
			name:     "invalid server url with api key",
			args:     []string{"accounts", "list", "--server", "bad://" + secretKey, "--api-key", secretKey},
			wantCode: cli.ExitUsage,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := cli.Run(context.Background(), sc.args, cli.IO{
				Stdout: &stdout,
				Stderr: &stderr,
				Getenv: envLookup(nil),
			})
			if code != sc.wantCode {
				t.Fatalf("got code=%d want=%d stderr=%q", code, sc.wantCode, stderr.String())
			}
			combined := stdout.String() + "\n" + stderr.String()
			if strings.Contains(combined, secretKey) || strings.Contains(combined, customSecret) {
				t.Fatalf("plaintext API key leaked in output! stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
		})
	}
}

func TestOfflineSubmitURLFileParsing(t *testing.T) {
	var receivedURLs []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AccountID string   `json:"account_id"`
			URLs      []string `json:"urls"`
			TargetCID string   `json:"target_cid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		receivedURLs = body.URLs
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"account_id":"acc-1","target_cid":"0","submitted_count":3,"failed_count":0,"tasks":[]}`))
	}))
	defer ts.Close()

	urlFile := filepath.Join(t.TempDir(), "urls.txt")
	content := strings.Join([]string{
		"# comment line",
		"",
		"  https://files.example.com/a.iso  ",
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		"   # another comment",
	}, "\n")
	if err := os.WriteFile(urlFile, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), []string{
		"offline", "submit",
		"--server", ts.URL,
		"--api-key", "dk_live_unit_test_000001",
		"--account", "acc-1",
		"--url", "https://files.example.com/cli.bin",
		"--url-file", urlFile,
	}, cli.IO{
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: envLookup(nil),
	})
	if code != cli.ExitOK {
		t.Fatalf("expected ExitOK, got %d stderr=%q", code, stderr.String())
	}
	if len(receivedURLs) != 3 {
		t.Fatalf("expected 3 merged URLs, got %d: %v", len(receivedURLs), receivedURLs)
	}
	if receivedURLs[0] != "https://files.example.com/cli.bin" ||
		receivedURLs[1] != "https://files.example.com/a.iso" ||
		!strings.HasPrefix(receivedURLs[2], "magnet:?xt=urn:btih:") {
		t.Fatalf("unexpected URLs order/content: %v", receivedURLs)
	}
}

func TestMCPCancelExitsCleanlyWithOpenStdin(t *testing.T) {
	inR, inW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	codeCh := make(chan int, 1)
	go func() {
		codeCh <- cli.Run(ctx, []string{
			"mcp", "--transport", "stdio",
			"--server", "http://127.0.0.1:8115",
			"--api-key", "dk_live_cancel_open_stdin_test",
		}, cli.IO{
			Stdin:  inR,
			Stdout: &stdout,
			Stderr: &stderr,
			Getenv: envLookup(nil),
		})
	}()

	// 等待桥接器进入 stdin.Read 阻塞态，在 stdin 仍保持打开时取消 ctx（模拟 SIGINT/SIGTERM）。
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case code := <-codeCh:
		if code != cli.ExitOK {
			t.Fatalf("expected ExitOK(0) on context cancel, got %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("115deck mcp hung after ctx cancel while stdin remained open")
	}

	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout on idle cancel, got %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on clean cancel, got %q", stderr.String())
	}
}
