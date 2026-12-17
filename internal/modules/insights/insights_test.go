package insights

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	"github.com/CosmoGao/115deck/internal/module"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

type fakeProvider struct {
	mu           sync.Mutex
	dirs         map[string][]provider.DirEntry
	listErr      error
	blockOnce    chan struct{}
	listEntered  chan struct{}
	enteredOnce  sync.Once
	channel      provider.ChannelType
}

func (f *fakeProvider) Capabilities() provider.Capabilities {
	ch := f.channel
	if ch == "" {
		ch = provider.ChannelOpenAPI
	}
	return provider.Capabilities{
		Channel:   ch,
		UserInfo:  true,
		ListDir:   true,
		ExportDir: ch == provider.ChannelCookie,
	}
}

func (f *fakeProvider) UserInfo(_ context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{UserID: "1001", UserName: "tester"}, nil
}

func (f *fakeProvider) ListDir(ctx context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	f.mu.Lock()
	blockCh := f.blockOnce
	enteredCh := f.listEntered
	err := f.listErr
	entries := append([]provider.DirEntry(nil), f.dirs[cid]...)
	ch := f.channel
	if ch == "" {
		ch = provider.ChannelOpenAPI
	}
	f.mu.Unlock()

	if enteredCh != nil {
		f.enteredOnce.Do(func() { close(enteredCh) })
	}
	if blockCh != nil {
		select {
		case <-blockCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	total := int64(len(entries))
	if offset >= total {
		return &provider.DirListing{CID: cid, Entries: []provider.DirEntry{}, Total: total, Offset: offset, Limit: limit, ChannelUsed: ch}, nil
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
		ChannelUsed: ch,
	}, nil
}

func (f *fakeProvider) Mkdir(_ context.Context, _, _ string) (*provider.MkdirResult, error) {
	return nil, provider.ErrUnsupportedCapability
}
func (f *fakeProvider) UploadInit(_ context.Context, _ provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return nil, provider.ErrUnsupportedCapability
}
func (f *fakeProvider) UploadResumeToken(_ context.Context, _ provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return nil, provider.ErrUnsupportedCapability
}

type fakeRuntime struct {
	mu               sync.Mutex
	db               *db.DB
	prov             provider.CloudProvider
	getErr           error
	guard            *risk.Guard
	authExpiredCalls int
}

func (r *fakeRuntime) GetProvider(_ context.Context, _ string) (provider.CloudProvider, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getErr != nil {
		return nil, r.getErr
	}
	return r.prov, nil
}

func (r *fakeRuntime) MarkAuthExpired(ctx context.Context, accountID, _, _ string) error {
	r.mu.Lock()
	r.authExpiredCalls++
	r.mu.Unlock()
	if r.db != nil {
		_, _ = r.db.ExecContext(ctx, `UPDATE accounts SET status = ? WHERE id = ?`, string(provider.StatusAuthExpired), accountID)
	}
	return nil
}

func (r *fakeRuntime) RiskGuard() *risk.Guard {
	return r.guard
}

type testEnv struct {
	db      *db.DB
	vault   *crypto.Vault
	bus     *events.MemoryBus
	guard   *risk.Guard
	prov    *fakeProvider
	runtime *fakeRuntime
	notify  *notify.Service
	mod     *Module
	router  *chi.Mux
	accID   string
}

func sha1Hex(data string) string {
	sum := sha1.Sum([]byte(data))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func setupInsightsTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(dir, "insights.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	accID := "acc-insights-1"
	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	if _, err := database.ExecContext(ctx, `
		INSERT INTO accounts (
			id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback,
			status, space_total, space_used, risk_reason, created_at, updated_at
		) VALUES (?, 'TestAccount', '1001', '', 'openapi_preferred', 1, 'active_openapi', 10000, 1000, '', ?, ?)`,
		accID, nowStr, nowStr,
	); err != nil {
		t.Fatalf("seed account: %v", err)
	}

	bus := events.NewMemoryBus()
	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 100,
		Burst:             50,
		FileInterval:      0,
		FileJitter:        0,
		EventBus:          bus,
	})

	dupContent := "duplicate-video-payload-123456"
	dupSHA := sha1Hex(dupContent)
	matchedContent := "matched-payload"
	matchedSHA := sha1Hex(matchedContent)
	now := time.Now().UTC()

	prov := &fakeProvider{
		channel: provider.ChannelOpenAPI,
		dirs: map[string][]provider.DirEntry{
			"0": {
				{FileID: "dir-media", ParentCID: "0", Name: "Media", IsDir: true},
				{FileID: "f-match", ParentCID: "0", Name: "matched.txt", Size: int64(len(matchedContent)), SHA1: matchedSHA, PickCode: "pc-match", UpdatedAt: now.Add(-10 * 24 * time.Hour)},
				{FileID: "f-dup-1", ParentCID: "0", Name: "movie_copy1.mkv", Size: int64(len(dupContent)), SHA1: dupSHA, PickCode: "pc-dup1", UpdatedAt: now.Add(-40 * 24 * time.Hour)},
			},
			"dir-media": {
				{FileID: "f-dup-2", ParentCID: "dir-media", Name: "movie_copy2.mkv", Size: int64(len(dupContent)), SHA1: dupSHA, PickCode: "pc-dup2", UpdatedAt: now.Add(-400 * 24 * time.Hour)},
				{FileID: "f-remote-bad", ParentCID: "dir-media", Name: " trailing_space.txt ", Size: 5, SHA1: sha1Hex("12345"), PickCode: "pc-bad", UpdatedAt: now.Add(-1200 * 24 * time.Hour)},
			},
		},
	}

	rt := &fakeRuntime{db: database, prov: prov, guard: guard}
	snapSvc := snapshot.NewService(snapshot.ServiceConfig{
		DB:               database,
		Accounts:         rt,
		EventBus:         bus,
		ProgressThrottle: -1,
	})
	cmpSvc := compare.NewService(compare.ServiceConfig{
		DB:       database,
		EventBus: bus,
		CheckMountFunc: func(localRoot string) syncmod.MountCheckResult {
			return syncmod.MountCheckResult{
				Path:                  localRoot,
				ResolvedPath:          localRoot,
				Exists:                true,
				IsDir:                 true,
				Status:                "ro",
				ReadOnly:              true,
				SourceWritableWarning: false,
				Message:               "ro mock",
			}
		},
	})
	namingSvc := naming.NewService(naming.ServiceConfig{
		DB:       database,
		EventBus: bus,
	})
	storageSvc := storage.NewService(storage.ServiceConfig{
		DB: database,
	})

	notifyCtx, notifyCancel := context.WithCancel(context.Background())
	t.Cleanup(notifyCancel)
	notifySvc := notify.NewService(notify.ServiceConfig{
		DB:       database,
		Vault:    vault,
		EventBus: bus,
	})
	notifySvc.Start(notifyCtx)

	mod := NewModule(Config{
		DB:        database,
		Accounts:  rt,
		Snapshots: snapSvc,
		Compares:  cmpSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		EventBus:  bus,
		CheckMountFunc: func(localRoot string) syncmod.MountCheckResult {
			return syncmod.MountCheckResult{
				Path:                  localRoot,
				ResolvedPath:          localRoot,
				Exists:                true,
				IsDir:                 true,
				Status:                "ro",
				ReadOnly:              true,
				SourceWritableWarning: false,
				Message:               "ro mock",
			}
		},
	})
	if _, err := mod.Start(ctx); err != nil {
		t.Fatalf("mod.Start: %v", err)
	}
	t.Cleanup(func() { mod.Stop(context.Background()) })

	r := chi.NewRouter()
	reg := module.NewRegistry()
	if err := reg.Register(mod); err != nil {
		t.Fatalf("registry.Register: %v", err)
	}
	reg.MountRoutes(r)

	return &testEnv{
		db:      database,
		vault:   vault,
		bus:     bus,
		guard:   guard,
		prov:    prov,
		runtime: rt,
		notify:  notifySvc,
		mod:     mod,
		router:  r,
		accID:   accID,
	}
}

func doModReq(t *testing.T, r http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestModuleMetaAndReadOnlySurface(t *testing.T) {
	env := setupInsightsTestEnv(t)
	meta := env.mod.Meta()
	if meta.ID != "insights" || meta.Version != "0.2.0" || !meta.Enabled {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if len(meta.RequiredCapabilities) != 0 {
		t.Fatalf("expected empty required capabilities, got %+v", meta.RequiredCapabilities)
	}
	if len(meta.ProvidedCapabilities) != 2 || meta.ProvidedCapabilities[0] != module.CapInsights || meta.ProvidedCapabilities[1] != module.CapExportDir {
		t.Fatalf("unexpected provided capabilities: %+v", meta.ProvidedCapabilities)
	}

	// 云端只读审计红线：严禁暴露任何云端文件删除/移动/重命名路由。
	forbidden := []struct {
		method string
		path   string
	}{
		{http.MethodDelete, "/modules/insights/storage/duplicates"},
		{http.MethodPost, "/modules/insights/storage/delete"},
		{http.MethodDelete, "/modules/insights/snapshots/123"},
		{http.MethodPost, "/modules/insights/naming/audits/123/apply"},
	}
	for _, tc := range forbidden {
		rec := doModReq(t, env.router, tc.method, tc.path, nil)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("expected 404/405 for forbidden cloud-write route %s %s, got %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestPatrolCRUDCronHotReloadAndMountCheck(t *testing.T) {
	env := setupInsightsTestEnv(t)
	srcDir := t.TempDir()

	// 参数校验：缺 name、非法 cron、非法 snapshot_mode、不存在的 account_id。
	if rec := doModReq(t, env.router, http.MethodPost, "/modules/insights/patrols", map[string]any{
		"account_id":    env.accID,
		"name":          "",
		"schedule_cron": "0 3 * * *",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty name, got %d", rec.Code)
	}
	if rec := doModReq(t, env.router, http.MethodPost, "/modules/insights/patrols", map[string]any{
		"account_id":    env.accID,
		"name":          "BadCron",
		"schedule_cron": "not-a-cron",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad cron, got %d", rec.Code)
	}
	if rec := doModReq(t, env.router, http.MethodPost, "/modules/insights/patrols", map[string]any{
		"account_id":    env.accID,
		"name":          "BadMode",
		"schedule_cron": "@daily",
		"snapshot_mode": "invalid_mode",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid snapshot_mode, got %d", rec.Code)
	}
	if rec := doModReq(t, env.router, http.MethodPost, "/modules/insights/patrols", map[string]any{
		"account_id":    "missing-account",
		"name":          "MissingAcc",
		"schedule_cron": "@daily",
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing account, got %d", rec.Code)
	}

	// 合法创建（含 local_root）：返回 source_mount 且即时注册内存 Cron。
	rec := doModReq(t, env.router, http.MethodPost, "/modules/insights/patrols", map[string]any{
		"account_id":    env.accID,
		"name":          "夜间盘库巡检",
		"schedule_cron": "0 3 * * *",
		"snapshot_mode": "auto",
		"local_root":    srcDir,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create patrol failed: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Patrol PatrolScheduleView `json:"patrol"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal patrol: %v", err)
	}
	pid := created.Patrol.ID
	if created.Patrol.SourceMount == nil || created.Patrol.SourceMount.Status != "ro" || created.Patrol.SourceWritableWarning {
		t.Fatalf("expected ro source_mount in patrol view, got %+v", created.Patrol.SourceMount)
	}
	if !env.mod.Patrol().hasCronEntry(pid) {
		t.Fatal("expected cron entry registered upon creation")
	}

	// 更新为 disabled：即时移除 Cron。
	rec = doModReq(t, env.router, http.MethodPatch, "/modules/insights/patrols/"+pid, map[string]any{
		"enabled":       false,
		"schedule_cron": "@weekly",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch patrol failed: %d %s", rec.Code, rec.Body.String())
	}
	if env.mod.Patrol().hasCronEntry(pid) {
		t.Fatal("expected cron entry removed when disabled")
	}

	// 重新启用并拒绝尝试修改 account_id（DisallowUnknownFields）。
	if badRec := doModReq(t, env.router, http.MethodPut, "/modules/insights/patrols/"+pid, map[string]any{
		"account_id": "another",
		"enabled":    true,
	}); badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting immutable account_id on update, got %d", badRec.Code)
	}

	rec = doModReq(t, env.router, http.MethodPut, "/modules/insights/patrols/"+pid, map[string]any{
		"enabled":       true,
		"schedule_cron": "30 4 * * *",
	})
	if rec.Code != http.StatusOK || !env.mod.Patrol().hasCronEntry(pid) {
		t.Fatalf("re-enable patrol failed: %d cron=%v", rec.Code, env.mod.Patrol().hasCronEntry(pid))
	}

	// 查询列表与详情。
	rec = doModReq(t, env.router, http.MethodGet, "/modules/insights/patrols?account_id="+env.accID, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), pid) {
		t.Fatalf("list patrols failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doModReq(t, env.router, http.MethodGet, "/modules/insights/patrols/"+pid, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "30 4 * * *") {
		t.Fatalf("get patrol failed: %d %s", rec.Code, rec.Body.String())
	}

	// 删除并确认注销 Cron。
	rec = doModReq(t, env.router, http.MethodDelete, "/modules/insights/patrols/"+pid, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete patrol failed: %d %s", rec.Code, rec.Body.String())
	}
	if env.mod.Patrol().hasCronEntry(pid) {
		t.Fatal("expected cron entry removed upon deletion")
	}
	if rec := doModReq(t, env.router, http.MethodGet, "/modules/insights/patrols/"+pid, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", rec.Code)
	}
}

func TestPatrolPipelineOrchestrationRedactedNotifyAndFilters(t *testing.T) {
	env := setupInsightsTestEnv(t)
	ctx := context.Background()

	// 准备包含隐私文件名与命名问题的本地只读源目录。
	srcDir := filepath.Join(t.TempDir(), "secret_nas_family_vault")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir srcDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "matched.txt"), []byte("matched-payload"), 0o644); err != nil {
		t.Fatalf("write matched: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "private_tax_2026_only_local.pdf"), []byte("tax-secret"), 0o644); err != nil {
		t.Fatalf("write local_only: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, " leading_bad_private_doc.txt"), []byte("bad-name"), 0o644); err != nil {
		t.Fatalf("write bad name: %v", err)
	}

	// 启动模拟 Webhook 接收端以捕获脱敏巡检通知正文。
	received := make(chan string, 8)
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		received <- string(raw)
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	if _, err := env.notify.CreateChannel(ctx, notify.CreateChannelInput{
		Name:        "PatrolHook",
		ChannelType: notify.ChannelWebhook,
		WebhookURL:  whSrv.URL + "/hook/secret-token-xyz",
		Events:      []string{notify.EventInsightsPatrol},
	}); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	// 订阅事件总线，校验巡检事件脱敏铁律。
	evCh, unsub := env.bus.Subscribe(ctx, 64)
	defer unsub()

	sched, err := env.mod.Patrol().CreatePatrol(ctx, CreatePatrolInput{
		AccountID:    env.accID,
		Name:         "每周全家盘库",
		ScheduleCron: "0 2 * * 0",
		LocalRoot:    srcDir,
	})
	if err != nil {
		t.Fatalf("CreatePatrol: %v", err)
	}

	run, err := env.mod.Patrol().RunPatrolSync(ctx, sched.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunPatrolSync: %v", err)
	}
	if run.Status != PatrolStatusCompleted {
		t.Fatalf("expected completed patrol run, got %+v", run)
	}
	if run.SnapshotID == "" || run.CompareRunID == "" || run.NamingRunID == "" {
		t.Fatalf("expected snapshot/compare/naming run IDs populated, got %+v", run)
	}
	if run.TotalFiles != 4 || run.DuplicateGroups != 1 || run.ReclaimableBytes <= 0 {
		t.Fatalf("unexpected storage metrics in patrol run: %+v", run)
	}
	if run.LocalOnlyCount < 2 || run.NamingIssueCount < 1 {
		t.Fatalf("unexpected compare/naming metrics in patrol run: %+v", run)
	}
	if run.Summary == nil || !run.Summary.CompareExecuted || !run.Summary.NamingExecuted || !run.Summary.StorageExecuted || !run.Summary.HasIssues {
		t.Fatalf("unexpected patrol summary: %+v", run.Summary)
	}

	// 确认脱敏通知送达 Webhook，且严格不含宿主机目录、隐私文件名或相对路径。
	select {
	case body := <-received:
		for _, forbidden := range []string{srcDir, "secret_nas_family_vault", "private_tax_2026_only_local.pdf", "leading_bad_private_doc.txt", "movie_copy1.mkv", "secret-token-xyz"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("patrol notification leaked sensitive string %q! body=%s", forbidden, body)
			}
		}
		if !strings.Contains(body, "insights_patrol") || !strings.Contains(body, "每周全家盘库") {
			t.Fatalf("unexpected patrol notification payload: %s", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for patrol notification delivery")
	}

	// 校验总线事件也零敏感路径/文件名泄露。
	gotUpdated, gotCompleted := false, false
drain:
	for {
		select {
		case ev := <-evCh:
			if ev.Type == EventPatrolUpdated || ev.Type == notify.BusEventInsightsPatrolCompleted {
				raw, _ := json.Marshal(ev)
				s := string(raw)
				for _, forbidden := range []string{srcDir, "secret_nas_family_vault", "private_tax_2026_only_local.pdf", "leading_bad_private_doc.txt"} {
					if strings.Contains(s, forbidden) {
						t.Fatalf("bus event %s leaked sensitive string %q: %s", ev.Type, forbidden, s)
					}
				}
				if ev.Type == EventPatrolUpdated {
					gotUpdated = true
				}
				if ev.Type == notify.BusEventInsightsPatrolCompleted {
					gotCompleted = true
				}
			}
		default:
			break drain
		}
	}
	if !gotUpdated || !gotCompleted {
		t.Fatalf("expected patrol_updated=%v and patrol_completed=%v on event bus", gotUpdated, gotCompleted)
	}

	// 测试 notify_only_on_issues=true 在无任何问题时不发送完成通知。
	env.prov.mu.Lock()
	env.prov.dirs = map[string][]provider.DirEntry{
		"0": {
			{FileID: "f-clean", ParentCID: "0", Name: "clean.txt", Size: 5, SHA1: sha1Hex("clean")},
		},
	}
	env.prov.mu.Unlock()

	onlyIssues := true
	runCmpFalse := false
	cleanSched, err := env.mod.Patrol().CreatePatrol(ctx, CreatePatrolInput{
		AccountID:          env.accID,
		Name:               "仅异常通知巡检",
		ScheduleCron:       "@daily",
		RunCompare:         &runCmpFalse,
		NotifyOnlyOnIssues: &onlyIssues,
	})
	if err != nil {
		t.Fatalf("CreatePatrol clean: %v", err)
	}
	cleanRun, err := env.mod.Patrol().RunPatrolSync(ctx, cleanSched.ID, TriggerManual)
	if err != nil || cleanRun.Status != PatrolStatusCompleted {
		t.Fatalf("clean RunPatrolSync failed: run=%+v err=%v", cleanRun, err)
	}
	if cleanRun.Summary == nil || cleanRun.Summary.HasIssues || cleanRun.Summary.NamingSourceType != naming.SourceTypeRemoteSnapshot {
		t.Fatalf("expected clean remote naming audit with zero issues, got %+v", cleanRun.Summary)
	}
	select {
	case unexpected := <-received:
		t.Fatalf("expected no notification when notify_only_on_issues=true and zero issues, got: %s", unexpected)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestPatrolConcurrencyConflictRiskAndAuthFailure(t *testing.T) {
	env := setupInsightsTestEnv(t)
	ctx := context.Background()

	// 1. 并发巡检冲突返回 409 patrol_already_running。
	env.prov.mu.Lock()
	env.prov.blockOnce = make(chan struct{})
	env.prov.listEntered = make(chan struct{})
	env.prov.mu.Unlock()

	sched, err := env.mod.Patrol().CreatePatrol(ctx, CreatePatrolInput{
		AccountID:    env.accID,
		Name:         "并发测试巡检",
		ScheduleCron: "@hourly",
	})
	if err != nil {
		t.Fatalf("CreatePatrol: %v", err)
	}

	rec1 := doModReq(t, env.router, http.MethodPost, "/modules/insights/patrols/"+sched.ID+"/run", nil)
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("first trigger expected 202, got %d %s", rec1.Code, rec1.Body.String())
	}
	var firstResp struct {
		Run PatrolRun `json:"run"`
	}
	_ = json.Unmarshal(rec1.Body.Bytes(), &firstResp)

	<-env.prov.listEntered

	rec2 := doModReq(t, env.router, http.MethodPost, "/modules/insights/patrols/"+sched.ID+"/run", nil)
	if rec2.Code != http.StatusConflict || !strings.Contains(rec2.Body.String(), "patrol_already_running") {
		t.Fatalf("second concurrent trigger expected 409 patrol_already_running, got %d %s", rec2.Code, rec2.Body.String())
	}

	// 放行并等待结束。
	close(env.prov.blockOnce)
	finalRun, err := env.mod.Patrol().WaitPatrol(ctx, firstResp.Run.ID)
	if err != nil || finalRun.Status != PatrolStatusCompleted {
		t.Fatalf("wait first patrol failed: run=%+v err=%v", finalRun, err)
	}

	// 2. 步骤 1 遇 115 风控限流 -> patrol 置 paused_risk，随后手动重触发被前置校验拦截返回 429。
	env.prov.mu.Lock()
	env.prov.blockOnce = nil
	env.prov.listEntered = nil
	env.prov.listErr = &provider.APIError{Sentinel: provider.ErrRateLimited, Channel: provider.ChannelOpenAPI, HTTPStatus: 429}
	env.prov.mu.Unlock()

	riskRun, err := env.mod.Patrol().RunPatrolSync(ctx, sched.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunPatrolSync risk: %v", err)
	}
	if riskRun.Status != PatrolStatusPausedRisk {
		t.Fatalf("expected paused_risk patrol status, got %+v", riskRun)
	}

	recRisk := doModReq(t, env.router, http.MethodPost, "/modules/insights/snapshots", map[string]any{
		"account_id": env.accID,
	})
	if recRisk.Code != http.StatusTooManyRequests || !strings.Contains(recRisk.Body.String(), "risk_circuit_open") {
		t.Fatalf("expected 429 risk_circuit_open, got %d %s", recRisk.Code, recRisk.Body.String())
	}
	recPatrolRisk := doModReq(t, env.router, http.MethodPost, "/modules/insights/patrols/"+sched.ID+"/run", nil)
	if recPatrolRisk.Code != http.StatusTooManyRequests || !strings.Contains(recPatrolRisk.Body.String(), "risk_circuit_open") {
		t.Fatalf("expected 429 risk_circuit_open on patrol run, got %d %s", recPatrolRisk.Code, recPatrolRisk.Body.String())
	}

	// 解除风控，模拟 115 上游认证失效 -> patrol 置 failed 并标记账号 auth_expired，随后 HTTP 接口严格返回 409（绝非 401）。
	env.guard.ResumeAccount(env.accID)
	env.prov.mu.Lock()
	env.prov.listErr = &provider.APIError{Sentinel: provider.ErrAuthExpired, Channel: provider.ChannelOpenAPI, HTTPStatus: 401}
	env.prov.mu.Unlock()

	authRun, err := env.mod.Patrol().RunPatrolSync(ctx, sched.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunPatrolSync auth: %v", err)
	}
	if authRun.Status != PatrolStatusFailed {
		t.Fatalf("expected failed patrol status on auth expired, got %+v", authRun)
	}

	recAuth := doModReq(t, env.router, http.MethodPost, "/modules/insights/snapshots", map[string]any{
		"account_id": env.accID,
	})
	if recAuth.Code != http.StatusConflict || !strings.Contains(recAuth.Body.String(), "upstream_auth_expired") {
		t.Fatalf("expected 409 upstream_auth_expired (NEVER 401), got %d %s", recAuth.Code, recAuth.Body.String())
	}
	recPatrolAuth := doModReq(t, env.router, http.MethodPost, "/modules/insights/patrols/"+sched.ID+"/run", nil)
	if recPatrolAuth.Code != http.StatusConflict || !strings.Contains(recPatrolAuth.Body.String(), "upstream_auth_expired") {
		t.Fatalf("expected 409 upstream_auth_expired on patrol run, got %d %s", recPatrolAuth.Code, recPatrolAuth.Body.String())
	}

	// 恢复账号状态但 GetProvider 直接返回 ErrRateLimited -> 429 upstream_rate_limited。
	_, _ = env.db.ExecContext(ctx, `UPDATE accounts SET status = 'active_openapi' WHERE id = ?`, env.accID)
	env.runtime.mu.Lock()
	env.runtime.getErr = provider.ErrRateLimited
	env.runtime.mu.Unlock()

	recRate := doModReq(t, env.router, http.MethodPost, "/modules/insights/snapshots", map[string]any{
		"account_id": env.accID,
	})
	if recRate.Code != http.StatusTooManyRequests || !strings.Contains(recRate.Body.String(), "upstream_rate_limited") {
		t.Fatalf("expected 429 upstream_rate_limited, got %d %s", recRate.Code, recRate.Body.String())
	}
}

func TestStartupRecoveryAndGracefulShutdown(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(dir, "recover.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	accID := "acc-rec-1"
	_, _ = database.ExecContext(ctx, `
		INSERT INTO accounts (id, name, routing_mode, status, created_at, updated_at)
		VALUES (?, 'RecAcc', 'openapi_preferred', 'active_openapi', ?, ?)`, accID, nowStr, nowStr)

	// 注入遗留 running/pending 的快照（含 in_progress 断点队列）、比对、命名体检与巡检记录。
	_, _ = database.ExecContext(ctx, `
		INSERT INTO tree_snapshots (id, account_id, root_cid, mode_requested, strategy_used, status, page_size, pending_dirs, started_at, updated_at)
		VALUES ('snap-stale', ?, '0', 'auto', 'paged_bfs', 'running', 1000, 1, ?, ?)`, accID, nowStr, nowStr)
	_, _ = database.ExecContext(ctx, `
		INSERT INTO tree_snapshot_queue (snapshot_id, dir_cid, dir_rel_path, next_offset, state, updated_at)
		VALUES ('snap-stale', 'dir-9', 'Photos', 100, 'in_progress', ?)`, nowStr)
	_, _ = database.ExecContext(ctx, `
		INSERT INTO compare_runs (id, account_id, local_root, status, started_at, updated_at)
		VALUES ('cmp-stale', ?, '/tmp/none', 'running', ?, ?)`, accID, nowStr, nowStr)
	_, _ = database.ExecContext(ctx, `
		INSERT INTO naming_audit_runs (id, source_type, account_id, status, started_at, updated_at)
		VALUES ('nam-stale', 'remote_snapshot', ?, 'pending', ?, ?)`, accID, nowStr, nowStr)
	_, _ = database.ExecContext(ctx, `
		INSERT INTO patrol_schedules (id, account_id, name, enabled, schedule_cron, created_at, updated_at)
		VALUES ('pat-sched-1', ?, 'RecoveryPatrol', 1, '0 1 * * *', ?, ?)`, accID, nowStr, nowStr)
	_, _ = database.ExecContext(ctx, `
		INSERT INTO patrol_runs (id, schedule_id, account_id, trigger_type, status, started_at, updated_at)
		VALUES ('pat-run-stale', 'pat-sched-1', ?, 'cron', 'running', ?, ?)`, accID, nowStr, nowStr)

	bus := events.NewMemoryBus()
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 100, Burst: 20, EventBus: bus})
	blockCh := make(chan struct{})
	enteredCh := make(chan struct{})
	prov := &fakeProvider{
		blockOnce:   blockCh,
		listEntered: enteredCh,
		dirs:        map[string][]provider.DirEntry{"0": {}},
	}
	rt := &fakeRuntime{db: database, prov: prov, guard: guard}
	snapSvc := snapshot.NewService(snapshot.ServiceConfig{DB: database, Accounts: rt, EventBus: bus})
	cmpSvc := compare.NewService(compare.ServiceConfig{DB: database, EventBus: bus})
	namingSvc := naming.NewService(naming.ServiceConfig{DB: database, EventBus: bus})
	storageSvc := storage.NewService(storage.ServiceConfig{DB: database})

	mod := NewModule(Config{
		DB:        database,
		Accounts:  rt,
		Snapshots: snapSvc,
		Compares:  cmpSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		EventBus:  bus,
	})

	appCtx, cancelApp := context.WithCancel(ctx)
	defer cancelApp()

	recSummary, err := mod.Start(appCtx)
	if err != nil {
		t.Fatalf("mod.Start: %v", err)
	}
	if recSummary.RecoveredSnapshots != 1 || recSummary.RecoveredCompares != 1 || recSummary.RecoveredNamingAudits != 1 || recSummary.RecoveredPatrolRuns != 1 {
		t.Fatalf("unexpected recovery summary: %+v", recSummary)
	}

	// 验证快照断点队列完整保留且复位为 pending，可直接续扫。
	var qState string
	if err := database.QueryRowContext(ctx, `SELECT state FROM tree_snapshot_queue WHERE snapshot_id = 'snap-stale'`).Scan(&qState); err != nil || qState != "pending" {
		t.Fatalf("expected snapshot queue preserved as pending, got state=%q err=%v", qState, err)
	}
	// 验证写入了 insights.startup_recovery 审计事件。
	var auditCnt int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE event_type = 'insights.startup_recovery'`).Scan(&auditCnt); err != nil || auditCnt != 1 {
		t.Fatalf("expected 1 insights.startup_recovery audit event, got %d err=%v", auditCnt, err)
	}
	// 验证已启用的巡检计划已加载至 Cron。
	if !mod.Patrol().hasCronEntry("pat-sched-1") {
		t.Fatal("expected enabled patrol schedule loaded into cron on Start")
	}

	// 验证与 cmd/115deck/main.go 严格一致的生产停机顺序：先 cancelApp() 再调用 mod.Stop(stopCtx)，
	// 确保活跃巡检与子快照均准确落库为 interrupted（绝不误标为 cancelled）且保留 snapshot_id 与可续扫断点队列。
	run, err := mod.Patrol().TriggerPatrol(ctx, "pat-sched-1", TriggerManual)
	if err != nil {
		t.Fatalf("TriggerPatrol: %v", err)
	}
	<-enteredCh

	cancelApp()
	time.Sleep(25 * time.Millisecond)

	stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	mod.Stop(stopCtx)

	finalPatrol, err := mod.Patrol().GetPatrolRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetPatrolRun: %v", err)
	}
	if finalPatrol.Status != PatrolStatusInterrupted {
		t.Fatalf("expected interrupted patrol status on main shutdown order, got %+v", finalPatrol)
	}
	if finalPatrol.SnapshotID == "" {
		t.Fatalf("expected non-empty snapshot_id preserved on interrupted patrol, got %+v", finalPatrol)
	}
	snap, err := snapSvc.Get(ctx, finalPatrol.SnapshotID)
	if err != nil {
		t.Fatalf("get interrupted snapshot: %v", err)
	}
	if snap.Status != snapshot.StatusInterrupted || !snap.Resumable || snap.PendingDirs <= 0 || strings.Contains(snap.ErrorMessage, "cancelled") {
		t.Fatalf("expected interrupted & resumable snapshot after main shutdown order, got status=%s resumable=%v pending=%d err=%q",
			snap.Status, snap.Resumable, snap.PendingDirs, snap.ErrorMessage)
	}
}

func TestCronCallbackRaceSafety(t *testing.T) {
	env := setupInsightsTestEnv(t)
	ctx := context.Background()

	// robfig/cron/v3 最小周期为 1s，使用 @every 1s 实测 Cron 回调真实触发并与并发 Start/Stop 交互。
	sched, err := env.mod.Patrol().CreatePatrol(ctx, CreatePatrolInput{
		AccountID:    env.accID,
		Name:         "高频竞态回归巡检",
		ScheduleCron: "@every 1s",
	})
	if err != nil {
		t.Fatalf("CreatePatrol: %v", err)
	}

	// 在 Cron 触发窗口附近并发重新 Start，验证在 -race 下对 bgCtx/started 的读写完全受锁保护。
	deadline := time.Now().Add(3 * time.Second)
	triggered := false
	for time.Now().Before(deadline) {
		runsPage, err := env.mod.Patrol().ListPatrolRuns(ctx, ListPatrolRunsFilter{
			ScheduleID: sched.ID,
			Page:       1,
			PageSize:   10,
		})
		if err != nil {
			t.Fatalf("ListPatrolRuns: %v", err)
		}
		if runsPage.Total > 0 {
			if runsPage.Items[0].TriggerType != TriggerCron {
				t.Fatalf("expected cron trigger_type, got %+v", runsPage.Items[0])
			}
			triggered = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !triggered {
		t.Fatal("expected cron callback to trigger at least one patrol run")
	}

	// 并发执行 Start/Stop 确认无数据竞争。
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = env.mod.Start(ctx)
	}()
	<-done

	stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	env.mod.Stop(stopCtx)
}

func TestHTTPValidationErrorMappingAndSummary(t *testing.T) {
	env := setupInsightsTestEnv(t)
	ctx := context.Background()

	// 先完成一次快照以填充 remote_tree_cache，用于后续存储与命名体检接口校验。
	snap, err := env.mod.snapshots.RunSync(ctx, snapshot.StartInput{AccountID: env.accID})
	if err != nil || snap.Status != snapshot.StatusCompleted {
		t.Fatalf("seed snapshot failed: snap=%+v err=%v", snap, err)
	}

	// 400 参数校验。
	badRequests := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/modules/insights/snapshots?limit=abc", nil},
		{http.MethodGet, "/modules/insights/snapshots?offset=-1", nil},
		{http.MethodPost, "/modules/insights/snapshots", map[string]any{"account_id": ""}},
		{http.MethodGet, "/modules/insights/storage/overview", nil},
		{http.MethodGet, "/modules/insights/storage/duplicates?account_id=" + env.accID + "&min_size=-5", nil},
		{http.MethodGet, "/modules/insights/storage/top-dirs?account_id=" + env.accID + "&max_depth=abc", nil},
		{http.MethodGet, "/modules/insights/storage/types?account_id=" + env.accID + "&ext_limit=0", nil},
		{http.MethodGet, "/modules/insights/patrols/runs?page=0", nil},
	}
	for _, tc := range badRequests {
		rec := doModReq(t, env.router, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s %s, got %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 404 资源不存在。
	notFoundPaths := []string{
		"/modules/insights/snapshots/missing-id",
		"/modules/insights/compares/missing-id",
		"/modules/insights/compares/missing-id/items",
		"/modules/insights/compares/missing-id/export?format=json",
		"/modules/insights/naming/audits/missing-id",
		"/modules/insights/naming/audits/missing-id/items",
		"/modules/insights/naming/audits/missing-id/fix-script",
		"/modules/insights/patrols/missing-id",
	}
	for _, p := range notFoundPaths {
		rec := doModReq(t, env.router, http.MethodGet, p, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for GET %s, got %d %s", p, rec.Code, rec.Body.String())
		}
	}

	// 云端快照命名体检绝不允许导出修复脚本（400 fix_script_local_only）。
	remoteRun, err := env.mod.naming.RunAuditSync(ctx, naming.StartAuditInput{
		SourceType: naming.SourceTypeRemoteSnapshot,
		AccountID:  env.accID,
		SnapshotID: snap.ID,
	})
	if err != nil || remoteRun.Status != naming.StatusCompleted {
		t.Fatalf("remote naming audit failed: run=%+v err=%v", remoteRun, err)
	}
	recFix := doModReq(t, env.router, http.MethodGet, "/modules/insights/naming/audits/"+remoteRun.ID+"/fix-script", nil)
	if recFix.Code != http.StatusBadRequest || !strings.Contains(recFix.Body.String(), "fix_script_local_only") {
		t.Fatalf("expected 400 fix_script_local_only for remote naming audit, got %d %s", recFix.Code, recFix.Body.String())
	}

	// 非法 severity / fixable 筛选返回 400。
	if rec := doModReq(t, env.router, http.MethodGet, "/modules/insights/naming/audits/"+remoteRun.ID+"/items?severity=critical", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad severity, got %d", rec.Code)
	}
	if rec := doModReq(t, env.router, http.MethodGet, "/modules/insights/naming/audits/"+remoteRun.ID+"/items?fixable=notabool", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad fixable, got %d", rec.Code)
	}

	// GET /summary 聚合与按账号过滤均可正常返回。
	for _, q := range []string{"", "?account_id=" + env.accID} {
		rec := doModReq(t, env.router, http.MethodGet, "/modules/insights/summary"+q, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /summary%s failed: %d %s", q, rec.Code, rec.Body.String())
		}
		var sum Summary
		if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		if sum.LatestSnapshotID != snap.ID || sum.CachedFiles != 4 || sum.DuplicateGroups != 1 || sum.LatestNamingIssueCount < 1 {
			t.Fatalf("unexpected summary for %q: %+v", q, sum)
		}
	}
}
