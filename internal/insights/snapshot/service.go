package snapshot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
)

const (
	stopKindNone int32 = iota
	stopKindCancel
	stopKindShutdown
)

type activeSnapshotHandle struct {
	snapshotID string
	accountID  string
	cancel     context.CancelFunc
	stopKind   atomic.Int32
	done       chan struct{}
}

type queueItem struct {
	ID         int64
	DirCID     string
	DirRelPath string
	NextOffset int64
}

// Service 实现 115Deck v0.2 云端目录树元数据快照引擎：
//   - 零文件下载流量，严守云端零删除/零覆盖/零移动红线；
//   - 支持 auto / export_dir / paged_bfs 双策略探测与透明回退；
//   - 依托 tree_snapshot_queue 实现 O(1) 持久化断点续扫与子树孤儿清理；
//   - 通过 events.Bus 实时推送 insights.snapshot_progress / insights.snapshot_updated。
type Service struct {
	db               *db.DB
	accounts         AccountRuntime
	eventBus         events.Bus
	now              func() time.Time
	progressThrottle time.Duration
	exportPollDelay  time.Duration
	exportMaxPolls   int

	mu              sync.Mutex
	activeByAccount map[string]*activeSnapshotHandle
	activeByID      map[string]*activeSnapshotHandle
}

// NewService 创建云端元数据快照服务实例。
func NewService(cfg ServiceConfig) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	throttle := cfg.ProgressThrottle
	if throttle == 0 {
		throttle = defaultProgressThrottle
	}
	if throttle < 0 {
		throttle = 0
	}
	pollDelay := cfg.ExportPollDelay
	if pollDelay == 0 {
		pollDelay = defaultExportPollDelay
	}
	if pollDelay < 0 {
		pollDelay = 0
	}
	maxPolls := cfg.ExportMaxPolls
	if maxPolls <= 0 {
		maxPolls = defaultExportMaxPolls
	}
	return &Service{
		db:               cfg.DB,
		accounts:         cfg.Accounts,
		eventBus:         cfg.EventBus,
		now:              clock,
		progressThrottle: throttle,
		exportPollDelay:  pollDelay,
		exportMaxPolls:   maxPolls,
		activeByAccount:  make(map[string]*activeSnapshotHandle),
		activeByID:       make(map[string]*activeSnapshotHandle),
	}
}

// Start 创建并异步启动指定账号的云端目录树元数据快照，立即返回初始 Snapshot 视图（供 API 返回 202）。
// 同一账号同时仅允许存在 1 个活跃快照，冲突返回 ErrSnapshotAlreadyRunning。
func (s *Service) Start(ctx context.Context, in StartInput) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}
	if s.accounts == nil {
		return nil, fmt.Errorf("%w: account runtime is not configured", ErrInvalidInput)
	}

	accountID := strings.TrimSpace(in.AccountID)
	if accountID == "" {
		return nil, fmt.Errorf("%w: account_id is required", ErrInvalidInput)
	}
	if err := s.ensureAccountExists(ctx, accountID); err != nil {
		return nil, err
	}

	rootCID := strings.TrimSpace(in.RootCID)
	if rootCID == "" {
		rootCID = "0"
	}
	rootDisplay := strings.TrimSpace(in.RootPathDisplay)
	if rootDisplay == "" {
		rootDisplay = "/"
	}

	mode := strings.TrimSpace(in.Mode)
	if mode == "" {
		mode = ModeAuto
	}
	if !isValidMode(mode) {
		return nil, fmt.Errorf("%w: unsupported mode %q", ErrInvalidInput, mode)
	}

	pageSize := in.PageSize
	if pageSize == 0 {
		pageSize = DefaultPageSize
	}
	if pageSize < MinPageSize || pageSize > MaxPageSize {
		return nil, fmt.Errorf("%w: page_size %d must be between %d and %d", ErrInvalidInput, pageSize, MinPageSize, MaxPageSize)
	}

	strategyInit := StrategyPagedBFS
	if mode == ModeExportDir {
		strategyInit = StrategyExportDir
	}

	snapID := uuid.NewString()
	runCtx, cancel := context.WithCancel(context.Background())
	handle := &activeSnapshotHandle{
		snapshotID: snapID,
		accountID:  accountID,
		cancel:     cancel,
		done:       make(chan struct{}),
	}

	if err := s.reserveAccountSlot(ctx, handle); err != nil {
		cancel()
		return nil, err
	}

	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, txErr := conn.ExecContext(ctx, `
			INSERT INTO tree_snapshots (
				id, account_id, root_cid, root_path_display, mode_requested, strategy_used,
				channel_used, status, page_size, dirs_scanned, files_scanned, total_bytes,
				pending_dirs, requests_made, export_id, cursor_json, error_message,
				started_at, finished_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, '', ?, ?, 0, 0, 0, 1, 0, '', '{}', '', ?, NULL, ?)`,
			snapID, accountID, rootCID, rootDisplay, mode, strategyInit,
			StatusRunning, pageSize, nowStr, nowStr,
		); txErr != nil {
			return fmt.Errorf("insert tree_snapshots: %w", txErr)
		}
		if _, txErr := conn.ExecContext(ctx, `
			INSERT INTO tree_snapshot_queue (snapshot_id, dir_cid, dir_rel_path, next_offset, state, updated_at)
			VALUES (?, ?, '', 0, ?, ?)`,
			snapID, rootCID, queueStatePending, nowStr,
		); txErr != nil {
			return fmt.Errorf("init tree_snapshot_queue root: %w", txErr)
		}
		return nil
	})
	if err != nil {
		s.releaseHandle(handle)
		cancel()
		return nil, err
	}

	initial, err := s.Get(ctx, snapID)
	if err != nil {
		s.releaseHandle(handle)
		cancel()
		return nil, err
	}

	s.emitUpdated(*initial)
	go s.runWorker(runCtx, handle, *initial, false)
	return initial, nil
}

// Resume 对处于 cancelled / paused / paused_risk / interrupted / failed 且仍有未完成队列的快照执行零重复断点续扫。
func (s *Service) Resume(ctx context.Context, snapshotID string) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}
	if s.accounts == nil {
		return nil, fmt.Errorf("%w: account runtime is not configured", ErrInvalidInput)
	}

	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return nil, ErrSnapshotNotFound
	}

	snap, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !isResumableStatus(snap.Status) {
		return nil, fmt.Errorf("%w: snapshot status %q cannot be resumed", ErrSnapshotNotResumable, snap.Status)
	}

	remaining, err := s.countUnfinishedQueue(ctx, id)
	if err != nil {
		return nil, err
	}
	if remaining <= 0 {
		return nil, fmt.Errorf("%w: no pending directories in queue", ErrSnapshotNotResumable)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	handle := &activeSnapshotHandle{
		snapshotID: snap.ID,
		accountID:  snap.AccountID,
		cancel:     cancel,
		done:       make(chan struct{}),
	}

	if err := s.reserveAccountSlot(ctx, handle); err != nil {
		cancel()
		return nil, err
	}

	nowStr := s.now().UTC().Format(utcTimestampLayout)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, txErr := conn.ExecContext(ctx, `
			UPDATE tree_snapshot_queue
			SET state = ?, updated_at = ?
			WHERE snapshot_id = ? AND state = ?`,
			queueStatePending, nowStr, snap.ID, queueStateInProgress,
		); txErr != nil {
			return fmt.Errorf("reset in_progress queue items: %w", txErr)
		}
		var pending int64
		if txErr := conn.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM tree_snapshot_queue WHERE snapshot_id = ? AND state != ?`,
			snap.ID, queueStateDone,
		).Scan(&pending); txErr != nil {
			return fmt.Errorf("count pending queue items: %w", txErr)
		}
		if pending <= 0 {
			return fmt.Errorf("%w: no pending directories in queue", ErrSnapshotNotResumable)
		}
		if _, txErr := conn.ExecContext(ctx, `
			UPDATE tree_snapshots
			SET status = ?, pending_dirs = ?, error_message = '', finished_at = NULL, updated_at = ?
			WHERE id = ?`,
			StatusRunning, pending, nowStr, snap.ID,
		); txErr != nil {
			return fmt.Errorf("mark snapshot running on resume: %w", txErr)
		}
		return nil
	})
	if err != nil {
		s.releaseHandle(handle)
		cancel()
		return nil, err
	}

	resumed, err := s.Get(ctx, snap.ID)
	if err != nil {
		s.releaseHandle(handle)
		cancel()
		return nil, err
	}

	s.emitUpdated(*resumed)
	go s.runWorker(runCtx, handle, *resumed, true)
	return resumed, nil
}

// Cancel 取消运行中的快照任务并将状态置为 cancelled，完整保留 tree_snapshot_queue 中未完成条目以支持断点续扫。
func (s *Service) Cancel(ctx context.Context, snapshotID string) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(snapshotID)
	if id == "" {
		return nil, ErrSnapshotNotFound
	}

	s.mu.Lock()
	handle := s.activeByID[id]
	s.mu.Unlock()

	if handle != nil {
		handle.stopKind.CompareAndSwap(stopKindNone, stopKindCancel)
		handle.cancel()
		select {
		case <-handle.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return s.Get(ctx, id)
	}

	snap, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if snap.Status != StatusRunning && snap.Status != StatusPending {
		return nil, ErrSnapshotNotRunning
	}

	nowStr := s.now().UTC().Format(utcTimestampLayout)
	if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, txErr := conn.ExecContext(ctx, `
			UPDATE tree_snapshot_queue
			SET state = ?, updated_at = ?
			WHERE snapshot_id = ? AND state = ?`,
			queueStatePending, nowStr, id, queueStateInProgress,
		); txErr != nil {
			return txErr
		}
		var pending int64
		if txErr := conn.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM tree_snapshot_queue WHERE snapshot_id = ? AND state != ?`,
			id, queueStateDone,
		).Scan(&pending); txErr != nil {
			return txErr
		}
		_, txErr := conn.ExecContext(ctx, `
			UPDATE tree_snapshots
			SET status = ?, pending_dirs = ?, error_message = 'cancelled by user', finished_at = ?, updated_at = ?
			WHERE id = ?`,
			StatusCancelled, pending, nowStr, nowStr, id,
		)
		return txErr
	}); err != nil {
		return nil, fmt.Errorf("cancel stale snapshot %s: %w", id, err)
	}

	updated, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	s.emitUpdated(*updated)
	return updated, nil
}

// Wait 等待指定快照的异步后台协程收敛结束，返回最新持久态 Snapshot。
func (s *Service) Wait(ctx context.Context, snapshotID string) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	handle := s.activeByID[snapshotID]
	s.mu.Unlock()

	if handle != nil {
		select {
		case <-handle.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Get(ctx, snapshotID)
}

// RunSync 同步发起并等待云端元数据快照执行结束（便于定时巡检编排与确定性单测调用）。
func (s *Service) RunSync(ctx context.Context, in StartInput) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	snap, err := s.Start(ctx, in)
	if err != nil {
		return nil, err
	}
	finalSnap, waitErr := s.Wait(ctx, snap.ID)
	if waitErr != nil {
		_, _ = s.Cancel(context.Background(), snap.ID)
		return nil, waitErr
	}
	return finalSnap, nil
}

// Stop 在优雅停机阶段通知全部活跃快照保存断点队列并标记 interrupted，等待协程收敛退出。
func (s *Service) Stop(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	handles := make([]*activeSnapshotHandle, 0, len(s.activeByID))
	for _, h := range s.activeByID {
		h.stopKind.CompareAndSwap(stopKindNone, stopKindShutdown)
		h.cancel()
		handles = append(handles, h)
	}
	s.mu.Unlock()

	for _, h := range handles {
		select {
		case <-h.done:
		case <-ctx.Done():
			return
		}
	}
}

// RecoverInterrupted 服务启动自愈：将遗留 running/pending 快照标记为 interrupted 并保留断点续扫队列。
func (s *Service) RecoverInterrupted(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return 0, nil
	}
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	var recovered int64
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, txErr := conn.ExecContext(ctx, `
			UPDATE tree_snapshot_queue
			SET state = ?, updated_at = ?
			WHERE state = ?
			  AND snapshot_id IN (SELECT id FROM tree_snapshots WHERE status IN (?, ?))`,
			queueStatePending, nowStr, queueStateInProgress, StatusRunning, StatusPending,
		); txErr != nil {
			return fmt.Errorf("reset interrupted queue rows: %w", txErr)
		}
		res, txErr := conn.ExecContext(ctx, `
			UPDATE tree_snapshots
			SET status = ?,
			    pending_dirs = (
			        SELECT COUNT(*) FROM tree_snapshot_queue q
			        WHERE q.snapshot_id = tree_snapshots.id AND q.state != ?
			    ),
			    error_message = CASE WHEN error_message = '' THEN 'interrupted by service restart' ELSE error_message END,
			    finished_at = ?,
			    updated_at = ?
			WHERE status IN (?, ?)`,
			StatusInterrupted, queueStateDone, nowStr, nowStr, StatusRunning, StatusPending,
		)
		if txErr != nil {
			return fmt.Errorf("recover interrupted tree_snapshots: %w", txErr)
		}
		recovered, _ = res.RowsAffected()
		return nil
	})
	return recovered, err
}

// Get 按 ID 查询单条云端元数据快照记录。
func (s *Service) Get(ctx context.Context, id string) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, root_cid, root_path_display, mode_requested, strategy_used,
		       channel_used, status, page_size, dirs_scanned, files_scanned, total_bytes,
		       pending_dirs, requests_made, export_id, cursor_json, error_message,
		       started_at, finished_at, updated_at
		FROM tree_snapshots
		WHERE id = ?`, strings.TrimSpace(id))

	snap, err := scanSnapshotRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSnapshotNotFound
		}
		return nil, fmt.Errorf("query tree_snapshot %s: %w", id, err)
	}
	s.decorateSnapshot(ctx, &snap)
	return &snap, nil
}

// List 按条件分页查询云端元数据快照历史（按 started_at DESC 排序）。
func (s *Service) List(ctx context.Context, filter ListFilter) ([]Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		clauses []string
		args    []any
	)
	if acc := strings.TrimSpace(filter.AccountID); acc != "" {
		clauses = append(clauses, "account_id = ?")
		args = append(args, acc)
	}
	if rc := strings.TrimSpace(filter.RootCID); rc != "" {
		clauses = append(clauses, "root_cid = ?")
		args = append(args, rc)
	}
	if st := strings.TrimSpace(filter.Status); st != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, st)
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	query := `
		SELECT id, account_id, root_cid, root_path_display, mode_requested, strategy_used,
		       channel_used, status, page_size, dirs_scanned, files_scanned, total_bytes,
		       pending_dirs, requests_made, export_id, cursor_json, error_message,
		       started_at, finished_at, updated_at
		FROM tree_snapshots`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY started_at DESC, id DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list tree_snapshots: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]Snapshot, 0)
	for rows.Next() {
		snap, scanErr := scanSnapshotRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		s.decorateSnapshot(ctx, &snap)
		out = append(out, snap)
	}
	return out, rows.Err()
}

// LatestCompleted 返回指定账号（及可选 rootCID）最近一次已完成的云端元数据快照。
func (s *Service) LatestCompleted(ctx context.Context, accountID, rootCID string) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	acc := strings.TrimSpace(accountID)
	if acc == "" {
		return nil, fmt.Errorf("%w: account_id is required", ErrInvalidInput)
	}

	var (
		query string
		args  []any
	)
	if rc := strings.TrimSpace(rootCID); rc != "" {
		query = `
			SELECT id, account_id, root_cid, root_path_display, mode_requested, strategy_used,
			       channel_used, status, page_size, dirs_scanned, files_scanned, total_bytes,
			       pending_dirs, requests_made, export_id, cursor_json, error_message,
			       started_at, finished_at, updated_at
			FROM tree_snapshots
			WHERE account_id = ? AND root_cid = ? AND status = ?
			ORDER BY finished_at DESC, started_at DESC
			LIMIT 1`
		args = []any{acc, rc, StatusCompleted}
	} else {
		query = `
			SELECT id, account_id, root_cid, root_path_display, mode_requested, strategy_used,
			       channel_used, status, page_size, dirs_scanned, files_scanned, total_bytes,
			       pending_dirs, requests_made, export_id, cursor_json, error_message,
			       started_at, finished_at, updated_at
			FROM tree_snapshots
			WHERE account_id = ? AND status = ?
			ORDER BY finished_at DESC, started_at DESC
			LIMIT 1`
		args = []any{acc, StatusCompleted}
	}

	row := s.db.QueryRowContext(ctx, query, args...)
	snap, err := scanSnapshotRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrSnapshotNotFound
		}
		return nil, fmt.Errorf("query latest completed snapshot: %w", err)
	}
	s.decorateSnapshot(ctx, &snap)
	return &snap, nil
}

func (s *Service) runWorker(runCtx context.Context, handle *activeSnapshotHandle, snap Snapshot, isResume bool) {
	defer func() {
		s.releaseHandle(handle)
		handle.cancel()
		close(handle.done)
	}()

	riskGuard := s.accounts.RiskGuard()
	if riskGuard != nil {
		if circuitErr := riskGuard.CheckCircuit(snap.AccountID); circuitErr != nil {
			s.finalizeNonComplete(&snap, StatusPausedRisk, redact.Text(circuitErr.Error()), false)
			return
		}
	}

	cloud, err := s.accounts.GetProvider(runCtx, snap.AccountID)
	if err != nil {
		s.handleExecutionError(runCtx, handle, &snap, nil, riskGuard, err)
		return
	}

	if snap.ChannelUsed == "" {
		if ch := cloud.Capabilities().Channel; ch != "" {
			snap.ChannelUsed = string(ch)
		}
	}

	// 策略探测：仅在显式请求 export_dir 且尚未进入分页 BFS 续扫进度时尝试 DirTreeExporter；
	// auto 模式默认直接执行低风控持久化队列 paged_bfs，保障完整 SHA-1/体积元数据与云端严格零写入。
	shouldTryExportDir := snap.ModeRequested == ModeExportDir &&
		snap.StrategyUsed != StrategyExportDirFallbackBFS &&
		(!isResume || (snap.DirsScanned == 0 && snap.FilesScanned == 0))

	if shouldTryExportDir {
		completed, handledErr := s.tryExportDirStrategy(runCtx, handle, &snap, cloud, riskGuard)
		if completed || handledErr {
			return
		}
	}

	s.runPagedBFS(runCtx, handle, &snap, cloud, riskGuard)
}

func (s *Service) tryExportDirStrategy(
	runCtx context.Context,
	handle *activeSnapshotHandle,
	snap *Snapshot,
	cloud provider.CloudProvider,
	riskGuard *risk.Guard,
) (completed bool, stopped bool) {
	exporter, ok := cloud.(provider.DirTreeExporter)
	if !ok || !cloud.Capabilities().ExportDir {
		s.markFallbackToBFS(snap)
		return false, false
	}

	if err := waitRiskIfDirectProvider(runCtx, cloud, riskGuard, snap.AccountID); err != nil {
		s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, err)
		return false, true
	}

	task, err := exporter.StartExportDir(runCtx, provider.ExportDirRequest{
		RootCID:   snap.RootCID,
		TargetCID: snap.RootCID,
	})
	snap.RequestsMade++
	if err != nil {
		if isExportFallbackError(err) {
			s.markFallbackToBFS(snap)
			return false, false
		}
		s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, err)
		return false, true
	}

	if task != nil {
		snap.ExportID = strings.TrimSpace(task.ExportID)
		if task.ChannelUsed != "" {
			snap.ChannelUsed = string(task.ChannelUsed)
		}
	}
	if snap.ExportID == "" {
		s.markFallbackToBFS(snap)
		return false, false
	}
	s.persistProgressSnapshot(snap)

	for poll := 0; poll < s.exportMaxPolls; poll++ {
		if runCtx.Err() != nil {
			s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, runCtx.Err())
			return false, true
		}
		if poll > 0 && s.exportPollDelay > 0 {
			if err := sleepWithContext(runCtx, s.exportPollDelay); err != nil {
				s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, err)
				return false, true
			}
		}

		if err := waitRiskIfDirectProvider(runCtx, cloud, riskGuard, snap.AccountID); err != nil {
			s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, err)
			return false, true
		}
		st, pollErr := exporter.PollExportDir(runCtx, snap.ExportID)
		snap.RequestsMade++
		if pollErr != nil {
			if isExportFallbackError(pollErr) {
				s.markFallbackToBFS(snap)
				return false, false
			}
			s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, pollErr)
			return false, true
		}
		if st != nil && st.ChannelUsed != "" {
			snap.ChannelUsed = string(st.ChannelUsed)
		}
		if st == nil || !st.Completed {
			continue
		}

		if hasCompleteExportEntries(st.Entries) {
			if err := s.ingestExportedEntries(snap, st.Entries); err != nil {
				s.finalizeNonComplete(snap, StatusFailed, redact.Text(err.Error()), false)
				return false, true
			}
			s.emitProgress(*snap, "")
			s.emitUpdated(*snap)
			return true, false
		}

		// 原生 export_dir 仅返回目录树文本文件句柄（缺 sha1/size/mtime），按双策略设计透明回退至 paged_bfs。
		s.markFallbackToBFS(snap)
		return false, false
	}

	// 轮询超限仍未完成，透明回退至低风控 paged_bfs。
	s.markFallbackToBFS(snap)
	return false, false
}

func (s *Service) markFallbackToBFS(snap *Snapshot) {
	snap.StrategyUsed = StrategyExportDirFallbackBFS
	s.persistProgressSnapshot(snap)
}

func (s *Service) ingestExportedEntries(snap *Snapshot, entries []provider.DirEntry) error {
	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)
	relPaths := computeExportedRelPaths(snap.RootCID, entries)

	var (
		dirsCount  int64 = 1 // 包含根目录自身
		filesCount int64
		totalBytes int64
	)

	err := s.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
		stmt, prepErr := conn.PrepareContext(context.Background(), `
			INSERT INTO remote_tree_cache (
				id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code,
				remote_updated_at, cached_at, snapshot_id, rel_path
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id, file_id) DO UPDATE SET
				parent_cid = excluded.parent_cid,
				name = excluded.name,
				is_dir = excluded.is_dir,
				size = excluded.size,
				sha1 = excluded.sha1,
				pick_code = excluded.pick_code,
				remote_updated_at = excluded.remote_updated_at,
				cached_at = excluded.cached_at,
				snapshot_id = excluded.snapshot_id,
				rel_path = excluded.rel_path`)
		if prepErr != nil {
			return prepErr
		}
		defer func() { _ = stmt.Close() }()

		for _, e := range entries {
			fileID := strings.TrimSpace(e.FileID)
			if fileID == "" {
				continue
			}
			parentCID := strings.TrimSpace(e.ParentCID)
			if parentCID == "" {
				parentCID = snap.RootCID
			}
			isDirInt := 0
			size := e.Size
			sha1 := strings.ToUpper(strings.TrimSpace(e.SHA1))
			if e.IsDir {
				isDirInt = 1
				size = 0
				sha1 = ""
				dirsCount++
			} else {
				if size < 0 {
					size = 0
				}
				filesCount++
				totalBytes += size
			}
			var remUpdated any
			if !e.UpdatedAt.IsZero() {
				remUpdated = e.UpdatedAt.UTC().Format(utcTimestampLayout)
			}
			if _, execErr := stmt.ExecContext(context.Background(),
				uuid.NewString(), snap.AccountID, fileID, parentCID, e.Name,
				isDirInt, size, sha1, e.PickCode, remUpdated, nowStr, snap.ID, relPaths[fileID],
			); execErr != nil {
				return fmt.Errorf("upsert exported entry %s: %w", fileID, execErr)
			}
		}

		visitedDirs := make(map[string]struct{})
		visitedDirs[snap.RootCID] = struct{}{}
		for _, e := range entries {
			if e.IsDir {
				if fid := strings.TrimSpace(e.FileID); fid != "" {
					visitedDirs[fid] = struct{}{}
				}
			}
		}
		for dirCID := range visitedDirs {
			if err := cleanupStaleDirChildrenTx(conn, snap.AccountID, dirCID, snap.ID); err != nil {
				return err
			}
		}
		if err := cleanupSubtreeOrphansTx(conn, snap.AccountID, snap.RootCID, snap.ID); err != nil {
			return err
		}

		if _, execErr := conn.ExecContext(context.Background(), `DELETE FROM tree_snapshot_queue WHERE snapshot_id = ?`, snap.ID); execErr != nil {
			return execErr
		}

		snap.StrategyUsed = StrategyExportDir
		snap.Status = StatusCompleted
		snap.DirsScanned = dirsCount
		snap.FilesScanned = filesCount
		snap.TotalBytes = totalBytes
		snap.PendingDirs = 0
		snap.CursorJSON = "{}"
		snap.ErrorMessage = ""
		snap.FinishedAt = &now
		snap.UpdatedAt = now
		snap.Running = false
		snap.Resumable = false

		_, execErr := conn.ExecContext(context.Background(), `
			UPDATE tree_snapshots
			SET strategy_used = ?, channel_used = ?, status = ?, dirs_scanned = ?,
			    files_scanned = ?, total_bytes = ?, pending_dirs = 0, requests_made = ?,
			    export_id = ?, cursor_json = '{}', error_message = '', finished_at = ?, updated_at = ?
			WHERE id = ?`,
			snap.StrategyUsed, snap.ChannelUsed, snap.Status, snap.DirsScanned,
			snap.FilesScanned, snap.TotalBytes, snap.RequestsMade,
			snap.ExportID, nowStr, nowStr, snap.ID,
		)
		return execErr
	})
	return err
}

func (s *Service) runPagedBFS(
	runCtx context.Context,
	handle *activeSnapshotHandle,
	snap *Snapshot,
	cloud provider.CloudProvider,
	riskGuard *risk.Guard,
) {
	if snap.StrategyUsed != StrategyExportDirFallbackBFS {
		snap.StrategyUsed = StrategyPagedBFS
	}

	var lastProgressEmit time.Time

	for {
		if runCtx.Err() != nil {
			s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, runCtx.Err())
			return
		}

		item, found, err := s.claimNextQueueItem(snap.ID)
		if err != nil {
			s.finalizeNonComplete(snap, StatusFailed, redact.Text(err.Error()), false)
			return
		}
		if !found {
			break
		}

		offset := item.NextOffset
		for {
			if runCtx.Err() != nil {
				s.resetQueueItemPending(item.ID, offset)
				s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, runCtx.Err())
				return
			}

			if err := waitRiskIfDirectProvider(runCtx, cloud, riskGuard, snap.AccountID); err != nil {
				s.resetQueueItemPending(item.ID, offset)
				s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, err)
				return
			}

			listing, listErr := cloud.ListDir(runCtx, item.DirCID, offset, int64(snap.PageSize))
			if listErr != nil {
				s.resetQueueItemPending(item.ID, offset)
				s.handleExecutionError(runCtx, handle, snap, cloud, riskGuard, listErr)
				return
			}

			snap.RequestsMade++
			if listing != nil && listing.ChannelUsed != "" {
				snap.ChannelUsed = string(listing.ChannelUsed)
			}

			var entries []provider.DirEntry
			var hasMore bool
			if listing != nil {
				entries = listing.Entries
				hasMore = listing.HasMore && len(entries) > 0
			}
			nextOffset := offset + int64(len(entries))

			commitErr := s.commitBFSPage(snap, item, entries, nextOffset, !hasMore)
			if commitErr != nil {
				s.resetQueueItemPending(item.ID, offset)
				s.finalizeNonComplete(snap, StatusFailed, redact.Text(commitErr.Error()), false)
				return
			}

			now := s.now().UTC()
			if lastProgressEmit.IsZero() || s.progressThrottle == 0 || now.Sub(lastProgressEmit) >= s.progressThrottle {
				s.emitProgress(*snap, item.DirRelPath)
				lastProgressEmit = now
			}

			if !hasMore {
				break
			}
			offset = nextOffset
		}
	}

	// 整树全部目录扫描完成：执行子树孤儿清理、清空已完成队列并写入最终聚合汇总。
	if err := s.finalizeCompletedBFS(snap); err != nil {
		s.finalizeNonComplete(snap, StatusFailed, redact.Text(err.Error()), false)
		return
	}

	s.emitProgress(*snap, "")
	s.emitUpdated(*snap)
}

func (s *Service) claimNextQueueItem(snapshotID string) (queueItem, bool, error) {
	var (
		item  queueItem
		found bool
	)
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	err := s.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
		row := conn.QueryRowContext(context.Background(), `
			SELECT id, dir_cid, dir_rel_path, next_offset
			FROM tree_snapshot_queue
			WHERE snapshot_id = ? AND state = ?
			ORDER BY id ASC
			LIMIT 1`, snapshotID, queueStatePending)
		if scanErr := row.Scan(&item.ID, &item.DirCID, &item.DirRelPath, &item.NextOffset); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return nil
			}
			return scanErr
		}
		found = true
		_, updErr := conn.ExecContext(context.Background(), `
			UPDATE tree_snapshot_queue SET state = ?, updated_at = ? WHERE id = ?`,
			queueStateInProgress, nowStr, item.ID,
		)
		return updErr
	})
	return item, found, err
}

func (s *Service) resetQueueItemPending(queueRowID, nextOffset int64) {
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	_, _ = s.db.ExecContext(context.Background(), `
		UPDATE tree_snapshot_queue
		SET state = ?, next_offset = ?, updated_at = ?
		WHERE id = ? AND state != ?`,
		queueStatePending, nextOffset, nowStr, queueRowID, queueStateDone,
	)
}

func (s *Service) commitBFSPage(
	snap *Snapshot,
	item queueItem,
	entries []provider.DirEntry,
	nextOffset int64,
	dirFinished bool,
) error {
	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)

	cursorBytes, _ := json.Marshal(map[string]any{
		"dir_cid":      item.DirCID,
		"dir_rel_path": item.DirRelPath,
		"next_offset":  nextOffset,
	})
	cursorJSON := string(cursorBytes)

	return s.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
		upsertStmt, err := conn.PrepareContext(context.Background(), `
			INSERT INTO remote_tree_cache (
				id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code,
				remote_updated_at, cached_at, snapshot_id, rel_path
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(account_id, file_id) DO UPDATE SET
				parent_cid = excluded.parent_cid,
				name = excluded.name,
				is_dir = excluded.is_dir,
				size = excluded.size,
				sha1 = excluded.sha1,
				pick_code = excluded.pick_code,
				remote_updated_at = excluded.remote_updated_at,
				cached_at = excluded.cached_at,
				snapshot_id = excluded.snapshot_id,
				rel_path = excluded.rel_path`)
		if err != nil {
			return fmt.Errorf("prepare remote_tree_cache upsert: %w", err)
		}
		defer func() { _ = upsertStmt.Close() }()

		enqueueStmt, err := conn.PrepareContext(context.Background(), `
			INSERT OR IGNORE INTO tree_snapshot_queue (
				snapshot_id, dir_cid, dir_rel_path, next_offset, state, updated_at
			) VALUES (?, ?, ?, 0, ?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare tree_snapshot_queue insert: %w", err)
		}
		defer func() { _ = enqueueStmt.Close() }()

		var pageFiles, pageBytes int64
		for _, entry := range entries {
			fileID := strings.TrimSpace(entry.FileID)
			if fileID == "" {
				continue
			}
			relPath := entry.Name
			if item.DirRelPath != "" {
				relPath = item.DirRelPath + "/" + entry.Name
			}

			isDirInt := 0
			size := entry.Size
			sha1 := strings.ToUpper(strings.TrimSpace(entry.SHA1))
			if entry.IsDir {
				isDirInt = 1
				size = 0
				sha1 = ""
			} else {
				if size < 0 {
					size = 0
				}
				pageFiles++
				pageBytes += size
			}

			var remUpdated any
			if !entry.UpdatedAt.IsZero() {
				remUpdated = entry.UpdatedAt.UTC().Format(utcTimestampLayout)
			}

			if _, execErr := upsertStmt.ExecContext(context.Background(),
				uuid.NewString(), snap.AccountID, fileID, item.DirCID, entry.Name,
				isDirInt, size, sha1, entry.PickCode, remUpdated, nowStr, snap.ID, relPath,
			); execErr != nil {
				return fmt.Errorf("upsert remote_tree_cache %s: %w", fileID, execErr)
			}

			if entry.IsDir {
				if _, qErr := enqueueStmt.ExecContext(context.Background(),
					snap.ID, fileID, relPath, queueStatePending, nowStr,
				); qErr != nil {
					return fmt.Errorf("enqueue subdir %s: %w", fileID, qErr)
				}
			}
		}

		if dirFinished {
			// 单目录全部分页拉完后：清理该目录在本轮未出现的过期直属项及已移除子目录遗留的后代节点。
			if err := cleanupStaleDirChildrenTx(conn, snap.AccountID, item.DirCID, snap.ID); err != nil {
				return fmt.Errorf("cleanup stale children for dir %s: %w", item.DirCID, err)
			}
			if _, err := conn.ExecContext(context.Background(), `
				UPDATE tree_snapshot_queue
				SET next_offset = ?, state = ?, updated_at = ?
				WHERE id = ?`,
				nextOffset, queueStateDone, nowStr, item.ID,
			); err != nil {
				return fmt.Errorf("mark queue item done: %w", err)
			}
		} else {
			if _, err := conn.ExecContext(context.Background(), `
				UPDATE tree_snapshot_queue
				SET next_offset = ?, updated_at = ?
				WHERE id = ?`,
				nextOffset, nowStr, item.ID,
			); err != nil {
				return fmt.Errorf("advance queue next_offset: %w", err)
			}
		}

		var dirsDone, dirsPending int64
		if err := conn.QueryRowContext(context.Background(), `
			SELECT
				COALESCE(SUM(CASE WHEN state = ? THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN state != ? THEN 1 ELSE 0 END), 0)
			FROM tree_snapshot_queue
			WHERE snapshot_id = ?`,
			queueStateDone, queueStateDone, snap.ID,
		).Scan(&dirsDone, &dirsPending); err != nil {
			return fmt.Errorf("query queue progress counters: %w", err)
		}

		snap.DirsScanned = dirsDone
		snap.FilesScanned += pageFiles
		snap.TotalBytes += pageBytes
		snap.PendingDirs = dirsPending
		snap.CursorJSON = cursorJSON
		snap.UpdatedAt = now

		if _, err := conn.ExecContext(context.Background(), `
			UPDATE tree_snapshots
			SET strategy_used = ?, channel_used = ?, dirs_scanned = ?, files_scanned = ?,
			    total_bytes = ?, pending_dirs = ?, requests_made = ?, cursor_json = ?, updated_at = ?
			WHERE id = ?`,
			snap.StrategyUsed, snap.ChannelUsed, snap.DirsScanned, snap.FilesScanned,
			snap.TotalBytes, snap.PendingDirs, snap.RequestsMade, snap.CursorJSON, nowStr, snap.ID,
		); err != nil {
			return fmt.Errorf("update tree_snapshots progress: %w", err)
		}
		return nil
	})
}

func (s *Service) finalizeCompletedBFS(snap *Snapshot) error {
	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)

	return s.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
		if err := cleanupSubtreeOrphansTx(conn, snap.AccountID, snap.RootCID, snap.ID); err != nil {
			return fmt.Errorf("cleanup subtree orphans: %w", err)
		}

		var dirsDone int64
		if err := conn.QueryRowContext(context.Background(), `
			SELECT COUNT(*) FROM tree_snapshot_queue WHERE snapshot_id = ? AND state = ?`,
			snap.ID, queueStateDone,
		).Scan(&dirsDone); err != nil {
			return fmt.Errorf("count completed dirs: %w", err)
		}

		var filesCount, totalBytes int64
		if err := conn.QueryRowContext(context.Background(), `
			SELECT COUNT(*), COALESCE(SUM(size), 0)
			FROM remote_tree_cache
			WHERE account_id = ? AND snapshot_id = ? AND is_dir = 0`,
			snap.AccountID, snap.ID,
		).Scan(&filesCount, &totalBytes); err != nil {
			return fmt.Errorf("aggregate snapshot file stats: %w", err)
		}

		if _, err := conn.ExecContext(context.Background(), `DELETE FROM tree_snapshot_queue WHERE snapshot_id = ?`, snap.ID); err != nil {
			return fmt.Errorf("clear completed queue: %w", err)
		}

		snap.Status = StatusCompleted
		snap.DirsScanned = dirsDone
		snap.FilesScanned = filesCount
		snap.TotalBytes = totalBytes
		snap.PendingDirs = 0
		snap.CursorJSON = "{}"
		snap.ErrorMessage = ""
		snap.FinishedAt = &now
		snap.UpdatedAt = now
		snap.Running = false
		snap.Resumable = false

		_, err := conn.ExecContext(context.Background(), `
			UPDATE tree_snapshots
			SET strategy_used = ?, channel_used = ?, status = ?, dirs_scanned = ?,
			    files_scanned = ?, total_bytes = ?, pending_dirs = 0, requests_made = ?,
			    cursor_json = '{}', error_message = '', finished_at = ?, updated_at = ?
			WHERE id = ?`,
			snap.StrategyUsed, snap.ChannelUsed, snap.Status, snap.DirsScanned,
			snap.FilesScanned, snap.TotalBytes, snap.RequestsMade,
			nowStr, nowStr, snap.ID,
		)
		return err
	})
}

// cleanupStaleDirChildrenTx 在单个目录分页全部拉完后，递归清理该目录下本轮未出现的过期直属项及已删除子目录的后代缓存。
// 仅删除 snapshot_id != currentSnapshotID 的记录，绝不误删本轮已迁移至其他活跃目录的节点，也绝不波及其他子树。
func cleanupStaleDirChildrenTx(conn *sql.Conn, accountID, parentCID, snapshotID string) error {
	_, err := conn.ExecContext(context.Background(), `
		WITH RECURSIVE stale_tree(fid) AS (
			SELECT file_id
			FROM remote_tree_cache
			WHERE account_id = ? AND parent_cid = ? AND snapshot_id != ?
			UNION
			SELECT c.file_id
			FROM remote_tree_cache c
			JOIN stale_tree st ON c.parent_cid = st.fid
			WHERE c.account_id = ? AND c.snapshot_id != ?
		)
		DELETE FROM remote_tree_cache
		WHERE account_id = ? AND file_id IN (SELECT fid FROM stale_tree)`,
		accountID, parentCID, snapshotID,
		accountID, snapshotID,
		accountID,
	)
	return err
}

// cleanupSubtreeOrphansTx 在整树快照完成时执行子树孤儿节点清理：
//   - 全盘快照（root_cid == "0"）：清理该账号下不属于本次快照的所有遗留孤儿节点；
//   - 指定子目录快照（root_cid != "0"）：清理历史同根快照遗留的未命中孤儿节点，绝不误删其他无关子树。
func cleanupSubtreeOrphansTx(conn *sql.Conn, accountID, rootCID, snapshotID string) error {
	if rootCID == "0" {
		_, err := conn.ExecContext(context.Background(), `
			DELETE FROM remote_tree_cache
			WHERE account_id = ? AND snapshot_id != ?`,
			accountID, snapshotID,
		)
		return err
	}
	_, err := conn.ExecContext(context.Background(), `
		DELETE FROM remote_tree_cache
		WHERE account_id = ?
		  AND snapshot_id != ?
		  AND snapshot_id IN (
		      SELECT id FROM tree_snapshots
		      WHERE account_id = ? AND root_cid = ? AND id != ?
		  )`,
		accountID, snapshotID, accountID, rootCID, snapshotID,
	)
	return err
}

func (s *Service) handleExecutionError(
	runCtx context.Context,
	handle *activeSnapshotHandle,
	snap *Snapshot,
	cloud provider.CloudProvider,
	riskGuard *risk.Guard,
	err error,
) {
	safeMsg := redact.Text(err.Error())

	// 1. 风控 405/429/验证码或已处于熔断窗口：标记 paused_risk 并保留断点队列。
	if provider.IsRiskTrigger(err) || errors.Is(err, risk.ErrCircuitOpen) {
		if riskGuard != nil && provider.IsRiskTrigger(err) && !riskGuard.State(snap.AccountID).Paused {
			trigger := risk.TriggerRateLimit
			if provider.IsCaptchaRequired(err) {
				trigger = risk.TriggerCaptcha
			}
			riskGuard.TriggerCircuit(snap.AccountID, trigger, safeMsg)
		}
		s.finalizeNonComplete(snap, StatusPausedRisk, safeMsg, false)
		return
	}

	// 2. 认证过期：通知账号运行时 MarkAuthExpired，标记 failed 并保留断点队列（重新授权后可直接 Resume）。
	if provider.IsAuthExpired(err) {
		if s.accounts != nil {
			authType := resolveAuthExpiredChannel(err, cloud, snap.ChannelUsed)
			_ = s.accounts.MarkAuthExpired(context.Background(), snap.AccountID, authType, safeMsg)
		}
		s.finalizeNonComplete(snap, StatusFailed, safeMsg, false)
		return
	}

	// 3. 外部取消或服务优雅停机：按 stopKind 落库 cancelled 或 interrupted，完整保留断点队列。
	if runCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		switch handle.stopKind.Load() {
		case stopKindCancel:
			s.finalizeNonComplete(snap, StatusCancelled, "cancelled by user", false)
		case stopKindShutdown:
			s.finalizeNonComplete(snap, StatusInterrupted, "interrupted by service shutdown", false)
		default:
			s.finalizeNonComplete(snap, StatusCancelled, "cancelled", false)
		}
		return
	}

	// 4. 其他上游或系统错误：标记 failed 并保留断点队列以便故障恢复后断点续扫。
	s.finalizeNonComplete(snap, StatusFailed, safeMsg, false)
}

func (s *Service) finalizeNonComplete(snap *Snapshot, status, errMsg string, clearQueue bool) {
	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)
	safeErr := redact.Text(errMsg)

	_ = s.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
		if clearQueue {
			_, _ = conn.ExecContext(context.Background(), `DELETE FROM tree_snapshot_queue WHERE snapshot_id = ?`, snap.ID)
		} else {
			_, _ = conn.ExecContext(context.Background(), `
				UPDATE tree_snapshot_queue
				SET state = ?, updated_at = ?
				WHERE snapshot_id = ? AND state = ?`,
				queueStatePending, nowStr, snap.ID, queueStateInProgress,
			)
		}

		var dirsDone, dirsPending int64
		_ = conn.QueryRowContext(context.Background(), `
			SELECT
				COALESCE(SUM(CASE WHEN state = ? THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN state != ? THEN 1 ELSE 0 END), 0)
			FROM tree_snapshot_queue
			WHERE snapshot_id = ?`,
			queueStateDone, queueStateDone, snap.ID,
		).Scan(&dirsDone, &dirsPending)

		snap.Status = status
		snap.DirsScanned = dirsDone
		snap.PendingDirs = dirsPending
		snap.ErrorMessage = safeErr
		snap.FinishedAt = &now
		snap.UpdatedAt = now
		snap.Running = false
		snap.Resumable = isResumableStatus(status) && dirsPending > 0

		_, txErr := conn.ExecContext(context.Background(), `
			UPDATE tree_snapshots
			SET strategy_used = ?, channel_used = ?, status = ?, dirs_scanned = ?,
			    files_scanned = ?, total_bytes = ?, pending_dirs = ?, requests_made = ?,
			    export_id = ?, cursor_json = ?, error_message = ?, finished_at = ?, updated_at = ?
			WHERE id = ?`,
			snap.StrategyUsed, snap.ChannelUsed, snap.Status, snap.DirsScanned,
			snap.FilesScanned, snap.TotalBytes, snap.PendingDirs, snap.RequestsMade,
			snap.ExportID, snap.CursorJSON, snap.ErrorMessage, nowStr, nowStr, snap.ID,
		)
		return txErr
	})

	s.emitUpdated(*snap)
}

func (s *Service) persistProgressSnapshot(snap *Snapshot) {
	now := s.now().UTC()
	snap.UpdatedAt = now
	_, _ = s.db.ExecContext(context.Background(), `
		UPDATE tree_snapshots
		SET strategy_used = ?, channel_used = ?, requests_made = ?, export_id = ?, updated_at = ?
		WHERE id = ?`,
		snap.StrategyUsed, snap.ChannelUsed, snap.RequestsMade, snap.ExportID,
		now.Format(utcTimestampLayout), snap.ID,
	)
}

func (s *Service) reserveAccountSlot(ctx context.Context, handle *activeSnapshotHandle) error {
	s.mu.Lock()
	if _, exists := s.activeByAccount[handle.accountID]; exists {
		s.mu.Unlock()
		return ErrSnapshotAlreadyRunning
	}
	s.activeByAccount[handle.accountID] = handle
	s.activeByID[handle.snapshotID] = handle
	s.mu.Unlock()

	var activeInDB int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM tree_snapshots
		WHERE account_id = ? AND id != ? AND status IN (?, ?)`,
		handle.accountID, handle.snapshotID, StatusPending, StatusRunning,
	).Scan(&activeInDB)
	if err != nil {
		s.releaseHandle(handle)
		return fmt.Errorf("check active snapshot in db: %w", err)
	}
	if activeInDB > 0 {
		s.releaseHandle(handle)
		return ErrSnapshotAlreadyRunning
	}
	return nil
}

func (s *Service) releaseHandle(handle *activeSnapshotHandle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.activeByAccount[handle.accountID]; ok && cur == handle {
		delete(s.activeByAccount, handle.accountID)
	}
	if cur, ok := s.activeByID[handle.snapshotID]; ok && cur == handle {
		delete(s.activeByID, handle.snapshotID)
	}
}

func (s *Service) decorateSnapshot(ctx context.Context, snap *Snapshot) {
	s.mu.Lock()
	_, isActive := s.activeByID[snap.ID]
	s.mu.Unlock()
	snap.Running = isActive || snap.Status == StatusRunning || snap.Status == StatusPending
	if isResumableStatus(snap.Status) {
		if snap.PendingDirs > 0 {
			snap.Resumable = true
		} else if cnt, err := s.countUnfinishedQueue(ctx, snap.ID); err == nil && cnt > 0 {
			snap.PendingDirs = cnt
			snap.Resumable = true
		}
	}
}

func (s *Service) ensureAccountExists(ctx context.Context, accountID string) error {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM accounts WHERE id = ?`, accountID).Scan(&exists)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAccountNotFound
		}
		return fmt.Errorf("check account exists: %w", err)
	}
	return nil
}

func (s *Service) countUnfinishedQueue(ctx context.Context, snapshotID string) (int64, error) {
	var cnt int64
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM tree_snapshot_queue WHERE snapshot_id = ? AND state != ?`,
		snapshotID, queueStateDone,
	).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count unfinished snapshot queue: %w", err)
	}
	return cnt, nil
}

func (s *Service) emitProgress(snap Snapshot, currentDir string) {
	if s.eventBus == nil {
		return
	}
	now := s.now().UTC()
	s.eventBus.Publish(events.Event{
		Type:      EventSnapshotProgress,
		Timestamp: now,
		Payload: ProgressPayload{
			SnapshotID:      snap.ID,
			AccountID:       snap.AccountID,
			RootCID:         snap.RootCID,
			RootPathDisplay: snap.RootPathDisplay,
			Status:          snap.Status,
			StrategyUsed:    snap.StrategyUsed,
			ChannelUsed:     snap.ChannelUsed,
			DirsScanned:     snap.DirsScanned,
			FilesScanned:    snap.FilesScanned,
			TotalBytes:      snap.TotalBytes,
			PendingDirs:     snap.PendingDirs,
			RequestsMade:    snap.RequestsMade,
			CurrentDir:      currentDir,
			Timestamp:       now,
		},
	})
}

func (s *Service) emitUpdated(snap Snapshot) {
	if s.eventBus == nil {
		return
	}
	s.eventBus.Publish(events.Event{
		Type:      EventSnapshotUpdated,
		Timestamp: s.now().UTC(),
		Payload: UpdatedPayload{
			SnapshotID: snap.ID,
			AccountID:  snap.AccountID,
			Status:     snap.Status,
			Snapshot:   snap,
		},
	})
}

func (s *Service) withImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate tx: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if err := fn(conn); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit immediate tx: %w", err)
	}
	committed = true
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSnapshotRow(r rowScanner) (Snapshot, error) {
	var (
		snap        Snapshot
		startedStr  string
		finishedStr sql.NullString
		updatedStr  string
	)
	if err := r.Scan(
		&snap.ID,
		&snap.AccountID,
		&snap.RootCID,
		&snap.RootPathDisplay,
		&snap.ModeRequested,
		&snap.StrategyUsed,
		&snap.ChannelUsed,
		&snap.Status,
		&snap.PageSize,
		&snap.DirsScanned,
		&snap.FilesScanned,
		&snap.TotalBytes,
		&snap.PendingDirs,
		&snap.RequestsMade,
		&snap.ExportID,
		&snap.CursorJSON,
		&snap.ErrorMessage,
		&startedStr,
		&finishedStr,
		&updatedStr,
	); err != nil {
		return Snapshot{}, err
	}
	snap.StartedAt = parseTS(startedStr)
	if finishedStr.Valid && strings.TrimSpace(finishedStr.String) != "" {
		t := parseTS(finishedStr.String)
		snap.FinishedAt = &t
	}
	snap.UpdatedAt = parseTS(updatedStr)
	return snap, nil
}

func parseTS(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func isValidMode(mode string) bool {
	switch mode {
	case ModeAuto, ModeExportDir, ModePagedBFS:
		return true
	default:
		return false
	}
}

func isResumableStatus(status string) bool {
	switch status {
	case StatusCancelled, StatusPaused, StatusPausedRisk, StatusInterrupted, StatusFailed:
		return true
	default:
		return false
	}
}

func isExportFallbackError(err error) bool {
	return provider.IsUnsupportedCapability(err) ||
		errors.Is(err, provider.ErrFallbackDisabled) ||
		errors.Is(err, provider.ErrChannelNotConfigured)
}

func hasCompleteExportEntries(entries []provider.DirEntry) bool {
	if len(entries) == 0 {
		return false
	}
	hasFiles := false
	hasFileMetadata := false
	for _, e := range entries {
		if strings.TrimSpace(e.FileID) == "" || strings.TrimSpace(e.Name) == "" {
			return false
		}
		if e.IsDir {
			continue
		}
		hasFiles = true
		if e.Size < 0 {
			return false
		}
		sha := strings.TrimSpace(e.SHA1)
		if e.Size > 0 && sha == "" {
			return false
		}
		if e.Size > 0 || sha != "" {
			hasFileMetadata = true
		}
	}
	if hasFiles && !hasFileMetadata {
		return false
	}
	return true
}

func computeExportedRelPaths(rootCID string, entries []provider.DirEntry) map[string]string {
	byID := make(map[string]provider.DirEntry, len(entries))
	for _, e := range entries {
		fid := strings.TrimSpace(e.FileID)
		if fid != "" {
			byID[fid] = e
		}
	}

	resolved := make(map[string]string, len(entries))
	var resolve func(fid string, visiting map[string]bool) string
	resolve = func(fid string, visiting map[string]bool) string {
		if rel, ok := resolved[fid]; ok {
			return rel
		}
		entry, ok := byID[fid]
		if !ok {
			return ""
		}
		parentCID := strings.TrimSpace(entry.ParentCID)
		if parentCID == "" || parentCID == rootCID || visiting[parentCID] {
			resolved[fid] = entry.Name
			return entry.Name
		}
		visiting[fid] = true
		parentRel := resolve(parentCID, visiting)
		delete(visiting, fid)
		if parentRel == "" {
			resolved[fid] = entry.Name
			return entry.Name
		}
		rel := parentRel + "/" + entry.Name
		resolved[fid] = rel
		return rel
	}

	for _, e := range entries {
		fid := strings.TrimSpace(e.FileID)
		if fid != "" {
			resolve(fid, make(map[string]bool))
		}
	}
	return resolved
}

func waitRiskIfDirectProvider(ctx context.Context, cloud provider.CloudProvider, guard *risk.Guard, accountID string) error {
	if guard == nil {
		return nil
	}
	// provider.Router 内部已统一执行 WaitRequest，避免重复消耗同一账号令牌桶配额。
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

func sleepWithContext(ctx context.Context, d time.Duration) error {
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
