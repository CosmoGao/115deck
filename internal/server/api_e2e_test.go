package server_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/mcp"
	"github.com/CosmoGao/115deck/internal/module"
	downloadmod "github.com/CosmoGao/115deck/internal/modules/download"
	insightsmod "github.com/CosmoGao/115deck/internal/modules/insights"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	offlinemod "github.com/CosmoGao/115deck/internal/modules/offline"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/offline"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/server"
	"github.com/CosmoGao/115deck/internal/server/fileopsapi"
	"github.com/CosmoGao/115deck/internal/server/fileopstest"
	"github.com/CosmoGao/115deck/internal/transfer"
)

type apiMockProvider struct {
	ch provider.ChannelType
}

func (m *apiMockProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Channel: m.ch, UserInfo: true, ListDir: true, Mkdir: true,
		UploadInit: true, UploadSignCheck: true, UploadOSS: true, UploadResume: true,
	}
}
func (m *apiMockProvider) UserInfo(_ context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{UserID: "556677", UserName: "demo", SpaceTotal: 5000, SpaceUsed: 1200, ChannelUsed: m.ch}, nil
}
func (m *apiMockProvider) ListDir(_ context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	entries := []provider.DirEntry{
		{FileID: "2001", ParentCID: cid, Name: "Backups", IsDir: true},
		{FileID: "2002", ParentCID: cid, Name: "notes.txt", IsDir: false, Size: 12, SHA1: "0000000000000000000000000000000000000000"},
	}
	return &provider.DirListing{CID: cid, Entries: entries, Total: int64(len(entries)), Offset: offset, Limit: limit, ChannelUsed: m.ch}, nil
}
func (m *apiMockProvider) Mkdir(_ context.Context, _, name string) (*provider.MkdirResult, error) {
	return &provider.MkdirResult{CID: "2099", Name: name, ChannelUsed: m.ch}, nil
}
func (m *apiMockProvider) UploadInit(_ context.Context, req provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return &provider.UploadInitResult{Status: provider.StatusRapidHit, FileID: "fid-" + req.FileName, PickCode: "pc-1", ChannelUsed: m.ch}, nil
}
func (m *apiMockProvider) UploadResumeToken(_ context.Context, _ provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return &provider.ResumeTokenResult{ChannelUsed: m.ch}, nil
}

func setupFullAPIServer(t *testing.T) (*httptest.Server, *events.MemoryBus, *risk.Guard, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	fl, err := lock.Acquire(filepath.Join(dir, "115deck.lock"))
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	t.Cleanup(func() { _ = fl.Release() })

	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	database, err := db.Open(ctx, filepath.Join(dir, "115deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	// Mock 上游 OpenAPI PKCE 与 Cookie QR 服务器。
	upstreamMux := http.NewServeMux()
	upstreamMux.HandleFunc("/open/authDeviceCode", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":1,"code":0,"data":{"uid":"oa-uid-1","time":1700000000,"qrcode":"https://115.example/qr/oa","sign":"oa-sign"}}`))
	})
	upstreamMux.HandleFunc("/get/status/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":1,"code":0,"data":{"status":2,"msg":"confirmed"}}`))
	})
	upstreamMux.HandleFunc("/open/deviceCodeToToken", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":1,"code":0,"data":{"access_token":"at-secret-token","refresh_token":"rt-secret-token","expires_in":7200}}`))
	})
	upstreamMux.HandleFunc("/api/1.0/alipaymini/1.0/token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":1,"data":{"uid":"ck-uid-1","time":1700000001,"sign":"ck-sign","qrcode":"https://115.example/qr/ck"}}`))
	})
	upstreamMux.HandleFunc("/app/1.0/alipaymini/1.0/login/qrcode", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":1,"data":{"cookie":{"UID":"556677_A1_1","CID":"cid_qr_mock","SEID":"seid_qr_mock"}}}`))
	})
	upstreamSrv := httptest.NewServer(upstreamMux)
	t.Cleanup(upstreamSrv.Close)

	bus := events.NewMemoryBus()
	authSvc := authweb.NewService(database, true)
	authStore := auth.NewStore(database, vault, dir)

	oaAuthClient := openapi.NewClient(openapi.Config{
		PassportBaseURL: upstreamSrv.URL,
		QRCodeBaseURL:   upstreamSrv.URL,
	})
	tm := auth.NewTokenManager(auth.TokenManagerConfig{Store: authStore, Refresher: oaAuthClient, FileLock: fl, EventBus: bus})
	pkceMgr := auth.NewPKCEManager(oaAuthClient, tm, auth.DefaultPKCESessionTTL, nil)

	ckAuthClient := cookie.NewClient(cookie.Config{
		QRCodeBaseURL:   upstreamSrv.URL,
		PassportBaseURL: upstreamSrv.URL,
	})
	ckMgr := auth.NewCookieManager(auth.CookieManagerConfig{Store: authStore, AuthClient: ckAuthClient, EventBus: bus})

	var accMgr *accounts.Manager
	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 100,
		Burst:             20,
		FileInterval:      0,
		FileJitter:        0,
		EventBus:          bus,
		OnStateChange: func(st risk.AccountState) {
			if accMgr != nil {
				accMgr.HandleRiskStateChange(st)
			}
		},
	})

	accMgr = accounts.NewManager(accounts.ManagerConfig{
		DB:            database,
		Vault:         vault,
		AuthStore:     authStore,
		TokenManager:  tm,
		PKCEManager:   pkceMgr,
		CookieManager: ckMgr,
		RiskGuard:     guard,
		EventBus:      bus,
		OpenAPIProviderFactory: func(accountID string) provider.CloudProvider {
			return &apiMockProvider{ch: provider.ChannelOpenAPI}
		},
		CookieProviderFactory: func(accountID string) provider.CloudProvider {
			return &apiMockProvider{ch: provider.ChannelCookie}
		},
	})

	reg := module.NewRegistry()
	notifyCtx, cancelNotify := context.WithCancel(context.Background())
	t.Cleanup(cancelNotify)
	notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: vault, EventBus: bus})
	notifySvc.Start(notifyCtx)
	_ = reg.Register(notify.NewModule(notifySvc))

	cpStore := transfer.NewSQLiteCheckpointStore(database)
	exec := syncmod.NewExecutor(syncmod.ExecutorConfig{DB: database, Accounts: accMgr, CheckpointStore: cpStore, EventBus: bus})
	sched := syncmod.NewScheduler(syncmod.SchedulerConfig{DB: database, Executor: exec, CheckpointStore: cpStore, EventBus: bus})
	if _, err := sched.Start(ctx); err != nil {
		t.Fatalf("sched.Start: %v", err)
	}
	t.Cleanup(func() { sched.Stop(context.Background()) })
	_ = reg.Register(syncmod.NewModule(sched))

	snapSvc := snapshot.NewService(snapshot.ServiceConfig{DB: database, Accounts: accMgr, EventBus: bus, ProgressThrottle: -1})
	cmpSvc := compare.NewService(compare.ServiceConfig{DB: database, EventBus: bus})
	namingSvc := naming.NewService(naming.ServiceConfig{DB: database, EventBus: bus})
	storageSvc := storage.NewService(storage.ServiceConfig{DB: database})
	insMod := insightsmod.NewModule(insightsmod.Config{
		DB:        database,
		Accounts:  accMgr,
		Snapshots: snapSvc,
		Compares:  cmpSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		EventBus:  bus,
	})
	if _, err := insMod.Start(ctx); err != nil {
		t.Fatalf("insMod.Start: %v", err)
	}
	t.Cleanup(func() { insMod.Stop(context.Background()) })
	_ = reg.Register(insMod)

	srv := server.New(server.Options{
		Config:               config.Config{DataDir: dir, ListenAddr: ":8115", AllowInsecureHTTP: true},
		DB:                   database,
		Lock:                 fl,
		Auth:                 authSvc,
		Accounts:             accMgr,
		RiskGuard:            guard,
		Registry:             reg,
		Events:               bus,
		StaticFS:             fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}},
		SSEHeartbeatInterval: 80 * time.Millisecond,
		OnDensityThreshold:   sched.UpdateSmallFileDensityThreshold,
	})

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, bus, guard, dir
}

func doAPIReq(t *testing.T, method, url string, cookie *http.Cookie, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, url, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, raw
}

func TestFullRESTAPIAuthBoundaryAndSSE(t *testing.T) {
	ts, bus, guard, tmpDir := setupFullAPIServer(t)

	// 1. 未登录访问全部受保护端点必须返回 401。
	protectedPaths := []string{
		"/api/v1/capabilities",
		"/api/v1/events",
		"/api/v1/accounts",
		"/api/v1/modules/sync/jobs",
		"/api/v1/modules/sync/runs",
		"/api/v1/modules/sync/issues",
		"/api/v1/modules/notify/channels",
		"/api/v1/modules/insights/summary",
		"/api/v1/modules/insights/snapshots",
		"/api/v1/modules/insights/compares",
		"/api/v1/modules/insights/naming/audits",
		"/api/v1/modules/insights/storage/overview?account_id=test",
		"/api/v1/modules/insights/patrols",
		"/api/v1/modules/insights/patrols/runs",
		"/api/v1/settings",
		"/api/v1/diagnostics/export",
	}
	for _, p := range protectedPaths {
		resp, _ := doAPIReq(t, http.MethodGet, ts.URL+p, nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 on unauthenticated GET %s, got %d", p, resp.StatusCode)
		}
	}

	// 2. 初始化管理员获取会话 Cookie。
	resp, raw := doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/auth/setup", nil, map[string]string{
		"username": "admin",
		"password": "StrongPassword123!",
	})
	if resp.StatusCode != http.StatusCreated || len(resp.Cookies()) == 0 {
		t.Fatalf("auth setup failed: %d %s", resp.StatusCode, string(raw))
	}
	sessCookie := resp.Cookies()[0]

	// 3. 验证 /api/v1/capabilities 返回 insights、notify 与 sync 模块及能力。
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/capabilities", sessCookie, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("capabilities failed: %d %s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), `"sync"`) || !strings.Contains(string(raw), `"notify"`) || !strings.Contains(string(raw), `"insights"`) {
		t.Fatalf("expected insights, sync and notify modules in capabilities, got %s", string(raw))
	}

	// 4. 账号 CRUD、OpenAPI PKCE 扫码授权（无 AppID 拒收）、Cookie 扫码与应急导入、路由更新、探活、解除风控与目录列举。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts", sessCookie, map[string]any{
		"name":                  "Primary115",
		"routing_mode":          "openapi_preferred",
		"allow_cookie_fallback": true,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create account failed: %d %s", resp.StatusCode, string(raw))
	}
	var accCreated struct {
		Account accounts.AccountView `json:"account"`
	}
	_ = json.Unmarshal(raw, &accCreated)
	accID := accCreated.Account.ID

	// 未配置 AppID 时启动 PKCE 必须被拒绝（零硬编码公共 AppID 红线）。
	resp, _ = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/openapi/qr/start", sessCookie, map[string]string{})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when starting OpenAPI QR without user AppID, got %d", resp.StatusCode)
	}

	// 提供用户自配 AppID 完成 PKCE 扫码启动 + 轮询换票。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/openapi/qr/start", sessCookie, map[string]string{
		"app_id": "100991122",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("openapi qr start failed: %d %s", resp.StatusCode, string(raw))
	}
	var pkceStart struct {
		Session auth.PKCEStartResult `json:"session"`
	}
	_ = json.Unmarshal(raw, &pkceStart)

	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/accounts/"+accID+"/openapi/qr/status?session_id="+pkceStart.Session.SessionID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"authorized"`) {
		t.Fatalf("openapi qr poll failed: %d %s", resp.StatusCode, string(raw))
	}

	// Cookie 独立端扫码启动 + 轮询换取 Cookie。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/cookie/qr/start", sessCookie, map[string]string{
		"client_channel": "alipaymini",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cookie qr start failed: %d %s", resp.StatusCode, string(raw))
	}
	var ckStart struct {
		Session auth.CookieQRStartResult `json:"session"`
	}
	_ = json.Unmarshal(raw, &ckStart)

	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/accounts/"+accID+"/cookie/qr/status?session_id="+ckStart.Session.SessionID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"authorized"`) {
		t.Fatalf("cookie qr poll failed: %d %s", resp.StatusCode, string(raw))
	}

	// 应急 Cookie 导入（绝不回传明文 Cookie）。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/cookie/import", sessCookie, map[string]string{
		"cookie":         "UID=556677_A1_1; CID=cid_import_mock; SEID=seid_import_mock",
		"client_channel": "tv",
	})
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "seid_import_mock") {
		t.Fatalf("cookie import failed or leaked secret: %d %s", resp.StatusCode, string(raw))
	}

	// 手动探活 + 远端目录列举 + 风控触发与人工解除。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/probe", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"space_total":5000`) {
		t.Fatalf("account probe failed: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/accounts/"+accID+"/dirs?cid=0&only_dirs=true", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"Backups"`) || strings.Contains(string(raw), `"notes.txt"`) {
		t.Fatalf("account dirs only_dirs failed: %d %s", resp.StatusCode, string(raw))
	}

	guard.TriggerCircuit(accID, risk.TriggerRateLimit, "mock 429")
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/resume-risk", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), `"paused":true`) {
		t.Fatalf("resume-risk failed: %d %s", resp.StatusCode, string(raw))
	}

	// 5. 同步任务 API：只读探测、拒绝非法覆盖策略、创建并触发同步、查询批次/队列/冲突命名清单并标记已知晓。
	srcDir := filepath.Join(tmpDir, "api_src")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.WriteFile(filepath.Join(srcDir, "good.bin"), []byte("hello-world"), 0o644)
	_ = os.WriteFile(filepath.Join(srcDir, " bad_lead.txt"), []byte("bad"), 0o644)

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/sync/probe-source", sessCookie, map[string]string{"path": srcDir})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"exists":true`) {
		t.Fatalf("probe-source failed: %d %s", resp.StatusCode, string(raw))
	}

	// 严禁非 skip_and_record 冲突策略。
	resp, _ = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/sync/jobs", sessCookie, map[string]any{
		"account_id":      accID,
		"name":            "BadPolicy",
		"local_root":      srcDir,
		"conflict_policy": "overwrite",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for overwrite conflict_policy, got %d", resp.StatusCode)
	}

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/sync/jobs", sessCookie, map[string]any{
		"account_id":       accID,
		"name":             "NAS Photos",
		"local_root":       srcDir,
		"remote_cid":       "0",
		"schedule_cron":    "0 3 * * *",
		"concurrency":      1,
		"file_interval_ms": 0,
		"jitter_ms":        0,
		"rate_limit_kbps":  512,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create sync job failed: %d %s", resp.StatusCode, string(raw))
	}
	var jobResp struct {
		Job syncmod.JobView `json:"job"`
	}
	_ = json.Unmarshal(raw, &jobResp)
	jobID := jobResp.Job.ID

	// 6. 建立 SSE 连接（GET /api/v1/events）并在触发同步与事件广播后实时接收事件帧。
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	sseReq.AddCookie(sessCookie)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE connect failed: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK || !strings.Contains(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE response: status=%d ct=%q", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}

	seenEvents := make(chan string, 32)
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event: ") {
				seenEvents <- strings.TrimPrefix(line, "event: ")
			}
		}
	}()

	// 手动触发同步。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/sync/jobs/"+jobID+"/run", sessCookie, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("trigger sync job failed: %d %s", resp.StatusCode, string(raw))
	}

	// 广播风控状态事件以验证 SSE 覆盖心跳、进度/批次和状态事件。
	bus.Publish(events.Event{Type: risk.EventCircuitResumed, Payload: map[string]string{"account_id": accID}})

	gotConnected, gotHeartbeat, gotSyncRun, gotRisk := false, false, false, false
	deadline := time.After(4 * time.Second)
	for !(gotConnected && gotHeartbeat && gotSyncRun && gotRisk) {
		select {
		case ev := <-seenEvents:
			switch ev {
			case "connected":
				gotConnected = true
			case "heartbeat":
				gotHeartbeat = true
			case syncmod.EventRunUpdated, syncmod.EventTransferProgress:
				gotSyncRun = true
			case risk.EventCircuitResumed:
				gotRisk = true
			}
		case <-deadline:
			t.Fatalf("SSE missing expected events: connected=%v heartbeat=%v sync=%v risk=%v",
				gotConnected, gotHeartbeat, gotSyncRun, gotRisk)
		}
	}
	cancelSSE()

	// 确认命名异常出现在 /issues 且仅可通过 acknowledge 标记已知晓。
	var issueID string
	for i := 0; i < 40; i++ {
		resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/sync/issues?job_id="+jobID, sessCookie, nil)
		if resp.StatusCode == http.StatusOK && strings.Contains(string(raw), "bad_lead.txt") {
			var issuesResp struct {
				Items []syncmod.IssueItem `json:"items"`
			}
			_ = json.Unmarshal(raw, &issuesResp)
			if len(issuesResp.Items) > 0 {
				issueID = issuesResp.Items[0].ID
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if issueID == "" {
		t.Fatal("expected naming_blocked issue for bad_lead.txt in /api/v1/modules/sync/issues")
	}
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/sync/issues/"+issueID+"/acknowledge", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"acknowledged"`) {
		t.Fatalf("acknowledge issue failed: %d %s", resp.StatusCode, string(raw))
	}

	// 7. 通知渠道测试发送。
	whTest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer whTest.Close()
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/notify/channels", sessCookie, map[string]any{
		"name":         "TestHook",
		"channel_type": "webhook",
		"webhook_url":  whTest.URL + "/notify/super-secret-path",
		"secret":       "notify-secret-val",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create notify channel failed: %d %s", resp.StatusCode, string(raw))
	}
	var chResp struct {
		Channel notify.ChannelView `json:"channel"`
	}
	_ = json.Unmarshal(raw, &chResp)
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/notify/channels/"+chResp.Channel.ID+"/test", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("test notify channel failed: %d %s", resp.StatusCode, string(raw))
	}

	// 8. 全局设置更新与管理员改密。
	resp, raw = doAPIReq(t, http.MethodPut, ts.URL+"/api/v1/settings", sessCookie, map[string]any{
		"risk_requests_per_second":     0.8,
		"risk_burst":                   2,
		"default_file_interval_ms":     2500,
		"default_jitter_ms":            600,
		"small_file_density_threshold": 300,
		"theme":                        "dark",
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"theme":"dark"`) {
		t.Fatalf("update settings failed: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/settings/password", sessCookie, map[string]string{
		"current_password": "StrongPassword123!",
		"new_password":     "EvenStronger456!",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("change password failed: %d %s", resp.StatusCode, string(raw))
	}

	// 9. 脱敏诊断日志导出：绝不包含 AppID、Token、Cookie、Webhook Secret 或宿主机目录。
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/diagnostics/export", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Disposition"), "115deck-diagnostics-") {
		t.Fatalf("diagnostics export failed: %d headers=%v", resp.StatusCode, resp.Header)
	}
	diagText := string(raw)
	for _, secretLit := range []string{"100991122", "at-secret-token", "rt-secret-token", "seid_import_mock", "notify-secret-val", "super-secret-path", srcDir} {
		if strings.Contains(diagText, secretLit) {
			t.Fatalf("diagnostics export leaked sensitive literal %q!", secretLit)
		}
	}

	// 10. 校验 PUT /api/v1/modules/sync/jobs/{id} 禁止携带不可变更的 account_id，允许合法编辑字段（对齐 docs/api.md）。
	resp, _ = doAPIReq(t, http.MethodPut, ts.URL+"/api/v1/modules/sync/jobs/"+jobID, sessCookie, map[string]any{
		"account_id": accID,
		"name":       "ShouldReject",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when PUT sync job includes immutable account_id, got %d", resp.StatusCode)
	}
	resp, raw = doAPIReq(t, http.MethodPut, ts.URL+"/api/v1/modules/sync/jobs/"+jobID, sessCookie, map[string]any{
		"name":            "NAS Photos Updated",
		"rate_limit_kbps": 1024,
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"NAS Photos Updated"`) {
		t.Fatalf("expected 200 on valid PUT sync job, got %d %s", resp.StatusCode, string(raw))
	}
}

func TestSSEExitsImmediatelyOnShutdownContext(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(dir, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	authSvc := authweb.NewService(database, true)
	bus := events.NewMemoryBus()

	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()

	srv := server.New(server.Options{
		Config:               config.Config{DataDir: dir, AllowInsecureHTTP: true},
		DB:                   database,
		Auth:                 authSvc,
		Registry:             module.NewRegistry(),
		Events:               bus,
		StaticFS:             fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}},
		SSEHeartbeatInterval: 30 * time.Second,
		ShutdownCtx:          appCtx,
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	httpServer := &http.Server{
		Handler:     srv.Handler(),
		BaseContext: func(net.Listener) context.Context { return appCtx },
	}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- httpServer.Serve(ln)
	}()
	baseURL := "http://" + ln.Addr().String()

	// 初始化管理员并建立持久 SSE 长连接。
	resp, raw := doAPIReq(t, http.MethodPost, baseURL+"/api/v1/auth/setup", nil, map[string]string{
		"username": "admin",
		"password": "StrongPassword123!",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup failed: %d %s", resp.StatusCode, string(raw))
	}
	sessCookie := resp.Cookies()[0]

	sseReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/events", nil)
	sseReq.AddCookie(sessCookie)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE connect failed: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()

	// 先读取首帧 connected 确认长连接已进入等待循环。
	reader := bufio.NewReader(sseResp.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(firstLine, "event: connected") {
		t.Fatalf("expected initial connected event, got %q err=%v", firstLine, err)
	}

	// 模拟 SIGTERM：取消 appCtx 并执行优雅停机，必须在 1 秒内无超时完成！
	start := time.Now()
	cancelApp()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShutdown()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("httpServer.Shutdown failed with active SSE client: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expected immediate SSE shutdown (<1s), took %v", elapsed)
	}
	if err := <-serveDone; err != nil && err != http.ErrServerClosed {
		t.Fatalf("unexpected serve error: %v", err)
	}
}

type insightsTreeProvider struct {
	mu           sync.Mutex
	ch           provider.ChannelType
	dirs         map[string][]provider.DirEntry
	blockOnCID   string
	enteredCIDCh chan struct{}
	releaseCIDCh chan struct{}
	enteredOnce  sync.Once
}

func (p *insightsTreeProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Channel: p.ch, UserInfo: true, ListDir: true, Mkdir: true,
		UploadInit: true, UploadSignCheck: true, UploadOSS: true, UploadResume: true,
		ExportDir: p.ch == provider.ChannelCookie,
	}
}

func (p *insightsTreeProvider) UserInfo(_ context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{UserID: "889900", UserName: "insights-e2e", SpaceTotal: 900000, SpaceUsed: 12000, ChannelUsed: p.ch}, nil
}

func (p *insightsTreeProvider) ListDir(ctx context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	p.mu.Lock()
	shouldBlock := p.blockOnCID != "" && cid == p.blockOnCID
	entered := p.enteredCIDCh
	release := p.releaseCIDCh
	entries := append([]provider.DirEntry(nil), p.dirs[cid]...)
	p.mu.Unlock()

	if shouldBlock {
		if entered != nil {
			p.enteredOnce.Do(func() { close(entered) })
		}
		if release != nil {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}

	total := int64(len(entries))
	if offset >= total {
		return &provider.DirListing{CID: cid, Entries: []provider.DirEntry{}, Total: total, Offset: offset, Limit: limit, ChannelUsed: p.ch}, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return &provider.DirListing{
		CID:         cid,
		Entries:     entries[offset:end],
		Total:       total,
		Offset:      offset,
		Limit:       limit,
		HasMore:     end < total,
		ChannelUsed: p.ch,
	}, nil
}

func (p *insightsTreeProvider) Mkdir(_ context.Context, _, name string) (*provider.MkdirResult, error) {
	return &provider.MkdirResult{CID: "9999", Name: name, ChannelUsed: p.ch}, nil
}
func (p *insightsTreeProvider) UploadInit(_ context.Context, req provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return &provider.UploadInitResult{Status: provider.StatusRapidHit, FileID: "fid-" + req.FileName, PickCode: "pc-1", ChannelUsed: p.ch}, nil
}
func (p *insightsTreeProvider) UploadResumeToken(_ context.Context, _ provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return &provider.ResumeTokenResult{ChannelUsed: p.ch}, nil
}

func e2eSHA1(content string) string {
	sum := sha1.Sum([]byte(content))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func TestInsightsFullRESTAPIAndSSEAndRedactedDiagnostics(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	fl, err := lock.Acquire(filepath.Join(dir, "115deck.lock"))
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	t.Cleanup(func() { _ = fl.Release() })

	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	database, err := db.Open(ctx, filepath.Join(dir, "115deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	bus := events.NewMemoryBus()
	authSvc := authweb.NewService(database, true)
	authStore := auth.NewStore(database, vault, dir)

	now := time.Now().UTC()
	matchedData := "matched-file-content-v02"
	dupData := "duplicated-4k-video-chunk-abcdefg"
	movedData := "moved-photo-content-xyz"
	conflictRemoteData := "remote-version-of-conflict"

	treeProv := &insightsTreeProvider{
		ch:           provider.ChannelOpenAPI,
		blockOnCID:   "d-movies",
		enteredCIDCh: make(chan struct{}),
		releaseCIDCh: make(chan struct{}),
		dirs: map[string][]provider.DirEntry{
			"0": {
				{FileID: "d-movies", ParentCID: "0", Name: "Movies", IsDir: true},
				{FileID: "d-archive", ParentCID: "0", Name: "Archive", IsDir: true},
				{FileID: "f-matched", ParentCID: "0", Name: "matched.txt", Size: int64(len(matchedData)), SHA1: e2eSHA1(matchedData), PickCode: "pc-m1", UpdatedAt: now.Add(-5 * 24 * time.Hour)},
				{FileID: "f-conflict", ParentCID: "0", Name: "conflict.txt", Size: int64(len(conflictRemoteData)), SHA1: e2eSHA1(conflictRemoteData), PickCode: "pc-c1", UpdatedAt: now.Add(-60 * 24 * time.Hour)},
			},
			"d-movies": {
				{FileID: "f-dup-a", ParentCID: "d-movies", Name: "clip_a.mp4", Size: int64(len(dupData)), SHA1: e2eSHA1(dupData), PickCode: "pc-da", UpdatedAt: now.Add(-200 * 24 * time.Hour)},
				{FileID: "f-bad-remote", ParentCID: "d-movies", Name: " bad_remote_clip.mp4 ", Size: 16, SHA1: e2eSHA1("bad-remote-01234"), PickCode: "pc-br", UpdatedAt: now.Add(-500 * 24 * time.Hour)},
			},
			"d-archive": {
				{FileID: "f-dup-b", ParentCID: "d-archive", Name: "clip_b.mp4", Size: int64(len(dupData)), SHA1: e2eSHA1(dupData), PickCode: "pc-db", UpdatedAt: now.Add(-1300 * 24 * time.Hour)},
				{FileID: "f-moved-dst", ParentCID: "d-archive", Name: "renamed_photo.jpg", Size: int64(len(movedData)), SHA1: e2eSHA1(movedData), PickCode: "pc-mv", UpdatedAt: now.Add(-15 * 24 * time.Hour)},
			},
		},
	}

	var accMgr *accounts.Manager
	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 100,
		Burst:             50,
		FileInterval:      0,
		FileJitter:        0,
		EventBus:          bus,
		OnStateChange: func(st risk.AccountState) {
			if accMgr != nil {
				accMgr.HandleRiskStateChange(st)
			}
		},
	})
	ckMgr := auth.NewCookieManager(auth.CookieManagerConfig{Store: authStore, EventBus: bus})
	accMgr = accounts.NewManager(accounts.ManagerConfig{
		DB:            database,
		Vault:         vault,
		AuthStore:     authStore,
		CookieManager: ckMgr,
		RiskGuard:     guard,
		EventBus:      bus,
		OpenAPIProviderFactory: func(string) provider.CloudProvider {
			return treeProv
		},
		CookieProviderFactory: func(string) provider.CloudProvider {
			return treeProv
		},
	})

	reg := module.NewRegistry()
	notifyCtx, cancelNotify := context.WithCancel(context.Background())
	t.Cleanup(cancelNotify)
	notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: vault, EventBus: bus})
	notifySvc.Start(notifyCtx)
	_ = reg.Register(notify.NewModule(notifySvc))

	cpStore := transfer.NewSQLiteCheckpointStore(database)
	exec := syncmod.NewExecutor(syncmod.ExecutorConfig{DB: database, Accounts: accMgr, CheckpointStore: cpStore, EventBus: bus})
	sched := syncmod.NewScheduler(syncmod.SchedulerConfig{DB: database, Executor: exec, CheckpointStore: cpStore, EventBus: bus})
	if _, err := sched.Start(ctx); err != nil {
		t.Fatalf("sched.Start: %v", err)
	}
	t.Cleanup(func() { sched.Stop(context.Background()) })
	_ = reg.Register(syncmod.NewModule(sched))

	snapSvc := snapshot.NewService(snapshot.ServiceConfig{DB: database, Accounts: accMgr, EventBus: bus, ProgressThrottle: -1})
	cmpSvc := compare.NewService(compare.ServiceConfig{DB: database, EventBus: bus})
	namingSvc := naming.NewService(naming.ServiceConfig{DB: database, EventBus: bus})
	storageSvc := storage.NewService(storage.ServiceConfig{DB: database})
	insMod := insightsmod.NewModule(insightsmod.Config{
		DB:        database,
		Accounts:  accMgr,
		Snapshots: snapSvc,
		Compares:  cmpSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		EventBus:  bus,
	})
	if _, err := insMod.Start(ctx); err != nil {
		t.Fatalf("insMod.Start: %v", err)
	}
	t.Cleanup(func() { insMod.Stop(context.Background()) })
	_ = reg.Register(insMod)

	srv := server.New(server.Options{
		Config:               config.Config{DataDir: dir, ListenAddr: ":8115", AllowInsecureHTTP: true},
		DB:                   database,
		Lock:                 fl,
		Auth:                 authSvc,
		Accounts:             accMgr,
		RiskGuard:            guard,
		Registry:             reg,
		Events:               bus,
		StaticFS:             fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}},
		SSEHeartbeatInterval: 2 * time.Second,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// 1. 未登录访问 /api/v1/modules/insights/* 必须返回 401。
	for _, p := range []string{
		"/api/v1/modules/insights/summary",
		"/api/v1/modules/insights/snapshots",
		"/api/v1/modules/insights/compares",
		"/api/v1/modules/insights/naming/audits",
		"/api/v1/modules/insights/storage/overview?account_id=acc",
		"/api/v1/modules/insights/patrols",
		"/api/v1/modules/insights/patrols/runs",
	} {
		resp, _ := doAPIReq(t, http.MethodGet, ts.URL+p, nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 on unauthenticated GET %s, got %d", p, resp.StatusCode)
		}
	}

	// 2. 初始化管理员并创建可用账号（导入 Cookie 使其进入 active_cookie）。
	resp, raw := doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/auth/setup", nil, map[string]string{
		"username": "admin",
		"password": "StrongPassword123!",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup failed: %d %s", resp.StatusCode, string(raw))
	}
	sessCookie := resp.Cookies()[0]

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts", sessCookie, map[string]any{
		"name":                  "Insights115",
		"routing_mode":          "cookie_only",
		"allow_cookie_fallback": true,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create account failed: %d %s", resp.StatusCode, string(raw))
	}
	var accCreated struct {
		Account accounts.AccountView `json:"account"`
	}
	_ = json.Unmarshal(raw, &accCreated)
	accID := accCreated.Account.ID

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/cookie/import", sessCookie, map[string]string{
		"cookie":         "UID=889900_A1_1; CID=cid_e2e_ins; SEID=seid_e2e_ins",
		"client_channel": "alipaymini",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import cookie failed: %d %s", resp.StatusCode, string(raw))
	}

	// 3. 建立 SSE 连接监听全部 insights.* 实时事件。
	sseCtx, cancelSSE := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	sseReq.AddCookie(sessCookie)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()

	var (
		sseMu     sync.Mutex
		sseEvents = make(map[string]int)
	)
	sseConnected := make(chan struct{})
	var connOnce sync.Once
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				evName := strings.TrimPrefix(line, "event: ")
				sseMu.Lock()
				sseEvents[evName]++
				sseMu.Unlock()
				if evName == "connected" {
					connOnce.Do(func() { close(sseConnected) })
				}
			}
		}
	}()
	select {
	case <-sseConnected:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE connected handshake timeout")
	}

	// 4. 云端快照：启动(202) -> 中途取消(200, resumable=true) -> 断点续扫(202) -> 完成。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/snapshots", sessCookie, map[string]any{
		"account_id": accID,
		"root_cid":   "0",
		"mode":       "paged_bfs",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start snapshot failed: %d %s", resp.StatusCode, string(raw))
	}
	var snapResp struct {
		Snapshot snapshot.Snapshot `json:"snapshot"`
	}
	_ = json.Unmarshal(raw, &snapResp)
	snapID := snapResp.Snapshot.ID

	// 等待扫描进入 d-movies 后取消以验证断点队列保存与续扫。
	select {
	case <-treeProv.enteredCIDCh:
	case <-time.After(3 * time.Second):
		t.Fatal("snapshot did not reach d-movies")
	}

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/snapshots/"+snapID+"/cancel", sessCookie, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel snapshot failed: %d %s", resp.StatusCode, string(raw))
	}
	_ = json.Unmarshal(raw, &snapResp)
	if snapResp.Snapshot.Status != snapshot.StatusCancelled || !snapResp.Snapshot.Resumable {
		t.Fatalf("expected cancelled & resumable snapshot, got %+v", snapResp.Snapshot)
	}

	// 放行阻塞并执行断点续扫（202）。
	treeProv.mu.Lock()
	treeProv.blockOnCID = ""
	treeProv.mu.Unlock()
	close(treeProv.releaseCIDCh)

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/snapshots/"+snapID+"/resume", sessCookie, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("resume snapshot failed: %d %s", resp.StatusCode, string(raw))
	}

	waitStatus(t, 4*time.Second, func() bool {
		r, b := doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/snapshots/"+snapID, sessCookie, nil)
		return r.StatusCode == http.StatusOK && strings.Contains(string(b), `"status":"completed"`)
	})

	// 5. 校验 115 风控熔断返回 429、115 上游认证失效返回 409（严禁返回 401）。
	guard.TriggerCircuit(accID, risk.TriggerRateLimit, "mock e2e 429")
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/snapshots", sessCookie, map[string]any{
		"account_id": accID,
	})
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(raw), `"risk_circuit_open"`) {
		t.Fatalf("expected 429 risk_circuit_open, got %d %s", resp.StatusCode, string(raw))
	}
	resp, _ = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/resume-risk", sessCookie, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resume-risk failed: %d", resp.StatusCode)
	}

	_ = accMgr.MarkAuthExpired(ctx, accID, auth.AuthTypeCookie, "mock upstream cookie expired")
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/snapshots", sessCookie, map[string]any{
		"account_id": accID,
	})
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(raw), `"upstream_auth_expired"`) {
		t.Fatalf("expected 409 upstream_auth_expired (NEVER 401), got %d %s", resp.StatusCode, string(raw))
	}
	// 重新导入 Cookie 恢复账号。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/cookie/import", sessCookie, map[string]string{
		"cookie":         "UID=889900_A1_1; CID=cid_e2e_ins2; SEID=seid_e2e_ins2",
		"client_channel": "alipaymini",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-import cookie failed: %d %s", resp.StatusCode, string(raw))
	}

	// 6. 准备 3 个独立本地只读源目录（顺带检验诊断导出对 compare/naming/patrol 三张表 local_root 全量擦除）。
	cmpLocalDir := filepath.Join(dir, "secret_cmp_mount_root")
	namingLocalDir := filepath.Join(dir, "secret_naming_mount_root")
	patrolLocalDir := filepath.Join(dir, "secret_patrol_mount_root")
	for _, d := range []string{cmpLocalDir, namingLocalDir, patrolLocalDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	_ = os.WriteFile(filepath.Join(cmpLocalDir, "matched.txt"), []byte(matchedData), 0o644)
	_ = os.WriteFile(filepath.Join(cmpLocalDir, "conflict.txt"), []byte("local-diverged-content"), 0o644)
	_ = os.WriteFile(filepath.Join(cmpLocalDir, "original_photo.jpg"), []byte(movedData), 0o644)
	_ = os.WriteFile(filepath.Join(cmpLocalDir, "private_local_only_ledger.xlsx"), []byte("local-only-bytes"), 0o644)

	_ = os.WriteFile(filepath.Join(namingLocalDir, " bad_leading_local.txt"), []byte("bad"), 0o644)
	_ = os.WriteFile(filepath.Join(namingLocalDir, "ok.txt"), []byte("ok"), 0o644)

	_ = os.WriteFile(filepath.Join(patrolLocalDir, "matched.txt"), []byte(matchedData), 0o644)
	_ = os.WriteFile(filepath.Join(patrolLocalDir, " patrol_private_secret_file.txt"), []byte("patrol-bad"), 0o644)

	// 7. 离线比对 + 明细筛选 + JSON/CSV 脱敏导出（绝不泄露 local_root）。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/compares", sessCookie, map[string]any{
		"account_id":  accID,
		"snapshot_id": snapID,
		"local_root":  cmpLocalDir,
		"remote_cid":  "0",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start compare failed: %d %s", resp.StatusCode, string(raw))
	}
	var cmpCreated struct {
		Run compare.Run `json:"run"`
	}
	_ = json.Unmarshal(raw, &cmpCreated)
	cmpID := cmpCreated.Run.ID

	waitStatus(t, 4*time.Second, func() bool {
		r, b := doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/compares/"+cmpID, sessCookie, nil)
		return r.StatusCode == http.StatusOK && strings.Contains(string(b), `"status":"completed"`)
	})

	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/compares/"+cmpID+"/items?category=conflict_sha1", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"conflict.txt"`) {
		t.Fatalf("compare items failed: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/compares/"+cmpID+"/export?format=json", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Disposition"), ".json") {
		t.Fatalf("compare JSON export failed: %d headers=%v", resp.StatusCode, resp.Header)
	}
	if strings.Contains(string(raw), cmpLocalDir) || strings.Contains(string(raw), "secret_cmp_mount_root") {
		t.Fatalf("compare JSON export leaked local_root: %s", string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/compares/"+cmpID+"/export?format=csv&category=local_only", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/csv") {
		t.Fatalf("compare CSV export failed: %d headers=%v", resp.StatusCode, resp.Header)
	}
	if strings.Contains(string(raw), cmpLocalDir) || !strings.Contains(string(raw), "private_local_only_ledger.xlsx") {
		t.Fatalf("unexpected compare CSV export: %s", string(raw))
	}

	// 8. 本地与云端命名深度体检及修复脚本预览/下载（云端拒绝导出脚本）。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/naming/audits", sessCookie, map[string]any{
		"source_type": "local",
		"account_id":  accID,
		"local_root":  namingLocalDir,
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start local naming audit failed: %d %s", resp.StatusCode, string(raw))
	}
	var namingResp struct {
		Run naming.AuditRun `json:"run"`
	}
	_ = json.Unmarshal(raw, &namingResp)
	localAuditID := namingResp.Run.ID

	waitStatus(t, 4*time.Second, func() bool {
		r, b := doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/naming/audits/"+localAuditID, sessCookie, nil)
		return r.StatusCode == http.StatusOK && strings.Contains(string(b), `"status":"completed"`)
	})

	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/naming/audits/"+localAuditID+"/items?severity=error&fixable=true", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "bad_leading_local.txt") {
		t.Fatalf("local naming items failed: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/naming/audits/"+localAuditID+"/fix-script?preview=1", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"operations_count":1`) || strings.Contains(string(raw), namingLocalDir) {
		t.Fatalf("fix-script preview failed or leaked local_root: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/naming/audits/"+localAuditID+"/fix-script", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/x-shellscript") || !strings.Contains(string(raw), "DRY_RUN=1") {
		t.Fatalf("fix-script download failed: %d ct=%q body=%s", resp.StatusCode, resp.Header.Get("Content-Type"), string(raw))
	}

	// 云端快照命名体检：可检出异常，但绝不允许导出修复脚本。
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/naming/audits", sessCookie, map[string]any{
		"source_type": "remote_snapshot",
		"account_id":  accID,
		"snapshot_id": snapID,
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start remote naming audit failed: %d %s", resp.StatusCode, string(raw))
	}
	_ = json.Unmarshal(raw, &namingResp)
	remoteAuditID := namingResp.Run.ID
	waitStatus(t, 4*time.Second, func() bool {
		r, b := doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/naming/audits/"+remoteAuditID, sessCookie, nil)
		return r.StatusCode == http.StatusOK && strings.Contains(string(b), `"status":"completed"`)
	})
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/naming/audits/"+remoteAuditID+"/fix-script", sessCookie, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "fix_script_local_only") {
		t.Fatalf("expected 400 fix_script_local_only for remote snapshot audit, got %d %s", resp.StatusCode, string(raw))
	}

	// 9. 云端 SHA-1 查重、目录容量 Top-N（含下钻）、类型占比与冷热分布（纯只读）。
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/snapshots?account_id="+accID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), snapID) {
		t.Fatalf("list snapshots failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/compares?account_id="+accID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), cmpID) {
		t.Fatalf("list compares failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/naming/audits?account_id="+accID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), localAuditID) || !strings.Contains(string(raw), remoteAuditID) {
		t.Fatalf("list naming audits failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/storage/overview?account_id="+accID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"duplicate_groups":1`) {
		t.Fatalf("storage overview failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/storage/duplicates?account_id="+accID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"clip_a.mp4"`) || !strings.Contains(string(raw), `"clip_b.mp4"`) {
		t.Fatalf("storage duplicates failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/storage/top-dirs?account_id="+accID+"&max_depth=2&limit=10", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"Movies"`) || !strings.Contains(string(raw), `"Archive"`) {
		t.Fatalf("storage top-dirs failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/storage/top-dirs?account_id="+accID+"&parent_cid=d-movies", sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"parent_rel_path":"Movies"`) {
		t.Fatalf("storage top-dirs drill-down failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/storage/types?account_id="+accID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"video"`) || !strings.Contains(string(raw), `"ext":"mp4"`) {
		t.Fatalf("storage types failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/storage/temperature?account_id="+accID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"hot_30d"`) || !strings.Contains(string(raw), `"archive_3y_plus"`) {
		t.Fatalf("storage temperature failed: %d %s", resp.StatusCode, string(raw))
	}

	// 10. 定时巡检 CRUD、手动触发与脱敏通知同时送达飞书与 Webhook。
	webhookBodies := make(chan string, 4)
	feishuBodies := make(chan string, 4)
	notifyMux := http.NewServeMux()
	notifyMux.HandleFunc("/notify/patrol-secret-hook", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		webhookBodies <- string(b)
		w.WriteHeader(http.StatusOK)
	})
	notifyMux.HandleFunc("/open-apis/bot/v2/hook/feishu-secret-mock", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		feishuBodies <- string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	})
	whSrv := httptest.NewServer(notifyMux)
	defer whSrv.Close()

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/notify/channels", sessCookie, map[string]any{
		"name":         "InsightsWebhook",
		"channel_type": "webhook",
		"webhook_url":  whSrv.URL + "/notify/patrol-secret-hook",
		"events":       []string{"insights_patrol"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create webhook notify channel failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/notify/channels", sessCookie, map[string]any{
		"name":         "InsightsFeishu",
		"channel_type": "feishu",
		"webhook_url":  whSrv.URL + "/open-apis/bot/v2/hook/feishu-secret-mock",
		"secret":       "feishu-hmac-secret",
		"events":       []string{"insights_patrol"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create feishu notify channel failed: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/patrols", sessCookie, map[string]any{
		"account_id":    accID,
		"name":          "E2E周度盘库",
		"schedule_cron": "0 3 * * 1",
		"local_root":    patrolLocalDir,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create patrol failed: %d %s", resp.StatusCode, string(raw))
	}
	var patrolCreated struct {
		Patrol insightsmod.PatrolScheduleView `json:"patrol"`
	}
	_ = json.Unmarshal(raw, &patrolCreated)
	patrolID := patrolCreated.Patrol.ID

	// 校验列表、详情与 PATCH 热更新。
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/patrols?account_id="+accID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), patrolID) {
		t.Fatalf("list patrols failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/patrols/"+patrolID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"E2E周度盘库"`) {
		t.Fatalf("get patrol failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodPatch, ts.URL+"/api/v1/modules/insights/patrols/"+patrolID, sessCookie, map[string]any{
		"schedule_cron": "0 4 * * 1",
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"0 4 * * 1"`) {
		t.Fatalf("patch patrol failed: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/insights/patrols/"+patrolID+"/run", sessCookie, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("run patrol failed: %d %s", resp.StatusCode, string(raw))
	}

	waitStatus(t, 5*time.Second, func() bool {
		r, b := doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/patrols/runs?schedule_id="+patrolID, sessCookie, nil)
		return r.StatusCode == http.StatusOK && strings.Contains(string(b), `"status":"completed"`)
	})

	for label, ch := range map[string]chan string{"webhook": webhookBodies, "feishu": feishuBodies} {
		select {
		case body := <-ch:
			for _, secret := range []string{patrolLocalDir, "secret_patrol_mount_root", "patrol_private_secret_file.txt", "clip_a.mp4", "patrol-secret-hook", "feishu-secret-mock", "feishu-hmac-secret"} {
				if strings.Contains(body, secret) {
					t.Fatalf("patrol %s notification leaked sensitive literal %q: %s", label, secret, body)
				}
			}
			if !strings.Contains(body, "E2E周度盘库") {
				t.Fatalf("unexpected patrol %s notification body: %s", label, body)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("timed out waiting for patrol %s notification", label)
		}
	}

	// 验证 SSE 收到全部核心 insights.* 事件。
	waitStatus(t, 3*time.Second, func() bool {
		sseMu.Lock()
		defer sseMu.Unlock()
		return sseEvents[snapshot.EventSnapshotProgress] > 0 &&
			sseEvents[snapshot.EventSnapshotUpdated] > 0 &&
			sseEvents[compare.EventCompareUpdated] > 0 &&
			sseEvents[naming.EventNamingUpdated] > 0 &&
			sseEvents[insightsmod.EventPatrolUpdated] > 0 &&
			sseEvents[notify.BusEventInsightsPatrolCompleted] > 0
	})
	cancelSSE()

	// 验证 /summary 汇总数据。
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/summary?account_id="+accID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"duplicate_groups":1`) {
		t.Fatalf("GET /summary failed: %d %s", resp.StatusCode, string(raw))
	}

	// 11. 脱敏诊断导出：包含 insights 摘要且对 compare/naming/patrol 三张表 local_root、隐私文件名与凭据 0 泄露。
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/diagnostics/export", sessCookie, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostics export failed: %d", resp.StatusCode)
	}
	diagText := string(raw)
	if !strings.Contains(diagText, `"recent_snapshots"`) || !strings.Contains(diagText, `"recent_patrol_runs"`) || !strings.Contains(diagText, `"patrol_schedules"`) {
		t.Fatalf("diagnostics export missing insights summary sections: %s", diagText)
	}
	for _, forbidden := range []string{
		cmpLocalDir, namingLocalDir, patrolLocalDir,
		"secret_cmp_mount_root", "secret_naming_mount_root", "secret_patrol_mount_root",
		"private_local_only_ledger.xlsx", "bad_leading_local.txt", "patrol_private_secret_file.txt",
		"seid_e2e_ins", "seid_e2e_ins2", "patrol-secret-hook", "feishu-secret-mock", "feishu-hmac-secret",
	} {
		if strings.Contains(diagText, forbidden) {
			t.Fatalf("diagnostics export leaked sensitive string %q!", forbidden)
		}
	}

	// 12. 巡检计划删除闭环。
	resp, raw = doAPIReq(t, http.MethodDelete, ts.URL+"/api/v1/modules/insights/patrols/"+patrolID, sessCookie, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("delete patrol failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, _ = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/modules/insights/patrols/"+patrolID, sessCookie, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after delete patrol, got %d", resp.StatusCode)
	}
}

func waitStatus(t *testing.T, timeout time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}

func TestV01ToV02UpgradeMigrationServerE2E(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	srcDir := filepath.Join(t.TempDir(), "v01_ro_source")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir srcDir: %v", err)
	}
	sampleContent := []byte("hello upgraded 115deck\n")
	samplePath := filepath.Join(srcDir, "sample.txt")
	if err := os.WriteFile(samplePath, sampleContent, 0o644); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}
	sampleInfo, err := os.Stat(samplePath)
	if err != nil {
		t.Fatalf("stat sample.txt: %v", err)
	}
	sampleSum := sha1.Sum(sampleContent)
	sampleSHA1 := strings.ToUpper(hex.EncodeToString(sampleSum[:]))

	// 1. 构造真实 v0.1 SQLite 数据库（仅含 001_init.sql + schema_migrations version=1）。
	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dataDir, ".master.key"))
	if err != nil {
		t.Fatalf("generate master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("init vault: %v", err)
	}

	dbPath := filepath.Join(dataDir, "115deck.db")
	v01DB, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open v0.1 db: %v", err)
	}
	sql001, err := os.ReadFile(filepath.Join("..", "db", "migrations", "001_init.sql"))
	if err != nil {
		t.Fatalf("read 001_init.sql: %v", err)
	}
	if _, err := v01DB.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := v01DB.ExecContext(ctx, string(sql001)); err != nil {
		t.Fatalf("apply 001_init.sql: %v", err)
	}
	if _, err := v01DB.ExecContext(ctx, `
		INSERT INTO schema_migrations (version, name, applied_at)
		VALUES (1, '001_init.sql', '2026-06-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert v0.1 migration row: %v", err)
	}

	passHash, err := authweb.HashPassword("UpgradeV01Pass123!")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	ts := "2026-06-01T01:00:00.000000000Z"
	if _, err := v01DB.ExecContext(ctx, `
		INSERT INTO admin_users (id, username, password_hash, created_at, updated_at)
		VALUES ('adm-v01', 'v01admin', ?, ?, ?)`, passHash, ts, ts); err != nil {
		t.Fatalf("seed admin_users: %v", err)
	}
	if _, err := v01DB.ExecContext(ctx, `
		INSERT INTO accounts (id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback, status, space_total, space_used, created_at, updated_at)
		VALUES ('acc-v01', 'V01 NAS', '10086', '987654321', 'openapi_preferred', 1, 'active_openapi', 1000000000, 250000000, ?, ?)`, ts, ts); err != nil {
		t.Fatalf("seed accounts: %v", err)
	}
	oaEnc, err := vault.EncryptJSON(auth.OpenAPITokenPayload{
		AccessToken:  "at-v01-e2e",
		RefreshToken: "rt-v01-e2e",
		ExpiresAt:    time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
		TTLSeconds:   7200,
		UpdatedAt:    time.Date(2026, 6, 1, 1, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("encrypt openapi cred: %v", err)
	}
	if _, err := v01DB.ExecContext(ctx, `
		INSERT INTO auth_credentials (id, account_id, auth_type, client_channel, encrypted_payload, token_version, access_expires_at, refresh_status, created_at, updated_at)
		VALUES ('cred-v01-oa', 'acc-v01', 'openapi', '', ?, 3, '2099-01-01T00:00:00Z', 'idle', ?, ?)`, oaEnc, ts, ts); err != nil {
		t.Fatalf("seed auth_credentials: %v", err)
	}
	if _, err := v01DB.ExecContext(ctx, `
		INSERT INTO sync_jobs (id, account_id, name, local_root, remote_cid, remote_path_display, conflict_policy, created_at, updated_at)
		VALUES ('job-v01', 'acc-v01', 'V01 Sync', ?, '0', '/', 'skip_and_record', ?, ?)`, srcDir, ts, ts); err != nil {
		t.Fatalf("seed sync_jobs: %v", err)
	}
	if _, err := v01DB.ExecContext(ctx, `
		INSERT INTO local_file_index (id, job_id, rel_path, size, mtime_ns, pre_sha1, full_sha1, sync_state, remote_file_id, updated_at)
		VALUES ('idx-v01', 'job-v01', 'sample.txt', ?, ?, ?, ?, 'synced', 'rf-match', ?)`,
		sampleInfo.Size(), sampleInfo.ModTime().UTC().UnixNano(), sampleSHA1, sampleSHA1, ts); err != nil {
		t.Fatalf("seed local_file_index: %v", err)
	}

	dupSHA1 := strings.Repeat("EF", 20)
	recentTS := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	oldTS := time.Now().UTC().AddDate(-4, 0, 0).Format(time.RFC3339)
	for _, stmt := range []string{
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-d', 'acc-v01', 'd-arch', '0', 'Archive', 1, 0, '', 'pc-d', '` + recentTS + `', '` + ts + `')`,
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-m', 'acc-v01', 'rf-match', '0', 'sample.txt', 0, 23, '` + sampleSHA1 + `', 'pc-m', '` + recentTS + `', '` + ts + `')`,
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-1', 'acc-v01', 'rf-dup1', 'd-arch', 'movie_a.mp4', 0, 2097152, '` + dupSHA1 + `', 'pc-1', '` + recentTS + `', '` + ts + `')`,
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-2', 'acc-v01', 'rf-dup2', '0', 'movie_b.mp4', 0, 2097152, '` + dupSHA1 + `', 'pc-2', '` + recentTS + `', '` + ts + `')`,
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-bad', 'acc-v01', 'rf-bad', 'd-arch', 'legacy bad .txt ', 0, 64, '` + strings.Repeat("12", 20) + `', 'pc-b', '` + oldTS + `', '` + ts + `')`,
	} {
		if _, err := v01DB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed remote_tree_cache failed: %v", err)
		}
	}
	if err := v01DB.Close(); err != nil {
		t.Fatalf("close v0.1 db: %v", err)
	}

	// 启动 v0.2 全栈 HTTP 服务的辅助函数（用于首次升级启动与重启恢复两轮实测）。
	startV02 := func() (*httptest.Server, func()) {
		appCtx, cancelApp := context.WithCancel(context.Background())
		fl, err := lock.Acquire(filepath.Join(dataDir, "115deck.lock"))
		if err != nil {
			cancelApp()
			t.Fatalf("acquire flock: %v", err)
		}
		mk, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dataDir, ".master.key"))
		if err != nil {
			cancelApp()
			t.Fatalf("reload master key: %v", err)
		}
		v, err := crypto.NewVault(mk)
		if err != nil {
			cancelApp()
			t.Fatalf("reload vault: %v", err)
		}
		database, err := db.Open(appCtx, dbPath)
		if err != nil {
			cancelApp()
			t.Fatalf("open upgraded db: %v", err)
		}
		if err := database.Migrate(appCtx); err != nil {
			cancelApp()
			t.Fatalf("v0.2 migrate: %v", err)
		}

		bus := events.NewMemoryBus()
		authSvc := authweb.NewService(database, true)
		authStore := auth.NewStore(database, v, dataDir)
		oaClient := openapi.NewClient(openapi.Config{})
		tm := auth.NewTokenManager(auth.TokenManagerConfig{Store: authStore, Refresher: oaClient, FileLock: fl, EventBus: bus})
		pkceMgr := auth.NewPKCEManager(oaClient, tm, auth.DefaultPKCESessionTTL, nil)
		ckMgr := auth.NewCookieManager(auth.CookieManagerConfig{Store: authStore, AuthClient: cookie.NewClient(cookie.Config{}), EventBus: bus})
		guard := risk.NewGuard(risk.Config{RequestsPerSecond: 100, Burst: 10, EventBus: bus})
		accMgr := accounts.NewManager(accounts.ManagerConfig{
			DB: database, Vault: v, AuthStore: authStore, TokenManager: tm,
			PKCEManager: pkceMgr, CookieManager: ckMgr, RiskGuard: guard, EventBus: bus,
		})
		if err := accMgr.Start(appCtx); err != nil {
			cancelApp()
			t.Fatalf("accMgr.Start after v0.1->v0.2 upgrade failed: %v", err)
		}

		reg := module.NewRegistry()
		notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: v, EventBus: bus})
		notifySvc.Start(appCtx)
		_ = reg.Register(notify.NewModule(notifySvc))

		cpStore := transfer.NewSQLiteCheckpointStore(database)
		exec := syncmod.NewExecutor(syncmod.ExecutorConfig{DB: database, Accounts: accMgr, CheckpointStore: cpStore, EventBus: bus})
		sched := syncmod.NewScheduler(syncmod.SchedulerConfig{DB: database, Executor: exec, CheckpointStore: cpStore, EventBus: bus})
		if _, err := sched.Start(appCtx); err != nil {
			cancelApp()
			t.Fatalf("sync sched.Start: %v", err)
		}
		_ = reg.Register(syncmod.NewModule(sched))

		insMod := insightsmod.NewModule(insightsmod.Config{
			DB:        database,
			Accounts:  accMgr,
			Snapshots: snapshot.NewService(snapshot.ServiceConfig{DB: database, Accounts: accMgr, EventBus: bus}),
			Compares:  compare.NewService(compare.ServiceConfig{DB: database, EventBus: bus}),
			Naming:    naming.NewService(naming.ServiceConfig{DB: database, EventBus: bus}),
			Storage:   storage.NewService(storage.ServiceConfig{DB: database}),
			EventBus:  bus,
		})
		if _, err := insMod.Start(appCtx); err != nil {
			cancelApp()
			t.Fatalf("insMod.Start: %v", err)
		}
		_ = reg.Register(insMod)

		srv := server.New(server.Options{
			Config:      config.Config{DataDir: dataDir, ListenAddr: ":8115", AllowInsecureHTTP: true},
			DB:          database,
			Lock:        fl,
			Auth:        authSvc,
			Accounts:    accMgr,
			RiskGuard:   guard,
			Registry:    reg,
			Events:      bus,
			StaticFS:    fstest.MapFS{"index.html": {Data: []byte("<html><title>115Deck</title></html>")}},
			ShutdownCtx: appCtx,
		})
		tsSrv := httptest.NewServer(srv.Handler())
		stop := func() {
			cancelApp()
			tsSrv.Close()
			insMod.Stop(context.Background())
			sched.Stop(context.Background())
			_ = database.Close()
			_ = fl.Release()
		}
		return tsSrv, stop
	}

	// 2. 首次启动并验证前向迁移无损（schema_version=4）与既有功能可用。
	ts1, stop1 := startV02()
	resp, raw := doAPIReq(t, http.MethodGet, ts1.URL+"/api/v1/health", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"schema_version":4`) {
		t.Fatalf("expected upgraded health schema_version=4, got %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodPost, ts1.URL+"/api/v1/auth/login", nil, map[string]string{
		"username": "v01admin",
		"password": "UpgradeV01Pass123!",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("v0.1 admin login after upgrade failed: %d %s", resp.StatusCode, string(raw))
	}
	sess := resp.Cookies()[0]

	// 校验 v0.1 账号与凭据无损保留。
	resp, raw = doAPIReq(t, http.MethodGet, ts1.URL+"/api/v1/accounts", sess, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"V01 NAS"`) || !strings.Contains(string(raw), `"token_version":3`) {
		t.Fatalf("v0.1 account/creds missing after upgrade: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts1.URL+"/api/v1/modules/sync/jobs/job-v01/files", sess, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"sample.txt"`) {
		t.Fatalf("v0.1 local_file_index missing after upgrade: %d %s", resp.StatusCode, string(raw))
	}

	// 校验 v0.2 insights 直接读取迁移后的 remote_tree_cache 输出空间洞察与命名体检。
	resp, raw = doAPIReq(t, http.MethodGet, ts1.URL+"/api/v1/modules/insights/storage/overview?account_id=acc-v01", sess, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"duplicate_groups":1`) || !strings.Contains(string(raw), `"reclaimable_bytes":2097152`) {
		t.Fatalf("unexpected storage overview over migrated cache: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAPIReq(t, http.MethodGet, ts1.URL+"/api/v1/modules/insights/storage/temperature?account_id=acc-v01", sess, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"archive_3y_plus"`) {
		t.Fatalf("unexpected storage temperature over migrated cache: %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAPIReq(t, http.MethodPost, ts1.URL+"/api/v1/modules/insights/naming/audits", sess, map[string]any{
		"source_type": "remote_snapshot",
		"account_id":  "acc-v01",
		"remote_cid":  "0",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start remote naming audit on migrated cache failed: %d %s", resp.StatusCode, string(raw))
	}
	var auditCreated struct {
		Run naming.AuditRun `json:"run"`
	}
	_ = json.Unmarshal(raw, &auditCreated)
	waitStatus(t, 4*time.Second, func() bool {
		r, b := doAPIReq(t, http.MethodGet, ts1.URL+"/api/v1/modules/insights/naming/audits/"+auditCreated.Run.ID, sess, nil)
		return r.StatusCode == http.StatusOK && strings.Contains(string(b), `"status":"completed"`) && strings.Contains(string(b), `"issue_count":1`)
	})

	resp, raw = doAPIReq(t, http.MethodPost, ts1.URL+"/api/v1/modules/insights/compares", sess, map[string]any{
		"account_id":  "acc-v01",
		"sync_job_id": "job-v01",
		"remote_cid":  "0",
		"verify_sha1": true,
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start compare on migrated cache failed: %d %s", resp.StatusCode, string(raw))
	}
	var cmpCreated struct {
		Run compare.Run `json:"run"`
	}
	_ = json.Unmarshal(raw, &cmpCreated)
	waitStatus(t, 4*time.Second, func() bool {
		r, b := doAPIReq(t, http.MethodGet, ts1.URL+"/api/v1/modules/insights/compares/"+cmpCreated.Run.ID, sess, nil)
		return r.StatusCode == http.StatusOK && strings.Contains(string(b), `"status":"completed"`) && strings.Contains(string(b), `"matched_count":1`)
	})

	// 停止并模拟容器重启，确认二次启动状态完整恢复。
	stop1()
	ts2, stop2 := startV02()
	defer stop2()

	resp, raw = doAPIReq(t, http.MethodPost, ts2.URL+"/api/v1/auth/login", nil, map[string]string{
		"username": "v01admin",
		"password": "UpgradeV01Pass123!",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login after upgraded restart failed: %d %s", resp.StatusCode, string(raw))
	}
	sess2 := resp.Cookies()[0]
	resp, raw = doAPIReq(t, http.MethodGet, ts2.URL+"/api/v1/modules/insights/storage/overview?account_id=acc-v01", sess2, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"duplicate_groups":1`) {
		t.Fatalf("storage overview failed after upgraded restart: %d %s", resp.StatusCode, string(raw))
	}
}

// =============================================================================
// v0.3 全模块装配、三层权限矩阵、API Key 生命周期、Streamable HTTP MCP 与脱敏诊断集成测试
// =============================================================================

type v03FullMockProvider struct {
	apiMockProvider
	cdnURL      string
	fileContent []byte
	fileSHA1    string
}

func (m *v03FullMockProvider) Capabilities() provider.Capabilities {
	c := m.apiMockProvider.Capabilities()
	c.DownloadURL = true
	c.OfflineTask = true
	return c
}

func (m *v03FullMockProvider) GetDownloadURL(_ context.Context, pickCode string) (*provider.DownloadURLResult, error) {
	return &provider.DownloadURLResult{
		URL:         m.cdnURL + "/dl?pick=" + pickCode + "&sig=signed_cdn_secret_xyz",
		FileID:      "2002",
		FileName:    "notes.txt",
		FileSize:    int64(len(m.fileContent)),
		SHA1:        m.fileSHA1,
		PickCode:    pickCode,
		Headers:     map[string]string{"User-Agent": "115Deck-E2E-UA"},
		ExpiresAt:   time.Now().UTC().Add(30 * time.Minute),
		ChannelUsed: m.ch,
	}, nil
}

func (m *v03FullMockProvider) AddOfflineTasks(_ context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
	items := make([]provider.OfflineTaskSubmitItem, 0, len(req.URLs))
	for _, u := range req.URLs {
		items = append(items, provider.OfflineTaskSubmitItem{
			URL:      u,
			State:    true,
			InfoHash: "abcdef0123456789abcdef0123456789abcdef01",
			Name:     "offline-e2e.iso",
		})
	}
	return &provider.AddOfflineTasksResult{Items: items, ChannelUsed: m.ch}, nil
}

func (m *v03FullMockProvider) ListOfflineTasks(_ context.Context, page int) (*provider.OfflineTaskList, error) {
	return &provider.OfflineTaskList{
		Page:        page,
		PageCount:   1,
		PageSize:    20,
		Total:       1,
		QuotaTotal:  50,
		QuotaRemain: 48,
		Tasks: []provider.OfflineTask{
			{
				InfoHash:    "abcdef0123456789abcdef0123456789abcdef01",
				Name:        "offline-e2e.iso",
				Size:        2048,
				URL:         "https://files.example.com/e2e.iso?token=remote_offline_secret",
				TargetCID:   "0",
				StatusCode:  2,
				Status:      provider.OfflineStatusCompleted,
				PercentDone: 100,
			},
		},
		ChannelUsed: m.ch,
	}, nil
}

func (m *v03FullMockProvider) OfflineQuota(_ context.Context) (*provider.OfflineQuotaInfo, error) {
	return &provider.OfflineQuotaInfo{Total: 50, Used: 2, Remain: 48, ChannelUsed: m.ch}, nil
}

func doAuthAPIReq(t *testing.T, method, url string, cookie *http.Cookie, bearer string, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, url, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, raw
}

func assertAPIErrorCode(t *testing.T, label string, resp *http.Response, raw []byte, wantStatus int, wantCode string) {
	t.Helper()
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s: expected HTTP %d (%s), got %d: %s", label, wantStatus, wantCode, resp.StatusCode, string(raw))
	}
	var errBody struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &errBody); err != nil || errBody.Error.Code != wantCode {
		t.Fatalf("%s: expected error.code=%q, got raw=%s", label, wantCode, string(raw))
	}
}

func TestV03ServerModulesPermissionMatrixAPIKeysMCPAndDiagnostics(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	srcDir := filepath.Join(root, "sources_ro")
	dlDir := filepath.Join(root, "downloads_rw")
	for _, d := range []string{dataDir, srcDir, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sample.txt"), []byte("v03-sample-data"), 0o644); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}

	dlBytes := []byte("v03-verified-download-content")
	dlSum := sha1.Sum(dlBytes)
	dlSHA1 := strings.ToUpper(hex.EncodeToString(dlSum[:]))
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "115Deck-E2E-UA" {
			http.Error(w, "invalid ua", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(dlBytes)
	}))
	defer cdnSrv.Close()

	fl, err := lock.Acquire(filepath.Join(dataDir, "115deck.lock"))
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	t.Cleanup(func() { _ = fl.Release() })

	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dataDir, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	database, err := db.Open(ctx, filepath.Join(dataDir, "115deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	bus := events.NewMemoryBus()
	authSvc := authweb.NewService(database, true)
	authStore := auth.NewStore(database, vault, dataDir)
	tm := auth.NewTokenManager(auth.TokenManagerConfig{Store: authStore, FileLock: fl, EventBus: bus})
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 100, Burst: 20, EventBus: bus})

	accMgr := accounts.NewManager(accounts.ManagerConfig{
		DB:           database,
		Vault:        vault,
		AuthStore:    authStore,
		TokenManager: tm,
		RiskGuard:    guard,
		EventBus:     bus,
		OpenAPIProviderFactory: func(accountID string) provider.CloudProvider {
			return &v03FullMockProvider{
				apiMockProvider: apiMockProvider{ch: provider.ChannelOpenAPI},
				cdnURL:          cdnSrv.URL,
				fileContent:     dlBytes,
				fileSHA1:        dlSHA1,
			}
		},
		CookieProviderFactory: func(accountID string) provider.CloudProvider {
			return &v03FullMockProvider{
				apiMockProvider: apiMockProvider{ch: provider.ChannelCookie},
				cdnURL:          cdnSrv.URL,
				fileContent:     dlBytes,
				fileSHA1:        dlSHA1,
			}
		},
	})

	reg := module.NewRegistry()
	notifyCtx, cancelNotify := context.WithCancel(context.Background())
	t.Cleanup(cancelNotify)
	notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: vault, EventBus: bus})
	notifySvc.Start(notifyCtx)
	_ = reg.Register(notify.NewModule(notifySvc))

	cpStore := transfer.NewSQLiteCheckpointStore(database)
	exec := syncmod.NewExecutor(syncmod.ExecutorConfig{DB: database, Accounts: accMgr, CheckpointStore: cpStore, EventBus: bus})
	sched := syncmod.NewScheduler(syncmod.SchedulerConfig{DB: database, Executor: exec, CheckpointStore: cpStore, EventBus: bus})
	if _, err := sched.Start(ctx); err != nil {
		t.Fatalf("sched.Start: %v", err)
	}
	t.Cleanup(func() { sched.Stop(context.Background()) })
	_ = reg.Register(syncmod.NewModule(sched))

	snapSvc := snapshot.NewService(snapshot.ServiceConfig{DB: database, Accounts: accMgr, EventBus: bus, ProgressThrottle: -1})
	cmpSvc := compare.NewService(compare.ServiceConfig{DB: database, EventBus: bus})
	namingSvc := naming.NewService(naming.ServiceConfig{DB: database, EventBus: bus})
	storageSvc := storage.NewService(storage.ServiceConfig{DB: database})
	insMod := insightsmod.NewModule(insightsmod.Config{
		DB:        database,
		Accounts:  accMgr,
		Snapshots: snapSvc,
		Compares:  cmpSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		EventBus:  bus,
	})
	if _, err := insMod.Start(ctx); err != nil {
		t.Fatalf("insMod.Start: %v", err)
	}
	t.Cleanup(func() { insMod.Stop(context.Background()) })
	_ = reg.Register(insMod)

	dlSvc := download.NewService(download.ServiceConfig{
		DB:          database,
		Accounts:    accMgr,
		EventBus:    bus,
		DownloadDir: dlDir,
		DataDir:     dataDir,
		CheckMountFunc: func(p string) syncmod.MountCheckResult {
			return syncmod.MountCheckResult{Path: p, MountPoint: p, Exists: true, IsDir: true, Status: "rw", ReadOnly: false}
		},
	})
	dlMod := downloadmod.NewModule(dlSvc)
	if _, err := dlMod.Start(ctx); err != nil {
		t.Fatalf("dlMod.Start: %v", err)
	}
	t.Cleanup(func() { dlMod.Stop(context.Background()) })
	_ = reg.Register(dlMod)

	offSvc := offline.NewService(offline.ServiceConfig{
		DB:           database,
		Accounts:     accMgr,
		EventBus:     bus,
		PollInterval: -1,
	})
	offMod := offlinemod.NewModule(offSvc)
	_ = reg.Register(offMod)

	cfg := config.Config{DataDir: dataDir, DownloadDir: dlDir, ListenAddr: ":8115", AllowInsecureHTTP: true}
	mcpSrv := mcp.NewServer(mcp.Dependencies{
		Config:    cfg,
		DB:        database,
		Lock:      fl,
		Registry:  reg,
		Accounts:  accMgr,
		Sync:      sched,
		Insights:  insMod.Patrol(),
		Snapshots: snapSvc,
		Compares:  cmpSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		Download:  dlSvc,
		Offline:   offSvc,
	})

	srv := server.New(server.Options{
		Config:               cfg,
		DB:                   database,
		Lock:                 fl,
		Auth:                 authSvc,
		Accounts:             accMgr,
		RiskGuard:            guard,
		Registry:             reg,
		Events:               bus,
		Download:             dlSvc,
		Offline:              offSvc,
		MCP:                  mcpSrv,
		StaticFS:             fstest.MapFS{"index.html": {Data: []byte("<html>v03</html>")}},
		SSEHeartbeatInterval: 80 * time.Millisecond,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. 匿名访问所有受保护端点（含 v0.3 新增路由）一律返回 401。
	for _, ep := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/capabilities"},
		{http.MethodGet, "/api/v1/api-keys"},
		{http.MethodPost, "/api/v1/api-keys"},
		{http.MethodPatch, "/api/v1/api-keys/demo"},
		{http.MethodPost, "/api/v1/mcp"},
		{http.MethodGet, "/api/v1/modules/download/summary"},
		{http.MethodGet, "/api/v1/modules/download/storage-status"},
		{http.MethodGet, "/api/v1/modules/download/tasks"},
		{http.MethodPost, "/api/v1/modules/download/tasks"},
		{http.MethodGet, "/api/v1/modules/offline/summary"},
		{http.MethodGet, "/api/v1/modules/offline/tasks"},
		{http.MethodPost, "/api/v1/modules/offline/tasks"},
	} {
		resp, raw := doAuthAPIReq(t, ep.method, ts.URL+ep.path, nil, "", nil)
		assertAPIErrorCode(t, "anon "+ep.method+" "+ep.path, resp, raw, http.StatusUnauthorized, "unauthorized")
	}

	// 2. 初始化管理员并创建 115 账号（带敏感 AppID）、同步任务与通知渠道。
	adminPass := "V03MatrixAdminPass!"
	resp, raw := doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/auth/setup", nil, "", map[string]string{
		"username": "admin",
		"password": adminPass,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup admin failed: %d %s", resp.StatusCode, string(raw))
	}
	adminCookie := resp.Cookies()[0]

	syntheticAppID := "778899112"
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts", adminCookie, "", map[string]any{
		"name":                  "V03 Matrix Account",
		"app_id":                syntheticAppID,
		"routing_mode":          "openapi_preferred",
		"allow_cookie_fallback": true,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create account failed: %d %s", resp.StatusCode, string(raw))
	}
	var accCreated struct {
		Account accounts.AccountView `json:"account"`
	}
	_ = json.Unmarshal(raw, &accCreated)
	accID := accCreated.Account.ID
	if accCreated.Account.AppID != syntheticAppID {
		t.Fatalf("expected Admin Session to see app_id=%q, got %q", syntheticAppID, accCreated.Account.AppID)
	}
	if _, err := tm.SaveInitialTokens(ctx, accID, syntheticAppID, &openapi.TokenResult{
		AccessToken:  "at-v03-secret",
		RefreshToken: "rt-v03-secret",
		ExpiresIn:    3600,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}
	if _, err := accMgr.RefreshRouter(ctx, accID); err != nil {
		t.Fatalf("RefreshRouter: %v", err)
	}

	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/sync/jobs", adminCookie, "", map[string]any{
		"account_id":      accID,
		"name":            "V03 Sync Job",
		"local_root":      srcDir,
		"remote_cid":      "0",
		"conflict_policy": "skip_and_record",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create sync job failed: %d %s", resp.StatusCode, string(raw))
	}
	var jobCreated struct {
		Job syncmod.JobView `json:"job"`
	}
	_ = json.Unmarshal(raw, &jobCreated)
	jobID := jobCreated.Job.ID

	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer whSrv.Close()

	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/notify/channels", adminCookie, "", map[string]any{
		"name":         "V03 Notify",
		"channel_type": "webhook",
		"webhook_url":  whSrv.URL + "/hook/v03-secret-token",
		"secret":       "v03-notify-hmac-secret",
		"events":       []string{"download_task", "offline_task"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create notify channel failed: %d %s", resp.StatusCode, string(raw))
	}
	var chCreated struct {
		Channel notify.ChannelView `json:"channel"`
	}
	_ = json.Unmarshal(raw, &chCreated)
	chID := chCreated.Channel.ID

	// 3. API Key 管理接口生命周期测试（Admin Session）：非法 scope 拒绝、创建 read/operate、吊销即刻失效、删除。
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/api-keys", adminCookie, "", map[string]any{
		"name":   "Bad Scope Key",
		"scopes": []string{"admin"},
	})
	assertAPIErrorCode(t, "create invalid scope key", resp, raw, http.StatusBadRequest, "invalid_input")

	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/api-keys", adminCookie, "", map[string]any{
		"name":            "ReadOnly Key",
		"expires_in_days": 30,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create read api key failed: %d %s", resp.StatusCode, string(raw))
	}
	var readKeyCreated struct {
		APIKey    authweb.APIKeyView `json:"api_key"`
		SecretKey string             `json:"secret_key"`
	}
	_ = json.Unmarshal(raw, &readKeyCreated)
	readKey := readKeyCreated.SecretKey
	if !strings.HasPrefix(readKey, authweb.APIKeyPrefix) || len(readKeyCreated.APIKey.Scopes) != 1 || readKeyCreated.APIKey.Scopes[0] != authweb.ScopeRead {
		t.Fatalf("unexpected read api key response: %+v", readKeyCreated)
	}

	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/api-keys", adminCookie, "", map[string]any{
		"name":   "Operate Key",
		"scopes": []string{"operate"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create operate api key failed: %d %s", resp.StatusCode, string(raw))
	}
	var opKeyCreated struct {
		APIKey    authweb.APIKeyView `json:"api_key"`
		SecretKey string             `json:"secret_key"`
	}
	_ = json.Unmarshal(raw, &opKeyCreated)
	operateKey := opKeyCreated.SecretKey
	if len(opKeyCreated.APIKey.Scopes) != 2 {
		t.Fatalf("expected normalized [read, operate] scopes, got %+v", opKeyCreated.APIKey.Scopes)
	}

	// 临时 Key 测试吊销即刻返回 401 与永久删除。
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/api-keys", adminCookie, "", map[string]any{
		"name": "Temp Revoke Key",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create temp key failed: %d %s", resp.StatusCode, string(raw))
	}
	var tempKeyCreated struct {
		APIKey    authweb.APIKeyView `json:"api_key"`
		SecretKey string             `json:"secret_key"`
	}
	_ = json.Unmarshal(raw, &tempKeyCreated)

	keyURL := ts.URL + "/api/v1/api-keys/" + tempKeyCreated.APIKey.ID
	change := map[string]any{"scopes": []string{"operate"}}
	resp, raw = doAuthAPIReq(t, http.MethodPatch, keyURL, adminCookie, tempKeyCreated.SecretKey, change)
	assertAPIErrorCode(t, "bearer cannot edit even with session", resp, raw, http.StatusForbidden, "admin_session_required")
	resp, raw = doAuthAPIReq(t, http.MethodPatch, keyURL, adminCookie, "", map[string]any{"scopes": []string{"read"}, "name": "changed"})
	assertAPIErrorCode(t, "reject unrelated fields", resp, raw, http.StatusBadRequest, "bad_request")
	resp, raw = doAuthAPIReq(t, http.MethodPatch, keyURL, adminCookie, "", map[string]any{})
	assertAPIErrorCode(t, "require explicit scopes", resp, raw, http.StatusBadRequest, "invalid_input")
	resp, raw = doAuthAPIReq(t, http.MethodPatch, keyURL, adminCookie, "", change)
	var updated struct {
		APIKey authweb.APIKeyView `json:"api_key"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &updated) != nil || updated.APIKey.ID != tempKeyCreated.APIKey.ID ||
		!reflect.DeepEqual(updated.APIKey.Scopes, []authweb.Scope{authweb.ScopeRead, authweb.ScopeOperate}) ||
		strings.Contains(string(raw), "secret_key") || strings.Contains(string(raw), "key_hash") || strings.Contains(string(raw), tempKeyCreated.SecretKey) {
		t.Fatalf("unexpected permission update response (status %d)", resp.StatusCode)
	}
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/api-keys/"+tempKeyCreated.APIKey.ID+"/revoke", adminCookie, "", nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), `"active":true`) {
		t.Fatalf("revoke api key failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAuthAPIReq(t, http.MethodGet, ts.URL+"/api/v1/capabilities", nil, tempKeyCreated.SecretKey, nil)
	assertAPIErrorCode(t, "revoked api key must be 401", resp, raw, http.StatusUnauthorized, "unauthorized")
	resp, raw = doAuthAPIReq(t, http.MethodPatch, keyURL, adminCookie, "", change)
	assertAPIErrorCode(t, "reject revoked key changes", resp, raw, http.StatusConflict, "api_key_inactive")

	// Bearer 零回退原则：即使同时附带有效 Admin Session Cookie，失效 Bearer 也绝不回退至 Cookie。
	resp, raw = doAuthAPIReq(t, http.MethodGet, ts.URL+"/api/v1/capabilities", adminCookie, tempKeyCreated.SecretKey, nil)
	assertAPIErrorCode(t, "invalid bearer must not fall back to session cookie", resp, raw, http.StatusUnauthorized, "unauthorized")

	resp, raw = doAuthAPIReq(t, http.MethodDelete, ts.URL+"/api/v1/api-keys/"+tempKeyCreated.APIKey.ID, adminCookie, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete api key failed: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/api-keys/"+tempKeyCreated.APIKey.ID+"/revoke", adminCookie, "", nil)
	assertAPIErrorCode(t, "revoke deleted key should 404", resp, raw, http.StatusNotFound, "not_found")
	resp, raw = doAuthAPIReq(t, http.MethodPatch, keyURL, adminCookie, "", change)
	assertAPIErrorCode(t, "update deleted key should 404", resp, raw, http.StatusNotFound, "not_found")

	// GET /api/v1/api-keys 仅返回元数据，严禁包含明文密钥或 key_hash。
	resp, raw = doAuthAPIReq(t, http.MethodGet, ts.URL+"/api/v1/api-keys", adminCookie, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list api keys failed: %d %s", resp.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), readKey) || strings.Contains(string(raw), operateKey) || strings.Contains(string(raw), "key_hash") {
		t.Fatalf("list api keys leaked secret or key_hash: %s", string(raw))
	}

	// 4. 验证 /api/v1/capabilities 返回 5 个模块、6 项能力、auth 上下文与 download_storage。
	for _, tc := range []struct {
		label     string
		cookie    *http.Cookie
		bearer    string
		wantKind  string
		wantAdmin bool
		wantLen   int
	}{
		{"admin session", adminCookie, "", "session", true, 2},
		{"read key", nil, readKey, "api_key", false, 1},
		{"operate key", nil, operateKey, "api_key", false, 2},
	} {
		resp, raw := doAuthAPIReq(t, http.MethodGet, ts.URL+"/api/v1/capabilities", tc.cookie, tc.bearer, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s capabilities failed: %d %s", tc.label, resp.StatusCode, string(raw))
		}
		var capResp struct {
			Modules      []module.ModuleMeta `json:"modules"`
			Capabilities []string            `json:"capabilities"`
			Auth         struct {
				Kind    string   `json:"kind"`
				Scopes  []string `json:"scopes"`
				IsAdmin bool     `json:"is_admin"`
			} `json:"auth"`
			DownloadStorage download.StorageStatus `json:"download_storage"`
		}
		if err := json.Unmarshal(raw, &capResp); err != nil {
			t.Fatalf("unmarshal capabilities: %v", err)
		}
		if len(capResp.Modules) != 5 || len(capResp.Capabilities) != 6 {
			t.Fatalf("%s unexpected modules/caps: %+v", tc.label, capResp)
		}
		if capResp.Auth.Kind != tc.wantKind || capResp.Auth.IsAdmin != tc.wantAdmin || len(capResp.Auth.Scopes) != tc.wantLen {
			t.Fatalf("%s unexpected auth block: %+v", tc.label, capResp.Auth)
		}
		if !capResp.DownloadStorage.Configured || !capResp.DownloadStorage.Enabled || !capResp.DownloadStorage.Isolated {
			t.Fatalf("%s unexpected download_storage: %+v", tc.label, capResp.DownloadStorage)
		}
		if strings.Contains(string(raw), dlDir) {
			t.Fatalf("%s capabilities leaked host downloadDir", tc.label)
		}
	}

	// 5. 验证 read Key 权限矩阵：全部只读端点 200（且 accounts 擦除 app_id），全部写操作 403 insufficient_scope，全部高敏管理 403 admin_session_required。
	readOnlyGETPaths := []string{
		"/api/v1/capabilities",
		"/api/v1/settings",
		"/api/v1/diagnostics/export",
		"/api/v1/accounts",
		"/api/v1/accounts/" + accID,
		"/api/v1/accounts/" + accID + "/dirs",
		"/api/v1/modules/notify/channels",
		"/api/v1/modules/notify/channels/" + chID,
		"/api/v1/modules/sync/summary",
		"/api/v1/modules/sync/exclude-defaults",
		"/api/v1/modules/sync/jobs",
		"/api/v1/modules/sync/jobs/" + jobID,
		"/api/v1/modules/sync/runs",
		"/api/v1/modules/sync/files",
		"/api/v1/modules/sync/issues",
		"/api/v1/modules/insights/summary",
		"/api/v1/modules/insights/snapshots",
		"/api/v1/modules/insights/compares",
		"/api/v1/modules/insights/naming/audits",
		"/api/v1/modules/insights/storage/overview?account_id=" + accID,
		"/api/v1/modules/insights/patrols",
		"/api/v1/modules/insights/patrols/runs",
		"/api/v1/modules/download/summary",
		"/api/v1/modules/download/storage-status",
		"/api/v1/modules/download/tasks",
		"/api/v1/modules/offline/summary",
		"/api/v1/modules/offline/quota?account_id=" + accID,
		"/api/v1/modules/offline/tasks",
		"/api/v1/modules/offline/remote-tasks?account_id=" + accID,
	}
	for _, p := range readOnlyGETPaths {
		resp, raw := doAuthAPIReq(t, http.MethodGet, ts.URL+p, nil, readKey, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("read key GET %s expected 200, got %d: %s", p, resp.StatusCode, string(raw))
		}
		if strings.HasPrefix(p, "/api/v1/accounts") && strings.Contains(string(raw), syntheticAppID) {
			t.Fatalf("read key GET %s MUST strip app_id, leaked %q in: %s", p, syntheticAppID, string(raw))
		}
	}

	// 验证 read Key 可以建立 SSE 连接接收 connected 握手。
	sseReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+readKey)
	sseCtx, cancelSSE := context.WithTimeout(ctx, 2*time.Second)
	defer cancelSSE()
	sseResp, err := http.DefaultClient.Do(sseReq.WithContext(sseCtx))
	if err != nil {
		t.Fatalf("read key SSE failed: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("read key SSE expected 200, got %d", sseResp.StatusCode)
	}
	sseLine, _ := bufio.NewReader(sseResp.Body).ReadString('\n')
	_ = sseResp.Body.Close()
	if !strings.Contains(sseLine, "event: connected") {
		t.Fatalf("expected SSE connected handshake, got %q", sseLine)
	}

	// 验证 Admin Session 访问 /api/v1/accounts 与 /api/v1/accounts/{id} 仍可看到 app_id。
	resp, raw = doAuthAPIReq(t, http.MethodGet, ts.URL+"/api/v1/accounts/"+accID, adminCookie, "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), syntheticAppID) {
		t.Fatalf("admin session GET /accounts/{id} should include app_id: %d %s", resp.StatusCode, string(raw))
	}

	// operate 端点：read Key 一律 403 insufficient_scope。
	operateEndpoints := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/accounts/" + accID + "/probe", nil},
		{http.MethodPost, "/api/v1/modules/sync/probe-source", map[string]string{"path": srcDir}},
		{http.MethodPost, "/api/v1/modules/sync/jobs", map[string]any{"account_id": accID, "name": "x", "local_root": srcDir}},
		{http.MethodPut, "/api/v1/modules/sync/jobs/" + jobID, map[string]any{"name": "x"}},
		{http.MethodPatch, "/api/v1/modules/sync/jobs/" + jobID, map[string]any{"name": "x"}},
		{http.MethodDelete, "/api/v1/modules/sync/jobs/" + jobID, nil},
		{http.MethodPost, "/api/v1/modules/sync/jobs/" + jobID + "/run", nil},
		{http.MethodPost, "/api/v1/modules/sync/jobs/" + jobID + "/pause", nil},
		{http.MethodPost, "/api/v1/modules/sync/jobs/" + jobID + "/cancel", nil},
		{http.MethodPost, "/api/v1/modules/sync/issues/nonexistent/acknowledge", nil},
		{http.MethodPost, "/api/v1/modules/insights/snapshots", map[string]any{"account_id": accID}},
		{http.MethodPost, "/api/v1/modules/insights/compares", map[string]any{"account_id": accID, "sync_job_id": jobID}},
		{http.MethodPost, "/api/v1/modules/insights/naming/audits", map[string]any{"source_type": "local", "account_id": accID, "sync_job_id": jobID}},
		{http.MethodPost, "/api/v1/modules/insights/patrols", map[string]any{"account_id": accID, "name": "p", "schedule_cron": "0 3 * * 1"}},
		{http.MethodPost, "/api/v1/modules/download/tasks", map[string]any{"account_id": accID, "source_type": "file", "pick_code": "pc-1", "file_name": "notes.txt"}},
		{http.MethodPost, "/api/v1/modules/offline/tasks", map[string]any{"account_id": accID, "url": "https://files.example.com/a.bin"}},
		{http.MethodPost, "/api/v1/modules/offline/sync-remote", map[string]any{"account_id": accID}},
		{http.MethodDelete, "/api/v1/modules/offline/tasks/nonexistent", nil},
	}
	for _, ep := range operateEndpoints {
		resp, raw := doAuthAPIReq(t, ep.method, ts.URL+ep.path, nil, readKey, ep.body)
		assertAPIErrorCode(t, "read key "+ep.method+" "+ep.path, resp, raw, http.StatusForbidden, "insufficient_scope")
	}

	// 高敏管理独占端点：read Key 与 operate Key 一律 403 admin_session_required！
	adminOnlyEndpoints := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/auth/me", nil},
		{http.MethodPost, "/api/v1/auth/logout", nil},
		{http.MethodGet, "/api/v1/api-keys", nil},
		{http.MethodPost, "/api/v1/api-keys", map[string]any{"name": "hijack"}},
		{http.MethodPatch, "/api/v1/api-keys/" + readKeyCreated.APIKey.ID, change},
		{http.MethodPost, "/api/v1/api-keys/" + readKeyCreated.APIKey.ID + "/revoke", nil},
		{http.MethodDelete, "/api/v1/api-keys/" + readKeyCreated.APIKey.ID, nil},
		{http.MethodPut, "/api/v1/settings", map[string]any{"theme": "dark"}},
		{http.MethodPatch, "/api/v1/settings", map[string]any{"theme": "dark"}},
		{http.MethodPost, "/api/v1/settings/password", map[string]any{"current_password": adminPass, "new_password": "NewPassword999!"}},
		{http.MethodPost, "/api/v1/accounts", map[string]any{"name": "hijack"}},
		{http.MethodPut, "/api/v1/accounts/" + accID, map[string]any{"name": "hijack"}},
		{http.MethodPatch, "/api/v1/accounts/" + accID, map[string]any{"name": "hijack"}},
		{http.MethodDelete, "/api/v1/accounts/" + accID, nil},
		{http.MethodPut, "/api/v1/accounts/" + accID + "/routing", map[string]any{"routing_mode": "cookie_only"}},
		{http.MethodPost, "/api/v1/accounts/" + accID + "/openapi/qr/start", map[string]any{}},
		{http.MethodGet, "/api/v1/accounts/" + accID + "/openapi/qr/status?session_id=s1", nil},
		{http.MethodDelete, "/api/v1/accounts/" + accID + "/openapi/qr?session_id=s1", nil},
		{http.MethodPost, "/api/v1/accounts/" + accID + "/cookie/qr/start", map[string]any{}},
		{http.MethodGet, "/api/v1/accounts/" + accID + "/cookie/qr/status?session_id=s1", nil},
		{http.MethodPost, "/api/v1/accounts/" + accID + "/cookie/import", map[string]any{"cookie": "UID=1_A1_1; CID=2; SEID=3"}},
		{http.MethodPost, "/api/v1/accounts/" + accID + "/resume-risk", nil},
		{http.MethodPost, "/api/v1/modules/notify/channels", map[string]any{"name": "x", "channel_type": "webhook", "webhook_url": "https://example.com/hook"}},
		{http.MethodPut, "/api/v1/modules/notify/channels/" + chID, map[string]any{"name": "x"}},
		{http.MethodPatch, "/api/v1/modules/notify/channels/" + chID, map[string]any{"name": "x"}},
		{http.MethodDelete, "/api/v1/modules/notify/channels/" + chID, nil},
		{http.MethodPost, "/api/v1/modules/notify/channels/" + chID + "/test", nil},
	}
	for _, ep := range adminOnlyEndpoints {
		for _, keyTC := range []struct {
			label string
			key   string
		}{
			{"read key", readKey},
			{"operate key", operateKey},
		} {
			resp, raw := doAuthAPIReq(t, ep.method, ts.URL+ep.path, nil, keyTC.key, ep.body)
			assertAPIErrorCode(t, keyTC.label+" "+ep.method+" "+ep.path, resp, raw, http.StatusForbidden, "admin_session_required")
		}
	}

	// 6. 验证 operate Key 读写全通，且 accounts / probe 响应同样擦除 app_id。
	resp, raw = doAuthAPIReq(t, http.MethodGet, ts.URL+"/api/v1/accounts", nil, operateKey, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), syntheticAppID) {
		t.Fatalf("operate key GET /accounts failed or leaked app_id: %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/accounts/"+accID+"/probe", nil, operateKey, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), syntheticAppID) {
		t.Fatalf("operate key POST /accounts/{id}/probe failed or leaked app_id: %d %s", resp.StatusCode, string(raw))
	}

	// operate Key 下载隔离校验：拒绝 /sources，接受合规子目录。
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/download/tasks", nil, operateKey, map[string]any{
		"account_id":  accID,
		"source_type": "file",
		"pick_code":   "pc-notes",
		"file_name":   "notes.txt",
		"dest_subdir": "/sources/bad",
	})
	assertAPIErrorCode(t, "operate key download /sources rejection", resp, raw, http.StatusBadRequest, "path_isolation_violation")

	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/download/tasks", nil, operateKey, map[string]any{
		"account_id":    accID,
		"source_type":   "file",
		"pick_code":     "pc-notes",
		"file_name":     "notes.txt",
		"expected_size": len(dlBytes),
		"expected_sha1": dlSHA1,
		"dest_subdir":   "e2e_ok",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("operate key create download task failed: %d %s", resp.StatusCode, string(raw))
	}

	// operate Key 提交离线下载任务 + 手动对账同步 + 仅删本地记录。
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/offline/tasks", nil, operateKey, map[string]any{
		"account_id": accID,
		"url":        "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01&tr=https://tracker.example.com/a?passkey=raw_passkey_do_not_leak",
		"target_cid": "0",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("operate key submit offline task failed: %d %s", resp.StatusCode, string(raw))
	}
	var offSubmitted offline.SubmitResult
	_ = json.Unmarshal(raw, &offSubmitted)
	if len(offSubmitted.Tasks) != 1 || strings.Contains(string(raw), "raw_passkey_do_not_leak") {
		t.Fatalf("unexpected offline submit response: %s", string(raw))
	}
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/modules/offline/sync-remote", nil, operateKey, map[string]any{"account_id": accID})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operate key offline sync-remote failed: %d %s", resp.StatusCode, string(raw))
	}

	// 7. 验证 Streamable HTTP POST /api/v1/mcp 最小权限双检。
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/mcp", nil, readKey, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 for MCP notification, got %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/mcp", nil, readKey, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read key MCP tools/list failed: %d %s", resp.StatusCode, string(raw))
	}
	var mcpListResp struct {
		Result mcp.ToolsListResult `json:"result"`
	}
	_ = json.Unmarshal(raw, &mcpListResp)
	if len(mcpListResp.Result.Tools) != 11 {
		t.Fatalf("expected 11 read tools via HTTP MCP for read key, got %d", len(mcpListResp.Result.Tools))
	}

	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/mcp", nil, readKey, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "deck_submit_offline_task", "arguments": map[string]any{"account_id": accID, "url": "https://example.com/a.bin"}},
	})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "insufficient_scope") {
		t.Fatalf("read key calling operate MCP tool must be denied with insufficient_scope, got %d %s", resp.StatusCode, string(raw))
	}

	resp, raw = doAuthAPIReq(t, http.MethodPost, ts.URL+"/api/v1/mcp", nil, operateKey, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/list",
	})
	var mcpOpListResp struct {
		Result mcp.ToolsListResult `json:"result"`
	}
	_ = json.Unmarshal(raw, &mcpOpListResp)
	if len(mcpOpListResp.Result.Tools) != 17 {
		t.Fatalf("expected 17 tools via HTTP MCP for operate key, got %d", len(mcpOpListResp.Result.Tools))
	}

	// 8. 验证脱敏诊断导出包含 download、offline 与 api_keys 摘要且零敏感泄露（含 key_hash / 明文 Key / DownloadDir / 原始离线 URL）。
	var storedHashes []string
	if rows, err := database.QueryContext(ctx, `SELECT key_hash FROM api_keys`); err == nil {
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err == nil && h != "" {
				storedHashes = append(storedHashes, h)
			}
		}
		_ = rows.Close()
	}

	resp, raw = doAuthAPIReq(t, http.MethodGet, ts.URL+"/api/v1/diagnostics/export", nil, readKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostics export failed: %d %s", resp.StatusCode, string(raw))
	}
	diagText := string(raw)
	var diag map[string]any
	if err := json.Unmarshal(raw, &diag); err != nil {
		t.Fatalf("unmarshal diagnostics: %v", err)
	}
	if _, ok := diag["download"].(map[string]any); !ok {
		t.Fatalf("diagnostics missing download section: %s", diagText)
	}
	if _, ok := diag["offline"].(map[string]any); !ok {
		t.Fatalf("diagnostics missing offline section: %s", diagText)
	}
	apiKeysDiag, ok := diag["api_keys"].(map[string]any)
	if !ok || int(apiKeysDiag["total"].(float64)) != 2 || int(apiKeysDiag["active"].(float64)) != 2 {
		t.Fatalf("unexpected diagnostics api_keys section: %+v", diag["api_keys"])
	}

	forbiddenInDiag := append([]string{
		dlDir,
		srcDir,
		dataDir,
		syntheticAppID,
		adminPass,
		readKey,
		operateKey,
		"signed_cdn_secret_xyz",
		"raw_passkey_do_not_leak",
		"remote_offline_secret",
		"v03-notify-hmac-secret",
		"v03-secret-token",
		"at-v03-secret",
		"rt-v03-secret",
	}, storedHashes...)
	for _, secret := range forbiddenInDiag {
		if secret != "" && strings.Contains(diagText, secret) {
			t.Fatalf("diagnostics export leaked sensitive value %q!", secret)
		}
	}

	// 最后清理本地离线记录，验证返回 local_only: true。
	resp, raw = doAuthAPIReq(t, http.MethodDelete, ts.URL+"/api/v1/modules/offline/tasks/"+offSubmitted.Tasks[0].ID, nil, operateKey, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"local_only":true`) {
		t.Fatalf("operate key delete local offline task failed: %d %s", resp.StatusCode, string(raw))
	}
}

func TestFileOpsREST(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			env := fileopstest.New(t, enabled)
			base := env.URL + "/api/v1"
			resp, raw := doAuthAPIReq(t, "POST", base+"/auth/setup", nil, "", map[string]string{"username": "admin", "password": "SampleSetupPass!"})
			if resp.StatusCode != 201 {
				t.Fatal(string(raw))
			}
			admin := resp.Cookies()[0]
			// 一律同时传入有效管理员会话，确保 Bearer 永不回退。
			call := func(key, method, path string, body any, status int, code string, out any) []byte {
				t.Helper()
				resp, data := doAuthAPIReq(t, method, base+path, admin, key, body)
				if code != "" {
					assertAPIErrorCode(t, path, resp, data, status, code)
				} else if resp.StatusCode != status {
					t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, data)
				}
				if out != nil {
					if err := json.Unmarshal(data, out); err != nil {
						t.Fatal(err)
					}
				}
				return data
			}
			issue := func(scope string, roots ...string) string {
				t.Helper()
				in := authweb.CreateAPIKeyInput{Name: scope, Scopes: []authweb.Scope{authweb.Scope(scope)}}
				if len(roots) > 0 {
					in.FileOpsGrant = &authweb.FileOpsGrant{AccountID: "demo", AllowedRootCIDs: roots}
				}
				var res struct {
					View authweb.APIKeyView `json:"api_key"`
					Key  string             `json:"secret_key"`
				}
				call("", "POST", "/api-keys", in, 201, "", &res)
				if res.Key == "" || !reflect.DeepEqual(in.FileOpsGrant, res.View.FileOpsGrant) {
					t.Fatal("授权绑定错误")
				}
				return res.Key
			}
			read, operate := issue("read"), issue("operate")
			org, rec := issue("cloud_organize", "10"), issue("cloud_recycle", "10")
			narrow := issue("cloud_organize", "11")
			both := map[string]any{"name": "demo", "scopes": []string{"cloud_organize", "cloud_recycle"}}
			call("", "POST", "/api-keys", both, 400, "invalid_input", nil)
			both["fileops_grant"] = map[string]any{"account_id": "demo", "allowed_root_cids": []string{"0"}}
			var combined struct {
				Key string `json:"secret_key"`
			}
			call("", "POST", "/api-keys", both, 201, "", &combined)
			if combined.Key == "" {
				t.Fatal("未签发双权限密钥")
			}
			const root = "/modules/fileops"
			const plans = root + "/plans"
			const policy = root + "/policies/demo"
			const inspect = "/accounts/demo/files/21"
			writes := []string{"", "/p/execute", "/p/cancel", "/p/retry-failed", "/p/recycle-receipt", "/p/items/i/revert"}
			var caps struct {
				Enabled  *bool                        `json:"fileops_enabled"`
				Accounts []accounts.CapabilitySummary `json:"accounts"`
			}
			call(read, "GET", "/capabilities", nil, 200, "", &caps)
			if caps.Enabled == nil || *caps.Enabled != enabled || len(caps.Accounts) != 2 || !caps.Accounts[0].Capabilities.FileInfo {
				t.Fatalf("能力摘要错误 %+v", caps)
			}
			var catalog struct {
				Result mcp.ToolsListResult `json:"result"`
			}
			call("", "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, 200, "", &catalog)
			wantCount := 19
			if enabled {
				wantCount = 25
			}
			if len(catalog.Result.Tools) != wantCount {
				t.Fatalf("管理员工具数 %d", len(catalog.Result.Tools))
			}
			for _, key := range []string{read, operate, org, rec, combined.Key} {
				call(key, "PUT", policy, nil, 403, "admin_session_required", nil)
				call(key, "GET", policy, nil, 200, "", nil)
				call(key, "GET", plans, nil, 200, "", nil)
				call(key, "GET", plans+"/unknown", nil, 404, "not_found", nil)
				call(key, "GET", plans+"/unknown/items", nil, 404, "not_found", nil)
			}
			for _, key := range []string{read, operate} {
				for _, suffix := range writes {
					call(key, "POST", plans+suffix, nil, 403, "insufficient_scope", nil)
				}
			}
			call(org, "POST", plans+"/p/recycle-receipt", nil, 403, "insufficient_scope", nil)
			call(org, "POST", plans+"/p/items/i/revert", nil, 403, "insufficient_scope", nil)
			var info fileops.Inspection
			call(read, "GET", inspect, nil, 200, "", &info)
			if info.FileID != "21" || info.ParentCID != "11" || len(info.Ancestors) != 3 || info.ChecksumAvailable || len(info.AllowedOperations) != 0 || info.ChannelUsed != provider.ChannelOpenAPI {
				t.Fatalf("只读详情错误 %+v", info)
			}
			var dirs fileopsapi.Directory
			call(read, "GET", "/accounts/demo/dirs?cid=11", nil, 200, "", &dirs)
			if dirs.Total != 3 || !dirs.Capabilities.RecycleRevert || dirs.ChannelUsed != dirs.Capabilities.Channel {
				t.Fatalf("列目录能力错误 %+v", dirs)
			}
			if !enabled {
				call("", "PUT", policy, nil, 409, "fileops_disabled", nil)
				for _, key := range []string{"", org, rec, combined.Key} {
					for _, suffix := range writes {
						if key == org && (strings.HasSuffix(suffix, "/revert") || suffix == "/p/recycle-receipt") {
							continue
						}
						call(key, "POST", plans+suffix, nil, 409, "fileops_disabled", nil)
					}
				}
				if env.Writes() != 0 || info.UnavailableReasons["move"] != "fileops_disabled" {
					t.Fatal("未启用时发生写入或能力判断错误")
				}
				return
			}

			cfg := fileops.Policy{Enabled: true, AllowedRootCIDs: []string{"10"}, AllowedActions: []string{"mkdir", "rename", "move", "move_and_rename"}, AllowRecycle: true}
			call("", "PUT", policy, cfg, 200, "", nil)
			call("", "PUT", root+"/policies/other", cfg, 200, "", nil)
			for key, want := range map[string][]string{org: {"rename", "move", "move_and_rename"}, rec: {"recycle"}, "": {"rename", "move", "move_and_rename", "recycle"}} {
				call(key, "GET", inspect, nil, 200, "", &info)
				if !slices.Equal(info.AllowedOperations, want) {
					t.Fatalf("可用动作 %v，预期 %v", info.AllowedOperations, want)
				}
			}
			organize := fileops.CreatePlanRequest{AccountID: "demo", Items: []fileops.ItemInput{
				{Action: "mkdir", TargetParentCID: "10", TargetName: "archive"},
				{Action: "rename", FileID: "21", TargetName: "episode.mkv"},
				{Action: "move", FileID: "22", TargetParentCID: "12"},
			}}
			recycle := fileops.CreatePlanRequest{AccountID: "demo", Items: []fileops.ItemInput{{Action: "recycle", FileID: "21"}}}
			call(org, "POST", plans, recycle, 403, "insufficient_scope", nil)
			for _, i := range organize.Items {
				call(rec, "POST", plans, fileops.CreatePlanRequest{AccountID: "demo", Items: []fileops.ItemInput{i}}, 403, "insufficient_scope", nil)
			}
			call(org, "POST", plans, fileops.CreatePlanRequest{AccountID: "other", Items: organize.Items}, 403, "out_of_authorized_scope", nil)
			call(narrow, "POST", plans, fileops.CreatePlanRequest{AccountID: "demo", Items: organize.Items[2:]}, 403, "out_of_authorized_scope", nil)
			call(combined.Key, "POST", plans, fileops.CreatePlanRequest{AccountID: "demo", Items: []fileops.ItemInput{{Action: "move", FileID: "23", TargetParentCID: "12"}}}, 403, "out_of_authorized_scope", nil)
			for _, invalid := range []fileops.ItemInput{
				{Action: "move", FileID: "21", TargetRootCID: "10", TargetParentCID: "12"},
				{Action: "rename", FileID: "21", TargetRelPath: "episode.mkv", TargetName: "episode.mkv"},
				{Action: "rename", FileID: "0", TargetName: "episode.mkv"},
			} {
				call(org, "POST", plans, fileops.CreatePlanRequest{AccountID: "demo", Items: []fileops.ItemInput{invalid}}, 400, "invalid_input", nil)
			}

			var plan fileops.Plan
			call(org, "POST", plans, organize, 201, "", &plan)
			if env.Writes() != 0 || plan.PlanDigest == "" || len(plan.Items) != 3 || len(plan.PlannedMkdirs) != 1 {
				t.Fatalf("预览失败 %+v", plan)
			}
			path := plans + "/" + plan.ID
			confirm := fileops.ExecuteRequest{PlanDigest: plan.PlanDigest, IdempotencyKey: "example-first"}
			call(rec, "POST", path+"/execute", confirm, 403, "insufficient_scope", nil)
			call(rec, "POST", path+"/cancel", nil, 403, "insufficient_scope", nil)
			env.FailNextRename()
			call(org, "POST", path+"/execute", confirm, 202, "", nil)
			wait := func() {
				t.Helper()
				waitStatus(t, 5*time.Second, func() bool {
					call(read, "GET", path, nil, 200, "", &plan)
					return plan.Status != "running"
				})
			}
			wait()
			var failed fileops.Page[fileops.Item]
			call(read, "GET", path+"/items?status=failed", nil, 200, "", &failed)
			if failed.Total != 1 || failed.Items[0].Action != "rename" || plan.SucceededCount != 2 {
				t.Fatalf("部分失败结果错误 %+v", plan)
			}
			call(rec, "POST", path+"/retry-failed", nil, 403, "insufficient_scope", nil)
			call(org, "POST", path+"/retry-failed", nil, 202, "", nil)
			wait()
			if plan.SucceededCount != 3 || env.Writes() != 4 {
				t.Fatalf("失败重试结果错误 %+v", plan)
			}
			call(rec, "POST", plans, recycle, 201, "", &plan)
			path = plans + "/" + plan.ID
			call(rec, "POST", path+"/recycle-receipt", map[string]string{"mode": "apply", "rid": "71"}, 400, "invalid_input", nil)
			call(rec, "POST", path+"/recycle-receipt", map[string]string{"mode": "apply"}, 409, "invalid_plan_state", nil)
			confirm = fileops.ExecuteRequest{PlanDigest: plan.PlanDigest, IdempotencyKey: "example-second"}
			call(rec, "POST", path+"/execute", confirm, 409, "recycle_confirmation_required", nil)
			confirm.ConfirmRecycle, confirm.ExpectedRecycleCount = true, 1
			call(org, "POST", path+"/execute", confirm, 403, "insufficient_scope", nil)
			call(rec, "POST", path+"/execute", confirm, 202, "", nil)
			wait()
			if len(plan.Items) != 1 || plan.Items[0].RecycleItemID == "" || plan.Items[0].RecoveryHint == nil {
				t.Fatalf("未获取回收凭据 %+v", plan)
			}
			revert := path + "/items/" + plan.Items[0].ID + "/revert"
			call(org, "POST", revert, nil, 403, "insufficient_scope", nil)
			call(issue("cloud_recycle", "12"), "POST", revert, nil, 403, "out_of_authorized_scope", nil)
			var item fileops.Item
			call(rec, "POST", revert, nil, 200, "", &item)
			if item.Status != "reverted" || env.Writes() != 6 {
				t.Fatalf("还原失败 %+v", item)
			}
			var diag struct {
				Ops struct {
					Enabled bool           `json:"enabled"`
					Plans   int            `json:"total_plans"`
					Counts  fileops.Counts `json:"summary"`
				} `json:"fileops"`
			}
			data := call(read, "GET", "/diagnostics/export", nil, 200, "", &diag)
			if !diag.Ops.Enabled || diag.Ops.Plans != 2 || diag.Ops.Counts.RevertedCount != 1 {
				t.Fatalf("诊断统计错误 %+v", diag)
			}
			for _, secret := range []string{org, rec, "demo-cut.mkv", "episode.mkv", "demo.srt", plan.PlanDigest, "example-second", "sample-hidden"} {
				if bytes.Contains(data, []byte(secret)) {
					t.Fatal("诊断泄露明细")
				}
			}
		})
	}
}

func TestInspectWithoutFileOpsModule(t *testing.T) {
	env := fileopstest.New(t, false)
	srv := server.New(server.Options{Accounts: env.Accounts, Auth: env.Auth})
	_, key, err := env.Auth.CreateAPIKey(t.Context(), authweb.CreateAPIKeyInput{Name: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v1/accounts/demo/files/21", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var info fileops.Inspection
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &info) != nil || info.FileID != "21" || len(info.AllowedOperations) != 0 || info.UnavailableReasons["rename"] != "fileops_disabled" {
		t.Fatalf("只读回退错误 %d %s", w.Code, w.Body)
	}
}
