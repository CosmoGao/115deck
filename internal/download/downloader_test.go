package download

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/transfer"
)

func sha1HexUpper(data []byte) string {
	sum := sha1.Sum(data)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func newTestDownloader(t *testing.T, dlDir string, client *http.Client) (*Downloader, *PathGuard) {
	t.Helper()
	pg := NewPathGuard(PathGuardConfig{
		DownloadDir:    dlDir,
		DataDir:        t.TempDir(),
		CheckMountFunc: mockMountRW,
	})
	dl := NewDownloader(DownloaderConfig{
		PathGuard:        pg,
		HTTPClient:       client,
		ProgressInterval: 10 * time.Millisecond,
		ProgressBytes:    4096,
		MaxURLRefreshes:  3,
	})
	return dl, pg
}

func TestDownloaderFreshDownloadAndAtomicFallback(t *testing.T) {
	payload := bytes.Repeat([]byte("115deck-verified-payload-"), 2048)
	wantSHA1 := sha1HexUpper(payload)
	const boundUA = "115Deck-Test-UA/0.3"

	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("ETag", `"etag-v1"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	// 1. 正常原子硬链接提交
	dlDir := t.TempDir()
	dl, _ := newTestDownloader(t, dlDir, srv.Client())
	res, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:       "pc-fresh",
		DestSubdir:     "batch/2026",
		RelPath:        "nested/movie.mkv",
		ExpectedSize:   int64(len(payload)),
		ExpectedSHA1:   wantSHA1,
		ConflictPolicy: ConflictPolicySkipAndRecord,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{
				URL:         srv.URL + "/file?sig=secret",
				FileSize:    int64(len(payload)),
				SHA1:        wantSHA1,
				Headers:     map[string]string{"User-Agent": boundUA},
				ChannelUsed: provider.ChannelOpenAPI,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("fresh download failed: %v", err)
	}
	if gotUA != boundUA {
		t.Fatalf("expected bound UA %q, got %q", boundUA, gotUA)
	}
	if res.Status != ItemStatusCompleted || res.VerifiedSHA1 != wantSHA1 || res.FinalRelPath != "batch/2026/nested/movie.mkv" {
		t.Fatalf("unexpected download result: %+v", res)
	}
	finalAbs := filepath.Join(dlDir, "batch", "2026", "nested", "movie.mkv")
	gotBytes, err := os.ReadFile(finalAbs)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("final file content mismatch (err=%v)", err)
	}
	if _, err := os.Lstat(finalAbs + PartFileSuffix); !os.IsNotExist(err) {
		t.Fatalf("expected .part cleaned after atomic commit, err=%v", err)
	}

	// 2. 模拟不支持硬链接（EPERM）时安全回退 Lstat + os.Rename
	dlDir2 := t.TempDir()
	pg2 := NewPathGuard(PathGuardConfig{
		DownloadDir:    dlDir2,
		DataDir:        t.TempDir(),
		CheckMountFunc: mockMountRW,
	})
	dlFallback := NewDownloader(DownloaderConfig{
		PathGuard:  pg2,
		HTTPClient: srv.Client(),
		LinkFunc: func(oldname, newname string) error {
			return syscall.EPERM
		},
	})
	res2, err := dlFallback.Download(context.Background(), DownloadRequest{
		PickCode:     "pc-fallback",
		RelPath:      "fallback.bin",
		ExpectedSize: int64(len(payload)),
		ExpectedSHA1: wantSHA1,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{
				URL:     srv.URL + "/file",
				Headers: map[string]string{"User-Agent": boundUA},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("rename fallback download failed: %v", err)
	}
	if res2.Status != ItemStatusCompleted {
		t.Fatalf("expected completed, got %+v", res2)
	}
	if got, err := os.ReadFile(filepath.Join(dlDir2, "fallback.bin")); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("rename fallback content mismatch (err=%v)", err)
	}
}

func TestDownloaderRange206ResumeAndFullSHA1Verify(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789ABCDEF"), 4096) // 64 KiB
	wantSHA1 := sha1HexUpper(payload)
	splitAt := len(payload) / 2

	var (
		mu             sync.Mutex
		reqCount       int
		sawRangeHeader string
		sawIfRange     string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqCount++
		cur := reqCount
		rng := r.Header.Get("Range")
		ifRange := r.Header.Get("If-Range")
		if cur == 2 {
			sawRangeHeader = rng
			sawIfRange = ifRange
		}
		mu.Unlock()

		w.Header().Set("ETag", `"etag-resume-1"`)
		if rng != "" && strings.HasPrefix(rng, "bytes=") {
			startStr := strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-")
			start, err := strconv.Atoi(startStr)
			if err == nil && start >= 0 && start < len(payload) {
				part := payload[start:]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
				w.Header().Set("Content-Length", strconv.Itoa(len(part)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(part)
				return
			}
		}

		// 第一次仅写入一半并主动断开，模拟中断。
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload[:splitAt])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer srv.Close()

	dlDir := t.TempDir()
	dl, _ := newTestDownloader(t, dlDir, srv.Client())
	// 先单次中断（设置 MaxURLRefreshes=1 并在预置 .part 场景单独验证），这里直接预设半截 .part 模拟中断后的续传。
	partAbs := filepath.Join(dlDir, "archive.tar"+PartFileSuffix)
	if err := os.WriteFile(partAbs, payload[:splitAt], 0o644); err != nil {
		t.Fatalf("seed partial .part: %v", err)
	}
	reqCount = 1 // 让下一次请求记录为第二次

	res, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:     "pc-resume",
		RelPath:      "archive.tar",
		ExpectedSize: int64(len(payload)),
		ExpectedSHA1: wantSHA1,
		ETag:         `"etag-resume-1"`,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{
				URL:     srv.URL + "/archive",
				Headers: map[string]string{"User-Agent": "115Deck-Test"},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("range 206 resume failed: %v", err)
	}
	if !res.Resumed || res.Status != ItemStatusCompleted || res.VerifiedSHA1 != wantSHA1 {
		t.Fatalf("expected resumed completed result, got %+v", res)
	}
	wantRange := fmt.Sprintf("bytes=%d-", splitAt)
	if sawRangeHeader != wantRange {
		t.Fatalf("expected Range %q, got %q", wantRange, sawRangeHeader)
	}
	if sawIfRange != `"etag-resume-1"` {
		t.Fatalf("expected If-Range etag, got %q", sawIfRange)
	}
	got, err := os.ReadFile(filepath.Join(dlDir, "archive.tar"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed file content mismatch (err=%v)", err)
	}
}

func TestDownloaderServerIgnoresRangeReturns200And416(t *testing.T) {
	payload := []byte("full-content-returned-on-200-ignoring-range-header")
	wantSHA1 := sha1HexUpper(payload)

	// 1. 服务端忽略 Range 返回 200 OK：必须将旧 .part 截断归零重下
	var sawRange string
	srv200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRange = r.Header.Get("Range")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv200.Close()

	dlDir := t.TempDir()
	dl, _ := newTestDownloader(t, dlDir, srv200.Client())
	// 写入脏前缀，确保如果未截断则 SHA-1 必败
	partAbs := filepath.Join(dlDir, "doc.pdf"+PartFileSuffix)
	if err := os.WriteFile(partAbs, []byte("CORRUPTED-PREFIX"), 0o644); err != nil {
		t.Fatalf("write stale part: %v", err)
	}

	res, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:     "pc-200",
		RelPath:      "doc.pdf",
		ExpectedSize: int64(len(payload)),
		ExpectedSHA1: wantSHA1,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: srv200.URL + "/doc.pdf"}, nil
		},
	})
	if err != nil {
		t.Fatalf("download with 200 reset failed: %v", err)
	}
	if sawRange != "bytes=16-" {
		t.Fatalf("expected Range bytes=16-, got %q", sawRange)
	}
	if res.Status != ItemStatusCompleted || res.VerifiedSHA1 != wantSHA1 {
		t.Fatalf("unexpected result after 200 reset: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(dlDir, "doc.pdf"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("file content mismatch after 200 reset")
	}

	// 2. 服务端对越界 Range 返回 416：自动截断归零重下
	var reqs atomic.Int32
	srv416 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqs.Add(1)
		if n == 1 && r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(payload)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv416.Close()

	dlDir2 := t.TempDir()
	dl2, _ := newTestDownloader(t, dlDir2, srv416.Client())
	// 故意放一个比实际文件长的 .part 且不传 ExpectedSize，迫使发 Range 触发 416
	if err := os.WriteFile(filepath.Join(dlDir2, "over.bin"+PartFileSuffix), bytes.Repeat([]byte("X"), len(payload)+10), 0o644); err != nil {
		t.Fatalf("seed oversize part: %v", err)
	}
	res416, err := dl2.Download(context.Background(), DownloadRequest{
		PickCode:     "pc-416",
		RelPath:      "over.bin",
		ExpectedSHA1: wantSHA1,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: srv416.URL + "/over.bin"}, nil
		},
	})
	if err != nil {
		t.Fatalf("416 recovery download failed: %v", err)
	}
	if reqs.Load() != 2 || res416.Status != ItemStatusCompleted {
		t.Fatalf("expected 2 requests and completed status, got reqs=%d res=%+v", reqs.Load(), res416)
	}
}

func TestDownloaderURLRefreshOn403AndCrossOriginRedirectStripsCookie(t *testing.T) {
	payload := bytes.Repeat([]byte("cdn-signed-chunk-"), 1024)
	wantSHA1 := sha1HexUpper(payload)
	splitAt := 4096
	const boundUA = "Mozilla/5.0 115DeckTest/1.0"

	// 跨域目标 CDN 节点：验证 UA 保留且 Cookie 被剥离
	var (
		cdnGotUA     string
		cdnGotCookie string
		cdnGotRange  string
	)
	cdnTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnGotUA = r.Header.Get("User-Agent")
		cdnGotCookie = r.Header.Get("Cookie")
		cdnGotRange = r.Header.Get("Range")

		if strings.HasPrefix(cdnGotRange, "bytes=") {
			start, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(cdnGotRange, "bytes="), "-"))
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
	defer cdnTarget.Close()

	// 入口签名服务器：v1 链接返回 403 过期，v2 链接 302 跳转至跨域 cdnTarget
	entrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/expired-v1" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/fresh-v2" {
			http.Redirect(w, r, cdnTarget.URL+"/object", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer entrySrv.Close()

	dlDir := t.TempDir()
	dl, _ := newTestDownloader(t, dlDir, entrySrv.Client())
	// 预置已下载的 .part 断点，确认 403 换链后仍从原偏移 Range 续传
	if err := os.WriteFile(filepath.Join(dlDir, "video.mp4"+PartFileSuffix), payload[:splitAt], 0o644); err != nil {
		t.Fatalf("seed part: %v", err)
	}

	var fetchCalls atomic.Int32
	res, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:     "pc-403",
		RelPath:      "video.mp4",
		ExpectedSize: int64(len(payload)),
		ExpectedSHA1: wantSHA1,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			n := fetchCalls.Add(1)
			urlPath := "/expired-v1"
			if n >= 2 {
				urlPath = "/fresh-v2"
			}
			return &provider.DownloadURLResult{
				URL: entrySrv.URL + urlPath,
				Headers: map[string]string{
					"User-Agent": boundUA,
					"Cookie":     "UID=secret; CID=secret; SEID=secret",
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("403 refresh + redirect download failed: %v", err)
	}
	if fetchCalls.Load() != 2 {
		t.Fatalf("expected 2 GetDownloadURL calls (initial + refresh), got %d", fetchCalls.Load())
	}
	if cdnGotUA != boundUA {
		t.Fatalf("expected UA %q preserved across redirect, got %q", boundUA, cdnGotUA)
	}
	if cdnGotCookie != "" {
		t.Fatalf("expected Cookie stripped across cross-origin redirect, got %q", cdnGotCookie)
	}
	if cdnGotRange != fmt.Sprintf("bytes=%d-", splitAt) {
		t.Fatalf("expected resumed Range bytes=%d-, got %q", splitAt, cdnGotRange)
	}
	if res.Status != ItemStatusCompleted || res.VerifiedSHA1 != wantSHA1 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestDownloaderRequiresExpectedSHA1(t *testing.T) {
	const payload = "hello 115deck\n"
	for _, tc := range []struct {
		name, part, linkSHA1 string
	}{
		{"fresh", "", ""},
		{"corrupt_prefix", "wrong ", ""},
		{"full_part", payload, "  "},
		{"oversized_part", payload + "extra", ""},
		{"invalid_metadata", "hello ", strings.Repeat("X", 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("unexpected CDN request without a valid expected SHA-1")
				http.ServeContent(w, r, "sample.txt", time.Time{}, strings.NewReader(payload))
			}))
			defer srv.Close()
			dir := t.TempDir()
			dl, _ := newTestDownloader(t, dir, srv.Client())
			final := filepath.Join(dir, "sample.txt")
			part := final + PartFileSuffix
			if tc.part != "" {
				if err := os.WriteFile(part, []byte(tc.part), 0600); err != nil {
					t.Fatal(err)
				}
			}
			res, err := dl.Download(context.Background(), DownloadRequest{
				PickCode: "sample", RelPath: "sample.txt", ExpectedSize: int64(len(payload)),
				FetchURL: func(context.Context, string) (*provider.DownloadURLResult, error) {
					return &provider.DownloadURLResult{URL: srv.URL, SHA1: tc.linkSHA1}, nil
				},
			})
			if !errors.Is(err, ErrChecksumUnavailable) || res == nil || res.VerifiedSHA1 != "" ||
				res.DownloadedBytes != int64(len(tc.part)) || res.Status == ItemStatusCompleted {
				t.Fatalf("expected unverified checkpoint, result=%+v err=%v", res, err)
			}
			if _, err := os.Lstat(final); !os.IsNotExist(err) {
				t.Fatalf("unexpected final file, err=%v", err)
			}
			if tc.part == "" {
				if _, err := os.Lstat(part); !os.IsNotExist(err) {
					t.Fatalf("unexpected partial file, err=%v", err)
				}
				return
			}
			if got, err := os.ReadFile(part); err != nil || string(got) != tc.part {
				t.Fatalf("checkpoint changed, got=%q err=%v", got, err)
			}
		})
	}
}

func TestDownloaderChecksumMismatchRefusesCommit(t *testing.T) {
	payload := []byte("corrupted-bytes-from-upstream")
	wrongSHA1 := sha1HexUpper([]byte("expected-different-content"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"etag-bad"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dlDir := t.TempDir()
	dl, _ := newTestDownloader(t, dlDir, srv.Client())
	res, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:     "pc-bad-sha1",
		RelPath:      "integrity.bin",
		ExpectedSize: int64(len(payload)),
		ExpectedSHA1: wrongSHA1,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: srv.URL + "/bad"}, nil
		},
	})
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch, got %v", err)
	}
	if res == nil || res.VerifiedSHA1 != sha1HexUpper(payload) {
		t.Fatalf("expected actual computed sha1 in result, got %+v", res)
	}
	if res.DownloadedBytes != 0 || res.ETag != "" {
		t.Fatalf("expected DownloadedBytes=0 and ETag='' after checksum mismatch cleanup, got %+v", res)
	}
	if _, statErr := os.Lstat(filepath.Join(dlDir, "integrity.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("final file must NOT be created on checksum mismatch, statErr=%v", statErr)
	}
	if _, partErr := os.Lstat(filepath.Join(dlDir, "integrity.bin"+PartFileSuffix)); !os.IsNotExist(partErr) {
		t.Fatalf("corrupted .part must be removed on checksum mismatch, partErr=%v", partErr)
	}
}

func TestDownloaderConflictPoliciesNeverOverwrite(t *testing.T) {
	remoteBytes := []byte("new-remote-version-content")
	remoteSHA1 := sha1HexUpper(remoteBytes)
	localOriginal := []byte("existing-local-precious-file")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(remoteBytes)
	}))
	defer srv.Close()

	dlDir := t.TempDir()
	dl, _ := newTestDownloader(t, dlDir, srv.Client())
	targetPath := filepath.Join(dlDir, "photos", "pic.jpg")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(targetPath, localOriginal, 0o644); err != nil {
		t.Fatalf("seed existing file: %v", err)
	}

	// 1. skip_and_record：绝不覆盖原文件，标记 conflict，清理 .part
	resSkip, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:       "pc-conflict-1",
		RelPath:        "photos/pic.jpg",
		ExpectedSize:   int64(len(remoteBytes)),
		ExpectedSHA1:   remoteSHA1,
		ConflictPolicy: ConflictPolicySkipAndRecord,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: srv.URL + "/pic.jpg"}, nil
		},
	})
	if err != nil {
		t.Fatalf("skip_and_record download failed: %v", err)
	}
	if resSkip.Status != ItemStatusConflict || resSkip.ConflictReason == "" {
		t.Fatalf("expected conflict status with reason, got %+v", resSkip)
	}
	afterSkip, _ := os.ReadFile(targetPath)
	if !bytes.Equal(afterSkip, localOriginal) {
		t.Fatalf("existing file was overwritten under skip_and_record!")
	}
	if _, statErr := os.Lstat(targetPath + PartFileSuffix); !os.IsNotExist(statErr) {
		t.Fatalf("expected .part deleted after conflict record")
	}

	// 2. rename_with_suffix：原文件保持不动，新文件落盘到带 conflict-<short_sha1> 后缀的安全文件名
	resRename, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:       "pc-conflict-2",
		RelPath:        "photos/pic.jpg",
		ExpectedSize:   int64(len(remoteBytes)),
		ExpectedSHA1:   remoteSHA1,
		ConflictPolicy: ConflictPolicyRenameWithSuffix,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: srv.URL + "/pic.jpg"}, nil
		},
	})
	if err != nil {
		t.Fatalf("rename_with_suffix download failed: %v", err)
	}
	wantSuffixRel := fmt.Sprintf("photos/pic (conflict-%s).jpg", strings.ToLower(remoteSHA1[:8]))
	if resRename.Status != ItemStatusCompleted || resRename.FinalRelPath != wantSuffixRel {
		t.Fatalf("expected renamed path %q, got %+v", wantSuffixRel, resRename)
	}
	if gotOrig, _ := os.ReadFile(targetPath); !bytes.Equal(gotOrig, localOriginal) {
		t.Fatalf("original file was modified under rename_with_suffix!")
	}
	if gotNew, err := os.ReadFile(filepath.Join(dlDir, filepath.FromSlash(wantSuffixRel))); err != nil || !bytes.Equal(gotNew, remoteBytes) {
		t.Fatalf("renamed conflict file mismatch (err=%v)", err)
	}

	// 3. 再次 rename_with_suffix 时自动递增序号 -2，绝不覆盖首次后缀副本
	resRename2, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:       "pc-conflict-3",
		RelPath:        "photos/pic.jpg",
		ExpectedSize:   int64(len(remoteBytes)),
		ExpectedSHA1:   remoteSHA1,
		ConflictPolicy: ConflictPolicyRenameWithSuffix,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: srv.URL + "/pic.jpg"}, nil
		},
	})
	if err != nil {
		t.Fatalf("second rename_with_suffix failed: %v", err)
	}
	wantSuffixRel2 := fmt.Sprintf("photos/pic (conflict-%s-2).jpg", strings.ToLower(remoteSHA1[:8]))
	if resRename2.FinalRelPath != wantSuffixRel2 {
		t.Fatalf("expected second renamed path %q, got %q", wantSuffixRel2, resRename2.FinalRelPath)
	}

	// 4. overwrite 策略被硬拒绝
	if _, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:       "pc-overwrite",
		RelPath:        "photos/pic.jpg",
		ConflictPolicy: "overwrite",
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: srv.URL + "/pic.jpg"}, nil
		},
	}); !errors.Is(err, ErrUnsupportedConflictPolicy) {
		t.Fatalf("expected ErrUnsupportedConflictPolicy for overwrite, got %v", err)
	}

	// 5. 同名同 SHA-1 零流量直接跳过（skipped_verified）
	var fetchCalled atomic.Int32
	resSame, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:     "pc-same",
		RelPath:      "photos/pic.jpg",
		ExpectedSize: int64(len(localOriginal)),
		ExpectedSHA1: sha1HexUpper(localOriginal),
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			fetchCalled.Add(1)
			return &provider.DownloadURLResult{URL: srv.URL + "/pic.jpg"}, nil
		},
	})
	if err != nil {
		t.Fatalf("same-sha1 skip failed: %v", err)
	}
	if resSame.Status != ItemStatusSkippedVerified || fetchCalled.Load() != 0 {
		t.Fatalf("expected zero-traffic skipped_verified, got status=%s fetchCalls=%d", resSame.Status, fetchCalled.Load())
	}
}

func TestDownloaderRateLimitEnforced(t *testing.T) {
	// 24 KiB 数据，限速 64 KiB/s -> 扣除约 50ms 突发后仍应明显超过 200ms
	payload := bytes.Repeat([]byte("R"), 24*1024)
	wantSHA1 := sha1HexUpper(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dlDir := t.TempDir()
	dl, _ := newTestDownloader(t, dlDir, srv.Client())
	limiter := transfer.NewRateLimiter(64) // 64 KiB/s

	start := time.Now()
	res, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:     "pc-rate",
		RelPath:      "throttled.bin",
		ExpectedSize: int64(len(payload)),
		ExpectedSHA1: wantSHA1,
		RateLimiter:  limiter,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: srv.URL + "/rate"}, nil
		},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("rate-limited download failed: %v", err)
	}
	if res.Status != ItemStatusCompleted {
		t.Fatalf("expected completed, got %+v", res)
	}
	if elapsed < 200*time.Millisecond {
		t.Fatalf("expected rate limiting to take >= 200ms for 24KiB at 64KiB/s, took %v", elapsed)
	}
}

func TestDownloaderTOCTOUSymlinkSwapBeforeCommitBlocked(t *testing.T) {
	payload := []byte("sensitive-payload-must-not-write-outside")
	wantSHA1 := sha1HexUpper(payload)

	root := t.TempDir()
	outsideDir := filepath.Join(root, "outside")
	dlDir := filepath.Join(root, "downloads")
	for _, d := range []string{outsideDir, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	pg := NewPathGuard(PathGuardConfig{
		DownloadDir:    dlDir,
		DataDir:        filepath.Join(root, "data"),
		ExtraForbidden: []string{outsideDir},
		CheckMountFunc: mockMountRW,
	})
	dl := NewDownloader(DownloaderConfig{
		PathGuard:  pg,
		HTTPClient: srv.Client(),
	})

	swapped := false
	victimTarget := filepath.Join(outsideDir, "victim.bin")
	_, err := dl.Download(context.Background(), DownloadRequest{
		PickCode:     "pc-toctou",
		RelPath:      "swap.bin",
		ExpectedSize: int64(len(payload)),
		ExpectedSHA1: wantSHA1,
		FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
			return &provider.DownloadURLResult{URL: srv.URL + "/swap"}, nil
		},
		OnProgress: func(p DownloadProgress) {
			// 模拟在校验完毕、落盘前目标文件被恶意替换为指向隔离区外的符号链接
			if p.Phase == "committing" && !swapped {
				swapped = true
				_ = os.Symlink(victimTarget, filepath.Join(dlDir, "swap.bin"))
			}
		},
	})
	if !errors.Is(err, ErrPathIsolationViolation) {
		t.Fatalf("expected ErrPathIsolationViolation on TOCTOU symlink swap, got %v", err)
	}
	if _, statErr := os.Lstat(victimTarget); !os.IsNotExist(statErr) {
		t.Fatalf("outside victim target must not be written! statErr=%v", statErr)
	}
}

func TestDownloaderTOCTOUSymlinkBeforeOpenPartAbortsImmediately(t *testing.T) {
	payload := []byte("must-never-follow-part-symlink-or-retry")
	wantSHA1 := sha1HexUpper(payload)

	cases := []struct {
		name   string
		inject func(partAbs, victimTarget string) error
	}{
		{
			name: "part replaced with symlink to outside",
			inject: func(partAbs, victimTarget string) error {
				return os.Symlink(victimTarget, partAbs)
			},
		},
		{
			name: "part replaced with directory",
			inject: func(partAbs, victimTarget string) error {
				return os.Mkdir(partAbs, 0o755)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			outsideDir := filepath.Join(root, "outside")
			dlDir := filepath.Join(root, "downloads")
			for _, d := range []string{outsideDir, dlDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatalf("mkdir %s: %v", d, err)
				}
			}
			victimTarget := filepath.Join(outsideDir, "victim.txt")

			var (
				fetchCalls atomic.Int32
				cdnCalls   atomic.Int32
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cdnCalls.Add(1)
				w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload)
			}))
			defer srv.Close()

			pg := NewPathGuard(PathGuardConfig{
				DownloadDir:    dlDir,
				DataDir:        filepath.Join(root, "data"),
				ExtraForbidden: []string{outsideDir},
				CheckMountFunc: mockMountRW,
			})
			dl := NewDownloader(DownloaderConfig{
				PathGuard:       pg,
				HTTPClient:      srv.Client(),
				MaxURLRefreshes: 3,
			})
			injected := false
			dl.beforeOpenPart = func(partAbs string) {
				if !injected {
					injected = true
					_ = tc.inject(partAbs, victimTarget)
				}
			}

			_, err := dl.Download(context.Background(), DownloadRequest{
				PickCode:     "pc-toctou-open",
				RelPath:      "part-swap.bin",
				ExpectedSize: int64(len(payload)),
				ExpectedSHA1: wantSHA1,
				FetchURL: func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
					fetchCalls.Add(1)
					return &provider.DownloadURLResult{URL: srv.URL + "/part-swap"}, nil
				},
			})
			if !errors.Is(err, ErrPathIsolationViolation) {
				t.Fatalf("expected ErrPathIsolationViolation preserved, got %v", err)
			}
			if fetchCalls.Load() != 1 || cdnCalls.Load() != 1 {
				t.Fatalf("expected immediate abort without URL refresh retries (fetchCalls=1, cdnCalls=1), got fetch=%d cdn=%d", fetchCalls.Load(), cdnCalls.Load())
			}
			if _, statErr := os.Lstat(victimTarget); !os.IsNotExist(statErr) {
				t.Fatalf("outside victim must never be written, statErr=%v", statErr)
			}
		})
	}
}
