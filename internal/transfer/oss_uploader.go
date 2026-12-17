package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
)

// maxCallbackResponseBytes 限制单次 OSS 回调响应读取上限，防止异常响应导致内存暴涨。
const maxCallbackResponseBytes = 1 * MiB

// OSSUploaderOption 配置 OSSUploader 的可选参数。
type OSSUploaderOption func(*OSSUploader)

// WithCheckpointStore 注入分片断点持久化存储（SQLiteCheckpointStore 或自定义实现）。
func WithCheckpointStore(store CheckpointStore) OSSUploaderOption {
	return func(u *OSSUploader) {
		u.checkpointStore = store
	}
}

// WithDefaultRateLimiter 注入默认上行限速器；单次请求指定 RateLimiter 时优先生效。
func WithDefaultRateLimiter(limiter *RateLimiter) OSSUploaderOption {
	return func(u *OSSUploader) {
		u.defaultLimiter = limiter
	}
}

// WithHTTPClient 注入自定义 HTTP 客户端（用于连接池调优或测试注入）。
func WithHTTPClient(client *http.Client) OSSUploaderOption {
	return func(u *OSSUploader) {
		u.httpClient = client
	}
}

// WithPartSizeOverride 显式覆盖分片大小（仅在 > 0 时生效，主要用于集成测试缩小测试文件体积）。
func WithPartSizeOverride(partSize int64) OSSUploaderOption {
	return func(u *OSSUploader) {
		if partSize > 0 {
			u.partSizeOverride = partSize
		}
	}
}

// WithCheckpointTTL 设置分片断点记录的过期时长（默认 24 小时）。
func WithCheckpointTTL(ttl time.Duration) OSSUploaderOption {
	return func(u *OSSUploader) {
		if ttl > 0 {
			u.checkpointTTL = ttl
		}
	}
}

// WithSTSRefreshAhead 设置 STS 临近过期提前续签窗口（默认 2 分钟）。
func WithSTSRefreshAhead(d time.Duration) OSSUploaderOption {
	return func(u *OSSUploader) {
		if d >= 0 {
			u.stsRefreshAhead = d
		}
	}
}

// WithMaxSTSRefreshAttempts 设置单次 OSS 操作允许触发 STS 续签重试的最大次数（默认 3 次）。
func WithMaxSTSRefreshAttempts(n int) OSSUploaderOption {
	return func(u *OSSUploader) {
		if n > 0 {
			u.maxSTSRefreshAttempts = n
		}
	}
}

// WithProgressInterval 设置分片传输中实时进度回调的最小上报间隔（默认 200ms）。
func WithProgressInterval(d time.Duration) OSSUploaderOption {
	return func(u *OSSUploader) {
		if d >= 0 {
			u.progressInterval = d
		}
	}
}

// WithSignatureVersion 指定 OSS 签名版本（默认使用 SDK v2 默认的 V4 签名）。
func WithSignatureVersion(ver oss.SignatureVersionType) OSSUploaderOption {
	return func(u *OSSUploader) {
		u.signatureVersion = &ver
	}
}

// WithUploaderClock 注入时钟函数（用于测试 STS 提前续签与断点有效期）。
func WithUploaderClock(now func() time.Time) OSSUploaderOption {
	return func(u *OSSUploader) {
		if now != nil {
			u.now = now
		}
	}
}

// OSSUploader 封装基于阿里云 OSS SDK v2 的原生文件上传、自适应分片断点续传、
// STS 自动续签、上行限速与 115 x-oss-callback 严格校验引擎。
type OSSUploader struct {
	checkpointStore       CheckpointStore
	defaultLimiter        *RateLimiter
	httpClient            *http.Client
	partSizeOverride      int64
	checkpointTTL         time.Duration
	stsRefreshAhead       time.Duration
	maxSTSRefreshAttempts int
	progressInterval      time.Duration
	signatureVersion      *oss.SignatureVersionType
	now                   func() time.Time
}

// NewOSSUploader 创建阿里云 OSS SDK v2 上传引擎实例。
func NewOSSUploader(opts ...OSSUploaderOption) *OSSUploader {
	u := &OSSUploader{
		checkpointTTL:         defaultCheckpointTTL,
		stsRefreshAhead:       defaultSTSRefreshAhead,
		maxSTSRefreshAttempts: defaultMaxSTSRefreshes,
		progressInterval:      defaultProgressWindow,
		now:                   func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(u)
		}
	}
	return u
}

// Upload 以严格只读方式读取本地文件并上传至 115 指定的阿里云 OSS：
//   - 文件大小 <= 单分片尺寸时走直传 PutObject；
//   - 文件大小 > 单分片尺寸时走分片续传（自动查询/落盘 upload_checkpoints）；
//   - 全程支持限速流、STS 临近/报错自动续签、进度回调与严格的 x-oss-callback 校验。
func (u *OSSUploader) Upload(ctx context.Context, req UploadRequest) (UploadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return UploadResult{}, err
	}
	if err := validateUploadRequest(req); err != nil {
		return UploadResult{}, err
	}

	encodedCallback, encodedCallbackVar, err := PrepareCallbackHeaders(req.Target.Callback, req.Target.CallbackVar)
	if err != nil {
		return UploadResult{}, err
	}

	// 严格只读打开源文件，绝不对本地源目录或源文件执行任何写操作。
	file, err := os.Open(req.FilePath)
	if err != nil {
		return UploadResult{}, fmt.Errorf("open source file read-only: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return UploadResult{}, fmt.Errorf("stat source file: %w", err)
	}
	if info.IsDir() {
		return UploadResult{}, fmt.Errorf("%w: path %q is a directory", ErrInvalidTarget, req.FilePath)
	}

	fileSize := info.Size()
	partSize, err := u.resolvePartSize(fileSize)
	if err != nil {
		return UploadResult{}, err
	}

	limiter := req.RateLimiter
	if limiter == nil {
		limiter = u.defaultLimiter
	}

	session := u.newSTSSession(req.Target, req.STSRefresher)

	if fileSize <= partSize {
		return u.uploadSinglePut(ctx, file, fileSize, req, session, limiter, encodedCallback, encodedCallbackVar)
	}
	return u.uploadMultipart(ctx, file, fileSize, partSize, req, session, limiter, encodedCallback, encodedCallbackVar)
}

func (u *OSSUploader) uploadSinglePut(
	ctx context.Context,
	file *os.File,
	fileSize int64,
	req UploadRequest,
	session *stsSession,
	limiter *RateLimiter,
	encodedCallback string,
	encodedCallbackVar string,
) (UploadResult, error) {
	tracker := newProgressTracker(req.Target.FileIndexID, fileSize, 1, 0, false, u.progressInterval, u.now, req.OnProgress)

	var (
		putRes  *oss.PutObjectResult
		rawBody []byte
	)

	err := session.doWithRefresh(ctx, func(client *oss.Client) error {
		rawBody = nil

		var body io.Reader
		if fileSize == 0 {
			body = bytes.NewReader(nil)
		} else {
			section := io.NewSectionReader(file, 0, fileSize)
			limited := NewRateLimitedReader(ctx, section, limiter)
			body = newProgressReader(limited, tracker, 1)
		}

		putReq := &oss.PutObjectRequest{
			Bucket:        oss.Ptr(req.Target.Bucket),
			Key:           oss.Ptr(req.Target.ObjectKey),
			Body:          body,
			ContentLength: oss.Ptr(fileSize),
			Callback:      oss.Ptr(encodedCallback),
		}
		if encodedCallbackVar != "" {
			putReq.CallbackVar = oss.Ptr(encodedCallbackVar)
		}

		res, callErr := client.PutObject(ctx, putReq, captureCallbackRawBody(&rawBody))
		if callErr != nil {
			return callErr
		}
		putRes = res
		return nil
	})
	if err != nil {
		return UploadResult{}, classifyCallbackOrUploadError(err, rawBody)
	}

	cbResp, err := ParseCallbackResponse(rawBody)
	if err != nil {
		return UploadResult{}, err
	}

	tracker.completePart(1, fileSize)
	return UploadResult{
		FileID:        cbResp.FileID,
		PickCode:      cbResp.PickCode,
		ETag:          oss.ToString(putRes.ETag),
		Size:          fileSize,
		BytesUploaded: fileSize,
		Multipart:     false,
		PartSize:      fileSize,
		TotalParts:    1,
		ResumedParts:  0,
		Callback:      cbResp,
	}, nil
}

func (u *OSSUploader) uploadMultipart(
	ctx context.Context,
	file *os.File,
	fileSize int64,
	defaultPartSize int64,
	req UploadRequest,
	session *stsSession,
	limiter *RateLimiter,
	encodedCallback string,
	encodedCallbackVar string,
) (UploadResult, error) {
	// 若从断点恢复后服务端返回 NoSuchUpload（分片会话已在 OSS 侧过期），自动清理旧断点并全新重传一次。
	restarted := false

	for {
		partSize := defaultPartSize
		var (
			uploadID     string
			completedMap = make(map[int32]UploadedPart)
			resumed      bool
		)

		// 1. 尝试从 SQLite upload_checkpoints 恢复匹配的未过期断点。
		if u.checkpointStore != nil && req.Target.FileIndexID != "" && !restarted {
			cp, err := u.checkpointStore.GetValid(ctx, req.Target.FileIndexID, CheckpointMatch{
				Bucket:    req.Target.Bucket,
				ObjectKey: req.Target.ObjectKey,
				Endpoint:  req.Target.Endpoint,
				FileSize:  fileSize,
				FullSHA1:  req.Target.FullSHA1,
			})
			if err != nil {
				return UploadResult{}, fmt.Errorf("load upload checkpoint: %w", err)
			}
			if cp != nil {
				uploadID = cp.UploadID
				partSize = cp.PartSize
				for _, p := range cp.UploadedParts {
					completedMap[p.PartNumber] = p
				}
				resumed = true
			}
		}

		totalParts, err := CalculatePartCount(fileSize, partSize)
		if err != nil {
			return UploadResult{}, err
		}

		// 2. 若无有效断点，发起新的 InitiateMultipartUpload 并落盘初始断点。
		if uploadID == "" {
			var initRes *oss.InitiateMultipartUploadResult
			err = session.doWithRefresh(ctx, func(client *oss.Client) error {
				res, callErr := client.InitiateMultipartUpload(ctx, &oss.InitiateMultipartUploadRequest{
					Bucket: oss.Ptr(req.Target.Bucket),
					Key:    oss.Ptr(req.Target.ObjectKey),
				})
				if callErr != nil {
					return callErr
				}
				initRes = res
				return nil
			})
			if err != nil {
				return UploadResult{}, fmt.Errorf("initiate multipart upload: %w", err)
			}
			uploadID = oss.ToString(initRes.UploadId)
			if uploadID == "" {
				return UploadResult{}, fmt.Errorf("initiate multipart upload returned empty upload_id")
			}

			if u.checkpointStore != nil && req.Target.FileIndexID != "" {
				if err := u.checkpointStore.Save(ctx, &UploadCheckpoint{
					FileIndexID:   req.Target.FileIndexID,
					UploadID:      uploadID,
					Bucket:        req.Target.Bucket,
					ObjectKey:     req.Target.ObjectKey,
					Endpoint:      req.Target.Endpoint,
					PartSize:      partSize,
					FileSize:      fileSize,
					FullSHA1:      req.Target.FullSHA1,
					UploadedParts: nil,
					ExpiresAt:     u.now().Add(u.checkpointTTL),
				}); err != nil {
					return UploadResult{}, fmt.Errorf("save initial upload checkpoint: %w", err)
				}
			}
		}

		// 计算断点已完成的字节数与分片数（用于进度基准，不计入本次新上传字节）。
		var resumedBytes int64
		for partNum := range completedMap {
			_, length := partByteRange(partNum, fileSize, partSize)
			resumedBytes += length
		}
		resumedParts := int32(len(completedMap))
		tracker := newProgressTracker(req.Target.FileIndexID, fileSize, totalParts, resumedBytes, resumed, u.progressInterval, u.now, req.OnProgress)
		tracker.setCompletedParts(resumedParts)

		// 3. 逐片上传未完成分片，每成功 1 片立即持久化 ETag 至 upload_checkpoints。
		var (
			uploadedThisRun int64
			needRestart     bool
		)
		for partNum := int32(1); partNum <= totalParts; partNum++ {
			if _, exists := completedMap[partNum]; exists {
				continue
			}
			if err := ctx.Err(); err != nil {
				return UploadResult{}, err
			}

			offset, length := partByteRange(partNum, fileSize, partSize)
			var partRes *oss.UploadPartResult

			err = session.doWithRefresh(ctx, func(client *oss.Client) error {
				section := io.NewSectionReader(file, offset, length)
				limited := NewRateLimitedReader(ctx, section, limiter)
				body := newProgressReader(limited, tracker, partNum)

				res, callErr := client.UploadPart(ctx, &oss.UploadPartRequest{
					Bucket:        oss.Ptr(req.Target.Bucket),
					Key:           oss.Ptr(req.Target.ObjectKey),
					UploadId:      oss.Ptr(uploadID),
					PartNumber:    partNum,
					Body:          body,
					ContentLength: oss.Ptr(length),
				})
				if callErr != nil {
					return callErr
				}
				partRes = res
				return nil
			})
			if err != nil {
				if isNoSuchUploadError(err) {
					u.cleanupCheckpointBestEffort(ctx, req.Target.FileIndexID)
					if resumed && !restarted {
						restarted = true
						needRestart = true
						break
					}
				}
				return UploadResult{}, fmt.Errorf("upload part %d/%d: %w", partNum, totalParts, err)
			}

			etag := strings.TrimSpace(oss.ToString(partRes.ETag))
			if etag == "" {
				return UploadResult{}, fmt.Errorf("upload part %d/%d returned empty ETag", partNum, totalParts)
			}

			uploadedPart := UploadedPart{
				PartNumber: partNum,
				ETag:       etag,
				Size:       length,
			}
			completedMap[partNum] = uploadedPart
			uploadedThisRun += length

			if u.checkpointStore != nil && req.Target.FileIndexID != "" {
				if err := u.checkpointStore.AppendPart(ctx, req.Target.FileIndexID, uploadedPart, u.now().Add(u.checkpointTTL)); err != nil {
					return UploadResult{}, fmt.Errorf("persist uploaded part %d/%d checkpoint: %w", partNum, totalParts, err)
				}
			}

			tracker.completePart(partNum, length)
		}

		if needRestart {
			continue
		}

		// 4. 组装全部分片并调用 CompleteMultipartUpload（原样透传 x-oss-callback 与 x-oss-callback-var）。
		ossParts := make([]oss.UploadPart, 0, len(completedMap))
		for _, p := range completedMap {
			ossParts = append(ossParts, oss.UploadPart{
				PartNumber: p.PartNumber,
				ETag:       oss.Ptr(p.ETag),
			})
		}
		sort.Slice(ossParts, func(i, j int) bool {
			return ossParts[i].PartNumber < ossParts[j].PartNumber
		})

		var (
			completeRes *oss.CompleteMultipartUploadResult
			rawBody     []byte
		)
		err = session.doWithRefresh(ctx, func(client *oss.Client) error {
			rawBody = nil

			completeReq := &oss.CompleteMultipartUploadRequest{
				Bucket:   oss.Ptr(req.Target.Bucket),
				Key:      oss.Ptr(req.Target.ObjectKey),
				UploadId: oss.Ptr(uploadID),
				CompleteMultipartUpload: &oss.CompleteMultipartUpload{
					Parts: ossParts,
				},
				Callback: oss.Ptr(encodedCallback),
			}
			if encodedCallbackVar != "" {
				completeReq.CallbackVar = oss.Ptr(encodedCallbackVar)
			}

			res, callErr := client.CompleteMultipartUpload(ctx, completeReq, captureCallbackRawBody(&rawBody))
			if callErr != nil {
				return callErr
			}
			completeRes = res
			return nil
		})
		if err != nil {
			classified := classifyCallbackOrUploadError(err, rawBody)
			// 若 OSS 明确返回 NoSuchUpload，或 Complete 已落盘但 115 回调失败/响应非法（upload_id 已被 OSS 销毁），原子清理失效断点。
			if isNoSuchUploadError(err) ||
				errors.Is(classified, ErrCallbackFailed) ||
				errors.Is(classified, ErrInvalidCallbackResponse) {
				u.cleanupCheckpointBestEffort(ctx, req.Target.FileIndexID)
			}
			return UploadResult{}, fmt.Errorf("complete multipart upload: %w", classified)
		}

		// Complete 已收到 HTTP 200，无论回调成功还是业务失败，该 upload_id 在 OSS 侧均已终结，立即清理断点。
		cbResp, cbErr := ParseCallbackResponse(rawBody)
		if cbErr != nil {
			u.cleanupCheckpointBestEffort(ctx, req.Target.FileIndexID)
			return UploadResult{}, fmt.Errorf("verify multipart callback response: %w", cbErr)
		}

		if u.checkpointStore != nil && req.Target.FileIndexID != "" {
			if delErr := u.checkpointStore.Delete(ctx, req.Target.FileIndexID); delErr != nil {
				return UploadResult{}, fmt.Errorf("cleanup completed upload checkpoint: %w", delErr)
			}
		}

		etag := oss.ToString(completeRes.ETag)
		if etag == "" && completeRes.Headers != nil {
			etag = completeRes.Headers.Get("ETag")
		}

		tracker.emitFinal()
		return UploadResult{
			FileID:        cbResp.FileID,
			PickCode:      cbResp.PickCode,
			ETag:          etag,
			Size:          fileSize,
			BytesUploaded: uploadedThisRun,
			Multipart:     true,
			PartSize:      partSize,
			TotalParts:    totalParts,
			ResumedParts:  resumedParts,
			Callback:      cbResp,
		}, nil
	}
}

func (u *OSSUploader) resolvePartSize(fileSize int64) (int64, error) {
	if u.partSizeOverride > 0 {
		if fileSize > u.partSizeOverride {
			if _, err := CalculatePartCount(fileSize, u.partSizeOverride); err != nil {
				return 0, err
			}
		}
		return u.partSizeOverride, nil
	}
	return CalculatePartSize(fileSize)
}

func (u *OSSUploader) buildOSSClient(target UploadTarget, creds STSCredentials) *oss.Client {
	cfg := oss.LoadDefaultConfig().
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			creds.AccessKeyID,
			creds.AccessKeySecret,
			creds.SecurityToken,
		)).
		WithEndpoint(strings.TrimSpace(target.Endpoint)).
		WithRegion(resolveOSSRegion(target.Endpoint, target.Region))

	if target.UsePathStyle {
		cfg = cfg.WithUsePathStyle(true)
	}
	if u.httpClient != nil {
		cfg = cfg.WithHttpClient(u.httpClient)
	}
	if u.signatureVersion != nil {
		cfg = cfg.WithSignatureVersion(*u.signatureVersion)
	}
	return oss.NewClient(cfg)
}

func (u *OSSUploader) cleanupCheckpointBestEffort(ctx context.Context, fileIndexID string) {
	if u.checkpointStore == nil || fileIndexID == "" {
		return
	}
	cleanCtx := ctx
	if cleanCtx == nil || cleanCtx.Err() != nil {
		cleanCtx = context.Background()
	}
	_ = u.checkpointStore.Delete(cleanCtx, fileIndexID)
}

func validateUploadRequest(req UploadRequest) error {
	if strings.TrimSpace(req.FilePath) == "" {
		return fmt.Errorf("%w: file path must not be empty", ErrInvalidTarget)
	}
	if strings.TrimSpace(req.Target.Bucket) == "" {
		return fmt.Errorf("%w: bucket must not be empty", ErrInvalidTarget)
	}
	if strings.TrimSpace(req.Target.ObjectKey) == "" {
		return fmt.Errorf("%w: object_key must not be empty", ErrInvalidTarget)
	}
	if strings.TrimSpace(req.Target.Endpoint) == "" {
		return fmt.Errorf("%w: endpoint must not be empty", ErrInvalidTarget)
	}
	if !req.Target.Credentials.Valid() {
		return fmt.Errorf("%w: STS access_key_id and access_key_secret must not be empty", ErrInvalidTarget)
	}
	return nil
}

// resolveOSSRegion 优先使用显式 Region，否则从标准阿里云 OSS Endpoint 推导（如 oss-cn-shenzhen.aliyuncs.com -> cn-shenzhen）。
func resolveOSSRegion(endpoint, explicitRegion string) string {
	if r := strings.TrimSpace(explicitRegion); r != "" {
		return r
	}
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return defaultFallbackRegion
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return defaultFallbackRegion
	}
	host := strings.ToLower(u.Hostname())
	if strings.HasPrefix(host, "oss-") && strings.HasSuffix(host, ".aliyuncs.com") {
		region := strings.TrimPrefix(host, "oss-")
		region = strings.TrimSuffix(region, ".aliyuncs.com")
		region = strings.TrimSuffix(region, ".dualstack")
		region = strings.TrimSuffix(region, "-internal")
		if region != "" {
			return region
		}
	}
	return defaultFallbackRegion
}

func partByteRange(partNum int32, fileSize, partSize int64) (offset, length int64) {
	offset = int64(partNum-1) * partSize
	length = fileSize - offset
	if length > partSize {
		length = partSize
	}
	return offset, length
}

// stsSession 管理单次上传生命周期内的 STS 凭证与 OSS Client 重建。
type stsSession struct {
	uploader  *OSSUploader
	target    UploadTarget
	refresher STSRefresher
	creds     STSCredentials
	client    *oss.Client
}

func (u *OSSUploader) newSTSSession(target UploadTarget, refresher STSRefresher) *stsSession {
	return &stsSession{
		uploader:  u,
		target:    target,
		refresher: refresher,
		creds:     target.Credentials,
		client:    u.buildOSSClient(target, target.Credentials),
	}
}

func (s *stsSession) needsProactiveRefresh() bool {
	if s.refresher == nil || s.creds.Expiration.IsZero() {
		return false
	}
	return !s.creds.Expiration.After(s.uploader.now().Add(s.uploader.stsRefreshAhead))
}

func (s *stsSession) refresh(ctx context.Context) error {
	if s.refresher == nil {
		return ErrSTSExpired
	}
	newCreds, err := s.refresher(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSTSRefreshFailed, err)
	}
	if !newCreds.Valid() {
		return fmt.Errorf("%w: refreshed credentials missing access key", ErrSTSRefreshFailed)
	}
	s.creds = newCreds
	s.client = s.uploader.buildOSSClient(s.target, newCreds)
	return nil
}

func (s *stsSession) doWithRefresh(ctx context.Context, fn func(client *oss.Client) error) error {
	// 临近过期时在发起请求前主动续签，避免传输大块分片中途被拒绝。
	if s.needsProactiveRefresh() {
		if err := s.refresh(ctx); err != nil {
			return err
		}
	}

	for attempt := 0; attempt <= s.uploader.maxSTSRefreshAttempts; attempt++ {
		err := fn(s.client)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isSTSCredentialError(err) {
			return err
		}
		if s.refresher == nil {
			return fmt.Errorf("%w: no STS refresher configured: %w", ErrSTSExpired, err)
		}
		if attempt == s.uploader.maxSTSRefreshAttempts {
			return fmt.Errorf("%w: exhausted %d refresh attempts: %w", ErrSTSExpired, s.uploader.maxSTSRefreshAttempts, err)
		}
		if rErr := s.refresh(ctx); rErr != nil {
			return rErr
		}
	}
	return ErrSTSExpired
}

// isSTSCredentialError 判断 OSS 返回的错误是否为 STS 临时凭证过期或失效错误。
func isSTSCredentialError(err error) bool {
	var svcErr *oss.ServiceError
	if !errors.As(err, &svcErr) {
		return false
	}
	switch svcErr.Code {
	case "SecurityTokenExpired", "InvalidAccessKeyId", "InvalidSecurityToken":
		return true
	default:
		return false
	}
}

func isNoSuchUploadError(err error) bool {
	var svcErr *oss.ServiceError
	if !errors.As(err, &svcErr) {
		return false
	}
	return svcErr.Code == "NoSuchUpload"
}

func isCallbackHTTP203Error(err error) bool {
	var svcErr *oss.ServiceError
	if !errors.As(err, &svcErr) {
		return false
	}
	return svcErr.StatusCode == http.StatusNonAuthoritativeInfo || svcErr.Code == "CallbackFailed"
}

func classifyCallbackOrUploadError(err error, rawBody []byte) error {
	if isCallbackHTTP203Error(err) {
		return fmt.Errorf("%w: %w", ErrCallbackFailed, err)
	}
	// 当 HTTP 200 返回非法 JSON 时，OSS SDK 的 unmarshalCallbackBody 会返回 ClientError(UnmarshalOutputFail)；
	// 此处结合原始回调体统一转换为 ErrInvalidCallbackResponse，确保调用方明确识别回调异常。
	var cliErr *oss.ClientError
	if errors.As(err, &cliErr) && cliErr.Code == "UnmarshalOutputFail" {
		if _, parseErr := ParseCallbackResponse(rawBody); parseErr != nil {
			return parseErr
		}
		return fmt.Errorf("%w: %w", ErrInvalidCallbackResponse, err)
	}
	return err
}

// captureCallbackRawBody 通过 OSS SDK v2 单次操作级 ResponseHandler 捕获 HTTP 200 的原始回调响应体，
// 同时将响应体完整回填供 SDK 正常消费，避免 map[string]any 解码导致大整数 file_id 精度丢失或空响应漏检。
func captureCallbackRawBody(dst *[]byte) func(*oss.Options) {
	return func(o *oss.Options) {
		o.ResponseHandlers = append(o.ResponseHandlers, func(resp *http.Response) error {
			if resp == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
				return nil
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCallbackResponseBytes+1))
			_ = resp.Body.Close()
			if err != nil {
				resp.Body = io.NopCloser(bytes.NewReader(nil))
				return fmt.Errorf("%w: read callback response body: %v", ErrInvalidCallbackResponse, err)
			}
			if int64(len(raw)) > maxCallbackResponseBytes {
				resp.Body = io.NopCloser(bytes.NewReader(nil))
				return fmt.Errorf("%w: callback response exceeds %d bytes", ErrInvalidCallbackResponse, maxCallbackResponseBytes)
			}
			*dst = append((*dst)[:0], raw...)
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			return nil
		})
	}
}

// progressTracker 维护线程安全的实时传输进度与速率估算。
type progressTracker struct {
	mu                 sync.Mutex
	fileIndexID        string
	totalBytes         int64
	totalParts         int32
	baseCompletedBytes int64
	resumedBytes       int64
	completedParts     int32
	resumed            bool
	interval           time.Duration
	now                func() time.Time
	onProgress         ProgressFunc

	startedAt   time.Time
	lastEmitAt  time.Time
	windowStart time.Time
	windowBytes int64
	lastRateBps float64
}

func newProgressTracker(
	fileIndexID string,
	totalBytes int64,
	totalParts int32,
	resumedBytes int64,
	resumed bool,
	interval time.Duration,
	now func() time.Time,
	onProgress ProgressFunc,
) *progressTracker {
	t0 := now()
	return &progressTracker{
		fileIndexID:        fileIndexID,
		totalBytes:         totalBytes,
		totalParts:         totalParts,
		baseCompletedBytes: resumedBytes,
		resumedBytes:       resumedBytes,
		resumed:            resumed,
		interval:           interval,
		now:                now,
		onProgress:         onProgress,
		startedAt:          t0,
		windowStart:        t0,
	}
}

func (p *progressTracker) setCompletedParts(n int32) {
	p.mu.Lock()
	p.completedParts = n
	p.mu.Unlock()
}

func (p *progressTracker) reportAttemptBytes(partNum int32, delta int64, attemptRead int64) {
	if p.onProgress == nil {
		return
	}
	p.mu.Lock()
	now := p.now()
	p.windowBytes += delta
	transferred := p.baseCompletedBytes + attemptRead
	if transferred > p.totalBytes {
		transferred = p.totalBytes
	}
	bps := p.computeSpeedLocked(now, transferred-p.resumedBytes)
	shouldEmit := p.interval == 0 || p.lastEmitAt.IsZero() || now.Sub(p.lastEmitAt) >= p.interval
	var snap ProgressSnapshot
	if shouldEmit {
		p.lastEmitAt = now
		snap = ProgressSnapshot{
			FileIndexID:      p.fileIndexID,
			BytesTransferred: transferred,
			TotalBytes:       p.totalBytes,
			BytesPerSecond:   bps,
			CurrentPart:      partNum,
			TotalParts:       p.totalParts,
			CompletedParts:   p.completedParts,
			Resumed:          p.resumed,
			Timestamp:        now,
		}
	}
	p.mu.Unlock()

	if shouldEmit {
		p.onProgress(snap)
	}
}

func (p *progressTracker) completePart(partNum int32, partLen int64) {
	p.mu.Lock()
	now := p.now()
	p.baseCompletedBytes += partLen
	if p.baseCompletedBytes > p.totalBytes {
		p.baseCompletedBytes = p.totalBytes
	}
	p.completedParts++
	bps := p.computeSpeedLocked(now, p.baseCompletedBytes-p.resumedBytes)
	p.lastEmitAt = now
	snap := ProgressSnapshot{
		FileIndexID:      p.fileIndexID,
		BytesTransferred: p.baseCompletedBytes,
		TotalBytes:       p.totalBytes,
		BytesPerSecond:   bps,
		CurrentPart:      partNum,
		TotalParts:       p.totalParts,
		CompletedParts:   p.completedParts,
		Resumed:          p.resumed,
		Timestamp:        now,
	}
	cb := p.onProgress
	p.mu.Unlock()

	if cb != nil {
		cb(snap)
	}
}

func (p *progressTracker) emitFinal() {
	if p.onProgress == nil {
		return
	}
	p.mu.Lock()
	now := p.now()
	bps := p.computeSpeedLocked(now, p.totalBytes-p.resumedBytes)
	snap := ProgressSnapshot{
		FileIndexID:      p.fileIndexID,
		BytesTransferred: p.totalBytes,
		TotalBytes:       p.totalBytes,
		BytesPerSecond:   bps,
		CurrentPart:      p.totalParts,
		TotalParts:       p.totalParts,
		CompletedParts:   p.totalParts,
		Resumed:          p.resumed,
		Timestamp:        now,
	}
	p.mu.Unlock()

	p.onProgress(snap)
}

func (p *progressTracker) computeSpeedLocked(now time.Time, uploadedThisRun int64) float64 {
	if uploadedThisRun < 0 {
		uploadedThisRun = 0
	}
	windowElapsed := now.Sub(p.windowStart)
	if windowElapsed >= 250*time.Millisecond {
		p.lastRateBps = float64(p.windowBytes) / windowElapsed.Seconds()
		p.windowStart = now
		p.windowBytes = 0
		return p.lastRateBps
	}
	if p.lastRateBps > 0 {
		return p.lastRateBps
	}
	totalElapsed := now.Sub(p.startedAt)
	if totalElapsed > 0 {
		return float64(uploadedThisRun) / totalElapsed.Seconds()
	}
	return 0
}

type progressReader struct {
	r           io.Reader
	tracker     *progressTracker
	partNum     int32
	attemptRead int64
}

func newProgressReader(r io.Reader, tracker *progressTracker, partNum int32) *progressReader {
	return &progressReader{
		r:       r,
		tracker: tracker,
		partNum: partNum,
	}
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	if n > 0 {
		pr.attemptRead += int64(n)
		pr.tracker.reportAttemptBytes(pr.partNum, int64(n), pr.attemptRead)
	}
	return n, err
}
