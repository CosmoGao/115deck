package naming

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/redact"
)

// ServiceConfig 配置 115 命名兼容性深度体检引擎。
type ServiceConfig struct {
	DB       *db.DB
	EventBus events.Bus
	Clock    func() time.Time
}

// Service 提供本地 :ro 目录与云端快照双源只读命名深度体检、持久化查询与安全 POSIX 修复脚本生成能力。
// 严守源盘零写入红线：全包绝不调用任何文件写入、创建、修改、重命名或删除系统调用。
type Service struct {
	db       *db.DB
	eventBus events.Bus
	now      func() time.Time

	mu     sync.Mutex
	active map[string]context.CancelFunc
	wg     sync.WaitGroup
}

// NewService 创建命名兼容性深度体检服务。
func NewService(cfg ServiceConfig) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		db:       cfg.DB,
		eventBus: cfg.EventBus,
		now:      clock,
		active:   make(map[string]context.CancelFunc),
	}
}

type preparedAudit struct {
	run     AuditRun
	matcher *syncmod.ExcludeMatcher
}

// StartAudit 校验参数、创建命名体检批次并异步启动只读扫描（供 REST API 返回 202）。
func (s *Service) StartAudit(ctx context.Context, input StartAuditInput) (*AuditRun, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	prep, err := s.prepareAudit(ctx, input)
	if err != nil {
		return nil, err
	}
	if err := s.insertRun(ctx, prep.run); err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.active[prep.run.ID] = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go func(p preparedAudit) {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.active, p.run.ID)
			s.mu.Unlock()
			cancel()
		}()
		_, _ = s.executePrepared(runCtx, p)
	}(prep)

	runCopy := prep.run
	return &runCopy, nil
}

// RunAuditSync 同步执行一次完整的双源只读命名深度体检并返回终态结果（便于定时巡检编排与测试）。
func (s *Service) RunAuditSync(ctx context.Context, input StartAuditInput) (*AuditRun, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	prep, err := s.prepareAudit(ctx, input)
	if err != nil {
		return nil, err
	}
	if err := s.insertRun(ctx, prep.run); err != nil {
		return nil, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.active[prep.run.ID] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.active, prep.run.ID)
		s.mu.Unlock()
		cancel()
	}()

	return s.executePrepared(runCtx, prep)
}

// Cancel 请求取消运行中的命名体检批次。
func (s *Service) Cancel(ctx context.Context, runID string) (*AuditRun, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	cancel, ok := s.active[run.ID]
	s.mu.Unlock()
	if ok {
		cancel()
		return s.GetRun(ctx, run.ID)
	}

	if run.Status == StatusPending || run.Status == StatusRunning {
		now := s.now().UTC()
		nowStr := now.Format(utcTimestampLayout)
		if _, err := s.db.ExecContext(ctx, `
			UPDATE naming_audit_runs
			SET status = ?, finished_at = ?, updated_at = ?
			WHERE id = ? AND status IN ('pending', 'running')`,
			StatusCancelled, nowStr, nowStr, run.ID,
		); err != nil {
			return nil, fmt.Errorf("mark naming audit cancelled: %w", err)
		}
		updated, err := s.GetRun(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		s.publishRunUpdated(*updated)
		return updated, nil
	}
	return run, nil
}

// Stop 优雅取消全部运行中的异步命名体检并等待退出。
func (s *Service) Stop(ctx context.Context) {
	s.mu.Lock()
	for _, cancel := range s.active {
		cancel()
	}
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// RecoverInterrupted 在服务启动自愈时将遗留 pending/running 命名体检置为 interrupted。
func (s *Service) RecoverInterrupted(ctx context.Context) (int64, error) {
	if s.db == nil {
		return 0, fmt.Errorf("database is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	res, err := s.db.ExecContext(ctx, `
		UPDATE naming_audit_runs
		SET status = ?, error_message = CASE WHEN error_message = '' THEN '服务重启导致命名体检中断' ELSE error_message END,
		    finished_at = COALESCE(finished_at, ?), updated_at = ?
		WHERE status IN ('pending', 'running')`,
		StatusInterrupted, nowStr, nowStr,
	)
	if err != nil {
		return 0, fmt.Errorf("recover interrupted naming audits: %w", err)
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

// GetRun 查询单条命名体检批次详情。
func (s *Service) GetRun(ctx context.Context, runID string) (*AuditRun, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return nil, ErrAuditNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, source_type, account_id, snapshot_id, sync_job_id,
		       local_root, source_mount_status, source_writable_warning,
		       remote_cid, remote_path_display, exclude_rules_json, status,
		       scanned_entries, issue_count, error_count, warning_count, fixable_count,
		       error_message, started_at, finished_at, updated_at
		FROM naming_audit_runs
		WHERE id = ?`, id)
	run, err := scanAuditRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAuditNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get naming audit run: %w", err)
	}
	return &run, nil
}

// ListRuns 按筛选条件查询命名体检历史列表（按 started_at DESC 排序）。
func (s *Service) ListRuns(ctx context.Context, filter ListRunsFilter) ([]AuditRun, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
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

	var (
		where []string
		args  []any
	)
	if acc := strings.TrimSpace(filter.AccountID); acc != "" {
		where = append(where, "account_id = ?")
		args = append(args, acc)
	}
	if st := strings.TrimSpace(filter.SourceType); st != "" {
		where = append(where, "source_type = ?")
		args = append(args, st)
	}
	if status := strings.TrimSpace(filter.Status); status != "" {
		where = append(where, "status = ?")
		args = append(args, status)
	}

	query := `
		SELECT id, source_type, account_id, snapshot_id, sync_job_id,
		       local_root, source_mount_status, source_writable_warning,
		       remote_cid, remote_path_display, exclude_rules_json, status,
		       scanned_entries, issue_count, error_count, warning_count, fixable_count,
		       error_message, started_at, finished_at, updated_at
		FROM naming_audit_runs`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY started_at DESC, id DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list naming audit runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	runs := make([]AuditRun, 0)
	for rows.Next() {
		run, err := scanAuditRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan naming audit run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate naming audit runs: %w", err)
	}
	return runs, nil
}

// ListItems 分页筛选单次命名体检的问题明细。
func (s *Service) ListItems(ctx context.Context, runID string, filter ItemsFilter) (*ItemsPage, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := s.GetRun(ctx, runID); err != nil {
		return nil, err
	}

	page := filter.Page
	if page <= 0 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 500 {
		pageSize = 500
	}

	where := []string{"run_id = ?"}
	args := []any{strings.TrimSpace(runID)}

	if sev := strings.TrimSpace(filter.Severity); sev != "" {
		where = append(where, "severity = ?")
		args = append(args, sev)
	}
	if code := strings.TrimSpace(filter.RuleCode); code != "" {
		where = append(where, `INSTR(rule_codes_json, '"' || ? || '"') > 0`)
		args = append(args, code)
	}
	if filter.Fixable != nil {
		if *filter.Fixable {
			where = append(where, "fixable = 1")
		} else {
			where = append(where, "fixable = 0")
		}
	}
	if search := strings.ToLower(strings.TrimSpace(filter.Search)); search != "" {
		where = append(where, "(INSTR(LOWER(rel_path), ?) > 0 OR INSTR(LOWER(name), ?) > 0 OR INSTR(LOWER(proposed_rel_path), ?) > 0)")
		args = append(args, search, search, search)
	}

	whereClause := strings.Join(where, " AND ")

	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM naming_audit_items WHERE "+whereClause, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count naming audit items: %w", err)
	}

	offset := (page - 1) * pageSize
	queryArgs := append(append([]any{}, args...), pageSize, offset)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, run_id, rel_path, parent_rel_path, name, is_dir, severity,
		       rule_codes_json, reasons_json, suggestion, proposed_name, proposed_rel_path,
		       fixable, remote_file_id
		FROM naming_audit_items
		WHERE `+whereClause+`
		ORDER BY CASE WHEN severity = 'error' THEN 0 ELSE 1 END, rel_path ASC, id ASC
		LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("query naming audit items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]AuditItem, 0)
	for rows.Next() {
		it, err := scanAuditItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan naming audit item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate naming audit items: %w", err)
	}

	return &ItemsPage{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}, nil
}

// BuildFixScript 为指定的本地命名体检批次构建安全 POSIX Shell 修复脚本。
// 若目标批次为云端快照（remote_snapshot），严格返回 ErrFixScriptLocalOnly。
func (s *Service) BuildFixScript(ctx context.Context, runID string) (*FixScript, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.SourceType != SourceTypeLocal {
		return nil, ErrFixScriptLocalOnly
	}
	if run.Status != StatusCompleted {
		return nil, ErrAuditNotCompleted
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, run_id, rel_path, parent_rel_path, name, is_dir, severity,
		       rule_codes_json, reasons_json, suggestion, proposed_name, proposed_rel_path,
		       fixable, remote_file_id
		FROM naming_audit_items
		WHERE run_id = ? AND fixable = 1
		ORDER BY id ASC`, run.ID)
	if err != nil {
		return nil, fmt.Errorf("load fixable naming audit items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]AuditItem, 0)
	for rows.Next() {
		it, err := scanAuditItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan fixable naming audit item: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate fixable naming audit items: %w", err)
	}

	return GenerateFixScript(*run, items)
}

func (s *Service) prepareAudit(ctx context.Context, input StartAuditInput) (preparedAudit, error) {
	if s.db == nil {
		return preparedAudit{}, fmt.Errorf("database is not configured")
	}
	sourceType := strings.TrimSpace(input.SourceType)
	if sourceType == "" {
		if strings.TrimSpace(input.LocalRoot) != "" {
			sourceType = SourceTypeLocal
		} else {
			sourceType = SourceTypeRemoteSnapshot
		}
	}
	if sourceType != SourceTypeLocal && sourceType != SourceTypeRemoteSnapshot {
		return preparedAudit{}, fmt.Errorf("%w: unsupported source_type %q", ErrInvalidInput, sourceType)
	}

	accountID := strings.TrimSpace(input.AccountID)
	snapshotID := strings.TrimSpace(input.SnapshotID)
	syncJobID := strings.TrimSpace(input.SyncJobID)
	localRoot := strings.TrimSpace(input.LocalRoot)
	remoteCID := strings.TrimSpace(input.RemoteCID)
	remotePathDisplay := strings.TrimSpace(input.RemotePathDisplay)
	excludeRules := append([]string(nil), input.ExcludeRules...)

	// 若关联 sync_job_id，按需补齐未显式传入的字段（绝不覆盖显式传入值）。
	if syncJobID != "" {
		var (
			jobAcc        string
			jobLocalRoot  string
			jobRemoteCID  string
			jobRemoteDisp string
			jobExclJSON   string
		)
		err := s.db.QueryRowContext(ctx, `
			SELECT account_id, local_root, remote_cid, remote_path_display, exclude_rules_json
			FROM sync_jobs
			WHERE id = ?`, syncJobID).Scan(&jobAcc, &jobLocalRoot, &jobRemoteCID, &jobRemoteDisp, &jobExclJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return preparedAudit{}, fmt.Errorf("%w: sync_job_id %q not found", ErrInvalidInput, syncJobID)
		}
		if err != nil {
			return preparedAudit{}, fmt.Errorf("lookup sync job: %w", err)
		}
		if accountID == "" {
			accountID = jobAcc
		}
		if sourceType == SourceTypeLocal && localRoot == "" {
			localRoot = jobLocalRoot
		}
		if remoteCID == "" {
			remoteCID = jobRemoteCID
		}
		if remotePathDisplay == "" {
			remotePathDisplay = jobRemoteDisp
		}
		if len(excludeRules) == 0 && strings.TrimSpace(jobExclJSON) != "" {
			var parsed []string
			if err := json.Unmarshal([]byte(jobExclJSON), &parsed); err == nil {
				excludeRules = parsed
			}
		}
	}

	// 若指定 snapshot_id，校验其存在并补齐 account_id / remote_cid / remote_path_display。
	if snapshotID != "" {
		var (
			snapAcc  string
			snapRoot string
			snapDisp string
		)
		err := s.db.QueryRowContext(ctx, `
			SELECT account_id, root_cid, root_path_display
			FROM tree_snapshots
			WHERE id = ?`, snapshotID).Scan(&snapAcc, &snapRoot, &snapDisp)
		if errors.Is(err, sql.ErrNoRows) {
			return preparedAudit{}, fmt.Errorf("%w: snapshot_id %q not found", ErrInvalidInput, snapshotID)
		}
		if err != nil {
			return preparedAudit{}, fmt.Errorf("lookup tree snapshot: %w", err)
		}
		if accountID == "" {
			accountID = snapAcc
		}
		if remoteCID == "" {
			remoteCID = snapRoot
		}
		if remotePathDisplay == "" {
			remotePathDisplay = snapDisp
		}
	}

	if remoteCID == "" {
		remoteCID = "0"
	}
	if remotePathDisplay == "" {
		remotePathDisplay = "/"
	}

	// 校验可选/必填 account_id 存在。
	if accountID != "" {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM accounts WHERE id = ?`, accountID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return preparedAudit{}, fmt.Errorf("%w: account_id %q not found", ErrInvalidInput, accountID)
			}
			return preparedAudit{}, fmt.Errorf("check account exists: %w", err)
		}
	}

	var (
		matcher               *syncmod.ExcludeMatcher
		mountStatus           = "unknown"
		sourceWritableWarning = false
	)

	switch sourceType {
	case SourceTypeLocal:
		if localRoot == "" {
			return preparedAudit{}, fmt.Errorf("%w: local_root is required for local naming audit", ErrInvalidInput)
		}
		compiled, err := syncmod.NewExcludeMatcher(excludeRules)
		if err != nil {
			return preparedAudit{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		matcher = compiled

		// 仅通过 /proc/self/mountinfo 与只读 stat 检测源目录挂载态，绝不向源盘写入任何探测文件。
		mountRes := syncmod.CheckSourceMount(localRoot)
		if !mountRes.Exists || !mountRes.IsDir {
			return preparedAudit{}, fmt.Errorf("%w: %s", ErrInvalidInput, mountRes.Message)
		}
		mountStatus = normalizeMountStatus(mountRes.Status)
		sourceWritableWarning = mountRes.SourceWritableWarning

	case SourceTypeRemoteSnapshot:
		if accountID == "" {
			return preparedAudit{}, fmt.Errorf("%w: account_id is required for remote_snapshot naming audit", ErrInvalidInput)
		}
		localRoot = ""
		if len(excludeRules) > 0 {
			compiled, err := syncmod.NewExcludeMatcher(excludeRules)
			if err != nil {
				return preparedAudit{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
			}
			matcher = compiled
		}
		// 若未显式指定 snapshot_id，尽量关联该账号最新完成的快照批次 ID（无快照记录时置空并照常读取 remote_tree_cache）。
		if snapshotID == "" {
			var latestID string
			err := s.db.QueryRowContext(ctx, `
				SELECT id
				FROM tree_snapshots
				WHERE account_id = ? AND status = 'completed' AND (root_cid = ? OR root_cid = '0')
				ORDER BY CASE WHEN root_cid = ? THEN 0 ELSE 1 END, finished_at DESC, updated_at DESC
				LIMIT 1`, accountID, remoteCID, remoteCID).Scan(&latestID)
			if err == nil {
				snapshotID = latestID
			}
		}
	}

	if excludeRules == nil {
		excludeRules = []string{}
	}

	now := s.now().UTC()
	run := AuditRun{
		ID:                    uuid.NewString(),
		SourceType:            sourceType,
		AccountID:             accountID,
		SnapshotID:            snapshotID,
		SyncJobID:             syncJobID,
		LocalRoot:             localRoot,
		SourceMountStatus:     mountStatus,
		SourceWritableWarning: sourceWritableWarning,
		RemoteCID:             remoteCID,
		RemotePathDisplay:     remotePathDisplay,
		ExcludeRules:          excludeRules,
		Status:                StatusPending,
		StartedAt:             now,
		UpdatedAt:             now,
	}

	return preparedAudit{
		run:     run,
		matcher: matcher,
	}, nil
}

func (s *Service) insertRun(ctx context.Context, run AuditRun) error {
	exclJSON, err := json.Marshal(run.ExcludeRules)
	if err != nil {
		return fmt.Errorf("marshal exclude rules: %w", err)
	}
	nowStr := run.StartedAt.UTC().Format(utcTimestampLayout)
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO naming_audit_runs (
			id, source_type, account_id, snapshot_id, sync_job_id,
			local_root, source_mount_status, source_writable_warning,
			remote_cid, remote_path_display, exclude_rules_json, status,
			scanned_entries, issue_count, error_count, warning_count, fixable_count,
			error_message, started_at, finished_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, 0, 0, '', ?, NULL, ?)`,
		run.ID,
		run.SourceType,
		nullableStr(run.AccountID),
		nullableStr(run.SnapshotID),
		nullableStr(run.SyncJobID),
		run.LocalRoot,
		run.SourceMountStatus,
		boolToInt(run.SourceWritableWarning),
		run.RemoteCID,
		run.RemotePathDisplay,
		string(exclJSON),
		run.Status,
		nowStr,
		nowStr,
	)
	if err != nil {
		return fmt.Errorf("insert naming_audit_runs: %w", err)
	}
	return nil
}

func (s *Service) executePrepared(ctx context.Context, prep preparedAudit) (*AuditRun, error) {
	run := prep.run
	run.Status = StatusRunning
	run.UpdatedAt = s.now().UTC()
	_, _ = s.db.ExecContext(context.Background(), `
		UPDATE naming_audit_runs SET status = ?, updated_at = ? WHERE id = ?`,
		StatusRunning, run.UpdatedAt.Format(utcTimestampLayout), run.ID,
	)
	s.publishRunUpdated(run)

	var (
		entries []EntryInput
		scanErr error
	)
	switch run.SourceType {
	case SourceTypeLocal:
		entries, scanErr = scanLocalEntries(ctx, run.LocalRoot, prep.matcher)
	case SourceTypeRemoteSnapshot:
		entries, scanErr = s.scanRemoteEntries(ctx, run.AccountID, run.RemoteCID, prep.matcher)
	default:
		scanErr = fmt.Errorf("unsupported source_type %q", run.SourceType)
	}

	if scanErr != nil {
		return s.finishWithError(run, scanErr)
	}

	allowFix := run.SourceType == SourceTypeLocal
	items := EvaluateTree(entries, allowFix)

	var (
		errorCount   int64
		warningCount int64
		fixableCount int64
	)
	for i := range items {
		items[i].RunID = run.ID
		if items[i].Severity == SeverityError {
			errorCount++
		} else {
			warningCount++
		}
		if items[i].Fixable {
			fixableCount++
		}
	}

	finishedAt := s.now().UTC()
	finishedStr := finishedAt.Format(utcTimestampLayout)

	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return s.finishWithError(run, fmt.Errorf("begin naming audit tx: %w", err))
	}
	defer func() { _ = tx.Rollback() }()

	if len(items) > 0 {
		stmt, err := tx.PrepareContext(context.Background(), `
			INSERT INTO naming_audit_items (
				run_id, rel_path, parent_rel_path, name, is_dir, severity,
				rule_codes_json, reasons_json, suggestion, proposed_name, proposed_rel_path,
				fixable, remote_file_id
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return s.finishWithError(run, fmt.Errorf("prepare naming_audit_items insert: %w", err))
		}
		for _, it := range items {
			codesJSON, _ := json.Marshal(nonNilSlice(it.RuleCodes))
			reasonsJSON, _ := json.Marshal(nonNilSlice(it.Reasons))
			if _, err := stmt.ExecContext(context.Background(),
				run.ID,
				it.RelPath,
				it.ParentRelPath,
				it.Name,
				boolToInt(it.IsDir),
				it.Severity,
				string(codesJSON),
				string(reasonsJSON),
				it.Suggestion,
				it.ProposedName,
				it.ProposedRelPath,
				boolToInt(it.Fixable),
				it.RemoteFileID,
			); err != nil {
				_ = stmt.Close()
				return s.finishWithError(run, fmt.Errorf("insert naming_audit_items: %w", err))
			}
		}
		if err := stmt.Close(); err != nil {
			return s.finishWithError(run, fmt.Errorf("close naming_audit_items stmt: %w", err))
		}
	}

	if _, err := tx.ExecContext(context.Background(), `
		UPDATE naming_audit_runs
		SET status = ?, scanned_entries = ?, issue_count = ?, error_count = ?,
		    warning_count = ?, fixable_count = ?, error_message = '',
		    finished_at = ?, updated_at = ?
		WHERE id = ?`,
		StatusCompleted,
		int64(len(entries)),
		int64(len(items)),
		errorCount,
		warningCount,
		fixableCount,
		finishedStr,
		finishedStr,
		run.ID,
	); err != nil {
		return s.finishWithError(run, fmt.Errorf("update naming_audit_runs completed: %w", err))
	}

	if err := tx.Commit(); err != nil {
		return s.finishWithError(run, fmt.Errorf("commit naming audit tx: %w", err))
	}

	run.Status = StatusCompleted
	run.ScannedEntries = int64(len(entries))
	run.IssueCount = int64(len(items))
	run.ErrorCount = errorCount
	run.WarningCount = warningCount
	run.FixableCount = fixableCount
	run.ErrorMessage = ""
	run.FinishedAt = &finishedAt
	run.UpdatedAt = finishedAt

	s.publishRunUpdated(run)
	return &run, nil
}

func (s *Service) finishWithError(run AuditRun, cause error) (*AuditRun, error) {
	status := StatusFailed
	if errors.Is(cause, context.Canceled) {
		status = StatusCancelled
	}
	sanitizedErr := redact.SanitizeHostPaths(cause.Error(), run.LocalRoot)
	finishedAt := s.now().UTC()
	finishedStr := finishedAt.Format(utcTimestampLayout)
	_, _ = s.db.ExecContext(context.Background(), `
		UPDATE naming_audit_runs
		SET status = ?, error_message = ?, finished_at = ?, updated_at = ?
		WHERE id = ?`,
		status, sanitizedErr, finishedStr, finishedStr, run.ID,
	)

	run.Status = status
	run.ErrorMessage = sanitizedErr
	run.FinishedAt = &finishedAt
	run.UpdatedAt = finishedAt
	s.publishRunUpdated(run)
	return &run, cause
}

// scanLocalEntries 严格以只读 os.ReadDir 遍历本地目录与普通文件（跳过符号链接与非普通文件），
// 同时收集目录自身与文件自身供命名规则引擎体检。
func scanLocalEntries(ctx context.Context, localRoot string, matcher *syncmod.ExcludeMatcher) ([]EntryInput, error) {
	entries := make([]EntryInput, 0)

	var walk func(absDir, relDir string) error
	walk = func(absDir, relDir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		dirEntries, err := os.ReadDir(absDir)
		if err != nil {
			return fmt.Errorf("read local directory read-only: %w", err)
		}
		for _, de := range dirEntries {
			if err := ctx.Err(); err != nil {
				return err
			}
			// 跳过符号链接，防止循环或越界读取。
			mode := de.Type()
			if mode&os.ModeSymlink != 0 {
				continue
			}

			name := de.Name()
			childRel := joinRelPath(relDir, name)
			childAbs := filepath.Join(absDir, name)

			if de.IsDir() {
				if matcher != nil && matcher.ShouldExcludeDir(childRel, name) {
					continue
				}
				entries = append(entries, EntryInput{
					RelPath:       childRel,
					ParentRelPath: relDir,
					Name:          name,
					IsDir:         true,
				})
				if err := walk(childAbs, childRel); err != nil {
					return err
				}
				continue
			}

			if !mode.IsRegular() {
				continue
			}
			if matcher != nil && matcher.ShouldExcludeFile(childRel, name) {
				continue
			}
			entries = append(entries, EntryInput{
				RelPath:       childRel,
				ParentRelPath: relDir,
				Name:          name,
				IsDir:         false,
			})
		}
		return nil
	}

	if err := walk(localRoot, ""); err != nil {
		return nil, err
	}
	return entries, nil
}

type remoteCacheNode struct {
	FileID    string
	ParentCID string
	Name      string
	IsDir     bool
	RelPath   string
}

// scanRemoteEntries 零网络请求从 SQLite remote_tree_cache 读取指定 (account_id, remote_cid) 子树，
// 缺失 rel_path 时由 parent_cid 链自动拼接完整相对路径，并防止潜在循环引用。
func (s *Service) scanRemoteEntries(ctx context.Context, accountID, remoteCID string, matcher *syncmod.ExcludeMatcher) ([]EntryInput, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT file_id, parent_cid, name, is_dir, rel_path
		FROM remote_tree_cache
		WHERE account_id = ?`, accountID)
	if err != nil {
		return nil, fmt.Errorf("query remote_tree_cache: %w", err)
	}
	defer func() { _ = rows.Close() }()

	byID := make(map[string]*remoteCacheNode)
	children := make(map[string][]*remoteCacheNode)
	for rows.Next() {
		var (
			n        remoteCacheNode
			isDirInt int
		)
		if err := rows.Scan(&n.FileID, &n.ParentCID, &n.Name, &isDirInt, &n.RelPath); err != nil {
			return nil, fmt.Errorf("scan remote_tree_cache row: %w", err)
		}
		n.IsDir = isDirInt == 1
		if strings.TrimSpace(n.ParentCID) == "" {
			n.ParentCID = "0"
		}
		nodeCopy := n
		byID[nodeCopy.FileID] = &nodeCopy
		children[nodeCopy.ParentCID] = append(children[nodeCopy.ParentCID], &nodeCopy)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate remote_tree_cache: %w", err)
	}

	// 对每层子节点按 file_id 确定性排序。
	for pid := range children {
		sort.Slice(children[pid], func(i, j int) bool {
			if children[pid][i].Name != children[pid][j].Name {
				return children[pid][i].Name < children[pid][j].Name
			}
			return children[pid][i].FileID < children[pid][j].FileID
		})
	}

	rootCID := strings.TrimSpace(remoteCID)
	if rootCID == "" {
		rootCID = "0"
	}

	visited := make(map[string]struct{}, len(byID)+1)
	if rootCID != "0" {
		visited[rootCID] = struct{}{}
	}
	entries := make([]EntryInput, 0)

	var walkNode func(n *remoteCacheNode, parentRel string) error
	walkNode = func(n *remoteCacheNode, parentRel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, seen := visited[n.FileID]; seen {
			return nil
		}
		visited[n.FileID] = struct{}{}

		rel := joinRelPath(parentRel, n.Name)
		if n.IsDir {
			if matcher != nil && matcher.ShouldExcludeDir(rel, n.Name) {
				return nil
			}
		} else {
			if matcher != nil && matcher.ShouldExcludeFile(rel, n.Name) {
				return nil
			}
		}

		entries = append(entries, EntryInput{
			RelPath:       rel,
			ParentRelPath: parentRel,
			Name:          n.Name,
			IsDir:         n.IsDir,
			RemoteFileID:  n.FileID,
		})

		if n.IsDir {
			for _, child := range children[n.FileID] {
				if err := walkNode(child, rel); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for _, top := range children[rootCID] {
		if err := walkNode(top, ""); err != nil {
			return nil, err
		}
	}

	// 当全盘审计（root_cid == "0"）且存在 v0.1 遗留部分缓存（其 parent_cid 未入库）时，
	// 兜底纳入这些断链组件，确保升级后的存量缓存也能完整审计。
	if rootCID == "0" {
		orphanRoots := make([]*remoteCacheNode, 0)
		for _, node := range byID {
			if _, seen := visited[node.FileID]; seen {
				continue
			}
			if _, hasParent := byID[node.ParentCID]; !hasParent && node.ParentCID != "0" {
				orphanRoots = append(orphanRoots, node)
			}
		}
		sort.Slice(orphanRoots, func(i, j int) bool {
			return orphanRoots[i].FileID < orphanRoots[j].FileID
		})
		for _, root := range orphanRoots {
			parentRel := ""
			if cleaned := strings.TrimPrefix(strings.ReplaceAll(root.RelPath, "\\", "/"), "/"); cleaned != "" {
				if idx := strings.LastIndexByte(cleaned, '/'); idx >= 0 {
					parentRel = cleaned[:idx]
				}
			}
			if err := walkNode(root, parentRel); err != nil {
				return nil, err
			}
		}
	}

	return entries, nil
}

func (s *Service) publishRunUpdated(run AuditRun) {
	if s.eventBus == nil {
		return
	}
	// 严格脱敏：事件载荷绝不包含宿主机 local_root 绝对路径。
	payload := map[string]any{
		"run_id":                  run.ID,
		"source_type":             run.SourceType,
		"account_id":              run.AccountID,
		"snapshot_id":             run.SnapshotID,
		"remote_cid":              run.RemoteCID,
		"remote_path_display":     run.RemotePathDisplay,
		"source_mount_status":     run.SourceMountStatus,
		"source_writable_warning": run.SourceWritableWarning,
		"status":                  run.Status,
		"scanned_entries":         run.ScannedEntries,
		"issue_count":             run.IssueCount,
		"error_count":             run.ErrorCount,
		"warning_count":           run.WarningCount,
		"fixable_count":           run.FixableCount,
	}
	if run.ErrorMessage != "" {
		payload["error_message"] = run.ErrorMessage
	}
	s.eventBus.Publish(events.Event{
		Type:      EventNamingUpdated,
		Timestamp: s.now().UTC(),
		Payload:   payload,
	})
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAuditRun(sc rowScanner) (AuditRun, error) {
	var (
		run          AuditRun
		accID        sql.NullString
		snapID       sql.NullString
		jobID        sql.NullString
		warnInt      int
		exclJSON     string
		startedStr   string
		finishedNull sql.NullString
		updatedStr   string
	)
	if err := sc.Scan(
		&run.ID,
		&run.SourceType,
		&accID,
		&snapID,
		&jobID,
		&run.LocalRoot,
		&run.SourceMountStatus,
		&warnInt,
		&run.RemoteCID,
		&run.RemotePathDisplay,
		&exclJSON,
		&run.Status,
		&run.ScannedEntries,
		&run.IssueCount,
		&run.ErrorCount,
		&run.WarningCount,
		&run.FixableCount,
		&run.ErrorMessage,
		&startedStr,
		&finishedNull,
		&updatedStr,
	); err != nil {
		return AuditRun{}, err
	}
	run.AccountID = accID.String
	run.SnapshotID = snapID.String
	run.SyncJobID = jobID.String
	run.SourceWritableWarning = warnInt == 1
	if err := json.Unmarshal([]byte(exclJSON), &run.ExcludeRules); err != nil || run.ExcludeRules == nil {
		run.ExcludeRules = []string{}
	}
	run.StartedAt = parseTime(startedStr)
	run.UpdatedAt = parseTime(updatedStr)
	if finishedNull.Valid && strings.TrimSpace(finishedNull.String) != "" {
		t := parseTime(finishedNull.String)
		if !t.IsZero() {
			run.FinishedAt = &t
		}
	}
	return run, nil
}

func scanAuditItem(sc rowScanner) (AuditItem, error) {
	var (
		it          AuditItem
		isDirInt    int
		fixableInt  int
		codesJSON   string
		reasonsJSON string
	)
	if err := sc.Scan(
		&it.ID,
		&it.RunID,
		&it.RelPath,
		&it.ParentRelPath,
		&it.Name,
		&isDirInt,
		&it.Severity,
		&codesJSON,
		&reasonsJSON,
		&it.Suggestion,
		&it.ProposedName,
		&it.ProposedRelPath,
		&fixableInt,
		&it.RemoteFileID,
	); err != nil {
		return AuditItem{}, err
	}
	it.IsDir = isDirInt == 1
	it.Fixable = fixableInt == 1
	if err := json.Unmarshal([]byte(codesJSON), &it.RuleCodes); err != nil || it.RuleCodes == nil {
		it.RuleCodes = []string{}
	}
	if err := json.Unmarshal([]byte(reasonsJSON), &it.Reasons); err != nil || it.Reasons == nil {
		it.Reasons = []string{}
	}
	return it, nil
}

func normalizeMountStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ro":
		return "ro"
	case "rw":
		return "rw"
	default:
		return "unknown"
	}
}

func parseTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func nullableStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
