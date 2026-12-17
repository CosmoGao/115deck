package syncmod

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/transfer"
)

var errRemotePathIsFile = errors.New("remote directory segment conflicts with existing remote file")

// AccountRuntime 为同步执行器提供解耦的账号协议路由、风控守卫与认证失效回调接口。
type AccountRuntime interface {
	GetProvider(ctx context.Context, accountID string) (provider.CloudProvider, error)
	MarkAuthExpired(ctx context.Context, accountID, authType, reason string) error
	RiskGuard() *risk.Guard
}

// ExecutorConfig 配置单向增量同步执行器。
type ExecutorConfig struct {
	DB              *db.DB
	Accounts        AccountRuntime
	Scanner         *Scanner
	Uploader        *transfer.OSSUploader
	CheckpointStore transfer.CheckpointStore
	EventBus        events.Bus
	Clock           func() time.Time
	// 可选注入函数，便于单元测试断言增量跳过零哈希与区间二次校验。
	HashFileFunc  func(ctx context.Context, filePath string) (transfer.FileHashResult, error)
	HashRangeFunc func(ctx context.Context, filePath string, signCheck string) (string, error)
}

// Executor 执行单次单向增量同步批次：扫描 -> 大文件优先排队 -> 同名只增不删检查 -> 秒传/二次校验/OSS 续传。
// 注意：代码层严禁存在任何覆盖、删除或静默重命名远端文件与本地源文件的能力。
type Executor struct {
	db              *db.DB
	accounts        AccountRuntime
	scanner         *Scanner
	uploader        *transfer.OSSUploader
	checkpointStore transfer.CheckpointStore
	eventBus        events.Bus
	now             func() time.Time
	hashFile        func(ctx context.Context, filePath string) (transfer.FileHashResult, error)
	hashRange       func(ctx context.Context, filePath string, signCheck string) (string, error)
}

// NewExecutor 创建单向增量同步执行器。
func NewExecutor(cfg ExecutorConfig) *Executor {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	scanner := cfg.Scanner
	if scanner == nil {
		scanner = NewScanner(ScannerConfig{
			DB:              cfg.DB,
			CheckpointStore: cfg.CheckpointStore,
			EventBus:        cfg.EventBus,
			Clock:           clock,
		})
	}
	uploader := cfg.Uploader
	if uploader == nil {
		uploader = transfer.NewOSSUploader(
			transfer.WithCheckpointStore(cfg.CheckpointStore),
		)
	}
	hashFile := cfg.HashFileFunc
	if hashFile == nil {
		hashFile = transfer.HashFileSinglePass
	}
	hashRange := cfg.HashRangeFunc
	if hashRange == nil {
		hashRange = transfer.HashRange
	}
	return &Executor{
		db:              cfg.DB,
		accounts:        cfg.Accounts,
		scanner:         scanner,
		uploader:        uploader,
		checkpointStore: cfg.CheckpointStore,
		eventBus:        cfg.EventBus,
		now:             clock,
		hashFile:        hashFile,
		hashRange:       hashRange,
	}
}

type runStopReason struct {
	mu     sync.Mutex
	status string
	reason string
}

func (r *runStopReason) set(status, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status == "" {
		r.status = status
		r.reason = reason
	}
}

func (r *runStopReason) get() (string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status, r.reason
}

// ExecuteRun 执行指定 runID 对应的同步任务完整流程，并在结束时落库最终统计与广播状态事件。
func (e *Executor) ExecuteRun(
	ctx context.Context,
	job Job,
	run *Run,
	limiter *transfer.RateLimiter,
	externalStopStatus func() string,
) (*Run, error) {
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	stop := &runStopReason{}
	e.emitRunUpdated(job, *run)

	// 1. 只读安全扫描本地源目录并增量更新 local_file_index（严禁对源目录执行任何写/删操作）。
	scanStats, scanErr := e.scanner.Scan(runCtx, job, run.ID)
	if scanErr != nil {
		if ctx.Err() != nil {
			st := resolveExternalStop(externalStopStatus)
			return e.finalizeRun(job, run, st, "sync interrupted during scan"), nil
		}
		errText := redact.SanitizeHostPaths(scanErr.Error(), job.LocalRoot)
		out := e.finalizeRun(job, run, RunStatusFailed, errText)
		e.emitRunFailedAlert(job, *out)
		return out, scanErr
	}

	run.ScannedFiles = scanStats.ScannedFiles
	run.SkippedFiles = scanStats.SkippedUnchanged
	run.NamingBlockedCount = scanStats.NamingBlocked
	_ = e.updateRunCounters(context.Background(), run)
	e.emitRunUpdated(job, *run)

	// 2. 获取账号协议通道与全局单账号风控守卫。
	var riskGuard *risk.Guard
	if e.accounts != nil {
		riskGuard = e.accounts.RiskGuard()
	}
	if riskGuard != nil {
		if circuitErr := riskGuard.CheckCircuit(job.AccountID); circuitErr != nil {
			out := e.finalizeRun(job, run, RunStatusPausedRisk, redact.Text(circuitErr.Error()))
			return out, nil
		}
	}

	// 3. 大文件优先出队：严格按 size DESC, rel_path ASC 提取 pending 队列。
	pending, err := e.listPendingFiles(runCtx, job.ID)
	if err != nil {
		errText := redact.SanitizeHostPaths(err.Error(), job.LocalRoot)
		out := e.finalizeRun(job, run, RunStatusFailed, errText)
		e.emitRunFailedAlert(job, *out)
		return out, err
	}

	if len(pending) == 0 {
		out := e.finalizeRun(job, run, RunStatusCompleted, "")
		if out.ConflictCount > 0 || out.NamingBlockedCount > 0 {
			e.emitRunConflictAlert(job, *out)
		}
		return out, nil
	}

	cloud, err := e.accounts.GetProvider(runCtx, job.AccountID)
	if err != nil {
		errText := redact.Text(err.Error())
		out := e.finalizeRun(job, run, RunStatusFailed, errText)
		e.emitRunFailedAlert(job, *out)
		return out, err
	}

	resolver := newRemoteDirResolver(e.db, job.AccountID, cloud, riskGuard, e.now)

	concurrency := job.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}

	var (
		runMu     sync.Mutex
		processed atomic.Int64
		total     = int64(len(pending))
	)

	handleItem := func(item FileIndexItem) {
		if runCtx.Err() != nil {
			return
		}
		if riskGuard != nil {
			if circuitErr := riskGuard.CheckCircuit(job.AccountID); circuitErr != nil {
				stop.set(RunStatusPausedRisk, redact.Text(circuitErr.Error()))
				cancelRun()
				return
			}
		}

		res := e.processFile(runCtx, job, run.ID, item, cloud, riskGuard, resolver, limiter)

		runMu.Lock()
		if res.channelUsed != "" {
			run.AuthChannelUsed = res.channelUsed
		}
		run.SkippedFiles += res.skipped
		run.UploadedRapid += res.uploadedRapid
		run.UploadedOSS += res.uploadedOSS
		run.ConflictCount += res.conflicts
		run.NamingBlockedCount += res.namingBlocked
		run.FailedCount += res.failed
		run.BytesUploaded += res.bytesUploaded
		runSnapshot := *run
		runMu.Unlock()

		_ = e.updateRunCounters(context.Background(), &runSnapshot)
		e.emitRunUpdated(job, runSnapshot)

		if res.stopStatus != "" {
			stop.set(res.stopStatus, res.stopReason)
			cancelRun()
			return
		}

		cur := processed.Add(1)
		if cur < total && runCtx.Err() == nil && riskGuard != nil {
			interval := time.Duration(job.FileIntervalMS) * time.Millisecond
			jitter := time.Duration(job.JitterMS) * time.Millisecond
			if waitErr := riskGuard.WaitFileInterval(runCtx, job.AccountID, interval, jitter); waitErr != nil {
				if errors.Is(waitErr, risk.ErrCircuitOpen) {
					stop.set(RunStatusPausedRisk, redact.Text(waitErr.Error()))
					cancelRun()
				}
			}
		}
	}

	if concurrency == 1 {
		for _, item := range pending {
			if runCtx.Err() != nil {
				break
			}
			handleItem(item)
		}
	} else {
		// 使用无缓冲通道保序分发，确保即使多并发也严格遵循大文件优先出队顺序。
		queueCh := make(chan FileIndexItem)
		var wg sync.WaitGroup
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for item := range queueCh {
					handleItem(item)
				}
			}()
		}
		for _, item := range pending {
			select {
			case <-runCtx.Done():
				break
			case queueCh <- item:
			}
			if runCtx.Err() != nil {
				break
			}
		}
		close(queueCh)
		wg.Wait()
	}

	finalStatus, finalReason := stop.get()
	if finalStatus == "" {
		if ctx.Err() != nil {
			finalStatus = resolveExternalStop(externalStopStatus)
			if finalStatus == RunStatusPaused {
				finalReason = "paused by user"
			} else if finalStatus == RunStatusCancelled {
				finalReason = "cancelled by user"
			} else {
				finalReason = "interrupted by service shutdown"
			}
		} else if run.FailedCount > 0 {
			finalStatus = RunStatusFailed
			finalReason = fmt.Sprintf("%d file(s) failed during sync", run.FailedCount)
		} else {
			finalStatus = RunStatusCompleted
		}
	}

	out := e.finalizeRun(job, run, finalStatus, finalReason)
	if out.Status == RunStatusFailed {
		e.emitRunFailedAlert(job, *out)
	}
	if out.ConflictCount > 0 || out.NamingBlockedCount > 0 {
		e.emitRunConflictAlert(job, *out)
	}
	return out, nil
}

type fileProcessOutcome struct {
	channelUsed   string
	skipped       int64
	uploadedRapid int64
	uploadedOSS   int64
	conflicts     int64
	namingBlocked int64
	failed        int64
	bytesUploaded int64
	stopStatus    string
	stopReason    string
}

func (e *Executor) processFile(
	ctx context.Context,
	job Job,
	runID string,
	item FileIndexItem,
	cloud provider.CloudProvider,
	riskGuard *risk.Guard,
	resolver *remoteDirResolver,
	limiter *transfer.RateLimiter,
) fileProcessOutcome {
	var out fileProcessOutcome

	// 二次命名兼容兜底校验（防止手工写入数据库或异常路径绕过扫描）。
	if naming := CheckNaming(item.RelPath, nil); !naming.Valid {
		issueText := naming.FormattedIssue()
		_ = e.markFileNamingBlocked(context.Background(), item.ID, issueText)
		_ = e.recordAudit(context.Background(), job.AccountID, job.ID, runID, "sync", "warning", "sync.naming_blocked",
			fmt.Sprintf("上传前命名复检拦截 %q：%s", item.RelPath, issueText))
		out.namingBlocked = 1
		return out
	}

	relDir := cleanRelDir(item.RelPath)
	fileName := path.Base(strings.ReplaceAll(item.RelPath, "\\", "/"))
	fullLocalPath := filepath.Join(job.LocalRoot, filepath.FromSlash(item.RelPath))

	// 1. 按需列举并逐级创建缺失的远端父目录，同步刷新 remote_tree_cache。
	parentCID, entries, chUsed, dirErr := resolver.ensureDir(ctx, job.RemoteCID, relDir)
	if chUsed != "" {
		out.channelUsed = chUsed
	}
	if dirErr != nil {
		if errors.Is(dirErr, errRemotePathIsFile) {
			reason := fmt.Sprintf("远端父目录路径 %q 位置已存在同名文件，按只增不删原则已跳过", relDir)
			_ = e.markFileConflict(context.Background(), item.ID, reason, "", "")
			_ = e.recordAudit(context.Background(), job.AccountID, job.ID, runID, "sync", "warning", "sync.conflict",
				fmt.Sprintf("目录冲突跳过 %q：%s", item.RelPath, reason))
			e.emitIssueDetected(job.ID, runID, item.ID, item.RelPath, FileStateConflict, reason, "请手动整理 115 云端同名文件后重试")
			out.conflicts = 1
			return out
		}
		return e.handleTransferError(ctx, job, runID, item, cloud, dirErr, riskGuard, out)
	}

	// 2. 同名检查（只增不删红线）：严禁覆盖、删除或静默重命名远端已有文件。
	if remoteEntry, exists := entries[fileName]; exists {
		if remoteEntry.IsDir {
			reason := fmt.Sprintf("远端目录已存在同名文件夹 %q，按只增不删原则已跳过", fileName)
			_ = e.markFileConflict(context.Background(), item.ID, reason, remoteEntry.FileID, remoteEntry.PickCode)
			_ = e.recordAudit(context.Background(), job.AccountID, job.ID, runID, "sync", "warning", "sync.conflict",
				fmt.Sprintf("同名目录冲突 %q", item.RelPath))
			e.emitIssueDetected(job.ID, runID, item.ID, item.RelPath, FileStateConflict, reason, "请在 115 云端或本地核对同名目录后人工处理")
			out.conflicts = 1
			return out
		}

		// 计算本地 SHA-1 与远端同名文件比对。
		preSHA1, fullSHA1, hashErr := e.ensureLocalHash(ctx, job, runID, item, fullLocalPath)
		if hashErr != nil {
			return e.handleTransferError(ctx, job, runID, item, cloud, hashErr, riskGuard, out)
		}
		_ = preSHA1

		if remoteEntry.Size == item.Size && remoteEntry.SHA1 != "" && strings.EqualFold(remoteEntry.SHA1, fullSHA1) {
			// 同名且 SHA-1 一致 -> 直接标 synced 跳过上传。
			_ = e.markFileSynced(context.Background(), item.ID, remoteEntry.FileID, remoteEntry.PickCode)
			out.skipped = 1
			return out
		}

		// 同名异 SHA-1（或大小不同）-> 严格 skip_and_record，绝不覆盖！
		reason := fmt.Sprintf("远端已存在同名文件但内容不一致（本地 size=%d sha1=%s，远端 size=%d sha1=%s），按只增不删原则已跳过",
			item.Size, shortSHA1(fullSHA1), remoteEntry.Size, shortSHA1(remoteEntry.SHA1))
		_ = e.markFileConflict(context.Background(), item.ID, reason, remoteEntry.FileID, remoteEntry.PickCode)
		_ = e.recordAudit(context.Background(), job.AccountID, job.ID, runID, "sync", "warning", "sync.conflict",
			fmt.Sprintf("同名异哈希冲突跳过 %q（未覆盖远端）", item.RelPath))
		e.emitIssueDetected(job.ID, runID, item.ID, item.RelPath, FileStateConflict, reason, "请在 115 云端与本地核对文件内容后人工决定去留；115Deck 绝不会自动覆盖云端文件")
		out.conflicts = 1
		return out
	}

	// 3. 远端不存在同名项：流式计算 pre_sha1 + full_sha1 并缓存至 local_file_index。
	preSHA1, fullSHA1, hashErr := e.ensureLocalHash(ctx, job, runID, item, fullLocalPath)
	if hashErr != nil {
		return e.handleTransferError(ctx, job, runID, item, cloud, hashErr, riskGuard, out)
	}

	_ = e.markFileState(context.Background(), item.ID, FileStateUploading, "")
	e.emitProgress(TransferProgressPayload{
		JobID:       job.ID,
		RunID:       runID,
		AccountID:   job.AccountID,
		FileIndexID: item.ID,
		RelPath:     item.RelPath,
		Phase:       "init",
		TotalBytes:  item.Size,
		Timestamp:   e.now(),
	})

	// 4. 调用 T2 UploadInit（若返回 StatusNeedSignCheck 则调用 T3 HashRange 二次范围校验）。
	initReq := provider.UploadInitRequest{
		ParentCID: parentCID,
		FileName:  fileName,
		FileSize:  item.Size,
		FullSHA1:  fullSHA1,
		PreSHA1:   preSHA1,
	}
	var initRes *provider.UploadInitResult
	for attempt := 0; attempt < 3; attempt++ {
		if err := waitRiskIfDirectProvider(ctx, cloud, riskGuard, job.AccountID); err != nil {
			return e.handleTransferError(ctx, job, runID, item, cloud, err, riskGuard, out)
		}
		res, err := cloud.UploadInit(ctx, initReq)
		if err != nil {
			return e.handleTransferError(ctx, job, runID, item, cloud, err, riskGuard, out)
		}
		if res.ChannelUsed != "" {
			out.channelUsed = string(res.ChannelUsed)
		}
		initRes = res

		if res.Status != provider.StatusNeedSignCheck {
			break
		}
		// 二次区间 SHA-1 校验（严格只读读取闭区间）。
		signVal, rangeErr := e.hashRange(ctx, fullLocalPath, res.SignCheck)
		if rangeErr != nil {
			return e.handleTransferError(ctx, job, runID, item, cloud, fmt.Errorf("compute sign_check range %q: %w", res.SignCheck, rangeErr), riskGuard, out)
		}
		initReq.PickCode = res.PickCode
		initReq.SignKey = res.SignKey
		initReq.SignVal = signVal
	}

	if initRes == nil {
		return e.handleTransferError(ctx, job, runID, item, cloud, errors.New("empty upload init response"), riskGuard, out)
	}

	// 5A. 秒传命中：零字节上传！
	if initRes.Status == provider.StatusRapidHit {
		_ = e.markFileSynced(context.Background(), item.ID, initRes.FileID, initRes.PickCode)
		if e.checkpointStore != nil {
			_ = e.checkpointStore.Delete(context.Background(), item.ID)
		}
		resolver.recordRemoteEntry(context.Background(), parentCID, provider.DirEntry{
			FileID:    nonEmpty(initRes.FileID, "rapid-"+item.ID),
			ParentCID: parentCID,
			Name:      fileName,
			IsDir:     false,
			Size:      item.Size,
			SHA1:      fullSHA1,
			PickCode:  initRes.PickCode,
			UpdatedAt: e.now(),
		})
		out.uploadedRapid = 1
		e.emitProgress(TransferProgressPayload{
			JobID:            job.ID,
			RunID:            runID,
			AccountID:        job.AccountID,
			FileIndexID:      item.ID,
			RelPath:          item.RelPath,
			Phase:            "rapid_hit",
			Channel:          out.channelUsed,
			BytesTransferred: item.Size,
			TotalBytes:       item.Size,
			Timestamp:        e.now(),
		})
		return out
	}

	if initRes.Status != provider.StatusNeedOSSUpload || initRes.OSS == nil {
		return e.handleTransferError(ctx, job, runID, item, cloud, fmt.Errorf("unexpected upload init status %q", initRes.Status), riskGuard, out)
	}

	// 5B. 秒传未命中：桥接 T3 阿里云 OSS v2 分片断点续传 + T2 UploadResumeToken 换签 + 任务限速器。
	ossParams := initRes.OSS
	stsRefresher := func(rctx context.Context) (transfer.STSCredentials, error) {
		if err := waitRiskIfDirectProvider(rctx, cloud, riskGuard, job.AccountID); err != nil {
			return transfer.STSCredentials{}, err
		}
		resumeRes, err := cloud.UploadResumeToken(rctx, provider.ResumeTokenRequest{
			ParentCID:   parentCID,
			FileSize:    item.Size,
			FullSHA1:    fullSHA1,
			PickCode:    ossParams.PickCode,
			Bucket:      ossParams.Bucket,
			ObjectKey:   ossParams.ObjectKey,
			Callback:    ossParams.Callback,
			CallbackVar: ossParams.CallbackVar,
		})
		if err != nil {
			return transfer.STSCredentials{}, err
		}
		return transfer.STSCredentials{
			AccessKeyID:     resumeRes.OSS.STSAccessKeyID,
			AccessKeySecret: resumeRes.OSS.STSAccessKeySecret,
			SecurityToken:   resumeRes.OSS.STSSecurityToken,
			Expiration:      resumeRes.OSS.STSExpiration,
		}, nil
	}

	upRes, upErr := e.uploader.Upload(ctx, transfer.UploadRequest{
		FilePath: fullLocalPath,
		Target: transfer.UploadTarget{
			FileIndexID: item.ID,
			FullSHA1:    fullSHA1,
			Bucket:      ossParams.Bucket,
			ObjectKey:   ossParams.ObjectKey,
			Endpoint:    ossParams.Endpoint,
			Credentials: transfer.STSCredentials{
				AccessKeyID:     ossParams.STSAccessKeyID,
				AccessKeySecret: ossParams.STSAccessKeySecret,
				SecurityToken:   ossParams.STSSecurityToken,
				Expiration:      ossParams.STSExpiration,
			},
			Callback:    ossParams.Callback,
			CallbackVar: ossParams.CallbackVar,
		},
		STSRefresher: stsRefresher,
		RateLimiter:  limiter,
		OnProgress: func(snap transfer.ProgressSnapshot) {
			e.emitProgress(TransferProgressPayload{
				JobID:            job.ID,
				RunID:            runID,
				AccountID:        job.AccountID,
				FileIndexID:      item.ID,
				RelPath:          item.RelPath,
				Phase:            "uploading",
				Channel:          out.channelUsed,
				BytesTransferred: snap.BytesTransferred,
				TotalBytes:       snap.TotalBytes,
				BytesPerSecond:   snap.BytesPerSecond,
				CurrentPart:      snap.CurrentPart,
				TotalParts:       snap.TotalParts,
				CompletedParts:   snap.CompletedParts,
				Resumed:          snap.Resumed,
				Timestamp:        snap.Timestamp,
			})
		},
	})
	if upErr != nil {
		return e.handleTransferError(ctx, job, runID, item, cloud, upErr, riskGuard, out)
	}

	pickCode := nonEmpty(upRes.PickCode, nonEmpty(ossParams.PickCode, initRes.PickCode))
	_ = e.markFileSynced(context.Background(), item.ID, upRes.FileID, pickCode)
	resolver.recordRemoteEntry(context.Background(), parentCID, provider.DirEntry{
		FileID:    nonEmpty(upRes.FileID, "oss-"+item.ID),
		ParentCID: parentCID,
		Name:      fileName,
		IsDir:     false,
		Size:      item.Size,
		SHA1:      fullSHA1,
		PickCode:  pickCode,
		UpdatedAt: e.now(),
	})

	out.uploadedOSS = 1
	out.bytesUploaded = upRes.BytesUploaded
	e.emitProgress(TransferProgressPayload{
		JobID:            job.ID,
		RunID:            runID,
		AccountID:        job.AccountID,
		FileIndexID:      item.ID,
		RelPath:          item.RelPath,
		Phase:            "completed",
		Channel:          out.channelUsed,
		BytesTransferred: item.Size,
		TotalBytes:       item.Size,
		TotalParts:       upRes.TotalParts,
		CompletedParts:   upRes.TotalParts,
		Resumed:          upRes.ResumedParts > 0,
		Timestamp:        e.now(),
	})
	return out
}

func (e *Executor) ensureLocalHash(
	ctx context.Context,
	job Job,
	runID string,
	item FileIndexItem,
	fullLocalPath string,
) (preSHA1, fullSHA1 string, err error) {
	if item.PreSHA1 != "" && item.FullSHA1 != "" {
		return item.PreSHA1, item.FullSHA1, nil
	}
	e.emitProgress(TransferProgressPayload{
		JobID:       job.ID,
		RunID:       runID,
		AccountID:   job.AccountID,
		FileIndexID: item.ID,
		RelPath:     item.RelPath,
		Phase:       "hashing",
		TotalBytes:  item.Size,
		Timestamp:   e.now(),
	})
	res, err := e.hashFile(ctx, fullLocalPath)
	if err != nil {
		return "", "", fmt.Errorf("hash local file: %w", err)
	}
	if _, dbErr := e.db.ExecContext(context.Background(), `
		UPDATE local_file_index
		SET pre_sha1 = ?, full_sha1 = ?, updated_at = ?
		WHERE id = ?`,
		res.PreSHA1, res.FullSHA1, e.now().UTC().Format(utcTimestampLayout), item.ID,
	); dbErr != nil {
		return "", "", fmt.Errorf("cache local sha1: %w", dbErr)
	}
	return res.PreSHA1, res.FullSHA1, nil
}

func (e *Executor) handleTransferError(
	ctx context.Context,
	job Job,
	runID string,
	item FileIndexItem,
	cloud provider.CloudProvider,
	err error,
	riskGuard *risk.Guard,
	out fileProcessOutcome,
) fileProcessOutcome {
	safeMsg := redact.SanitizeHostPaths(err.Error(), job.LocalRoot)

	// 1. 风控 405/429/验证码或熔断窗口：回退当前文件为 pending（保留 upload_checkpoints），立即熔断暂停任务。
	if provider.IsRiskTrigger(err) || errors.Is(err, risk.ErrCircuitOpen) {
		_ = e.markFileState(context.Background(), item.ID, FileStatePending, "")
		if riskGuard != nil && provider.IsRiskTrigger(err) && !riskGuard.State(job.AccountID).Paused {
			trigger := risk.TriggerRateLimit
			if provider.IsCaptchaRequired(err) {
				trigger = risk.TriggerCaptcha
			}
			riskGuard.TriggerCircuit(job.AccountID, trigger, safeMsg)
		}
		_ = e.recordAudit(context.Background(), job.AccountID, job.ID, runID, "risk", "warning", "sync.paused_risk",
			fmt.Sprintf("同步任务「%s」因风控熔断暂停：%s", job.Name, safeMsg))
		out.stopStatus = RunStatusPausedRisk
		out.stopReason = safeMsg
		return out
	}

	// 2. 认证过期：回退当前文件为 pending（保留断点），准确归因失效通道（OpenAPI 或 Cookie），标记账号 auth_expired 并发射告警，暂停任务。
	if provider.IsAuthExpired(err) {
		_ = e.markFileState(context.Background(), item.ID, FileStatePending, "")
		if e.accounts != nil {
			authType := resolveAuthExpiredChannel(err, cloud, out.channelUsed)
			_ = e.accounts.MarkAuthExpired(context.Background(), job.AccountID, authType, safeMsg)
		}
		_ = e.recordAudit(context.Background(), job.AccountID, job.ID, runID, "auth", "error", "sync.paused_auth",
			fmt.Sprintf("同步任务「%s」因 115 认证过期暂停：%s", job.Name, safeMsg))
		out.stopStatus = RunStatusPaused
		out.stopReason = "115 authentication expired: " + safeMsg
		return out
	}

	// 3. 外部取消/暂停：回退当前文件为 pending（完整保留 upload_checkpoints 以便下次续传）。
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		_ = e.markFileState(context.Background(), item.ID, FileStatePending, "")
		return out
	}

	// 4. 上游命名拒绝：标 naming_blocked。
	if errors.Is(err, provider.ErrInvalidName) {
		issueText := fmt.Sprintf("115 云端拒绝该文件名（%s）；建议：请在源端修改文件名后重新同步", safeMsg)
		_ = e.markFileNamingBlocked(context.Background(), item.ID, issueText)
		_ = e.recordAudit(context.Background(), job.AccountID, job.ID, runID, "sync", "warning", "sync.naming_blocked",
			fmt.Sprintf("云端命名校验拦截 %q", item.RelPath))
		out.namingBlocked = 1
		return out
	}

	// 5. 上游同名冲突：严格 skip_and_record 标 conflict，绝不覆盖。
	if errors.Is(err, provider.ErrNameConflict) {
		reason := fmt.Sprintf("远端返回同名冲突（%s），按只增不删原则已跳过", safeMsg)
		_ = e.markFileConflict(context.Background(), item.ID, reason, "", "")
		_ = e.recordAudit(context.Background(), job.AccountID, job.ID, runID, "sync", "warning", "sync.conflict",
			fmt.Sprintf("远端同名冲突跳过 %q", item.RelPath))
		out.conflicts = 1
		return out
	}

	// 6. 单文件可恢复失败：记录 failed_count 并继续后续队列。
	_ = e.markFileState(context.Background(), item.ID, FileStateFailed, safeMsg)
	_ = e.recordAudit(context.Background(), job.AccountID, job.ID, runID, "sync", "error", "sync.file_failed",
		fmt.Sprintf("文件 %q 同步失败：%s", item.RelPath, safeMsg))
	out.failed = 1
	return out
}

func (e *Executor) listPendingFiles(ctx context.Context, jobID string) ([]FileIndexItem, error) {
	// 核心策略：严格按大文件优先（size DESC, rel_path ASC）出队。
	rows, err := e.db.QueryContext(ctx, `
		SELECT id, job_id, rel_path, size, mtime_ns, pre_sha1, full_sha1, sync_state,
		       remote_file_id, remote_pick_code, conflict_reason, naming_issue, last_error,
		       last_synced_at, updated_at
		FROM local_file_index
		WHERE job_id = ? AND sync_state = ?
		ORDER BY size DESC, rel_path ASC`,
		jobID, FileStatePending,
	)
	if err != nil {
		return nil, fmt.Errorf("query pending sync queue: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []FileIndexItem
	for rows.Next() {
		item, scanErr := scanFileIndexRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (e *Executor) markFileSynced(ctx context.Context, fileID, remoteFileID, remotePickCode string) error {
	nowStr := e.now().UTC().Format(utcTimestampLayout)
	_, err := e.db.ExecContext(ctx, `
		UPDATE local_file_index
		SET sync_state = ?, remote_file_id = ?, remote_pick_code = ?,
		    conflict_reason = '', naming_issue = '', last_error = '',
		    last_synced_at = ?, updated_at = ?
		WHERE id = ?`,
		FileStateSynced, remoteFileID, remotePickCode, nowStr, nowStr, fileID,
	)
	return err
}

func (e *Executor) markFileConflict(ctx context.Context, fileID, reason, remoteFileID, remotePickCode string) error {
	nowStr := e.now().UTC().Format(utcTimestampLayout)
	_, err := e.db.ExecContext(ctx, `
		UPDATE local_file_index
		SET sync_state = ?, conflict_reason = ?, remote_file_id = ?, remote_pick_code = ?,
		    last_error = '', updated_at = ?
		WHERE id = ?`,
		FileStateConflict, reason, remoteFileID, remotePickCode, nowStr, fileID,
	)
	return err
}

func (e *Executor) markFileNamingBlocked(ctx context.Context, fileID, issue string) error {
	nowStr := e.now().UTC().Format(utcTimestampLayout)
	_, err := e.db.ExecContext(ctx, `
		UPDATE local_file_index
		SET sync_state = ?, naming_issue = ?, last_error = '', updated_at = ?
		WHERE id = ?`,
		FileStateNamingBlocked, issue, nowStr, fileID,
	)
	return err
}

func (e *Executor) markFileState(ctx context.Context, fileID, state, lastErr string) error {
	nowStr := e.now().UTC().Format(utcTimestampLayout)
	_, err := e.db.ExecContext(ctx, `
		UPDATE local_file_index
		SET sync_state = ?, last_error = ?, updated_at = ?
		WHERE id = ?`,
		state, lastErr, nowStr, fileID,
	)
	return err
}

func (e *Executor) updateRunCounters(ctx context.Context, run *Run) error {
	_, err := e.db.ExecContext(ctx, `
		UPDATE sync_runs
		SET auth_channel_used = ?,
		    scanned_files = ?,
		    skipped_files = ?,
		    uploaded_rapid = ?,
		    uploaded_oss = ?,
		    conflict_count = ?,
		    naming_blocked_count = ?,
		    failed_count = ?,
		    bytes_uploaded = ?
		WHERE id = ?`,
		run.AuthChannelUsed,
		run.ScannedFiles,
		run.SkippedFiles,
		run.UploadedRapid,
		run.UploadedOSS,
		run.ConflictCount,
		run.NamingBlockedCount,
		run.FailedCount,
		run.BytesUploaded,
		run.ID,
	)
	return err
}

func (e *Executor) finalizeRun(job Job, run *Run, status, errMsg string) *Run {
	now := e.now()
	run.Status = status
	run.ErrorMessage = redact.SanitizeHostPaths(errMsg, job.LocalRoot)
	run.FinishedAt = &now
	finStr := now.UTC().Format(utcTimestampLayout)

	_, _ = e.db.ExecContext(context.Background(), `
		UPDATE sync_runs
		SET auth_channel_used = ?,
		    status = ?,
		    scanned_files = ?,
		    skipped_files = ?,
		    uploaded_rapid = ?,
		    uploaded_oss = ?,
		    conflict_count = ?,
		    naming_blocked_count = ?,
		    failed_count = ?,
		    bytes_uploaded = ?,
		    error_message = ?,
		    finished_at = ?
		WHERE id = ?`,
		run.AuthChannelUsed,
		run.Status,
		run.ScannedFiles,
		run.SkippedFiles,
		run.UploadedRapid,
		run.UploadedOSS,
		run.ConflictCount,
		run.NamingBlockedCount,
		run.FailedCount,
		run.BytesUploaded,
		run.ErrorMessage,
		finStr,
		run.ID,
	)
	e.emitRunUpdated(job, *run)
	return run
}

func (e *Executor) emitProgress(p TransferProgressPayload) {
	if e.eventBus == nil {
		return
	}
	e.eventBus.Publish(events.Event{
		Type:      EventTransferProgress,
		Timestamp: p.Timestamp,
		Payload:   p,
	})
}

func (e *Executor) emitRunUpdated(job Job, run Run) {
	if e.eventBus == nil {
		return
	}
	e.eventBus.Publish(events.Event{
		Type:      EventRunUpdated,
		Timestamp: e.now(),
		Payload: map[string]any{
			"account_id": job.AccountID,
			"job_id":     job.ID,
			"job_name":   job.Name,
			"run":        run,
		},
	})
}

func (e *Executor) emitIssueDetected(jobID, runID, fileID, relPath, issueType, reason, suggestion string) {
	if e.eventBus == nil {
		return
	}
	e.eventBus.Publish(events.Event{
		Type:      EventIssueDetected,
		Timestamp: e.now(),
		Payload: map[string]any{
			"job_id":     jobID,
			"run_id":     runID,
			"file_id":    fileID,
			"rel_path":   relPath,
			"issue_type": issueType,
			"reason":     reason,
			"suggestion": suggestion,
		},
	})
}

func (e *Executor) emitRunFailedAlert(job Job, run Run) {
	if e.eventBus == nil {
		return
	}
	e.eventBus.Publish(events.Event{
		Type:      notify.BusEventSyncRunFailed,
		Timestamp: e.now(),
		Payload: map[string]any{
			"account_id":    job.AccountID,
			"job_id":        job.ID,
			"job_name":      job.Name,
			"run_id":        run.ID,
			"status":        run.Status,
			"failed_count":  run.FailedCount,
			"error_message": run.ErrorMessage,
		},
	})
}

func (e *Executor) emitRunConflictAlert(job Job, run Run) {
	if e.eventBus == nil {
		return
	}
	e.eventBus.Publish(events.Event{
		Type:      notify.BusEventSyncRunConflict,
		Timestamp: e.now(),
		Payload: map[string]any{
			"account_id":           job.AccountID,
			"job_id":               job.ID,
			"job_name":             job.Name,
			"run_id":               run.ID,
			"conflict_count":       run.ConflictCount,
			"naming_blocked_count": run.NamingBlockedCount,
		},
	})
}

func (e *Executor) recordAudit(ctx context.Context, accountID, jobID, runID, category, severity, eventType, summary string) error {
	if e.db == nil {
		return nil
	}
	_, err := e.db.ExecContext(ctx, `
		INSERT INTO audit_events (id, account_id, job_id, run_id, category, severity, event_type, summary, details_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '{}', ?)`,
		uuid.NewString(),
		nullableStr(accountID),
		nullableStr(jobID),
		nullableStr(runID),
		category,
		severity,
		eventType,
		summary,
		e.now().UTC().Format(utcTimestampLayout),
	)
	return err
}

// remoteDirResolver 管理单次运行中的远端目录分页列举、按需建目录与 remote_tree_cache 同步。
type remoteDirResolver struct {
	db        *db.DB
	accountID string
	cloud     provider.CloudProvider
	riskGuard *risk.Guard
	now       func() time.Time

	mu     sync.Mutex
	listed map[string]map[string]provider.DirEntry
	locks  map[string]*sync.Mutex
}

func newRemoteDirResolver(database *db.DB, accountID string, cloud provider.CloudProvider, guard *risk.Guard, clock func() time.Time) *remoteDirResolver {
	return &remoteDirResolver{
		db:        database,
		accountID: accountID,
		cloud:     cloud,
		riskGuard: guard,
		now:       clock,
		listed:    make(map[string]map[string]provider.DirEntry),
		locks:     make(map[string]*sync.Mutex),
	}
}

func (r *remoteDirResolver) lockForCID(cid string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.locks[cid]
	if !ok {
		m = &sync.Mutex{}
		r.locks[cid] = m
	}
	return m
}

func (r *remoteDirResolver) ensureDir(ctx context.Context, rootCID, relDir string) (string, map[string]provider.DirEntry, string, error) {
	curCID := strings.TrimSpace(rootCID)
	if curCID == "" {
		curCID = "0"
	}
	var lastChannel string

	if relDir != "" {
		for _, seg := range strings.Split(relDir, "/") {
			if seg == "" || seg == "." {
				continue
			}
			entries, ch, err := r.listCID(ctx, curCID, false)
			if ch != "" {
				lastChannel = ch
			}
			if err != nil {
				return "", nil, lastChannel, err
			}

			if existing, ok := entries[seg]; ok {
				if !existing.IsDir {
					return "", nil, lastChannel, errRemotePathIsFile
				}
				curCID = existing.FileID
				continue
			}

			// 持该父目录锁串行按需建目录，避免并发工作协程重复创建同一子目录。
			cidMu := r.lockForCID(curCID)
			cidMu.Lock()
			entries2, ch2, err2 := r.listCIDLocked(ctx, curCID, false)
			if ch2 != "" {
				lastChannel = ch2
			}
			if err2 != nil {
				cidMu.Unlock()
				return "", nil, lastChannel, err2
			}
			if existing, ok := entries2[seg]; ok {
				cidMu.Unlock()
				if !existing.IsDir {
					return "", nil, lastChannel, errRemotePathIsFile
				}
				curCID = existing.FileID
				continue
			}

			if err := waitRiskIfDirectProvider(ctx, r.cloud, r.riskGuard, r.accountID); err != nil {
				cidMu.Unlock()
				return "", nil, lastChannel, err
			}
			mkRes, mkErr := r.cloud.Mkdir(ctx, curCID, seg)
			if mkErr != nil {
				// 若并发或远端已存在同名目录，刷新父目录列表再次定位。
				if errors.Is(mkErr, provider.ErrNameConflict) {
					fresh, ch3, fErr := r.listCIDLocked(ctx, curCID, true)
					cidMu.Unlock()
					if ch3 != "" {
						lastChannel = ch3
					}
					if fErr != nil {
						return "", nil, lastChannel, fErr
					}
					if existing, ok := fresh[seg]; ok {
						if !existing.IsDir {
							return "", nil, lastChannel, errRemotePathIsFile
						}
						curCID = existing.FileID
						continue
					}
				} else {
					cidMu.Unlock()
				}
				return "", nil, lastChannel, mkErr
			}

			if mkRes.ChannelUsed != "" {
				lastChannel = string(mkRes.ChannelUsed)
			}
			newDir := provider.DirEntry{
				FileID:    mkRes.CID,
				ParentCID: curCID,
				Name:      seg,
				IsDir:     true,
				UpdatedAt: r.now(),
			}
			r.putInMemoryEntry(curCID, newDir)
			r.upsertRemoteTreeCache(context.Background(), newDir)
			cidMu.Unlock()
			curCID = mkRes.CID
		}
	}

	entries, ch, err := r.listCID(ctx, curCID, false)
	if ch != "" {
		lastChannel = ch
	}
	if err != nil {
		return "", nil, lastChannel, err
	}
	return curCID, entries, lastChannel, nil
}

func (r *remoteDirResolver) listCID(ctx context.Context, cid string, force bool) (map[string]provider.DirEntry, string, error) {
	if !force {
		r.mu.Lock()
		if cached, ok := r.listed[cid]; ok {
			copyMap := cloneEntriesMap(cached)
			r.mu.Unlock()
			return copyMap, "", nil
		}
		r.mu.Unlock()
	}

	cidMu := r.lockForCID(cid)
	cidMu.Lock()
	defer cidMu.Unlock()
	return r.listCIDLocked(ctx, cid, force)
}

func (r *remoteDirResolver) listCIDLocked(ctx context.Context, cid string, force bool) (map[string]provider.DirEntry, string, error) {
	if !force {
		r.mu.Lock()
		if cached, ok := r.listed[cid]; ok {
			copyMap := cloneEntriesMap(cached)
			r.mu.Unlock()
			return copyMap, "", nil
		}
		r.mu.Unlock()
	}

	const pageLimit int64 = 200
	var (
		offset      int64
		allEntries  []provider.DirEntry
		byName      = make(map[string]provider.DirEntry)
		lastChannel string
	)
	for {
		if err := waitRiskIfDirectProvider(ctx, r.cloud, r.riskGuard, r.accountID); err != nil {
			return nil, lastChannel, err
		}
		page, err := r.cloud.ListDir(ctx, cid, offset, pageLimit)
		if err != nil {
			return nil, lastChannel, err
		}
		if page.ChannelUsed != "" {
			lastChannel = string(page.ChannelUsed)
		}
		for _, entry := range page.Entries {
			if entry.ParentCID == "" {
				entry.ParentCID = cid
			}
			allEntries = append(allEntries, entry)
			byName[entry.Name] = entry
		}
		if !page.HasMore || len(page.Entries) == 0 {
			break
		}
		offset += int64(len(page.Entries))
	}

	r.syncRemoteTreeCacheDir(context.Background(), cid, allEntries)

	r.mu.Lock()
	r.listed[cid] = byName
	copyMap := cloneEntriesMap(byName)
	r.mu.Unlock()
	return copyMap, lastChannel, nil
}

func (r *remoteDirResolver) recordRemoteEntry(ctx context.Context, parentCID string, entry provider.DirEntry) {
	r.putInMemoryEntry(parentCID, entry)
	r.upsertRemoteTreeCache(ctx, entry)
}

func (r *remoteDirResolver) putInMemoryEntry(parentCID string, entry provider.DirEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.listed[parentCID]
	if !ok {
		m = make(map[string]provider.DirEntry)
		r.listed[parentCID] = m
	}
	m[entry.Name] = entry
}

func (r *remoteDirResolver) upsertRemoteTreeCache(ctx context.Context, entry provider.DirEntry) {
	if r.db == nil || strings.TrimSpace(entry.FileID) == "" {
		return
	}
	isDirInt := 0
	if entry.IsDir {
		isDirInt = 1
	}
	var remUpdated any
	if !entry.UpdatedAt.IsZero() {
		remUpdated = entry.UpdatedAt.UTC().Format(utcTimestampLayout)
	}
	_, _ = r.db.ExecContext(ctx, `
		INSERT INTO remote_tree_cache (
			id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, file_id) DO UPDATE SET
			parent_cid = excluded.parent_cid,
			name = excluded.name,
			is_dir = excluded.is_dir,
			size = excluded.size,
			sha1 = excluded.sha1,
			pick_code = excluded.pick_code,
			remote_updated_at = excluded.remote_updated_at,
			cached_at = excluded.cached_at`,
		uuid.NewString(), r.accountID, entry.FileID, entry.ParentCID, entry.Name,
		isDirInt, entry.Size, strings.ToUpper(strings.TrimSpace(entry.SHA1)),
		entry.PickCode, remUpdated, r.now().UTC().Format(utcTimestampLayout),
	)
}

func (r *remoteDirResolver) syncRemoteTreeCacheDir(ctx context.Context, parentCID string, entries []provider.DirEntry) {
	if r.db == nil {
		return
	}
	// 先刷新本次分页列举拿到的全部最新节点，再清理该父目录下已不存在的旧缓存。
	keep := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry.FileID != "" {
			keep[entry.FileID] = struct{}{}
			r.upsertRemoteTreeCache(ctx, entry)
		}
	}

	rows, err := r.db.QueryContext(ctx, `SELECT file_id FROM remote_tree_cache WHERE account_id = ? AND parent_cid = ?`, r.accountID, parentCID)
	if err != nil {
		return
	}
	var stale []string
	for rows.Next() {
		var fid string
		if err := rows.Scan(&fid); err == nil {
			if _, ok := keep[fid]; !ok {
				stale = append(stale, fid)
			}
		}
	}
	_ = rows.Close()
	for _, fid := range stale {
		_, _ = r.db.ExecContext(ctx, `DELETE FROM remote_tree_cache WHERE account_id = ? AND file_id = ?`, r.accountID, fid)
	}
}

func cloneEntriesMap(src map[string]provider.DirEntry) map[string]provider.DirEntry {
	out := make(map[string]provider.DirEntry, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func waitRiskIfDirectProvider(ctx context.Context, cloud provider.CloudProvider, guard *risk.Guard, accountID string) error {
	if guard == nil {
		return nil
	}
	// provider.Router 内部已执行 WaitRequest，避免重复消耗同一账号的令牌桶配额。
	if _, isRouter := cloud.(*provider.Router); isRouter {
		return nil
	}
	return guard.WaitRequest(ctx, accountID)
}

func resolveAuthExpiredChannel(err error, cloud provider.CloudProvider, channelUsed string) string {
	var apiErr *provider.APIError
	if errors.As(err, &apiErr) && apiErr.Channel != "" {
		return string(apiErr.Channel)
	}
	if router, ok := cloud.(*provider.Router); ok && router != nil {
		if ch := router.LastChannel(); ch != "" {
			return string(ch)
		}
		if ch := router.ActiveChannel(); ch != "" {
			return string(ch)
		}
	}
	if strings.TrimSpace(channelUsed) != "" {
		return strings.TrimSpace(channelUsed)
	}
	if cloud != nil {
		if ch := cloud.Capabilities().Channel; ch != "" {
			return string(ch)
		}
	}
	return auth.AuthTypeOpenAPI
}

func resolveExternalStop(fn func() string) string {
	if fn != nil {
		if st := fn(); st != "" {
			return st
		}
	}
	return RunStatusInterrupted
}

func shortSHA1(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12] + "..."
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
