package download

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"path"
	"sort"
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

const (
	stopKindNone int32 = iota
	stopKindPause
	stopKindCancel
	stopKindShutdown
	stopKindRisk
	stopKindAuth
)

type activeTaskHandle struct {
	taskID      string
	accountID   string
	cancel      context.CancelFunc
	stopKind    atomic.Int32
	rateLimiter *transfer.RateLimiter
	done        chan struct{}
	cancelErr   error // 仅由收尾协程写入，调用方在 done 关闭后读取。

	reasonMu   sync.Mutex
	stopReason string
}

func (h *activeTaskHandle) triggerStop(kind int32, reason string) bool {
	if !h.stopKind.CompareAndSwap(stopKindNone, kind) {
		return false
	}
	if strings.TrimSpace(reason) != "" {
		h.reasonMu.Lock()
		h.stopReason = reason
		h.reasonMu.Unlock()
	}
	h.cancel()
	return true
}

func (h *activeTaskHandle) reason() string {
	h.reasonMu.Lock()
	defer h.reasonMu.Unlock()
	return h.stopReason
}

type plannedDownloadItem struct {
	RemoteFileID   string
	RemotePickCode string
	RemotePath     string
	FileName       string
	RelPath        string
	ExpectedSize   int64
	ExpectedSHA1   string
	PartRelPath    string
	FinalRelPath   string
}

// Service 实现 115Deck v0.3 带 SHA-1 校验的断点续传批量补全下载任务调度服务：
//   - 独立 /downloads 物理隔离守卫（创建与落盘多点强校验）；
//   - 支持 file / dir / compare_remote_only 三种任务来源；
//   - 低风控调度（默认并发=1、大文件优先、文件间隔+抖动、共享下行限速、熔断转 paused_risk）；
//   - 服务重启自愈保留 .115deck.part 断点、优雅排空停机、SSE 节流进度与脱敏通知。
type Service struct {
	db             *db.DB
	accounts       AccountRuntime
	eventBus       events.Bus
	pathGuard      *PathGuard
	downloader     *Downloader
	downloadDir    string
	dataDir        string
	cacheFreshness time.Duration
	now            func() time.Time
	sleep          func(ctx context.Context, d time.Duration) error

	taskOps     keyedLocks // 同一任务的暂停、恢复、取消和删除互斥。
	mu          sync.Mutex
	activeTasks map[string]*activeTaskHandle
}

// NewService 创建批量校验补全下载服务。
func NewService(cfg ServiceConfig) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}
	cacheFreshness := cfg.CacheFreshness
	if cacheFreshness <= 0 {
		cacheFreshness = defaultCacheFreshness
	}

	pg := NewPathGuard(PathGuardConfig{
		DownloadDir:    cfg.DownloadDir,
		DataDir:        cfg.DataDir,
		DB:             cfg.DB,
		CheckMountFunc: cfg.CheckMountFunc,
		ExtraForbidden: cfg.ExtraForbidden,
	})
	dl := NewDownloader(DownloaderConfig{
		PathGuard:        pg,
		HTTPClient:       cfg.HTTPClient,
		Clock:            clock,
		ProgressInterval: cfg.ProgressInterval,
		ProgressBytes:    cfg.ProgressBytes,
		MaxURLRefreshes:  cfg.MaxURLRefreshes,
	})

	return &Service{
		db:             cfg.DB,
		accounts:       cfg.Accounts,
		eventBus:       cfg.EventBus,
		pathGuard:      pg,
		downloader:     dl,
		downloadDir:    strings.TrimSpace(cfg.DownloadDir),
		dataDir:        strings.TrimSpace(cfg.DataDir),
		cacheFreshness: cacheFreshness,
		now:            clock,
		sleep:          sleepFn,
		activeTasks:    make(map[string]*activeTaskHandle),
	}
}

// PathGuard 返回底层独立下载卷物理路径隔离守卫。
func (s *Service) PathGuard() *PathGuard {
	return s.pathGuard
}

// InspectStorage 返回独立 /downloads 卷的启用状态、挂载态与物理隔离诊断。
func (s *Service) InspectStorage(ctx context.Context) StorageStatus {
	return s.pathGuard.InspectStorage(ctx)
}

// Start 执行服务启动自愈：将上次进程意外退出残留的 running 任务置为 interrupted，
// 将残留 downloading / verifying 项复位为 pending（完整保留 .115deck.part 与已下载偏移量供 Resume 续传）。
func (s *Service) Start(ctx context.Context) (*RecoverySummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	summary := &RecoverySummary{}
	if s.db == nil {
		return summary, nil
	}
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		itemRes, txErr := conn.ExecContext(ctx, `
			UPDATE download_items
			SET status = ?, updated_at = ?
			WHERE status IN (?, ?)`,
			ItemStatusPending, nowStr, ItemStatusDownloading, ItemStatusVerifying,
		)
		if txErr != nil {
			return fmt.Errorf("recover residual download_items: %w", txErr)
		}
		if n, _ := itemRes.RowsAffected(); n > 0 {
			summary.ResetItems = n
		}

		taskRes, txErr := conn.ExecContext(ctx, `
			UPDATE download_tasks
			SET status = ?, updated_at = ?
			WHERE status = ?`,
			TaskStatusInterrupted, nowStr, TaskStatusRunning,
		)
		if txErr != nil {
			return fmt.Errorf("recover residual download_tasks: %w", txErr)
		}
		if n, _ := taskRes.RowsAffected(); n > 0 {
			summary.RecoveredTasks = n
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return summary, nil
}

// Stop 优雅排空所有运行中的补全下载任务，保留磁盘 .115deck.part 断点并将未完成任务置为 interrupted。
func (s *Service) Stop(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	handles := make([]*activeTaskHandle, 0, len(s.activeTasks))
	for _, h := range s.activeTasks {
		handles = append(handles, h)
	}
	s.mu.Unlock()

	for _, h := range handles {
		h.triggerStop(stopKindShutdown, "server shutting down")
	}
	for _, h := range handles {
		select {
		case <-h.done:
		case <-ctx.Done():
			return
		}
	}
}

// Summary 返回补全下载汇总指标与独立下载卷隔离诊断状态。
func (s *Service) Summary(ctx context.Context, accountID string) (*Summary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sum := &Summary{
		Storage: s.InspectStorage(ctx),
	}
	if s.db == nil {
		return sum, nil
	}

	where := ""
	var args []any
	if acc := strings.TrimSpace(accountID); acc != "" {
		where = " WHERE account_id = ?"
		args = append(args, acc)
	}

	row := s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status IN ('paused', 'paused_risk', 'interrupted') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status IN ('completed', 'completed_with_issues') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(total_files), 0),
			COALESCE(SUM(completed_files), 0),
			COALESCE(SUM(skipped_files), 0),
			COALESCE(SUM(conflict_files), 0),
			COALESCE(SUM(failed_files), 0),
			COALESCE(SUM(total_bytes), 0),
			COALESCE(SUM(downloaded_bytes), 0)
		FROM download_tasks`+where, args...)
	if err := row.Scan(
		&sum.TotalTasks,
		&sum.ActiveTasks,
		&sum.PendingTasks,
		&sum.PausedTasks,
		&sum.CompletedTasks,
		&sum.FailedTasks,
		&sum.TotalFiles,
		&sum.CompletedFiles,
		&sum.SkippedFiles,
		&sum.ConflictFiles,
		&sum.FailedFiles,
		&sum.TotalBytes,
		&sum.DownloadedBytes,
	); err != nil {
		return nil, fmt.Errorf("query download summary: %w", err)
	}
	return sum, nil
}

// CreateTask 创建并自动启动补全下载任务（支持 file / dir / compare_remote_only）。
// 创建前强制执行 PathGuard 物理隔离与挂载可写检查，任何违例立即拒绝且零写入。
func (s *Service) CreateTask(ctx context.Context, in CreateTaskInput) (*Task, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}
	if s.accounts == nil {
		return nil, fmt.Errorf("%w: account runtime is not configured", ErrInvalidInput)
	}

	// 1. 强制独立下载卷配置、可写与物理隔离前置校验。
	base, err := s.pathGuard.ValidateBase(ctx)
	if err != nil {
		return nil, err
	}
	destSubdir, err := ValidateDestSubdir(in.DestSubdir)
	if err != nil {
		return nil, err
	}

	// 2. 校验来源类型与策略参数。
	sourceType := strings.ToLower(strings.TrimSpace(in.SourceType))
	switch sourceType {
	case SourceTypeFile, SourceTypeDir, SourceTypeCompareRemoteOnly:
	default:
		return nil, fmt.Errorf("%w: source_type must be 'file', 'dir', or 'compare_remote_only'", ErrInvalidInput)
	}

	conflictPolicy := strings.ToLower(strings.TrimSpace(in.ConflictPolicy))
	if conflictPolicy == "" {
		conflictPolicy = ConflictPolicySkipAndRecord
	}
	if conflictPolicy != ConflictPolicySkipAndRecord && conflictPolicy != ConflictPolicyRenameWithSuffix {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedConflictPolicy, conflictPolicy)
	}

	concurrency := in.Concurrency
	if concurrency == 0 {
		concurrency = DefaultConcurrency
	}
	if concurrency < MinConcurrency || concurrency > MaxConcurrency {
		return nil, fmt.Errorf("%w: concurrency must be between %d and %d", ErrInvalidInput, MinConcurrency, MaxConcurrency)
	}

	fileIntervalMS := DefaultFileIntervalMS
	if in.FileIntervalMS != nil {
		fileIntervalMS = *in.FileIntervalMS
	}
	if fileIntervalMS < 0 {
		return nil, fmt.Errorf("%w: file_interval_ms must be >= 0", ErrInvalidInput)
	}

	jitterMS := DefaultJitterMS
	if in.JitterMS != nil {
		jitterMS = *in.JitterMS
	}
	if jitterMS < 0 {
		return nil, fmt.Errorf("%w: jitter_ms must be >= 0", ErrInvalidInput)
	}

	if in.RateLimitKBps < 0 {
		return nil, fmt.Errorf("%w: rate_limit_kbps must be >= 0", ErrInvalidInput)
	}

	// 3. 按来源展开待下载文件清单。
	var (
		accountID         = strings.TrimSpace(in.AccountID)
		remoteCID         = strings.TrimSpace(in.RemoteCID)
		remotePathDisplay = strings.TrimSpace(in.RemotePathDisplay)
		compareRunID      = strings.TrimSpace(in.CompareRunID)
		taskName          = strings.TrimSpace(in.Name)
		plannedItems      []plannedDownloadItem
	)

	switch sourceType {
	case SourceTypeFile:
		if accountID == "" {
			return nil, fmt.Errorf("%w: account_id is required", ErrInvalidInput)
		}
		if err := s.checkAccountUpstreamReady(ctx, accountID); err != nil {
			return nil, err
		}
		pickCode := strings.TrimSpace(in.PickCode)
		if pickCode == "" {
			return nil, fmt.Errorf("%w: pick_code is required for file download", ErrInvalidInput)
		}
		fileName, nameErr := ValidateSingleFileName(in.FileName)
		if nameErr != nil {
			return nil, nameErr
		}
		if in.ExpectedSize < 0 {
			return nil, fmt.Errorf("%w: expected_size must be >= 0", ErrInvalidInput)
		}
		expectedSHA1, shaErr := normalizeOptionalSHA1(in.ExpectedSHA1)
		if shaErr != nil {
			return nil, shaErr
		}
		if remoteCID == "" {
			remoteCID = "0"
		}
		remotePath := strings.TrimSpace(in.RemotePath)
		if remotePath == "" {
			remotePath = fileName
		}
		if remotePathDisplay == "" {
			remotePathDisplay = "/" + strings.TrimPrefix(remotePath, "/")
		}
		if taskName == "" {
			taskName = "单文件补全下载"
		}
		plannedItems = []plannedDownloadItem{{
			RemoteFileID:   strings.TrimSpace(in.FileID),
			RemotePickCode: pickCode,
			RemotePath:     remotePath,
			FileName:       fileName,
			RelPath:        fileName,
			ExpectedSize:   in.ExpectedSize,
			ExpectedSHA1:   expectedSHA1,
		}}

	case SourceTypeDir:
		if accountID == "" {
			return nil, fmt.Errorf("%w: account_id is required", ErrInvalidInput)
		}
		if err := s.checkAccountUpstreamReady(ctx, accountID); err != nil {
			return nil, err
		}
		if remoteCID == "" {
			return nil, fmt.Errorf("%w: remote_cid is required for dir download", ErrInvalidInput)
		}
		if remotePathDisplay == "" {
			remotePathDisplay = "/"
		}
		useCache := true
		if in.UseCache != nil {
			useCache = *in.UseCache
		}
		items, expandErr := s.expandRemoteDir(ctx, accountID, remoteCID, useCache)
		if expandErr != nil {
			return nil, expandErr
		}
		if len(items) == 0 {
			return nil, fmt.Errorf("%w: remote directory contains no downloadable files", ErrInvalidInput)
		}
		if taskName == "" {
			taskName = "云端目录补全下载"
		}
		plannedItems = items

	case SourceTypeCompareRemoteOnly:
		if compareRunID == "" {
			return nil, fmt.Errorf("%w: compare_run_id is required for compare_remote_only download", ErrInvalidInput)
		}
		cmpAccount, cmpCID, cmpDisplay, items, cmpErr := s.loadCompareRemoteOnlyItems(ctx, compareRunID, accountID, in.ItemIDs)
		if cmpErr != nil {
			return nil, cmpErr
		}
		accountID = cmpAccount
		if err := s.checkAccountUpstreamReady(ctx, accountID); err != nil {
			return nil, err
		}
		if remoteCID == "" {
			remoteCID = cmpCID
		}
		if remotePathDisplay == "" {
			remotePathDisplay = cmpDisplay
		}
		if taskName == "" {
			taskName = fmt.Sprintf("比对补全下载 (%d 项)", len(items))
		}
		plannedItems = items
	}

	// 4. 逐项执行 PathGuard 物理隔离与相对路径规范化校验（含去重），任何单条非法即拒绝整批任务且零写入。
	seenRel := make(map[string]struct{}, len(plannedItems))
	validatedItems := make([]plannedDownloadItem, 0, len(plannedItems))
	var totalBytes int64
	for _, it := range plannedItems {
		resolved, resErr := resolveDestination(ctx, s.pathGuard, destSubdir, it.RelPath)
		if resErr != nil {
			return nil, resErr
		}
		normRel, err := ValidateRelPath(it.RelPath)
		if err != nil {
			return nil, err
		}
		if _, dup := seenRel[resolved.FinalAbsPath]; dup {
			continue
		}
		seenRel[resolved.FinalAbsPath] = struct{}{}
		it.RelPath = normRel
		if it.FileName == "" {
			it.FileName = path.Base(normRel)
		}
		it.PartRelPath = resolved.PartRelPath
		it.FinalRelPath = resolved.FinalRelPath
		if it.ExpectedSize < 0 {
			it.ExpectedSize = 0
		}
		totalBytes += it.ExpectedSize
		validatedItems = append(validatedItems, it)
	}
	if len(validatedItems) == 0 {
		return nil, fmt.Errorf("%w: no valid downloadable items", ErrInvalidInput)
	}

	// 5. 原子落库 download_tasks 与 download_items，并自动启动后台调度协程。
	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)
	taskID := uuid.NewString()

	runCtx, cancel := context.WithCancel(context.Background())
	handle := &activeTaskHandle{
		taskID:      taskID,
		accountID:   accountID,
		cancel:      cancel,
		rateLimiter: transfer.NewRateLimiter(int64(in.RateLimitKBps)),
		done:        make(chan struct{}),
	}

	s.mu.Lock()
	s.activeTasks[taskID] = handle
	s.mu.Unlock()

	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, txErr := conn.ExecContext(ctx, `
			INSERT INTO download_tasks (
				id, account_id, name, source_type, remote_cid, remote_path_display,
				compare_run_id, dest_subdir, conflict_policy, concurrency,
				file_interval_ms, jitter_ms, rate_limit_kbps, status,
				total_files, completed_files, skipped_files, conflict_files, failed_files,
				total_bytes, downloaded_bytes, channel_used, error_message,
				created_at, started_at, finished_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, 0, ?, 0, '', '', ?, ?, NULL, ?)`,
			taskID, accountID, taskName, sourceType, remoteCID, remotePathDisplay,
			nullableStr(compareRunID), destSubdir, conflictPolicy, concurrency,
			fileIntervalMS, jitterMS, in.RateLimitKBps, TaskStatusRunning,
			int64(len(validatedItems)), totalBytes,
			nowStr, nowStr, nowStr,
		); txErr != nil {
			return fmt.Errorf("insert download_tasks: %w", txErr)
		}

		stmt, prepErr := conn.PrepareContext(ctx, `
			INSERT INTO download_items (
				id, task_id, account_id, remote_file_id, remote_pick_code, remote_path,
				file_name, rel_path, expected_size, expected_sha1, downloaded_bytes,
				verified_sha1, part_rel_path, final_rel_path, etag, status,
				attempts, conflict_reason, last_error, created_at, updated_at, completed_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, '', ?, ?, '', ?, 0, '', '', ?, ?, NULL)`)
		if prepErr != nil {
			return fmt.Errorf("prepare insert download_items: %w", prepErr)
		}
		defer func() { _ = stmt.Close() }()

		for _, it := range validatedItems {
			if _, execErr := stmt.ExecContext(ctx,
				uuid.NewString(), taskID, accountID, it.RemoteFileID, it.RemotePickCode, it.RemotePath,
				it.FileName, it.RelPath, it.ExpectedSize, it.ExpectedSHA1,
				it.PartRelPath, it.FinalRelPath, ItemStatusPending, nowStr, nowStr,
			); execErr != nil {
				return fmt.Errorf("insert download_item %q: %w", it.RelPath, execErr)
			}
		}
		return separateSharedParts(ctx, conn, base, taskID)
	})
	if err != nil {
		s.removeHandle(taskID)
		cancel()
		close(handle.done)
		return nil, err
	}

	created, err := s.GetTask(ctx, taskID)
	if err != nil {
		s.removeHandle(taskID)
		cancel()
		close(handle.done)
		return nil, err
	}

	s.emitTaskUpdated(*created)
	go s.runTask(runCtx, handle, *created)
	return created, nil
}

// ListTasks 按账号、状态与 limit/offset 分页查询补全下载任务。
func (s *Service) ListTasks(ctx context.Context, filter ListTasksFilter) ([]Task, int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return []Task{}, 0, nil
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = defaultListPageSize
	}
	if limit > maxListPageSize {
		limit = maxListPageSize
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	var clauses []string
	var args []any
	if acc := strings.TrimSpace(filter.AccountID); acc != "" {
		clauses = append(clauses, "account_id = ?")
		args = append(args, acc)
	}
	if st := strings.TrimSpace(filter.Status); st != "" {
		if !isValidTaskStatus(st) {
			return nil, 0, fmt.Errorf("%w: invalid task status %q", ErrInvalidInput, st)
		}
		clauses = append(clauses, "status = ?")
		args = append(args, st)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM download_tasks`+whereSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count download_tasks: %w", err)
	}

	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, name, source_type, remote_cid, remote_path_display,
		       COALESCE(compare_run_id, ''), dest_subdir, conflict_policy, concurrency,
		       file_interval_ms, jitter_ms, rate_limit_kbps, status,
		       total_files, completed_files, skipped_files, conflict_files, failed_files,
		       total_bytes, downloaded_bytes, channel_used, error_message,
		       created_at, started_at, finished_at, updated_at
		FROM download_tasks`+whereSQL+`
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list download_tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]Task, 0)
	for rows.Next() {
		t, scanErr := scanTaskRow(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		s.decorateTask(&t)
		items = append(items, t)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// GetTask 返回单个补全下载任务详情。
func (s *Service) GetTask(ctx context.Context, taskID string) (*Task, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(taskID)
	if id == "" {
		return nil, ErrTaskNotFound
	}
	if s.db == nil {
		return nil, ErrTaskNotFound
	}

	row := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, name, source_type, remote_cid, remote_path_display,
		       COALESCE(compare_run_id, ''), dest_subdir, conflict_policy, concurrency,
		       file_interval_ms, jitter_ms, rate_limit_kbps, status,
		       total_files, completed_files, skipped_files, conflict_files, failed_files,
		       total_bytes, downloaded_bytes, channel_used, error_message,
		       created_at, started_at, finished_at, updated_at
		FROM download_tasks
		WHERE id = ?`, id)
	t, err := scanTaskRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrTaskNotFound
		}
		return nil, fmt.Errorf("get download_task %s: %w", id, err)
	}
	s.decorateTask(&t)
	return &t, nil
}

// ListItems 分页并按状态、关键词查询单任务下的文件断点下载与 SHA-1 校验明细。
func (s *Service) ListItems(ctx context.Context, taskID string, filter ListItemsFilter) (*ItemsPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(taskID)
	if id == "" {
		return nil, ErrTaskNotFound
	}
	if _, err := s.GetTask(ctx, id); err != nil {
		return nil, err
	}

	status := strings.TrimSpace(filter.Status)
	if status != "" && !isValidItemStatus(status) {
		return nil, fmt.Errorf("%w: invalid item status %q", ErrInvalidInput, status)
	}

	page := filter.Page
	if page <= 0 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = defaultListPageSize
	}
	if pageSize > maxListPageSize {
		pageSize = maxListPageSize
	}

	clauses := []string{"task_id = ?"}
	args := []any{id}
	if status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if search := strings.TrimSpace(filter.Search); search != "" {
		clauses = append(clauses, "(INSTR(LOWER(rel_path), LOWER(?)) > 0 OR INSTR(LOWER(file_name), LOWER(?)) > 0)")
		args = append(args, search, search)
	}

	whereSQL := " WHERE " + strings.Join(clauses, " AND ")
	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM download_items`+whereSQL, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count download_items: %w", err)
	}

	offset := (page - 1) * pageSize
	queryArgs := append(append([]any(nil), args...), pageSize, offset)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, task_id, account_id, remote_file_id, remote_pick_code, remote_path,
		       file_name, rel_path, expected_size, expected_sha1, downloaded_bytes,
		       verified_sha1, part_rel_path, final_rel_path, etag, status,
		       attempts, conflict_reason, last_error, created_at, updated_at, completed_at
		FROM download_items`+whereSQL+`
		ORDER BY expected_size DESC, rel_path ASC
		LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("list download_items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]Item, 0)
	for rows.Next() {
		it, scanErr := scanItemRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &ItemsPage{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}, nil
}

// PauseTask 暂停正在运行中的补全下载任务（保留已写入的 .115deck.part 断点供后续 Resume 续传）。
func (s *Service) PauseTask(ctx context.Context, taskID string) (*Task, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := s.taskOps.acquire(ctx, strings.TrimSpace(taskID))
	if err != nil {
		return nil, err
	}
	defer unlock()

	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}

	handle := s.getHandle(task.ID)
	if handle != nil {
		handle.triggerStop(stopKindPause, "paused by user")
		select {
		case <-handle.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return s.GetTask(ctx, task.ID)
	}

	if task.Status != TaskStatusPending && task.Status != TaskStatusRunning {
		return nil, fmt.Errorf("%w: task status is %q", ErrTaskNotRunning, task.Status)
	}

	nowStr := s.now().UTC().Format(utcTimestampLayout)
	if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, txErr := conn.ExecContext(ctx, `
			UPDATE download_items
			SET status = ?, updated_at = ?
			WHERE task_id = ? AND status IN (?, ?, ?)`,
			ItemStatusPaused, nowStr, task.ID, ItemStatusPending, ItemStatusDownloading, ItemStatusVerifying,
		); txErr != nil {
			return txErr
		}
		_, txErr := conn.ExecContext(ctx, `
			UPDATE download_tasks
			SET status = ?, updated_at = ?
			WHERE id = ?`,
			TaskStatusPaused, nowStr, task.ID,
		)
		return txErr
	}); err != nil {
		return nil, fmt.Errorf("pause download task: %w", err)
	}

	updated, err := s.GetTask(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	s.emitTaskUpdated(*updated)
	return updated, nil
}

// ResumeTask 恢复处于 paused / paused_risk / interrupted / failed / pending 状态的补全下载任务。
// 恢复前再次校验 PathGuard 隔离与可写性，从既有 .115deck.part 断点无缝续传。
func (s *Service) ResumeTask(ctx context.Context, taskID string) (*Task, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	base, err := s.pathGuard.ValidateBase(ctx)
	if err != nil {
		return nil, err
	}

	unlock, err := s.taskOps.acquire(ctx, strings.TrimSpace(taskID))
	if err != nil {
		return nil, err
	}
	defer unlock()

	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if s.getHandle(task.ID) != nil || task.Status == TaskStatusRunning {
		return nil, ErrTaskAlreadyRunning
	}
	if !isResumableTaskStatus(task.Status) {
		return nil, fmt.Errorf("%w: task status %q cannot be resumed", ErrTaskNotResumable, task.Status)
	}
	if err := s.checkAccountUpstreamReady(ctx, task.AccountID); err != nil {
		return nil, err
	}

	// 检查是否存在可继续执行的未完成项（pending / paused / failed / downloading / verifying）。
	var remaining int64
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM download_items
		WHERE task_id = ? AND status IN (?, ?, ?, ?, ?)`,
		task.ID, ItemStatusPending, ItemStatusPaused, ItemStatusFailed, ItemStatusDownloading, ItemStatusVerifying,
	).Scan(&remaining); err != nil {
		return nil, fmt.Errorf("count resumable download items: %w", err)
	}
	if remaining <= 0 {
		return nil, fmt.Errorf("%w: no unfinished items remain in task", ErrTaskNotResumable)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	handle := &activeTaskHandle{
		taskID:      task.ID,
		accountID:   task.AccountID,
		cancel:      cancel,
		rateLimiter: transfer.NewRateLimiter(int64(task.RateLimitKBps)),
		done:        make(chan struct{}),
	}

	s.mu.Lock()
	if _, exists := s.activeTasks[task.ID]; exists {
		s.mu.Unlock()
		cancel()
		return nil, ErrTaskAlreadyRunning
	}
	s.activeTasks[task.ID] = handle
	s.mu.Unlock()

	nowStr := s.now().UTC().Format(utcTimestampLayout)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, txErr := conn.ExecContext(ctx, `
			UPDATE download_items
			SET status = ?, last_error = '', updated_at = ?
			WHERE task_id = ? AND status IN (?, ?, ?, ?)`,
			ItemStatusPending, nowStr, task.ID,
			ItemStatusPaused, ItemStatusFailed, ItemStatusDownloading, ItemStatusVerifying,
		); txErr != nil {
			return fmt.Errorf("reset resumable items to pending: %w", txErr)
		}
		if err := separateSharedParts(ctx, conn, base, task.ID); err != nil {
			return fmt.Errorf("separate shared checkpoints: %w", err)
		}
		if _, txErr := conn.ExecContext(ctx, `
			UPDATE download_tasks
			SET status = ?, error_message = '', finished_at = NULL,
			    started_at = COALESCE(started_at, ?), updated_at = ?
			WHERE id = ?`,
			TaskStatusRunning, nowStr, nowStr, task.ID,
		); txErr != nil {
			return fmt.Errorf("mark download task running: %w", txErr)
		}
		return nil
	})
	if err != nil {
		s.removeHandle(task.ID)
		cancel()
		close(handle.done)
		return nil, err
	}

	_ = s.recalculateTaskStats(ctx, task.ID)
	resumed, err := s.GetTask(ctx, task.ID)
	if err != nil {
		s.removeHandle(task.ID)
		cancel()
		close(handle.done)
		return nil, err
	}

	s.emitTaskUpdated(*resumed)
	go s.runTask(runCtx, handle, *resumed)
	return resumed, nil
}

// CancelTask 取消尚未结束的补全下载任务（不会删除已落盘完成的本地文件，也绝不触及云端文件）。
func (s *Service) CancelTask(ctx context.Context, taskID string) (*Task, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := s.taskOps.acquire(ctx, strings.TrimSpace(taskID))
	if err != nil {
		return nil, err
	}
	defer unlock()

	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}

	handle := s.getHandle(task.ID)
	if handle != nil {
		handle.triggerStop(stopKindCancel, "cancelled by user")
		select {
		case <-handle.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if handle.cancelErr != nil {
			return nil, handle.cancelErr
		}
	} else if err := s.persistCancellation(ctx, task.ID); err != nil {
		return nil, err
	}

	updated, err := s.GetTask(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	// 完成、暂停等操作可能先于取消进入收尾，不能把其他状态当成取消成功。
	if updated.Status != TaskStatusCancelled || updated.Running {
		return nil, fmt.Errorf("%w: task status is %q", ErrTaskNotCancellable, updated.Status)
	}
	if handle == nil {
		s.emitTaskUpdated(*updated)
	}
	return updated, nil
}

// 运行中和已停止的任务共用一次原子提交，避免只取消任务或部分文件。
func (s *Service) persistCancellation(ctx context.Context, taskID string) error {
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		dbCtx := context.WithoutCancel(ctx)
		if _, err := conn.ExecContext(dbCtx, `
			UPDATE download_items
			SET status = ?, updated_at = ?
			WHERE task_id = ? AND status IN (?, ?, ?, ?)`,
			ItemStatusCancelled, nowStr, taskID,
			ItemStatusPending, ItemStatusPaused, ItemStatusDownloading, ItemStatusVerifying,
		); err != nil {
			return fmt.Errorf("cancel download items: %w", err)
		}
		res, err := conn.ExecContext(dbCtx, `
			UPDATE download_tasks
			SET status = ?, finished_at = ?, updated_at = ?
			WHERE id = ? AND status NOT IN (?, ?, ?)`,
			TaskStatusCancelled, nowStr, nowStr, taskID,
			TaskStatusCompleted, TaskStatusCompletedWithIssues, TaskStatusCancelled,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrTaskNotCancellable
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("cancel download task: %w", err)
	}
	return nil
}

// DeleteTask 仅允许删除非运行态任务记录，可选清理未完成项的 .115deck.part 临时文件；
// 绝不删除任何已落盘的最终文件，也绝不删除云端文件。
func (s *Service) DeleteTask(ctx context.Context, taskID string, cleanupPart bool) (*DeleteTaskResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := s.taskOps.acquire(ctx, strings.TrimSpace(taskID))
	if err != nil {
		return nil, err
	}
	defer unlock()

	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if s.getHandle(task.ID) != nil || task.Status == TaskStatusRunning {
		return nil, ErrTaskRunning
	}

	var cleanedParts int64
	if cleanupPart {
		base, baseErr := s.pathGuard.ValidateBase(ctx)
		if baseErr == nil {
			claims, err := partClaims(ctx, s.db, base, task.ID)
			if err != nil {
				return nil, fmt.Errorf("check part ownership for cleanup: %w", err)
			}
			for _, part := range claims {
				// 历史记录无法原样校验时只删记录，保留磁盘上的分片。
				if part.pathErr != nil || part.shared {
					continue
				}
				partAbs, resErr := s.pathGuard.ResolveExistingPartForCleanup(ctx, part.rel)
				if resErr != nil {
					// 隔离区未配置/只读或路径违例时绝不强行删除。
					continue
				}
				if rmErr := removeIfRegular(partAbs); rmErr == nil {
					cleanedParts++
				}
			}
		}
	}

	res, err := s.db.ExecContext(ctx, `DELETE FROM download_tasks WHERE id = ?`, task.ID)
	if err != nil {
		return nil, fmt.Errorf("delete download task %s: %w", task.ID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, ErrTaskNotFound
	}
	return &DeleteTaskResult{
		Deleted:          true,
		LocalOnly:        true,
		CleanedPartFiles: cleanedParts,
	}, nil
}

// UpdateTaskRateLimit 热更新指定下载任务的下行限速上限（KB/s，0 表示不限速），运行中立即生效。
func (s *Service) UpdateTaskRateLimit(ctx context.Context, taskID string, rateLimitKBps int) (*Task, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if rateLimitKBps < 0 {
		return nil, fmt.Errorf("%w: rate_limit_kbps must be >= 0", ErrInvalidInput)
	}
	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	if _, err := s.db.ExecContext(ctx, `
		UPDATE download_tasks SET rate_limit_kbps = ?, updated_at = ? WHERE id = ?`,
		rateLimitKBps, nowStr, task.ID,
	); err != nil {
		return nil, fmt.Errorf("update task rate limit: %w", err)
	}
	if handle := s.getHandle(task.ID); handle != nil && handle.rateLimiter != nil {
		handle.rateLimiter.SetLimitKBps(int64(rateLimitKBps))
	}
	return s.GetTask(ctx, task.ID)
}

// --- 后台调度执行 ---

func (s *Service) runTask(runCtx context.Context, handle *activeTaskHandle, task Task) {
	defer func() {
		s.removeHandle(handle.taskID)
		handle.cancel()
		close(handle.done)
	}()

	workers := task.Concurrency
	if workers < MinConcurrency {
		workers = MinConcurrency
	}
	if workers > MaxConcurrency {
		workers = MaxConcurrency
	}

	var (
		fileSeq atomic.Int64
		wg      sync.WaitGroup
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runWorkerLoop(runCtx, handle, task, &fileSeq)
		}()
	}
	wg.Wait()

	s.finalizeTask(handle, task)
}

func (s *Service) runWorkerLoop(runCtx context.Context, handle *activeTaskHandle, task Task, fileSeq *atomic.Int64) {
	for {
		if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
			return
		}

		item, err := s.claimNextItem(runCtx, task.ID)
		if err != nil || item == nil || runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
			return
		}

		// 低风控文件间隔 + 随机抖动（第 2 个文件起生效）。
		if seq := fileSeq.Add(1); seq > 1 && (task.FileIntervalMS > 0 || task.JitterMS > 0) {
			interval := time.Duration(task.FileIntervalMS) * time.Millisecond
			jitter := time.Duration(task.JitterMS) * time.Millisecond
			if waitErr := s.waitFileInterval(runCtx, task.AccountID, interval, jitter); waitErr != nil {
				s.requeueItem(item.ID, item.DownloadedBytes, item.ETag, "")
				if isRiskError(waitErr) {
					handle.triggerStop(stopKindRisk, s.sanitizeError(waitErr))
				}
				return
			}
		}

		s.processItem(runCtx, handle, task, *item)
	}
}

func (s *Service) processItem(runCtx context.Context, handle *activeTaskHandle, task Task, item Item) {
	fetchURL := func(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
		prov, err := s.accounts.GetProvider(ctx, task.AccountID)
		if err != nil {
			return nil, err
		}
		dp, ok := prov.(provider.DownloadURLProvider)
		if !ok {
			return nil, fmt.Errorf("%w: account provider does not support download URLs", provider.ErrUnsupportedCapability)
		}
		return dp.GetDownloadURL(ctx, pickCode)
	}

	onProgress := func(p DownloadProgress) {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		now := s.now().UTC()
		nowStr := now.Format(utcTimestampLayout)
		itemStatus := ItemStatusDownloading
		if p.Phase == "verifying" || p.Phase == "committing" {
			itemStatus = ItemStatusVerifying
		}
		_, _ = s.db.ExecContext(bgCtx, `
			UPDATE download_items
			SET downloaded_bytes = ?,
			    expected_size = CASE WHEN ? > 0 THEN ? ELSE expected_size END,
			    etag = CASE WHEN ? <> '' THEN ? ELSE etag END,
			    status = CASE WHEN status IN ('downloading', 'verifying') THEN ? ELSE status END,
			    updated_at = ?
			WHERE id = ?`,
			p.DownloadedBytes, p.ExpectedSize, p.ExpectedSize, p.ETag, p.ETag, itemStatus, nowStr, item.ID,
		)

		var taskDownloaded, taskTotal int64
		_ = s.db.QueryRowContext(bgCtx, `
			SELECT COALESCE(SUM(downloaded_bytes), 0), COALESCE(SUM(expected_size), 0)
			FROM download_items WHERE task_id = ?`, task.ID,
		).Scan(&taskDownloaded, &taskTotal)
		_, _ = s.db.ExecContext(bgCtx, `
			UPDATE download_tasks
			SET downloaded_bytes = ?,
			    total_bytes = CASE WHEN ? > total_bytes THEN ? ELSE total_bytes END,
			    channel_used = CASE WHEN ? <> '' THEN ? ELSE channel_used END,
			    updated_at = ?
			WHERE id = ?`,
			taskDownloaded, taskTotal, taskTotal, p.Channel, p.Channel, nowStr, task.ID,
		)

		if s.eventBus != nil {
			s.eventBus.Publish(events.Event{
				Type:      EventDownloadProgress,
				Timestamp: now,
				Payload: ProgressPayload{
					TaskID:              task.ID,
					ItemID:              item.ID,
					AccountID:           task.AccountID,
					RelPath:             item.RelPath,
					Phase:               p.Phase,
					Channel:             p.Channel,
					DownloadedBytes:     p.DownloadedBytes,
					ExpectedSize:        p.ExpectedSize,
					TaskDownloadedBytes: taskDownloaded,
					TaskTotalBytes:      taskTotal,
					BytesPerSecond:      p.BytesPerSecond,
					Resumed:             p.Resumed,
					Timestamp:           now,
				},
			})
		}
	}

	res, err := s.downloader.Download(runCtx, DownloadRequest{
		itemID:         item.ID,
		partRelPath:    item.PartRelPath,
		PickCode:       item.RemotePickCode,
		DestSubdir:     task.DestSubdir,
		RelPath:        item.RelPath,
		ExpectedSize:   item.ExpectedSize,
		ExpectedSHA1:   item.ExpectedSHA1,
		ETag:           item.ETag,
		ConflictPolicy: task.ConflictPolicy,
		FetchURL:       fetchURL,
		RateLimiter:    handle.rateLimiter,
		OnProgress:     onProgress,
	})

	bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	nowStr := s.now().UTC().Format(utcTimestampLayout)

	if err != nil {
		savedBytes := item.DownloadedBytes
		savedETag := item.ETag
		savedChannel := ""
		if res != nil {
			if res.DownloadedBytes >= 0 {
				savedBytes = res.DownloadedBytes
			}
			if res.ETag != "" {
				savedETag = res.ETag
			}
			savedChannel = res.ChannelUsed
		}

		// 1. 主动暂停 / 取消 / 优雅停机：保留 .part 断点与进度，不记失败。
		if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
			// 取消时先保留断点，所有工作协程退出后再与任务一起提交 cancelled。
			targetItemStatus := ItemStatusPending
			if handle.stopKind.Load() == stopKindPause {
				targetItemStatus = ItemStatusPaused
			}
			_, _ = s.db.ExecContext(bgCtx, `
				UPDATE download_items
				SET status = ?, downloaded_bytes = ?, etag = ?, updated_at = ?
				WHERE id = ?`,
				targetItemStatus, savedBytes, savedETag, nowStr, item.ID,
			)
			_ = s.recalculateTaskStats(bgCtx, task.ID)
			return
		}

		safeErr := s.sanitizeError(err)

		// 2. 风控熔断/限流/验证码：复位项为 pending（保留 .part 断点），触发任务转 paused_risk。
		// 当底层 provider.Router 已触发风控熔断（Paused==true）时绝不二次调用 TriggerCircuit，
		// 避免单次上游风控导致退避阶梯跳级与重复告警；同时保留 CDN 直接返回 HTTP 429/405 时的单次熔断能力。
		if isRiskError(err) {
			s.requeueItem(item.ID, savedBytes, savedETag, safeErr)
			if savedChannel != "" {
				_, _ = s.db.ExecContext(bgCtx, `UPDATE download_tasks SET channel_used = ?, updated_at = ? WHERE id = ?`, savedChannel, nowStr, task.ID)
			}
			if handle.triggerStop(stopKindRisk, safeErr) {
				if rg := s.accounts.RiskGuard(); rg != nil && provider.IsRiskTrigger(err) && !rg.State(task.AccountID).Paused {
					trigger := risk.TriggerRateLimit
					if provider.IsCaptchaRequired(err) {
						trigger = risk.TriggerCaptcha
					}
					rg.TriggerCircuit(task.AccountID, trigger, safeErr)
				}
			}
			return
		}

		// 3. 上游认证过期：同步账号 auth_expired，保留 .part 断点，复位项为 pending 并触发任务转 failed。
		if provider.IsAuthExpired(err) {
			ch := resolveAuthType(err, savedChannel)
			_ = s.accounts.MarkAuthExpired(bgCtx, task.AccountID, ch, safeErr)
			s.requeueItem(item.ID, savedBytes, savedETag, safeErr)
			handle.triggerStop(stopKindAuth, safeErr)
			return
		}

		// 4. 单文件失败（含 checksum_mismatch / size_mismatch / 路径隔离违例 / CDN 错误）：仅标记该项失败。
		itemErrMsg := safeErr
		switch {
		case errors.Is(err, ErrChecksumUnavailable):
			itemErrMsg = "checksum_unavailable: " + safeErr
		case errors.Is(err, ErrChecksumMismatch):
			itemErrMsg = "checksum_mismatch: " + safeErr
			// 损坏的 .part 已被清理，同步归零已下载字节与 ETag 以便后续 ResumeTask 从 0 干净重下。
			savedBytes = 0
			savedETag = ""
		}
		verified := ""
		if res != nil {
			verified = res.VerifiedSHA1
		}
		_, _ = s.db.ExecContext(bgCtx, `
			UPDATE download_items
			SET status = ?, downloaded_bytes = ?, verified_sha1 = ?, etag = ?, last_error = ?, updated_at = ?
			WHERE id = ?`,
			ItemStatusFailed, savedBytes, verified, savedETag, itemErrMsg, nowStr, item.ID,
		)
		_ = s.recalculateTaskStats(bgCtx, task.ID)
		return
	}

	// 成功落盘、校验跳过或同名冲突记录。
	var completedAt any
	if res.Status == ItemStatusCompleted || res.Status == ItemStatusSkippedVerified {
		completedAt = nowStr
	}
	_, _ = s.db.ExecContext(bgCtx, `
		UPDATE download_items
		SET status = ?,
		    expected_size = CASE WHEN ? > 0 THEN ? ELSE expected_size END,
		    expected_sha1 = CASE WHEN ? <> '' THEN ? ELSE expected_sha1 END,
		    downloaded_bytes = ?,
		    verified_sha1 = ?,
		    part_rel_path = ?,
		    final_rel_path = ?,
		    etag = ?,
		    conflict_reason = ?,
		    last_error = '',
		    updated_at = ?,
		    completed_at = ?
		WHERE id = ?`,
		res.Status,
		res.ExpectedSize, res.ExpectedSize,
		res.ExpectedSHA1, res.ExpectedSHA1,
		res.DownloadedBytes,
		res.VerifiedSHA1,
		res.PartRelPath,
		res.FinalRelPath,
		res.ETag,
		res.ConflictReason,
		nowStr,
		completedAt,
		item.ID,
	)
	if res.ChannelUsed != "" {
		_, _ = s.db.ExecContext(bgCtx, `UPDATE download_tasks SET channel_used = ?, updated_at = ? WHERE id = ?`, res.ChannelUsed, nowStr, task.ID)
	}
	_ = s.recalculateTaskStats(bgCtx, task.ID)
}

func (s *Service) finalizeTask(handle *activeTaskHandle, task Task) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)
	kind := handle.stopKind.Load()
	reason := handle.reason()

	switch kind {
	case stopKindPause:
		_, _ = s.db.ExecContext(ctx, `
			UPDATE download_items
			SET status = ?, updated_at = ?
			WHERE task_id = ? AND status IN (?, ?, ?)`,
			ItemStatusPaused, nowStr, task.ID, ItemStatusPending, ItemStatusDownloading, ItemStatusVerifying,
		)
		_, _ = s.db.ExecContext(ctx, `
			UPDATE download_tasks
			SET status = ?, updated_at = ?
			WHERE id = ?`,
			TaskStatusPaused, nowStr, task.ID,
		)

	case stopKindCancel:
		handle.cancelErr = s.persistCancellation(ctx, task.ID)
		if handle.cancelErr != nil {
			return
		}

	case stopKindShutdown:
		_, _ = s.db.ExecContext(ctx, `
			UPDATE download_items
			SET status = ?, updated_at = ?
			WHERE task_id = ? AND status IN (?, ?)`,
			ItemStatusPending, nowStr, task.ID, ItemStatusDownloading, ItemStatusVerifying,
		)
		_, _ = s.db.ExecContext(ctx, `
			UPDATE download_tasks
			SET status = ?, updated_at = ?
			WHERE id = ?`,
			TaskStatusInterrupted, nowStr, task.ID,
		)

	case stopKindRisk:
		_, _ = s.db.ExecContext(ctx, `
			UPDATE download_items
			SET status = ?, updated_at = ?
			WHERE task_id = ? AND status IN (?, ?)`,
			ItemStatusPending, nowStr, task.ID, ItemStatusDownloading, ItemStatusVerifying,
		)
		_, _ = s.db.ExecContext(ctx, `
			UPDATE download_tasks
			SET status = ?, error_message = ?, updated_at = ?
			WHERE id = ?`,
			TaskStatusPausedRisk, reason, nowStr, task.ID,
		)

	case stopKindAuth:
		_, _ = s.db.ExecContext(ctx, `
			UPDATE download_items
			SET status = ?, updated_at = ?
			WHERE task_id = ? AND status IN (?, ?)`,
			ItemStatusPending, nowStr, task.ID, ItemStatusDownloading, ItemStatusVerifying,
		)
		_, _ = s.db.ExecContext(ctx, `
			UPDATE download_tasks
			SET status = ?, error_message = ?, finished_at = ?, updated_at = ?
			WHERE id = ?`,
			TaskStatusFailed, reason, nowStr, nowStr, task.ID,
		)

	default:
		_ = s.recalculateTaskStats(ctx, task.ID)
		cur, err := s.GetTask(ctx, task.ID)
		if err != nil {
			return
		}
		finalStatus := TaskStatusCompleted
		finalErr := ""
		switch {
		case cur.FailedFiles > 0 && cur.CompletedFiles == 0 && cur.SkippedFiles == 0 && cur.ConflictFiles == 0:
			finalStatus = TaskStatusFailed
			finalErr = fmt.Sprintf("%d file(s) failed verification or download", cur.FailedFiles)
		case cur.ConflictFiles > 0 || cur.FailedFiles > 0:
			finalStatus = TaskStatusCompletedWithIssues
		}
		_, _ = s.db.ExecContext(ctx, `
			UPDATE download_tasks
			SET status = ?, error_message = ?, finished_at = ?, updated_at = ?
			WHERE id = ?`,
			finalStatus, finalErr, nowStr, nowStr, task.ID,
		)
	}

	_ = s.recalculateTaskStats(ctx, task.ID)
	finalTask, err := s.GetTask(ctx, task.ID)
	if err != nil {
		return
	}
	// 运行收尾时，本 handle 即将退出，对外事件中明确置 Running = false。
	finalTask.Running = false
	finalTask.Resumable = isResumableTaskStatus(finalTask.Status)

	s.emitTaskUpdated(*finalTask)
	s.emitNotifyEvent(*finalTask)
}

func (s *Service) claimNextItem(ctx context.Context, taskID string) (*Item, error) {
	var claimed *Item
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// 领取只读写一行。由事务边界检查取消，不在取行或写入时中断 SQLite。
		dbCtx := context.WithoutCancel(ctx)
		row := conn.QueryRowContext(dbCtx, `
			SELECT id, task_id, account_id, remote_file_id, remote_pick_code, remote_path,
			       file_name, rel_path, expected_size, expected_sha1, downloaded_bytes,
			       verified_sha1, part_rel_path, final_rel_path, etag, status,
			       attempts, conflict_reason, last_error, created_at, updated_at, completed_at
			FROM download_items
			WHERE task_id = ? AND status = ?
			ORDER BY expected_size DESC, rel_path ASC
			LIMIT 1`, taskID, ItemStatusPending)
		it, scanErr := scanItemRow(row)
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return nil
			}
			return scanErr
		}
		if _, updErr := conn.ExecContext(dbCtx, `
			UPDATE download_items
			SET status = ?, attempts = attempts + 1, updated_at = ?
			WHERE id = ? AND status = ?`,
			ItemStatusDownloading, nowStr, it.ID, ItemStatusPending,
		); updErr != nil {
			return updErr
		}
		it.Status = ItemStatusDownloading
		it.Attempts++
		claimed = &it
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

func (s *Service) requeueItem(itemID string, downloadedBytes int64, etag, lastErr string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	_, _ = s.db.ExecContext(ctx, `
		UPDATE download_items
		SET status = ?, downloaded_bytes = ?, etag = ?, last_error = ?, updated_at = ?
		WHERE id = ?`,
		ItemStatusPending, downloadedBytes, etag, lastErr, nowStr, itemID,
	)
}

func (s *Service) recalculateTaskStats(ctx context.Context, taskID string) error {
	var totalFiles, completed, skipped, conflict, failed, totalBytes, downloadedBytes int64
	if err := s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'skipped_verified' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'conflict' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(expected_size), 0),
			COALESCE(SUM(downloaded_bytes), 0)
		FROM download_items
		WHERE task_id = ?`, taskID,
	).Scan(&totalFiles, &completed, &skipped, &conflict, &failed, &totalBytes, &downloadedBytes); err != nil {
		return err
	}
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	_, err := s.db.ExecContext(ctx, `
		UPDATE download_tasks
		SET total_files = ?, completed_files = ?, skipped_files = ?,
		    conflict_files = ?, failed_files = ?, total_bytes = ?,
		    downloaded_bytes = ?, updated_at = ?
		WHERE id = ?`,
		totalFiles, completed, skipped, conflict, failed, totalBytes, downloadedBytes, nowStr, taskID,
	)
	return err
}

// --- 三种来源展开实现 ---

func (s *Service) expandRemoteDir(ctx context.Context, accountID, remoteCID string, useCache bool) ([]plannedDownloadItem, error) {
	if useCache {
		cached, ok, err := s.tryLoadFreshRemoteCache(ctx, accountID, remoteCID)
		if err != nil {
			return nil, err
		}
		if ok && len(cached) > 0 {
			return cached, nil
		}
	}

	prov, err := s.accounts.GetProvider(ctx, accountID)
	if err != nil {
		return nil, err
	}

	type dirFrame struct {
		cid    string
		prefix string
	}
	visited := map[string]struct{}{remoteCID: {}}
	queue := []dirFrame{{cid: remoteCID, prefix: ""}}
	out := make([]plannedDownloadItem, 0)

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := queue[0]
		queue = queue[1:]

		var offset int64
		for {
			listing, listErr := prov.ListDir(ctx, cur.cid, offset, defaultDirListPageLimit)
			if listErr != nil {
				if provider.IsAuthExpired(listErr) {
					_ = s.accounts.MarkAuthExpired(ctx, accountID, resolveAuthType(listErr, ""), s.sanitizeError(listErr))
				}
				return nil, listErr
			}
			if listing == nil || len(listing.Entries) == 0 {
				break
			}
			for _, entry := range listing.Entries {
				name := strings.TrimSpace(entry.Name)
				if name == "" {
					continue
				}
				childRel := name
				if cur.prefix != "" {
					childRel = cur.prefix + "/" + name
				}
				if entry.IsDir {
					if entry.FileID != "" {
						if _, seen := visited[entry.FileID]; !seen {
							visited[entry.FileID] = struct{}{}
							queue = append(queue, dirFrame{cid: entry.FileID, prefix: childRel})
						}
					}
					continue
				}
				if strings.TrimSpace(entry.PickCode) == "" {
					return nil, fmt.Errorf("%w: remote file %q is missing pick_code", ErrInvalidInput, childRel)
				}
				out = append(out, plannedDownloadItem{
					RemoteFileID:   entry.FileID,
					RemotePickCode: strings.TrimSpace(entry.PickCode),
					RemotePath:     childRel,
					FileName:       name,
					RelPath:        childRel,
					ExpectedSize:   entry.Size,
					ExpectedSHA1:   strings.ToUpper(strings.TrimSpace(entry.SHA1)),
				})
				if len(out) > maxDirExpandEntries {
					return nil, fmt.Errorf("%w: directory exceeds maximum downloadable items limit (%d)", ErrInvalidInput, maxDirExpandEntries)
				}
			}

			offset += int64(len(listing.Entries))
			if !listing.HasMore {
				break
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].ExpectedSize != out[j].ExpectedSize {
			return out[i].ExpectedSize > out[j].ExpectedSize
		}
		return out[i].RelPath < out[j].RelPath
	})
	return out, nil
}

// tryLoadFreshRemoteCache 尝试从新鲜的 remote_tree_cache 复用目录子树文件清单（零上游请求）。
func (s *Service) tryLoadFreshRemoteCache(ctx context.Context, accountID, remoteCID string) ([]plannedDownloadItem, bool, error) {
	cutoff := s.now().UTC().Add(-s.cacheFreshness)

	// 检查是否存在针对该目录的新鲜已完成快照或新鲜缓存行。
	var freshSnapID string
	var snapFinished sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT id, finished_at
		FROM tree_snapshots
		WHERE account_id = ? AND root_cid = ? AND status = 'completed'
		ORDER BY finished_at DESC
		LIMIT 1`, accountID, remoteCID,
	).Scan(&freshSnapID, &snapFinished)
	hasFreshSnapshot := false
	if err == nil && snapFinished.Valid {
		if ts := parseTS(snapFinished.String); !ts.IsZero() && !ts.Before(cutoff) {
			hasFreshSnapshot = true
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("check fresh tree_snapshots: %w", err)
	}

	type cacheRow struct {
		fileID     string
		parentCID  string
		name       string
		isDir      bool
		size       int64
		sha1       string
		pickCode   string
		snapshotID string
		relPath    string
		cachedAt   time.Time
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT file_id, parent_cid, name, is_dir, size, sha1, pick_code, snapshot_id, rel_path, cached_at
		FROM remote_tree_cache
		WHERE account_id = ?
		ORDER BY file_id ASC`, accountID)
	if err != nil {
		return nil, false, fmt.Errorf("query remote_tree_cache: %w", err)
	}
	defer func() { _ = rows.Close() }()

	childrenByParent := make(map[string][]cacheRow)
	var allRows []cacheRow
	for rows.Next() {
		var (
			r           cacheRow
			isDirInt    int
			cachedAtStr string
		)
		if scanErr := rows.Scan(
			&r.fileID, &r.parentCID, &r.name, &isDirInt, &r.size,
			&r.sha1, &r.pickCode, &r.snapshotID, &r.relPath, &cachedAtStr,
		); scanErr != nil {
			return nil, false, scanErr
		}
		r.isDir = isDirInt == 1
		r.sha1 = strings.ToUpper(strings.TrimSpace(r.sha1))
		r.pickCode = strings.TrimSpace(r.pickCode)
		r.cachedAt = parseTS(cachedAtStr)
		allRows = append(allRows, r)
		childrenByParent[r.parentCID] = append(childrenByParent[r.parentCID], r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(allRows) == 0 {
		return nil, false, nil
	}

	type dirFrame struct {
		cid    string
		prefix string
	}
	visitedDirs := map[string]struct{}{remoteCID: {}}
	visitedFiles := make(map[string]struct{})
	queue := []dirFrame{{cid: remoteCID, prefix: ""}}

	var (
		out         []plannedDownloadItem
		allFresh    = true
		hasAnyEntry bool
	)

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range childrenByParent[cur.cid] {
			hasAnyEntry = true
			if !hasFreshSnapshot && (child.cachedAt.IsZero() || child.cachedAt.Before(cutoff)) {
				allFresh = false
			}
			childRel := child.name
			if cur.prefix != "" {
				childRel = cur.prefix + "/" + child.name
			}
			if child.isDir {
				if _, seen := visitedDirs[child.fileID]; !seen {
					visitedDirs[child.fileID] = struct{}{}
					queue = append(queue, dirFrame{cid: child.fileID, prefix: childRel})
				}
				continue
			}
			if _, seen := visitedFiles[child.fileID]; seen {
				continue
			}
			if child.pickCode == "" {
				// 缓存缺少 pick_code，回退至实时 ListDir 获取完整直链所需元数据。
				return nil, false, nil
			}
			visitedFiles[child.fileID] = struct{}{}
			out = append(out, plannedDownloadItem{
				RemoteFileID:   child.fileID,
				RemotePickCode: child.pickCode,
				RemotePath:     childRel,
				FileName:       child.name,
				RelPath:        childRel,
				ExpectedSize:   child.size,
				ExpectedSHA1:   child.sha1,
			})
		}
	}

	if !hasAnyEntry || len(out) == 0 {
		return nil, false, nil
	}
	if !hasFreshSnapshot && !allFresh {
		return nil, false, nil
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].ExpectedSize != out[j].ExpectedSize {
			return out[i].ExpectedSize > out[j].ExpectedSize
		}
		return out[i].RelPath < out[j].RelPath
	})
	return out, true, nil
}

func (s *Service) loadCompareRemoteOnlyItems(
	ctx context.Context,
	compareRunID string,
	requestedAccountID string,
	itemIDs []int64,
) (accountID, remoteCID, remotePathDisplay string, items []plannedDownloadItem, err error) {
	var runStatus string
	err = s.db.QueryRowContext(ctx, `
		SELECT account_id, remote_cid, remote_path_display, status
		FROM compare_runs
		WHERE id = ?`, compareRunID,
	).Scan(&accountID, &remoteCID, &remotePathDisplay, &runStatus)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", nil, ErrCompareRunNotFound
		}
		return "", "", "", nil, fmt.Errorf("lookup compare_run %s: %w", compareRunID, err)
	}
	if requestedAccountID != "" && requestedAccountID != accountID {
		return "", "", "", nil, fmt.Errorf("%w: compare_run %s belongs to another account", ErrInvalidInput, compareRunID)
	}

	query := `
		SELECT id, rel_path, remote_path, remote_size, remote_sha1, remote_file_id, remote_pick_code
		FROM compare_items
		WHERE run_id = ? AND category = 'remote_only'`
	args := []any{compareRunID}

	wantIDs := make(map[int64]struct{}, len(itemIDs))
	if len(itemIDs) > 0 {
		placeholders := make([]string, 0, len(itemIDs))
		for _, id := range itemIDs {
			if id <= 0 {
				return "", "", "", nil, fmt.Errorf("%w: item_ids must be positive integers", ErrInvalidInput)
			}
			if _, dup := wantIDs[id]; dup {
				continue
			}
			wantIDs[id] = struct{}{}
			placeholders = append(placeholders, "?")
			args = append(args, id)
		}
		query += " AND id IN (" + strings.Join(placeholders, ", ") + ")"
	}
	query += " ORDER BY remote_size DESC, rel_path ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return "", "", "", nil, fmt.Errorf("query compare_items remote_only: %w", err)
	}
	defer func() { _ = rows.Close() }()

	matchedIDs := make(map[int64]struct{}, len(wantIDs))
	items = make([]plannedDownloadItem, 0)
	for rows.Next() {
		var (
			id         int64
			relPath    string
			remotePath string
			remoteSize int64
			remoteSHA1 string
			fileID     string
			pickCode   string
		)
		if scanErr := rows.Scan(&id, &relPath, &remotePath, &remoteSize, &remoteSHA1, &fileID, &pickCode); scanErr != nil {
			return "", "", "", nil, scanErr
		}
		pickCode = strings.TrimSpace(pickCode)
		if pickCode == "" {
			return "", "", "", nil, fmt.Errorf("%w: compare item %d (%q) is missing remote_pick_code", ErrInvalidInput, id, relPath)
		}
		matchedIDs[id] = struct{}{}
		cleanRel := strings.TrimPrefix(strings.TrimSpace(relPath), "/")
		items = append(items, plannedDownloadItem{
			RemoteFileID:   strings.TrimSpace(fileID),
			RemotePickCode: pickCode,
			RemotePath:     strings.TrimSpace(remotePath),
			FileName:       path.Base(cleanRel),
			RelPath:        cleanRel,
			ExpectedSize:   remoteSize,
			ExpectedSHA1:   strings.ToUpper(strings.TrimSpace(remoteSHA1)),
		})
	}
	if err := rows.Err(); err != nil {
		return "", "", "", nil, err
	}

	if len(wantIDs) > 0 && len(matchedIDs) != len(wantIDs) {
		return "", "", "", nil, fmt.Errorf("%w: some requested item_ids were not found or are not remote_only in compare_run %s", ErrInvalidInput, compareRunID)
	}
	if len(items) == 0 {
		return "", "", "", nil, fmt.Errorf("%w: compare_run %s has no remote_only items to download", ErrInvalidInput, compareRunID)
	}
	return accountID, remoteCID, remotePathDisplay, items, nil
}

// --- 事件与脱敏通知 ---

func (s *Service) emitTaskUpdated(task Task) {
	if s.eventBus == nil {
		return
	}
	safeTask := task
	safeTask.Name = s.sanitizeLiteral(task.Name)
	safeTask.ErrorMessage = s.sanitizeLiteral(task.ErrorMessage)
	s.eventBus.Publish(events.Event{
		Type:      EventDownloadTaskUpdated,
		Timestamp: s.now().UTC(),
		Payload: TaskUpdatedPayload{
			TaskID:    safeTask.ID,
			AccountID: safeTask.AccountID,
			Status:    safeTask.Status,
			Task:      safeTask,
		},
	})
}

func (s *Service) emitNotifyEvent(task Task) {
	if s.eventBus == nil {
		return
	}
	var busEventType string
	switch task.Status {
	case TaskStatusCompleted, TaskStatusCompletedWithIssues:
		busEventType = notify.BusEventDownloadTaskCompleted
	case TaskStatusFailed:
		busEventType = notify.BusEventDownloadTaskFailed
	default:
		return
	}

	// 严格脱敏通知载荷：仅包含任务 ID、脱敏任务名与聚合统计计数，绝不泄露路径、文件名、签名 URL 或凭据。
	sensitiveHints := s.collectNotifySensitiveHints(task)
	safeTaskName := redact.SanitizeHostPaths(task.Name, sensitiveHints...)
	safeErrMsg := redact.SanitizeHostPaths(task.ErrorMessage, sensitiveHints...)
	s.eventBus.Publish(events.Event{
		Type:      busEventType,
		Timestamp: s.now().UTC(),
		Payload: notify.DownloadTaskEventPayload{
			TaskID:          task.ID,
			TaskName:        safeTaskName,
			AccountID:       task.AccountID,
			Status:          task.Status,
			TotalFiles:      task.TotalFiles,
			CompletedFiles:  task.CompletedFiles,
			SkippedFiles:    task.SkippedFiles,
			ConflictFiles:   task.ConflictFiles,
			FailedFiles:     task.FailedFiles,
			TotalBytes:      task.TotalBytes,
			DownloadedBytes: task.DownloadedBytes,
			ErrorMessage:    safeErrMsg,
		},
	})
}

func (s *Service) collectNotifySensitiveHints(task Task) []string {
	hints := make([]string, 0, 8)
	for _, lit := range []string{s.downloadDir, s.dataDir, task.DestSubdir, task.RemotePathDisplay} {
		trimmed := strings.TrimSpace(lit)
		if len(trimmed) >= 2 && trimmed != "/" {
			hints = append(hints, trimmed)
		}
	}
	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		rows, err := s.db.QueryContext(ctx, `
			SELECT file_name, rel_path, remote_path
			FROM download_items
			WHERE task_id = ?
			LIMIT 200`, task.ID)
		if err == nil {
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var fn, rp, remp string
				if scanErr := rows.Scan(&fn, &rp, &remp); scanErr == nil {
					for _, lit := range []string{fn, rp, remp} {
						trimmed := strings.TrimSpace(lit)
						if len(trimmed) >= 2 && trimmed != "/" {
							hints = append(hints, trimmed)
						}
					}
				}
			}
		}
	}
	return hints
}

// --- 辅助工具 ---

func (s *Service) waitFileInterval(ctx context.Context, accountID string, interval, jitter time.Duration) error {
	if s.accounts != nil && s.accounts.RiskGuard() != nil {
		return s.accounts.RiskGuard().WaitFileInterval(ctx, accountID, interval, jitter)
	}
	delay := interval
	if jitter > 0 {
		delay += time.Duration(cryptoRandInt64(int64(jitter) + 1))
	}
	if delay <= 0 {
		return nil
	}
	return s.sleep(ctx, delay)
}

// checkAccountUpstreamReady 在发起或恢复下载前校验账号存在性、认证状态与全局风控熔断状态：
//   - 账号不存在 -> ErrAccountNotFound (404)
//   - 处于风控熔断窗口 -> risk.ErrCircuitOpen (429)
//   - 凭据已过期 -> provider.ErrAuthExpired (409 upstream_auth_expired，严禁 401)
func (s *Service) checkAccountUpstreamReady(ctx context.Context, accountID string) error {
	var (
		status          string
		riskPausedUntil sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT status, risk_paused_until FROM accounts WHERE id = ?`, accountID).
		Scan(&status, &riskPausedUntil)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAccountNotFound
		}
		return fmt.Errorf("check account upstream status: %w", err)
	}

	if s.accounts != nil && s.accounts.RiskGuard() != nil {
		if circuitErr := s.accounts.RiskGuard().CheckCircuit(accountID); circuitErr != nil {
			return circuitErr
		}
	}

	if status == string(provider.StatusRiskPaused) {
		if !riskPausedUntil.Valid || strings.TrimSpace(riskPausedUntil.String) == "" {
			return risk.ErrCircuitOpen
		}
		if until := parseTS(riskPausedUntil.String); until.IsZero() || until.After(s.now().UTC()) {
			return risk.ErrCircuitOpen
		}
	}
	if status == string(provider.StatusAuthExpired) {
		return fmt.Errorf("%w: 115 account credentials expired; please re-authorize", provider.ErrAuthExpired)
	}
	return nil
}

func (s *Service) getHandle(taskID string) *activeTaskHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeTasks[taskID]
}

func (s *Service) removeHandle(taskID string) {
	s.mu.Lock()
	delete(s.activeTasks, taskID)
	s.mu.Unlock()
}

func (s *Service) decorateTask(t *Task) {
	if t == nil {
		return
	}
	t.Running = s.getHandle(t.ID) != nil
	t.Resumable = !t.Running && isResumableTaskStatus(t.Status)
}

func (s *Service) sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	return s.sanitizeLiteral(err.Error())
}

func (s *Service) sanitizeLiteral(raw string) string {
	return redact.SanitizeHostPaths(raw, s.downloadDir, s.dataDir)
}

func (s *Service) withImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite conn: %w", err)
	}
	defer conn.Close()

	// 等待连接和提交前仍响应取消。事务控制语句必须执行完毕，避免写锁归属不明。
	control := context.WithoutCancel(ctx)
	if _, err := conn.ExecContext(control, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate tx: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if _, rollbackErr := conn.ExecContext(control, "ROLLBACK"); rollbackErr != nil {
			// 回滚失败时丢弃底层连接，禁止将可能仍持有写锁的连接放回池中。
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			err = errors.Join(err, fmt.Errorf("rollback immediate tx: %w", rollbackErr))
		}
	}()

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fn(conn); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(control, "COMMIT"); err != nil {
		return fmt.Errorf("commit immediate tx: %w", err)
	}
	committed = true
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTaskRow(sc rowScanner) (Task, error) {
	var (
		t          Task
		createdStr string
		startedStr sql.NullString
		finishStr  sql.NullString
		updatedStr string
	)
	if err := sc.Scan(
		&t.ID, &t.AccountID, &t.Name, &t.SourceType, &t.RemoteCID, &t.RemotePathDisplay,
		&t.CompareRunID, &t.DestSubdir, &t.ConflictPolicy, &t.Concurrency,
		&t.FileIntervalMS, &t.JitterMS, &t.RateLimitKBps, &t.Status,
		&t.TotalFiles, &t.CompletedFiles, &t.SkippedFiles, &t.ConflictFiles, &t.FailedFiles,
		&t.TotalBytes, &t.DownloadedBytes, &t.ChannelUsed, &t.ErrorMessage,
		&createdStr, &startedStr, &finishStr, &updatedStr,
	); err != nil {
		return Task{}, err
	}
	t.CreatedAt = parseTS(createdStr)
	t.UpdatedAt = parseTS(updatedStr)
	if startedStr.Valid && strings.TrimSpace(startedStr.String) != "" {
		ts := parseTS(startedStr.String)
		if !ts.IsZero() {
			t.StartedAt = &ts
		}
	}
	if finishStr.Valid && strings.TrimSpace(finishStr.String) != "" {
		ts := parseTS(finishStr.String)
		if !ts.IsZero() {
			t.FinishedAt = &ts
		}
	}
	return t, nil
}

func scanItemRow(sc rowScanner) (Item, error) {
	var (
		it          Item
		createdStr  string
		updatedStr  string
		completeStr sql.NullString
	)
	if err := sc.Scan(
		&it.ID, &it.TaskID, &it.AccountID, &it.RemoteFileID, &it.RemotePickCode, &it.RemotePath,
		&it.FileName, &it.RelPath, &it.ExpectedSize, &it.ExpectedSHA1, &it.DownloadedBytes,
		&it.VerifiedSHA1, &it.PartRelPath, &it.FinalRelPath, &it.ETag, &it.Status,
		&it.Attempts, &it.ConflictReason, &it.LastError, &createdStr, &updatedStr, &completeStr,
	); err != nil {
		return Item{}, err
	}
	it.CreatedAt = parseTS(createdStr)
	it.UpdatedAt = parseTS(updatedStr)
	if completeStr.Valid && strings.TrimSpace(completeStr.String) != "" {
		ts := parseTS(completeStr.String)
		if !ts.IsZero() {
			it.CompletedAt = &ts
		}
	}
	return it, nil
}

func isRiskError(err error) bool {
	return errors.Is(err, risk.ErrCircuitOpen) ||
		provider.IsRateLimited(err) ||
		provider.IsCaptchaRequired(err)
}

func resolveAuthType(err error, fallbackChannel string) string {
	var apiErr *provider.APIError
	if errors.As(err, &apiErr) && apiErr.Channel == provider.ChannelCookie {
		return auth.AuthTypeCookie
	}
	if strings.EqualFold(fallbackChannel, string(provider.ChannelCookie)) {
		return auth.AuthTypeCookie
	}
	return auth.AuthTypeOpenAPI
}

func isResumableTaskStatus(st string) bool {
	switch st {
	case TaskStatusPending, TaskStatusPaused, TaskStatusPausedRisk, TaskStatusInterrupted, TaskStatusFailed:
		return true
	default:
		return false
	}
}

func isValidTaskStatus(st string) bool {
	switch st {
	case TaskStatusPending, TaskStatusRunning, TaskStatusPaused, TaskStatusPausedRisk,
		TaskStatusCancelled, TaskStatusCompleted, TaskStatusCompletedWithIssues,
		TaskStatusFailed, TaskStatusInterrupted:
		return true
	default:
		return false
	}
}

func isValidItemStatus(st string) bool {
	switch st {
	case ItemStatusPending, ItemStatusDownloading, ItemStatusVerifying,
		ItemStatusCompleted, ItemStatusSkippedVerified, ItemStatusConflict,
		ItemStatusPaused, ItemStatusCancelled, ItemStatusFailed:
		return true
	default:
		return false
	}
}

func normalizeOptionalSHA1(raw string) (string, error) {
	trimmed := strings.ToUpper(strings.TrimSpace(raw))
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) != 40 {
		return "", fmt.Errorf("%w: expected_sha1 must be 40 hex characters", ErrInvalidInput)
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'F')) {
			return "", fmt.Errorf("%w: expected_sha1 must be hexadecimal", ErrInvalidInput)
		}
	}
	return trimmed, nil
}

func nullableStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func parseTS(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}
	}
	for _, layout := range []string{utcTimestampLayout, time.RFC3339Nano, time.RFC3339} {
		if ts, err := time.Parse(layout, trimmed); err == nil {
			return ts.UTC()
		}
	}
	return time.Time{}
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func cryptoRandInt64(maxExclusive int64) int64 {
	if maxExclusive <= 1 {
		return 0
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0
	}
	return int64(binary.LittleEndian.Uint64(buf[:]) % uint64(maxExclusive))
}
