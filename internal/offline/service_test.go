package offline

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

// fakeOfflineProvider 实现 CloudProvider 与 OfflineTaskProvider，供确定性单测使用。
type fakeOfflineProvider struct {
	mu           sync.Mutex
	caps         provider.Capabilities
	addFn        func(ctx context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error)
	listFn       func(ctx context.Context, page int) (*provider.OfflineTaskList, error)
	quotaFn      func(ctx context.Context) (*provider.OfflineQuotaInfo, error)
	addCalls     atomic.Int64
	listCalls    atomic.Int64
	quotaCalls   atomic.Int64
	lastAddReq   provider.AddOfflineTasksRequest
	listPagesHit []int
}

var (
	_ provider.CloudProvider       = (*fakeOfflineProvider)(nil)
	_ provider.OfflineTaskProvider = (*fakeOfflineProvider)(nil)
)

func (f *fakeOfflineProvider) UserInfo(context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{UserID: "u1", UserName: "tester"}, nil
}
func (f *fakeOfflineProvider) ListDir(context.Context, string, int64, int64) (*provider.DirListing, error) {
	return &provider.DirListing{}, nil
}
func (f *fakeOfflineProvider) Mkdir(context.Context, string, string) (*provider.MkdirResult, error) {
	return &provider.MkdirResult{}, nil
}
func (f *fakeOfflineProvider) UploadInit(context.Context, provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return &provider.UploadInitResult{}, nil
}
func (f *fakeOfflineProvider) UploadResumeToken(context.Context, provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return &provider.ResumeTokenResult{}, nil
}
func (f *fakeOfflineProvider) Capabilities() provider.Capabilities {
	return f.caps
}

func (f *fakeOfflineProvider) AddOfflineTasks(ctx context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
	f.addCalls.Add(1)
	f.mu.Lock()
	f.lastAddReq = req
	fn := f.addFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	items := make([]provider.OfflineTaskSubmitItem, len(req.URLs))
	for i, u := range req.URLs {
		items[i] = provider.OfflineTaskSubmitItem{URL: u, State: true}
	}
	return &provider.AddOfflineTasksResult{Items: items, ChannelUsed: f.caps.Channel}, nil
}

func (f *fakeOfflineProvider) ListOfflineTasks(ctx context.Context, page int) (*provider.OfflineTaskList, error) {
	f.listCalls.Add(1)
	f.mu.Lock()
	f.listPagesHit = append(f.listPagesHit, page)
	fn := f.listFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, page)
	}
	return &provider.OfflineTaskList{Page: page, PageCount: 1, Tasks: []provider.OfflineTask{}, ChannelUsed: f.caps.Channel}, nil
}

func (f *fakeOfflineProvider) OfflineQuota(ctx context.Context) (*provider.OfflineQuotaInfo, error) {
	f.quotaCalls.Add(1)
	f.mu.Lock()
	fn := f.quotaFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return &provider.OfflineQuotaInfo{Total: 500, Used: 25, Remain: 475, ChannelUsed: f.caps.Channel}, nil
}

// basicCloudProvider 仅实现 CloudProvider（不实现 OfflineTaskProvider），用于测试能力不支持分支。
type basicCloudProvider struct{}

func (b *basicCloudProvider) UserInfo(context.Context) (*provider.UserInfo, error) { return nil, nil }
func (b *basicCloudProvider) ListDir(context.Context, string, int64, int64) (*provider.DirListing, error) {
	return nil, nil
}
func (b *basicCloudProvider) Mkdir(context.Context, string, string) (*provider.MkdirResult, error) {
	return nil, nil
}
func (b *basicCloudProvider) UploadInit(context.Context, provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return nil, nil
}
func (b *basicCloudProvider) UploadResumeToken(context.Context, provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return nil, nil
}
func (b *basicCloudProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: false}
}

type fakeAccountRuntime struct {
	mu              sync.Mutex
	providers       map[string]provider.CloudProvider
	riskGuard       *risk.Guard
	authExpiredHits map[string]int
	db              *db.DB
}

func (r *fakeAccountRuntime) GetProvider(_ context.Context, accountID string) (provider.CloudProvider, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.providers[accountID]
	if !ok {
		return nil, ErrAccountNotFound
	}
	return p, nil
}

func (r *fakeAccountRuntime) MarkAuthExpired(ctx context.Context, accountID, _, _ string) error {
	r.mu.Lock()
	if r.authExpiredHits == nil {
		r.authExpiredHits = make(map[string]int)
	}
	r.authExpiredHits[accountID]++
	database := r.db
	r.mu.Unlock()
	if database != nil {
		_, _ = database.ExecContext(ctx, `UPDATE accounts SET status = ? WHERE id = ?`, string(provider.StatusAuthExpired), accountID)
	}
	return nil
}

func (r *fakeAccountRuntime) RiskGuard() *risk.Guard {
	return r.riskGuard
}

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	return database
}

func insertTestAccount(t *testing.T, database *db.DB, id, status string, riskUntil *time.Time) {
	t.Helper()
	now := time.Now().UTC().Format(utcTimestampLayout)
	var untilVal any
	if riskUntil != nil {
		untilVal = riskUntil.UTC().Format(utcTimestampLayout)
	}
	if _, err := database.ExecContext(context.Background(), `
		INSERT INTO accounts (
			id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback,
			status, space_total, space_used, risk_paused_until, risk_reason, created_at, updated_at
		) VALUES (?, ?, '10001', '', 'openapi_preferred', 1, ?, 0, 0, ?, '', ?, ?)`,
		id, "Account "+id, status, untilVal, now, now,
	); err != nil {
		t.Fatalf("insert test account %s: %v", id, err)
	}
}

func TestService_SubmitTasks_PersistMaskedAndEmitSSE(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	insertTestAccount(t, database, "acc-1", string(provider.StatusActiveOpenAPI), nil)

	bus := events.NewMemoryBus()
	evCh, cancelSub := bus.Subscribe(ctx, 16)
	defer cancelSub()

	hash1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	secretPasskey := "pt_submit_secret_999"
	rawMagnet := "magnet:?xt=urn:btih:" + strings.ToUpper(hash1) + "&dn=PrivateMovie.mkv&tr=https://pt.example.com/ann?passkey=" + secretPasskey
	rawHTTP := "https://files.example.com/dl/secret-archive.zip?token=" + secretPasskey

	fp := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
		addFn: func(_ context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
			if req.TargetCID != "888" {
				t.Fatalf("expected target_cid=888, got %q", req.TargetCID)
			}
			if len(req.URLs) != 2 || req.URLs[0] != rawMagnet || req.URLs[1] != rawHTTP {
				t.Fatalf("unexpected upstream URLs: %+v", req.URLs)
			}
			return &provider.AddOfflineTasksResult{
				ChannelUsed: provider.ChannelOpenAPI,
				Items: []provider.OfflineTaskSubmitItem{
					{URL: rawMagnet, State: true, InfoHash: strings.ToUpper(hash1), Name: "ubuntu.iso"},
					{URL: rawHTTP, State: false, Code: 10008, Message: "task already exists for https://files.example.com/dl/secret.zip?token=" + secretPasskey},
				},
			}, nil
		},
	}

	rt := &fakeAccountRuntime{
		db:        database,
		providers: map[string]provider.CloudProvider{"acc-1": fp},
	}

	svc := NewService(ServiceConfig{
		DB:           database,
		Accounts:     rt,
		EventBus:     bus,
		PollInterval: -1,
	})

	res, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID:         "acc-1",
		URLs:              []string{rawMagnet, rawHTTP},
		TargetCID:         "888",
		TargetPathDisplay: "/Downloads/Offline",
	})
	if err != nil {
		t.Fatalf("SubmitTasks: %v", err)
	}
	if res.SubmittedCount != 1 || res.FailedCount != 1 || len(res.Tasks) != 2 {
		t.Fatalf("unexpected submit result counts: %+v", res)
	}
	if res.ChannelUsed != provider.ChannelOpenAPI {
		t.Fatalf("expected channel openapi, got %q", res.ChannelUsed)
	}

	t0 := res.Tasks[0]
	if t0.Status != StatusSubmitted || t0.RemoteInfoHash != hash1 || t0.URLScheme != "magnet" {
		t.Fatalf("unexpected task[0]: %+v", t0)
	}
	if t0.SourceURLMasked != "magnet:?xt=urn:btih:"+hash1 {
		t.Fatalf("unexpected masked magnet url: %q", t0.SourceURLMasked)
	}
	if strings.Contains(t0.SourceURLMasked, secretPasskey) || strings.Contains(t0.SourceURLMasked, "PrivateMovie") {
		t.Fatalf("task[0] leaked secret: %+v", t0)
	}

	t1 := res.Tasks[1]
	if t1.Status != StatusFailed || t1.RemoteStatusCode != 10008 || t1.CompletedAt == nil {
		t.Fatalf("unexpected task[1]: %+v", t1)
	}
	if strings.Contains(t1.SourceURLMasked, secretPasskey) || strings.Contains(t1.ErrorMessage, secretPasskey) {
		t.Fatalf("task[1] leaked secret in masked url or error: %+v", t1)
	}

	// 验证落库数据同样不含任何原始敏感参数。
	page, err := svc.ListTasks(ctx, ListTasksFilter{AccountID: "acc-1", Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("expected 2 persisted tasks, got %+v", page)
	}
	rawJSON, _ := json.Marshal(page)
	if strings.Contains(string(rawJSON), secretPasskey) || strings.Contains(string(rawJSON), "PrivateMovie") {
		t.Fatalf("persisted task JSON leaked secret: %s", rawJSON)
	}

	// 验证广播了 2 条 offline.task_updated SSE 事件。
	sseCount := 0
	for sseCount < 2 {
		select {
		case ev := <-evCh:
			if ev.Type != EventTaskUpdated {
				t.Fatalf("unexpected event type: %s", ev.Type)
			}
			b, _ := json.Marshal(ev)
			if strings.Contains(string(b), secretPasskey) {
				t.Fatalf("SSE event leaked secret: %s", b)
			}
			sseCount++
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for SSE events, got %d", sseCount)
		}
	}
}

func TestService_SyncAccount_ReconcileAndSingleNotifyWithWebhookIntegration(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	insertTestAccount(t, database, "acc-1", string(provider.StatusActiveOpenAPI), nil)

	bus := events.NewMemoryBus()

	// 真实接入 notify.Service 验证脱敏告警端到端送达且严禁泄露隐私字段。
	vault, err := crypto.NewVault([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("crypto.NewVault: %v", err)
	}
	var (
		whMu     sync.Mutex
		whBodies []string
	)
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		whMu.Lock()
		whBodies = append(whBodies, string(b))
		whMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	notifySvc := notify.NewService(notify.ServiceConfig{
		DB:       database,
		Vault:    vault,
		EventBus: bus,
	})
	if _, err := notifySvc.CreateChannel(ctx, notify.CreateChannelInput{
		Name:        "Offline Webhook",
		ChannelType: notify.ChannelWebhook,
		WebhookURL:  whSrv.URL + "/hook",
		Events:      []string{notify.EventOfflineTask},
	}); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	notifyCtx, cancelNotify := context.WithCancel(ctx)
	defer cancelNotify()
	notifySvc.Start(notifyCtx)

	evCh, cancelEv := bus.Subscribe(ctx, 32)
	defer cancelEv()

	hashDone := "1111111111111111111111111111111111111111"
	hashFail := "2222222222222222222222222222222222222222"
	secretPass := "pt_notify_secret_555"
	privateFileName := "private-tax-return-2026.mkv"

	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	phase := atomic.Int32{}

	fp := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
		addFn: func(_ context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
			return &provider.AddOfflineTasksResult{
				ChannelUsed: provider.ChannelOpenAPI,
				Items: []provider.OfflineTaskSubmitItem{
					{URL: req.URLs[0], State: true, InfoHash: hashDone},
					{URL: req.URLs[1], State: true, InfoHash: hashFail},
				},
			}, nil
		},
		listFn: func(_ context.Context, page int) (*provider.OfflineTaskList, error) {
			if page > 1 {
				return &provider.OfflineTaskList{Page: page, PageCount: 1, Tasks: []provider.OfflineTask{}, ChannelUsed: provider.ChannelOpenAPI}, nil
			}
			switch phase.Load() {
			case 1:
				return &provider.OfflineTaskList{
					Page:        1,
					PageCount:   1,
					Total:       2,
					ChannelUsed: provider.ChannelOpenAPI,
					Tasks: []provider.OfflineTask{
						{InfoHash: hashDone, Name: privateFileName, Size: 1024 * 1024, StatusCode: 1, Status: provider.OfflineStatusDownloading, PercentDone: 45.5},
						{InfoHash: hashFail, Name: "bad-archive.zip", Size: 2048, StatusCode: 0, Status: provider.OfflineStatusPending, PercentDone: 0},
					},
				}, nil
			default:
				return &provider.OfflineTaskList{
					Page:        1,
					PageCount:   1,
					Total:       2,
					ChannelUsed: provider.ChannelOpenAPI,
					Tasks: []provider.OfflineTask{
						{InfoHash: hashDone, Name: privateFileName, Size: 1024 * 1024, FileID: "fid-9001", StatusCode: 2, Status: provider.OfflineStatusCompleted, PercentDone: 100},
						{InfoHash: hashFail, Name: "bad-archive.zip", Size: 2048, StatusCode: -1, Status: provider.OfflineStatusFailed, PercentDone: 12.0},
					},
				}, nil
			}
		},
	}

	rt := &fakeAccountRuntime{
		db:        database,
		providers: map[string]provider.CloudProvider{"acc-1": fp},
	}

	svc := NewService(ServiceConfig{
		DB:           database,
		Accounts:     rt,
		EventBus:     bus,
		Clock:        func() time.Time { return now },
		PollInterval: -1,
	})

	submitRes, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-1",
		URLs: []string{
			"magnet:?xt=urn:btih:" + hashDone + "&tr=https://pt.example.com/ann?passkey=" + secretPass,
			"magnet:?xt=urn:btih:" + hashFail + "&tr=https://pt.example.com/ann?passkey=" + secretPass,
		},
	})
	if err != nil {
		t.Fatalf("SubmitTasks: %v", err)
	}

	// 阶段 1：推进到 downloading / pending，不触发完成/失败通知。
	phase.Store(1)
	now = now.Add(time.Minute)
	sync1, err := svc.SyncAccount(ctx, "acc-1")
	if err != nil {
		t.Fatalf("SyncAccount phase 1: %v", err)
	}
	if sync1.UpdatedCount != 2 || sync1.CompletedCount != 0 || sync1.FailedCount != 0 || sync1.NotifiedCount != 0 {
		t.Fatalf("unexpected sync1 result: %+v", sync1)
	}

	got0, err := svc.GetTask(ctx, submitRes.Tasks[0].ID)
	if err != nil {
		t.Fatalf("GetTask[0]: %v", err)
	}
	if got0.Status != StatusDownloading || got0.ProgressPercent != 45.5 || got0.NotifySent {
		t.Fatalf("unexpected task[0] after phase 1: %+v", got0)
	}

	// 阶段 2：一条 completed、一条 failed -> 各自原子置 notify_sent=1 并仅发一次通知。
	phase.Store(2)
	now = now.Add(time.Minute)
	sync2, err := svc.SyncAccount(ctx, "acc-1")
	if err != nil {
		t.Fatalf("SyncAccount phase 2: %v", err)
	}
	if sync2.CompletedCount != 1 || sync2.FailedCount != 1 || sync2.NotifiedCount != 2 {
		t.Fatalf("unexpected sync2 result: %+v", sync2)
	}

	got0, _ = svc.GetTask(ctx, submitRes.Tasks[0].ID)
	got1, _ := svc.GetTask(ctx, submitRes.Tasks[1].ID)
	if got0.Status != StatusCompleted || got0.RemoteFileID != "fid-9001" || !got0.NotifySent || got0.CompletedAt == nil {
		t.Fatalf("unexpected completed task[0]: %+v", got0)
	}
	if got1.Status != StatusFailed || !got1.NotifySent || got1.CompletedAt == nil {
		t.Fatalf("unexpected failed task[1]: %+v", got1)
	}

	// 阶段 3：再次执行同步 -> 已终态记录不再重复发通知（NotifiedCount == 0）。
	now = now.Add(time.Minute)
	sync3, err := svc.SyncAccount(ctx, "acc-1")
	if err != nil {
		t.Fatalf("SyncAccount phase 3: %v", err)
	}
	if sync3.CheckedLocal != 0 || sync3.NotifiedCount != 0 || sync3.UpdatedCount != 0 {
		t.Fatalf("expected 0 active local tasks and 0 duplicate notifications on sync3, got %+v", sync3)
	}

	// 验证事件总线上仅收到 1 次 BusEventOfflineTaskCompleted 和 1 次 BusEventOfflineTaskFailed。
	completedEvents := 0
	failedEvents := 0
	drainDeadline := time.After(300 * time.Millisecond)
drainLoop:
	for {
		select {
		case ev := <-evCh:
			switch ev.Type {
			case notify.BusEventOfflineTaskCompleted:
				completedEvents++
			case notify.BusEventOfflineTaskFailed:
				failedEvents++
			}
		case <-drainDeadline:
			break drainLoop
		}
	}
	if completedEvents != 1 || failedEvents != 1 {
		t.Fatalf("expected exactly 1 completed and 1 failed notify bus event, got completed=%d failed=%d", completedEvents, failedEvents)
	}

	// 等待 notify.Service 投递完成，并验证 webhook 载体绝不泄露隐私文件名或私有 tracker passkey。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		whMu.Lock()
		n := len(whBodies)
		whMu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	whMu.Lock()
	defer whMu.Unlock()
	if len(whBodies) != 2 {
		t.Fatalf("expected 2 webhook notifications, got %d", len(whBodies))
	}
	for i, body := range whBodies {
		for _, leaked := range []string{secretPass, privateFileName, "bad-archive.zip", "pt.example.com"} {
			if strings.Contains(body, leaked) {
				t.Fatalf("webhook body[%d] leaked sensitive literal %q: %s", i, leaked, body)
			}
		}
	}
}

func TestService_SyncAccount_FallbackMatchingAndMaxPagesCap(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	insertTestAccount(t, database, "acc-fb", string(provider.StatusActiveOpenAPI), nil)

	baseTime := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	httpURL := "https://cdn.example.com/files/distro.iso?token=secret_fallback_1"
	ftpURL := "ftp://mirror.example.com/pub/release.tar.gz"
	httpURL2 := "https://cdn.example.com/files/window-match.bin"

	fp := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelCookie, OfflineTask: true},
		addFn: func(_ context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
			// 上游提交时不返回 info_hash：第 1 条靠 source_url_hash 匹配，第 2 条靠规范化名称匹配，第 3 条靠时间窗+目录匹配。
			return &provider.AddOfflineTasksResult{
				ChannelUsed: provider.ChannelCookie,
				Items: []provider.OfflineTaskSubmitItem{
					{URL: req.URLs[0], State: true},
					{URL: req.URLs[1], State: true, Name: "  Release   Archive.tar.gz "},
					{URL: req.URLs[2], State: true},
				},
			}, nil
		},
		listFn: func(_ context.Context, page int) (*provider.OfflineTaskList, error) {
			// 构造 8 页远端列表，验证最多拉取 MaxSyncPages(3) 页。
			tasks := []provider.OfflineTask{}
			if page == 1 {
				tasks = append(tasks, provider.OfflineTask{
					InfoHash:    "hash-from-url",
					Name:        "distro.iso",
					URL:         httpURL,
					TargetCID:   "100",
					StatusCode:  2,
					Status:      provider.OfflineStatusCompleted,
					PercentDone: 100,
					Size:        4096,
				})
			}
			if page == 2 {
				tasks = append(tasks, provider.OfflineTask{
					InfoHash:    "hash-from-name",
					Name:        "release archive.tar.gz",
					TargetCID:   "100",
					StatusCode:  1,
					Status:      provider.OfflineStatusDownloading,
					PercentDone: 66.5,
					AddedAt:     baseTime.Add(30 * time.Second),
				})
			}
			if page == 3 {
				tasks = append(tasks, provider.OfflineTask{
					InfoHash:    "hash-from-window",
					Name:        "window-match.bin",
					TargetCID:   "100",
					StatusCode:  0,
					Status:      provider.OfflineStatusPending,
					PercentDone: 5,
					AddedAt:     baseTime.Add(2 * time.Minute),
				})
			}
			return &provider.OfflineTaskList{
				Page:        page,
				PageCount:   8,
				Total:       80,
				Tasks:       tasks,
				ChannelUsed: provider.ChannelCookie,
			}, nil
		},
	}

	rt := &fakeAccountRuntime{
		db:        database,
		providers: map[string]provider.CloudProvider{"acc-fb": fp},
	}

	svc := NewService(ServiceConfig{
		DB:           database,
		Accounts:     rt,
		Clock:        func() time.Time { return baseTime },
		PollInterval: -1,
		MaxSyncPages: 3,
	})

	sub, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-fb",
		URLs:      []string{httpURL, ftpURL, httpURL2},
		TargetCID: "100",
	})
	if err != nil {
		t.Fatalf("SubmitTasks: %v", err)
	}

	syncRes, err := svc.SyncAccount(ctx, "acc-fb")
	if err != nil {
		t.Fatalf("SyncAccount: %v", err)
	}
	if syncRes.PagesFetched != 3 {
		t.Fatalf("expected PagesFetched capped at 3, got %d", syncRes.PagesFetched)
	}
	if syncRes.UpdatedCount != 3 || syncRes.CompletedCount != 1 {
		t.Fatalf("expected all 3 fallback tasks updated, got %+v", syncRes)
	}

	got0, _ := svc.GetTask(ctx, sub.Tasks[0].ID)
	got1, _ := svc.GetTask(ctx, sub.Tasks[1].ID)
	got2, _ := svc.GetTask(ctx, sub.Tasks[2].ID)
	if got0.RemoteInfoHash != "hash-from-url" || got0.Status != StatusCompleted {
		t.Fatalf("task[0] expected url-hash match completed, got %+v", got0)
	}
	if got1.RemoteInfoHash != "hash-from-name" || got1.Status != StatusDownloading || got1.ProgressPercent != 66.5 {
		t.Fatalf("task[1] expected normalized-name match downloading, got %+v", got1)
	}
	if got2.RemoteInfoHash != "hash-from-window" || got2.Status != StatusPending {
		t.Fatalf("task[2] expected time-window match pending, got %+v", got2)
	}
}

func TestService_BackgroundPoller_IdleZeroPolling_ActiveSync_AndSkipRiskOrAuthExpired(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)

	future := time.Now().UTC().Add(30 * time.Minute)
	insertTestAccount(t, database, "acc-active", string(provider.StatusActiveOpenAPI), nil)
	insertTestAccount(t, database, "acc-expired", string(provider.StatusAuthExpired), nil)
	insertTestAccount(t, database, "acc-risk-db", string(provider.StatusRiskPaused), &future)
	insertTestAccount(t, database, "acc-risk-mem", string(provider.StatusActiveOpenAPI), nil)

	rg := risk.NewGuard(risk.Config{
		RequestsPerSecond: 100,
		Burst:             100,
		FileInterval:      0,
		FileJitter:        0,
	})
	rg.TriggerCircuit("acc-risk-mem", risk.TriggerRateLimit, "upstream 429")

	hashActive := "3333333333333333333333333333333333333333"
	fpActive := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
		listFn: func(_ context.Context, page int) (*provider.OfflineTaskList, error) {
			return &provider.OfflineTaskList{
				Page:        page,
				PageCount:   1,
				ChannelUsed: provider.ChannelOpenAPI,
				Tasks: []provider.OfflineTask{
					{InfoHash: hashActive, Name: "done.iso", Size: 1024, StatusCode: 2, Status: provider.OfflineStatusCompleted, PercentDone: 100},
				},
			}, nil
		},
	}
	fpExpired := &fakeOfflineProvider{caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true}}
	fpRiskDB := &fakeOfflineProvider{caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true}}
	fpRiskMem := &fakeOfflineProvider{caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true}}

	rt := &fakeAccountRuntime{
		db:        database,
		riskGuard: rg,
		providers: map[string]provider.CloudProvider{
			"acc-active":   fpActive,
			"acc-expired":  fpExpired,
			"acc-risk-db":  fpRiskDB,
			"acc-risk-mem": fpRiskMem,
		},
	}

	svc := NewService(ServiceConfig{
		DB:           database,
		Accounts:     rt,
		PollInterval: 20 * time.Millisecond,
		PollJitter:   0,
	})

	// 1. 空闲态（无任何活跃离线任务）：连续经历多轮轮询，上游请求次数必须严格为 0。
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		svc.Stop(stopCtx)
	}()

	time.Sleep(85 * time.Millisecond)
	if fpActive.listCalls.Load() != 0 || fpExpired.listCalls.Load() != 0 || fpRiskDB.listCalls.Load() != 0 || fpRiskMem.listCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls while idle, got active=%d expired=%d riskDB=%d riskMem=%d",
			fpActive.listCalls.Load(), fpExpired.listCalls.Load(), fpRiskDB.listCalls.Load(), fpRiskMem.listCalls.Load())
	}

	// 2. 为已过期与风控熔断账号直接插入活跃任务：轮询器必须跳过它们（零上游请求）。
	nowStr := formatTS(time.Now().UTC())
	for _, accID := range []string{"acc-expired", "acc-risk-db", "acc-risk-mem"} {
		if _, err := database.ExecContext(ctx, `
			INSERT INTO offline_tasks (
				id, account_id, source_url_masked, source_url_hash, url_scheme,
				target_cid, target_path_display, remote_info_hash, status, submitted_at, updated_at
			) VALUES (?, ?, 'magnet:?xt=urn:btih:4444444444444444444444444444444444444444', 'h', 'magnet', '0', '/', '4444444444444444444444444444444444444444', 'submitted', ?, ?)`,
			"task-"+accID, accID, nowStr, nowStr,
		); err != nil {
			t.Fatalf("insert task for %s: %v", accID, err)
		}
	}

	time.Sleep(85 * time.Millisecond)
	if fpExpired.listCalls.Load() != 0 || fpRiskDB.listCalls.Load() != 0 || fpRiskMem.listCalls.Load() != 0 {
		t.Fatalf("expected poller to skip auth_expired and risk_paused accounts, got expired=%d riskDB=%d riskMem=%d",
			fpExpired.listCalls.Load(), fpRiskDB.listCalls.Load(), fpRiskMem.listCalls.Load())
	}

	// 3. 为正常活跃账号提交离线任务：轮询器自动同步推进至 completed，随后回归空闲零轮询。
	sub, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-active",
		URL:       "magnet:?xt=urn:btih:" + hashActive,
	})
	if err != nil {
		t.Fatalf("SubmitTasks: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		task, getErr := svc.GetTask(ctx, sub.Tasks[0].ID)
		if getErr == nil && task.Status == StatusCompleted && task.NotifySent {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	task, err := svc.GetTask(ctx, sub.Tasks[0].ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if task.Status != StatusCompleted || !task.NotifySent {
		t.Fatalf("expected poller to complete active task, got %+v", task)
	}

	callsAfterComplete := fpActive.listCalls.Load()
	time.Sleep(85 * time.Millisecond)
	if fpActive.listCalls.Load() != callsAfterComplete {
		t.Fatalf("expected zero further polling once all tasks completed, calls grew from %d to %d", callsAfterComplete, fpActive.listCalls.Load())
	}

	// 4. 优雅停止。
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	svc.Stop(stopCtx)
}

func TestService_DeleteLocalTask_ZeroUpstreamCalls(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	insertTestAccount(t, database, "acc-del", string(provider.StatusActiveOpenAPI), nil)

	fp := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
	}
	rt := &fakeAccountRuntime{
		db:        database,
		providers: map[string]provider.CloudProvider{"acc-del": fp},
	}
	svc := NewService(ServiceConfig{
		DB:           database,
		Accounts:     rt,
		PollInterval: -1,
	})

	sub, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-del",
		URL:       "https://example.com/archive.tar.gz",
	})
	if err != nil {
		t.Fatalf("SubmitTasks: %v", err)
	}
	beforeAdd := fp.addCalls.Load()
	beforeList := fp.listCalls.Load()
	beforeQuota := fp.quotaCalls.Load()

	// 删除本地编排记录必须仅影响 offline_tasks 表，绝对零上游请求。
	if err := svc.DeleteLocalTask(ctx, sub.Tasks[0].ID); err != nil {
		t.Fatalf("DeleteLocalTask: %v", err)
	}
	if fp.addCalls.Load() != beforeAdd || fp.listCalls.Load() != beforeList || fp.quotaCalls.Load() != beforeQuota {
		t.Fatalf("DeleteLocalTask must not invoke any upstream provider methods")
	}
	if _, err := svc.GetTask(ctx, sub.Tasks[0].ID); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound after local delete, got %v", err)
	}
	if err := svc.DeleteLocalTask(ctx, sub.Tasks[0].ID); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound on second delete, got %v", err)
	}
}

func TestService_GetQuota_GracefulDegradeAndErrorPropagation(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	insertTestAccount(t, database, "acc-ok", string(provider.StatusActiveOpenAPI), nil)
	insertTestAccount(t, database, "acc-degrade", string(provider.StatusActiveOpenAPI), nil)
	insertTestAccount(t, database, "acc-nocap", string(provider.StatusActiveOpenAPI), nil)
	insertTestAccount(t, database, "acc-expired", string(provider.StatusAuthExpired), nil)

	fpOK := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
		quotaFn: func(context.Context) (*provider.OfflineQuotaInfo, error) {
			return &provider.OfflineQuotaInfo{Total: 1000, Used: 120, Remain: 880, ChannelUsed: provider.ChannelOpenAPI}, nil
		},
	}
	fpDegrade := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelCookie, OfflineTask: true},
		quotaFn: func(context.Context) (*provider.OfflineQuotaInfo, error) {
			return nil, errors.New("quota endpoint temporarily absent with token=secret_q")
		},
	}

	rt := &fakeAccountRuntime{
		db: database,
		providers: map[string]provider.CloudProvider{
			"acc-ok":      fpOK,
			"acc-degrade": fpDegrade,
			"acc-nocap":   &basicCloudProvider{},
			"acc-expired": fpOK,
		},
	}

	svc := NewService(ServiceConfig{DB: database, Accounts: rt, PollInterval: -1})

	qOK, err := svc.GetQuota(ctx, "acc-ok")
	if err != nil {
		t.Fatalf("GetQuota ok: %v", err)
	}
	if !qOK.Available || qOK.Total != 1000 || qOK.Used != 120 || qOK.Remain != 880 {
		t.Fatalf("unexpected quota ok: %+v", qOK)
	}

	// 非认证/非风控配额接口不可用时平滑降级返回 Available=false 且错误摘要已脱敏。
	qDeg, err := svc.GetQuota(ctx, "acc-degrade")
	if err != nil {
		t.Fatalf("expected graceful degradation instead of error, got %v", err)
	}
	if qDeg.Available || strings.Contains(qDeg.Message, "secret_q") {
		t.Fatalf("unexpected degraded quota response: %+v", qDeg)
	}

	// 能力不支持返回 ErrUnsupportedCapability。
	if _, err := svc.GetQuota(ctx, "acc-nocap"); !errors.Is(err, provider.ErrUnsupportedCapability) {
		t.Fatalf("expected ErrUnsupportedCapability, got %v", err)
	}

	// 认证过期返回 ErrAuthExpired。
	if _, err := svc.GetQuota(ctx, "acc-expired"); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}
}

func TestService_ListRemoteTasks_MasksURLsAndHandlesUpstreamAuthExpired(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	insertTestAccount(t, database, "acc-rt", string(provider.StatusActiveOpenAPI), nil)

	secretPass := "remote_secret_passkey_444"
	fp := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
		listFn: func(_ context.Context, page int) (*provider.OfflineTaskList, error) {
			if page == 2 {
				return nil, &provider.APIError{
					Sentinel: provider.ErrAuthExpired,
					Channel:  provider.ChannelOpenAPI,
					Message:  "access token expired",
				}
			}
			return &provider.OfflineTaskList{
				Page:        1,
				PageCount:   2,
				PageSize:    20,
				Total:       2,
				ChannelUsed: provider.ChannelOpenAPI,
				Tasks: []provider.OfflineTask{
					{
						InfoHash:    "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
						Name:        "distro.iso",
						Size:        1024,
						URL:         "magnet:?xt=urn:btih:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&tr=https://pt.example.com/ann?passkey=" + secretPass,
						StatusCode:  1,
						Status:      provider.OfflineStatusDownloading,
						PercentDone: 50,
					},
					{
						InfoHash:    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
						Name:        "file.zip",
						Size:        2048,
						URL:         "https://cdn.example.com/dl/file.zip?token=" + secretPass,
						StatusCode:  2,
						Status:      provider.OfflineStatusCompleted,
						PercentDone: 100,
					},
				},
			}, nil
		},
	}

	rt := &fakeAccountRuntime{
		db:        database,
		providers: map[string]provider.CloudProvider{"acc-rt": fp},
	}
	svc := NewService(ServiceConfig{DB: database, Accounts: rt, PollInterval: -1})

	list, err := svc.ListRemoteTasks(ctx, "acc-rt", 1)
	if err != nil {
		t.Fatalf("ListRemoteTasks page 1: %v", err)
	}
	if len(list.Tasks) != 2 {
		t.Fatalf("expected 2 remote tasks, got %d", len(list.Tasks))
	}
	b, _ := json.Marshal(list)
	if strings.Contains(string(b), secretPass) {
		t.Fatalf("remote task list leaked secret passkey/token: %s", b)
	}
	if list.Tasks[0].URLMasked != "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("unexpected masked remote magnet url: %q", list.Tasks[0].URLMasked)
	}

	// 上游返回 ErrAuthExpired 时必须回调 MarkAuthExpired 并向上返回 ErrAuthExpired。
	if _, err := svc.ListRemoteTasks(ctx, "acc-rt", 2); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on page 2, got %v", err)
	}
	if rt.authExpiredHits["acc-rt"] != 1 {
		t.Fatalf("expected MarkAuthExpired to be called once, got %d", rt.authExpiredHits["acc-rt"])
	}
}

func TestService_RouterRiskCircuitIntegration(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	insertTestAccount(t, database, "acc-router", string(provider.StatusActiveOpenAPI), nil)

	rg := risk.NewGuard(risk.Config{
		RequestsPerSecond: 100,
		Burst:             100,
		FileInterval:      0,
		FileJitter:        0,
		BackoffLadder:     []time.Duration{5 * time.Minute},
	})

	fp := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
		addFn: func(context.Context, provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
			return nil, &provider.APIError{
				Sentinel:   provider.ErrRateLimited,
				Channel:    provider.ChannelOpenAPI,
				HTTPStatus: http.StatusTooManyRequests,
				Message:    "rate limited",
			}
		},
	}

	router := provider.NewRouter(provider.RouterConfig{
		AccountID:   "acc-router",
		RoutingMode: provider.RoutingOpenAPIOnly,
		OpenAPI:     fp,
		RiskGuard:   rg,
	})

	rt := &fakeAccountRuntime{
		db:        database,
		riskGuard: rg,
		providers: map[string]provider.CloudProvider{"acc-router": router},
	}
	svc := NewService(ServiceConfig{DB: database, Accounts: rt, PollInterval: -1})

	// 第一次调用触发 429 并开启全局风控熔断。
	if _, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-router",
		URL:       "https://example.com/a.iso",
	}); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}

	// 第二次调用直接被风控熔断守卫拦截返回 risk.ErrCircuitOpen，且不再触达上游。
	beforeCalls := fp.addCalls.Load()
	if _, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-router",
		URL:       "https://example.com/b.iso",
	}); !errors.Is(err, risk.ErrCircuitOpen) {
		t.Fatalf("expected risk.ErrCircuitOpen, got %v", err)
	}
	if fp.addCalls.Load() != beforeCalls {
		t.Fatalf("expected 0 upstream calls while risk circuit is open")
	}
}

func TestService_RouterRiskCircuitExpiryAutoRecovery(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	insertTestAccount(t, database, "acc-recover", string(provider.StatusActiveOpenAPI), nil)

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	rg := risk.NewGuard(risk.Config{
		RequestsPerSecond: 100,
		Burst:             100,
		FileInterval:      0,
		FileJitter:        0,
		BackoffLadder:     []time.Duration{5 * time.Minute},
		Clock:             getNow,
		OnStateChange: func(state risk.AccountState) {
			// 模拟真实 accounts.Manager.HandleRiskStateChange 同步 DB 风控态与过期时间。
			if state.Paused {
				var untilVal any
				if state.PausedUntil != nil {
					untilVal = formatTS(*state.PausedUntil)
				}
				_, _ = database.ExecContext(context.Background(), `
					UPDATE accounts SET status = ?, risk_paused_until = ?, updated_at = ? WHERE id = ?`,
					string(provider.StatusRiskPaused), untilVal, formatTS(getNow()), state.AccountID,
				)
				return
			}
			_, _ = database.ExecContext(context.Background(), `
				UPDATE accounts SET status = ?, risk_paused_until = NULL, updated_at = ? WHERE id = ?`,
				string(provider.StatusActiveOpenAPI), formatTS(getNow()), state.AccountID,
			)
		},
	})

	var rateLimitActive atomic.Bool
	rateLimitActive.Store(true)

	fp := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
		addFn: func(_ context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
			if rateLimitActive.Load() {
				return nil, &provider.APIError{
					Sentinel:   provider.ErrRateLimited,
					Channel:    provider.ChannelOpenAPI,
					HTTPStatus: http.StatusTooManyRequests,
					Message:    "temporary 429 rate limited",
				}
			}
			return &provider.AddOfflineTasksResult{
				ChannelUsed: provider.ChannelOpenAPI,
				Items: []provider.OfflineTaskSubmitItem{
					{URL: req.URLs[0], State: true, InfoHash: "5555555555555555555555555555555555555555"},
				},
			}, nil
		},
		listFn: func(_ context.Context, page int) (*provider.OfflineTaskList, error) {
			return &provider.OfflineTaskList{
				Page:        page,
				PageCount:   1,
				Total:       1,
				ChannelUsed: provider.ChannelOpenAPI,
				Tasks: []provider.OfflineTask{
					{
						InfoHash:    "5555555555555555555555555555555555555555",
						Name:        "recovered.iso",
						Size:        1024,
						StatusCode:  2,
						Status:      provider.OfflineStatusCompleted,
						PercentDone: 100,
					},
				},
			}, nil
		},
	}

	router := provider.NewRouter(provider.RouterConfig{
		AccountID:   "acc-recover",
		RoutingMode: provider.RoutingOpenAPIOnly,
		OpenAPI:     fp,
		RiskGuard:   rg,
		Clock:       getNow,
	})

	rt := &fakeAccountRuntime{
		db:        database,
		riskGuard: rg,
		providers: map[string]provider.CloudProvider{"acc-recover": router},
	}
	svc := NewService(ServiceConfig{
		DB:           database,
		Accounts:     rt,
		Clock:        getNow,
		PollInterval: -1,
	})

	// 1. 首次提交命中 429：开启 5 分钟熔断并置 router 状态为 StatusRiskPaused。
	if _, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-recover",
		URL:       "https://example.com/hit-429.iso",
	}); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if router.AccountStatus() != provider.StatusRiskPaused {
		t.Fatalf("expected router status risk_paused, got %q", router.AccountStatus())
	}

	// 2. 推进时钟 +1m（仍在退避期内）：拦截并返回 risk.ErrCircuitOpen，且零上游请求。
	advance(1 * time.Minute)
	beforeBlockedCalls := fp.addCalls.Load()
	if _, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-recover",
		URL:       "https://example.com/still-blocked.iso",
	}); !errors.Is(err, risk.ErrCircuitOpen) {
		t.Fatalf("expected risk.ErrCircuitOpen during backoff, got %v", err)
	}
	if fp.addCalls.Load() != beforeBlockedCalls {
		t.Fatalf("expected 0 upstream calls during backoff window")
	}

	// 3. 推进时钟 +5m（退避窗口期满）：上游恢复后自动放行试探请求成功，且 router 恢复为 StatusActiveOpenAPI。
	advance(5 * time.Minute)
	rateLimitActive.Store(false)
	if err := rg.CheckCircuit("acc-recover"); err != nil {
		t.Fatalf("expected CheckCircuit == nil after backoff expiry, got %v", err)
	}

	res, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-recover",
		URL:       "magnet:?xt=urn:btih:5555555555555555555555555555555555555555",
	})
	if err != nil {
		t.Fatalf("expected auto-recovery after circuit backoff expired, got error: %v (router status=%s)", err, router.AccountStatus())
	}
	if res.SubmittedCount != 1 {
		t.Fatalf("expected 1 submitted task after recovery, got %+v", res)
	}
	if router.AccountStatus() != provider.StatusActiveOpenAPI {
		t.Fatalf("expected router status restored to active_openapi, got %q", router.AccountStatus())
	}

	// 4. 随后 SyncAccount 也能顺利拉取远端完成对账。
	syncRes, err := svc.SyncAccount(ctx, "acc-recover")
	if err != nil {
		t.Fatalf("SyncAccount after recovery: %v", err)
	}
	if syncRes.CompletedCount != 1 || syncRes.NotifiedCount != 1 {
		t.Fatalf("expected synced completion after recovery, got %+v", syncRes)
	}
}

func TestService_SyncAccount_ConcurrentLocalDeleteSkipsGhostUpdatesAndSSE(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	insertTestAccount(t, database, "acc-race-del", string(provider.StatusActiveOpenAPI), nil)

	bus := events.NewMemoryBus()
	hashHex := "6666666666666666666666666666666666666666"

	var (
		svc        *Service
		taskIDToRm string
	)

	fp := &fakeOfflineProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, OfflineTask: true},
		addFn: func(_ context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
			return &provider.AddOfflineTasksResult{
				ChannelUsed: provider.ChannelOpenAPI,
				Items: []provider.OfflineTaskSubmitItem{
					{URL: req.URLs[0], State: true, InfoHash: hashHex},
				},
			}, nil
		},
		listFn: func(listCtx context.Context, page int) (*provider.OfflineTaskList, error) {
			// 在对账拉取远端列表的窗口内模拟并发 DeleteLocalTask 删除本地记录。
			if err := svc.DeleteLocalTask(listCtx, taskIDToRm); err != nil {
				t.Errorf("concurrent DeleteLocalTask failed: %v", err)
			}
			return &provider.OfflineTaskList{
				Page:        page,
				PageCount:   1,
				Total:       1,
				ChannelUsed: provider.ChannelOpenAPI,
				Tasks: []provider.OfflineTask{
					{
						InfoHash:    hashHex,
						Name:        "deleted-locally.iso",
						Size:        4096,
						StatusCode:  2,
						Status:      provider.OfflineStatusCompleted,
						PercentDone: 100,
					},
				},
			}, nil
		},
	}

	rt := &fakeAccountRuntime{
		db:        database,
		providers: map[string]provider.CloudProvider{"acc-race-del": fp},
	}
	svc = NewService(ServiceConfig{
		DB:           database,
		Accounts:     rt,
		EventBus:     bus,
		PollInterval: -1,
	})

	sub, err := svc.SubmitTasks(ctx, SubmitInput{
		AccountID: "acc-race-del",
		URL:       "magnet:?xt=urn:btih:" + hashHex,
	})
	if err != nil {
		t.Fatalf("SubmitTasks: %v", err)
	}
	taskIDToRm = sub.Tasks[0].ID

	// 在 SyncAccount 前订阅总线，确认不会对已并发删除的记录发出任何幽灵 SSE 或通知事件。
	evCh, cancelEv := bus.Subscribe(ctx, 16)
	defer cancelEv()

	syncRes, err := svc.SyncAccount(ctx, "acc-race-del")
	if err != nil {
		t.Fatalf("SyncAccount: %v", err)
	}
	if syncRes.UpdatedCount != 0 || syncRes.CompletedCount != 0 || syncRes.FailedCount != 0 || syncRes.NotifiedCount != 0 {
		t.Fatalf("expected 0 counts for concurrently deleted local task, got %+v", syncRes)
	}

	select {
	case ev := <-evCh:
		t.Fatalf("expected no ghost SSE/notify event for deleted task, got %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}
