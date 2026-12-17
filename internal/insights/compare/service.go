package compare

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/transfer"
)

const (
	stopKindNone int32 = iota
	stopKindCancel
	stopKindShutdown
)

type activeRunHandle struct {
	runID    string
	cancel   context.CancelFunc
	stopKind atomic.Int32
	done     chan struct{}
}

type localFileEntry struct {
	RelPath string
	AbsPath string
	Size    int64
	MtimeNS int64
}

type remoteCacheRow struct {
	FileID     string
	ParentCID  string
	Name       string
	IsDir      bool
	Size       int64
	SHA1       string
	PickCode   string
	SnapshotID string
	RelPath    string
}

type remoteFileEntry struct {
	FileID   string
	Name     string
	RelPath  string
	Size     int64
	SHA1     string
	PickCode string
}

type localHashKey struct {
	relPath string
	size    int64
	mtimeNS int64
}

// Service 实现 115Deck v0.2 本地 :ro 源目录 vs 云端 remote_tree_cache 零流量离线全量比对引擎。
//
// 安全与合规红线：
//   - 编译期不依赖任何 provider 网络通道，严格零云端请求、零文件下载流量；
//   - 本地源目录严格按只读假设访问（仅通过 /proc/self/mountinfo 探测挂载态、仅用 os.ReadDir/os.Stat 与只读哈希），绝不对源盘执行任何写入；
//   - 五分类精准语义：
//     1. matched：同相对路径存在，且 verify_sha1=true 时 local_sha1==remote_sha1（0 字节文件直接匹配；verify_sha1=false 时 local_size==remote_size）；
//     2. conflict_sha1：同相对路径存在，但体积不等或 SHA-1 不一致；
//     3. moved_or_renamed：本地路径在云端同路径不存在，但非空 local_sha1 命中云端同 SHA-1 文件；
//     4. local_only：本地存在，既无同路径也未命中云端同 SHA-1；
//     5. remote_only：云端存在且本地同路径不存在；若该云端文件已被某 moved_or_renamed 项命中，在 note 中清晰标注关联的本地相对路径。
type Service struct {
	db         *db.DB
	eventBus   events.Bus
	now        func() time.Time
	hashFile   func(ctx context.Context, path string) (transfer.FileHashResult, error)
	checkMount func(localRoot string) syncmod.MountCheckResult

	mu         sync.Mutex
	activeRuns map[string]*activeRunHandle
}

// NewService 创建离线比对引擎服务实例。
func NewService(cfg ServiceConfig) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	hashFn := cfg.HashFileFunc
	if hashFn == nil {
		hashFn = transfer.HashFileSinglePass
	}
	mountFn := cfg.CheckMountFunc
	if mountFn == nil {
		mountFn = syncmod.CheckSourceMount
	}
	return &Service{
		db:         cfg.DB,
		eventBus:   cfg.EventBus,
		now:        clock,
		hashFile:   hashFn,
		checkMount: mountFn,
		activeRuns: make(map[string]*activeRunHandle),
	}
}

// Start 创建并异步启动本地 vs 云端零流量离线比对批次，立即返回初始 Run 视图（供 API 返回 202）。
func (s *Service) Start(ctx context.Context, in StartInput) (*Run, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}

	accountID := strings.TrimSpace(in.AccountID)
	syncJobID := strings.TrimSpace(in.SyncJobID)
	snapshotID := strings.TrimSpace(in.SnapshotID)
	localRoot := strings.TrimSpace(in.LocalRoot)
	remoteCID := strings.TrimSpace(in.RemoteCID)
	remotePathDisplay := strings.TrimSpace(in.RemotePathDisplay)
	excludeRules := cleanStringList(in.ExcludeRules)

	// 若关联了既有 sync_job，自动继承未显式指定的账号、本地路径、云端目录与排除规则。
	if syncJobID != "" {
		jobAcc, jobLocal, jobCID, jobDisplay, jobExcludes, err := s.lookupSyncJob(ctx, syncJobID)
		if err != nil {
			return nil, err
		}
		if accountID == "" {
			accountID = jobAcc
		} else if accountID != jobAcc {
			return nil, fmt.Errorf("%w: sync_job %s belongs to another account", ErrInvalidInput, syncJobID)
		}
		if localRoot == "" {
			localRoot = jobLocal
		}
		if remoteCID == "" {
			remoteCID = jobCID
		}
		if remotePathDisplay == "" {
			remotePathDisplay = jobDisplay
		}
		if in.ExcludeRules == nil {
			excludeRules = jobExcludes
		}
	}

	if accountID == "" {
		return nil, fmt.Errorf("%w: account_id is required", ErrInvalidInput)
	}
	if err := s.ensureAccountExists(ctx, accountID); err != nil {
		return nil, err
	}

	if localRoot == "" {
		return nil, fmt.Errorf("%w: local_root is required", ErrInvalidInput)
	}

	// 若显式传入 snapshot_id，校验其存在且属于同一账号；否则自动匹配最新已完成快照。
	var snapshotRootCID string
	if snapshotID != "" {
		snapAcc, snapRoot, snapDisplay, err := s.lookupSnapshot(ctx, snapshotID)
		if err != nil {
			return nil, err
		}
		if snapAcc != accountID {
			return nil, fmt.Errorf("%w: snapshot %s belongs to another account", ErrInvalidInput, snapshotID)
		}
		snapshotRootCID = snapRoot
		if remoteCID == "" {
			remoteCID = snapRoot
		}
		if remotePathDisplay == "" {
			remotePathDisplay = snapDisplay
		}
	}

	if remoteCID == "" {
		remoteCID = "0"
	}
	if remotePathDisplay == "" {
		remotePathDisplay = "/"
	}

	if snapshotID == "" {
		if latestID, latestRoot := s.findLatestCompletedSnapshot(ctx, accountID, remoteCID); latestID != "" {
			snapshotID = latestID
			snapshotRootCID = latestRoot
		}
	}

	verifySHA1 := true
	if in.VerifySHA1 != nil {
		verifySHA1 = *in.VerifySHA1
	}

	matcher, err := syncmod.NewExcludeMatcher(excludeRules)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}

	// 严格只读挂载探测（仅读 /proc/self/mountinfo + os.Stat，绝不向源目录写入任何文件）。
	mountRes := s.checkMount(localRoot)
	if !mountRes.Exists || !mountRes.IsDir {
		return nil, fmt.Errorf("%w: source directory unavailable: %s", ErrInvalidInput, mountRes.Message)
	}
	mountStatus := normalizeMountStatus(mountRes.Status)
	writableWarnInt := 0
	if mountRes.SourceWritableWarning {
		writableWarnInt = 1
	}
	verifyInt := 0
	if verifySHA1 {
		verifyInt = 1
	}
	excludeJSON, _ := json.Marshal(excludeRules)

	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)
	runID := uuid.NewString()

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO compare_runs (
			id, account_id, snapshot_id, sync_job_id, local_root, source_mount_status,
			source_writable_warning, remote_cid, remote_path_display, verify_sha1,
			exclude_rules_json, status, started_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		runID, accountID, nullableStr(snapshotID), nullableStr(syncJobID), localRoot,
		mountStatus, writableWarnInt, remoteCID, remotePathDisplay, verifyInt,
		string(excludeJSON), StatusRunning, nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("insert compare_runs: %w", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	handle := &activeRunHandle{
		runID:  runID,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	s.mu.Lock()
	s.activeRuns[runID] = handle
	s.mu.Unlock()

	initial, err := s.GetRun(ctx, runID)
	if err != nil {
		s.removeHandle(handle)
		cancel()
		return nil, err
	}

	s.emitUpdated(*initial)
	go s.executeRun(runCtx, handle, *initial, mountRes.ResolvedPath, snapshotRootCID, matcher)
	return initial, nil
}

// Wait 等待指定异步比对批次执行结束，返回最终持久态 Run。
func (s *Service) Wait(ctx context.Context, runID string) (*Run, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	handle := s.activeRuns[runID]
	s.mu.Unlock()

	if handle != nil {
		select {
		case <-handle.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.GetRun(ctx, runID)
}

// RunSync 同步执行本地 vs 云端离线比对并等待完成（便于定时巡检编排与确定性单测）。
func (s *Service) RunSync(ctx context.Context, in StartInput) (*Run, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := s.Start(ctx, in)
	if err != nil {
		return nil, err
	}
	finalRun, waitErr := s.Wait(ctx, run.ID)
	if waitErr != nil {
		_, _ = s.Cancel(context.Background(), run.ID)
		return nil, waitErr
	}
	return finalRun, nil
}

// Cancel 取消正在运行的离线比对批次并将状态置为 cancelled。
func (s *Service) Cancel(ctx context.Context, runID string) (*Run, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return nil, ErrRunNotFound
	}

	s.mu.Lock()
	handle := s.activeRuns[id]
	s.mu.Unlock()

	if handle != nil {
		handle.stopKind.CompareAndSwap(stopKindNone, stopKindCancel)
		handle.cancel()
		select {
		case <-handle.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return s.GetRun(ctx, id)
	}

	run, err := s.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if run.Status != StatusRunning && run.Status != StatusPending {
		return nil, ErrRunNotRunning
	}

	nowStr := s.now().UTC().Format(utcTimestampLayout)
	if _, err := s.db.ExecContext(ctx, `
		UPDATE compare_runs
		SET status = ?, error_message = 'cancelled by user', finished_at = ?, updated_at = ?
		WHERE id = ?`,
		StatusCancelled, nowStr, nowStr, id,
	); err != nil {
		return nil, fmt.Errorf("cancel stale compare_run %s: %w", id, err)
	}
	updated, err := s.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	s.emitUpdated(*updated)
	return updated, nil
}

// Stop 优雅停机：取消全部运行中的比对任务并标记为 interrupted，等待协程收敛退出。
func (s *Service) Stop(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	handles := make([]*activeRunHandle, 0, len(s.activeRuns))
	for _, h := range s.activeRuns {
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

// RecoverInterrupted 服务启动自愈：将遗留 running/pending 状态的比对批次标记为 interrupted。
func (s *Service) RecoverInterrupted(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return 0, nil
	}
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	res, err := s.db.ExecContext(ctx, `
		UPDATE compare_runs
		SET status = ?,
		    error_message = CASE WHEN error_message = '' THEN 'interrupted by service restart' ELSE error_message END,
		    finished_at = ?,
		    updated_at = ?
		WHERE status IN (?, ?)`,
		StatusInterrupted, nowStr, nowStr, StatusRunning, StatusPending,
	)
	if err != nil {
		return 0, fmt.Errorf("recover interrupted compare_runs: %w", err)
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

// GetRun 按 ID 查询单个离线比对批次。
func (s *Service) GetRun(ctx context.Context, runID string) (*Run, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, snapshot_id, sync_job_id, local_root, source_mount_status,
		       source_writable_warning, remote_cid, remote_path_display, verify_sha1,
		       exclude_rules_json, status, local_files_scanned, remote_files_loaded,
		       matched_count, matched_bytes, local_only_count, local_only_bytes,
		       remote_only_count, remote_only_bytes, conflict_sha1_count, conflict_sha1_bytes,
		       moved_or_renamed_count, moved_or_renamed_bytes, error_message,
		       started_at, finished_at, updated_at
		FROM compare_runs
		WHERE id = ?`, strings.TrimSpace(runID))

	run, err := scanRunRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrRunNotFound
		}
		return nil, fmt.Errorf("query compare_run %s: %w", runID, err)
	}
	s.decorateRun(&run)
	return &run, nil
}

// ListRuns 按条件查询离线比对历史批次列表（按 started_at DESC 排序）。
func (s *Service) ListRuns(ctx context.Context, filter ListRunsFilter) ([]Run, error) {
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
		SELECT id, account_id, snapshot_id, sync_job_id, local_root, source_mount_status,
		       source_writable_warning, remote_cid, remote_path_display, verify_sha1,
		       exclude_rules_json, status, local_files_scanned, remote_files_loaded,
		       matched_count, matched_bytes, local_only_count, local_only_bytes,
		       remote_only_count, remote_only_bytes, conflict_sha1_count, conflict_sha1_bytes,
		       moved_or_renamed_count, moved_or_renamed_bytes, error_message,
		       started_at, finished_at, updated_at
		FROM compare_runs`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY started_at DESC, id DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list compare_runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]Run, 0)
	for rows.Next() {
		run, scanErr := scanRunRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		s.decorateRun(&run)
		out = append(out, run)
	}
	return out, rows.Err()
}

// ListItems 支持按分类、路径子串关键词、最小文件体积与页码分页查询离线比对明细。
func (s *Service) ListItems(ctx context.Context, runID string, filter ItemsFilter) (*ItemsPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return nil, ErrRunNotFound
	}
	if _, err := s.GetRun(ctx, id); err != nil {
		return nil, err
	}

	category := strings.TrimSpace(filter.Category)
	if category != "" && !isValidCategory(category) {
		return nil, fmt.Errorf("%w: invalid category %q", ErrInvalidInput, category)
	}
	if filter.MinSize < 0 {
		return nil, fmt.Errorf("%w: min_size must be >= 0", ErrInvalidInput)
	}

	page := filter.Page
	if page <= 0 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}

	clauses := []string{"run_id = ?"}
	args := []any{id}
	if category != "" {
		clauses = append(clauses, "category = ?")
		args = append(args, category)
	}
	if search := strings.TrimSpace(filter.Search); search != "" {
		clauses = append(clauses, "(INSTR(LOWER(rel_path), LOWER(?)) > 0 OR INSTR(LOWER(remote_path), LOWER(?)) > 0)")
		args = append(args, search, search)
	}
	if filter.MinSize > 0 {
		clauses = append(clauses, "(CASE WHEN local_size >= remote_size THEN local_size ELSE remote_size END) >= ?")
		args = append(args, filter.MinSize)
	}

	whereSQL := " WHERE " + strings.Join(clauses, " AND ")

	var total int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM compare_items`+whereSQL, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count compare_items: %w", err)
	}

	offset := (page - 1) * pageSize
	queryArgs := append(append([]any(nil), args...), pageSize, offset)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, run_id, category, rel_path, remote_path, local_size, remote_size,
		       local_sha1, remote_sha1, remote_file_id, remote_pick_code, note
		FROM compare_items`+whereSQL+`
		ORDER BY id ASC
		LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("list compare_items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]Item, 0)
	for rows.Next() {
		var it Item
		if scanErr := rows.Scan(
			&it.ID, &it.RunID, &it.Category, &it.RelPath, &it.RemotePath,
			&it.LocalSize, &it.RemoteSize, &it.LocalSHA1, &it.RemoteSHA1,
			&it.RemoteFileID, &it.RemotePickCode, &it.Note,
		); scanErr != nil {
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

func (s *Service) executeRun(
	runCtx context.Context,
	handle *activeRunHandle,
	run Run,
	resolvedLocalRoot string,
	snapshotRootCID string,
	matcher *syncmod.ExcludeMatcher,
) {
	defer func() {
		s.removeHandle(handle)
		handle.cancel()
		close(handle.done)
	}()

	// 1. 严格只读遍历本地普通文件（跳过符号链接与非普通文件，绝不对源盘执行任何写入）。
	localFiles, err := walkLocalReadOnly(runCtx, run.LocalRoot, matcher)
	if err != nil {
		s.finishOnError(runCtx, handle, &run, err)
		return
	}

	// 2. 纯离线从 SQLite remote_tree_cache 加载目标云端目录树（零网络请求）。
	remoteFiles, err := s.loadRemoteTreeOffline(runCtx, run.AccountID, run.RemoteCID, run.SnapshotID, snapshotRootCID)
	if err != nil {
		s.finishOnError(runCtx, handle, &run, err)
		return
	}

	// 3. 加载 local_file_index 缓存的 (rel_path, size, mtime_ns) -> full_sha1，避免重复哈希。
	var hashCache map[localHashKey]string
	if run.VerifySHA1 {
		hashCache, err = s.loadLocalHashCache(runCtx, run.SyncJobID, run.LocalRoot, resolvedLocalRoot)
		if err != nil {
			s.finishOnError(runCtx, handle, &run, err)
			return
		}
	}

	// 4. 构建云端内存索引并执行五分类比对。
	items, stats, err := s.classifyFiles(runCtx, run, localFiles, remoteFiles, hashCache)
	if err != nil {
		s.finishOnError(runCtx, handle, &run, err)
		return
	}

	// 5. 在 BEGIN IMMEDIATE 事务内批量落库 compare_items 并更新 compare_runs 汇总统计。
	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)

	err = s.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
		if len(items) > 0 {
			stmt, prepErr := conn.PrepareContext(context.Background(), `
				INSERT INTO compare_items (
					run_id, category, rel_path, remote_path, local_size, remote_size,
					local_sha1, remote_sha1, remote_file_id, remote_pick_code, note
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
			if prepErr != nil {
				return fmt.Errorf("prepare compare_items insert: %w", prepErr)
			}
			defer func() { _ = stmt.Close() }()

			for _, it := range items {
				if _, execErr := stmt.ExecContext(context.Background(),
					run.ID, it.Category, it.RelPath, it.RemotePath, it.LocalSize, it.RemoteSize,
					it.LocalSHA1, it.RemoteSHA1, it.RemoteFileID, it.RemotePickCode, it.Note,
				); execErr != nil {
					return fmt.Errorf("insert compare_item %q: %w", it.RelPath, execErr)
				}
			}
		}

		run.Status = StatusCompleted
		run.LocalFilesScanned = int64(len(localFiles))
		run.RemoteFilesLoaded = int64(len(remoteFiles))
		run.MatchedCount = stats.matchedCount
		run.MatchedBytes = stats.matchedBytes
		run.LocalOnlyCount = stats.localOnlyCount
		run.LocalOnlyBytes = stats.localOnlyBytes
		run.RemoteOnlyCount = stats.remoteOnlyCount
		run.RemoteOnlyBytes = stats.remoteOnlyBytes
		run.ConflictSHA1Count = stats.conflictCount
		run.ConflictSHA1Bytes = stats.conflictBytes
		run.MovedOrRenamedCount = stats.movedCount
		run.MovedOrRenamedBytes = stats.movedBytes
		run.ErrorMessage = ""
		run.FinishedAt = &now
		run.UpdatedAt = now
		run.Running = false

		_, updErr := conn.ExecContext(context.Background(), `
			UPDATE compare_runs
			SET status = ?, local_files_scanned = ?, remote_files_loaded = ?,
			    matched_count = ?, matched_bytes = ?,
			    local_only_count = ?, local_only_bytes = ?,
			    remote_only_count = ?, remote_only_bytes = ?,
			    conflict_sha1_count = ?, conflict_sha1_bytes = ?,
			    moved_or_renamed_count = ?, moved_or_renamed_bytes = ?,
			    error_message = '', finished_at = ?, updated_at = ?
			WHERE id = ?`,
			run.Status, run.LocalFilesScanned, run.RemoteFilesLoaded,
			run.MatchedCount, run.MatchedBytes,
			run.LocalOnlyCount, run.LocalOnlyBytes,
			run.RemoteOnlyCount, run.RemoteOnlyBytes,
			run.ConflictSHA1Count, run.ConflictSHA1Bytes,
			run.MovedOrRenamedCount, run.MovedOrRenamedBytes,
			nowStr, nowStr, run.ID,
		)
		return updErr
	})
	if err != nil {
		s.finalizeNonComplete(&run, StatusFailed, err.Error())
		return
	}

	s.emitUpdated(run)
}

type classifyStats struct {
	matchedCount    int64
	matchedBytes    int64
	localOnlyCount  int64
	localOnlyBytes  int64
	remoteOnlyCount int64
	remoteOnlyBytes int64
	conflictCount   int64
	conflictBytes   int64
	movedCount      int64
	movedBytes      int64
}

func (s *Service) classifyFiles(
	ctx context.Context,
	run Run,
	localFiles []localFileEntry,
	remoteFiles []remoteFileEntry,
	hashCache map[localHashKey]string,
) ([]Item, classifyStats, error) {
	remoteByRelPath := make(map[string]remoteFileEntry, len(remoteFiles))
	remoteBySHA1 := make(map[string][]remoteFileEntry)
	remoteSizesWithSHA1 := make(map[int64]struct{})

	// 预先排序以保证同路径/同 SHA-1 匹配完全确定性。
	sortedRemote := append([]remoteFileEntry(nil), remoteFiles...)
	sort.Slice(sortedRemote, func(i, j int) bool {
		if sortedRemote[i].RelPath != sortedRemote[j].RelPath {
			return sortedRemote[i].RelPath < sortedRemote[j].RelPath
		}
		return sortedRemote[i].FileID < sortedRemote[j].FileID
	})

	for _, rf := range sortedRemote {
		if _, exists := remoteByRelPath[rf.RelPath]; !exists {
			remoteByRelPath[rf.RelPath] = rf
		}
		if rf.SHA1 != "" && rf.Size > 0 {
			remoteBySHA1[rf.SHA1] = append(remoteBySHA1[rf.SHA1], rf)
			remoteSizesWithSHA1[rf.Size] = struct{}{}
		}
	}

	sortedLocal := append([]localFileEntry(nil), localFiles...)
	sort.Slice(sortedLocal, func(i, j int) bool {
		return sortedLocal[i].RelPath < sortedLocal[j].RelPath
	})

	resolveLocalSHA1 := func(lf localFileEntry, computeIfMissed bool) (string, error) {
		if hashCache != nil {
			if cached, ok := hashCache[localHashKey{relPath: lf.RelPath, size: lf.Size, mtimeNS: lf.MtimeNS}]; ok && cached != "" {
				return cached, nil
			}
		}
		if !computeIfMissed || lf.Size <= 0 {
			return "", nil
		}
		res, err := s.hashFile(ctx, lf.AbsPath)
		if err != nil {
			return "", fmt.Errorf("hash local file %q: %w", lf.RelPath, err)
		}
		return strings.ToUpper(strings.TrimSpace(res.FullSHA1)), nil
	}

	var (
		items               = make([]Item, 0, len(sortedLocal)+len(sortedRemote))
		stats               classifyStats
		samePathRemoteIDs   = make(map[string]struct{})
		claimedMovedIDs     = make(map[string]struct{})
		movedRemoteHits     = make(map[string][]string)
		unmatchedLocalFiles = make([]localFileEntry, 0)
	)

	// 第一阶段：优先比对同相对路径项（matched / conflict_sha1），准确登记已匹配云端 file_id，
	// 以便第二阶段 moved_or_renamed 优先匹配尚未被同路径占用的云端副本。
	for _, lf := range sortedLocal {
		if err := ctx.Err(); err != nil {
			return nil, classifyStats{}, err
		}
		rf, hasSamePath := remoteByRelPath[lf.RelPath]
		if !hasSamePath {
			unmatchedLocalFiles = append(unmatchedLocalFiles, lf)
			continue
		}
		samePathRemoteIDs[rf.FileID] = struct{}{}

		if !run.VerifySHA1 {
			if lf.Size == rf.Size {
				items = append(items, Item{
					Category:       CategoryMatched,
					RelPath:        lf.RelPath,
					RemotePath:     rf.RelPath,
					LocalSize:      lf.Size,
					RemoteSize:     rf.Size,
					RemoteSHA1:     rf.SHA1,
					RemoteFileID:   rf.FileID,
					RemotePickCode: rf.PickCode,
				})
				stats.matchedCount++
				stats.matchedBytes += lf.Size
			} else {
				items = append(items, Item{
					Category:       CategoryConflictSHA1,
					RelPath:        lf.RelPath,
					RemotePath:     rf.RelPath,
					LocalSize:      lf.Size,
					RemoteSize:     rf.Size,
					RemoteSHA1:     rf.SHA1,
					RemoteFileID:   rf.FileID,
					RemotePickCode: rf.PickCode,
					Note:           fmt.Sprintf("同路径文件大小不一致（本地 %d 字节，云端 %d 字节）", lf.Size, rf.Size),
				})
				stats.conflictCount++
				stats.conflictBytes += lf.Size
			}
			continue
		}

		// verify_sha1 == true：0 字节文件同路径直接视为 matched。
		if lf.Size == 0 && rf.Size == 0 {
			localSHA1, _ := resolveLocalSHA1(lf, false)
			items = append(items, Item{
				Category:       CategoryMatched,
				RelPath:        lf.RelPath,
				RemotePath:     rf.RelPath,
				LocalSize:      0,
				RemoteSize:     0,
				LocalSHA1:      localSHA1,
				RemoteSHA1:     rf.SHA1,
				RemoteFileID:   rf.FileID,
				RemotePickCode: rf.PickCode,
			})
			stats.matchedCount++
			continue
		}

		// 存在同路径远端文件：优先复用缓存，否则按需单遍只读计算 SHA-1。
		localSHA1, err := resolveLocalSHA1(lf, true)
		if err != nil {
			return nil, classifyStats{}, err
		}

		if lf.Size == rf.Size && localSHA1 != "" && rf.SHA1 != "" && strings.EqualFold(localSHA1, rf.SHA1) {
			items = append(items, Item{
				Category:       CategoryMatched,
				RelPath:        lf.RelPath,
				RemotePath:     rf.RelPath,
				LocalSize:      lf.Size,
				RemoteSize:     rf.Size,
				LocalSHA1:      localSHA1,
				RemoteSHA1:     rf.SHA1,
				RemoteFileID:   rf.FileID,
				RemotePickCode: rf.PickCode,
			})
			stats.matchedCount++
			stats.matchedBytes += lf.Size
		} else {
			note := "同路径文件 SHA-1 不一致"
			if lf.Size != rf.Size {
				note = fmt.Sprintf("同路径文件大小不一致（本地 %d 字节，云端 %d 字节）", lf.Size, rf.Size)
			} else if rf.SHA1 == "" {
				note = "云端缓存缺少 SHA-1 摘要，无法确认内容一致"
			}
			items = append(items, Item{
				Category:       CategoryConflictSHA1,
				RelPath:        lf.RelPath,
				RemotePath:     rf.RelPath,
				LocalSize:      lf.Size,
				RemoteSize:     rf.Size,
				LocalSHA1:      localSHA1,
				RemoteSHA1:     rf.SHA1,
				RemoteFileID:   rf.FileID,
				RemotePickCode: rf.PickCode,
				Note:           note,
			})
			stats.conflictCount++
			stats.conflictBytes += lf.Size
		}
	}

	// 第二阶段：处理云端同路径不存在的本地文件（moved_or_renamed vs local_only）。
	// 仅在 verify_sha1=true 且云端存在同体积文件时按需计算本地 SHA-1，彻底消除无效磁盘 I/O。
	for _, lf := range unmatchedLocalFiles {
		if err := ctx.Err(); err != nil {
			return nil, classifyStats{}, err
		}

		var localSHA1 string
		if run.VerifySHA1 {
			_, hasSameSize := remoteSizesWithSHA1[lf.Size]
			var err error
			localSHA1, err = resolveLocalSHA1(lf, hasSameSize)
			if err != nil {
				return nil, classifyStats{}, err
			}
			if lf.Size > 0 && localSHA1 != "" {
				if cands := remoteBySHA1[localSHA1]; len(cands) > 0 {
					chosen := pickBestMovedCandidate(cands, samePathRemoteIDs, claimedMovedIDs)
					claimedMovedIDs[chosen.FileID] = struct{}{}
					movedRemoteHits[chosen.FileID] = append(movedRemoteHits[chosen.FileID], lf.RelPath)

					note := ""
					if len(cands) > 1 {
						note = fmt.Sprintf("云端共存在 %d 份相同 SHA-1 副本", len(cands))
					}
					items = append(items, Item{
						Category:       CategoryMovedOrRenamed,
						RelPath:        lf.RelPath,
						RemotePath:     chosen.RelPath,
						LocalSize:      lf.Size,
						RemoteSize:     chosen.Size,
						LocalSHA1:      localSHA1,
						RemoteSHA1:     chosen.SHA1,
						RemoteFileID:   chosen.FileID,
						RemotePickCode: chosen.PickCode,
						Note:           note,
					})
					stats.movedCount++
					stats.movedBytes += lf.Size
					continue
				}
			}
		}

		items = append(items, Item{
			Category:  CategoryLocalOnly,
			RelPath:   lf.RelPath,
			LocalSize: lf.Size,
			LocalSHA1: localSHA1,
		})
		stats.localOnlyCount++
		stats.localOnlyBytes += lf.Size
	}

	// 第三阶段：云端存在但本地同路径不存在的文件均归为 remote_only；
	// 若该云端文件已被某 moved_or_renamed 本地项命中，在 note 中清晰标注对应本地相对路径。
	for _, rf := range sortedRemote {
		if _, matchedSamePath := samePathRemoteIDs[rf.FileID]; matchedSamePath {
			continue
		}
		note := ""
		if localHits := movedRemoteHits[rf.FileID]; len(localHits) > 0 {
			sort.Strings(localHits)
			note = "已由本地异路径同 SHA-1 文件匹配：" + strings.Join(localHits, ", ")
		}
		items = append(items, Item{
			Category:       CategoryRemoteOnly,
			RelPath:        rf.RelPath,
			RemotePath:     rf.RelPath,
			RemoteSize:     rf.Size,
			RemoteSHA1:     rf.SHA1,
			RemoteFileID:   rf.FileID,
			RemotePickCode: rf.PickCode,
			Note:           note,
		})
		stats.remoteOnlyCount++
		stats.remoteOnlyBytes += rf.Size
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].RelPath != items[j].RelPath {
			return items[i].RelPath < items[j].RelPath
		}
		if items[i].Category != items[j].Category {
			return items[i].Category < items[j].Category
		}
		if items[i].RemotePath != items[j].RemotePath {
			return items[i].RemotePath < items[j].RemotePath
		}
		return items[i].RemoteFileID < items[j].RemoteFileID
	})

	return items, stats, nil
}

func pickBestMovedCandidate(
	cands []remoteFileEntry,
	samePathRemoteIDs map[string]struct{},
	claimedMovedIDs map[string]struct{},
) remoteFileEntry {
	for _, c := range cands {
		_, same := samePathRemoteIDs[c.FileID]
		_, claimed := claimedMovedIDs[c.FileID]
		if !same && !claimed {
			return c
		}
	}
	for _, c := range cands {
		if _, same := samePathRemoteIDs[c.FileID]; !same {
			return c
		}
	}
	return cands[0]
}

// walkLocalReadOnly 严格只读遍历本地目录树（跳过符号链接与非普通文件，应用默认与自定义排除规则）。
func walkLocalReadOnly(ctx context.Context, localRoot string, matcher *syncmod.ExcludeMatcher) ([]localFileEntry, error) {
	files := make([]localFileEntry, 0)

	var walk func(absDir, relDir string) error
	walk = func(absDir, relDir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(absDir)
		if err != nil {
			return fmt.Errorf("read local directory read-only: %w", err)
		}

		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			childRel := name
			if relDir != "" {
				childRel = relDir + "/" + name
			}
			childAbs := filepath.Join(absDir, name)

			entryType := entry.Type()
			if entryType&os.ModeSymlink != 0 {
				continue
			}

			if entry.IsDir() {
				if matcher != nil && matcher.ShouldExcludeDir(childRel, name) {
					continue
				}
				if err := walk(childAbs, childRel); err != nil {
					return err
				}
				continue
			}

			if !entryType.IsRegular() {
				continue
			}
			if matcher != nil && matcher.ShouldExcludeFile(childRel, name) {
				continue
			}

			info, infoErr := entry.Info()
			if infoErr != nil {
				return fmt.Errorf("stat local file %q: %w", childRel, infoErr)
			}
			if !info.Mode().IsRegular() {
				continue
			}

			files = append(files, localFileEntry{
				RelPath: childRel,
				AbsPath: childAbs,
				Size:    info.Size(),
				MtimeNS: info.ModTime().UTC().UnixNano(),
			})
		}
		return nil
	}

	if err := walk(localRoot, ""); err != nil {
		return nil, err
	}
	return files, nil
}

// loadRemoteTreeOffline 完全从 SQLite remote_tree_cache 加载目标 (account_id, remote_cid) 子树文件（零网络请求）。
// 通过 parent_cid 链路构建相对 remote_cid 的标准 "/" 路径，自动兼容 v0.1 同步阶段写入且尚未物化 rel_path 的缓存行。
func (s *Service) loadRemoteTreeOffline(
	ctx context.Context,
	accountID, remoteCID, snapshotID, snapshotRootCID string,
) ([]remoteFileEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT file_id, parent_cid, name, is_dir, size, sha1, pick_code, snapshot_id, rel_path
		FROM remote_tree_cache
		WHERE account_id = ?
		ORDER BY file_id ASC`, accountID)
	if err != nil {
		return nil, fmt.Errorf("query remote_tree_cache: %w", err)
	}
	defer func() { _ = rows.Close() }()

	allRows := make([]remoteCacheRow, 0)
	childrenByParent := make(map[string][]remoteCacheRow)
	for rows.Next() {
		var r remoteCacheRow
		var isDirInt int
		if scanErr := rows.Scan(
			&r.FileID, &r.ParentCID, &r.Name, &isDirInt, &r.Size,
			&r.SHA1, &r.PickCode, &r.SnapshotID, &r.RelPath,
		); scanErr != nil {
			return nil, scanErr
		}
		r.IsDir = isDirInt == 1
		r.SHA1 = strings.ToUpper(strings.TrimSpace(r.SHA1))
		allRows = append(allRows, r)
		childrenByParent[r.ParentCID] = append(childrenByParent[r.ParentCID], r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	type dirFrame struct {
		cid    string
		prefix string
	}

	visitedDirs := map[string]struct{}{remoteCID: {}}
	visitedFiles := make(map[string]struct{})
	queue := []dirFrame{{cid: remoteCID, prefix: ""}}
	out := make([]remoteFileEntry, 0)

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := queue[0]
		queue = queue[1:]

		for _, child := range childrenByParent[cur.cid] {
			childRel := child.Name
			if cur.prefix != "" {
				childRel = cur.prefix + "/" + child.Name
			}
			if child.IsDir {
				if _, seen := visitedDirs[child.FileID]; !seen {
					visitedDirs[child.FileID] = struct{}{}
					queue = append(queue, dirFrame{cid: child.FileID, prefix: childRel})
				}
				continue
			}
			if _, seen := visitedFiles[child.FileID]; seen {
				continue
			}
			visitedFiles[child.FileID] = struct{}{}
			out = append(out, remoteFileEntry{
				FileID:   child.FileID,
				Name:     child.Name,
				RelPath:  normalizeRelPath(childRel),
				Size:     child.Size,
				SHA1:     child.SHA1,
				PickCode: child.PickCode,
			})
		}
	}

	// 兜底：若存在缺乏中间目录行但已物化 rel_path 且明确属于当前比较根目录的文件记录（例如测试夹具直接插行），一并纳入。
	allowDetachedRelPath := remoteCID == "0" || (snapshotID != "" && snapshotRootCID == remoteCID)
	if allowDetachedRelPath {
		for _, r := range allRows {
			if r.IsDir {
				continue
			}
			if _, seen := visitedFiles[r.FileID]; seen {
				continue
			}
			normRel := normalizeRelPath(r.RelPath)
			if normRel == "" {
				continue
			}
			if remoteCID != "0" && r.SnapshotID != snapshotID {
				continue
			}
			visitedFiles[r.FileID] = struct{}{}
			out = append(out, remoteFileEntry{
				FileID:   r.FileID,
				Name:     r.Name,
				RelPath:  normRel,
				Size:     r.Size,
				SHA1:     r.SHA1,
				PickCode: r.PickCode,
			})
		}
	}

	return out, nil
}

func (s *Service) loadLocalHashCache(ctx context.Context, syncJobID, localRoot, resolvedLocalRoot string) (map[localHashKey]string, error) {
	cache := make(map[localHashKey]string)

	var (
		rows *sql.Rows
		err  error
	)
	if syncJobID != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT rel_path, size, mtime_ns, full_sha1
			FROM local_file_index
			WHERE job_id = ? AND full_sha1 != ''`, syncJobID)
	} else {
		cleanRoot := filepath.Clean(localRoot)
		resolved := strings.TrimSpace(resolvedLocalRoot)
		if resolved == "" {
			resolved = cleanRoot
		}
		rows, err = s.db.QueryContext(ctx, `
			SELECT lfi.rel_path, lfi.size, lfi.mtime_ns, lfi.full_sha1
			FROM local_file_index lfi
			JOIN sync_jobs sj ON sj.id = lfi.job_id
			WHERE lfi.full_sha1 != ''
			  AND (sj.local_root = ? OR sj.local_root = ? OR sj.local_root = ?)
			ORDER BY lfi.updated_at DESC`, localRoot, cleanRoot, resolved)
	}
	if err != nil {
		return nil, fmt.Errorf("load local_file_index sha1 cache: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			relPath  string
			size     int64
			mtimeNS  int64
			fullSHA1 string
		)
		if scanErr := rows.Scan(&relPath, &size, &mtimeNS, &fullSHA1); scanErr != nil {
			return nil, scanErr
		}
		key := localHashKey{
			relPath: normalizeRelPath(relPath),
			size:    size,
			mtimeNS: mtimeNS,
		}
		sha := strings.ToUpper(strings.TrimSpace(fullSHA1))
		if sha != "" {
			if _, exists := cache[key]; !exists {
				cache[key] = sha
			}
		}
	}
	return cache, rows.Err()
}

func (s *Service) finishOnError(runCtx context.Context, handle *activeRunHandle, run *Run, err error) {
	if runCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		switch handle.stopKind.Load() {
		case stopKindCancel:
			s.finalizeNonComplete(run, StatusCancelled, "cancelled by user")
		case stopKindShutdown:
			s.finalizeNonComplete(run, StatusInterrupted, "interrupted by service shutdown")
		default:
			s.finalizeNonComplete(run, StatusCancelled, "cancelled")
		}
		return
	}
	s.finalizeNonComplete(run, StatusFailed, err.Error())
}

func (s *Service) finalizeNonComplete(run *Run, status, errMsg string) {
	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)
	safeErr := redact.SanitizeHostPaths(errMsg, run.LocalRoot)

	run.Status = status
	run.ErrorMessage = safeErr
	run.FinishedAt = &now
	run.UpdatedAt = now
	run.Running = false

	_, _ = s.db.ExecContext(context.Background(), `
		UPDATE compare_runs
		SET status = ?, error_message = ?, finished_at = ?, updated_at = ?
		WHERE id = ?`,
		run.Status, run.ErrorMessage, nowStr, nowStr, run.ID,
	)
	s.emitUpdated(*run)
}

func (s *Service) removeHandle(handle *activeRunHandle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.activeRuns[handle.runID]; ok && cur == handle {
		delete(s.activeRuns, handle.runID)
	}
}

func (s *Service) decorateRun(run *Run) {
	s.mu.Lock()
	_, active := s.activeRuns[run.ID]
	s.mu.Unlock()
	run.Running = active || run.Status == StatusRunning || run.Status == StatusPending
}

func (s *Service) emitUpdated(run Run) {
	if s.eventBus == nil {
		return
	}
	s.eventBus.Publish(events.Event{
		Type:      EventCompareUpdated,
		Timestamp: s.now().UTC(),
		Payload: UpdatedPayload{
			RunID:     run.ID,
			AccountID: run.AccountID,
			Status:    run.Status,
			Run:       run,
		},
	})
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

func (s *Service) lookupSyncJob(ctx context.Context, jobID string) (accountID, localRoot, remoteCID, remoteDisplay string, excludeRules []string, err error) {
	var excludeJSON string
	err = s.db.QueryRowContext(ctx, `
		SELECT account_id, local_root, remote_cid, remote_path_display, exclude_rules_json
		FROM sync_jobs WHERE id = ?`, jobID).Scan(&accountID, &localRoot, &remoteCID, &remoteDisplay, &excludeJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", "", nil, fmt.Errorf("%w: sync_job %s not found", ErrInvalidInput, jobID)
		}
		return "", "", "", "", nil, fmt.Errorf("query sync_job %s: %w", jobID, err)
	}
	_ = json.Unmarshal([]byte(excludeJSON), &excludeRules)
	return accountID, localRoot, remoteCID, remoteDisplay, cleanStringList(excludeRules), nil
}

func (s *Service) lookupSnapshot(ctx context.Context, snapshotID string) (accountID, rootCID, rootDisplay string, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT account_id, root_cid, root_path_display
		FROM tree_snapshots WHERE id = ?`, snapshotID).Scan(&accountID, &rootCID, &rootDisplay)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", fmt.Errorf("%w: snapshot %s not found", ErrInvalidInput, snapshotID)
		}
		return "", "", "", fmt.Errorf("query tree_snapshot %s: %w", snapshotID, err)
	}
	return accountID, rootCID, rootDisplay, nil
}

func (s *Service) findLatestCompletedSnapshot(ctx context.Context, accountID, remoteCID string) (snapshotID, rootCID string) {
	err := s.db.QueryRowContext(ctx, `
		SELECT id, root_cid FROM tree_snapshots
		WHERE account_id = ? AND root_cid = ? AND status = 'completed'
		ORDER BY finished_at DESC, started_at DESC
		LIMIT 1`, accountID, remoteCID).Scan(&snapshotID, &rootCID)
	if err == nil && snapshotID != "" {
		return snapshotID, rootCID
	}
	if remoteCID != "0" {
		err = s.db.QueryRowContext(ctx, `
			SELECT id, root_cid FROM tree_snapshots
			WHERE account_id = ? AND root_cid = '0' AND status = 'completed'
			ORDER BY finished_at DESC, started_at DESC
			LIMIT 1`, accountID).Scan(&snapshotID, &rootCID)
		if err == nil && snapshotID != "" {
			return snapshotID, rootCID
		}
	}
	return "", ""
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

func scanRunRow(r rowScanner) (Run, error) {
	var (
		run         Run
		snapID      sql.NullString
		jobID       sql.NullString
		warnInt     int
		verifyInt   int
		excludeJSON string
		startedStr  string
		finishedStr sql.NullString
		updatedStr  string
	)
	if err := r.Scan(
		&run.ID,
		&run.AccountID,
		&snapID,
		&jobID,
		&run.LocalRoot,
		&run.SourceMountStatus,
		&warnInt,
		&run.RemoteCID,
		&run.RemotePathDisplay,
		&verifyInt,
		&excludeJSON,
		&run.Status,
		&run.LocalFilesScanned,
		&run.RemoteFilesLoaded,
		&run.MatchedCount,
		&run.MatchedBytes,
		&run.LocalOnlyCount,
		&run.LocalOnlyBytes,
		&run.RemoteOnlyCount,
		&run.RemoteOnlyBytes,
		&run.ConflictSHA1Count,
		&run.ConflictSHA1Bytes,
		&run.MovedOrRenamedCount,
		&run.MovedOrRenamedBytes,
		&run.ErrorMessage,
		&startedStr,
		&finishedStr,
		&updatedStr,
	); err != nil {
		return Run{}, err
	}
	if snapID.Valid {
		run.SnapshotID = snapID.String
	}
	if jobID.Valid {
		run.SyncJobID = jobID.String
	}
	run.SourceWritableWarning = warnInt == 1
	run.VerifySHA1 = verifyInt == 1
	run.ExcludeRules = make([]string, 0)
	_ = json.Unmarshal([]byte(excludeJSON), &run.ExcludeRules)
	run.StartedAt = parseTS(startedStr)
	if finishedStr.Valid && strings.TrimSpace(finishedStr.String) != "" {
		t := parseTS(finishedStr.String)
		run.FinishedAt = &t
	}
	run.UpdatedAt = parseTS(updatedStr)
	return run, nil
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

func nullableStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}

func normalizeMountStatus(st string) string {
	switch strings.ToLower(strings.TrimSpace(st)) {
	case "ro":
		return "ro"
	case "rw":
		return "rw"
	default:
		return "unknown"
	}
}

func isValidCategory(cat string) bool {
	switch cat {
	case CategoryMatched, CategoryLocalOnly, CategoryRemoteOnly, CategoryConflictSHA1, CategoryMovedOrRenamed:
		return true
	default:
		return false
	}
}

func normalizeRelPath(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if trimmed == "" || trimmed == "." || trimmed == "/" {
		return ""
	}
	cleaned := path.Clean("/" + trimmed)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func cleanStringList(items []string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
