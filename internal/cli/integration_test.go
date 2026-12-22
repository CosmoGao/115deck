package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/cli"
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
	"github.com/CosmoGao/115deck/internal/server/fileopstest"
	"github.com/CosmoGao/115deck/internal/transfer"
)

// cliMockProvider 完整实现 CloudProvider、DownloadURLProvider 与 OfflineTaskProvider，
// 供 CLI 全子命令与 MCP stdio 端到端集成测试使用。
type cliMockProvider struct {
	ch          provider.ChannelType
	cdnURL      string
	filePayload []byte
	fileSHA1    string

	mu          sync.Mutex
	remoteTasks []provider.OfflineTask
}

var (
	_ provider.CloudProvider       = (*cliMockProvider)(nil)
	_ provider.DownloadURLProvider = (*cliMockProvider)(nil)
	_ provider.OfflineTaskProvider = (*cliMockProvider)(nil)
)

func (m *cliMockProvider) Capabilities() provider.Capabilities {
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

func (m *cliMockProvider) UserInfo(_ context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{
		UserID:      "880011",
		UserName:    "cli-demo-user",
		SpaceTotal:  10 * 1024 * 1024 * 1024,
		SpaceUsed:   2 * 1024 * 1024 * 1024,
		ChannelUsed: m.ch,
	}, nil
}

func (m *cliMockProvider) ListDir(_ context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	var all []provider.DirEntry
	switch cid {
	case "0", "":
		all = []provider.DirEntry{
			{FileID: "1001", ParentCID: "0", Name: "Media", IsDir: true},
			{FileID: "1002", ParentCID: "0", Name: "readme.txt", IsDir: false, Size: int64(len(m.filePayload)), SHA1: m.fileSHA1, PickCode: "pc_readme_01"},
			{FileID: "1003", ParentCID: "0", Name: "readme_copy.txt", IsDir: false, Size: int64(len(m.filePayload)), SHA1: m.fileSHA1, PickCode: "pc_readme_02"},
		}
	case "1001":
		all = []provider.DirEntry{
			{FileID: "1010", ParentCID: "1001", Name: "clip.bin", IsDir: false, Size: int64(len(m.filePayload)), SHA1: m.fileSHA1, PickCode: "pc_clip_01"},
		}
	}
	return &provider.DirListing{
		CID:         cid,
		Entries:     all,
		Total:       int64(len(all)),
		Offset:      offset,
		Limit:       limit,
		ChannelUsed: m.ch,
	}, nil
}

func (m *cliMockProvider) Mkdir(_ context.Context, _, name string) (*provider.MkdirResult, error) {
	return &provider.MkdirResult{CID: "9001", Name: name, ChannelUsed: m.ch}, nil
}

func (m *cliMockProvider) UploadInit(_ context.Context, req provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return &provider.UploadInitResult{
		Status:      provider.StatusRapidHit,
		FileID:      "fid-" + req.FileName,
		PickCode:    "pc-rapid-1",
		ChannelUsed: m.ch,
	}, nil
}

func (m *cliMockProvider) UploadResumeToken(_ context.Context, _ provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return &provider.ResumeTokenResult{ChannelUsed: m.ch}, nil
}

func (m *cliMockProvider) GetDownloadURL(_ context.Context, pickCode string) (*provider.DownloadURLResult, error) {
	path := "/fast"
	if pickCode == "pc_slow_pause" {
		path = "/slow"
	}
	return &provider.DownloadURLResult{
		PickCode:    pickCode,
		FileName:    "sample.bin",
		FileSize:    int64(len(m.filePayload)),
		URL:         m.cdnURL + path + "?pc=" + pickCode,
		Headers:     map[string]string{"User-Agent": "115Deck-CLI-Test/1.0"},
		ExpiresAt:   time.Now().UTC().Add(10 * time.Minute),
		ChannelUsed: m.ch,
	}, nil
}

func (m *cliMockProvider) AddOfflineTasks(_ context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]provider.OfflineTaskSubmitItem, 0, len(req.URLs))
	for i, raw := range req.URLs {
		hash := fmt.Sprintf("11112222333344445555666677778888999900%02d", len(m.remoteTasks)+i+1)
		items = append(items, provider.OfflineTaskSubmitItem{
			URL:      raw,
			State:    true,
			InfoHash: hash,
			Name:     fmt.Sprintf("offline-item-%d.bin", i+1),
		})
		m.remoteTasks = append(m.remoteTasks, provider.OfflineTask{
			InfoHash:    hash,
			Name:        fmt.Sprintf("offline-item-%d.bin", i+1),
			Size:        4096,
			TargetCID:   req.TargetCID,
			StatusCode:  2,
			Status:      provider.OfflineStatusCompleted,
			PercentDone: 100,
		})
	}
	return &provider.AddOfflineTasksResult{
		Items:       items,
		ChannelUsed: m.ch,
	}, nil
}

func (m *cliMockProvider) ListOfflineTasks(_ context.Context, page int) (*provider.OfflineTaskList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tasks := append([]provider.OfflineTask(nil), m.remoteTasks...)
	return &provider.OfflineTaskList{
		Page:        page,
		PageCount:   1,
		PageSize:    30,
		Total:       len(tasks),
		QuotaTotal:  100,
		QuotaRemain: 95,
		Tasks:       tasks,
		ChannelUsed: m.ch,
	}, nil
}

func (m *cliMockProvider) OfflineQuota(_ context.Context) (*provider.OfflineQuotaInfo, error) {
	return &provider.OfflineQuotaInfo{
		Total:       100,
		Used:        5,
		Remain:      95,
		ChannelUsed: m.ch,
	}, nil
}

type cliIntegrationEnv struct {
	serverURL    string
	readKey      string
	operateKey   string
	accountID    string
	syncJobID    string
	compareRunID string
	patrolID     string
	sourceDir    string
	downloadDir  string
	filePayload  []byte
	fileSHA1     string
	releaseSlow  func()
}

func setupCLIIntegrationEnv(t *testing.T) *cliIntegrationEnv {
	t.Helper()
	ctx := context.Background()

	rootDir := t.TempDir()
	dataDir := filepath.Join(rootDir, "data")
	sourceDir := filepath.Join(rootDir, "sources")
	downloadDir := filepath.Join(rootDir, "downloads")
	for _, d := range []string{dataDir, sourceDir, downloadDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}

	payload := []byte("115deck-cli-integration-verified-content-2026")
	sum := sha1.Sum(payload)
	payloadSHA1 := strings.ToUpper(hex.EncodeToString(sum[:]))

	// 在只读源目录放入示例文件，供 sync / compare / naming 使用。
	if err := os.WriteFile(filepath.Join(sourceDir, "local_only.txt"), []byte("hello-local"), 0o644); err != nil {
		t.Fatalf("write source file: %v", err)
	}

	slowGate := make(chan struct{})
	var closeSlow sync.Once
	releaseSlow := func() {
		closeSlow.Do(func() { close(slowGate) })
	}
	t.Cleanup(releaseSlow)

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-slowGate:
			case <-r.Context().Done():
				return
			}
		}
		http.ServeContent(w, r, "sample.bin", time.Unix(1700000000, 0), bytes.NewReader(payload))
	}))
	t.Cleanup(cdnSrv.Close)

	fl, err := lock.Acquire(filepath.Join(dataDir, "115deck.lock"))
	if err != nil {
		t.Fatalf("lock.Acquire: %v", err)
	}
	t.Cleanup(func() { _ = fl.Release() })

	masterKey, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dataDir, ".master.key"))
	if err != nil {
		t.Fatalf("LoadOrGenerateMasterKey: %v", err)
	}
	vault, err := crypto.NewVault(masterKey)
	if err != nil {
		t.Fatalf("crypto.NewVault: %v", err)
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
	if _, err := authSvc.SetupAdmin(ctx, "admin", "strong-password-123"); err != nil {
		t.Fatalf("SetupAdmin: %v", err)
	}
	_, readKey, err := authSvc.CreateAPIKey(ctx, authweb.CreateAPIKeyInput{
		Name:   "CLI Read Key",
		Scopes: []authweb.Scope{authweb.ScopeRead},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey(read): %v", err)
	}
	_, operateKey, err := authSvc.CreateAPIKey(ctx, authweb.CreateAPIKeyInput{
		Name:   "CLI Operate Key",
		Scopes: []authweb.Scope{authweb.ScopeRead, authweb.ScopeOperate},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey(operate): %v", err)
	}

	authStore := auth.NewStore(database, vault, dataDir)
	oaClient := openapi.NewClient(openapi.Config{})
	tm := auth.NewTokenManager(auth.TokenManagerConfig{Store: authStore, Refresher: oaClient, FileLock: fl, EventBus: bus})
	pkceMgr := auth.NewPKCEManager(oaClient, tm, auth.DefaultPKCESessionTTL, nil)
	ckClient := cookie.NewClient(cookie.Config{})
	ckMgr := auth.NewCookieManager(auth.CookieManagerConfig{Store: authStore, AuthClient: ckClient, EventBus: bus})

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

	mockProv := &cliMockProvider{
		ch:          provider.ChannelOpenAPI,
		cdnURL:      cdnSrv.URL,
		filePayload: payload,
		fileSHA1:    payloadSHA1,
	}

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
			return mockProv
		},
		CookieProviderFactory: func(accountID string) provider.CloudProvider {
			return mockProv
		},
	})

	accView, err := accMgr.CreateAccount(ctx, accounts.CreateAccountInput{
		Name:                "家庭主账号",
		AppID:               "100199999",
		RoutingMode:         provider.RoutingOpenAPIPreferred,
		AllowCookieFallback: true,
	})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if _, err := tm.SaveInitialTokens(ctx, accView.ID, "100199999", &openapi.TokenResult{
		AccessToken:  "mock_at_for_cli_test",
		RefreshToken: "mock_rt_for_cli_test",
		ExpiresIn:    7200,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}
	if _, err := accMgr.RefreshRouter(ctx, accView.ID); err != nil {
		t.Fatalf("RefreshRouter: %v", err)
	}
	if _, _, err := accMgr.ProbeAccount(ctx, accView.ID); err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}

	reg := module.NewRegistry()

	notifyCtx, cancelNotify := context.WithCancel(context.Background())
	t.Cleanup(cancelNotify)
	notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: vault, EventBus: bus})
	notifySvc.Start(notifyCtx)
	if err := reg.Register(notify.NewModule(notifySvc)); err != nil {
		t.Fatalf("register notify: %v", err)
	}

	cpStore := transfer.NewSQLiteCheckpointStore(database)
	syncExec := syncmod.NewExecutor(syncmod.ExecutorConfig{DB: database, Accounts: accMgr, CheckpointStore: cpStore, EventBus: bus})
	syncSched := syncmod.NewScheduler(syncmod.SchedulerConfig{DB: database, Executor: syncExec, CheckpointStore: cpStore, EventBus: bus})
	if _, err := syncSched.Start(ctx); err != nil {
		t.Fatalf("syncSched.Start: %v", err)
	}
	t.Cleanup(func() { syncSched.Stop(context.Background()) })
	if err := reg.Register(syncmod.NewModule(syncSched)); err != nil {
		t.Fatalf("register sync: %v", err)
	}

	jobView, err := syncSched.CreateJob(ctx, syncmod.CreateJobInput{
		AccountID:         accView.ID,
		Name:              "NAS-Docs",
		LocalRoot:         sourceDir,
		RemoteCID:         "0",
		RemotePathDisplay: "/Docs",
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	nowStr := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	// 预置同步冲突与命名阻断记录、云端目录树缓存（含重复文件）、离线比对批次与 remote_only 项。
	if _, err := database.ExecContext(ctx, `
		INSERT INTO local_file_index (id, job_id, rel_path, size, mtime_ns, sync_state, conflict_reason, naming_issue, updated_at)
		VALUES
			('fi-conflict-1', ?, 'dup/report.pdf', 2048, 1700000000, 'conflict', 'remote sha1 differs', '', ?),
			('fi-naming-1', ?, 'bad/trailing ', 128, 1700000000, 'naming_blocked', '', 'leading_trailing_space', ?)`,
		jobView.ID, nowStr, jobView.ID, nowStr,
	); err != nil {
		t.Fatalf("seed sync issues: %v", err)
	}

	if _, err := database.ExecContext(ctx, `
		INSERT INTO tree_snapshots (id, account_id, root_cid, root_path_display, mode_requested, strategy_used, channel_used, status, page_size, dirs_scanned, files_scanned, total_bytes, pending_dirs, requests_made, started_at, finished_at, updated_at)
		VALUES ('snap-seed-1', ?, '0', '/', 'auto', 'paged_bfs', 'openapi', 'completed', 1000, 1, 2, ?, 0, 1, ?, ?, ?)`,
		accView.ID, int64(len(payload)*2), nowStr, nowStr, nowStr,
	); err != nil {
		t.Fatalf("seed tree_snapshots: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, rel_path, is_dir, size, sha1, pick_code, snapshot_id, cached_at)
		VALUES
			('rtc-1', ?, '1002', '0', 'readme.txt', 'readme.txt', 0, ?, ?, 'pc_readme_01', 'snap-seed-1', ?),
			('rtc-2', ?, '1003', '0', 'readme_copy.txt', 'readme_copy.txt', 0, ?, ?, 'pc_readme_02', 'snap-seed-1', ?)`,
		accView.ID, len(payload), payloadSHA1, nowStr,
		accView.ID, len(payload), payloadSHA1, nowStr,
	); err != nil {
		t.Fatalf("seed remote_tree_cache: %v", err)
	}

	compareRunID := "cmp-seed-1"
	if _, err := database.ExecContext(ctx, `
		INSERT INTO compare_runs (id, account_id, snapshot_id, local_root, source_mount_status, source_writable_warning, remote_cid, remote_path_display, verify_sha1, exclude_rules_json, status, local_files_scanned, remote_files_loaded, remote_only_count, remote_only_bytes, started_at, finished_at, updated_at)
		VALUES (?, ?, 'snap-seed-1', ?, 'ro', 0, '0', '/', 1, '[]', 'completed', 1, 2, 1, ?, ?, ?, ?)`,
		compareRunID, accView.ID, sourceDir, len(payload), nowStr, nowStr, nowStr,
	); err != nil {
		t.Fatalf("seed compare_runs: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO compare_items (run_id, category, rel_path, remote_path, local_size, remote_size, remote_sha1, remote_file_id, remote_pick_code, note)
		VALUES (?, 'remote_only', 'missing_from_nas.bin', '/missing_from_nas.bin', 0, ?, ?, 'rf-remote-1', 'pc_remote_only_1', 'only on 115')`,
		compareRunID, len(payload), payloadSHA1,
	); err != nil {
		t.Fatalf("seed compare_items: %v", err)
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
	if err := reg.Register(insMod); err != nil {
		t.Fatalf("register insights: %v", err)
	}

	patrolView, err := insMod.Patrol().CreatePatrol(ctx, insightsmod.CreatePatrolInput{
		AccountID:    accView.ID,
		Name:         "Weekly Patrol",
		ScheduleCron: "0 3 * * 0",
		RootCID:      "0",
	})
	if err != nil {
		t.Fatalf("CreatePatrol: %v", err)
	}

	dlSvc := download.NewService(download.ServiceConfig{
		DB:          database,
		Accounts:    accMgr,
		EventBus:    bus,
		DownloadDir: downloadDir,
		DataDir:     dataDir,
		CheckMountFunc: func(path string) syncmod.MountCheckResult {
			return syncmod.MountCheckResult{
				Path:       path,
				MountPoint: path,
				Exists:     true,
				IsDir:      true,
				Status:     "rw",
			}
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	dlMod := downloadmod.NewModule(dlSvc)
	if _, err := dlMod.Start(ctx); err != nil {
		t.Fatalf("dlMod.Start: %v", err)
	}
	t.Cleanup(func() {
		releaseSlow()
		dlMod.Stop(context.Background())
	})
	if err := reg.Register(dlMod); err != nil {
		t.Fatalf("register download: %v", err)
	}

	offSvc := offline.NewService(offline.ServiceConfig{
		DB:       database,
		Accounts: accMgr,
		EventBus: bus,
	})
	offMod := offlinemod.NewModule(offSvc)
	if err := offMod.Start(ctx); err != nil {
		t.Fatalf("offMod.Start: %v", err)
	}
	t.Cleanup(func() { offMod.Stop(context.Background()) })
	if err := reg.Register(offMod); err != nil {
		t.Fatalf("register offline: %v", err)
	}

	mcpSrv := mcp.NewServer(mcp.Dependencies{
		Config:    config.Config{DataDir: dataDir, DownloadDir: downloadDir, ListenAddr: ":8115", AllowInsecureHTTP: true},
		DB:        database,
		Lock:      fl,
		Registry:  reg,
		Accounts:  accMgr,
		Sync:      syncSched,
		Insights:  insMod.Patrol(),
		Snapshots: snapSvc,
		Compares:  cmpSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		Download:  dlSvc,
		Offline:   offSvc,
	})

	srv := server.New(server.Options{
		Config:               config.Config{DataDir: dataDir, DownloadDir: downloadDir, ListenAddr: ":8115", AllowInsecureHTTP: true},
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
		StaticFS:             fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}},
		SSEHeartbeatInterval: 100 * time.Millisecond,
	})

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	return &cliIntegrationEnv{
		serverURL:    ts.URL,
		readKey:      readKey,
		operateKey:   operateKey,
		accountID:    accView.ID,
		syncJobID:    jobView.ID,
		compareRunID: compareRunID,
		patrolID:     patrolView.ID,
		sourceDir:    sourceDir,
		downloadDir:  downloadDir,
		filePayload:  payload,
		fileSHA1:     payloadSHA1,
		releaseSlow:  releaseSlow,
	}
}

func runCLI(t *testing.T, serverURL, apiKey string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	fullArgs := append([]string{"--server", serverURL}, args...)
	if apiKey != "" {
		fullArgs = append(fullArgs, "--api-key", apiKey)
	}
	code := cli.Run(context.Background(), fullArgs, cli.IO{
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: envLookup(nil),
	})
	if apiKey != "" {
		if strings.Contains(stdout.String(), apiKey) || strings.Contains(stderr.String(), apiKey) {
			t.Fatalf("API key leaked in CLI output! args=%v stdout=%q stderr=%q", args, stdout.String(), stderr.String())
		}
	}
	return code, stdout.String(), stderr.String()
}

func assertJSONValid(t *testing.T, label, out string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err != nil {
		t.Fatalf("%s: expected valid JSON object, got error %v\noutput:\n%s", label, err, out)
	}
	return obj
}

func TestCLIIntegrationAllGroupsAndPermissions(t *testing.T) {
	env := setupCLIIntegrationEnv(t)

	// -------------------------------------------------------------------------
	// 1. status（read / operate / 鉴权失败）
	// -------------------------------------------------------------------------
	t.Run("status", func(t *testing.T) {
		code, out, errOut := runCLI(t, env.serverURL, env.readKey, "status")
		if code != cli.ExitOK {
			t.Fatalf("status(read) failed: code=%d stderr=%q", code, errOut)
		}
		for _, want := range []string{"journal=wal", "schema_version=4", "scopes=[read]", "download", "offline", "isolated=yes"} {
			if !strings.Contains(out, want) {
				t.Fatalf("status text missing %q:\n%s", want, out)
			}
		}

		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "status", "--json")
		if code != cli.ExitOK {
			t.Fatalf("status --json(operate) failed: code=%d stderr=%q", code, errOut)
		}
		obj := assertJSONValid(t, "status --json", out)
		if _, ok := obj["health"]; !ok {
			t.Fatalf("status JSON missing health key: %v", obj)
		}
		if _, ok := obj["capabilities"]; !ok {
			t.Fatalf("status JSON missing capabilities key: %v", obj)
		}

		// 未携带或无效 API Key 必须返回 ExitAuth (3) 且绝不回显明文 Key。
		badKey := "dk_live_invalid_status_check_secret_123456"
		code, _, errOut = runCLI(t, env.serverURL, badKey, "status")
		if code != cli.ExitAuth {
			t.Fatalf("status(badKey) expected ExitAuth(3), got %d stderr=%q", code, errOut)
		}
		if !strings.Contains(errOut, "401") {
			t.Fatalf("expected 401 guidance in stderr, got %q", errOut)
		}
	})

	// -------------------------------------------------------------------------
	// 2. accounts（list / get / dirs / probe）
	// -------------------------------------------------------------------------
	t.Run("accounts", func(t *testing.T) {
		code, out, errOut := runCLI(t, env.serverURL, env.readKey, "accounts", "list")
		if code != cli.ExitOK || !strings.Contains(out, env.accountID) || !strings.Contains(out, "家庭主账号") {
			t.Fatalf("accounts list failed: code=%d out=%q err=%q", code, out, errOut)
		}
		code, out, errOut = runCLI(t, env.serverURL, env.readKey, "accounts", "list", "--json")
		if code != cli.ExitOK {
			t.Fatalf("accounts list --json failed: code=%d err=%q", code, errOut)
		}
		// 确认服务端对 API Key 已擦除 app_id。
		if strings.Contains(out, "100199999") {
			t.Fatalf("accounts list --json unexpectedly contained app_id: %s", out)
		}
		assertJSONValid(t, "accounts list --json", out)

		code, out, errOut = runCLI(t, env.serverURL, env.readKey, "accounts", "get", "--id", env.accountID)
		if code != cli.ExitOK || !strings.Contains(out, env.accountID) {
			t.Fatalf("accounts get failed: code=%d out=%q err=%q", code, out, errOut)
		}
		code, out, errOut = runCLI(t, env.serverURL, env.readKey, "accounts", "get", "--id", env.accountID, "--json")
		if code != cli.ExitOK {
			t.Fatalf("accounts get --json failed: code=%d err=%q", code, errOut)
		}
		assertJSONValid(t, "accounts get --json", out)

		code, out, errOut = runCLI(t, env.serverURL, env.readKey, "accounts", "dirs", "--account", env.accountID, "--cid", "0", "--limit", "50")
		if code != cli.ExitOK || !strings.Contains(out, "Media") || !strings.Contains(out, "readme.txt") {
			t.Fatalf("accounts dirs failed: code=%d out=%q err=%q", code, out, errOut)
		}
		code, out, errOut = runCLI(t, env.serverURL, env.readKey, "accounts", "dirs", "--account", env.accountID, "--only-dirs", "--json")
		if code != cli.ExitOK {
			t.Fatalf("accounts dirs --only-dirs --json failed: code=%d err=%q", code, errOut)
		}
		assertJSONValid(t, "accounts dirs --json", out)

		// read Key 执行 probe 必须返回 ExitAuth (3) 且明确提示需要 operate 权限。
		code, _, errOut = runCLI(t, env.serverURL, env.readKey, "accounts", "probe", "--account", env.accountID)
		if code != cli.ExitAuth || !strings.Contains(errOut, "operate") {
			t.Fatalf("accounts probe(read) expected ExitAuth(3) with operate hint, got code=%d stderr=%q", code, errOut)
		}

		// operate Key 执行 probe 成功。
		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "accounts", "probe", "--account", env.accountID)
		if code != cli.ExitOK || !strings.Contains(out, "cli-demo-user") {
			t.Fatalf("accounts probe(operate) failed: code=%d out=%q err=%q", code, out, errOut)
		}
		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "accounts", "probe", "--account", env.accountID, "--json")
		if code != cli.ExitOK {
			t.Fatalf("accounts probe --json failed: code=%d err=%q", code, errOut)
		}
		assertJSONValid(t, "accounts probe --json", out)
	})

	// -------------------------------------------------------------------------
	// 3. sync（summary / jobs / runs / issues / run / pause / cancel）
	// -------------------------------------------------------------------------
	t.Run("sync", func(t *testing.T) {
		for _, sub := range [][]string{
			{"sync", "summary"},
			{"sync", "summary", "--json"},
			{"sync", "jobs"},
			{"sync", "jobs", "--json"},
			{"sync", "runs", "--job", env.syncJobID},
			{"sync", "runs", "--job", env.syncJobID, "--json"},
			{"sync", "issues", "--job", env.syncJobID, "--type", "conflict"},
			{"sync", "issues", "--job", env.syncJobID, "--type", "naming_blocked", "--json"},
		} {
			code, out, errOut := runCLI(t, env.serverURL, env.readKey, sub...)
			if code != cli.ExitOK {
				t.Fatalf("sync read cmd %v failed: code=%d stderr=%q", sub, code, errOut)
			}
			if sub[len(sub)-1] == "--json" {
				assertJSONValid(t, strings.Join(sub, " "), out)
			}
		}

		// read Key 执行写操作全部返回 ExitAuth (3)。
		for _, writeCmd := range [][]string{
			{"sync", "run", "--job", env.syncJobID},
			{"sync", "pause", "--job", env.syncJobID},
			{"sync", "cancel", "--job", env.syncJobID},
		} {
			code, _, errOut := runCLI(t, env.serverURL, env.readKey, writeCmd...)
			if code != cli.ExitAuth || !strings.Contains(errOut, "operate") {
				t.Fatalf("sync write cmd %v with read key expected ExitAuth(3), got code=%d stderr=%q", writeCmd, code, errOut)
			}
		}

		// operate Key 触发同步批次成功。
		code, out, errOut := runCLI(t, env.serverURL, env.operateKey, "sync", "run", "--job", env.syncJobID, "--json")
		if code != cli.ExitOK {
			t.Fatalf("sync run(operate) failed: code=%d stderr=%q", code, errOut)
		}
		runObj := assertJSONValid(t, "sync run --json", out)
		if _, ok := runObj["run"]; !ok {
			t.Fatalf("sync run --json missing run object: %v", runObj)
		}

		// 触发后验证 runs 文本输出能看到批次。
		code, out, errOut = runCLI(t, env.serverURL, env.readKey, "sync", "runs", "--job", env.syncJobID)
		if code != cli.ExitOK || !strings.Contains(out, env.syncJobID) {
			t.Fatalf("sync runs after trigger failed: code=%d out=%q err=%q", code, out, errOut)
		}

		// operate Key 调用 pause/cancel（快速同步可能已结束返回 409 ExitError，或仍在运行返回 200 ExitOK；绝不可为 ExitAuth）。
		for _, act := range []string{"pause", "cancel"} {
			code, _, errOut = runCLI(t, env.serverURL, env.operateKey, "sync", act, "--job", env.syncJobID)
			if code != cli.ExitOK && !(code == cli.ExitError && strings.Contains(errOut, "job_not_running")) {
				t.Fatalf("sync %s(operate) unexpected result: code=%d stderr=%q", act, code, errOut)
			}
		}
	})

	// -------------------------------------------------------------------------
	// 4. insights（summary / snapshots / snapshot-start / compares / compare-items /
	//    compare-start / naming / naming-start / storage-overview / duplicates / patrols / patrol-run）
	// -------------------------------------------------------------------------
	t.Run("insights", func(t *testing.T) {
		readCmds := [][]string{
			{"insights", "summary", "--account", env.accountID},
			{"insights", "summary", "--account", env.accountID, "--json"},
			{"insights", "snapshots", "--account", env.accountID},
			{"insights", "snapshots", "--account", env.accountID, "--json"},
			{"insights", "compares", "--account", env.accountID},
			{"insights", "compares", "--account", env.accountID, "--json"},
			{"insights", "compare-items", "--run", env.compareRunID, "--category", "remote_only", "--page", "1"},
			{"insights", "compare-items", "--run", env.compareRunID, "--category", "remote_only", "--json"},
			{"insights", "naming", "--account", env.accountID},
			{"insights", "naming", "--account", env.accountID, "--json"},
			{"insights", "storage-overview", "--account", env.accountID},
			{"insights", "storage-overview", "--account", env.accountID, "--json"},
			{"insights", "duplicates", "--account", env.accountID, "--min-size", "1", "--page", "1"},
			{"insights", "duplicates", "--account", env.accountID, "--min-size", "1", "--page", "1", "--json"},
			{"insights", "patrols", "--account", env.accountID},
			{"insights", "patrols", "--account", env.accountID, "--json"},
		}
		for _, args := range readCmds {
			code, out, errOut := runCLI(t, env.serverURL, env.readKey, args...)
			if code != cli.ExitOK {
				t.Fatalf("insights read cmd %v failed: code=%d stderr=%q", args, code, errOut)
			}
			if args[len(args)-1] == "--json" {
				assertJSONValid(t, strings.Join(args, " "), out)
			}
		}

		// 验证 duplicates 文本输出包含重复分组。
		code, out, errOut := runCLI(t, env.serverURL, env.readKey, "insights", "duplicates", "--account", env.accountID, "--min-size", "1")
		if code != cli.ExitOK || !strings.Contains(out, "TotalGroups=1") {
			t.Fatalf("insights duplicates expected TotalGroups=1, got code=%d out=%q err=%q", code, out, errOut)
		}

		// read Key 调用所有 insights 写命令必须返回 ExitAuth (3)。
		writeCmds := [][]string{
			{"insights", "snapshot-start", "--account", env.accountID, "--cid", "0", "--mode", "paged_bfs"},
			{"insights", "compare-start", "--account", env.accountID, "--local-root", env.sourceDir},
			{"insights", "naming-start", "--source-type", "remote_snapshot", "--account", env.accountID},
			{"insights", "patrol-run", "--id", env.patrolID},
		}
		for _, args := range writeCmds {
			code, _, errOut = runCLI(t, env.serverURL, env.readKey, args...)
			if code != cli.ExitAuth {
				t.Fatalf("insights write cmd %v with read key expected ExitAuth(3), got %d stderr=%q", args, code, errOut)
			}
		}

		// operate Key 成功发起快照、离线比对、命名体检与巡检。
		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "insights", "compare-start", "--account", env.accountID, "--local-root", env.sourceDir, "--json")
		if code != cli.ExitOK {
			t.Fatalf("insights compare-start(operate) failed: code=%d stderr=%q", code, errOut)
		}
		assertJSONValid(t, "insights compare-start --json", out)

		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "insights", "naming-start", "--source-type", "remote_snapshot", "--account", env.accountID)
		if code != cli.ExitOK || !strings.Contains(out, "Run ID") {
			t.Fatalf("insights naming-start(operate) failed: code=%d out=%q err=%q", code, out, errOut)
		}

		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "insights", "snapshot-start", "--account", env.accountID, "--cid", "0", "--mode", "paged_bfs")
		if code != cli.ExitOK || !strings.Contains(out, "Snapshot ID") {
			t.Fatalf("insights snapshot-start(operate) failed: code=%d out=%q err=%q", code, out, errOut)
		}

		// 等快照快速完成后再触发巡检，避免同账号快照并发冲突。
		waitUntil(t, 5*time.Second, func() bool {
			c, o, _ := runCLI(t, env.serverURL, env.readKey, "insights", "summary", "--account", env.accountID, "--json")
			if c != cli.ExitOK {
				return false
			}
			var sum insightsmod.Summary
			return json.Unmarshal([]byte(o), &sum) == nil && sum.ActiveSnapshots == 0
		})

		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "insights", "patrol-run", "--id", env.patrolID, "--json")
		if code != cli.ExitOK {
			t.Fatalf("insights patrol-run(operate) failed: code=%d stderr=%q", code, errOut)
		}
		assertJSONValid(t, "insights patrol-run --json", out)
	})

	// -------------------------------------------------------------------------
	// 5. download（storage-status / list / get / items / create / from-compare / pause / resume / cancel）
	// -------------------------------------------------------------------------
	t.Run("download", func(t *testing.T) {
		code, out, errOut := runCLI(t, env.serverURL, env.readKey, "download", "storage-status")
		if code != cli.ExitOK || !strings.Contains(out, "Isolated:") || !strings.Contains(out, "yes") {
			t.Fatalf("download storage-status failed: code=%d out=%q err=%q", code, out, errOut)
		}
		code, out, errOut = runCLI(t, env.serverURL, env.readKey, "download", "storage-status", "--json")
		if code != cli.ExitOK {
			t.Fatalf("download storage-status --json failed: code=%d err=%q", code, errOut)
		}
		assertJSONValid(t, "download storage-status --json", out)

		// read Key 触发 download 写命令必须返回 ExitAuth (3)。
		for _, args := range [][]string{
			{"download", "create", "--account", env.accountID, "--source", "file", "--pick-code", "pc_readme_01", "--file-name", "readme.txt"},
			{"download", "from-compare", "--run", env.compareRunID},
			{"download", "pause", "--id", "nonexistent"},
			{"download", "resume", "--id", "nonexistent"},
			{"download", "cancel", "--id", "nonexistent"},
		} {
			code, _, errOut = runCLI(t, env.serverURL, env.readKey, args...)
			if code != cli.ExitAuth {
				t.Fatalf("download write cmd %v with read key expected ExitAuth(3), got %d stderr=%q", args, code, errOut)
			}
		}

		// operate Key 创建单文件校验补全下载（通过 SHA-1 校验原子落盘）。
		code, out, errOut = runCLI(t, env.serverURL, env.operateKey,
			"download", "create",
			"--account", env.accountID,
			"--source", "file",
			"--pick-code", "pc_readme_01",
			"--file-name", "verified_cli.bin",
			"--expected-size", fmt.Sprintf("%d", len(env.filePayload)),
			"--expected-sha1", env.fileSHA1,
			"--dest-subdir", "cli-single",
			"--conflict-policy", "skip_and_record",
			"--rate-limit-kbps", "0",
			"--json",
		)
		if code != cli.ExitOK {
			t.Fatalf("download create(file) failed: code=%d stderr=%q", code, errOut)
		}
		var createResp struct {
			Task download.Task `json:"task"`
		}
		if err := json.Unmarshal([]byte(out), &createResp); err != nil || createResp.Task.ID == "" {
			t.Fatalf("parse download create response failed: %v out=%s", err, out)
		}

		// 等单文件下载完成并校验落盘内容与 get / items / list 命令。
		waitUntil(t, 5*time.Second, func() bool {
			c, o, _ := runCLI(t, env.serverURL, env.readKey, "download", "get", "--id", createResp.Task.ID, "--json")
			if c != cli.ExitOK {
				return false
			}
			var r struct {
				Task download.Task `json:"task"`
			}
			return json.Unmarshal([]byte(o), &r) == nil && r.Task.Status == download.TaskStatusCompleted
		})

		gotBytes, err := os.ReadFile(filepath.Join(env.downloadDir, "cli-single", "verified_cli.bin"))
		if err != nil || !bytes.Equal(gotBytes, env.filePayload) {
			t.Fatalf("downloaded file mismatch: err=%v got=%q", err, string(gotBytes))
		}

		for _, readCmd := range [][]string{
			{"download", "list", "--account", env.accountID},
			{"download", "list", "--account", env.accountID, "--json"},
			{"download", "get", "--id", createResp.Task.ID},
			{"download", "items", "--id", createResp.Task.ID},
			{"download", "items", "--id", createResp.Task.ID, "--json"},
		} {
			code, out, errOut = runCLI(t, env.serverURL, env.readKey, readCmd...)
			if code != cli.ExitOK {
				t.Fatalf("download read cmd %v failed: code=%d stderr=%q", readCmd, code, errOut)
			}
			if readCmd[len(readCmd)-1] == "--json" {
				assertJSONValid(t, strings.Join(readCmd, " "), out)
			}
		}

		// operate Key 创建云端目录补全下载任务（--source dir）。
		code, out, errOut = runCLI(t, env.serverURL, env.operateKey,
			"download", "create",
			"--account", env.accountID,
			"--source", "dir",
			"--cid", "1001",
			"--use-cache=false",
			"--dest-subdir", "cli-dir",
			"--conflict-policy", "skip_and_record",
			"--json",
		)
		if code != cli.ExitOK {
			t.Fatalf("download create(dir) failed: code=%d stderr=%q", code, errOut)
		}
		assertJSONValid(t, "download create(dir) --json", out)

		// operate Key 通过 from-compare 创建补全下载任务。
		code, out, errOut = runCLI(t, env.serverURL, env.operateKey,
			"download", "from-compare",
			"--run", env.compareRunID,
			"--dest-subdir", "cli-compare",
			"--conflict-policy", "rename_with_suffix",
		)
		if code != cli.ExitOK || !strings.Contains(out, "compare_remote_only") {
			t.Fatalf("download from-compare failed: code=%d out=%q err=%q", code, out, errOut)
		}

		// operate Key 创建慢速任务以验证 pause -> resume -> cancel 完整状态机。
		code, out, errOut = runCLI(t, env.serverURL, env.operateKey,
			"download", "create",
			"--account", env.accountID,
			"--source", "file",
			"--pick-code", "pc_slow_pause",
			"--file-name", "slow.bin",
			"--expected-sha1", env.fileSHA1,
			"--dest-subdir", "cli-slow",
			"--json",
		)
		if code != cli.ExitOK {
			t.Fatalf("download create(slow) failed: code=%d stderr=%q", code, errOut)
		}
		var slowResp struct {
			Task download.Task `json:"task"`
		}
		if err := json.Unmarshal([]byte(out), &slowResp); err != nil {
			t.Fatalf("parse slow create resp: %v", err)
		}
		// 暂停 -> 恢复 -> 取消。
		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "download", "pause", "--id", slowResp.Task.ID, "--json")
		if code != cli.ExitOK {
			t.Fatalf("download pause failed: code=%d stderr=%q", code, errOut)
		}
		assertJSONValid(t, "download pause --json", out)

		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "download", "resume", "--id", slowResp.Task.ID)
		if code != cli.ExitOK || !strings.Contains(out, slowResp.Task.ID) {
			t.Fatalf("download resume failed: code=%d out=%q err=%q", code, out, errOut)
		}

		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "download", "cancel", "--id", slowResp.Task.ID, "--json")
		if code != cli.ExitOK {
			t.Fatalf("download cancel failed: code=%d stderr=%q", code, errOut)
		}
		assertJSONValid(t, "download cancel --json", out)
		env.releaseSlow()
	})

	// -------------------------------------------------------------------------
	// 6. offline（summary / quota / submit / list / remote / sync）
	// -------------------------------------------------------------------------
	t.Run("offline", func(t *testing.T) {
		// read Key 提交/同步必须返回 ExitAuth (3)。
		code, _, errOut := runCLI(t, env.serverURL, env.readKey, "offline", "submit", "--account", env.accountID, "--url", "https://files.example.com/a.iso")
		if code != cli.ExitAuth {
			t.Fatalf("offline submit(read) expected ExitAuth(3), got %d stderr=%q", code, errOut)
		}
		code, _, errOut = runCLI(t, env.serverURL, env.readKey, "offline", "sync", "--account", env.accountID)
		if code != cli.ExitAuth {
			t.Fatalf("offline sync(read) expected ExitAuth(3), got %d stderr=%q", code, errOut)
		}

		// operate Key 使用重复 --url 与 --url-file 提交。
		urlFile := filepath.Join(t.TempDir(), "batch.txt")
		if err := os.WriteFile(urlFile, []byte("magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01\n"), 0o600); err != nil {
			t.Fatalf("write urlFile: %v", err)
		}
		code, out, errOut := runCLI(t, env.serverURL, env.operateKey,
			"offline", "submit",
			"--account", env.accountID,
			"--cid", "0",
			"--url", "https://files.example.com/demo.tar.gz?token=hidden_secret",
			"--url-file", urlFile,
		)
		if code != cli.ExitOK || !strings.Contains(out, "Submitted:") || !strings.Contains(out, "2") {
			t.Fatalf("offline submit(operate) failed: code=%d out=%q err=%q", code, out, errOut)
		}
		if strings.Contains(out, "hidden_secret") {
			t.Fatalf("offline submit output leaked query token: %s", out)
		}

		code, out, errOut = runCLI(t, env.serverURL, env.operateKey, "offline", "sync", "--account", env.accountID, "--json")
		if code != cli.ExitOK {
			t.Fatalf("offline sync(operate) failed: code=%d stderr=%q", code, errOut)
		}
		assertJSONValid(t, "offline sync --json", out)

		for _, readCmd := range [][]string{
			{"offline", "summary", "--account", env.accountID},
			{"offline", "summary", "--account", env.accountID, "--json"},
			{"offline", "quota", "--account", env.accountID},
			{"offline", "quota", "--account", env.accountID, "--json"},
			{"offline", "list", "--account", env.accountID},
			{"offline", "list", "--account", env.accountID, "--json"},
			{"offline", "remote", "--account", env.accountID, "--page", "1"},
			{"offline", "remote", "--account", env.accountID, "--page", "1", "--json"},
		} {
			code, out, errOut = runCLI(t, env.serverURL, env.readKey, readCmd...)
			if code != cli.ExitOK {
				t.Fatalf("offline read cmd %v failed: code=%d stderr=%q", readCmd, code, errOut)
			}
			if readCmd[len(readCmd)-1] == "--json" {
				assertJSONValid(t, strings.Join(readCmd, " "), out)
			}
		}
	})

	// -------------------------------------------------------------------------
	// 7. mcp（内存 pipe 模拟 stdin/stdout 完整跑通 read & operate 权限矩阵与脱敏校验）
	// -------------------------------------------------------------------------
	t.Run("mcp stdio bridge", func(t *testing.T) {
		runMCPPipe := func(apiKey string, frames []string) (int, []string, string) {
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			var stderr bytes.Buffer

			var outBuf bytes.Buffer
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				_, _ = io.Copy(&outBuf, outR)
			}()

			writeDone := make(chan struct{})
			go func() {
				defer close(writeDone)
				defer func() { _ = inW.Close() }()
				for _, line := range frames {
					_, _ = io.WriteString(inW, line+"\n")
				}
			}()

			code := cli.Run(context.Background(), []string{
				"mcp", "--transport", "stdio", "--server", env.serverURL, "--api-key", apiKey,
			}, cli.IO{
				Stdin:  inR,
				Stdout: outW,
				Stderr: &stderr,
				Getenv: envLookup(nil),
			})
			_ = outW.Close()
			<-writeDone
			<-readDone

			rawOut := strings.TrimSpace(outBuf.String())
			if apiKey != "" && (strings.Contains(rawOut, apiKey) || strings.Contains(stderr.String(), apiKey)) {
				t.Fatalf("MCP stdio leaked plaintext API key! stdout=%q stderr=%q", rawOut, stderr.String())
			}
			var lines []string
			if rawOut != "" {
				lines = strings.Split(rawOut, "\n")
			}
			return code, lines, stderr.String()
		}

		// 7a. read Key：initialize -> notifications/initialized -> tools/list(11) -> tools/call(read ok) -> tools/call(operate denied)
		code, lines, errOut := runMCPPipe(env.readKey, []string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"cli-test","version":"1.0"}}}`,
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"deck_get_status","arguments":{}}}`,
			`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"deck_trigger_sync","arguments":{"job_id":"` + env.syncJobID + `"}}}`,
		})
		if code != cli.ExitOK || errOut != "" {
			t.Fatalf("mcp(read) failed: code=%d stderr=%q", code, errOut)
		}
		if len(lines) != 4 {
			t.Fatalf("mcp(read) expected 4 JSON-RPC stdout lines, got %d: %v", len(lines), lines)
		}

		var respInit, respList, respStatus, respDenied mcp.Response
		for i, dst := range []*mcp.Response{&respInit, &respList, &respStatus, &respDenied} {
			if err := json.Unmarshal([]byte(lines[i]), dst); err != nil {
				t.Fatalf("mcp(read) stdout line %d invalid JSON-RPC: %v (%s)", i, err, lines[i])
			}
		}
		if respInit.Error != nil || respList.Error != nil || respStatus.Error != nil {
			t.Fatalf("unexpected MCP read errors: init=%+v list=%+v status=%+v", respInit.Error, respList.Error, respStatus.Error)
		}
		rawList, _ := json.Marshal(respList.Result)
		var listRes mcp.ToolsListResult
		_ = json.Unmarshal(rawList, &listRes)
		if len(listRes.Tools) != 11 {
			t.Fatalf("mcp(read) expected 11 read-only tools, got %d", len(listRes.Tools))
		}
		if respDenied.Error == nil || respDenied.Error.Code != mcp.ErrCodeForbidden {
			t.Fatalf("mcp(read) calling operate tool expected ErrCodeForbidden (-32003), got %+v", respDenied)
		}

		// 7b. operate Key：tools/list(17) -> tools/call(operate ok)
		code, lines, errOut = runMCPPipe(env.operateKey, []string{
			`{"jsonrpc":"2.0","id":10,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"cli-op","version":"1.0"}}}`,
			`{"jsonrpc":"2.0","id":11,"method":"tools/list"}`,
			`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"deck_submit_offline_task","arguments":{"account_id":"` + env.accountID + `","url":"https://files.example.com/mcp-op.bin"}}}`,
		})
		if code != cli.ExitOK || errOut != "" {
			t.Fatalf("mcp(operate) failed: code=%d stderr=%q", code, errOut)
		}
		if len(lines) != 3 {
			t.Fatalf("mcp(operate) expected 3 stdout lines, got %d", len(lines))
		}
		var opListResp, opCallResp mcp.Response
		_ = json.Unmarshal([]byte(lines[1]), &opListResp)
		_ = json.Unmarshal([]byte(lines[2]), &opCallResp)
		rawOpList, _ := json.Marshal(opListResp.Result)
		var opList mcp.ToolsListResult
		_ = json.Unmarshal(rawOpList, &opList)
		if len(opList.Tools) != 17 {
			t.Fatalf("mcp(operate) expected 17 tools, got %d", len(opList.Tools))
		}
		if opCallResp.Error != nil {
			t.Fatalf("mcp(operate) tool call failed: %+v", opCallResp.Error)
		}

		// 7c. 无效 API Key：stderr 报 401 且绝不回显明文 Key，stdout 返回规范 JSON-RPC -32001 错误帧。
		badKey := "dk_live_bad_mcp_stdio_secret_778899"
		code, lines, errOut = runMCPPipe(badKey, []string{
			`{"jsonrpc":"2.0","id":99,"method":"ping"}`,
		})
		if code != cli.ExitOK {
			t.Fatalf("mcp(badKey) expected clean EOF exit after forwarding error frame, got code=%d", code)
		}
		if !strings.Contains(errOut, "HTTP 401") {
			t.Fatalf("mcp(badKey) expected HTTP 401 diagnostic on stderr, got %q", errOut)
		}
		if len(lines) != 1 {
			t.Fatalf("mcp(badKey) expected 1 JSON-RPC error line on stdout, got %d", len(lines))
		}
		var badResp mcp.Response
		if err := json.Unmarshal([]byte(lines[0]), &badResp); err != nil {
			t.Fatalf("mcp(badKey) stdout not valid JSON-RPC: %v", err)
		}
		if badResp.Error == nil || badResp.Error.Code != mcp.ErrCodeUnauthorized {
			t.Fatalf("mcp(badKey) expected -32001 error, got %+v", badResp)
		}

		// 7d. 活跃会话收到至少一帧响应后，在 stdin 保持打开状态下取消 ctx，必须立刻静默正常退出（退出码 0、stderr 为空）。
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		t.Cleanup(func() {
			_ = inW.Close()
			_ = inR.Close()
			_ = outR.Close()
		})

		ctxCancel, cancel := context.WithCancel(context.Background())
		defer cancel()

		var stderrCancel bytes.Buffer
		doneCode := make(chan int, 1)
		go func() {
			defer func() { _ = outW.Close() }()
			doneCode <- cli.Run(ctxCancel, []string{
				"mcp", "--transport", "stdio", "--server", env.serverURL, "--api-key", env.readKey,
			}, cli.IO{
				Stdin:  inR,
				Stdout: outW,
				Stderr: &stderrCancel,
				Getenv: envLookup(nil),
			})
		}()

		if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":77,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"cancel-test","version":"1.0"}}}`+"\n"); err != nil {
			t.Fatalf("write initialize frame: %v", err)
		}
		outReader := bufio.NewReader(outR)
		initLine, err := outReader.ReadString('\n')
		if err != nil {
			t.Fatalf("read initialize response: %v", err)
		}
		var initResp mcp.Response
		if err := json.Unmarshal([]byte(strings.TrimSpace(initLine)), &initResp); err != nil || initResp.Error != nil {
			t.Fatalf("unexpected initialize response before cancel: err=%v resp=%+v line=%q", err, initResp, initLine)
		}

		// 此时 inW 仍保持打开，触发取消。
		cancel()

		select {
		case exitCode := <-doneCode:
			if exitCode != cli.ExitOK {
				t.Fatalf("mcp active session cancel expected ExitOK(0), got %d stderr=%q", exitCode, stderrCancel.String())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("mcp active session hung after ctx cancel while stdin remained open")
		}
		if stderrCancel.Len() != 0 {
			t.Fatalf("expected empty stderr after clean cancel, got %q", stderrCancel.String())
		}
		extra, _ := io.ReadAll(outReader)
		if len(bytes.TrimSpace(extra)) != 0 {
			t.Fatalf("expected no trailing stdout bytes after clean cancel, got %q", string(extra))
		}
	})
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}

// 使用与 REST、MCP 相同的真实路由和模拟网盘。测试准备完成后只通过 CLI 访问服务。
func fileOpsEnv(t *testing.T, enabled bool) (*fileopstest.Env, string) {
	t.Helper()
	env := fileopstest.New(t, enabled)
	if _, err := env.Auth.SetupAdmin(t.Context(), "admin", "ExampleOnly-Setup!"); err != nil {
		t.Fatal(err)
	}
	if enabled {
		_, err := env.Ops.UpdatePolicy(t.Context(), fileops.ActorAuth{IsAdmin: true}, "demo", fileops.UpdatePolicyRequest{
			Policy: fileops.Policy{Enabled: true, AllowedRootCIDs: []string{"10"},
				AllowedActions: []string{"mkdir", "move", "rename", "move_and_rename"}, AllowRecycle: true},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	_, key, err := env.Auth.CreateAPIKey(t.Context(), authweb.CreateAPIKeyInput{
		Name: "demo", Scopes: []authweb.Scope{authweb.ScopeCloudOrganize, authweb.ScopeCloudRecycle},
		FileOpsGrant: &authweb.FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"10"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return env, key
}

func TestFileOpsIntegration(t *testing.T) {
	for _, mode := range []string{"table", "json"} {
		t.Run(mode, func(t *testing.T) {
			env, key := fileOpsEnv(t, true)
			run := func(jsonMode bool, args ...string) string {
				t.Helper()
				if jsonMode {
					args = append(args, "--json")
				}
				code, out, diag := runCLI(t, env.URL, key, append([]string{"fileops"}, args...)...)
				if code != cli.ExitOK || diag != "" || out == "" || strings.Contains(out, "sample-hidden") {
					t.Fatalf("%s 退出码 %d，错误 %q，输出 %q", args[0], code, diag, out)
				}
				if jsonMode {
					assertJSONValid(t, args[0], out)
				}
				return out
			}
			check := func(args []string, fields ...string) {
				t.Helper()
				out := run(mode == "json", args...)
				for _, field := range fields {
					if !strings.Contains(strings.ToLower(out), strings.ToLower(field)) {
						t.Fatalf("%s 缺少 %q，输出 %q", args[0], field, out)
					}
				}
			}
			preview := func(args []string) fileops.Plan {
				t.Helper()
				var p fileops.Plan
				if err := json.Unmarshal([]byte(run(true, args...)), &p); err != nil || p.Status != "previewed" || p.ID == "" {
					t.Fatalf("预览不完整 %+v，错误 %v", p, err)
				}
				return p
			}
			check([]string{"inspect", "--account-id", "demo", "--file-id", "21"},
				"demo-cut.mkv", "parent_cid", "ancestors", "raw", "42", "checksum_available", "false", "openapi", "allowed_operations", "move", "unavailable_reasons")
			compare := []string{"preview", "--account-id", "demo", "--compare-run", "batch", "--item-ids", "7", "--target-root-cid", "12"}
			cancelled := preview(compare)
			if len(cancelled.Items) != 1 || cancelled.Items[0].TargetName != "preview.mkv" || cancelled.Items[0].FileID != "21" {
				t.Fatal("比对预览没有正确绑定显式选择")
			}
			check([]string{"cancel", "--plan-id", cancelled.ID}, cancelled.ID, "cancelled")
			file := fileOpsItemsFile(t, `[
				{"action":"move_and_rename","file_id":"21","target_root_cid":"12","target_rel_path":"Season 01/episode.mkv"},
				{"action":"recycle","file_id":"22"}
			]`)
			args := []string{"preview", "--account-id", "demo", "--items-file", file, "--idempotency-key", "example-plan"}
			p := preview(args)
			if p.RecycleCount != 1 || len(p.Items) != 2 || len(p.PlannedMkdirs) != 1 || len(p.PreservedSiblings) != 1 {
				t.Fatalf("预览错误 %+v", p)
			}
			check(args, p.ID, p.PlanDigest, p.ExpiresAt, "openapi", "planned_mkdirs", "Season 01", "demo-cut.mkv", "episode.mkv", "preserved_siblings")
			if mode == "table" {
				check(args, "115deck fileops execute --plan-id "+p.ID+" --digest "+p.PlanDigest+" --confirm --confirm-recycle --recycle-count 1")
			}
			check([]string{"list", "--account-id", "demo", "--status", "previewed", "--limit", "1"},
				p.ID, "previewed", "openapi", "succeeded", "skipped", "failed", "needs_manual", "reverted")
			execute := []string{"execute", "--plan-id", p.ID, "--digest", p.PlanDigest, "--confirm"}
			code, out, diag := runCLI(t, env.URL, key, append([]string{"fileops"}, execute...)...)
			if code != cli.ExitError || out != "" || !strings.Contains(diag, "recycle_confirmation_required") || env.Writes() != 0 {
				t.Fatalf("预览、取消和未确认回收均不得写入云端，退出码 %d，错误 %q", code, diag)
			}

			status := []string{"status", "--plan-id", p.ID}
			waitPlan := func(want string, successes, failures, writes int) {
				t.Helper()
				var got fileops.Plan
				waitUntil(t, 5*time.Second, func() bool {
					if err := json.Unmarshal([]byte(run(true, status...)), &got); err != nil {
						t.Fatal(err)
					}
					return got.Status != "running"
				})
				if got.Status != want || got.SucceededCount != successes || got.FailedCount != failures || env.Writes() != writes {
					t.Fatalf("计划结果 %+v，写入次数 %d", got, env.Writes())
				}
			}
			env.FailNextRename()
			execute = append(execute, "--confirm-recycle", "--recycle-count", "1")
			check(execute, p.ID, "running", "succeeded", "failed")
			// 建目录、移动、第一次改名失败、回收。重复执行不会多写一次。
			waitPlan("completed_with_issues", 1, 1, 4)
			check(execute, "completed_with_issues")
			filter := append(status, "--items", "--status", "failed", "--page", "1", "--page-size", "1")
			check(filter, "failed", p.Items[0].ID, "demo-cut.mkv", "episode.mkv", "reason_code")
			if strings.Contains(run(mode == "json", filter...), p.Items[1].ID) {
				t.Fatal("失败筛选混入已回收条目")
			}
			check([]string{"retry-failed", "--plan-id", p.ID, "--confirm", "--idempotency-key", "example-retry"}, p.ID, "running")
			waitPlan("completed", 2, 0, 5)
			check(append(status, "--items"), p.Items[1].ID, "recycle_item_id", "71", "官方客户端")
			check([]string{"revert", "--plan-id", p.ID, "--item-id", p.Items[1].ID, "--confirm"}, p.Items[1].ID, "reverted")
			waitPlan("completed", 1, 0, 6)
			check(status, p.ID, "reverted")
		})
	}
}

func TestFileOpsIntegrationPermissions(t *testing.T) {
	env, key := fileOpsEnv(t, false)
	args := []string{"fileops", "preview", "--account-id", "demo", "--compare-run", "batch", "--item-ids", "8", "--target-root-cid", "10", "--action", "recycle"}
	code, out, diag := runCLI(t, env.URL, key, args...)
	if code != cli.ExitError || out != "" || !strings.Contains(diag, "fileops_disabled") || !strings.Contains(diag, "DECK_ENABLE_CLOUD_FILEOPS=false") {
		t.Fatalf("关闭时退出码 %d，错误 %q", code, diag)
	}
	for _, method := range [][]string{{"inspect", "--account-id", "demo", "--file-id", "21"}, {"list"}} {
		if code, _, diag := runCLI(t, env.URL, key, append([]string{"fileops"}, method...)...); code != cli.ExitOK {
			t.Fatalf("关闭时仍应允许查询，错误 %q", diag)
		}
	}
	env, _ = fileOpsEnv(t, true)
	for _, scope := range []authweb.Scope{authweb.ScopeRead, authweb.ScopeOperate} {
		_, legacy, err := env.Auth.CreateAPIKey(t.Context(), authweb.CreateAPIKeyInput{Name: string(scope), Scopes: []authweb.Scope{scope}})
		if err != nil {
			t.Fatal(err)
		}
		for _, cmd := range [][]string{
			args,
			{"fileops", "execute", "--plan-id", "demo", "--confirm", "--digest", strings.Repeat("a", 64)},
			{"fileops", "retry-failed", "--plan-id", "demo", "--confirm"},
			{"fileops", "cancel", "--plan-id", "demo"},
			{"fileops", "revert", "--plan-id", "demo", "--item-id", "item", "--confirm"},
		} {
			code, out, diag := runCLI(t, env.URL, legacy, cmd...)
			if code != cli.ExitAuth || out != "" || !strings.Contains(diag, "403 insufficient_scope") ||
				!strings.Contains(diag, "cloud_recycle") || !strings.Contains(diag, "cloud_organize") || env.Writes() != 0 {
				t.Fatalf("%s 调用 %s 退出码 %d，错误 %q", scope, cmd[1], code, diag)
			}
		}
	}
}
