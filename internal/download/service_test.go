package download

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

type stubCloudProvider struct {
	mu        sync.Mutex
	dirs      map[string][]provider.DirEntry
	listCalls int
	urlFn     func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error)
	urlCalls  []string
	caps      provider.Capabilities
}

func (p *stubCloudProvider) UserInfo(context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{UserID: "u-1", UserName: "tester"}, nil
}

func (p *stubCloudProvider) ListDir(_ context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listCalls++
	entries := p.dirs[cid]
	if offset >= int64(len(entries)) {
		return &provider.DirListing{CID: cid, Entries: []provider.DirEntry{}, Total: int64(len(entries)), Offset: offset, Limit: limit, HasMore: false}, nil
	}
	end := offset + limit
	if end > int64(len(entries)) {
		end = int64(len(entries))
	}
	return &provider.DirListing{
		CID:         cid,
		Entries:     entries[offset:end],
		Total:       int64(len(entries)),
		Offset:      offset,
		Limit:       limit,
		HasMore:     end < int64(len(entries)),
		ChannelUsed: provider.ChannelOpenAPI,
	}, nil
}

func (p *stubCloudProvider) Mkdir(context.Context, string, string) (*provider.MkdirResult, error) {
	return nil, errors.New("not implemented")
}

func (p *stubCloudProvider) UploadInit(context.Context, provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return nil, errors.New("not implemented")
}

func (p *stubCloudProvider) UploadResumeToken(context.Context, provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return nil, errors.New("not implemented")
}

func (p *stubCloudProvider) Capabilities() provider.Capabilities {
	if p.caps.Channel == "" {
		return provider.Capabilities{
			Channel:     provider.ChannelOpenAPI,
			ListDir:     true,
			DownloadURL: true,
		}
	}
	return p.caps
}

func (p *stubCloudProvider) GetDownloadURL(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
	p.mu.Lock()
	p.urlCalls = append(p.urlCalls, pickCode)
	fn := p.urlFn
	p.mu.Unlock()
	if fn == nil {
		return nil, errors.New("urlFn not configured")
	}
	return fn(ctx, pickCode)
}

type stubAccountRuntime struct {
	mu              sync.Mutex
	providers       map[string]provider.CloudProvider
	riskGuard       *risk.Guard
	authExpiredList []string
}

func (r *stubAccountRuntime) GetProvider(_ context.Context, accountID string) (provider.CloudProvider, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.providers[accountID]
	if !ok {
		return nil, ErrAccountNotFound
	}
	return p, nil
}

func (r *stubAccountRuntime) MarkAuthExpired(_ context.Context, accountID, authType, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.authExpiredList = append(r.authExpiredList, accountID+":"+authType+":"+reason)
	return nil
}

func (r *stubAccountRuntime) RiskGuard() *risk.Guard {
	return r.riskGuard
}

func waitForTaskStatus(t *testing.T, svc *Service, taskID string, wantStatuses ...string) *Task {
	t.Helper()
	wantSet := make(map[string]struct{}, len(wantStatuses))
	for _, s := range wantStatuses {
		wantSet[s] = struct{}{}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		task, err := svc.GetTask(context.Background(), taskID)
		if err != nil {
			t.Fatalf("get task %s: %v", taskID, err)
		}
		if _, ok := wantSet[task.Status]; ok && !task.Running {
			return task
		}
		time.Sleep(15 * time.Millisecond)
	}
	task, _ := svc.GetTask(context.Background(), taskID)
	t.Fatalf("timed out waiting for task %s status in %v; current=%+v", taskID, wantStatuses, task)
	return nil
}

func TestServiceCompareRemoteOnlyBatchImportPriorityAndNotifyRedaction(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	seedTestAccount(t, database, "acc-1")
	seedTestAccount(t, database, "acc-2")

	smallBytes := []byte("small-remote-only-file")
	bigBytes := bytes.Repeat([]byte("BIG-REMOTE-ONLY-PAYLOAD-"), 512)
	filesByPC := map[string][]byte{
		"pc-small": smallBytes,
		"pc-big":   bigBytes,
	}

	// 启动测试 CDN 与 Webhook 接收端（端到端验证 notify 脱敏负载）
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pc := strings.TrimPrefix(r.URL.Path, "/dl/")
		data, ok := filesByPC[pc]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer cdnSrv.Close()

	var (
		webhookMu   sync.Mutex
		webhookBody string
		webhookCh   = make(chan struct{}, 2)
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		webhookMu.Lock()
		webhookBody = string(raw)
		webhookMu.Unlock()
		select {
		case webhookCh <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSrv.Close()

	// 配置 notify.Service 订阅 download_task
	bus := events.NewMemoryBus()
	masterKey, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(t.TempDir(), ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(masterKey)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}
	notifySvc := notify.NewService(notify.ServiceConfig{
		DB:         database,
		Vault:      vault,
		EventBus:   bus,
		HTTPClient: webhookSrv.Client(),
	})
	if _, err := notifySvc.CreateChannel(ctx, notify.CreateChannelInput{
		Name:        "测试告警通道",
		ChannelType: notify.ChannelWebhook,
		WebhookURL:  webhookSrv.URL + "/hook",
		Events:      []string{notify.EventDownloadTask},
	}); err != nil {
		t.Fatalf("create notify channel: %v", err)
	}
	notifyCtx, notifyCancel := context.WithCancel(ctx)
	defer notifyCancel()
	notifySvc.Start(notifyCtx)

	// 订阅 SSE 事件流，验证 download.progress 与 download.task_updated 无宿主机路径或签名 URL
	sseCh, sseCancel := bus.Subscribe(ctx, 128)
	defer sseCancel()

	// 准备 v0.2 compare_runs 与 compare_items（含 remote_only 与 local_only 干扰项）
	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	srcDir := t.TempDir()
	if _, err := database.ExecContext(ctx, `
		INSERT INTO compare_runs (id, account_id, local_root, remote_cid, remote_path_display, status, remote_only_count, started_at, updated_at)
		VALUES ('cmp-run-1', 'acc-1', ?, 'cid-media', '/PrivateAlbum', 'completed', 2, ?, ?)`,
		srcDir, nowStr, nowStr,
	); err != nil {
		t.Fatalf("insert compare_runs: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO compare_items (run_id, category, rel_path, remote_path, local_size, remote_size, local_sha1, remote_sha1, remote_file_id, remote_pick_code, note)
		VALUES
			('cmp-run-1', 'remote_only', 'sub/secret-small.txt', 'sub/secret-small.txt', 0, ?, '', ?, 'f-small', 'pc-small', ''),
			('cmp-run-1', 'remote_only', 'sub/secret-big.mkv', 'sub/secret-big.mkv', 0, ?, '', ?, 'f-big', 'pc-big', ''),
			('cmp-run-1', 'local_only',  'sub/only-local.txt', '', 10, 0, '', '', '', '', '')`,
		len(smallBytes), sha1HexUpper(smallBytes),
		len(bigBytes), sha1HexUpper(bigBytes),
	); err != nil {
		t.Fatalf("insert compare_items: %v", err)
	}

	dlDir := t.TempDir()
	stubProv := &stubCloudProvider{
		urlFn: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{
				URL:         cdnSrv.URL + "/dl/" + pickCode + "?t=9999999999&sig=super-secret-sig",
				Headers:     map[string]string{"User-Agent": "115Deck/0.3"},
				ChannelUsed: provider.ChannelOpenAPI,
			}, nil
		},
	}
	rt := &stubAccountRuntime{
		providers: map[string]provider.CloudProvider{"acc-1": stubProv},
		riskGuard: risk.NewGuard(risk.Config{
			RequestsPerSecond: 100,
			Burst:             100,
			FileInterval:      0,
			FileJitter:        0,
		}),
	}
	zero := 0
	svc := NewService(ServiceConfig{
		DB:               database,
		Accounts:         rt,
		EventBus:         bus,
		DownloadDir:      dlDir,
		DataDir:          t.TempDir(),
		HTTPClient:       cdnSrv.Client(),
		CheckMountFunc:   mockMountRW,
		ProgressInterval: 1 * time.Millisecond,
		ProgressBytes:    64,
	})

	// 归属账号不匹配应报错
	if _, err := svc.CreateTask(ctx, CreateTaskInput{
		AccountID:    "acc-2",
		SourceType:   SourceTypeCompareRemoteOnly,
		CompareRunID: "cmp-run-1",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected account mismatch ErrInvalidInput, got %v", err)
	}

	// 正常联动 compare_remote_only 创建并自动执行（不传 account_id 应自动继承 compare_run.account_id）
	task, err := svc.CreateTask(ctx, CreateTaskInput{
		Name:           "家庭备份补全 secret-big.mkv " + dlDir,
		SourceType:     SourceTypeCompareRemoteOnly,
		CompareRunID:   "cmp-run-1",
		DestSubdir:     "restored",
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if err != nil {
		t.Fatalf("CreateTask compare_remote_only failed: %v", err)
	}
	if task.AccountID != "acc-1" || task.TotalFiles != 2 {
		t.Fatalf("unexpected task header: %+v", task)
	}

	finalTask := waitForTaskStatus(t, svc, task.ID, TaskStatusCompleted)
	if finalTask.CompletedFiles != 2 || finalTask.FailedFiles != 0 || finalTask.ConflictFiles != 0 {
		t.Fatalf("unexpected final counts: %+v", finalTask)
	}

	// 验证大文件优先出队顺序（pc-big 必须先于 pc-small 获取直链）
	stubProv.mu.Lock()
	order := append([]string(nil), stubProv.urlCalls...)
	stubProv.mu.Unlock()
	if len(order) != 2 || order[0] != "pc-big" || order[1] != "pc-small" {
		t.Fatalf("expected largest-file-first order [pc-big pc-small], got %v", order)
	}

	// 验证两个文件都已落盘且 SHA-1 正确，且隔离源目录 srcDir 零写入
	if got, err := os.ReadFile(filepath.Join(dlDir, "restored", "sub", "secret-big.mkv")); err != nil || !bytes.Equal(got, bigBytes) {
		t.Fatalf("big file mismatch (err=%v)", err)
	}
	if got, err := os.ReadFile(filepath.Join(dlDir, "restored", "sub", "secret-small.txt")); err != nil || !bytes.Equal(got, smallBytes) {
		t.Fatalf("small file mismatch (err=%v)", err)
	}
	if entries, _ := os.ReadDir(srcDir); len(entries) != 0 {
		t.Fatalf("source dir must remain untouched, found %d entries", len(entries))
	}

	// 验证 SSE 事件与脱敏通知负载均不泄露宿主机路径、签名 URL 或文件名
	select {
	case <-webhookCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for notify webhook delivery")
	}
	webhookMu.Lock()
	gotHook := webhookBody
	webhookMu.Unlock()
	for _, forbidden := range []string{dlDir, "secret-big.mkv", "secret-small.txt", "super-secret-sig", "PrivateAlbum"} {
		if strings.Contains(gotHook, forbidden) {
			t.Fatalf("notify webhook leaked sensitive literal %q: %s", forbidden, gotHook)
		}
	}

	var sawProgress, sawUpdated, sawNotifyEvent bool
	drainDeadline := time.After(200 * time.Millisecond)
drainLoop:
	for {
		select {
		case ev := <-sseCh:
			rawJSON, _ := json.Marshal(ev.Payload)
			text := string(rawJSON)
			if strings.Contains(text, dlDir) || strings.Contains(text, "super-secret-sig") {
				t.Fatalf("event %s leaked sensitive path or signed URL: %s", ev.Type, text)
			}
			switch ev.Type {
			case EventDownloadProgress:
				sawProgress = true
			case EventDownloadTaskUpdated:
				sawUpdated = true
			case notify.BusEventDownloadTaskCompleted:
				sawNotifyEvent = true
				if strings.Contains(text, "secret-big.mkv") || strings.Contains(text, "secret-small.txt") {
					t.Fatalf("notify bus event leaked filename: %s", text)
				}
			}
		case <-drainDeadline:
			break drainLoop
		}
	}
	if !sawProgress || !sawUpdated || !sawNotifyEvent {
		t.Fatalf("expected SSE progress/updated/notify events, got progress=%v updated=%v notify=%v", sawProgress, sawUpdated, sawNotifyEvent)
	}
}

func TestServiceRestartRecoveryPreservesPartAndResumes(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	seedTestAccount(t, database, "acc-1")

	payload := bytes.Repeat([]byte("RESTART-RESUME-DATA-"), 2048) // 40 KiB
	wantSHA1 := sha1HexUpper(payload)
	splitAt := 16384

	var sawRange string
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		sawRange = rng
		if strings.HasPrefix(rng, "bytes=") {
			start, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
			part := payload[start:]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(len(part)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(part)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer cdnSrv.Close()

	dlDir := t.TempDir()
	// 模拟上次进程崩溃残留的磁盘 .115deck.part 与 SQLite running/downloading 记录
	partRel := "recover/movie.mkv" + PartFileSuffix
	partAbs := filepath.Join(dlDir, filepath.FromSlash(partRel))
	if err := os.MkdirAll(filepath.Dir(partAbs), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(partAbs, payload[:splitAt], 0o644); err != nil {
		t.Fatalf("seed part: %v", err)
	}

	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	if _, err := database.ExecContext(ctx, `
		INSERT INTO download_tasks (
			id, account_id, name, source_type, remote_cid, remote_path_display, dest_subdir,
			conflict_policy, concurrency, file_interval_ms, jitter_ms, rate_limit_kbps,
			status, total_files, total_bytes, downloaded_bytes, created_at, started_at, updated_at
		) VALUES (
			'task-crashed', 'acc-1', '崩溃前任务', 'file', '0', '/movie.mkv', 'recover',
			'skip_and_record', 1, 0, 0, 0,
			'running', 1, ?, ?, ?, ?, ?
		)`, len(payload), splitAt, nowStr, nowStr, nowStr,
	); err != nil {
		t.Fatalf("seed crashed task: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO download_items (
			id, task_id, account_id, remote_pick_code, file_name, rel_path,
			expected_size, expected_sha1, downloaded_bytes, part_rel_path, final_rel_path,
			etag, status, created_at, updated_at
		) VALUES (
			'item-crashed', 'task-crashed', 'acc-1', 'pc-rec', 'movie.mkv', 'movie.mkv',
			?, ?, ?, ?, 'recover/movie.mkv',
			'"etag-rec"', 'downloading', ?, ?
		)`, len(payload), wantSHA1, splitAt, partRel, nowStr, nowStr,
	); err != nil {
		t.Fatalf("seed crashed item: %v", err)
	}

	stubProv := &stubCloudProvider{
		urlFn: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{
				URL:         cdnSrv.URL + "/movie.mkv",
				ChannelUsed: provider.ChannelCookie,
			}, nil
		},
	}
	svc := NewService(ServiceConfig{
		DB:             database,
		Accounts:       &stubAccountRuntime{providers: map[string]provider.CloudProvider{"acc-1": stubProv}},
		DownloadDir:    dlDir,
		DataDir:        t.TempDir(),
		HTTPClient:     cdnSrv.Client(),
		CheckMountFunc: mockMountRW,
	})

	// 1. 启动自愈：running -> interrupted, downloading -> pending，且磁盘 .part 保持完好
	rec, err := svc.Start(ctx)
	if err != nil {
		t.Fatalf("Start recovery failed: %v", err)
	}
	if rec.RecoveredTasks != 1 || rec.ResetItems != 1 {
		t.Fatalf("expected 1 recovered task and 1 reset item, got %+v", rec)
	}
	if _, statErr := os.Stat(partAbs); statErr != nil {
		t.Fatalf("expected .part preserved on recovery, err=%v", statErr)
	}
	taskBefore, err := svc.GetTask(ctx, "task-crashed")
	if err != nil || taskBefore.Status != TaskStatusInterrupted || !taskBefore.Resumable {
		t.Fatalf("expected interrupted resumable task, got %+v (err=%v)", taskBefore, err)
	}

	// 2. ResumeTask 从原 .part 偏移发起 Range 206 续传并完成全量 SHA-1 落盘
	if _, err := svc.ResumeTask(ctx, "task-crashed"); err != nil {
		t.Fatalf("ResumeTask failed: %v", err)
	}
	doneTask := waitForTaskStatus(t, svc, "task-crashed", TaskStatusCompleted)
	if doneTask.CompletedFiles != 1 || doneTask.DownloadedBytes != int64(len(payload)) {
		t.Fatalf("unexpected resumed task summary: %+v", doneTask)
	}
	if sawRange != fmt.Sprintf("bytes=%d-", splitAt) {
		t.Fatalf("expected Range bytes=%d- after restart recovery, got %q", splitAt, sawRange)
	}
	got, err := os.ReadFile(filepath.Join(dlDir, "recover", "movie.mkv"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("recovered final file mismatch (err=%v)", err)
	}
}

func TestServiceDirModeFreshCacheVsListDirAndRiskAuthLifecycle(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	seedTestAccount(t, database, "acc-1")

	fileA := []byte("alpha-content")
	fileB := []byte("beta-content-longer")
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pc-a":
			_, _ = w.Write(fileA)
		case "/pc-b":
			_, _ = w.Write(fileB)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer cdnSrv.Close()

	// 1. 写入新鲜 remote_tree_cache，验证 dir 模式默认复用缓存（零 ListDir 调用）
	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	if _, err := database.ExecContext(ctx, `
		INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, cached_at, snapshot_id, rel_path)
		VALUES
			('rc-dir', 'acc-1', 'cid-sub', 'cid-root', 'nested', 1, 0, '', '', ?, '', 'nested'),
			('rc-a',   'acc-1', 'f-a',     'cid-root', 'a.txt',  0, ?, ?, 'pc-a', ?, '', 'a.txt'),
			('rc-b',   'acc-1', 'f-b',     'cid-sub',  'b.txt',  0, ?, ?, 'pc-b', ?, '', 'nested/b.txt')`,
		nowStr, len(fileA), sha1HexUpper(fileA), nowStr, len(fileB), sha1HexUpper(fileB), nowStr,
	); err != nil {
		t.Fatalf("seed remote_tree_cache: %v", err)
	}

	var mode atomic.Int32 // 0=ok, 1=rate_limited, 2=auth_expired
	stubProv := &stubCloudProvider{
		dirs: map[string][]provider.DirEntry{
			"cid-live": {
				{FileID: "f-live", Name: "live.txt", IsDir: false, Size: int64(len(fileA)), SHA1: sha1HexUpper(fileA), PickCode: "pc-a"},
			},
		},
		urlFn: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			switch mode.Load() {
			case 1:
				return nil, provider.ErrRateLimited
			case 2:
				return nil, &provider.APIError{Sentinel: provider.ErrAuthExpired, Channel: provider.ChannelOpenAPI, Message: "token expired"}
			default:
				return &provider.DownloadURLResult{URL: cdnSrv.URL + "/" + pickCode, ChannelUsed: provider.ChannelOpenAPI}, nil
			}
		},
	}
	rg := risk.NewGuard(risk.Config{
		RequestsPerSecond: 100,
		Burst:             100,
		FileInterval:      0,
		FileJitter:        0,
	})
	rt := &stubAccountRuntime{
		providers: map[string]provider.CloudProvider{"acc-1": stubProv},
		riskGuard: rg,
	}

	dlDir := t.TempDir()
	zero := 0
	svc := NewService(ServiceConfig{
		DB:             database,
		Accounts:       rt,
		DownloadDir:    dlDir,
		DataDir:        t.TempDir(),
		HTTPClient:     cdnSrv.Client(),
		CheckMountFunc: mockMountRW,
	})

	// 复用新鲜缓存
	dirTask, err := svc.CreateTask(ctx, CreateTaskInput{
		AccountID:      "acc-1",
		SourceType:     SourceTypeDir,
		RemoteCID:      "cid-root",
		DestSubdir:     "from-cache",
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if err != nil {
		t.Fatalf("CreateTask dir (cache) failed: %v", err)
	}
	waitForTaskStatus(t, svc, dirTask.ID, TaskStatusCompleted)
	if stubProv.listCalls != 0 {
		t.Fatalf("expected 0 ListDir calls when fresh cache hit, got %d", stubProv.listCalls)
	}
	if _, err := os.Stat(filepath.Join(dlDir, "from-cache", "nested", "b.txt")); err != nil {
		t.Fatalf("expected nested/b.txt downloaded from cache: %v", err)
	}

	// 禁用缓存强制经 ListDir 展开
	useCacheFalse := false
	liveTask, err := svc.CreateTask(ctx, CreateTaskInput{
		AccountID:      "acc-1",
		SourceType:     SourceTypeDir,
		RemoteCID:      "cid-live",
		DestSubdir:     "from-live",
		UseCache:       &useCacheFalse,
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if err != nil {
		t.Fatalf("CreateTask dir (live) failed: %v", err)
	}
	waitForTaskStatus(t, svc, liveTask.ID, TaskStatusCompleted)
	if stubProv.listCalls != 1 {
		t.Fatalf("expected 1 ListDir call when cache disabled, got %d", stubProv.listCalls)
	}

	// 2. 风控限流 -> paused_risk，不丢 .part，解除风控后 Resume 成功
	mode.Store(1)
	riskTask, err := svc.CreateTask(ctx, CreateTaskInput{
		AccountID:      "acc-1",
		SourceType:     SourceTypeFile,
		PickCode:       "pc-a",
		FileName:       "risk-file.txt",
		ExpectedSize:   int64(len(fileA)),
		ExpectedSHA1:   sha1HexUpper(fileA),
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if err != nil {
		t.Fatalf("CreateTask risk failed: %v", err)
	}
	waitForTaskStatus(t, svc, riskTask.ID, TaskStatusPausedRisk)

	rg.ResumeAccount("acc-1")
	mode.Store(0)
	if _, err := svc.ResumeTask(ctx, riskTask.ID); err != nil {
		t.Fatalf("ResumeTask after risk failed: %v", err)
	}
	waitForTaskStatus(t, svc, riskTask.ID, TaskStatusCompleted)

	// 3. 认证过期 -> failed 并调用 MarkAuthExpired
	mode.Store(2)
	authTask, err := svc.CreateTask(ctx, CreateTaskInput{
		AccountID:      "acc-1",
		SourceType:     SourceTypeFile,
		PickCode:       "pc-b",
		FileName:       "auth-fail.txt",
		ExpectedSize:   int64(len(fileB)),
		ExpectedSHA1:   sha1HexUpper(fileB),
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if err != nil {
		t.Fatalf("CreateTask auth-fail failed: %v", err)
	}
	waitForTaskStatus(t, svc, authTask.ID, TaskStatusFailed)
	rt.mu.Lock()
	expiredCount := len(rt.authExpiredList)
	rt.mu.Unlock()
	if expiredCount == 0 {
		t.Fatal("expected MarkAuthExpired invoked on ErrAuthExpired")
	}

	// 4. DeleteTask：清理非运行态任务的未完成 .part，绝不删除已落盘最终文件
	partFile := filepath.Join(dlDir, "auth-fail.txt"+PartFileSuffix)
	if err := os.WriteFile(partFile, []byte("partial"), 0o644); err != nil {
		t.Fatalf("seed part: %v", err)
	}
	delRes, err := svc.DeleteTask(ctx, authTask.ID, true)
	if err != nil {
		t.Fatalf("DeleteTask failed: %v", err)
	}
	if !delRes.Deleted || !delRes.LocalOnly || delRes.CleanedPartFiles != 1 {
		t.Fatalf("unexpected DeleteTask result: %+v", delRes)
	}
	if _, err := os.Lstat(partFile); !os.IsNotExist(err) {
		t.Fatalf("expected uncompleted .part cleaned")
	}
	// 删除已完成任务即使 cleanupPart=true 也绝不能删除已落盘文件
	if _, err := svc.DeleteTask(ctx, riskTask.ID, true); err != nil {
		t.Fatalf("DeleteTask completed failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dlDir, "risk-file.txt")); err != nil {
		t.Fatalf("DeleteTask must NEVER delete committed local file: %v", err)
	}
}

func TestServiceCompareSubsetPauseCancelAndGracefulStop(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	seedTestAccount(t, database, "acc-1")

	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	srcDir := t.TempDir()
	if _, err := database.ExecContext(ctx, `
		INSERT INTO compare_runs (id, account_id, local_root, remote_cid, remote_path_display, status, remote_only_count, started_at, updated_at)
		VALUES ('cmp-sub', 'acc-1', ?, '0', '/', 'completed', 2, ?, ?)`,
		srcDir, nowStr, nowStr,
	); err != nil {
		t.Fatalf("insert compare_runs: %v", err)
	}
	res1, err := database.ExecContext(ctx, `
		INSERT INTO compare_items (run_id, category, rel_path, remote_path, local_size, remote_size, local_sha1, remote_sha1, remote_file_id, remote_pick_code, note)
		VALUES ('cmp-sub', 'remote_only', 'one.bin', 'one.bin', 0, 65536, '', ?, 'f-1', 'pc-1', '')`,
		sha1HexUpper(bytes.Repeat([]byte("A"), 65536)),
	)
	if err != nil {
		t.Fatalf("insert item 1: %v", err)
	}
	id1, _ := res1.LastInsertId()
	if _, err := database.ExecContext(ctx, `
		INSERT INTO compare_items (run_id, category, rel_path, remote_path, local_size, remote_size, local_sha1, remote_sha1, remote_file_id, remote_pick_code, note)
		VALUES ('cmp-sub', 'remote_only', 'two.bin', 'two.bin', 0, 1024, '', ?, 'f-2', 'pc-2', '')`,
		sha1HexUpper(bytes.Repeat([]byte("B"), 1024)),
	); err != nil {
		t.Fatalf("insert item 2: %v", err)
	}

	payload1 := bytes.Repeat([]byte("A"), 65536)
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		start := 0
		if strings.HasPrefix(rng, "bytes=") {
			start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
			part := payload1[start:]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload1)-1, len(payload1)))
			w.Header().Set("Content-Length", strconv.Itoa(len(part)))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload1)))
			w.WriteHeader(http.StatusOK)
		}
		// 分小块写入便于测试途中 PauseTask
		chunk := 4096
		for pos := start; pos < len(payload1); pos += chunk {
			end := pos + chunk
			if end > len(payload1) {
				end = len(payload1)
			}
			_, writeErr := w.Write(payload1[pos:end])
			if writeErr != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if start == 0 {
				time.Sleep(25 * time.Millisecond)
			}
		}
	}))
	defer cdnSrv.Close()

	stubProv := &stubCloudProvider{
		urlFn: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: cdnSrv.URL + "/" + pickCode}, nil
		},
	}
	bus := events.NewMemoryBus()
	progCh, progCancel := bus.Subscribe(ctx, 64)
	defer progCancel()

	dlDir := t.TempDir()
	zero := 0
	svc := NewService(ServiceConfig{
		DB:               database,
		Accounts:         &stubAccountRuntime{providers: map[string]provider.CloudProvider{"acc-1": stubProv}},
		EventBus:         bus,
		DownloadDir:      dlDir,
		DataDir:          t.TempDir(),
		HTTPClient:       cdnSrv.Client(),
		CheckMountFunc:   mockMountRW,
		ProgressInterval: 5 * time.Millisecond,
		ProgressBytes:    2048,
	})

	// 仅导入指定 item_ids=[id1]
	task, err := svc.CreateTask(ctx, CreateTaskInput{
		SourceType:     SourceTypeCompareRemoteOnly,
		CompareRunID:   "cmp-sub",
		ItemIDs:        []int64{id1},
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if err != nil {
		t.Fatalf("CreateTask subset failed: %v", err)
	}
	if task.TotalFiles != 1 {
		t.Fatalf("expected 1 file in subset task, got %d", task.TotalFiles)
	}

	// 确定性等待至少一个块真实写入 .part（通过 download.progress 事件同步），再暂停
	waitProgDeadline := time.After(3 * time.Second)
waitWritten:
	for {
		select {
		case ev := <-progCh:
			if ev.Type == EventDownloadProgress {
				if p, ok := ev.Payload.(ProgressPayload); ok && p.Phase == "downloading" && p.DownloadedBytes > 0 {
					break waitWritten
				}
			}
		case <-waitProgDeadline:
			t.Fatal("timed out waiting for downloading progress event")
		}
	}

	if _, err := svc.DeleteTask(ctx, task.ID, false); !errors.Is(err, ErrTaskRunning) {
		t.Fatalf("expected ErrTaskRunning on deleting active task, got %v", err)
	}
	paused, err := svc.PauseTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("PauseTask failed: %v", err)
	}
	if paused.Status != TaskStatusPaused || !paused.Resumable {
		t.Fatalf("expected paused resumable task, got %+v", paused)
	}
	partInfo, statErr := os.Stat(filepath.Join(dlDir, "one.bin"+PartFileSuffix))
	if statErr != nil || partInfo.Size() == 0 {
		t.Fatalf("expected non-empty .part preserved after pause, err=%v", statErr)
	}

	// 恢复续传并完成，同时验证 Summary、ListTasks、ListItems
	if _, err := svc.ResumeTask(ctx, task.ID); err != nil {
		t.Fatalf("ResumeTask failed: %v", err)
	}
	waitForTaskStatus(t, svc, task.ID, TaskStatusCompleted)

	got, err := os.ReadFile(filepath.Join(dlDir, "one.bin"))
	if err != nil || !bytes.Equal(got, payload1) {
		t.Fatalf("resumed file content mismatch (err=%v)", err)
	}

	itemsPage, err := svc.ListItems(ctx, task.ID, ListItemsFilter{Status: ItemStatusCompleted, Search: "one"})
	if err != nil || itemsPage.Total != 1 || len(itemsPage.Items) != 1 {
		t.Fatalf("unexpected ListItems: %+v (err=%v)", itemsPage, err)
	}
	sum, err := svc.Summary(ctx, "acc-1")
	if err != nil || sum.CompletedTasks != 1 || sum.CompletedFiles != 1 || !sum.Storage.Enabled {
		t.Fatalf("unexpected Summary: %+v (err=%v)", sum, err)
	}

	// 验证 Stop 优雅停机将进行中任务转为 interrupted 并保留 .part，随后 CancelTask 置为 cancelled
	task2, err := svc.CreateTask(ctx, CreateTaskInput{
		AccountID:      "acc-1",
		SourceType:     SourceTypeFile,
		PickCode:       "pc-1",
		FileName:       "graceful.bin",
		ExpectedSize:   int64(len(payload1)),
		ExpectedSHA1:   sha1HexUpper(payload1),
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if err != nil {
		t.Fatalf("CreateTask graceful failed: %v", err)
	}
	waitProgDeadline2 := time.After(3 * time.Second)
waitWritten2:
	for {
		select {
		case ev := <-progCh:
			if ev.Type == EventDownloadProgress {
				if p, ok := ev.Payload.(ProgressPayload); ok && p.TaskID == task2.ID && p.Phase == "downloading" && p.DownloadedBytes > 0 {
					break waitWritten2
				}
			}
		case <-waitProgDeadline2:
			t.Fatal("timed out waiting for graceful task progress")
		}
	}
	svc.Stop(ctx)
	interrupted, err := svc.GetTask(ctx, task2.ID)
	if err != nil || interrupted.Status != TaskStatusInterrupted || interrupted.Running {
		t.Fatalf("expected interrupted non-running task after Stop, got %+v (err=%v)", interrupted, err)
	}
	cancelled, err := svc.CancelTask(ctx, task2.ID)
	if err != nil || cancelled.Status != TaskStatusCancelled {
		t.Fatalf("expected cancelled after CancelTask, got %+v (err=%v)", cancelled, err)
	}
}

func TestServiceChecksumMismatchResumeRedownloadsFromZero(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	seedTestAccount(t, database, "acc-1")

	goodBytes := bytes.Repeat([]byte("GOOD-PAYLOAD-BYTES-"), 128)
	corruptBytes := bytes.Repeat([]byte("BAD!-PAYLOAD-BYTES-"), 128) // 与 goodBytes 等长但 SHA-1 不同
	if len(goodBytes) != len(corruptBytes) {
		t.Fatalf("fixture length mismatch")
	}
	wantSHA1 := sha1HexUpper(goodBytes)

	var (
		serveGood   atomic.Bool
		httpReqs    atomic.Int32
		secondRange string
		mu          sync.Mutex
	)
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := httpReqs.Add(1)
		if n == 2 {
			mu.Lock()
			secondRange = r.Header.Get("Range")
			mu.Unlock()
		}
		if serveGood.Load() {
			w.Header().Set("ETag", `"etag-good"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(goodBytes)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(goodBytes)
			return
		}
		w.Header().Set("ETag", `"etag-corrupt"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(corruptBytes)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(corruptBytes)
	}))
	defer cdnSrv.Close()

	stubProv := &stubCloudProvider{
		urlFn: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{
				URL:         cdnSrv.URL + "/" + pickCode,
				ChannelUsed: provider.ChannelOpenAPI,
			}, nil
		},
	}

	dlDir := t.TempDir()
	zero := 0
	svc := NewService(ServiceConfig{
		DB:             database,
		Accounts:       &stubAccountRuntime{providers: map[string]provider.CloudProvider{"acc-1": stubProv}},
		DownloadDir:    dlDir,
		DataDir:        t.TempDir(),
		HTTPClient:     cdnSrv.Client(),
		CheckMountFunc: mockMountRW,
	})

	// 1. 首次下载收到等长损坏数据 -> ErrChecksumMismatch -> failed，损坏 .part 被清理且不落盘
	task, err := svc.CreateTask(ctx, CreateTaskInput{
		AccountID:      "acc-1",
		SourceType:     SourceTypeFile,
		PickCode:       "pc-corrupt-resume",
		FileName:       "verify-resume.bin",
		ExpectedSize:   int64(len(goodBytes)),
		ExpectedSHA1:   wantSHA1,
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	failedTask := waitForTaskStatus(t, svc, task.ID, TaskStatusFailed)
	if !failedTask.Resumable || failedTask.FailedFiles != 1 {
		t.Fatalf("expected failed resumable task, got %+v", failedTask)
	}
	if _, statErr := os.Lstat(filepath.Join(dlDir, "verify-resume.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("final file must not exist after checksum mismatch, statErr=%v", statErr)
	}
	if _, partErr := os.Lstat(filepath.Join(dlDir, "verify-resume.bin"+PartFileSuffix)); !os.IsNotExist(partErr) {
		t.Fatalf("corrupted .part must be removed after checksum mismatch, partErr=%v", partErr)
	}
	itemsAfterFail, err := svc.ListItems(ctx, task.ID, ListItemsFilter{})
	if err != nil || len(itemsAfterFail.Items) != 1 {
		t.Fatalf("ListItems after fail: %+v (err=%v)", itemsAfterFail, err)
	}
	if itemsAfterFail.Items[0].DownloadedBytes != 0 || itemsAfterFail.Items[0].ETag != "" {
		t.Fatalf("expected item downloaded_bytes=0 and etag='' reset, got %+v", itemsAfterFail.Items[0])
	}

	// 2. 上游恢复正常数据后调用 ResumeTask -> 必须从 0 重新发起 HTTP 请求并校验落盘成功
	serveGood.Store(true)
	if _, err := svc.ResumeTask(ctx, task.ID); err != nil {
		t.Fatalf("ResumeTask after checksum mismatch failed: %v", err)
	}
	doneTask := waitForTaskStatus(t, svc, task.ID, TaskStatusCompleted)
	if doneTask.CompletedFiles != 1 || doneTask.FailedFiles != 0 {
		t.Fatalf("expected completed task after resume, got %+v", doneTask)
	}
	if httpReqs.Load() != 2 {
		t.Fatalf("expected 2 HTTP download requests (initial corrupt + fresh resume), got %d", httpReqs.Load())
	}
	mu.Lock()
	gotSecondRange := secondRange
	mu.Unlock()
	if gotSecondRange != "" {
		t.Fatalf("expected fresh full download without Range header on resume, got Range=%q", gotSecondRange)
	}
	got, err := os.ReadFile(filepath.Join(dlDir, "verify-resume.bin"))
	if err != nil || !bytes.Equal(got, goodBytes) {
		t.Fatalf("final recovered file content mismatch (err=%v)", err)
	}
}

func TestCancelledClaimReleasesSQLiteWriter(t *testing.T) {
	database := openTestDB(t)
	seedTestAccount(t, database, "acc-claim")
	if _, err := database.Exec(`
		INSERT INTO download_tasks (id, account_id, name, source_type, status, created_at, updated_at)
		VALUES ('queue', 'acc-claim', '待领取', 'file', 'running', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
		INSERT INTO download_items (id, task_id, account_id, remote_pick_code, file_name, rel_path, created_at, updated_at)
		VALUES ('item', 'queue', 'acc-claim', 'pc', 'sample.bin', 'sample.bin', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	svc := NewService(ServiceConfig{DB: database})
	// 取消与实际领取竞争。若取消先发生，原文件必须仍能领取。每轮都实际写入以验证写锁已释放。
	for i := 0; i < 64; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		go cancel()
		item, err := svc.claimNextItem(ctx, "queue")
		<-ctx.Done()
		if errors.Is(err, context.Canceled) {
			item, err = svc.claimNextItem(context.Background(), "queue")
		}
		if err != nil || item == nil || item.ID != "item" || item.Status != ItemStatusDownloading {
			t.Fatalf("claim after cancellation %d: item=%+v err=%v", i, item, err)
		}
		if _, err := database.Exec("UPDATE download_items SET status = 'pending' WHERE id = 'item'"); err != nil {
			t.Fatalf("write after cancellation %d: %v", i, err)
		}
	}
}

func TestServiceRouterRiskCircuitSingleTripNoDoubleTrigger(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	seedTestAccount(t, database, "acc-router-risk")

	bus := events.NewMemoryBus()
	evCh, evCancel := bus.Subscribe(ctx, 64)
	defer evCancel()

	rg := risk.NewGuard(risk.Config{
		RequestsPerSecond: 100,
		Burst:             100,
		FileInterval:      0,
		FileJitter:        0,
		BackoffLadder:     []time.Duration{1 * time.Minute, 5 * time.Minute},
		EventBus:          bus,
	})

	// 构造返回 HTTP 429 的 CDN，用于同时验证场景 B（CDN 直接 429 仍触发单次熔断）
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer cdnSrv.Close()

	var upstreamRateLimited atomic.Bool
	upstreamRateLimited.Store(true)

	openAPIStub := &stubCloudProvider{
		urlFn: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			if upstreamRateLimited.Load() {
				return nil, &provider.APIError{
					Sentinel:   provider.ErrRateLimited,
					Channel:    provider.ChannelOpenAPI,
					Operation:  "downloadURL",
					HTTPStatus: http.StatusTooManyRequests,
					Message:    "upstream 429 rate limited",
				}
			}
			return &provider.DownloadURLResult{
				URL:         cdnSrv.URL + "/cdn-429",
				SHA1:        sha1HexUpper(make([]byte, 1024)),
				ChannelUsed: provider.ChannelOpenAPI,
			}, nil
		},
	}

	router := provider.NewRouter(provider.RouterConfig{
		AccountID:           "acc-router-risk",
		RoutingMode:         provider.RoutingOpenAPIOnly,
		AllowCookieFallback: false,
		OpenAPI:             openAPIStub,
		RiskGuard:           rg,
		EventBus:            bus,
	})

	rt := &stubAccountRuntime{
		providers: map[string]provider.CloudProvider{"acc-router-risk": router},
		riskGuard: rg,
	}

	dlDir := t.TempDir()
	zero := 0
	svc := NewService(ServiceConfig{
		DB:             database,
		Accounts:       rt,
		EventBus:       bus,
		DownloadDir:    dlDir,
		DataDir:        t.TempDir(),
		HTTPClient:     cdnSrv.Client(),
		CheckMountFunc: mockMountRW,
	})

	drainCircuitEvents := func() int {
		count := 0
		deadline := time.After(120 * time.Millisecond)
		for {
			select {
			case ev := <-evCh:
				if ev.Type == risk.EventCircuitOpened {
					count++
				}
			case <-deadline:
				return count
			}
		}
	}

	// 场景 A：真实 provider.Router.GetDownloadURL 返回一次 ErrRateLimited
	// Router.handleRiskIfNeeded 已触发 1 次 TriggerCircuit，Service 绝不能二次触发（TripCount 必须为 1，事件仅 1 次）。
	task, err := svc.CreateTask(ctx, CreateTaskInput{
		AccountID:      "acc-router-risk",
		SourceType:     SourceTypeFile,
		PickCode:       "pc-router-429",
		FileName:       "risk-router.bin",
		ExpectedSize:   1024,
		FileIntervalMS: &zero,
		JitterMS:       &zero,
	})
	if err != nil {
		t.Fatalf("CreateTask (router 429) failed: %v", err)
	}
	waitForTaskStatus(t, svc, task.ID, TaskStatusPausedRisk)

	stA := rg.State("acc-router-risk")
	if !stA.Paused || stA.TripCount != 1 {
		t.Fatalf("expected single circuit trip (Paused=true, TripCount=1), got %+v", stA)
	}
	if eventsA := drainCircuitEvents(); eventsA != 1 {
		t.Fatalf("expected exactly 1 risk.circuit_opened event from Router, got %d", eventsA)
	}

	// 场景 B：解除风控后上游取链成功，但 CDN 直接返回 HTTP 429 -> Service 仍应单次触发熔断（TripCount == 1，事件仅 1 次）。
	router.ResumeFromRisk()
	upstreamRateLimited.Store(false)
	_ = drainCircuitEvents()

	if _, err := svc.ResumeTask(ctx, task.ID); err != nil {
		t.Fatalf("ResumeTask (cdn 429) failed: %v", err)
	}
	waitForTaskStatus(t, svc, task.ID, TaskStatusPausedRisk)

	stB := rg.State("acc-router-risk")
	if !stB.Paused || stB.TripCount != 1 {
		t.Fatalf("expected single circuit trip on CDN 429 (Paused=true, TripCount=1), got %+v", stB)
	}
	if eventsB := drainCircuitEvents(); eventsB != 1 {
		t.Fatalf("expected exactly 1 risk.circuit_opened event on CDN 429, got %d", eventsB)
	}
}
