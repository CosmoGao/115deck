package mcp_test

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
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/transfer"
)

type mcpMockProvider struct {
	ch          provider.ChannelType
	cdnURL      string
	fileContent []byte
	fileSHA1    string
}

func (m *mcpMockProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Channel:         m.ch,
		UserInfo:        true,
		ListDir:         true,
		Mkdir:           true,
		UploadInit:      true,
		UploadSignCheck: true,
		UploadOSS:       true,
		UploadResume:    true,
		DownloadURL:     true,
		OfflineTask:     true,
	}
}

func (m *mcpMockProvider) UserInfo(_ context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{
		UserID:      "888111",
		UserName:    "mcp-user",
		SpaceTotal:  10_000_000,
		SpaceUsed:   2_000_000,
		ChannelUsed: m.ch,
	}, nil
}

func (m *mcpMockProvider) ListDir(_ context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	entries := []provider.DirEntry{
		{FileID: "d-100", ParentCID: cid, Name: "Media", IsDir: true},
		{FileID: "f-101", ParentCID: cid, Name: "archive.bin", PickCode: "pc-archive", IsDir: false, Size: int64(len(m.fileContent)), SHA1: m.fileSHA1},
	}
	if cid == "d-100" {
		entries = []provider.DirEntry{
			{FileID: "f-102", ParentCID: cid, Name: "movie.mkv", PickCode: "pc-movie", IsDir: false, Size: int64(len(m.fileContent)), SHA1: m.fileSHA1},
		}
	}
	return &provider.DirListing{
		CID:         cid,
		Entries:     entries,
		Total:       int64(len(entries)),
		Offset:      offset,
		Limit:       limit,
		ChannelUsed: m.ch,
	}, nil
}

func (m *mcpMockProvider) Mkdir(_ context.Context, _, name string) (*provider.MkdirResult, error) {
	return &provider.MkdirResult{CID: "d-new", Name: name, ChannelUsed: m.ch}, nil
}

func (m *mcpMockProvider) UploadInit(_ context.Context, req provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return &provider.UploadInitResult{Status: provider.StatusRapidHit, FileID: "fid-" + req.FileName, PickCode: "pc-up", ChannelUsed: m.ch}, nil
}

func (m *mcpMockProvider) UploadResumeToken(_ context.Context, _ provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return &provider.ResumeTokenResult{ChannelUsed: m.ch}, nil
}

func (m *mcpMockProvider) GetDownloadURL(_ context.Context, pickCode string) (*provider.DownloadURLResult, error) {
	return &provider.DownloadURLResult{
		URL:         m.cdnURL + "/signed?pick=" + pickCode + "&token=secret_cdn_sig",
		FileID:      "f-101",
		FileName:    "archive.bin",
		FileSize:    int64(len(m.fileContent)),
		SHA1:        m.fileSHA1,
		PickCode:    pickCode,
		Headers:     map[string]string{"User-Agent": "115Deck-Test-UA"},
		ExpiresAt:   time.Now().UTC().Add(30 * time.Minute),
		ChannelUsed: m.ch,
	}, nil
}

func (m *mcpMockProvider) AddOfflineTasks(_ context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
	items := make([]provider.OfflineTaskSubmitItem, 0, len(req.URLs))
	for i, u := range req.URLs {
		items = append(items, provider.OfflineTaskSubmitItem{
			URL:      u,
			InfoHash: "0123456789abcdef0123456789abcdef0123456" + string(rune('0'+i)),
			Name:     "offline-item.iso",
			State:    true,
		})
	}
	return &provider.AddOfflineTasksResult{
		Items:       items,
		ChannelUsed: m.ch,
	}, nil
}

func (m *mcpMockProvider) ListOfflineTasks(_ context.Context, page int) (*provider.OfflineTaskList, error) {
	return &provider.OfflineTaskList{
		Page:        page,
		PageCount:   1,
		PageSize:    20,
		Total:       1,
		QuotaTotal:  100,
		QuotaRemain: 95,
		Tasks: []provider.OfflineTask{
			{
				InfoHash:    "0123456789abcdef0123456789abcdef01234560",
				Name:        "offline-item.iso",
				Size:        1024,
				URL:         "https://files.example.com/item.iso?token=raw-remote-secret",
				TargetCID:   "0",
				StatusCode:  2,
				Status:      provider.OfflineStatusCompleted,
				PercentDone: 100,
			},
		},
		ChannelUsed: m.ch,
	}, nil
}

func (m *mcpMockProvider) OfflineQuota(_ context.Context) (*provider.OfflineQuotaInfo, error) {
	return &provider.OfflineQuotaInfo{
		Total:       100,
		Used:        5,
		Remain:      95,
		ChannelUsed: m.ch,
	}, nil
}

type mcpTestEnv struct {
	srv         *mcp.Server
	authSvc     *authweb.Service
	db          *db.DB
	accountID   string
	appID       string
	jobID       string
	sourceDir   string
	downloadDir string
	compareID   string
	namingID    string
	fileSHA1    string
	fileSize    int64
}

func newMCPTestEnv(t *testing.T) *mcpTestEnv {
	t.Helper()
	ctx := context.Background()

	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	sourceDir := filepath.Join(root, "sources_ro")
	downloadDir := filepath.Join(root, "downloads_rw")
	for _, d := range []string{dataDir, sourceDir, downloadDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// 在源目录中放入样本文件（含 1 个命名异常文件，触发命名体检与同步问题清单）。
	if err := os.WriteFile(filepath.Join(sourceDir, "good.txt"), []byte("hello-115deck"), 0o644); err != nil {
		t.Fatalf("write good.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, " bad_space.txt"), []byte("bad-name"), 0o644); err != nil {
		t.Fatalf("write bad_space.txt: %v", err)
	}

	dlContent := []byte("verified-download-payload-115deck")
	h := sha1.Sum(dlContent)
	dlSHA1 := strings.ToUpper(hex.EncodeToString(h[:]))

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "115Deck-Test-UA" {
			http.Error(w, "bad ua", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(dlContent)
	}))
	t.Cleanup(cdnSrv.Close)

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

	mockProv := &mcpMockProvider{
		ch:          provider.ChannelOpenAPI,
		cdnURL:      cdnSrv.URL,
		fileContent: dlContent,
		fileSHA1:    dlSHA1,
	}
	accMgr := accounts.NewManager(accounts.ManagerConfig{
		DB:           database,
		Vault:        vault,
		AuthStore:    authStore,
		TokenManager: tm,
		RiskGuard:    guard,
		EventBus:     bus,
		OpenAPIProviderFactory: func(accountID string) provider.CloudProvider {
			return mockProv
		},
		CookieProviderFactory: func(accountID string) provider.CloudProvider {
			return &mcpMockProvider{
				ch:          provider.ChannelCookie,
				cdnURL:      cdnSrv.URL,
				fileContent: dlContent,
				fileSHA1:    dlSHA1,
			}
		},
	})

	syntheticAppID := "900112233"
	acc, err := accMgr.CreateAccount(ctx, accounts.CreateAccountInput{
		Name:                "MCP Test Account",
		AppID:               syntheticAppID,
		RoutingMode:         provider.RoutingOpenAPIPreferred,
		AllowCookieFallback: true,
	})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if _, err := tm.SaveInitialTokens(ctx, acc.ID, syntheticAppID, &openapi.TokenResult{
		AccessToken:  "at-mcp-secret",
		RefreshToken: "rt-mcp-secret",
		ExpiresIn:    3600,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}
	if _, err := accMgr.RefreshRouter(ctx, acc.ID); err != nil {
		t.Fatalf("RefreshRouter: %v", err)
	}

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

	job, err := sched.CreateJob(ctx, syncmod.CreateJobInput{
		AccountID:      acc.ID,
		Name:           "MCP Sync Job",
		LocalRoot:      sourceDir,
		RemoteCID:      "0",
		ConflictPolicy: syncmod.ConflictPolicySkipAndRecord,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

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

	// 预先落库 1 条云端快照节点、1 次离线比对与 1 次命名体检，方便测试查询与 compare_remote_only 补全下载。
	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	if _, err := database.ExecContext(ctx, `
		INSERT INTO remote_tree_cache (account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		VALUES (?, 'f-101', '0', 'archive.bin', 0, ?, ?, 'pc-archive', ?, ?)`,
		acc.ID, len(dlContent), dlSHA1, nowStr, nowStr); err != nil {
		t.Fatalf("seed remote_tree_cache: %v", err)
	}

	cmpRun, err := cmpSvc.RunSync(ctx, compare.StartInput{
		AccountID: acc.ID,
		SyncJobID: job.ID,
		RemoteCID: "0",
	})
	if err != nil {
		t.Fatalf("compare.RunSync: %v", err)
	}
	namingRun, err := namingSvc.RunAuditSync(ctx, naming.StartAuditInput{
		SourceType: naming.SourceTypeLocal,
		AccountID:  acc.ID,
		SyncJobID:  job.ID,
	})
	if err != nil {
		t.Fatalf("naming.RunAuditSync: %v", err)
	}

	dlSvc := download.NewService(download.ServiceConfig{
		DB:          database,
		Accounts:    accMgr,
		EventBus:    bus,
		DownloadDir: downloadDir,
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

	cfg := config.Config{DataDir: dataDir, DownloadDir: downloadDir, ListenAddr: ":8115", AllowInsecureHTTP: true}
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
		FileOps:   fileops.NewService(fileops.ServiceConfig{DB: database, Accounts: accMgr, EventBus: bus}),
	})

	return &mcpTestEnv{
		srv:         mcpSrv,
		authSvc:     authSvc,
		db:          database,
		accountID:   acc.ID,
		appID:       syntheticAppID,
		jobID:       job.ID,
		sourceDir:   sourceDir,
		downloadDir: downloadDir,
		compareID:   cmpRun.ID,
		namingID:    namingRun.ID,
		fileSHA1:    dlSHA1,
		fileSize:    int64(len(dlContent)),
	}
}

func invokeMCP(t *testing.T, srv *mcp.Server, principal authweb.Principal, payload any) (*mcp.Response, bool) {
	t.Helper()
	var raw []byte
	switch v := payload.(type) {
	case string:
		raw = []byte(v)
	default:
		var err error
		raw, err = json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
	}
	respBytes, hasResp := srv.HandleMessage(context.Background(), principal, raw)
	if !hasResp {
		return nil, false
	}
	var resp mcp.Response
	if err := json.Unmarshal(respBytes, &resp); err != nil {
		t.Fatalf("unmarshal response %s: %v", string(respBytes), err)
	}
	return &resp, true
}

func decodeToolResult(t *testing.T, resp *mcp.Response) (mcp.ToolCallResult, string) {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("expected tool result, got RPC error: %+v", resp.Error)
	}
	b, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var out mcp.ToolCallResult
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal ToolCallResult: %v", err)
	}
	if len(out.Content) == 0 {
		t.Fatalf("expected non-empty tool content")
	}
	return out, out.Content[0].Text
}

func TestMCPProtocolComplianceAndErrorCodes(t *testing.T) {
	env := newMCPTestEnv(t)
	readPrincipal := authweb.Principal{
		Kind:   authweb.AuthKindAPIKey,
		Scopes: []authweb.Scope{authweb.ScopeRead},
	}

	// 1. initialize 支持 2025-03-26 与 2024-11-05，以及未知版本回落最新。
	for _, tc := range []struct {
		reqVer  string
		wantVer string
	}{
		{reqVer: "2025-03-26", wantVer: "2025-03-26"},
		{reqVer: "2024-11-05", wantVer: "2024-11-05"},
		{reqVer: "2023-01-01", wantVer: "2025-03-26"},
	} {
		resp, has := invokeMCP(t, env.srv, readPrincipal, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params":  map[string]any{"protocolVersion": tc.reqVer},
		})
		if !has || resp.Error != nil {
			t.Fatalf("initialize(%s) failed: has=%v resp=%+v", tc.reqVer, has, resp)
		}
		resMap := resp.Result.(map[string]any)
		if resMap["protocolVersion"] != tc.wantVer {
			t.Fatalf("initialize(%s) expected protocolVersion=%s, got %v", tc.reqVer, tc.wantVer, resMap["protocolVersion"])
		}
	}

	// 2. notifications/initialized 返回无响应体（HTTP 层对应 202 Accepted）。
	_, has := invokeMCP(t, env.srv, readPrincipal, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if has {
		t.Fatalf("expected no response for notifications/initialized")
	}

	// 3. ping 正常返回空对象。
	resp, has := invokeMCP(t, env.srv, readPrincipal, map[string]any{
		"jsonrpc": "2.0",
		"id":      "ping-1",
		"method":  "ping",
	})
	if !has || resp.Error != nil {
		t.Fatalf("ping failed: %+v", resp)
	}

	// 4. 标准 JSON-RPC 错误码：-32700 Parse Error、-32600 Invalid Request、-32601 Method Not Found、-32602 Invalid Params。
	resp, _ = invokeMCP(t, env.srv, readPrincipal, "{broken-json")
	if resp.Error == nil || resp.Error.Code != mcp.ErrCodeParseError {
		t.Fatalf("expected -32700 parse error, got %+v", resp)
	}
	resp, _ = invokeMCP(t, env.srv, readPrincipal, map[string]any{"jsonrpc": "1.0", "id": 2, "method": "ping"})
	if resp.Error == nil || resp.Error.Code != mcp.ErrCodeInvalidRequest {
		t.Fatalf("expected -32600 invalid request, got %+v", resp)
	}
	resp, _ = invokeMCP(t, env.srv, readPrincipal, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "unknown/method"})
	if resp.Error == nil || resp.Error.Code != mcp.ErrCodeMethodNotFound {
		t.Fatalf("expected -32601 method not found, got %+v", resp)
	}
	resp, _ = invokeMCP(t, env.srv, readPrincipal, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params":  map[string]any{"name": "deck_nonexistent_tool", "arguments": map[string]any{}},
	})
	if resp.Error == nil || resp.Error.Code != mcp.ErrCodeInvalidParams {
		t.Fatalf("expected -32602 invalid params for unknown tool, got %+v", resp)
	}

	// 5. Streamable HTTP 处理器：通知返回 202，正常请求返回 200 application/json。
	reqNotif := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	reqNotif = reqNotif.WithContext(authweb.WithPrincipal(reqNotif.Context(), readPrincipal))
	rec := httptest.NewRecorder()
	env.srv.HandleHTTP(rec, reqNotif)
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("expected 202 empty body for HTTP notification, got %d %q", rec.Code, rec.Body.String())
	}
}

func TestMCPLeastPrivilegeEnforcementAndAll17Tools(t *testing.T) {
	env := newMCPTestEnv(t)

	readPrincipal := authweb.Principal{
		Kind:   authweb.AuthKindAPIKey,
		Scopes: []authweb.Scope{authweb.ScopeRead},
	}
	operatePrincipal := authweb.Principal{
		Kind:   authweb.AuthKindAPIKey,
		Scopes: []authweb.Scope{authweb.ScopeRead, authweb.ScopeOperate},
	}

	expectedReadTools := []string{
		"deck_get_status",
		"deck_list_accounts",
		"deck_list_remote_dirs",
		"deck_get_sync_summary",
		"deck_list_sync_issues",
		"deck_get_insights_summary",
		"deck_get_storage_insights",
		"deck_get_compare_report",
		"deck_get_naming_audit",
		"deck_list_download_tasks",
		"deck_list_offline_tasks",
		"deck_inspect_remote_file",
		"deck_get_fileops_plan",
	}
	expectedOperateTools := []string{
		"deck_trigger_sync",
		"deck_start_snapshot",
		"deck_start_compare",
		"deck_start_naming_audit",
		"deck_create_download_task",
		"deck_submit_offline_task",
	}

	// 1. read Key tools/list 必须严格只返回 13 个只读工具。
	resp, _ := invokeMCP(t, env.srv, readPrincipal, map[string]any{"jsonrpc": "2.0", "id": 10, "method": "tools/list"})
	if resp.Error != nil {
		t.Fatalf("read tools/list failed: %+v", resp.Error)
	}
	var readList mcp.ToolsListResult
	rawRes, _ := json.Marshal(resp.Result)
	_ = json.Unmarshal(rawRes, &readList)
	if len(readList.Tools) != 13 {
		t.Fatalf("expected exactly 13 tools for read key, got %d", len(readList.Tools))
	}
	readToolSet := make(map[string]bool)
	for _, td := range readList.Tools {
		readToolSet[td.Name] = true
	}
	for _, want := range expectedReadTools {
		if !readToolSet[want] {
			t.Fatalf("read tools/list missing %q", want)
		}
	}
	for _, forbidden := range expectedOperateTools {
		if readToolSet[forbidden] {
			t.Fatalf("read tools/list MUST NOT expose operate tool %q", forbidden)
		}
	}

	// 2. read Key 直接按工具名 tools/call 任意 6 个 operate 工具必须被显式拒绝并返回 insufficient_scope 错误！
	for _, opTool := range expectedOperateTools {
		resp, _ := invokeMCP(t, env.srv, readPrincipal, map[string]any{
			"jsonrpc": "2.0",
			"id":      "deny-" + opTool,
			"method":  "tools/call",
			"params":  map[string]any{"name": opTool, "arguments": map[string]any{}},
		})
		if resp.Error == nil {
			t.Fatalf("read key MUST be denied calling %q, got success: %+v", opTool, resp.Result)
		}
		if resp.Error.Code != mcp.ErrCodeForbidden || !strings.Contains(resp.Error.Message, "insufficient_scope") {
			t.Fatalf("expected insufficient_scope (-32003) for %q, got %+v", opTool, resp.Error)
		}
	}

	// 3. operate Key tools/list 返回全部 19 个工具，且无任何越权/云端删改工具。
	resp, _ = invokeMCP(t, env.srv, operatePrincipal, map[string]any{"jsonrpc": "2.0", "id": 11, "method": "tools/list"})
	var opList mcp.ToolsListResult
	rawRes, _ = json.Marshal(resp.Result)
	_ = json.Unmarshal(rawRes, &opList)
	if len(opList.Tools) != 19 {
		t.Fatalf("expected exactly 19 tools for operate key, got %d", len(opList.Tools))
	}
	opToolSet := make(map[string]bool)
	for _, td := range opList.Tools {
		opToolSet[td.Name] = true
		lower := strings.ToLower(td.Name)
		for _, banned := range []string{"delete", "remove", "password", "cookie", "token", "api_key", "apikey", "notify", "credential"} {
			if strings.Contains(lower, banned) {
				t.Fatalf("forbidden high-privilege or destructive MCP tool registered: %q", td.Name)
			}
		}
	}
	for _, want := range append(expectedReadTools, expectedOperateTools...) {
		if !opToolSet[want] {
			t.Fatalf("operate tools/list missing %q", want)
		}
	}

	// 4. 验证原有 11 个只读工具正常执行且输出严格脱敏（绝不泄露 app_id / local_root / downloadDir / 明文凭据）。
	readCalls := []struct {
		name string
		args map[string]any
	}{
		{"deck_get_status", map[string]any{}},
		{"deck_list_accounts", map[string]any{}},
		{"deck_list_remote_dirs", map[string]any{"account_id": env.accountID, "cid": "0"}},
		{"deck_get_sync_summary", map[string]any{}},
		{"deck_list_sync_issues", map[string]any{"job_id": env.jobID}},
		{"deck_get_insights_summary", map[string]any{"account_id": env.accountID}},
		{"deck_get_storage_insights", map[string]any{"account_id": env.accountID, "section": "all"}},
		{"deck_get_compare_report", map[string]any{"run_id": env.compareID}},
		{"deck_get_naming_audit", map[string]any{"run_id": env.namingID}},
		{"deck_list_download_tasks", map[string]any{"account_id": env.accountID}},
		{"deck_list_offline_tasks", map[string]any{"account_id": env.accountID, "include_quota": true, "include_remote": true}},
	}
	for _, tc := range readCalls {
		resp, _ := invokeMCP(t, env.srv, readPrincipal, map[string]any{
			"jsonrpc": "2.0",
			"id":      "read-" + tc.name,
			"method":  "tools/call",
			"params":  map[string]any{"name": tc.name, "arguments": tc.args},
		})
		res, text := decodeToolResult(t, resp)
		if res.IsError {
			t.Fatalf("read tool %s returned tool error: %s", tc.name, text)
		}
		for _, leak := range []string{env.appID, env.sourceDir, env.downloadDir, "at-mcp-secret", "rt-mcp-secret", "raw-remote-secret"} {
			if strings.Contains(text, leak) {
				t.Fatalf("read tool %s leaked sensitive literal %q in output: %s", tc.name, leak, text)
			}
		}
	}

	// 5. 验证 operate Key 可正常执行 6 个受控触发工具，且下载隔离拒绝 /sources 路径。
	// 5a. deck_create_download_task 拒绝 /sources 绝对路径与路径穿越（PathGuard 100% 生效）。
	for _, badDest := range []string{"/sources/escape", "../sources_ro", env.sourceDir} {
		resp, _ := invokeMCP(t, env.srv, operatePrincipal, map[string]any{
			"jsonrpc": "2.0",
			"id":      "bad-dl-" + badDest,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "deck_create_download_task",
				"arguments": map[string]any{
					"account_id":  env.accountID,
					"source_type": "file",
					"pick_code":   "pc-archive",
					"file_name":   "archive.bin",
					"dest_subdir": badDest,
				},
			},
		})
		res, text := decodeToolResult(t, resp)
		if !res.IsError || !strings.Contains(text, "path_isolation_violation") {
			t.Fatalf("expected path_isolation_violation for dest_subdir=%q, got isError=%v text=%s", badDest, res.IsError, text)
		}
	}

	// 5b. deck_create_download_task 合法单文件下载任务成功创建并完成落盘（SHA-1 校验通过），随后查询明细。
	resp, _ = invokeMCP(t, env.srv, operatePrincipal, map[string]any{
		"jsonrpc": "2.0",
		"id":      "ok-dl-file",
		"method":  "tools/call",
		"params": map[string]any{
			"name": "deck_create_download_task",
			"arguments": map[string]any{
				"account_id":    env.accountID,
				"source_type":   "file",
				"pick_code":     "pc-archive",
				"file_name":     "archive.bin",
				"expected_size": env.fileSize,
				"expected_sha1": env.fileSHA1,
				"dest_subdir":   "mcp_batch",
			},
		},
	})
	res, text := decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("deck_create_download_task valid file failed: %s", text)
	}
	if strings.Contains(text, "secret_cdn_sig") || strings.Contains(text, env.downloadDir) {
		t.Fatalf("deck_create_download_task leaked sensitive data: %s", text)
	}
	var dlTaskResp struct {
		Task download.Task `json:"task"`
	}
	_ = json.Unmarshal([]byte(text), &dlTaskResp)
	if dlTaskResp.Task.ID != "" {
		resp, _ = invokeMCP(t, env.srv, readPrincipal, map[string]any{
			"jsonrpc": "2.0",
			"id":      "dl-items",
			"method":  "tools/call",
			"params":  map[string]any{"name": "deck_list_download_tasks", "arguments": map[string]any{"task_id": dlTaskResp.Task.ID}},
		})
		itemRes, itemText := decodeToolResult(t, resp)
		if itemRes.IsError || !strings.Contains(itemText, "archive.bin") || strings.Contains(itemText, env.downloadDir) {
			t.Fatalf("deck_list_download_tasks(task_id) unexpected result: err=%v text=%s", itemRes.IsError, itemText)
		}
	}

	// 5b-2. deck_create_download_task 支持 dir 来源。
	resp, _ = invokeMCP(t, env.srv, operatePrincipal, map[string]any{
		"jsonrpc": "2.0",
		"id":      "ok-dl-dir",
		"method":  "tools/call",
		"params": map[string]any{
			"name": "deck_create_download_task",
			"arguments": map[string]any{
				"account_id":  env.accountID,
				"source_type": "dir",
				"remote_cid":  "d-100",
				"dest_subdir": "mcp_dir_batch",
			},
		},
	})
	res, text = decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("deck_create_download_task dir failed: %s", text)
	}

	// 5b-3. 验证只读列表模式（compare / naming 无 run_id）与单板块 storage_insights。
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"deck_get_compare_report", map[string]any{"account_id": env.accountID}},
		{"deck_get_naming_audit", map[string]any{"account_id": env.accountID}},
		{"deck_get_storage_insights", map[string]any{"account_id": env.accountID, "section": "overview"}},
		{"deck_get_storage_insights", map[string]any{"account_id": env.accountID, "section": "duplicates"}},
		{"deck_get_storage_insights", map[string]any{"account_id": env.accountID, "section": "top_dirs"}},
		{"deck_get_storage_insights", map[string]any{"account_id": env.accountID, "section": "types"}},
		{"deck_get_storage_insights", map[string]any{"account_id": env.accountID, "section": "temperature"}},
	} {
		resp, _ := invokeMCP(t, env.srv, readPrincipal, map[string]any{
			"jsonrpc": "2.0",
			"id":      "extra-" + tc.name,
			"method":  "tools/call",
			"params":  map[string]any{"name": tc.name, "arguments": tc.args},
		})
		rOut, rText := decodeToolResult(t, resp)
		if rOut.IsError || strings.Contains(rText, env.sourceDir) {
			t.Fatalf("extra read %s failed or leaked: err=%v text=%s", tc.name, rOut.IsError, rText)
		}
	}

	// 5c. deck_create_download_task 支持 compare_remote_only 来源。
	resp, _ = invokeMCP(t, env.srv, operatePrincipal, map[string]any{
		"jsonrpc": "2.0",
		"id":      "ok-dl-cmp",
		"method":  "tools/call",
		"params": map[string]any{
			"name": "deck_create_download_task",
			"arguments": map[string]any{
				"source_type":    "compare_remote_only",
				"compare_run_id": env.compareID,
				"dest_subdir":    "cmp_fill",
			},
		},
	})
	res, text = decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("deck_create_download_task compare_remote_only failed: %s", text)
	}

	// 5d. deck_submit_offline_task 批量提交离线链接并脱敏 passkey。
	resp, _ = invokeMCP(t, env.srv, operatePrincipal, map[string]any{
		"jsonrpc": "2.0",
		"id":      "ok-offline",
		"method":  "tools/call",
		"params": map[string]any{
			"name": "deck_submit_offline_task",
			"arguments": map[string]any{
				"account_id": env.accountID,
				"url":        "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234560&tr=https://tracker.example.com/announce?passkey=supersecret999",
				"target_cid": "0",
			},
		},
	})
	res, text = decodeToolResult(t, resp)
	if res.IsError {
		t.Fatalf("deck_submit_offline_task failed: %s", text)
	}
	if strings.Contains(text, "supersecret999") {
		t.Fatalf("deck_submit_offline_task leaked private tracker passkey: %s", text)
	}

	// 5e. deck_trigger_sync、deck_start_snapshot、deck_start_compare、deck_start_naming_audit 均成功受理且输出不含 local_root。
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"deck_trigger_sync", map[string]any{"job_id": env.jobID}},
		{"deck_start_snapshot", map[string]any{"account_id": env.accountID, "root_cid": "0"}},
		{"deck_start_compare", map[string]any{"account_id": env.accountID, "sync_job_id": env.jobID}},
		{"deck_start_naming_audit", map[string]any{"source_type": "local", "account_id": env.accountID, "sync_job_id": env.jobID}},
	} {
		resp, _ := invokeMCP(t, env.srv, operatePrincipal, map[string]any{
			"jsonrpc": "2.0",
			"id":      "op-" + tc.name,
			"method":  "tools/call",
			"params":  map[string]any{"name": tc.name, "arguments": tc.args},
		})
		res, text := decodeToolResult(t, resp)
		if res.IsError {
			t.Fatalf("operate tool %s failed: %s", tc.name, text)
		}
		if strings.Contains(text, env.sourceDir) {
			t.Fatalf("operate tool %s leaked local_root %q: %s", tc.name, env.sourceDir, text)
		}
	}
}
