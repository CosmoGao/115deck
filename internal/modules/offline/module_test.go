package offline

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/module"
	offlinesvc "github.com/CosmoGao/115deck/internal/offline"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

type stubOfflineProvider struct {
	mu         sync.Mutex
	caps       provider.Capabilities
	addFn      func(ctx context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error)
	listFn     func(ctx context.Context, page int) (*provider.OfflineTaskList, error)
	quotaFn    func(ctx context.Context) (*provider.OfflineQuotaInfo, error)
	addCalls   atomic.Int64
	listCalls  atomic.Int64
	quotaCalls atomic.Int64
}

var (
	_ provider.CloudProvider       = (*stubOfflineProvider)(nil)
	_ provider.OfflineTaskProvider = (*stubOfflineProvider)(nil)
)

func (s *stubOfflineProvider) UserInfo(context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{UserID: "u1"}, nil
}
func (s *stubOfflineProvider) ListDir(context.Context, string, int64, int64) (*provider.DirListing, error) {
	return &provider.DirListing{}, nil
}
func (s *stubOfflineProvider) Mkdir(context.Context, string, string) (*provider.MkdirResult, error) {
	return &provider.MkdirResult{}, nil
}
func (s *stubOfflineProvider) UploadInit(context.Context, provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return &provider.UploadInitResult{}, nil
}
func (s *stubOfflineProvider) UploadResumeToken(context.Context, provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return &provider.ResumeTokenResult{}, nil
}
func (s *stubOfflineProvider) Capabilities() provider.Capabilities { return s.caps }

func (s *stubOfflineProvider) AddOfflineTasks(ctx context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
	s.addCalls.Add(1)
	s.mu.Lock()
	fn := s.addFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	items := make([]provider.OfflineTaskSubmitItem, len(req.URLs))
	for i, u := range req.URLs {
		items[i] = provider.OfflineTaskSubmitItem{URL: u, State: true}
	}
	return &provider.AddOfflineTasksResult{Items: items, ChannelUsed: s.caps.Channel}, nil
}

func (s *stubOfflineProvider) ListOfflineTasks(ctx context.Context, page int) (*provider.OfflineTaskList, error) {
	s.listCalls.Add(1)
	s.mu.Lock()
	fn := s.listFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, page)
	}
	return &provider.OfflineTaskList{Page: page, PageCount: 1, Tasks: []provider.OfflineTask{}, ChannelUsed: s.caps.Channel}, nil
}

func (s *stubOfflineProvider) OfflineQuota(ctx context.Context) (*provider.OfflineQuotaInfo, error) {
	s.quotaCalls.Add(1)
	s.mu.Lock()
	fn := s.quotaFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return &provider.OfflineQuotaInfo{Total: 500, Used: 10, Remain: 490, ChannelUsed: s.caps.Channel}, nil
}

type noCapProvider struct{}

func (n *noCapProvider) UserInfo(context.Context) (*provider.UserInfo, error) { return nil, nil }
func (n *noCapProvider) ListDir(context.Context, string, int64, int64) (*provider.DirListing, error) {
	return nil, nil
}
func (n *noCapProvider) Mkdir(context.Context, string, string) (*provider.MkdirResult, error) {
	return nil, nil
}
func (n *noCapProvider) UploadInit(context.Context, provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return nil, nil
}
func (n *noCapProvider) UploadResumeToken(context.Context, provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return nil, nil
}
func (n *noCapProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: false}
}

type stubRuntime struct {
	providers map[string]provider.CloudProvider
	riskGuard *risk.Guard
}

func (r *stubRuntime) GetProvider(_ context.Context, accountID string) (provider.CloudProvider, error) {
	p, ok := r.providers[accountID]
	if !ok {
		return nil, offlinesvc.ErrAccountNotFound
	}
	return p, nil
}
func (r *stubRuntime) MarkAuthExpired(context.Context, string, string, string) error { return nil }
func (r *stubRuntime) RiskGuard() *risk.Guard                                        { return r.riskGuard }

func setupModuleTest(t *testing.T) (*Module, chi.Router, *db.DB, *stubOfflineProvider, *risk.Guard) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "mod.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	futureStr := time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05.000000000Z")

	seedAccount := func(id, status string, riskUntil any) {
		if _, err := database.ExecContext(ctx, `
			INSERT INTO accounts (
				id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback,
				status, space_total, space_used, risk_paused_until, risk_reason, created_at, updated_at
			) VALUES (?, ?, '10001', '', 'openapi_preferred', 1, ?, 0, 0, ?, '', ?, ?)`,
			id, "Account "+id, status, riskUntil, nowStr, nowStr,
		); err != nil {
			t.Fatalf("seed account %s: %v", id, err)
		}
	}

	seedAccount("acc-1", string(provider.StatusActiveOpenAPI), nil)
	seedAccount("acc-expired", string(provider.StatusAuthExpired), nil)
	seedAccount("acc-risk", string(provider.StatusRiskPaused), futureStr)
	seedAccount("acc-nocap", string(provider.StatusActiveOpenAPI), nil)

	rg := risk.NewGuard(risk.Config{RequestsPerSecond: 100, Burst: 100})
	fp := &stubOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
	}

	rt := &stubRuntime{
		riskGuard: rg,
		providers: map[string]provider.CloudProvider{
			"acc-1":       fp,
			"acc-expired": fp,
			"acc-risk":    fp,
			"acc-nocap":   &noCapProvider{},
		},
	}

	svc := offlinesvc.NewService(offlinesvc.ServiceConfig{
		DB:           database,
		Accounts:     rt,
		EventBus:     events.NewMemoryBus(),
		PollInterval: -1,
	})
	mod := NewModule(svc)

	reg := module.NewRegistry()
	if err := reg.Register(mod); err != nil {
		t.Fatalf("Register offline module: %v", err)
	}
	r := chi.NewRouter()
	r.Route("/api/v1", func(api chi.Router) {
		reg.MountRoutes(api)
	})
	return mod, r, database, fp, rg
}

func doJSONReq(t *testing.T, h http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode json: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestModule_MetaAndRoutesContract(t *testing.T) {
	mod, router, _, _, _ := setupModuleTest(t)

	meta := mod.Meta()
	if meta.ID != "offline" || meta.Name != "离线下载编排" || meta.Version != "0.3.0" || !meta.Enabled {
		t.Fatalf("unexpected module meta: %+v", meta)
	}
	if len(meta.RequiredCapabilities) != 1 || meta.RequiredCapabilities[0] != module.CapOfflineTask {
		t.Fatalf("unexpected required capabilities: %+v", meta.RequiredCapabilities)
	}
	if len(meta.ProvidedCapabilities) != 1 || meta.ProvidedCapabilities[0] != module.CapOfflineTask {
		t.Fatalf("unexpected provided capabilities: %+v", meta.ProvidedCapabilities)
	}

	// 验证路由表仅包含规定的 8 条路由，严禁暴露任何云端删除端点。
	gotRoutes := make(map[string]bool)
	if err := chi.Walk(router, func(method string, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		gotRoutes[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}

	wantRoutes := []string{
		"GET /api/v1/modules/offline/summary",
		"GET /api/v1/modules/offline/quota",
		"GET /api/v1/modules/offline/tasks",
		"POST /api/v1/modules/offline/tasks",
		"GET /api/v1/modules/offline/tasks/{id}",
		"DELETE /api/v1/modules/offline/tasks/{id}",
		"GET /api/v1/modules/offline/remote-tasks",
		"POST /api/v1/modules/offline/sync-remote",
	}
	if len(gotRoutes) != len(wantRoutes) {
		t.Fatalf("route count = %d, want %d; got=%v", len(gotRoutes), len(wantRoutes), gotRoutes)
	}
	for _, w := range wantRoutes {
		if !gotRoutes[w] {
			t.Fatalf("missing expected route %q (got=%v)", w, gotRoutes)
		}
	}
}

func TestModule_EndToEndRESTFlowAndLocalOnlyDelete(t *testing.T) {
	_, router, database, fp, _ := setupModuleTest(t)

	hashHex := "abcdef0123456789abcdef0123456789abcdef01"
	secret := "http_flow_passkey_999"

	fp.addFn = func(_ context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
		return &provider.AddOfflineTasksResult{
			ChannelUsed: provider.ChannelOpenAPI,
			Items: []provider.OfflineTaskSubmitItem{
				{URL: req.URLs[0], State: true, InfoHash: hashHex, Name: "distro.iso"},
			},
		}, nil
	}
	fp.listFn = func(_ context.Context, page int) (*provider.OfflineTaskList, error) {
		return &provider.OfflineTaskList{
			Page:        page,
			PageCount:   1,
			PageSize:    20,
			Total:       1,
			ChannelUsed: provider.ChannelOpenAPI,
			Tasks: []provider.OfflineTask{
				{
					InfoHash:    hashHex,
					Name:        "distro.iso",
					Size:        2048,
					URL:         "magnet:?xt=urn:btih:" + hashHex + "&tr=https://pt.example.com/ann?passkey=" + secret,
					FileID:      "fid-555",
					StatusCode:  2,
					Status:      provider.OfflineStatusCompleted,
					PercentDone: 100,
				},
			},
		}, nil
	}

	// 1. POST /tasks
	rec := doJSONReq(t, router, http.MethodPost, "/api/v1/modules/offline/tasks", map[string]any{
		"account_id":          "acc-1",
		"urls":                []string{"magnet:?xt=urn:btih:" + hashHex + "&tr=https://pt.example.com/ann?passkey=" + secret},
		"target_cid":          "123",
		"target_path_display": "/Offline",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /tasks status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("POST /tasks leaked secret: %s", rec.Body.String())
	}
	var submitResp offlinesvc.SubmitResult
	if err := json.Unmarshal(rec.Body.Bytes(), &submitResp); err != nil {
		t.Fatalf("decode submitResp: %v", err)
	}
	if submitResp.SubmittedCount != 1 || len(submitResp.Tasks) != 1 {
		t.Fatalf("unexpected submitResp: %+v", submitResp)
	}
	taskID := submitResp.Tasks[0].ID

	// 2. GET /quota
	rec = doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/quota?account_id=acc-1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /quota status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var quotaResp offlinesvc.QuotaResult
	if err := json.Unmarshal(rec.Body.Bytes(), &quotaResp); err != nil {
		t.Fatalf("decode quotaResp: %v", err)
	}
	if !quotaResp.Available || quotaResp.Total != 500 || quotaResp.Remain != 490 {
		t.Fatalf("unexpected quotaResp: %+v", quotaResp)
	}

	// 3. GET /remote-tasks（验证脱敏）
	rec = doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/remote-tasks?account_id=acc-1&page=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /remote-tasks status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("GET /remote-tasks leaked secret: %s", rec.Body.String())
	}

	// 4. POST /sync-remote
	rec = doJSONReq(t, router, http.MethodPost, "/api/v1/modules/offline/sync-remote", map[string]any{
		"account_id": "acc-1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /sync-remote status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var syncResp offlinesvc.SyncResult
	if err := json.Unmarshal(rec.Body.Bytes(), &syncResp); err != nil {
		t.Fatalf("decode syncResp: %v", err)
	}
	if syncResp.CompletedCount != 1 || syncResp.NotifiedCount != 1 {
		t.Fatalf("unexpected syncResp: %+v", syncResp)
	}

	// 5. GET /tasks & GET /tasks/{id} & GET /summary
	rec = doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/tasks?account_id=acc-1&status=completed&page=1&page_size=10", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /tasks status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var pageResp offlinesvc.TaskListPage
	if err := json.Unmarshal(rec.Body.Bytes(), &pageResp); err != nil {
		t.Fatalf("decode pageResp: %v", err)
	}
	if pageResp.Total != 1 || len(pageResp.Items) != 1 || pageResp.Items[0].RemoteFileID != "fid-555" {
		t.Fatalf("unexpected pageResp: %+v", pageResp)
	}

	rec = doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/tasks/"+taskID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /tasks/{id} status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	rec = doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/summary?account_id=acc-1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /summary status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var sumResp offlinesvc.Summary
	if err := json.Unmarshal(rec.Body.Bytes(), &sumResp); err != nil {
		t.Fatalf("decode sumResp: %v", err)
	}
	if sumResp.TotalTasks != 1 || sumResp.ActiveTasks != 0 || sumResp.CompletedTasks != 1 || sumResp.LastSyncedAt == nil {
		t.Fatalf("unexpected sumResp: %+v", sumResp)
	}

	// 6. DELETE /tasks/{id}：仅删本地 offline_tasks 记录，零上游调用，明确返回 {"ok":true,"local_only":true}。
	beforeAdd := fp.addCalls.Load()
	beforeList := fp.listCalls.Load()
	beforeQuota := fp.quotaCalls.Load()

	rec = doJSONReq(t, router, http.MethodDelete, "/api/v1/modules/offline/tasks/"+taskID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /tasks/{id} status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var delResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("decode delResp: %v", err)
	}
	if delResp["ok"] != true || delResp["local_only"] != true {
		t.Fatalf("expected {ok:true, local_only:true}, got %+v", delResp)
	}
	if fp.addCalls.Load() != beforeAdd || fp.listCalls.Load() != beforeList || fp.quotaCalls.Load() != beforeQuota {
		t.Fatalf("DELETE /tasks/{id} must make ZERO upstream calls")
	}

	var count int
	if err := database.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM offline_tasks WHERE id = ?`, taskID).Scan(&count); err != nil {
		t.Fatalf("count offline_tasks: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected row deleted from offline_tasks, got count=%d", count)
	}

	// 二次删除返回 404。
	rec = doJSONReq(t, router, http.MethodDelete, "/api/v1/modules/offline/tasks/"+taskID, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second DELETE /tasks/{id} status = %d, want 404", rec.Code)
	}
}

func TestModule_ErrorCodeMappings(t *testing.T) {
	_, router, _, fp, _ := setupModuleTest(t)

	assertError := func(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status = %d, want %d; body=%s", rec.Code, wantStatus, rec.Body.String())
		}
		if rec.Code == http.StatusUnauthorized {
			t.Fatalf("upstream auth error must NEVER return 401; body=%s", rec.Body.String())
		}
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode error envelope: %v (body=%s)", err, rec.Body.String())
		}
		if env.Error.Code != wantCode {
			t.Fatalf("error.code = %q, want %q; body=%s", env.Error.Code, wantCode, rec.Body.String())
		}
	}

	t.Run("upstream auth expired returns 409 not 401", func(t *testing.T) {
		rec := doJSONReq(t, router, http.MethodPost, "/api/v1/modules/offline/tasks", map[string]any{
			"account_id": "acc-expired",
			"urls":       []string{"https://example.com/a.iso"},
		})
		assertError(t, rec, http.StatusConflict, "upstream_auth_expired")

		rec = doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/quota?account_id=acc-expired", nil)
		assertError(t, rec, http.StatusConflict, "upstream_auth_expired")
	})

	t.Run("risk paused returns 429", func(t *testing.T) {
		rec := doJSONReq(t, router, http.MethodPost, "/api/v1/modules/offline/tasks", map[string]any{
			"account_id": "acc-risk",
			"urls":       []string{"https://example.com/a.iso"},
		})
		assertError(t, rec, http.StatusTooManyRequests, "risk_circuit_open")

		rec = doJSONReq(t, router, http.MethodPost, "/api/v1/modules/offline/sync-remote", map[string]any{
			"account_id": "acc-risk",
		})
		assertError(t, rec, http.StatusTooManyRequests, "risk_circuit_open")
	})

	t.Run("upstream rate limited returns 429", func(t *testing.T) {
		fp.listFn = func(context.Context, int) (*provider.OfflineTaskList, error) {
			return nil, &provider.APIError{Sentinel: provider.ErrRateLimited, HTTPStatus: 429, Message: "too many requests"}
		}
		rec := doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/remote-tasks?account_id=acc-1&page=1", nil)
		assertError(t, rec, http.StatusTooManyRequests, "upstream_rate_limited")
		fp.listFn = nil
	})

	t.Run("unsupported capability returns 409", func(t *testing.T) {
		rec := doJSONReq(t, router, http.MethodPost, "/api/v1/modules/offline/tasks", map[string]any{
			"account_id": "acc-nocap",
			"urls":       []string{"https://example.com/a.iso"},
		})
		assertError(t, rec, http.StatusConflict, "unsupported_capability")
	})

	t.Run("invalid links and query params return 400 invalid_input", func(t *testing.T) {
		beforeAdd := fp.addCalls.Load()
		rec := doJSONReq(t, router, http.MethodPost, "/api/v1/modules/offline/tasks", map[string]any{
			"account_id": "acc-1",
			"urls":       []string{"file:///etc/passwd", "javascript:alert(1)"},
		})
		assertError(t, rec, http.StatusBadRequest, "invalid_input")
		if fp.addCalls.Load() != beforeAdd {
			t.Fatalf("invalid urls must fail validation before any upstream call")
		}

		rec = doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/quota", nil)
		assertError(t, rec, http.StatusBadRequest, "invalid_input")

		rec = doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/remote-tasks?account_id=acc-1&page=0", nil)
		assertError(t, rec, http.StatusBadRequest, "invalid_input")

		rec = doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/tasks?status=deleted", nil)
		assertError(t, rec, http.StatusBadRequest, "invalid_input")
	})

	t.Run("missing account or task returns 404", func(t *testing.T) {
		rec := doJSONReq(t, router, http.MethodGet, "/api/v1/modules/offline/tasks/non-existent", nil)
		assertError(t, rec, http.StatusNotFound, "not_found")

		rec = doJSONReq(t, router, http.MethodPost, "/api/v1/modules/offline/sync-remote", map[string]any{
			"account_id": "missing-acc",
		})
		assertError(t, rec, http.StatusNotFound, "not_found")
	})

	t.Run("sync-remote accepts query account_id and module lifecycle starts and stops cleanly", func(t *testing.T) {
		rec := doJSONReq(t, router, http.MethodPost, "/api/v1/modules/offline/sync-remote?account_id=acc-1", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /sync-remote?account_id=acc-1 status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestModule_StartStopLifecycle(t *testing.T) {
	mod, _, _, _, _ := setupModuleTest(t)
	if mod.Service() == nil {
		t.Fatalf("expected non-nil service")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mod.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	defer stopCancel()
	mod.Stop(stopCtx)
}

// TestStaticZeroCloudDeleteRedline 通过静态源码扫描断言 internal/offline 与 internal/modules/offline
// 严禁包含任何云端离线任务或云端文件删改端点字面量。
func TestStaticZeroCloudDeleteRedline(t *testing.T) {
	forbiddenTokens := []string{
		"del_task",
		"clear_task",
		"task_del",
		"task_clear",
		"/open/ufile/delete",
		"/rb/delete",
	}

	dirs := []string{
		".",
		filepath.Join("..", "..", "offline"),
	}
	scanned := 0
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			raw, err := os.ReadFile(full)
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", full, err)
			}
			scanned++
			lower := strings.ToLower(string(raw))
			for _, tok := range forbiddenTokens {
				if strings.Contains(lower, tok) {
					t.Fatalf("cloud-delete redline violation: %s contains forbidden token %q", full, tok)
				}
			}
		}
	}
	if scanned < 4 {
		t.Fatalf("expected to scan at least 4 non-test Go source files, scanned %d", scanned)
	}
}
