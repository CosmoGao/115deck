package download

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

// A 写完前四字节后由测试放行。B 前缀相同，即使误用 A 的断点也能通过校验。
type overlappingDownloads struct {
	t         *testing.T
	cfg       ServiceConfig
	svc       *Service
	release   func()
	requestsB atomic.Int32
	fetches   atomic.Int32
	corruptB  atomic.Bool
	resumedA  atomic.Bool
}

func newOverlappingDownloads(t *testing.T) *overlappingDownloads {
	db := openTestDB(t)
	seedTestAccount(t, db, "acc-1")
	gate := make(chan struct{})
	f := &overlappingDownloads{t: t, release: sync.OnceFunc(func() { close(gate) })}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resume := r.Header.Get("Range") == "bytes=4-"
		tail := "CCCC"
		if r.URL.Path == "/b" {
			f.requestsB.Add(1)
			tail = "BBBB"
			if f.corruptB.Load() {
				tail = "XXXX"
			}
		}
		if resume {
			if r.URL.Path == "/a" {
				f.resumedA.Store(true)
			}
			w.Header().Set("Content-Range", "bytes 4-7/8")
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", "8")
			_, _ = w.Write([]byte("AAAA"))
			w.(http.Flusher).Flush()
			if r.URL.Path == "/a" {
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
			}
		}
		_, _ = w.Write([]byte(tail))
	}))
	pr := &stubCloudProvider{urlFn: func(_ context.Context, key string) (*provider.DownloadURLResult, error) {
		f.fetches.Add(1)
		return &provider.DownloadURLResult{URL: cdn.URL + "/" + key, ChannelUsed: provider.ChannelCookie}, nil
	}}
	f.cfg = ServiceConfig{
		DB: db, Accounts: &stubAccountRuntime{providers: map[string]provider.CloudProvider{"acc-1": pr}},
		DownloadDir: t.TempDir(), DataDir: t.TempDir(), HTTPClient: cdn.Client(),
		CheckMountFunc: mockMountRW, ProgressBytes: 1,
	}
	f.svc = NewService(f.cfg)
	t.Cleanup(func() {
		f.release()
		f.svc.Stop(context.Background())
		cdn.Close()
	})
	return f
}

func (f *overlappingDownloads) create(key, dir, policy string) string {
	f.t.Helper()
	payload := "AAAACCCC"
	if key == "b" {
		payload = "AAAABBBB"
	}
	task, err := f.svc.CreateTask(context.Background(), CreateTaskInput{
		AccountID: "acc-1", SourceType: SourceTypeFile, PickCode: key,
		FileName: "demo.bin", DestSubdir: dir, ExpectedSize: 8,
		ExpectedSHA1: sha1HexUpper([]byte(payload)), ConflictPolicy: policy,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return task.ID
}

func (f *overlappingDownloads) item(id string) Item {
	f.t.Helper()
	page, err := f.svc.ListItems(context.Background(), id, ListItemsFilter{})
	if err != nil || len(page.Items) != 1 {
		f.t.Fatalf("读取任务明细失败 %v %+v", err, page)
	}
	return page.Items[0]
}

func (f *overlappingDownloads) waitWriting(id string, bytes int64) Item {
	f.t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; {
		item := f.item(id)
		if item.Status == ItemStatusDownloading && item.DownloadedBytes == bytes {
			return item
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("未到达指定下载进度 %d，当前 %+v", bytes, item)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *overlappingDownloads) verify(id, status string) Item {
	f.t.Helper()
	item := f.item(id)
	if item.Status != status || item.VerifiedSHA1 != item.ExpectedSHA1 {
		f.t.Fatalf("校验记录异常 %+v", item)
	}
	if status == ItemStatusConflict {
		if item.FinalRelPath != "" || item.ConflictReason == "" {
			f.t.Fatalf("冲突记录异常 %+v", item)
		}
		return item
	}
	data, err := os.ReadFile(filepath.Join(f.cfg.DownloadDir, item.FinalRelPath))
	if err != nil || sha1HexUpper(data) != item.VerifiedSHA1 {
		f.t.Fatalf("成品与校验记录不符 %q %v %+v", data, err, item)
	}
	return item
}

func TestTwoTasksSameDestinationKeepVerifiedContent(t *testing.T) {
	for _, tc := range []struct {
		name, key, policy, want string
		fallback                bool
	}{
		{"默认策略保留原件", "b", "", ItemStatusConflict, false},
		{"相同摘要跳过", "same", "", ItemStatusSkippedVerified, false},
		{"冲突另存", "b", ConflictPolicyRenameWithSuffix, ItemStatusCompleted, false},
		{"无硬链接冲突另存", "b", ConflictPolicyRenameWithSuffix, ItemStatusCompleted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlappingDownloads(t)
			if tc.fallback {
				f.svc.downloader.linkFunc = func(string, string) error { return syscall.EOPNOTSUPP }
			}
			a := f.create("a", "", "")
			first := f.waitWriting(a, 4)
			b := f.create(tc.key, "", tc.policy)
			second := f.waitWriting(b, 0)
			if first.PartRelPath == second.PartRelPath {
				t.Fatal("两个任务共用了断点")
			}
			f.release()
			waitForTaskStatus(t, f.svc, a, TaskStatusCompleted)
			wantTask := TaskStatusCompleted
			if tc.want == ItemStatusConflict {
				wantTask = TaskStatusCompletedWithIssues
			}
			waitForTaskStatus(t, f.svc, b, wantTask)
			f.verify(a, ItemStatusCompleted)
			got := f.verify(b, tc.want)
			if tc.want == ItemStatusCompleted && !strings.Contains(got.FinalRelPath, " (conflict-") {
				t.Fatalf("缺少冲突后缀 %q", got.FinalRelPath)
			}
			if tc.want == ItemStatusSkippedVerified && f.fetches.Load() != 1 {
				t.Fatal("相同摘要不应重复取链")
			}
		})
	}
}

func TestDifferentDirectoriesDownloadInParallel(t *testing.T) {
	f := newOverlappingDownloads(t)
	a := f.create("a", "one", "")
	f.waitWriting(a, 4)
	b := f.create("b", "two", "")
	waitForTaskStatus(t, f.svc, b, TaskStatusCompleted)
	f.verify(b, ItemStatusCompleted)
	f.release()
	waitForTaskStatus(t, f.svc, a, TaskStatusCompleted)
	f.verify(a, ItemStatusCompleted)
}

func TestWaitingTaskCancelAndCleanupCannotRemoveActivePart(t *testing.T) {
	f := newOverlappingDownloads(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := f.create("a", "real", "")
	first := f.waitWriting(a, 4)
	if err := os.Symlink("real", filepath.Join(f.cfg.DownloadDir, "alias")); err != nil {
		t.Fatal(err)
	}
	b := f.create("b", "alias", "")
	second := f.waitWriting(b, 0)
	if first.PartRelPath == second.PartRelPath {
		t.Fatal("别名绕过了断点隔离")
	}
	if _, err := f.svc.PauseTask(ctx, b); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ResumeTask(ctx, b); err != nil {
		t.Fatal(err)
	}
	f.waitWriting(b, 0)
	if _, err := f.svc.CancelTask(ctx, b); err != nil {
		t.Fatal(err)
	}
	deleted, err := f.svc.DeleteTask(ctx, b, true)
	if err != nil || deleted.CleanedPartFiles != 0 || f.requestsB.Load() != 0 {
		t.Fatalf("等待中取消或清理异常 %+v %v", deleted, err)
	}
	f.release()
	waitForTaskStatus(t, f.svc, a, TaskStatusCompleted)
	f.verify(a, ItemStatusCompleted)
}

func TestPausedPartSurvivesOtherTaskAndRestart(t *testing.T) {
	f := newOverlappingDownloads(t)
	ctx := context.Background()
	a := f.create("a", "", ConflictPolicyRenameWithSuffix)
	first := f.waitWriting(a, 4)
	if _, err := f.svc.PauseTask(ctx, a); err != nil {
		t.Fatal(err)
	}
	f.svc.Stop(ctx)
	f.svc = NewService(f.cfg)
	if _, err := f.svc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b := f.create("b", "", "")
	waitForTaskStatus(t, f.svc, b, TaskStatusCompleted)
	f.verify(b, ItemStatusCompleted)
	if data, err := os.ReadFile(filepath.Join(f.cfg.DownloadDir, first.PartRelPath)); err != nil || string(data) != "AAAA" {
		t.Fatalf("暂停任务的断点被改写 %q %v", data, err)
	}
	if _, err := f.svc.ResumeTask(ctx, a); err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, f.svc, a, TaskStatusCompleted)
	if !f.resumedA.Load() {
		t.Fatal("重启后没有从第 4 字节续传")
	}
	f.verify(a, ItemStatusCompleted)
	f.verify(b, ItemStatusCompleted)
}

func TestConcurrentCommitWithoutHardLinks(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "demo.bin")
	d, _ := newTestDownloader(t, dir, nil)
	var ready sync.WaitGroup
	ready.Add(2)
	d.linkFunc = func(string, string) error {
		ready.Done()
		ready.Wait()
		return syscall.EOPNOTSUPP
	}
	results := make(chan error, 2)
	for _, value := range []string{"AAAA", "BBBB"} {
		part := filepath.Join(dir, value+PartFileSuffix)
		if err := os.WriteFile(part, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		go func() { results <- d.atomicCommitNoOverwrite(part, final) }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, os.ErrExist) {
		t.Fatalf("应恰有一次提交成功，另一次返回目标已存在 %v %v", first, second)
	}
	data, err := os.ReadFile(final)
	if err != nil || (string(data) != "AAAA" && string(data) != "BBBB") {
		t.Fatalf("成品异常 %q %v", data, err)
	}
}

func TestPartLinkedToCompletedFileCannotBeRewritten(t *testing.T) {
	final := filepath.Join(t.TempDir(), "existing.bin")
	part := final + PartFileSuffix
	if err := os.WriteFile(final, []byte("verified"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(final, part); err != nil {
		t.Fatal(err)
	}
	d, _ := newTestDownloader(t, filepath.Dir(final), nil)
	if _, err := d.writeStreamToPart(context.Background(), part, strings.NewReader("changed"), 0, 7, "", "", false, nil, nil); !errors.Is(err, ErrPathIsolationViolation) {
		t.Fatalf("未拦截硬链接写入 %v", err)
	}
	if err := truncatePartFile(part); !errors.Is(err, ErrPathIsolationViolation) {
		t.Fatalf("未拦截断点截断 %v", err)
	}
	if data, err := os.ReadFile(final); err != nil || string(data) != "verified" {
		t.Fatalf("成品被改写 %q %v", data, err)
	}
}

func TestLegacySharedPartCleanupAndRetry(t *testing.T) {
	ctx := context.Background()
	f := newOverlappingDownloads(t)
	a := f.create("a", "real", "")
	first := f.waitWriting(a, 4)
	if _, err := f.svc.PauseTask(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(f.cfg.DownloadDir, "alias")); err != nil {
		t.Fatal(err)
	}
	// 重建旧记录：同一分片另有一个经目录别名指向它的失败任务。
	f.corruptB.Store(true)
	for _, cleanup := range []bool{true, false} {
		b := f.create("b", "alias", "")
		waitForTaskStatus(t, f.svc, b, TaskStatusFailed)
		if _, err := f.cfg.DB.ExecContext(ctx, `
			UPDATE download_items SET part_rel_path = ?, downloaded_bytes = 4, etag = 'old'
			WHERE task_id = ?`, "alias/demo.bin"+PartFileSuffix, b); err != nil {
			t.Fatal(err)
		}
		if cleanup {
			result, err := f.svc.DeleteTask(ctx, b, true)
			if err != nil || result.CleanedPartFiles != 0 {
				t.Fatalf("清理了共享断点 %+v %v", result, err)
			}
			continue
		}
		f.corruptB.Store(false)
		if _, err := f.svc.ResumeTask(ctx, b); err != nil {
			t.Fatal(err)
		}
		waitForTaskStatus(t, f.svc, b, TaskStatusCompleted)
		got := f.verify(b, ItemStatusCompleted)
		if got.PartRelPath == first.PartRelPath || got.ETag != "" {
			t.Fatalf("重试沿用了其他任务的断点 %+v", got)
		}
	}
	data, err := os.ReadFile(filepath.Join(f.cfg.DownloadDir, first.PartRelPath))
	if err != nil || string(data) != "AAAA" {
		t.Fatalf("原任务断点异常 %q %v", data, err)
	}
	if _, err := f.svc.CancelTask(ctx, a); err != nil {
		t.Fatal(err)
	}
	result, err := f.svc.DeleteTask(ctx, a, true)
	if err != nil || result.CleanedPartFiles != 1 {
		t.Fatalf("未清理本任务断点 %+v %v", result, err)
	}
}
