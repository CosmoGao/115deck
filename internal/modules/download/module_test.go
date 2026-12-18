package downloadmod

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/module"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

type testProv struct {
	url string
}

func (p *testProv) UserInfo(context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{UserID: "u-1"}, nil
}

func (p *testProv) ListDir(context.Context, string, int64, int64) (*provider.DirListing, error) {
	return &provider.DirListing{Entries: []provider.DirEntry{}}, nil
}

func (p *testProv) Mkdir(context.Context, string, string) (*provider.MkdirResult, error) {
	return nil, nil
}

func (p *testProv) UploadInit(context.Context, provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return nil, nil
}

func (p *testProv) UploadResumeToken(context.Context, provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return nil, nil
}

func (p *testProv) Capabilities() provider.Capabilities {
	return provider.Capabilities{Channel: provider.ChannelOpenAPI, ListDir: true, DownloadURL: true}
}

func (p *testProv) GetDownloadURL(context.Context, string) (*provider.DownloadURLResult, error) {
	return &provider.DownloadURLResult{
		URL:         p.url,
		Headers:     map[string]string{"User-Agent": "115Deck/0.3"},
		ChannelUsed: provider.ChannelOpenAPI,
	}, nil
}

type testRuntime struct {
	prov      provider.CloudProvider
	riskGuard *risk.Guard
}

func (r *testRuntime) GetProvider(context.Context, string) (provider.CloudProvider, error) {
	return r.prov, nil
}

func (r *testRuntime) MarkAuthExpired(context.Context, string, string, string) error {
	return nil
}

func (r *testRuntime) RiskGuard() *risk.Guard {
	return r.riskGuard
}

func setupModuleTestDB(t *testing.T) *db.DB {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "mod-test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	for _, row := range []struct {
		id     string
		status string
	}{
		{id: "acc-ok", status: string(provider.StatusActiveOpenAPI)},
		{id: "acc-expired", status: string(provider.StatusAuthExpired)},
		{id: "acc-risk", status: string(provider.StatusRiskPaused)},
	} {
		if _, err := database.ExecContext(ctx, `
			INSERT INTO accounts (id, name, routing_mode, allow_cookie_fallback, status, created_at, updated_at)
			VALUES (?, ?, 'openapi_preferred', 1, ?, ?, ?)`,
			row.id, row.id, row.status, now, now,
		); err != nil {
			t.Fatalf("seed account %s: %v", row.id, err)
		}
	}
	return database
}

func mockRW(p string) syncmod.MountCheckResult {
	info, err := os.Stat(p)
	if err != nil {
		return syncmod.MountCheckResult{Path: p, Exists: false, Status: "unknown"}
	}
	return syncmod.MountCheckResult{Path: p, MountPoint: p, Exists: true, IsDir: info.IsDir(), Status: "rw"}
}

func doJSONReq(t *testing.T, handler http.Handler, method, url string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode json: %v", err)
		}
	}
	req := httptest.NewRequest(method, url, &buf)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeErrCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return out.Error.Code
}

func TestDownloadModuleMetaAndRoutesEndToEnd(t *testing.T) {
	database := setupModuleTestDB(t)
	payload := []byte("module-http-e2e-file-content")
	sum := sha1.Sum(payload)
	wantSHA1 := strings.ToUpper(hex.EncodeToString(sum[:]))

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer cdnSrv.Close()

	dlDir := t.TempDir()
	rg := risk.NewGuard(risk.Config{RequestsPerSecond: 100, Burst: 100, FileInterval: 0, FileJitter: 0})
	svc := download.NewService(download.ServiceConfig{
		DB:             database,
		Accounts:       &testRuntime{prov: &testProv{url: cdnSrv.URL + "/obj"}, riskGuard: rg},
		DownloadDir:    dlDir,
		DataDir:        t.TempDir(),
		HTTPClient:     cdnSrv.Client(),
		CheckMountFunc: mockRW,
	})
	mod := NewModule(svc)

	// 1. 校验 Meta 与 Registry 挂载契约
	meta := mod.Meta()
	if meta.ID != "download" || meta.Name != "校验补全下载" || meta.Version != "0.3.0" || !meta.Enabled {
		t.Fatalf("unexpected module meta: %+v", meta)
	}
	if len(meta.RequiredCapabilities) != 1 || meta.RequiredCapabilities[0] != module.CapDownloadURL ||
		len(meta.ProvidedCapabilities) != 1 || meta.ProvidedCapabilities[0] != module.CapDownloadURL {
		t.Fatalf("unexpected module capabilities: %+v", meta)
	}

	reg := module.NewRegistry()
	if err := reg.Register(mod); err != nil {
		t.Fatalf("register module: %v", err)
	}
	router := chi.NewRouter()
	router.Route("/api/v1", func(r chi.Router) {
		reg.MountRoutes(r)
	})

	// 2. GET /storage-status & GET /summary
	rec := doJSONReq(t, router, http.MethodGet, "/api/v1/modules/download/storage-status", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /storage-status = %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), dlDir) {
		t.Fatalf("storage-status leaked host path %q: %s", dlDir, rec.Body.String())
	}
	var st download.StorageStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || !st.Configured || !st.Enabled || !st.Isolated {
		t.Fatalf("unexpected storage status: %+v (err=%v)", st, err)
	}

	// 3. POST /tasks 创建单文件下载并轮询完成
	zero := 0
	rec = doJSONReq(t, router, http.MethodPost, "/api/v1/modules/download/tasks", download.CreateTaskInput{
		AccountID:      "acc-ok",
		SourceType:     download.SourceTypeFile,
		PickCode:       "pc-mod-1",
		FileName:       "hello.txt",
		ExpectedSize:   int64(len(payload)),
		ExpectedSHA1:   wantSHA1,
		DestSubdir:     "api-test",
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /tasks = %d (%s)", rec.Code, rec.Body.String())
	}
	var createdResp struct {
		Task download.Task `json:"task"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createdResp); err != nil {
		t.Fatalf("decode created task: %v", err)
	}
	taskID := createdResp.Task.ID

	// 等待任务完成
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		getRec := doJSONReq(t, router, http.MethodGet, "/api/v1/modules/download/tasks/"+taskID, nil)
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET /tasks/{id} = %d", getRec.Code)
		}
		var detail struct {
			Task download.Task `json:"task"`
		}
		_ = json.Unmarshal(getRec.Body.Bytes(), &detail)
		if detail.Task.Status == download.TaskStatusCompleted && !detail.Task.Running {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 4. GET /tasks、GET /tasks/{id}/items、GET /summary、DELETE /tasks/{id}
	listRec := doJSONReq(t, router, http.MethodGet, "/api/v1/modules/download/tasks?account_id=acc-ok&status=completed&limit=10&offset=0", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /tasks = %d (%s)", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Items []download.Task `json:"items"`
		Total int64           `json:"total"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil || listResp.Total != 1 || len(listResp.Items) != 1 {
		t.Fatalf("unexpected task list: %+v (err=%v)", listResp, err)
	}

	itemsRec := doJSONReq(t, router, http.MethodGet, "/api/v1/modules/download/tasks/"+taskID+"/items?status=completed&search=hello", nil)
	if itemsRec.Code != http.StatusOK {
		t.Fatalf("GET /tasks/{id}/items = %d (%s)", itemsRec.Code, itemsRec.Body.String())
	}
	var itemsPage download.ItemsPage
	if err := json.Unmarshal(itemsRec.Body.Bytes(), &itemsPage); err != nil || itemsPage.Total != 1 || itemsPage.Items[0].VerifiedSHA1 != wantSHA1 {
		t.Fatalf("unexpected items page: %+v (err=%v)", itemsPage, err)
	}

	sumRec := doJSONReq(t, router, http.MethodGet, "/api/v1/modules/download/summary?account_id=acc-ok", nil)
	if sumRec.Code != http.StatusOK {
		t.Fatalf("GET /summary = %d", sumRec.Code)
	}

	delRec := doJSONReq(t, router, http.MethodDelete, "/api/v1/modules/download/tasks/"+taskID+"?cleanup_part=true", nil)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /tasks/{id} = %d (%s)", delRec.Code, delRec.Body.String())
	}
	// 删除记录绝不能删除已落盘文件
	if _, err := os.Stat(filepath.Join(dlDir, "api-test", "hello.txt")); err != nil {
		t.Fatalf("committed file must survive DELETE /tasks/{id}: %v", err)
	}
}

func TestDownloadModuleErrorStatusMappings(t *testing.T) {
	database := setupModuleTestDB(t)
	rg := risk.NewGuard(risk.Config{RequestsPerSecond: 100, Burst: 100, FileInterval: 0, FileJitter: 0})

	// 1. 未配置 DECK_DOWNLOAD_DIR -> 409 download_dir_not_configured
	svcUnconf := download.NewService(download.ServiceConfig{
		DB:          database,
		Accounts:    &testRuntime{prov: &testProv{}, riskGuard: rg},
		DownloadDir: "",
		DataDir:     t.TempDir(),
	})
	rUnconf := chi.NewRouter()
	NewModule(svcUnconf).RegisterRoutes(rUnconf)
	rec := doJSONReq(t, rUnconf, http.MethodPost, "/tasks", download.CreateTaskInput{
		AccountID:  "acc-ok",
		SourceType: download.SourceTypeFile,
		PickCode:   "pc-1",
		FileName:   "a.bin",
	})
	if rec.Code != http.StatusConflict || decodeErrCode(t, rec) != "download_dir_not_configured" {
		t.Fatalf("expected 409 download_dir_not_configured, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. 已配置安全目录后的各类错误映射
	dlDir := t.TempDir()
	svc := download.NewService(download.ServiceConfig{
		DB:             database,
		Accounts:       &testRuntime{prov: &testProv{}, riskGuard: rg},
		DownloadDir:    dlDir,
		DataDir:        t.TempDir(),
		CheckMountFunc: mockRW,
	})
	r := chi.NewRouter()
	NewModule(svc).RegisterRoutes(r)

	// 路径穿越 -> 400 path_isolation_violation
	rec = doJSONReq(t, r, http.MethodPost, "/tasks", download.CreateTaskInput{
		AccountID:  "acc-ok",
		SourceType: download.SourceTypeFile,
		PickCode:   "pc-1",
		FileName:   "a.bin",
		DestSubdir: "../escape",
	})
	if rec.Code != http.StatusBadRequest || decodeErrCode(t, rec) != "path_isolation_violation" {
		t.Fatalf("expected 400 path_isolation_violation, got %d %s", rec.Code, rec.Body.String())
	}

	// overwrite 冲突策略 -> 400 invalid_input
	rec = doJSONReq(t, r, http.MethodPost, "/tasks", download.CreateTaskInput{
		AccountID:      "acc-ok",
		SourceType:     download.SourceTypeFile,
		PickCode:       "pc-1",
		FileName:       "a.bin",
		ConflictPolicy: "overwrite",
	})
	if rec.Code != http.StatusBadRequest || decodeErrCode(t, rec) != "invalid_input" {
		t.Fatalf("expected 400 invalid_input for overwrite, got %d %s", rec.Code, rec.Body.String())
	}

	// 上游认证过期 -> 409 upstream_auth_expired（严禁 401）
	rec = doJSONReq(t, r, http.MethodPost, "/tasks", download.CreateTaskInput{
		AccountID:  "acc-expired",
		SourceType: download.SourceTypeFile,
		PickCode:   "pc-1",
		FileName:   "a.bin",
	})
	if rec.Code != http.StatusConflict || decodeErrCode(t, rec) != "upstream_auth_expired" {
		t.Fatalf("expected 409 upstream_auth_expired (NEVER 401), got %d %s", rec.Code, rec.Body.String())
	}

	// 风控熔断 -> 429 risk_circuit_open
	rec = doJSONReq(t, r, http.MethodPost, "/tasks", download.CreateTaskInput{
		AccountID:  "acc-risk",
		SourceType: download.SourceTypeFile,
		PickCode:   "pc-1",
		FileName:   "a.bin",
	})
	if rec.Code != http.StatusTooManyRequests || decodeErrCode(t, rec) != "risk_circuit_open" {
		t.Fatalf("expected 429 risk_circuit_open, got %d %s", rec.Code, rec.Body.String())
	}

	// 不存在的任务 -> 404 not_found
	rec = doJSONReq(t, r, http.MethodGet, "/tasks/does-not-exist", nil)
	if rec.Code != http.StatusNotFound || decodeErrCode(t, rec) != "not_found" {
		t.Fatalf("expected 404 not_found, got %d %s", rec.Code, rec.Body.String())
	}

	// 只读挂载 -> 409 download_dir_read_only
	svcRO := download.NewService(download.ServiceConfig{
		DB:          database,
		Accounts:    &testRuntime{prov: &testProv{}, riskGuard: rg},
		DownloadDir: dlDir,
		DataDir:     t.TempDir(),
		CheckMountFunc: func(p string) syncmod.MountCheckResult {
			return syncmod.MountCheckResult{Path: p, MountPoint: p, Exists: true, IsDir: true, Status: "ro", ReadOnly: true}
		},
	})
	rRO := chi.NewRouter()
	NewModule(svcRO).RegisterRoutes(rRO)
	rec = doJSONReq(t, rRO, http.MethodPost, "/tasks", download.CreateTaskInput{
		AccountID:  "acc-ok",
		SourceType: download.SourceTypeFile,
		PickCode:   "pc-ro",
		FileName:   "a.bin",
	})
	if rec.Code != http.StatusConflict || decodeErrCode(t, rec) != "download_dir_read_only" {
		t.Fatalf("expected 409 download_dir_read_only, got %d %s", rec.Code, rec.Body.String())
	}

	// DownloadDir 指向 /sources -> 400 path_isolation_violation
	svcSources := download.NewService(download.ServiceConfig{
		DB:             database,
		Accounts:       &testRuntime{prov: &testProv{}, riskGuard: rg},
		DownloadDir:    "/sources/sub",
		DataDir:        t.TempDir(),
		CheckMountFunc: mockRW,
	})
	rSources := chi.NewRouter()
	NewModule(svcSources).RegisterRoutes(rSources)
	rec = doJSONReq(t, rSources, http.MethodPost, "/tasks", download.CreateTaskInput{
		AccountID:  "acc-ok",
		SourceType: download.SourceTypeFile,
		PickCode:   "pc-src",
		FileName:   "a.bin",
	})
	if rec.Code != http.StatusBadRequest || decodeErrCode(t, rec) != "path_isolation_violation" {
		t.Fatalf("expected 400 path_isolation_violation for /sources, got %d %s", rec.Code, rec.Body.String())
	}
}

func setupPausedDownload(t *testing.T) (*db.DB, http.Handler, string) {
	t.Helper()
	database := setupModuleTestDB(t)
	payload := bytes.Repeat([]byte("CONTROL-ROUTE-TEST-"), 2048)
	sum := sha1.Sum(payload)
	wantSHA1 := strings.ToUpper(hex.EncodeToString(sum[:]))

	startedCh := make(chan struct{}, 2)
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload[:1024])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case startedCh <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(cdnSrv.Close)

	dlDir := t.TempDir()
	svc := download.NewService(download.ServiceConfig{
		DB:             database,
		Accounts:       &testRuntime{prov: &testProv{url: cdnSrv.URL + "/ctrl"}},
		DownloadDir:    dlDir,
		DataDir:        t.TempDir(),
		HTTPClient:     cdnSrv.Client(),
		CheckMountFunc: mockRW,
	})
	mod := NewModule(svc)
	t.Cleanup(func() { mod.Stop(context.Background()) })

	r := chi.NewRouter()
	mod.RegisterRoutes(r)

	zero := 0
	rec := doJSONReq(t, r, http.MethodPost, "/tasks", download.CreateTaskInput{
		AccountID:      "acc-ok",
		SourceType:     download.SourceTypeFile,
		PickCode:       "pc-ctrl",
		FileName:       "ctrl.bin",
		ExpectedSize:   int64(len(payload)),
		ExpectedSHA1:   wantSHA1,
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /tasks = %d (%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		Task download.Task `json:"task"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	taskID := resp.Task.ID

	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for CDN stream")
	}

	// POST /tasks/{id}/pause
	pauseRec := doJSONReq(t, r, http.MethodPost, "/tasks/"+taskID+"/pause", nil)
	if pauseRec.Code != http.StatusOK {
		t.Fatalf("POST /pause = %d (%s)", pauseRec.Code, pauseRec.Body.String())
	}
	var pausedResp struct {
		Task download.Task `json:"task"`
	}
	_ = json.Unmarshal(pauseRec.Body.Bytes(), &pausedResp)
	if pausedResp.Task.Status != download.TaskStatusPaused {
		t.Fatalf("expected paused status, got %s", pausedResp.Task.Status)
	}
	return database, r, taskID
}

func TestDownloadModulePauseResumeCancelRoutes(t *testing.T) {
	database, r, taskID := setupPausedDownload(t)

	// POST /tasks/{id}/resume
	resumeRec := doJSONReq(t, r, http.MethodPost, "/tasks/"+taskID+"/resume", nil)
	if resumeRec.Code != http.StatusOK {
		t.Fatalf("POST /resume = %d (%s)", resumeRec.Code, resumeRec.Body.String())
	}

	// POST /tasks/{id}/cancel
	cancelRec := doJSONReq(t, r, http.MethodPost, "/tasks/"+taskID+"/cancel", nil)
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("POST /cancel = %d (%s)", cancelRec.Code, cancelRec.Body.String())
	}
	var cancelResp struct {
		Task download.Task `json:"task"`
	}
	_ = json.Unmarshal(cancelRec.Body.Bytes(), &cancelResp)
	if cancelResp.Task.Status != download.TaskStatusCancelled {
		t.Fatalf("expected cancelled status, got %s", cancelResp.Task.Status)
	}
	if cancelResp.Task.Running || cancelResp.Task.FinishedAt == nil {
		t.Fatalf("cancel response did not reflect termination: %+v", cancelResp.Task)
	}
	checkCancelledDownload(t, database, taskID)
}

func checkCancelledDownload(t *testing.T, database *db.DB, taskID string) {
	t.Helper()
	var taskState, itemState string
	if err := database.QueryRow(`SELECT t.status, i.status FROM download_tasks t
		JOIN download_items i ON i.task_id = t.id WHERE t.id = ? AND t.finished_at IS NOT NULL`, taskID).
		Scan(&taskState, &itemState); err != nil {
		t.Fatal(err)
	}
	if taskState != download.TaskStatusCancelled || itemState != download.ItemStatusCancelled {
		t.Fatalf("persisted task=%s, item=%s", taskState, itemState)
	}
	// 读操作在 WAL 模式下不能证明写锁已释放，必须实际提交下一次写入。
	if _, err := database.Exec("UPDATE download_tasks SET name = 'after cancel' WHERE id = ?", taskID); err != nil {
		t.Fatalf("write after cancel: %v", err)
	}
}

func TestDownloadModuleCancelPersistenceFailure(t *testing.T) {
	for _, tc := range []struct{ table, action string }{
		{"download_items", "ABORT"},
		{"download_tasks", "ABORT"},
		{"download_tasks", "ROLLBACK"}, // SQLite 已回滚，显式回滚也会报错，连接不得再入池。
	} {
		t.Run(tc.table+"_"+tc.action, func(t *testing.T) {
			database, r, taskID := setupPausedDownload(t)
			if _, err := database.Exec(`CREATE TRIGGER reject_cancel BEFORE UPDATE OF status ON ` + tc.table + `
				WHEN NEW.status = 'cancelled' BEGIN SELECT RAISE(` + tc.action + `, 'reject cancellation'); END`); err != nil {
				t.Fatal(err)
			}
			path := "/tasks/" + taskID
			if rec := doJSONReq(t, r, http.MethodPost, path+"/resume", nil); rec.Code != http.StatusOK {
				t.Fatalf("resume = %d %s", rec.Code, rec.Body.String())
			}
			rec := doJSONReq(t, r, http.MethodPost, path+"/cancel", nil)
			if rec.Code != http.StatusInternalServerError || decodeErrCode(t, rec) != "internal_error" {
				t.Fatalf("cancel must report write failure, got %d %s", rec.Code, rec.Body.String())
			}
			var taskState, itemState string
			if err := database.QueryRow(`SELECT t.status, i.status FROM download_tasks t
				JOIN download_items i ON i.task_id = t.id WHERE t.id = ?`, taskID).
				Scan(&taskState, &itemState); err != nil {
				t.Fatal(err)
			}
			if taskState == download.TaskStatusCancelled || itemState == download.ItemStatusCancelled {
				t.Fatalf("partial cancellation: task=%s item=%s", taskState, itemState)
			}
			// 移除故障后，再次取消已退出工作协程的任务。
			if _, err := database.Exec("DROP TRIGGER reject_cancel"); err != nil {
				t.Fatal(err)
			}
			if rec := doJSONReq(t, r, http.MethodPost, path+"/cancel", nil); rec.Code != http.StatusOK {
				t.Fatalf("retry cancel = %d %s", rec.Code, rec.Body.String())
			}
			checkCancelledDownload(t, database, taskID)
		})
	}
}
