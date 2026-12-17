package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/module"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/server"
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
	notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: vault, EventBus: bus})
	_ = reg.Register(notify.NewModule(notifySvc))

	cpStore := transfer.NewSQLiteCheckpointStore(database)
	exec := syncmod.NewExecutor(syncmod.ExecutorConfig{DB: database, Accounts: accMgr, CheckpointStore: cpStore, EventBus: bus})
	sched := syncmod.NewScheduler(syncmod.SchedulerConfig{DB: database, Executor: exec, CheckpointStore: cpStore, EventBus: bus})
	if _, err := sched.Start(ctx); err != nil {
		t.Fatalf("sched.Start: %v", err)
	}
	t.Cleanup(func() { sched.Stop(context.Background()) })
	_ = reg.Register(syncmod.NewModule(sched))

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

	// 3. 验证 /api/v1/capabilities 返回 sync 与 notify 模块及能力。
	resp, raw = doAPIReq(t, http.MethodGet, ts.URL+"/api/v1/capabilities", sessCookie, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("capabilities failed: %d %s", resp.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), `"sync"`) || !strings.Contains(string(raw), `"notify"`) {
		t.Fatalf("expected sync and notify modules in capabilities, got %s", string(raw))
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
