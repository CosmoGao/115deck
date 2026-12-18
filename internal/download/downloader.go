package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/transfer"
)

const (
	downloadCopyBufSize = 64 * 1024
	maxConflictAttempts = 100
)

// URLFetcher 获取指定 PickCode 的临时下载直链及内存态绑定请求头（强经 Router + internal/risk）。
type URLFetcher func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error)

// DownloadProgress 汇报单文件下载/校验/落盘的节流进度信息。
type DownloadProgress struct {
	Phase           string
	Channel         string
	DownloadedBytes int64
	ExpectedSize    int64
	ETag            string
	BytesPerSecond  float64
	Resumed         bool
}

// DownloadRequest 定义单文件 Range 断点下载与 SHA-1 校验落盘请求。
type DownloadRequest struct {
	itemID         string
	partRelPath    string
	PickCode       string
	DestSubdir     string
	RelPath        string
	ExpectedSize   int64
	ExpectedSHA1   string
	ETag           string
	ConflictPolicy string
	FetchURL       URLFetcher
	RateLimiter    *transfer.RateLimiter
	OnProgress     func(DownloadProgress)
}

// DownloadResult 描述单文件下载校验原子提交的最终结果。
type DownloadResult struct {
	Status          string
	ChannelUsed     string
	ExpectedSize    int64
	ExpectedSHA1    string
	DownloadedBytes int64
	VerifiedSHA1    string
	PartRelPath     string
	FinalRelPath    string
	ETag            string
	ConflictReason  string
	Resumed         bool
}

// DownloaderConfig 配置单文件 Range 断点下载器。
type DownloaderConfig struct {
	PathGuard        *PathGuard
	HTTPClient       *http.Client
	Clock            func() time.Time
	ProgressInterval time.Duration
	ProgressBytes    int64
	MaxURLRefreshes  int
	LinkFunc         func(oldname, newname string) error // 可注入用于测试不支持硬链接时的安全回退路径
}

// Downloader 实现流式 HTTP Range 断点续传、直链过期自动换链、下行限速、全量流式 SHA-1 校验与防静默覆盖原子落盘。
type Downloader struct {
	targets          keyedLocks
	pathGuard        *PathGuard
	baseClient       *http.Client
	now              func() time.Time
	progressInterval time.Duration
	progressBytes    int64
	maxURLRefreshes  int
	linkFunc         func(oldname, newname string) error
	beforeOpenPart   func(partAbs string) // 仅用于包内单测确定性注入写前 TOCTOU 窗口
}

// NewDownloader 创建单文件断点下载器。
func NewDownloader(cfg DownloaderConfig) *Downloader {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	progInterval := cfg.ProgressInterval
	if progInterval <= 0 {
		progInterval = defaultProgressInterval
	}
	progBytes := cfg.ProgressBytes
	if progBytes <= 0 {
		progBytes = defaultProgressBytesStep
	}
	maxRefresh := cfg.MaxURLRefreshes
	if maxRefresh <= 0 {
		maxRefresh = defaultMaxURLRefreshAttempts
	}
	linkFn := cfg.LinkFunc
	if linkFn == nil {
		linkFn = os.Link
	}
	return &Downloader{
		pathGuard:        cfg.PathGuard,
		baseClient:       cfg.HTTPClient,
		now:              clock,
		progressInterval: progInterval,
		progressBytes:    progBytes,
		maxURLRefreshes:  maxRefresh,
		linkFunc:         linkFn,
	}
}

// Download 执行单个文件的 Range 断点续传下载、全量 SHA-1 校验与防覆盖原子落盘。
func (d *Downloader) Download(ctx context.Context, req DownloadRequest) (*DownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d.pathGuard == nil {
		return nil, fmt.Errorf("%w: path guard is not configured", ErrPathIsolationViolation)
	}
	if req.FetchURL == nil {
		return nil, fmt.Errorf("%w: download URL fetcher is required", ErrInvalidInput)
	}
	pickCode := strings.TrimSpace(req.PickCode)
	if pickCode == "" {
		return nil, fmt.Errorf("%w: pick_code is required", ErrInvalidInput)
	}
	policy := strings.TrimSpace(req.ConflictPolicy)
	if policy == "" {
		policy = ConflictPolicySkipAndRecord
	}
	if policy != ConflictPolicySkipAndRecord && policy != ConflictPolicyRenameWithSuffix {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedConflictPolicy, policy)
	}

	// 1. 写入前首次 PathGuard 强校验。
	initial, err := resolveDestination(ctx, d.pathGuard, req.DestSubdir, req.RelPath)
	if err != nil {
		return nil, err
	}
	unlock, err := d.targets.acquire(ctx, strings.ToLower(initial.FinalAbsPath))
	if err != nil {
		return nil, err
	}
	defer unlock()

	recheck := func() (*ResolvedTarget, error) {
		return d.recheckTarget(ctx, req, initial.FinalAbsPath)
	}
	target, err := recheck()
	if err != nil {
		return nil, err
	}

	expectedSize := req.ExpectedSize
	expectedSHA1, err := normalizeOptionalSHA1(req.ExpectedSHA1)
	if err != nil {
		return nil, ErrChecksumUnavailable
	}
	etag := strings.TrimSpace(req.ETag)
	channelUsed := ""

	// 2. 预检目标文件：若目标已存在且与已知 expected_sha1 完全一致，零流量直接跳过并清理残留 .part。
	if expectedSHA1 != "" {
		if skipped, checkErr := d.trySkipAlreadyVerified(ctx, target, expectedSize, expectedSHA1); checkErr != nil {
			return nil, checkErr
		} else if skipped != nil {
			return skipped, nil
		}
	}

	// 3. 检查现有 .115deck.part 偏移量。
	offset, partExists, err := inspectPartFile(target.PartAbsPath)
	if err != nil {
		return nil, err
	}

	var (
		currentLink     *provider.DownloadURLResult
		urlRefreshCount int
		resetOn416Done  bool
		resumedAny      bool
		needTransfer    = true
	)

	// 若本地 .part 已达完整预期字节且已知 expected_sha1，可直接进入全量 SHA-1 校验，避免冗余取链。
	if partExists && expectedSize > 0 && offset == expectedSize && expectedSHA1 != "" {
		needTransfer = false
		resumedAny = true
	}

	for needTransfer {
		if err := ctx.Err(); err != nil {
			return &DownloadResult{
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: offset,
				PartRelPath:     target.PartRelPath,
				ETag:            etag,
				ChannelUsed:     channelUsed,
				Resumed:         resumedAny,
			}, err
		}

		// 若尚未取链或直链已临近过期，先经 Router (+ risk) 获取/换取直链。
		if currentLink == nil || (!currentLink.ExpiresAt.IsZero() && !d.now().Before(currentLink.ExpiresAt.Add(-5*time.Second))) {
			emitProgress(req.OnProgress, DownloadProgress{
				Phase:           "fetching_url",
				Channel:         channelUsed,
				DownloadedBytes: offset,
				ExpectedSize:    expectedSize,
				ETag:            etag,
				Resumed:         resumedAny,
			})
			link, fetchErr := req.FetchURL(ctx, pickCode)
			if fetchErr != nil {
				return &DownloadResult{
					ExpectedSize:    expectedSize,
					ExpectedSHA1:    expectedSHA1,
					DownloadedBytes: offset,
					PartRelPath:     target.PartRelPath,
					ETag:            etag,
					ChannelUsed:     channelUsed,
					Resumed:         resumedAny,
				}, fetchErr
			}
			if link == nil || strings.TrimSpace(link.URL) == "" {
				return nil, fmt.Errorf("upstream returned empty download URL")
			}
			currentLink = link
			if link.ChannelUsed != "" {
				channelUsed = string(link.ChannelUsed)
			}
			if expectedSize == 0 && link.FileSize > 0 {
				expectedSize = link.FileSize
			}
			// 本地摘要不能充当预期值。缺少有效摘要时不请求 CDN，也不改动已有断点。
			if expectedSHA1 == "" {
				expectedSHA1, err = normalizeOptionalSHA1(link.SHA1)
				if err != nil || expectedSHA1 == "" {
					return &DownloadResult{
						ExpectedSize:    expectedSize,
						DownloadedBytes: offset,
						PartRelPath:     target.PartRelPath,
						ETag:            etag,
						ChannelUsed:     channelUsed,
					}, ErrChecksumUnavailable
				}
			}

			// 若刚补齐 expected_sha1，再次预检目标是否已存在完全一致文件。
			if skipped, checkErr := d.trySkipAlreadyVerified(ctx, target, expectedSize, expectedSHA1); checkErr != nil {
				return nil, checkErr
			} else if skipped != nil {
				skipped.ChannelUsed = channelUsed
				return skipped, nil
			}

			// 若补齐预期大小后发现 .part 已经完整，直接进入全量 SHA-1 校验。
			if partExists && expectedSize > 0 && offset == expectedSize {
				resumedAny = true
				break
			}
			if partExists && expectedSize > 0 && offset > expectedSize {
				if truncErr := truncatePartFile(target.PartAbsPath); truncErr != nil {
					return nil, truncErr
				}
				offset = 0
				etag = ""
			}
		}

		// 发起带 UA 绑定与 Range 续传头的 HTTP 请求。
		httpClient := d.buildCDNClient(currentLink.Headers)
		httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, currentLink.URL, nil)
		if reqErr != nil {
			return nil, fmt.Errorf("build download HTTP request: %w", reqErr)
		}
		applyBoundHeaders(httpReq, currentLink.Headers)
		if offset > 0 {
			httpReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			if etag != "" {
				httpReq.Header.Set("If-Range", etag)
			}
		}

		resp, doErr := httpClient.Do(httpReq)
		if doErr != nil {
			if ctx.Err() != nil {
				return &DownloadResult{
					ExpectedSize:    expectedSize,
					ExpectedSHA1:    expectedSHA1,
					DownloadedBytes: offset,
					PartRelPath:     target.PartRelPath,
					ETag:            etag,
					ChannelUsed:     channelUsed,
					Resumed:         resumedAny,
				}, ctx.Err()
			}
			if urlRefreshCount < d.maxURLRefreshes {
				urlRefreshCount++
				currentLink = nil
				continue
			}
			return &DownloadResult{
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: offset,
				PartRelPath:     target.PartRelPath,
				ETag:            etag,
				ChannelUsed:     channelUsed,
				Resumed:         resumedAny,
			}, fmt.Errorf("download request failed: %s", redact.Text(doErr.Error()))
		}

		// 分类处理 HTTP 状态码。
		switch resp.StatusCode {
		case http.StatusForbidden, http.StatusGone, http.StatusUnauthorized:
			_ = resp.Body.Close()
			if urlRefreshCount < d.maxURLRefreshes {
				urlRefreshCount++
				currentLink = nil
				continue
			}
			return &DownloadResult{
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: offset,
				PartRelPath:     target.PartRelPath,
				ETag:            etag,
				ChannelUsed:     channelUsed,
				Resumed:         resumedAny,
			}, fmt.Errorf("download URL expired or rejected (HTTP %d) after %d refreshes", resp.StatusCode, urlRefreshCount)

		case http.StatusTooManyRequests, http.StatusMethodNotAllowed:
			_ = resp.Body.Close()
			return &DownloadResult{
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: offset,
				PartRelPath:     target.PartRelPath,
				ETag:            etag,
				ChannelUsed:     channelUsed,
				Resumed:         resumedAny,
			}, fmt.Errorf("%w: CDN returned HTTP %d", provider.ErrRateLimited, resp.StatusCode)

		case http.StatusRequestedRangeNotSatisfiable:
			crHeader := resp.Header.Get("Content-Range")
			_ = resp.Body.Close()
			_, _, total, ok := parseContentRange(crHeader)
			if ok && total > 0 && expectedSize == 0 {
				expectedSize = total
			}
			if (expectedSize > 0 && offset == expectedSize) || (ok && total > 0 && offset == total) {
				resumedAny = true
				needTransfer = false
				continue
			}
			if !resetOn416Done {
				resetOn416Done = true
				if truncErr := truncatePartFile(target.PartAbsPath); truncErr != nil && !os.IsNotExist(truncErr) {
					return nil, truncErr
				}
				offset = 0
				etag = ""
				partExists = false
				continue
			}
			return &DownloadResult{
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: offset,
				PartRelPath:     target.PartRelPath,
				ETag:            etag,
				ChannelUsed:     channelUsed,
			}, fmt.Errorf("upstream returned HTTP 416 Range Not Satisfiable")

		case http.StatusPartialContent:
			if offset <= 0 {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("unexpected HTTP 206 without Range request")
			}
			start, _, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
			if ok {
				if total > 0 && expectedSize == 0 {
					expectedSize = total
				}
				if start == 0 {
					// 上游返回从 0 起的范围，截断归零写入防止偏移错位。
					offset = 0
				} else if start != offset {
					_ = resp.Body.Close()
					return nil, fmt.Errorf("unexpected Content-Range start %d (wanted %d)", start, offset)
				}
			}
			if respETag := strings.TrimSpace(resp.Header.Get("ETag")); respETag != "" {
				etag = respETag
			}
			if offset > 0 {
				resumedAny = true
			}

		case http.StatusOK:
			// 服务端未接受 Range（或首次下载）：必须将 .part 截断归零重下。
			offset = 0
			if respETag := strings.TrimSpace(resp.Header.Get("ETag")); respETag != "" {
				etag = respETag
			}
			if expectedSize == 0 && resp.ContentLength >= 0 {
				expectedSize = resp.ContentLength
			}

		default:
			_ = resp.Body.Close()
			return &DownloadResult{
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: offset,
				PartRelPath:     target.PartRelPath,
				ETag:            etag,
				ChannelUsed:     channelUsed,
				Resumed:         resumedAny,
			}, fmt.Errorf("unexpected CDN HTTP status %d", resp.StatusCode)
		}

		// 4. 写 .115deck.part 前执行二次 PathGuard 复检并安全建父目录（防御 TOCTOU）。
		target, err = recheck()
		if err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		if err := d.pathGuard.EnsureParentDirSafe(ctx, target); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}

		written, streamErr := d.writeStreamToPart(ctx, target.PartAbsPath, resp.Body, offset, expectedSize, etag, channelUsed, resumedAny, req.RateLimiter, req.OnProgress)
		_ = resp.Body.Close()
		offset = written
		partExists = true

		if streamErr != nil {
			// 路径隔离违例（如写 .part 前检测到 TOCTOU 符号链接替换）必须立即终止并保留哨兵错误，绝不换链重试。
			if errors.Is(streamErr, ErrPathIsolationViolation) {
				return nil, streamErr
			}
			if ctx.Err() != nil {
				return &DownloadResult{
					ExpectedSize:    expectedSize,
					ExpectedSHA1:    expectedSHA1,
					DownloadedBytes: offset,
					PartRelPath:     target.PartRelPath,
					ETag:            etag,
					ChannelUsed:     channelUsed,
					Resumed:         resumedAny,
				}, ctx.Err()
			}
			if urlRefreshCount < d.maxURLRefreshes {
				urlRefreshCount++
				currentLink = nil
				continue
			}
			return &DownloadResult{
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: offset,
				PartRelPath:     target.PartRelPath,
				ETag:            etag,
				ChannelUsed:     channelUsed,
				Resumed:         resumedAny,
			}, fmt.Errorf("download stream interrupted: %s", redact.Text(streamErr.Error()))
		}

		// 检查是否发生提前 EOF 截断（例如 CDN 限流断流或直链中途过期）。
		if expectedSize > 0 && offset < expectedSize {
			if urlRefreshCount < d.maxURLRefreshes {
				urlRefreshCount++
				currentLink = nil
				continue
			}
			return &DownloadResult{
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: offset,
				PartRelPath:     target.PartRelPath,
				ETag:            etag,
				ChannelUsed:     channelUsed,
				Resumed:         resumedAny,
			}, fmt.Errorf("%w: downloaded %d bytes, expected %d bytes", ErrSizeMismatch, offset, expectedSize)
		}

		needTransfer = false
	}

	// 5. 全量流式 SHA-1 校验（对完整 .115deck.part 从 0 扫描，覆盖断点续传前的全部历史字节）。
	emitProgress(req.OnProgress, DownloadProgress{
		Phase:           "verifying",
		Channel:         channelUsed,
		DownloadedBytes: offset,
		ExpectedSize:    expectedSize,
		ETag:            etag,
		Resumed:         resumedAny,
	})

	// 校验前确认 .part 未被替换为符号链接。
	target, err = recheck()
	if err != nil {
		return nil, err
	}
	hashRes, err := transfer.HashFileSinglePass(ctx, target.PartAbsPath)
	if err != nil {
		return nil, fmt.Errorf("verify downloaded part SHA-1: %w", err)
	}
	if expectedSize > 0 && hashRes.Size != expectedSize {
		return &DownloadResult{
			ExpectedSize:    expectedSize,
			ExpectedSHA1:    expectedSHA1,
			DownloadedBytes: hashRes.Size,
			VerifiedSHA1:    hashRes.FullSHA1,
			PartRelPath:     target.PartRelPath,
			ETag:            etag,
			ChannelUsed:     channelUsed,
			Resumed:         resumedAny,
		}, fmt.Errorf("%w: got %d bytes, expected %d bytes", ErrSizeMismatch, hashRes.Size, expectedSize)
	}
	verifiedSHA1 := strings.ToUpper(strings.TrimSpace(hashRes.FullSHA1))
	if expectedSHA1 == "" || verifiedSHA1 != expectedSHA1 {
		// 完整 .115deck.part 全量 SHA-1 校验不通过，说明断点文件已损坏不可续传：
		// 安全清理该 .part（拒绝跟随符号链接）并重置已下载偏移与 ETag，确保后续 ResumeTask 可从 0 重新下载，绝不落盘至最终目标文件。
		_ = removeIfRegular(target.PartAbsPath)
		return &DownloadResult{
			ExpectedSize:    expectedSize,
			ExpectedSHA1:    expectedSHA1,
			DownloadedBytes: 0,
			VerifiedSHA1:    verifiedSHA1,
			PartRelPath:     target.PartRelPath,
			ETag:            "",
			ChannelUsed:     channelUsed,
			Resumed:         resumedAny,
		}, fmt.Errorf("%w: expected %s, got %s", ErrChecksumMismatch, expectedSHA1, verifiedSHA1)
	}

	// 6. 原子落盘前二次 PathGuard 复检 + 防静默覆盖策略提交。
	emitProgress(req.OnProgress, DownloadProgress{
		Phase:           "committing",
		Channel:         channelUsed,
		DownloadedBytes: hashRes.Size,
		ExpectedSize:    expectedSize,
		ETag:            etag,
		Resumed:         resumedAny,
	})

	res, err := d.commitVerifiedPart(ctx, req.DestSubdir, req.RelPath, policy, recheck, verifiedSHA1, hashRes.Size, expectedSize, expectedSHA1, etag, channelUsed, resumedAny)
	if err != nil {
		return nil, err
	}

	emitProgress(req.OnProgress, DownloadProgress{
		Phase:           "completed",
		Channel:         channelUsed,
		DownloadedBytes: res.DownloadedBytes,
		ExpectedSize:    res.ExpectedSize,
		ETag:            res.ETag,
		Resumed:         res.Resumed,
	})
	return res, nil
}

func (d *Downloader) trySkipAlreadyVerified(
	ctx context.Context,
	target *ResolvedTarget,
	expectedSize int64,
	expectedSHA1 string,
) (*DownloadResult, error) {
	info, err := os.Lstat(target.FinalAbsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("lstat existing target: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: existing target path is a symlink", ErrPathIsolationViolation)
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	if expectedSize > 0 && info.Size() != expectedSize {
		return nil, nil
	}
	hashRes, err := transfer.HashFileSinglePass(ctx, target.FinalAbsPath)
	if err != nil {
		return nil, fmt.Errorf("hash existing target file: %w", err)
	}
	if !strings.EqualFold(hashRes.FullSHA1, expectedSHA1) {
		return nil, nil
	}
	// 同名且 SHA-1 完全一致：删除残留 .part（如有），零流量跳过。
	_ = removeIfRegular(target.PartAbsPath)
	return &DownloadResult{
		Status:          ItemStatusSkippedVerified,
		ExpectedSize:    hashRes.Size,
		ExpectedSHA1:    expectedSHA1,
		DownloadedBytes: hashRes.Size,
		VerifiedSHA1:    strings.ToUpper(hashRes.FullSHA1),
		PartRelPath:     target.PartRelPath,
		FinalRelPath:    target.FinalRelPath,
	}, nil
}

func (d *Downloader) writeStreamToPart(
	ctx context.Context,
	partAbs string,
	body io.Reader,
	startOffset int64,
	expectedSize int64,
	etag string,
	channel string,
	resumed bool,
	rateLimiter *transfer.RateLimiter,
	onProgress func(DownloadProgress),
) (int64, error) {
	if d.beforeOpenPart != nil {
		d.beforeOpenPart(partAbs)
	}
	// 打开前再次 Lstat 确认不是符号链接。
	if info, err := os.Lstat(partAbs); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return startOffset, fmt.Errorf("%w: part file was replaced with a symlink", ErrPathIsolationViolation)
		}
		if !info.Mode().IsRegular() {
			return startOffset, fmt.Errorf("%w: part path is not a regular file", ErrPathIsolationViolation)
		}
	} else if !os.IsNotExist(err) {
		return startOffset, fmt.Errorf("lstat part file: %w", err)
	}

	f, err := openWritablePart(partAbs, os.O_CREATE)
	if err != nil {
		return startOffset, err
	}
	defer func() { _ = f.Close() }()

	if startOffset == 0 {
		if err := f.Truncate(0); err != nil {
			return startOffset, fmt.Errorf("truncate part file: %w", err)
		}
	} else if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
		return startOffset, fmt.Errorf("seek part file to %d: %w", startOffset, err)
	}

	limited := transfer.NewRateLimitedReader(ctx, body, rateLimiter)
	buf := make([]byte, downloadCopyBufSize)

	curOffset := startOffset
	startedAt := d.now()
	lastReportAt := startedAt
	lastReportBytes := startOffset
	var sessionBytes int64

	for {
		n, readErr := limited.Read(buf)
		if n > 0 {
			if _, writeErr := f.Write(buf[:n]); writeErr != nil {
				_ = f.Sync()
				return curOffset, fmt.Errorf("write part file: %w", writeErr)
			}
			curOffset += int64(n)
			sessionBytes += int64(n)

			now := d.now()
			if now.Sub(lastReportAt) >= d.progressInterval || (curOffset-lastReportBytes) >= d.progressBytes {
				elapsed := now.Sub(startedAt).Seconds()
				bps := 0.0
				if elapsed > 0 {
					bps = float64(sessionBytes) / elapsed
				}
				emitProgress(onProgress, DownloadProgress{
					Phase:           "downloading",
					Channel:         channel,
					DownloadedBytes: curOffset,
					ExpectedSize:    expectedSize,
					ETag:            etag,
					BytesPerSecond:  bps,
					Resumed:         resumed,
				})
				lastReportAt = now
				lastReportBytes = curOffset
			}
		}

		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = f.Sync()
			return curOffset, readErr
		}
	}

	if err := f.Sync(); err != nil {
		return curOffset, fmt.Errorf("fsync part file: %w", err)
	}
	return curOffset, nil
}

func (d *Downloader) commitVerifiedPart(
	ctx context.Context,
	destSubdir string,
	relPath string,
	policy string,
	recheck func() (*ResolvedTarget, error),
	verifiedSHA1 string,
	fileSize int64,
	expectedSize int64,
	expectedSHA1 string,
	etag string,
	channelUsed string,
	resumed bool,
) (*DownloadResult, error) {
	if expectedSize == 0 {
		expectedSize = fileSize
	}

	for attempt := 0; attempt < 5; attempt++ {
		// 落盘前执行二次 PathGuard 复检，防御 TOCTOU 符号链接替换攻击。
		target, err := recheck()
		if err != nil {
			return nil, err
		}

		info, lerr := os.Lstat(target.FinalAbsPath)
		if lerr != nil && !os.IsNotExist(lerr) {
			return nil, fmt.Errorf("lstat target before commit: %w", lerr)
		}

		if lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("%w: target path became a symlink before commit", ErrPathIsolationViolation)
			}

			var existingSHA1 string
			if info.Mode().IsRegular() {
				existingHash, hErr := transfer.HashFileSinglePass(ctx, target.FinalAbsPath)
				if hErr != nil {
					return nil, fmt.Errorf("hash existing target file: %w", hErr)
				}
				existingSHA1 = strings.ToUpper(strings.TrimSpace(existingHash.FullSHA1))
				if strings.EqualFold(existingSHA1, verifiedSHA1) {
					_ = removeIfRegular(target.PartAbsPath)
					return &DownloadResult{
						Status:          ItemStatusSkippedVerified,
						ChannelUsed:     channelUsed,
						ExpectedSize:    expectedSize,
						ExpectedSHA1:    expectedSHA1,
						DownloadedBytes: fileSize,
						VerifiedSHA1:    verifiedSHA1,
						PartRelPath:     target.PartRelPath,
						FinalRelPath:    target.FinalRelPath,
						ETag:            etag,
						Resumed:         resumed,
					}, nil
				}
			}

			conflictReason := buildConflictReason(existingSHA1, verifiedSHA1, info.IsDir())
			if policy == ConflictPolicySkipAndRecord {
				_ = removeIfRegular(target.PartAbsPath)
				return &DownloadResult{
					Status:          ItemStatusConflict,
					ChannelUsed:     channelUsed,
					ExpectedSize:    expectedSize,
					ExpectedSHA1:    expectedSHA1,
					DownloadedBytes: fileSize,
					VerifiedSHA1:    verifiedSHA1,
					PartRelPath:     target.PartRelPath,
					FinalRelPath:    "",
					ETag:            etag,
					ConflictReason:  conflictReason,
					Resumed:         resumed,
				}, nil
			}

			// policy == rename_with_suffix：在同目录安全生成不冲突的新文件名并再次过 PathGuard 强检。
			committedTarget, renameErr := d.commitWithConflictSuffix(ctx, destSubdir, relPath, target.PartAbsPath, verifiedSHA1)
			if renameErr != nil {
				return nil, renameErr
			}
			return &DownloadResult{
				Status:          ItemStatusCompleted,
				ChannelUsed:     channelUsed,
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: fileSize,
				VerifiedSHA1:    verifiedSHA1,
				PartRelPath:     target.PartRelPath,
				FinalRelPath:    committedTarget.FinalRelPath,
				ETag:            etag,
				ConflictReason:  conflictReason + "; saved with conflict suffix",
				Resumed:         resumed,
			}, nil
		}

		// 目标不存在，执行原子硬链接 + 删除（防竞态静默覆盖）。
		commitErr := d.atomicCommitNoOverwrite(target.PartAbsPath, target.FinalAbsPath)
		if commitErr == nil {
			return &DownloadResult{
				Status:          ItemStatusCompleted,
				ChannelUsed:     channelUsed,
				ExpectedSize:    expectedSize,
				ExpectedSHA1:    expectedSHA1,
				DownloadedBytes: fileSize,
				VerifiedSHA1:    verifiedSHA1,
				PartRelPath:     target.PartRelPath,
				FinalRelPath:    target.FinalRelPath,
				ETag:            etag,
				Resumed:         resumed,
			}, nil
		}
		if errors.Is(commitErr, os.ErrExist) {
			// 并发竞态下目标刚被创建，重新进入冲突策略分支，绝不覆盖。
			continue
		}
		return nil, commitErr
	}

	return nil, fmt.Errorf("failed to commit downloaded file after concurrent conflict retries")
}

func (d *Downloader) commitWithConflictSuffix(
	ctx context.Context,
	destSubdir string,
	relPath string,
	partAbs string,
	verifiedSHA1 string,
) (*ResolvedTarget, error) {
	for seq := 1; seq <= maxConflictAttempts; seq++ {
		candidateRel := buildConflictSuffixRelPath(relPath, verifiedSHA1, seq)
		candTarget, err := resolveDestination(ctx, d.pathGuard, destSubdir, candidateRel)
		if err != nil {
			return nil, err
		}
		if filepath.Dir(candTarget.FinalAbsPath) != filepath.Dir(partAbs) {
			return nil, ErrPathIsolationViolation
		}
		if _, lerr := os.Lstat(candTarget.FinalAbsPath); lerr == nil {
			continue
		} else if !os.IsNotExist(lerr) {
			return nil, fmt.Errorf("lstat conflict suffix candidate: %w", lerr)
		}

		commitErr := d.atomicCommitNoOverwrite(partAbs, candTarget.FinalAbsPath)
		if commitErr == nil {
			return candTarget, nil
		}
		if errors.Is(commitErr, os.ErrExist) {
			continue
		}
		return nil, commitErr
	}
	return nil, fmt.Errorf("exhausted %d conflict suffix candidates without finding free name", maxConflictAttempts)
}

func (d *Downloader) atomicCommitNoOverwrite(partAbs, finalAbs string) error {
	// 1. 优先采用 POSIX os.Link + os.Remove：内核原子保证目标已存在时返回 EEXIST，杜绝竞态静默覆盖。
	if err := d.linkFunc(partAbs, finalAbs); err == nil {
		if rmErr := os.Remove(partAbs); rmErr != nil && !os.IsNotExist(rmErr) {
			return fmt.Errorf("remove part file after atomic link: %w", rmErr)
		}
		syncParentDir(finalAbs)
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return os.ErrExist
	} else if !isLinkUnsupportedErr(err) {
		return fmt.Errorf("atomic link part to target: %w", err)
	}

	// 2. 不支持硬链接时只允许内核原子排他重命名。若也不支持则保留分片，绝不先检查再覆盖。
	if err := renameNoReplace(partAbs, finalAbs); err != nil {
		return fmt.Errorf("atomic no-replace rename: %w", err)
	}
	syncParentDir(finalAbs)
	return nil
}

func isLinkUnsupportedErr(err error) bool {
	return errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EINVAL)
}

func (d *Downloader) buildCDNClient(boundHeaders map[string]string) *http.Client {
	var transport http.RoundTripper
	var timeout time.Duration
	if d.baseClient != nil {
		transport = d.baseClient.Transport
		timeout = d.baseClient.Timeout
	}
	boundUA := getHeaderCaseInsensitive(boundHeaders, "User-Agent")

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			// 始终保留与 115 CDN 签名强绑定的 User-Agent。
			if boundUA != "" {
				req.Header.Set("User-Agent", boundUA)
			}
			// 跨域跳转时严格剥离 Cookie 与 Authorization，防止凭据泄露至第三方 CDN 节点。
			if len(via) > 0 && !sameOrigin(req.URL, via[0].URL) {
				req.Header.Del("Cookie")
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

func applyBoundHeaders(req *http.Request, headers map[string]string) {
	for k, v := range headers {
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey == "" || strings.TrimSpace(v) == "" {
			continue
		}
		req.Header.Set(trimmedKey, v)
	}
}

func getHeaderCaseInsensitive(headers map[string]string, target string) string {
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), target) {
			return v
		}
	}
	return ""
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

// parseContentRange 解析 HTTP Content-Range 头：
//   - "bytes 100-199/200" -> (100, 199, 200, true)
//   - "bytes 100-199/*"   -> (100, 199, -1, true)
//   - "bytes */200"       -> (-1, -1, 200, true)
func parseContentRange(raw string) (start, end, total int64, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, 0, 0, false
	}
	parts := strings.Fields(trimmed)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bytes") {
		return 0, 0, 0, false
	}
	slashIdx := strings.IndexByte(parts[1], '/')
	if slashIdx < 0 {
		return 0, 0, 0, false
	}
	rangePart := parts[1][:slashIdx]
	totalPart := parts[1][slashIdx+1:]

	total = -1
	if totalPart != "*" {
		v, err := strconv.ParseInt(totalPart, 10, 64)
		if err != nil || v < 0 {
			return 0, 0, 0, false
		}
		total = v
	}

	if rangePart == "*" {
		return -1, -1, total, true
	}

	dashIdx := strings.IndexByte(rangePart, '-')
	if dashIdx <= 0 || dashIdx >= len(rangePart)-1 {
		return 0, 0, 0, false
	}
	s, err := strconv.ParseInt(rangePart[:dashIdx], 10, 64)
	if err != nil || s < 0 {
		return 0, 0, 0, false
	}
	e, err := strconv.ParseInt(rangePart[dashIdx+1:], 10, 64)
	if err != nil || e < s {
		return 0, 0, 0, false
	}
	return s, e, total, true
}

func inspectPartFile(partAbs string) (int64, bool, error) {
	info, err := os.Lstat(partAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("lstat part file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 0, false, fmt.Errorf("%w: part file is a symlink", ErrPathIsolationViolation)
	}
	if !info.Mode().IsRegular() {
		return 0, false, fmt.Errorf("%w: part path is not a regular file", ErrPathIsolationViolation)
	}
	return info.Size(), true, nil
}

// 若进程在硬链接提交和删除分片之间退出，旧分片可能仍是成品的另一个名字。
// 必须检查实际打开的描述符后才能截断或写入，不能用 O_TRUNC。
func openWritablePart(partAbs string, flags int) (*os.File, error) {
	f, err := os.OpenFile(partAbs, flags|os.O_WRONLY|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open part file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || !info.Mode().IsRegular() || st.Nlink != 1 {
		_ = f.Close()
		return nil, fmt.Errorf("%w: part file is not an exclusive regular file", ErrPathIsolationViolation)
	}
	return f, nil
}

func truncatePartFile(partAbs string) error {
	f, err := openWritablePart(partAbs, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Truncate(0)
}

func removeIfRegular(p string) error {
	info, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: refusing to remove non-regular file", ErrPathIsolationViolation)
	}
	return os.Remove(p)
}

func syncParentDir(fileAbs string) {
	dir, err := os.Open(filepath.Dir(fileAbs))
	if err != nil {
		return
	}
	_ = dir.Sync()
	_ = dir.Close()
}

func buildConflictSuffixRelPath(relPath, verifiedSHA1 string, seq int) string {
	dir := path.Dir(relPath)
	base := path.Base(relPath)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	// 处理如 ".gitignore" 这类隐藏文件：防止 stem 为空。
	if stem == "" {
		stem = base
		ext = ""
	}
	shortHash := shortSHA1(verifiedSHA1)
	if shortHash == "" {
		shortHash = "dup"
	}
	var newBase string
	if seq <= 1 {
		newBase = fmt.Sprintf("%s (conflict-%s)%s", stem, shortHash, ext)
	} else {
		newBase = fmt.Sprintf("%s (conflict-%s-%d)%s", stem, shortHash, seq, ext)
	}
	if dir == "." || dir == "" || dir == "/" {
		return newBase
	}
	return dir + "/" + newBase
}

func buildConflictReason(existingSHA1, downloadedSHA1 string, existingIsDir bool) string {
	if existingIsDir {
		return "target path already exists as a directory; refusing to overwrite"
	}
	return fmt.Sprintf(
		"existing file SHA-1 mismatch (existing=%s, downloaded=%s); refusing to overwrite",
		shortSHA1(existingSHA1),
		shortSHA1(downloadedSHA1),
	)
}

func shortSHA1(full string) string {
	norm := strings.ToLower(strings.TrimSpace(full))
	if len(norm) > 8 {
		return norm[:8]
	}
	return norm
}

func emitProgress(cb func(DownloadProgress), p DownloadProgress) {
	if cb != nil {
		cb(p)
	}
}
