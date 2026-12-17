package snapshot

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

type listCall struct {
	CID    string
	Offset int64
	Limit  int64
}

type fakeCloudProvider struct {
	mu           sync.Mutex
	caps         provider.Capabilities
	tree         map[string][]provider.DirEntry
	listCalls    []listCall
	writeCalls   atomic.Int64
	listHook     func(ctx context.Context, cid string, offset, limit int64, callIndex int) (*provider.DirListing, error)
	exportStart  func(ctx context.Context, req provider.ExportDirRequest) (*provider.ExportDirTask, error)
	exportPoll   func(ctx context.Context, exportID string) (*provider.ExportDirStatus, error)
	exportStarts atomic.Int64
	exportPolls  atomic.Int64
}

func (f *fakeCloudProvider) UserInfo(context.Context) (*provider.UserInfo, error) {
	return &provider.UserInfo{UserID: "10001", UserName: "tester", ChannelUsed: f.caps.Channel}, nil
}

func (f *fakeCloudProvider) ListDir(ctx context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	f.mu.Lock()
	idx := len(f.listCalls)
	f.listCalls = append(f.listCalls, listCall{CID: cid, Offset: offset, Limit: limit})
	hook := f.listHook
	entries := append([]provider.DirEntry(nil), f.tree[cid]...)
	ch := f.caps.Channel
	f.mu.Unlock()

	if hook != nil {
		res, err := hook(ctx, cid, offset, limit, idx)
		if res != nil || err != nil {
			return res, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	total := int64(len(entries))
	if offset >= total {
		return &provider.DirListing{
			CID:         cid,
			Entries:     nil,
			Total:       total,
			Offset:      offset,
			Limit:       limit,
			HasMore:     false,
			ChannelUsed: ch,
		}, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := entries[offset:end]
	return &provider.DirListing{
		CID:         cid,
		Entries:     page,
		Total:       total,
		Offset:      offset,
		Limit:       limit,
		HasMore:     end < total,
		ChannelUsed: ch,
	}, nil
}

func (f *fakeCloudProvider) Mkdir(context.Context, string, string) (*provider.MkdirResult, error) {
	f.writeCalls.Add(1)
	return nil, errors.New("unexpected write call Mkdir during read-only snapshot")
}

func (f *fakeCloudProvider) UploadInit(context.Context, provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	f.writeCalls.Add(1)
	return nil, errors.New("unexpected write call UploadInit during read-only snapshot")
}

func (f *fakeCloudProvider) UploadResumeToken(context.Context, provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	f.writeCalls.Add(1)
	return nil, errors.New("unexpected write call UploadResumeToken during read-only snapshot")
}

func (f *fakeCloudProvider) Capabilities() provider.Capabilities {
	return f.caps
}

func (f *fakeCloudProvider) StartExportDir(ctx context.Context, req provider.ExportDirRequest) (*provider.ExportDirTask, error) {
	f.exportStarts.Add(1)
	if f.exportStart != nil {
		return f.exportStart(ctx, req)
	}
	return nil, provider.ErrUnsupportedCapability
}

func (f *fakeCloudProvider) PollExportDir(ctx context.Context, exportID string) (*provider.ExportDirStatus, error) {
	f.exportPolls.Add(1)
	if f.exportPoll != nil {
		return f.exportPoll(ctx, exportID)
	}
	return nil, provider.ErrUnsupportedCapability
}

func (f *fakeCloudProvider) callsForCID(cid string) []listCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []listCall
	for _, c := range f.listCalls {
		if c.CID == cid {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeCloudProvider) resetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls = nil
}

type fakeRuntime struct {
	mu          sync.Mutex
	providers   map[string]provider.CloudProvider
	guard       *risk.Guard
	authExpired []authExpiredCall
}

type authExpiredCall struct {
	AccountID string
	AuthType  string
	Reason    string
}

func (r *fakeRuntime) GetProvider(_ context.Context, accountID string) (provider.CloudProvider, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.providers[accountID]
	if !ok {
		return nil, fmt.Errorf("provider not found for %s", accountID)
	}
	return p, nil
}

func (r *fakeRuntime) MarkAuthExpired(_ context.Context, accountID, authType, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.authExpired = append(r.authExpired, authExpiredCall{
		AccountID: accountID,
		AuthType:  authType,
		Reason:    reason,
	})
	return nil
}

func (r *fakeRuntime) RiskGuard() *risk.Guard {
	return r.guard
}

func (r *fakeRuntime) expiredCalls() []authExpiredCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]authExpiredCall(nil), r.authExpired...)
}

func openTestDB(t *testing.T, accountIDs ...string) *db.DB {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "115deck.db"))
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate failed: %v", err)
	}
	ts := "2026-06-01T00:00:00Z"
	for _, accID := range accountIDs {
		if _, err := d.ExecContext(ctx, `
			INSERT INTO accounts (id, name, created_at, updated_at)
			VALUES (?, ?, ?, ?)`, accID, "Account-"+accID, ts, ts); err != nil {
			t.Fatalf("seed account %s: %v", accID, err)
		}
	}
	return d
}

type cachedRow struct {
	FileID     string
	ParentCID  string
	Name       string
	IsDir      bool
	Size       int64
	SHA1       string
	SnapshotID string
	RelPath    string
}

func loadRemoteCache(t *testing.T, d *db.DB, accountID string) map[string]cachedRow {
	t.Helper()
	rows, err := d.QueryContext(context.Background(), `
		SELECT file_id, parent_cid, name, is_dir, size, sha1, snapshot_id, rel_path
		FROM remote_tree_cache WHERE account_id = ?`, accountID)
	if err != nil {
		t.Fatalf("query remote_tree_cache: %v", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]cachedRow)
	for rows.Next() {
		var r cachedRow
		var isDir int
		if err := rows.Scan(&r.FileID, &r.ParentCID, &r.Name, &isDir, &r.Size, &r.SHA1, &r.SnapshotID, &r.RelPath); err != nil {
			t.Fatalf("scan remote_tree_cache: %v", err)
		}
		r.IsDir = isDir == 1
		out[r.FileID] = r
	}
	return out
}

func countQueueRows(t *testing.T, d *db.DB, snapshotID string) int {
	t.Helper()
	var cnt int
	if err := d.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM tree_snapshot_queue WHERE snapshot_id = ?`, snapshotID).Scan(&cnt); err != nil {
		t.Fatalf("count queue rows: %v", err)
	}
	return cnt
}

func TestPagedBFSFullTreePaginationRelPathCyclesAndSSE(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t, "acc-1")
	bus := events.NewMemoryBus()
	evCh, unsub := bus.Subscribe(ctx, 128)
	defer unsub()

	baseTime := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

	// 构造根目录含 60 个文件（触发 page_size=50 跨 2 页）+ 2 个子目录 + 循环引用保护 + 嵌套三级目录。
	rootEntries := make([]provider.DirEntry, 0, 63)
	var expectedBytes int64
	for i := 0; i < 60; i++ {
		sz := int64(100 + i)
		expectedBytes += sz
		rootEntries = append(rootEntries, provider.DirEntry{
			FileID:    fmt.Sprintf("f-root-%02d", i),
			ParentCID: "0",
			Name:      fmt.Sprintf("file-%02d.bin", i),
			IsDir:     false,
			Size:      sz,
			SHA1:      fmt.Sprintf("abcdef0123456789abcdef0123456789abcd%04x", i),
			PickCode:  fmt.Sprintf("pc-%02d", i),
			UpdatedAt: baseTime,
		})
	}
	rootEntries = append(rootEntries,
		provider.DirEntry{FileID: "dir-photos", ParentCID: "0", Name: "Photos", IsDir: true, UpdatedAt: baseTime},
		provider.DirEntry{FileID: "dir-docs", ParentCID: "0", Name: "Docs", IsDir: true, UpdatedAt: baseTime},
	)

	expectedBytes += 4096 + 8192
	cloud := &fakeCloudProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, ListDir: true},
		tree: map[string][]provider.DirEntry{
			"0": rootEntries,
			"dir-photos": {
				{FileID: "dir-2026", ParentCID: "dir-photos", Name: "2026", IsDir: true, UpdatedAt: baseTime},
				// 恶意或异常循环引用：指向已入队的根目录 "0"，必须被 UNIQUE(snapshot_id, dir_cid) 自动去重防死循环。
				{FileID: "0", ParentCID: "dir-photos", Name: "loop-root", IsDir: true, UpdatedAt: baseTime},
			},
			"dir-2026": {
				{FileID: "f-pic-1", ParentCID: "dir-2026", Name: "sunset.jpg", IsDir: false, Size: 4096, SHA1: "aabbccddeeff00112233445566778899aabbccdd", PickCode: "pc-pic1", UpdatedAt: baseTime},
			},
			"dir-docs": {
				{FileID: "f-doc-1", ParentCID: "dir-docs", Name: "readme.pdf", IsDir: false, Size: 8192, SHA1: "1122334455667788990011223344556677889900", PickCode: "pc-doc1", UpdatedAt: baseTime},
			},
		},
	}

	rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-1": cloud}}
	svc := NewService(ServiceConfig{
		DB:               d,
		Accounts:         rt,
		EventBus:         bus,
		ProgressThrottle: -1, // 每页均推送以便断言
		Clock:            func() time.Time { return baseTime },
	})

	snap, err := svc.RunSync(ctx, StartInput{
		AccountID: "acc-1",
		Mode:      ModeAuto,
		PageSize:  50,
	})
	if err != nil {
		t.Fatalf("RunSync failed: %v", err)
	}

	if snap.Status != StatusCompleted {
		t.Fatalf("expected status=completed, got %q (err=%q)", snap.Status, snap.ErrorMessage)
	}
	if snap.StrategyUsed != StrategyPagedBFS {
		t.Fatalf("expected strategy_used=paged_bfs under auto mode, got %q", snap.StrategyUsed)
	}
	if snap.ChannelUsed != string(provider.ChannelOpenAPI) {
		t.Fatalf("expected channel_used=openapi, got %q", snap.ChannelUsed)
	}
	// 4 个目录：root(0), Photos, Docs, 2026
	if snap.DirsScanned != 4 {
		t.Fatalf("expected dirs_scanned=4, got %d", snap.DirsScanned)
	}
	// 62 个文件（60 + 1 + 1）
	if snap.FilesScanned != 62 {
		t.Fatalf("expected files_scanned=62, got %d", snap.FilesScanned)
	}
	if snap.TotalBytes != expectedBytes {
		t.Fatalf("expected total_bytes=%d, got %d", expectedBytes, snap.TotalBytes)
	}
	if snap.PendingDirs != 0 {
		t.Fatalf("expected pending_dirs=0, got %d", snap.PendingDirs)
	}
	// root 2 页 + Photos 1 页 + Docs 1 页 + 2026 1 页 = 5 次 ListDir 请求
	if snap.RequestsMade != 5 {
		t.Fatalf("expected requests_made=5, got %d", snap.RequestsMade)
	}
	if cloud.writeCalls.Load() != 0 {
		t.Fatalf("expected 0 cloud write calls, got %d", cloud.writeCalls.Load())
	}
	if cloud.exportStarts.Load() != 0 {
		t.Fatalf("auto mode must not invoke StartExportDir (zero cloud writes), got %d", cloud.exportStarts.Load())
	}
	if cnt := countQueueRows(t, d, snap.ID); cnt != 0 {
		t.Fatalf("expected completed queue to be cleared, got %d rows", cnt)
	}

	// 验证 remote_tree_cache 物化 rel_path 与大写 SHA-1 规范化。
	cache := loadRemoteCache(t, d, "acc-1")
	pic, ok := cache["f-pic-1"]
	if !ok {
		t.Fatalf("expected f-pic-1 in remote_tree_cache")
	}
	if pic.RelPath != "Photos/2026/sunset.jpg" {
		t.Fatalf("expected rel_path=Photos/2026/sunset.jpg, got %q", pic.RelPath)
	}
	if pic.SHA1 != "AABBCCDDEEFF00112233445566778899AABBCCDD" {
		t.Fatalf("expected uppercase sha1, got %q", pic.SHA1)
	}
	if pic.SnapshotID != snap.ID {
		t.Fatalf("expected snapshot_id=%s, got %q", snap.ID, pic.SnapshotID)
	}
	if cache["dir-2026"].RelPath != "Photos/2026" {
		t.Fatalf("expected dir-2026 rel_path=Photos/2026, got %q", cache["dir-2026"].RelPath)
	}

	// 验证 LatestCompleted 与 List 查询。
	latest, err := svc.LatestCompleted(ctx, "acc-1", "0")
	if err != nil || latest.ID != snap.ID {
		t.Fatalf("LatestCompleted mismatch: latest=%+v err=%v", latest, err)
	}
	list, err := svc.List(ctx, ListFilter{AccountID: "acc-1"})
	if err != nil || len(list) != 1 || list[0].ID != snap.ID {
		t.Fatalf("List mismatch: len=%d err=%v", len(list), err)
	}

	// 验证 SSE 进度事件与状态更新事件均已推送。
	var progressCount, updatedCount int
	var sawCompletedUpdate bool
drainLoop:
	for {
		select {
		case ev := <-evCh:
			switch ev.Type {
			case EventSnapshotProgress:
				progressCount++
			case EventSnapshotUpdated:
				updatedCount++
				if p, ok := ev.Payload.(UpdatedPayload); ok && p.Status == StatusCompleted {
					sawCompletedUpdate = true
				}
			}
		default:
			break drainLoop
		}
	}
	if progressCount < 2 {
		t.Fatalf("expected multiple insights.snapshot_progress events, got %d", progressCount)
	}
	if updatedCount < 2 || !sawCompletedUpdate {
		t.Fatalf("expected insights.snapshot_updated including completed, got count=%d completed=%v", updatedCount, sawCompletedUpdate)
	}
}

func TestStaleChildrenAndDeletedSubtreeOrphanCleanup(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t, "acc-1")
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)

	cloud := &fakeCloudProvider{
		caps: provider.Capabilities{Channel: provider.ChannelCookie, ListDir: true},
		tree: map[string][]provider.DirEntry{
			"100": {
				{FileID: "d-keep", ParentCID: "100", Name: "Keep", IsDir: true, UpdatedAt: now},
				{FileID: "d-drop", ParentCID: "100", Name: "Drop", IsDir: true, UpdatedAt: now},
				{FileID: "f-stale-direct", ParentCID: "100", Name: "old.txt", IsDir: false, Size: 10, SHA1: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", UpdatedAt: now},
			},
			"d-keep": {
				{FileID: "f-keep", ParentCID: "d-keep", Name: "stay.bin", IsDir: false, Size: 20, SHA1: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", UpdatedAt: now},
			},
			"d-drop": {
				{FileID: "d-drop-child", ParentCID: "d-drop", Name: "Nested", IsDir: true, UpdatedAt: now},
			},
			"d-drop-child": {
				{FileID: "f-orphan-leaf", ParentCID: "d-drop-child", Name: "orphan.mkv", IsDir: false, Size: 999, SHA1: "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC", UpdatedAt: now},
			},
			// 另一个无关子树 "200"，验证对子树 "100" 刷新时绝不误删 "200" 下缓存！
			"200": {
				{FileID: "f-other-subtree", ParentCID: "200", Name: "untouched.iso", IsDir: false, Size: 500, SHA1: "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD", UpdatedAt: now},
			},
		},
	}

	rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-1": cloud}}
	svc := NewService(ServiceConfig{DB: d, Accounts: rt, Clock: func() time.Time { return now }})

	// 先对无关子树 "200" 与目标子树 "100" 分别做首轮快照。
	if _, err := svc.RunSync(ctx, StartInput{AccountID: "acc-1", RootCID: "200", RootPathDisplay: "/Videos"}); err != nil {
		t.Fatalf("initial subtree 200 snapshot failed: %v", err)
	}
	if _, err := svc.RunSync(ctx, StartInput{AccountID: "acc-1", RootCID: "100", RootPathDisplay: "/Photos"}); err != nil {
		t.Fatalf("initial subtree 100 snapshot failed: %v", err)
	}

	cache1 := loadRemoteCache(t, d, "acc-1")
	for _, mustExist := range []string{"d-keep", "f-keep", "d-drop", "d-drop-child", "f-orphan-leaf", "f-stale-direct", "f-other-subtree"} {
		if _, ok := cache1[mustExist]; !ok {
			t.Fatalf("expected %s in cache after first snapshot", mustExist)
		}
	}

	// 云端删除了 f-stale-direct 与整个 d-drop 子树（含 d-drop-child 和 f-orphan-leaf），同时新增 f-new。
	cloud.mu.Lock()
	cloud.tree["100"] = []provider.DirEntry{
		{FileID: "d-keep", ParentCID: "100", Name: "Keep", IsDir: true, UpdatedAt: now},
		{FileID: "f-new", ParentCID: "100", Name: "new.txt", IsDir: false, Size: 30, SHA1: "EEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEEE", UpdatedAt: now},
	}
	delete(cloud.tree, "d-drop")
	delete(cloud.tree, "d-drop-child")
	cloud.mu.Unlock()

	snap2, err := svc.RunSync(ctx, StartInput{AccountID: "acc-1", RootCID: "100", RootPathDisplay: "/Photos"})
	if err != nil {
		t.Fatalf("second subtree 100 snapshot failed: %v", err)
	}
	if snap2.FilesScanned != 2 || snap2.TotalBytes != 50 {
		t.Fatalf("expected 2 files / 50 bytes, got files=%d bytes=%d", snap2.FilesScanned, snap2.TotalBytes)
	}

	cache2 := loadRemoteCache(t, d, "acc-1")
	for _, mustGone := range []string{"f-stale-direct", "d-drop", "d-drop-child", "f-orphan-leaf"} {
		if _, exists := cache2[mustGone]; exists {
			t.Fatalf("expected stale/orphan node %s to be deleted from remote_tree_cache", mustGone)
		}
	}
	for _, mustStay := range []string{"d-keep", "f-keep", "f-new", "f-other-subtree"} {
		if _, exists := cache2[mustStay]; !exists {
			t.Fatalf("expected %s to remain in remote_tree_cache", mustStay)
		}
	}

	// 全盘快照（root_cid="0"）完成时应彻底清理历史遗留的断链孤儿节点与 v0.1 未命中缓存。
	ts := now.Format(utcTimestampLayout)
	if _, err := d.ExecContext(ctx, `
		INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, cached_at, snapshot_id, rel_path)
		VALUES ('rtc-disconnected', 'acc-1', 'f-ghost', 'missing-dir-999', 'ghost.bin', 0, 123, 'FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF', '', ?, '', '')`, ts); err != nil {
		t.Fatalf("seed disconnected orphan row: %v", err)
	}
	cloud.mu.Lock()
	cloud.tree["0"] = []provider.DirEntry{
		{FileID: "f-root-only", ParentCID: "0", Name: "root.txt", Size: 12, SHA1: "1234567890123456789012345678901234567890", UpdatedAt: now},
	}
	cloud.mu.Unlock()

	fullSnap, err := svc.RunSync(ctx, StartInput{AccountID: "acc-1", RootCID: "0"})
	if err != nil {
		t.Fatalf("full-drive snapshot failed: %v", err)
	}
	if fullSnap.Status != StatusCompleted || fullSnap.FilesScanned != 1 {
		t.Fatalf("unexpected full-drive snapshot: %+v", fullSnap)
	}
	cacheFull := loadRemoteCache(t, d, "acc-1")
	if len(cacheFull) != 1 || cacheFull["f-root-only"].FileID != "f-root-only" {
		t.Fatalf("expected full-drive snapshot to purge all disconnected orphans, remaining=%+v", cacheFull)
	}
}

func TestExportDirDirectSuccessAndFallbackToPagedBFS(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 3, 8, 0, 0, 0, time.UTC)

	t.Run("structured_entries_direct_export_dir", func(t *testing.T) {
		d := openTestDB(t, "acc-exp")
		var polls atomic.Int32
		cloud := &fakeCloudProvider{
			caps: provider.Capabilities{Channel: provider.ChannelCookie, ListDir: true, ExportDir: true},
			exportStart: func(_ context.Context, req provider.ExportDirRequest) (*provider.ExportDirTask, error) {
				return &provider.ExportDirTask{ExportID: "exp-42", ChannelUsed: provider.ChannelCookie}, nil
			},
			exportPoll: func(_ context.Context, exportID string) (*provider.ExportDirStatus, error) {
				if polls.Add(1) == 1 {
					return &provider.ExportDirStatus{ExportID: exportID, Completed: false, ChannelUsed: provider.ChannelCookie}, nil
				}
				return &provider.ExportDirStatus{
					ExportID:    exportID,
					Completed:   true,
					ChannelUsed: provider.ChannelCookie,
					Entries: []provider.DirEntry{
						{FileID: "d1", ParentCID: "0", Name: "Media", IsDir: true, UpdatedAt: now},
						{FileID: "f1", ParentCID: "d1", Name: "clip.mp4", IsDir: false, Size: 1024, SHA1: "1111111111111111111111111111111111111111", PickCode: "pc1", UpdatedAt: now},
					},
				}, nil
			},
		}
		rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-exp": cloud}}
		svc := NewService(ServiceConfig{
			DB:              d,
			Accounts:        rt,
			Clock:           func() time.Time { return now },
			ExportPollDelay: time.Millisecond,
		})

		snap, err := svc.RunSync(ctx, StartInput{AccountID: "acc-exp", Mode: ModeExportDir})
		if err != nil {
			t.Fatalf("RunSync export_dir failed: %v", err)
		}
		if snap.Status != StatusCompleted || snap.StrategyUsed != StrategyExportDir {
			t.Fatalf("expected completed with strategy export_dir, got status=%s strategy=%s", snap.Status, snap.StrategyUsed)
		}
		if snap.ExportID != "exp-42" || snap.FilesScanned != 1 || snap.TotalBytes != 1024 {
			t.Fatalf("unexpected export snapshot summary: %+v", snap)
		}
		if len(cloud.callsForCID("0")) != 0 {
			t.Fatalf("expected 0 ListDir calls when export_dir returned full metadata")
		}
		cache := loadRemoteCache(t, d, "acc-exp")
		if cache["f1"].RelPath != "Media/clip.mp4" {
			t.Fatalf("expected rel_path=Media/clip.mp4, got %q", cache["f1"].RelPath)
		}
	})

	t.Run("native_export_dir_missing_sha1_falls_back_to_paged_bfs", func(t *testing.T) {
		d := openTestDB(t, "acc-fb")
		cloud := &fakeCloudProvider{
			caps: provider.Capabilities{Channel: provider.ChannelCookie, ListDir: true, ExportDir: true},
			tree: map[string][]provider.DirEntry{
				"0": {
					{FileID: "f1", ParentCID: "0", Name: "movie.mkv", IsDir: false, Size: 2048, SHA1: "2222222222222222222222222222222222222222", UpdatedAt: now},
				},
			},
			exportStart: func(_ context.Context, _ provider.ExportDirRequest) (*provider.ExportDirTask, error) {
				return &provider.ExportDirTask{ExportID: "exp-name-only", ChannelUsed: provider.ChannelCookie}, nil
			},
			exportPoll: func(_ context.Context, exportID string) (*provider.ExportDirStatus, error) {
				// 真实 115 原生 export_dir 仅返回文本文件句柄，不含 sha1/size。
				return &provider.ExportDirStatus{
					ExportID:    exportID,
					Completed:   true,
					FileID:      "txt-99",
					FileName:    "tree.txt",
					PickCode:    "pc-txt",
					ChannelUsed: provider.ChannelCookie,
				}, nil
			},
		}
		rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-fb": cloud}}
		svc := NewService(ServiceConfig{
			DB:              d,
			Accounts:        rt,
			Clock:           func() time.Time { return now },
			ExportPollDelay: time.Millisecond,
		})

		snap, err := svc.RunSync(ctx, StartInput{AccountID: "acc-fb", Mode: ModeExportDir})
		if err != nil {
			t.Fatalf("RunSync fallback failed: %v", err)
		}
		if snap.Status != StatusCompleted || snap.StrategyUsed != StrategyExportDirFallbackBFS {
			t.Fatalf("expected completed with export_dir_fallback_bfs, got status=%s strategy=%s", snap.Status, snap.StrategyUsed)
		}
		if snap.FilesScanned != 1 || snap.TotalBytes != 2048 {
			t.Fatalf("unexpected fallback summary: %+v", snap)
		}
		if cloud.exportStarts.Load() != 1 || len(cloud.callsForCID("0")) != 1 {
			t.Fatalf("expected 1 export probe + 1 BFS ListDir, got export=%d bfs=%d", cloud.exportStarts.Load(), len(cloud.callsForCID("0")))
		}
	})

	t.Run("router_openapi_only_unsupported_falls_back_to_paged_bfs", func(t *testing.T) {
		d := openTestDB(t, "acc-oa")
		oaCloud := &fakeCloudProvider{
			caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, ListDir: true, ExportDir: false},
			tree: map[string][]provider.DirEntry{
				"0": {
					{FileID: "f-oa", ParentCID: "0", Name: "oa.bin", IsDir: false, Size: 512, SHA1: "3333333333333333333333333333333333333333", UpdatedAt: now},
				},
			},
		}
		guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100})
		router := provider.NewRouter(provider.RouterConfig{
			AccountID:   "acc-oa",
			RoutingMode: provider.RoutingOpenAPIOnly,
			OpenAPI:     oaCloud,
			RiskGuard:   guard,
		})
		rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-oa": router}, guard: guard}
		svc := NewService(ServiceConfig{DB: d, Accounts: rt, Clock: func() time.Time { return now }})

		snap, err := svc.RunSync(ctx, StartInput{AccountID: "acc-oa", Mode: ModeExportDir})
		if err != nil {
			t.Fatalf("RunSync router fallback failed: %v", err)
		}
		if snap.Status != StatusCompleted || snap.StrategyUsed != StrategyExportDirFallbackBFS {
			t.Fatalf("expected export_dir_fallback_bfs, got status=%s strategy=%s", snap.Status, snap.StrategyUsed)
		}
		if snap.ChannelUsed != string(provider.ChannelOpenAPI) || snap.FilesScanned != 1 {
			t.Fatalf("unexpected snapshot: %+v", snap)
		}
	})

	t.Run("router_fallback_disabled_falls_back_to_paged_bfs", func(t *testing.T) {
		d := openTestDB(t, "acc-nofb")
		oaCloud := &fakeCloudProvider{
			caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, ListDir: true, ExportDir: false},
			tree: map[string][]provider.DirEntry{
				"0": {
					{FileID: "f-nofb", ParentCID: "0", Name: "nofb.bin", IsDir: false, Size: 256, SHA1: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", UpdatedAt: now},
				},
			},
		}
		ckCloud := &fakeCloudProvider{
			caps: provider.Capabilities{Channel: provider.ChannelCookie, ListDir: true, ExportDir: true},
		}
		guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100})
		router := provider.NewRouter(provider.RouterConfig{
			AccountID:           "acc-nofb",
			RoutingMode:         provider.RoutingOpenAPIPreferred,
			AllowCookieFallback: false,
			OpenAPI:             oaCloud,
			Cookie:              ckCloud,
			RiskGuard:           guard,
		})
		rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-nofb": router}, guard: guard}
		svc := NewService(ServiceConfig{DB: d, Accounts: rt, Clock: func() time.Time { return now }})

		snap, err := svc.RunSync(ctx, StartInput{AccountID: "acc-nofb", Mode: ModeExportDir})
		if err != nil {
			t.Fatalf("RunSync fallback_disabled failed: %v", err)
		}
		if snap.Status != StatusCompleted || snap.StrategyUsed != StrategyExportDirFallbackBFS {
			t.Fatalf("expected export_dir_fallback_bfs, got status=%s strategy=%s", snap.Status, snap.StrategyUsed)
		}
		if ckCloud.exportStarts.Load() != 0 {
			t.Fatalf("cookie export_dir must not be invoked when allow_cookie_fallback=false")
		}
	})
}

func TestCancelAndResumeZeroDuplicateRequestsForCompletedDirsAndPages(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t, "acc-res")
	now := time.Date(2026, 7, 4, 9, 0, 0, 0, time.UTC)

	// 目录 B 含 60 个文件（page_size=50，分 2 页），在第 2 页拉取前触发 Cancel，验证 Resume 直接从 offset=50 继续且零重复请求已完成目录/页！
	dirBEntries := make([]provider.DirEntry, 0, 60)
	for i := 0; i < 60; i++ {
		dirBEntries = append(dirBEntries, provider.DirEntry{
			FileID:    fmt.Sprintf("fb-%02d", i),
			ParentCID: "dir-b",
			Name:      fmt.Sprintf("b-%02d.dat", i),
			Size:      10,
			SHA1:      fmt.Sprintf("444444444444444444444444444444444444%04x", i),
			UpdatedAt: now,
		})
	}

	dirBPage2Entered := make(chan struct{})
	var triggerCancel atomic.Bool
	triggerCancel.Store(true)

	cloud := &fakeCloudProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, ListDir: true},
		tree: map[string][]provider.DirEntry{
			"0": {
				{FileID: "dir-a", ParentCID: "0", Name: "A", IsDir: true, UpdatedAt: now},
				{FileID: "dir-b", ParentCID: "0", Name: "B", IsDir: true, UpdatedAt: now},
				{FileID: "dir-c", ParentCID: "0", Name: "C", IsDir: true, UpdatedAt: now},
			},
			"dir-a": {
				{FileID: "fa-1", ParentCID: "dir-a", Name: "a.bin", Size: 100, SHA1: "5555555555555555555555555555555555555555", UpdatedAt: now},
			},
			"dir-b": dirBEntries,
			"dir-c": {
				{FileID: "fc-1", ParentCID: "dir-c", Name: "c.bin", Size: 200, SHA1: "6666666666666666666666666666666666666666", UpdatedAt: now},
			},
		},
		listHook: func(callCtx context.Context, cid string, offset, _ int64, _ int) (*provider.DirListing, error) {
			if cid == "dir-b" && offset == 50 && triggerCancel.CompareAndSwap(true, false) {
				close(dirBPage2Entered)
				<-callCtx.Done()
				return nil, callCtx.Err()
			}
			return nil, nil
		},
	}

	rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-res": cloud}}
	svc := NewService(ServiceConfig{DB: d, Accounts: rt, Clock: func() time.Time { return now }})

	initial, err := svc.Start(ctx, StartInput{AccountID: "acc-res", Mode: ModePagedBFS, PageSize: 50})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	select {
	case <-dirBPage2Entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for dir-b page 2")
	}

	cancelled, err := svc.Cancel(ctx, initial.ID)
	if err != nil {
		t.Fatalf("Cancel failed: %v", err)
	}
	if cancelled.Status != StatusCancelled || !cancelled.Resumable {
		t.Fatalf("expected cancelled & resumable, got status=%s resumable=%v pending=%d", cancelled.Status, cancelled.Resumable, cancelled.PendingDirs)
	}
	if countQueueRows(t, d, initial.ID) == 0 {
		t.Fatalf("expected tree_snapshot_queue retained after cancel")
	}

	// 清空记录，开始 Resume：已完成目录 "0"、"dir-a" 以及 "dir-b" offset=0 绝不可再次请求！
	cloud.resetCalls()

	resumed, err := svc.Resume(ctx, initial.ID)
	if err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if resumed.Status != StatusRunning && resumed.Status != StatusCompleted {
		t.Fatalf("unexpected resumed initial status: %s", resumed.Status)
	}
	finalSnap, err := svc.Wait(ctx, initial.ID)
	if err != nil {
		t.Fatalf("Wait after Resume failed: %v", err)
	}
	if finalSnap.Status != StatusCompleted {
		t.Fatalf("expected completed after resume, got %s (err=%q)", finalSnap.Status, finalSnap.ErrorMessage)
	}
	if finalSnap.DirsScanned != 4 || finalSnap.FilesScanned != 62 || finalSnap.TotalBytes != 900 {
		t.Fatalf("unexpected final totals after resume: dirs=%d files=%d bytes=%d", finalSnap.DirsScanned, finalSnap.FilesScanned, finalSnap.TotalBytes)
	}

	if calls := cloud.callsForCID("0"); len(calls) != 0 {
		t.Fatalf("completed root dir must not be re-requested on resume, got %+v", calls)
	}
	if calls := cloud.callsForCID("dir-a"); len(calls) != 0 {
		t.Fatalf("completed dir-a must not be re-requested on resume, got %+v", calls)
	}
	dirBCalls := cloud.callsForCID("dir-b")
	if len(dirBCalls) != 1 || dirBCalls[0].Offset != 50 {
		t.Fatalf("expected dir-b to resume strictly from offset=50 (1 call), got %+v", dirBCalls)
	}
	if calls := cloud.callsForCID("dir-c"); len(calls) != 1 {
		t.Fatalf("expected dir-c scanned once on resume, got %+v", calls)
	}
}

func TestRiskPauseAuthExpiredAndRestartRecoveryResume(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 5, 10, 0, 0, 0, time.UTC)

	t.Run("risk_circuit_pause_and_resume", func(t *testing.T) {
		d := openTestDB(t, "acc-risk")
		guard := risk.NewGuard(risk.Config{
			RequestsPerSecond: 1000,
			Burst:             100,
			BackoffLadder:     []time.Duration{10 * time.Minute},
			Clock:             func() time.Time { return now },
		})
		var tripOnce atomic.Bool
		tripOnce.Store(true)

		oaCloud := &fakeCloudProvider{
			caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, ListDir: true},
			tree: map[string][]provider.DirEntry{
				"0":  {{FileID: "d1", ParentCID: "0", Name: "Sub", IsDir: true, UpdatedAt: now}},
				"d1": {{FileID: "f1", ParentCID: "d1", Name: "ok.bin", Size: 128, SHA1: "7777777777777777777777777777777777777777", UpdatedAt: now}},
			},
			listHook: func(_ context.Context, cid string, _, _ int64, _ int) (*provider.DirListing, error) {
				if cid == "d1" && tripOnce.CompareAndSwap(true, false) {
					return nil, &provider.APIError{Sentinel: provider.ErrRateLimited, Channel: provider.ChannelOpenAPI, HTTPStatus: 429, Message: "too many requests"}
				}
				return nil, nil
			},
		}
		router := provider.NewRouter(provider.RouterConfig{
			AccountID:   "acc-risk",
			RoutingMode: provider.RoutingOpenAPIOnly,
			OpenAPI:     oaCloud,
			RiskGuard:   guard,
			Clock:       func() time.Time { return now },
		})

		rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-risk": router}, guard: guard}
		svc := NewService(ServiceConfig{DB: d, Accounts: rt, Clock: func() time.Time { return now }})

		snap, err := svc.RunSync(ctx, StartInput{AccountID: "acc-risk"})
		if err != nil {
			t.Fatalf("RunSync failed: %v", err)
		}
		if snap.Status != StatusPausedRisk || !snap.Resumable {
			t.Fatalf("expected paused_risk & resumable, got status=%s resumable=%v", snap.Status, snap.Resumable)
		}
		if !guard.State("acc-risk").Paused {
			t.Fatalf("expected risk guard circuit to be open")
		}

		// 解除熔断后断点续扫，验证根目录 "0" 零重复请求。
		router.ResumeFromRisk()
		oaCloud.resetCalls()

		if _, err := svc.Resume(ctx, snap.ID); err != nil {
			t.Fatalf("Resume after risk failed: %v", err)
		}
		finalSnap, err := svc.Wait(ctx, snap.ID)
		if err != nil {
			t.Fatalf("Wait after risk resume failed: %v", err)
		}
		if finalSnap.Status != StatusCompleted || finalSnap.FilesScanned != 1 {
			t.Fatalf("expected completed after risk resume, got %+v", finalSnap)
		}
		if len(oaCloud.callsForCID("0")) != 0 {
			t.Fatalf("expected 0 duplicate requests for completed root dir")
		}
	})

	t.Run("auth_expired_marks_account_and_resumes_after_reauth", func(t *testing.T) {
		d := openTestDB(t, "acc-auth")
		var failAuth atomic.Bool
		failAuth.Store(true)

		cloud := &fakeCloudProvider{
			caps: provider.Capabilities{Channel: provider.ChannelCookie, ListDir: true},
			tree: map[string][]provider.DirEntry{
				"0":  {{FileID: "d1", ParentCID: "0", Name: "Sub", IsDir: true, UpdatedAt: now}},
				"d1": {{FileID: "f1", ParentCID: "d1", Name: "doc.pdf", Size: 64, SHA1: "8888888888888888888888888888888888888888", UpdatedAt: now}},
			},
			listHook: func(_ context.Context, cid string, _, _ int64, _ int) (*provider.DirListing, error) {
				if cid == "d1" && failAuth.CompareAndSwap(true, false) {
					return nil, &provider.APIError{Sentinel: provider.ErrAuthExpired, Channel: provider.ChannelCookie, HTTPStatus: 401, Message: "cookie expired"}
				}
				return nil, nil
			},
		}
		rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-auth": cloud}}
		svc := NewService(ServiceConfig{DB: d, Accounts: rt, Clock: func() time.Time { return now }})

		snap, err := svc.RunSync(ctx, StartInput{AccountID: "acc-auth"})
		if err != nil {
			t.Fatalf("RunSync failed: %v", err)
		}
		if snap.Status != StatusFailed || !snap.Resumable {
			t.Fatalf("expected failed & resumable on auth expired, got status=%s resumable=%v", snap.Status, snap.Resumable)
		}
		expired := rt.expiredCalls()
		if len(expired) != 1 || expired[0].AuthType != string(provider.ChannelCookie) {
			t.Fatalf("expected MarkAuthExpired(cookie), got %+v", expired)
		}

		cloud.resetCalls()
		if _, err := svc.Resume(ctx, snap.ID); err != nil {
			t.Fatalf("Resume after reauth failed: %v", err)
		}
		finalSnap, err := svc.Wait(ctx, snap.ID)
		if err != nil {
			t.Fatalf("Wait after reauth resume failed: %v", err)
		}
		if finalSnap.Status != StatusCompleted || len(cloud.callsForCID("0")) != 0 {
			t.Fatalf("unexpected resume outcome: snap=%+v rootCalls=%d", finalSnap, len(cloud.callsForCID("0")))
		}
	})

	t.Run("restart_recovery_preserves_queue_and_resumes_cleanly", func(t *testing.T) {
		d := openTestDB(t, "acc-rec")
		ts := now.Format(utcTimestampLayout)
		// 模拟进程异常退出时遗留的 running 快照与 in_progress 队列项（根目录已完成，子目录 d-rem 进行中）。
		if _, err := d.ExecContext(ctx, `
			INSERT INTO tree_snapshots (id, account_id, root_cid, mode_requested, strategy_used, status, page_size, dirs_scanned, pending_dirs, started_at, updated_at)
			VALUES ('snap-crash', 'acc-rec', '0', 'auto', 'paged_bfs', 'running', 1000, 1, 1, ?, ?)`, ts, ts); err != nil {
			t.Fatalf("seed crashed snapshot: %v", err)
		}
		if _, err := d.ExecContext(ctx, `
			INSERT INTO tree_snapshot_queue (snapshot_id, dir_cid, dir_rel_path, next_offset, state, updated_at)
			VALUES ('snap-crash', '0', '', 1, 'done', ?),
			       ('snap-crash', 'd-rem', 'Archive', 0, 'in_progress', ?)`, ts, ts); err != nil {
			t.Fatalf("seed crashed queue: %v", err)
		}

		cloud := &fakeCloudProvider{
			caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, ListDir: true},
			tree: map[string][]provider.DirEntry{
				"d-rem": {{FileID: "f-rem", ParentCID: "d-rem", Name: "backup.tar", Size: 512, SHA1: "9999999999999999999999999999999999999999", UpdatedAt: now}},
			},
		}
		rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-rec": cloud}}
		svc := NewService(ServiceConfig{DB: d, Accounts: rt, Clock: func() time.Time { return now }})

		recovered, err := svc.RecoverInterrupted(ctx)
		if err != nil || recovered != 1 {
			t.Fatalf("expected 1 recovered snapshot, got %d err=%v", recovered, err)
		}

		snap, err := svc.Get(ctx, "snap-crash")
		if err != nil || snap.Status != StatusInterrupted || !snap.Resumable {
			t.Fatalf("expected interrupted & resumable, got %+v err=%v", snap, err)
		}

		if _, err := svc.Resume(ctx, "snap-crash"); err != nil {
			t.Fatalf("Resume interrupted snapshot failed: %v", err)
		}
		finalSnap, err := svc.Wait(ctx, "snap-crash")
		if err != nil {
			t.Fatalf("Wait failed: %v", err)
		}
		if finalSnap.Status != StatusCompleted || finalSnap.FilesScanned != 1 {
			t.Fatalf("expected completed after restart resume, got %+v", finalSnap)
		}
		if len(cloud.callsForCID("0")) != 0 || len(cloud.callsForCID("d-rem")) != 1 {
			t.Fatalf("expected 0 root calls and 1 d-rem call, got root=%d d-rem=%d",
				len(cloud.callsForCID("0")), len(cloud.callsForCID("d-rem")))
		}
	})
}

func TestConcurrencyLimitAndValidation(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t, "acc-1")
	now := time.Date(2026, 7, 6, 10, 0, 0, 0, time.UTC)

	gate := make(chan struct{})
	entered := make(chan struct{})
	cloud := &fakeCloudProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, ListDir: true},
		tree: map[string][]provider.DirEntry{"0": {}},
		listHook: func(callCtx context.Context, _ string, _, _ int64, _ int) (*provider.DirListing, error) {
			close(entered)
			select {
			case <-gate:
				return nil, nil
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
		},
	}
	rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-1": cloud}}
	svc := NewService(ServiceConfig{DB: d, Accounts: rt, Clock: func() time.Time { return now }})

	// 参数边界校验
	if _, err := svc.Start(ctx, StartInput{AccountID: "missing"}); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound, got %v", err)
	}
	if _, err := svc.Start(ctx, StartInput{AccountID: "acc-1", Mode: "bad"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for bad mode, got %v", err)
	}
	if _, err := svc.Start(ctx, StartInput{AccountID: "acc-1", PageSize: 10}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for low page_size, got %v", err)
	}
	if _, err := svc.Start(ctx, StartInput{AccountID: "acc-1", PageSize: 2000}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for high page_size, got %v", err)
	}

	first, err := svc.Start(ctx, StartInput{AccountID: "acc-1"})
	if err != nil {
		t.Fatalf("first Start failed: %v", err)
	}
	<-entered

	// 同账号并发启动必须返回 ErrSnapshotAlreadyRunning。
	if _, err := svc.Start(ctx, StartInput{AccountID: "acc-1"}); !errors.Is(err, ErrSnapshotAlreadyRunning) {
		t.Fatalf("expected ErrSnapshotAlreadyRunning, got %v", err)
	}

	close(gate)
	finalSnap, err := svc.Wait(ctx, first.ID)
	if err != nil || finalSnap.Status != StatusCompleted {
		t.Fatalf("expected first snapshot completed, got %+v err=%v", finalSnap, err)
	}

	// 已完成快照不可 Resume。
	if _, err := svc.Resume(ctx, first.ID); !errors.Is(err, ErrSnapshotNotResumable) {
		t.Fatalf("expected ErrSnapshotNotResumable on completed snapshot, got %v", err)
	}
}

func TestGracefulStopMarksInterruptedAndPreservesQueue(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t, "acc-stop")
	now := time.Date(2026, 7, 7, 10, 0, 0, 0, time.UTC)

	entered := make(chan struct{})
	var blockOnce atomic.Bool
	blockOnce.Store(true)

	cloud := &fakeCloudProvider{
		caps: provider.Capabilities{Channel: provider.ChannelOpenAPI, ListDir: true},
		tree: map[string][]provider.DirEntry{
			"0":  {{FileID: "d1", ParentCID: "0", Name: "Sub", IsDir: true, UpdatedAt: now}},
			"d1": {{FileID: "f1", ParentCID: "d1", Name: "item.bin", Size: 64, SHA1: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", UpdatedAt: now}},
		},
		listHook: func(callCtx context.Context, cid string, _, _ int64, _ int) (*provider.DirListing, error) {
			if cid == "d1" && blockOnce.CompareAndSwap(true, false) {
				close(entered)
				<-callCtx.Done()
				return nil, callCtx.Err()
			}
			return nil, nil
		},
	}
	rt := &fakeRuntime{providers: map[string]provider.CloudProvider{"acc-stop": cloud}}
	svc := NewService(ServiceConfig{DB: d, Accounts: rt, Clock: func() time.Time { return now }})

	initial, err := svc.Start(ctx, StartInput{AccountID: "acc-stop"})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	<-entered

	svc.Stop(ctx)

	stopped, err := svc.Get(ctx, initial.ID)
	if err != nil {
		t.Fatalf("Get after Stop failed: %v", err)
	}
	if stopped.Status != StatusInterrupted || !stopped.Resumable {
		t.Fatalf("expected interrupted & resumable after Stop, got status=%s resumable=%v", stopped.Status, stopped.Resumable)
	}

	cloud.resetCalls()
	if _, err := svc.Resume(ctx, initial.ID); err != nil {
		t.Fatalf("Resume after Stop failed: %v", err)
	}
	finalSnap, err := svc.Wait(ctx, initial.ID)
	if err != nil || finalSnap.Status != StatusCompleted || len(cloud.callsForCID("0")) != 0 {
		t.Fatalf("unexpected resume result after Stop: snap=%+v err=%v rootCalls=%d", finalSnap, err, len(cloud.callsForCID("0")))
	}
}
