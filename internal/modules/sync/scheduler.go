package syncmod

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
	"github.com/robfig/cron/v3"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/transfer"
)

const (
	stopKindNone int32 = iota
	stopKindPause
	stopKindCancel
	stopKindShutdown
)

type activeRunHandle struct {
	runID    string
	cancel   context.CancelFunc
	stopKind atomic.Int32
	done     chan struct{}
}

// SchedulerConfig 配置同步任务持久化管理、Cron 调度与重启自愈器。
type SchedulerConfig struct {
	DB              *db.DB
	Executor        *Executor
	CheckpointStore transfer.CheckpointStore
	EventBus        events.Bus
	Clock           func() time.Time
}

// Scheduler 负责 sync_jobs CRUD、标准 5 字段 Cron 调度、热调速限速器、手动触发/暂停/取消及服务重启自愈。
type Scheduler struct {
	db              *db.DB
	executor        *Executor
	checkpointStore transfer.CheckpointStore
	eventBus        events.Bus
	now             func() time.Time

	cronParser cron.Parser
	cronRunner *cron.Cron

	mu           sync.Mutex
	bgCtx        context.Context
	bgCancel     context.CancelFunc
	cronEntries  map[string]cron.EntryID
	rateLimiters map[string]*transfer.RateLimiter
	activeRuns   map[string]*activeRunHandle
	started      bool
}

// NewScheduler 创建同步持久化调度器。
func NewScheduler(cfg SchedulerConfig) *Scheduler {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	return &Scheduler{
		db:              cfg.DB,
		executor:        cfg.Executor,
		checkpointStore: cfg.CheckpointStore,
		eventBus:        cfg.EventBus,
		now:             clock,
		cronParser:      parser,
		cronRunner:      cron.New(cron.WithParser(parser)),
		cronEntries:     make(map[string]cron.EntryID),
		rateLimiters:    make(map[string]*transfer.RateLimiter),
		activeRuns:      make(map[string]*activeRunHandle),
	}
}

// Start 启动调度器：先执行服务重启自愈，再加载全部启用任务的 Cron 排程。
func (s *Scheduler) Start(ctx context.Context) (*RecoverySummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	recovery, err := s.RecoverInterruptedRuns(ctx)
	if err != nil {
		return nil, err
	}

	bgCtx, bgCancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.bgCtx = bgCtx
	s.bgCancel = bgCancel
	s.started = true
	s.mu.Unlock()

	jobs, err := s.listJobsRaw(ctx)
	if err != nil {
		return recovery, fmt.Errorf("load sync jobs for cron: %w", err)
	}
	for _, job := range jobs {
		s.ensureRateLimiter(job.ID, job.RateLimitKBps)
		if job.Enabled && strings.TrimSpace(job.ScheduleCron) != "" {
			_ = s.registerCronLockedOrLock(job.ID, job.ScheduleCron)
		}
	}
	s.cronRunner.Start()
	return recovery, nil
}

// Stop 优雅停止 Cron 调度与全部运行中的同步批次，保留已完成分片断点以便重启续传。
func (s *Scheduler) Stop(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	cronDoneCtx := s.cronRunner.Stop()

	s.mu.Lock()
	handles := make([]*activeRunHandle, 0, len(s.activeRuns))
	for _, h := range s.activeRuns {
		h.stopKind.CompareAndSwap(stopKindNone, stopKindShutdown)
		h.cancel()
		handles = append(handles, h)
	}
	cancelBg := s.bgCancel
	s.started = false
	s.mu.Unlock()

	if cancelBg != nil {
		cancelBg()
	}

	for _, h := range handles {
		select {
		case <-h.done:
		case <-ctx.Done():
			return
		}
	}
	select {
	case <-cronDoneCtx.Done():
	case <-ctx.Done():
	}
}

// RecoverInterruptedRuns 服务重启自愈：
// 1. 扫描遗留 running/pending 状态的 sync_runs，标记 interrupted 与中断原因；
// 2. 将遗留 uploading 状态的 local_file_index 复位为 pending（绝不删除未过期的 upload_checkpoints，确保下次续传复用分片）；
// 3. 清理已过期的 upload_checkpoints 并记录脱敏审计日志。
func (s *Scheduler) RecoverInterruptedRuns(ctx context.Context) (*RecoverySummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	summary := &RecoverySummary{}

	resRuns, err := s.db.ExecContext(ctx, `
		UPDATE sync_runs
		SET status = ?,
		    error_message = CASE WHEN error_message = '' THEN 'interrupted by service restart' ELSE error_message END,
		    finished_at = ?
		WHERE status IN (?, ?)`,
		RunStatusInterrupted, nowStr, RunStatusRunning, RunStatusPending,
	)
	if err != nil {
		return nil, fmt.Errorf("recover interrupted sync_runs: %w", err)
	}
	summary.RecoveredRuns, _ = resRuns.RowsAffected()

	resFiles, err := s.db.ExecContext(ctx, `
		UPDATE local_file_index
		SET sync_state = ?, updated_at = ?
		WHERE sync_state = ?`,
		FileStatePending, nowStr, FileStateUploading,
	)
	if err != nil {
		return nil, fmt.Errorf("reset uploading local_file_index: %w", err)
	}
	summary.ResetUploading, _ = resFiles.RowsAffected()

	if s.checkpointStore != nil {
		cleaned, err := s.checkpointStore.DeleteExpired(ctx)
		if err != nil {
			return summary, fmt.Errorf("cleanup expired upload checkpoints: %w", err)
		}
		summary.ExpiredCheckpoints = cleaned
	}

	if summary.RecoveredRuns > 0 || summary.ResetUploading > 0 || summary.ExpiredCheckpoints > 0 {
		_, _ = s.db.ExecContext(ctx, `
			INSERT INTO audit_events (id, category, severity, event_type, summary, details_json, created_at)
			VALUES (?, 'sync', 'warning', 'sync.startup_recovery', ?, ?, ?)`,
			uuid.NewString(),
			fmt.Sprintf("服务重启自愈：标记中断批次 %d 个，复位上传中文件 %d 个（已保留有效分片断点），清理过期断点 %d 个",
				summary.RecoveredRuns, summary.ResetUploading, summary.ExpiredCheckpoints),
			mustJSON(summary),
			nowStr,
		)
	}
	return summary, nil
}

// CreateJob 创建新的单向增量同步任务，强制校验 conflict_policy='skip_and_record'、Cron 与排除规则合法性。
func (s *Scheduler) CreateJob(ctx context.Context, in CreateJobInput) (*JobView, error) {
	accountID := strings.TrimSpace(in.AccountID)
	name := strings.TrimSpace(in.Name)
	localRoot := strings.TrimSpace(in.LocalRoot)
	remoteCID := strings.TrimSpace(in.RemoteCID)
	if remoteCID == "" {
		remoteCID = "0"
	}
	if accountID == "" {
		return nil, fmt.Errorf("%w: account_id is required", ErrInvalidJob)
	}
	if name == "" {
		return nil, fmt.Errorf("%w: job name is required", ErrInvalidJob)
	}
	if localRoot == "" {
		return nil, fmt.Errorf("%w: local_root is required", ErrInvalidJob)
	}
	if err := s.ensureAccountExists(ctx, accountID); err != nil {
		return nil, err
	}

	policy := strings.TrimSpace(in.ConflictPolicy)
	if policy == "" {
		policy = ConflictPolicySkipAndRecord
	}
	if policy != ConflictPolicySkipAndRecord {
		return nil, ErrUnsupportedConflictPolicy
	}

	cronExpr := strings.TrimSpace(in.ScheduleCron)
	if cronExpr != "" {
		if _, err := s.cronParser.Parse(cronExpr); err != nil {
			return nil, fmt.Errorf("%w: invalid schedule_cron %q: %v", ErrInvalidJob, cronExpr, err)
		}
	}

	concurrency := in.Concurrency
	if concurrency == 0 {
		concurrency = 1
	}
	if concurrency < 1 || concurrency > 16 {
		return nil, fmt.Errorf("%w: concurrency must be between 1 and 16", ErrInvalidJob)
	}
	fileIntervalMS := 2000
	if in.FileIntervalMS != nil {
		if *in.FileIntervalMS < 0 {
			return nil, fmt.Errorf("%w: file_interval_ms must be >= 0", ErrInvalidJob)
		}
		fileIntervalMS = *in.FileIntervalMS
	}
	jitterMS := 500
	if in.JitterMS != nil {
		if *in.JitterMS < 0 {
			return nil, fmt.Errorf("%w: jitter_ms must be >= 0", ErrInvalidJob)
		}
		jitterMS = *in.JitterMS
	}
	if in.RateLimitKBps < 0 {
		return nil, fmt.Errorf("%w: rate_limit_kbps must be >= 0", ErrInvalidJob)
	}
	if in.MinFileSizeBytes < 0 {
		return nil, fmt.Errorf("%w: min_file_size_bytes must be >= 0", ErrInvalidJob)
	}

	excludeRules := cleanStringList(in.ExcludeRules)
	if _, err := NewExcludeMatcher(excludeRules); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidJob, err)
	}
	excludeJSON, _ := json.Marshal(excludeRules)

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	enInt := 0
	if enabled {
		enInt = 1
	}

	now := s.now()
	nowStr := now.UTC().Format(utcTimestampLayout)
	id := uuid.NewString()

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO sync_jobs (
			id, account_id, name, local_root, remote_cid, remote_path_display,
			enabled, schedule_cron, concurrency, file_interval_ms, jitter_ms,
			rate_limit_kbps, min_file_size_bytes, exclude_rules_json, conflict_policy,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, accountID, name, localRoot, remoteCID, strings.TrimSpace(in.RemotePathDisplay),
		enInt, cronExpr, concurrency, fileIntervalMS, jitterMS,
		in.RateLimitKBps, in.MinFileSizeBytes, string(excludeJSON), ConflictPolicySkipAndRecord,
		nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("insert sync job: %w", err)
	}

	s.ensureRateLimiter(id, in.RateLimitKBps)
	if enabled && cronExpr != "" {
		_ = s.registerCronLockedOrLock(id, cronExpr)
	}
	return s.GetJob(ctx, id)
}

// UpdateJob 更新同步任务配置，立即生效热调速限速器与 Cron 排程。
func (s *Scheduler) UpdateJob(ctx context.Context, id string, in UpdateJobInput) (*JobView, error) {
	job, err := s.getJobRaw(ctx, id)
	if err != nil {
		return nil, err
	}

	if in.ConflictPolicy != nil && strings.TrimSpace(*in.ConflictPolicy) != "" && strings.TrimSpace(*in.ConflictPolicy) != ConflictPolicySkipAndRecord {
		return nil, ErrUnsupportedConflictPolicy
	}
	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: job name must not be empty", ErrInvalidJob)
		}
		job.Name = trimmed
	}
	if in.LocalRoot != nil {
		trimmed := strings.TrimSpace(*in.LocalRoot)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: local_root must not be empty", ErrInvalidJob)
		}
		job.LocalRoot = trimmed
	}
	if in.RemoteCID != nil {
		cid := strings.TrimSpace(*in.RemoteCID)
		if cid == "" {
			cid = "0"
		}
		job.RemoteCID = cid
	}
	if in.RemotePathDisplay != nil {
		job.RemotePathDisplay = strings.TrimSpace(*in.RemotePathDisplay)
	}
	if in.Enabled != nil {
		job.Enabled = *in.Enabled
	}
	if in.ScheduleCron != nil {
		expr := strings.TrimSpace(*in.ScheduleCron)
		if expr != "" {
			if _, err := s.cronParser.Parse(expr); err != nil {
				return nil, fmt.Errorf("%w: invalid schedule_cron %q: %v", ErrInvalidJob, expr, err)
			}
		}
		job.ScheduleCron = expr
	}
	if in.Concurrency != nil {
		if *in.Concurrency < 1 || *in.Concurrency > 16 {
			return nil, fmt.Errorf("%w: concurrency must be between 1 and 16", ErrInvalidJob)
		}
		job.Concurrency = *in.Concurrency
	}
	if in.FileIntervalMS != nil {
		if *in.FileIntervalMS < 0 {
			return nil, fmt.Errorf("%w: file_interval_ms must be >= 0", ErrInvalidJob)
		}
		job.FileIntervalMS = *in.FileIntervalMS
	}
	if in.JitterMS != nil {
		if *in.JitterMS < 0 {
			return nil, fmt.Errorf("%w: jitter_ms must be >= 0", ErrInvalidJob)
		}
		job.JitterMS = *in.JitterMS
	}
	if in.RateLimitKBps != nil {
		if *in.RateLimitKBps < 0 {
			return nil, fmt.Errorf("%w: rate_limit_kbps must be >= 0", ErrInvalidJob)
		}
		job.RateLimitKBps = *in.RateLimitKBps
	}
	if in.MinFileSizeBytes != nil {
		if *in.MinFileSizeBytes < 0 {
			return nil, fmt.Errorf("%w: min_file_size_bytes must be >= 0", ErrInvalidJob)
		}
		job.MinFileSizeBytes = *in.MinFileSizeBytes
	}
	if in.ExcludeRules != nil {
		cleaned := cleanStringList(*in.ExcludeRules)
		if _, err := NewExcludeMatcher(cleaned); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidJob, err)
		}
		job.ExcludeRules = cleaned
	}

	excludeJSON, _ := json.Marshal(job.ExcludeRules)
	enInt := 0
	if job.Enabled {
		enInt = 1
	}
	nowStr := s.now().UTC().Format(utcTimestampLayout)

	if _, err := s.db.ExecContext(ctx, `
		UPDATE sync_jobs
		SET name = ?, local_root = ?, remote_cid = ?, remote_path_display = ?,
		    enabled = ?, schedule_cron = ?, concurrency = ?, file_interval_ms = ?,
		    jitter_ms = ?, rate_limit_kbps = ?, min_file_size_bytes = ?,
		    exclude_rules_json = ?, conflict_policy = ?, updated_at = ?
		WHERE id = ?`,
		job.Name, job.LocalRoot, job.RemoteCID, job.RemotePathDisplay,
		enInt, job.ScheduleCron, job.Concurrency, job.FileIntervalMS,
		job.JitterMS, job.RateLimitKBps, job.MinFileSizeBytes,
		string(excludeJSON), ConflictPolicySkipAndRecord, nowStr, id,
	); err != nil {
		return nil, fmt.Errorf("update sync job %s: %w", id, err)
	}

	// 热更新正在运行或待运行任务的共享上行限速器。
	s.ensureRateLimiter(id, job.RateLimitKBps).SetLimitKBps(int64(job.RateLimitKBps))
	// 刷新 Cron 定时注册。
	if job.Enabled && job.ScheduleCron != "" {
		_ = s.registerCronLockedOrLock(id, job.ScheduleCron)
	} else {
		s.unregisterCron(id)
	}

	return s.GetJob(ctx, id)
}

// DeleteJob 取消运行中批次、注销 Cron 并删除任务记录。
func (s *Scheduler) DeleteJob(ctx context.Context, id string) error {
	s.unregisterCron(id)

	s.mu.Lock()
	h, running := s.activeRuns[id]
	if running {
		h.stopKind.Store(stopKindCancel)
		h.cancel()
	}
	delete(s.rateLimiters, id)
	s.mu.Unlock()

	if running {
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
		}
	}

	res, err := s.db.ExecContext(ctx, `DELETE FROM sync_jobs WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete sync job %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrJobNotFound
	}
	return nil
}

// ListJobs 返回全部同步任务视图（含只读挂载检测告警与实时计数）。
func (s *Scheduler) ListJobs(ctx context.Context) ([]JobView, error) {
	jobs, err := s.listJobsRaw(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]JobView, 0, len(jobs))
	for _, j := range jobs {
		v, err := s.buildJobView(ctx, j)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, nil
}

// GetJob 返回单个同步任务完整视图。
func (s *Scheduler) GetJob(ctx context.Context, id string) (*JobView, error) {
	job, err := s.getJobRaw(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.buildJobView(ctx, *job)
}

// TriggerJob 异步触发一次同步批次执行，返回刚创建的 Run 记录。
func (s *Scheduler) TriggerJob(ctx context.Context, jobID, triggerType string) (*Run, error) {
	run, _, err := s.startRun(ctx, jobID, triggerType)
	return run, err
}

// RunJobSync 同步阻塞执行一次任务批次（便于集成测试确定性等待完成）。
func (s *Scheduler) RunJobSync(ctx context.Context, jobID, triggerType string) (*Run, error) {
	run, done, err := s.startRun(ctx, jobID, triggerType)
	if err != nil {
		return nil, err
	}
	select {
	case <-done:
		return s.GetRun(context.Background(), run.ID)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) startRun(ctx context.Context, jobID, triggerType string) (*Run, <-chan struct{}, error) {
	job, err := s.getJobRaw(ctx, jobID)
	if err != nil {
		return nil, nil, err
	}
	if triggerType == "" {
		triggerType = TriggerManual
	}

	now := s.now()
	run := &Run{
		ID:          uuid.NewString(),
		JobID:       job.ID,
		TriggerType: triggerType,
		Status:      RunStatusRunning,
		StartedAt:   now,
	}

	s.mu.Lock()
	if _, already := s.activeRuns[job.ID]; already {
		s.mu.Unlock()
		return nil, nil, ErrJobAlreadyRunning
	}

	parentCtx := s.bgCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	runCtx, cancelRun := context.WithCancel(parentCtx)
	handle := &activeRunHandle{
		runID:  run.ID,
		cancel: cancelRun,
		done:   make(chan struct{}),
	}
	s.activeRuns[job.ID] = handle
	s.mu.Unlock()

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO sync_runs (
			id, job_id, trigger_type, auth_channel_used, status,
			scanned_files, skipped_files, uploaded_rapid, uploaded_oss,
			conflict_count, naming_blocked_count, failed_count, bytes_uploaded,
			error_message, started_at
		) VALUES (?, ?, ?, '', ?, 0, 0, 0, 0, 0, 0, 0, 0, '', ?)`,
		run.ID, run.JobID, run.TriggerType, run.Status, now.UTC().Format(utcTimestampLayout),
	); err != nil {
		s.mu.Lock()
		delete(s.activeRuns, job.ID)
		s.mu.Unlock()
		cancelRun()
		close(handle.done)
		return nil, nil, fmt.Errorf("create sync run: %w", err)
	}

	limiter := s.ensureRateLimiter(job.ID, job.RateLimitKBps)
	jobCopy := *job
	runCopy := *run

	go func() {
		defer func() {
			cancelRun()
			s.mu.Lock()
			if cur, ok := s.activeRuns[jobCopy.ID]; ok && cur == handle {
				delete(s.activeRuns, jobCopy.ID)
			}
			s.mu.Unlock()
			close(handle.done)
		}()

		_, _ = s.executor.ExecuteRun(runCtx, jobCopy, &runCopy, limiter, func() string {
			switch handle.stopKind.Load() {
			case stopKindPause:
				return RunStatusPaused
			case stopKindCancel:
				return RunStatusCancelled
			default:
				return RunStatusInterrupted
			}
		})
	}()

	return run, handle.done, nil
}

// PauseJob 请求暂停当前运行中的任务（安全保留上传断点）。
func (s *Scheduler) PauseJob(jobID string) error {
	s.mu.Lock()
	h, ok := s.activeRuns[jobID]
	if !ok {
		s.mu.Unlock()
		return ErrJobNotRunning
	}
	h.stopKind.Store(stopKindPause)
	h.cancel()
	s.mu.Unlock()
	return nil
}

// CancelJob 请求取消当前运行中的任务（安全保留上传断点）。
func (s *Scheduler) CancelJob(jobID string) error {
	s.mu.Lock()
	h, ok := s.activeRuns[jobID]
	if !ok {
		s.mu.Unlock()
		return ErrJobNotRunning
	}
	h.stopKind.Store(stopKindCancel)
	h.cancel()
	s.mu.Unlock()
	return nil
}

// ListRuns 分页查询同步执行批次历史。
func (s *Scheduler) ListRuns(ctx context.Context, jobID, status string, page, pageSize int) ([]Run, int64, error) {
	page, pageSize = normalizePaging(page, pageSize, 20, 200)
	var (
		clauses []string
		args    []any
	)
	if strings.TrimSpace(jobID) != "" {
		clauses = append(clauses, "job_id = ?")
		args = append(args, strings.TrimSpace(jobID))
	}
	if strings.TrimSpace(status) != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, strings.TrimSpace(status))
	}
	where := ""
	if len(clauses) > 0 {
		where = "WHERE " + strings.Join(clauses, " AND ")
	}

	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM sync_runs "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	qArgs := append(append([]any{}, args...), pageSize, (page-1)*pageSize)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, job_id, trigger_type, auth_channel_used, status,
		       scanned_files, skipped_files, uploaded_rapid, uploaded_oss,
		       conflict_count, naming_blocked_count, failed_count, bytes_uploaded,
		       error_message, started_at, finished_at
		FROM sync_runs `+where+`
		ORDER BY started_at DESC, id DESC
		LIMIT ? OFFSET ?`, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]Run, 0)
	for rows.Next() {
		r, err := scanRunRow(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, r)
	}
	return items, total, rows.Err()
}

// GetRun 查询单个同步批次详情。
func (s *Scheduler) GetRun(ctx context.Context, id string) (*Run, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, job_id, trigger_type, auth_channel_used, status,
		       scanned_files, skipped_files, uploaded_rapid, uploaded_oss,
		       conflict_count, naming_blocked_count, failed_count, bytes_uploaded,
		       error_message, started_at, finished_at
		FROM sync_runs
		WHERE id = ?`, id)
	r, err := scanRunRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrRunNotFound
		}
		return nil, err
	}
	return &r, nil
}

// ListFiles 分页查询文件索引与传输队列（默认按大文件优先排序）。
func (s *Scheduler) ListFiles(ctx context.Context, jobID, state, search string, page, pageSize int) ([]FileIndexItem, int64, error) {
	page, pageSize = normalizePaging(page, pageSize, 50, 200)
	var (
		clauses []string
		args    []any
	)
	if strings.TrimSpace(jobID) != "" {
		clauses = append(clauses, "job_id = ?")
		args = append(args, strings.TrimSpace(jobID))
	}
	if strings.TrimSpace(state) != "" {
		clauses = append(clauses, "sync_state = ?")
		args = append(args, strings.TrimSpace(state))
	}
	if strings.TrimSpace(search) != "" {
		clauses = append(clauses, "rel_path LIKE ?")
		args = append(args, "%"+strings.TrimSpace(search)+"%")
	}
	where := ""
	if len(clauses) > 0 {
		where = "WHERE " + strings.Join(clauses, " AND ")
	}

	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM local_file_index "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	orderBy := "ORDER BY CASE sync_state WHEN 'uploading' THEN 0 WHEN 'pending' THEN 1 WHEN 'failed' THEN 2 ELSE 3 END ASC, size DESC, rel_path ASC"
	qArgs := append(append([]any{}, args...), pageSize, (page-1)*pageSize)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, job_id, rel_path, size, mtime_ns, pre_sha1, full_sha1, sync_state,
		       remote_file_id, remote_pick_code, conflict_reason, naming_issue, last_error,
		       last_synced_at, updated_at
		FROM local_file_index `+where+` `+orderBy+`
		LIMIT ? OFFSET ?`, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]FileIndexItem, 0)
	for rows.Next() {
		item, err := scanFileIndexRow(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

// ListIssues 分页查询同名冲突与命名异常清单（严格只读，绝不提供覆盖远端能力）。
func (s *Scheduler) ListIssues(ctx context.Context, jobID, issueType string, includeAcknowledged bool, page, pageSize int) ([]IssueItem, int64, error) {
	page, pageSize = normalizePaging(page, pageSize, 50, 200)
	var (
		clauses []string
		args    []any
	)
	if strings.TrimSpace(jobID) != "" {
		clauses = append(clauses, "f.job_id = ?")
		args = append(args, strings.TrimSpace(jobID))
	}

	normType := strings.ToLower(strings.TrimSpace(issueType))
	switch normType {
	case FileStateConflict:
		if includeAcknowledged {
			clauses = append(clauses, "(f.sync_state = 'conflict' OR (f.sync_state = 'acknowledged' AND f.conflict_reason <> ''))")
		} else {
			clauses = append(clauses, "f.sync_state = 'conflict'")
		}
	case FileStateNamingBlocked:
		if includeAcknowledged {
			clauses = append(clauses, "(f.sync_state = 'naming_blocked' OR (f.sync_state = 'acknowledged' AND f.naming_issue <> ''))")
		} else {
			clauses = append(clauses, "f.sync_state = 'naming_blocked'")
		}
	default:
		if includeAcknowledged {
			clauses = append(clauses, "(f.sync_state IN ('conflict', 'naming_blocked') OR (f.sync_state = 'acknowledged' AND (f.conflict_reason <> '' OR f.naming_issue <> '')))")
		} else {
			clauses = append(clauses, "f.sync_state IN ('conflict', 'naming_blocked')")
		}
	}

	where := "WHERE " + strings.Join(clauses, " AND ")
	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM local_file_index f "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	qArgs := append(append([]any{}, args...), pageSize, (page-1)*pageSize)
	rows, err := s.db.QueryContext(ctx, `
		SELECT f.id, f.job_id, j.name, f.rel_path, f.size, f.sync_state,
		       f.conflict_reason, f.naming_issue, f.remote_file_id, f.remote_pick_code, f.updated_at
		FROM local_file_index f
		JOIN sync_jobs j ON j.id = f.job_id `+where+`
		ORDER BY f.updated_at DESC, f.size DESC
		LIMIT ? OFFSET ?`, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]IssueItem, 0)
	for rows.Next() {
		var (
			it                          IssueItem
			conflictReason, namingIssue string
			updatedStr                  string
		)
		if err := rows.Scan(&it.ID, &it.JobID, &it.JobName, &it.RelPath, &it.Size, &it.SyncState,
			&conflictReason, &namingIssue, &it.RemoteFileID, &it.RemotePickCode, &updatedStr); err != nil {
			return nil, 0, err
		}
		if namingIssue != "" && (it.SyncState == FileStateNamingBlocked || conflictReason == "") {
			it.IssueType = FileStateNamingBlocked
			it.Reason, it.Suggestion = SplitFormattedIssue(namingIssue)
		} else {
			it.IssueType = FileStateConflict
			it.Reason = conflictReason
			it.Suggestion = "请人工比对本地与 115 云端同名文件后决定去留；115Deck 绝不会自动覆盖或删除云端已有文件"
		}
		it.UpdatedAt = parseTS(updatedStr)
		items = append(items, it)
	}
	return items, total, rows.Err()
}

// AcknowledgeIssue 仅执行非破坏性的「标记已知晓」状态更新，严禁对本地或 115 云端执行任何覆盖/删除操作。
func (s *Scheduler) AcknowledgeIssue(ctx context.Context, fileIndexID string) (*IssueItem, error) {
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	res, err := s.db.ExecContext(ctx, `
		UPDATE local_file_index
		SET sync_state = ?, updated_at = ?
		WHERE id = ? AND sync_state IN (?, ?, ?)`,
		FileStateAcknowledged, nowStr, fileIndexID, FileStateConflict, FileStateNamingBlocked, FileStateAcknowledged,
	)
	if err != nil {
		return nil, fmt.Errorf("acknowledge issue %s: %w", fileIndexID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrIssueNotFound
	}

	var (
		it                          IssueItem
		conflictReason, namingIssue string
		updatedStr                  string
	)
	if err := s.db.QueryRowContext(ctx, `
		SELECT f.id, f.job_id, j.name, f.rel_path, f.size, f.sync_state,
		       f.conflict_reason, f.naming_issue, f.remote_file_id, f.remote_pick_code, f.updated_at
		FROM local_file_index f
		JOIN sync_jobs j ON j.id = f.job_id
		WHERE f.id = ?`, fileIndexID).Scan(
		&it.ID, &it.JobID, &it.JobName, &it.RelPath, &it.Size, &it.SyncState,
		&conflictReason, &namingIssue, &it.RemoteFileID, &it.RemotePickCode, &updatedStr,
	); err != nil {
		return nil, err
	}
	if namingIssue != "" && conflictReason == "" {
		it.IssueType = FileStateNamingBlocked
		it.Reason, it.Suggestion = SplitFormattedIssue(namingIssue)
	} else {
		it.IssueType = FileStateConflict
		it.Reason = conflictReason
		it.Suggestion = "已标记已知晓，后续若本地文件未修改将保持跳过"
	}
	it.UpdatedAt = parseTS(updatedStr)
	return &it, nil
}

// Summary 返回面向总览页的聚合统计指标（累计秒传率、待处理冲突数与命名异常数等）。
func (s *Scheduler) Summary(ctx context.Context) (*Summary, error) {
	sum := &Summary{}
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sync_jobs`).Scan(&sum.TotalJobs)
	_ = s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(uploaded_rapid), 0),
		       COALESCE(SUM(uploaded_oss), 0),
		       COALESCE(SUM(bytes_uploaded), 0)
		FROM sync_runs`,
	).Scan(&sum.TotalUploadedRapid, &sum.TotalUploadedOSS, &sum.TotalBytesUploaded)

	totalUploaded := sum.TotalUploadedRapid + sum.TotalUploadedOSS
	if totalUploaded > 0 {
		sum.RapidHitRate = float64(sum.TotalUploadedRapid) / float64(totalUploaded)
	}

	_ = s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN sync_state IN ('pending', 'uploading') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN sync_state = 'conflict' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN sync_state = 'naming_blocked' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN sync_state = 'failed' THEN 1 ELSE 0 END), 0)
		FROM local_file_index`,
	).Scan(&sum.PendingFiles, &sum.ConflictCount, &sum.NamingBlockedCount, &sum.FailedCount)

	s.mu.Lock()
	sum.ActiveRuns = int64(len(s.activeRuns))
	s.mu.Unlock()
	return sum, nil
}

// UpdateSmallFileDensityThreshold 透传全局配置中的小文件密度预警阈值至扫描器。
func (s *Scheduler) UpdateSmallFileDensityThreshold(threshold int) {
	if s.executor != nil && s.executor.scanner != nil {
		s.executor.scanner.SetSmallFileDensityThreshold(threshold)
	}
}

func (s *Scheduler) ensureRateLimiter(jobID string, kbps int) *transfer.RateLimiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	rl, ok := s.rateLimiters[jobID]
	if !ok {
		rl = transfer.NewRateLimiter(int64(kbps))
		s.rateLimiters[jobID] = rl
	}
	return rl
}

func (s *Scheduler) registerCronLockedOrLock(jobID, expr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if oldID, exists := s.cronEntries[jobID]; exists {
		s.cronRunner.Remove(oldID)
		delete(s.cronEntries, jobID)
	}
	entryID, err := s.cronRunner.AddFunc(expr, func() {
		_, _ = s.TriggerJob(context.Background(), jobID, TriggerCron)
	})
	if err != nil {
		return err
	}
	s.cronEntries[jobID] = entryID
	return nil
}

func (s *Scheduler) unregisterCron(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if oldID, exists := s.cronEntries[jobID]; exists {
		s.cronRunner.Remove(oldID)
		delete(s.cronEntries, jobID)
	}
}

func (s *Scheduler) ensureAccountExists(ctx context.Context, accountID string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM accounts WHERE id = ?`, accountID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: account %q does not exist", ErrInvalidJob, accountID)
	}
	return err
}

func (s *Scheduler) listJobsRaw(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, name, local_root, remote_cid, remote_path_display,
		       enabled, schedule_cron, concurrency, file_interval_ms, jitter_ms,
		       rate_limit_kbps, min_file_size_bytes, exclude_rules_json, conflict_policy,
		       created_at, updated_at
		FROM sync_jobs
		ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Job
	for rows.Next() {
		j, err := scanJobRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Scheduler) getJobRaw(ctx context.Context, id string) (*Job, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, name, local_root, remote_cid, remote_path_display,
		       enabled, schedule_cron, concurrency, file_interval_ms, jitter_ms,
		       rate_limit_kbps, min_file_size_bytes, exclude_rules_json, conflict_policy,
		       created_at, updated_at
		FROM sync_jobs
		WHERE id = ?`, id)
	j, err := scanJobRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrJobNotFound
		}
		return nil, err
	}
	return &j, nil
}

func (s *Scheduler) buildJobView(ctx context.Context, job Job) (*JobView, error) {
	mountRes := CheckSourceMount(job.LocalRoot)
	view := &JobView{
		Job:                   job,
		SourceMount:           mountRes,
		SourceWritableWarning: mountRes.SourceWritableWarning,
	}

	s.mu.Lock()
	if h, ok := s.activeRuns[job.ID]; ok {
		view.Running = true
		view.ActiveRunID = h.runID
	}
	s.mu.Unlock()

	runs, _, err := s.ListRuns(ctx, job.ID, "", 1, 1)
	if err == nil && len(runs) > 0 {
		latest := runs[0]
		view.LatestRun = &latest
	}

	_ = s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN sync_state IN ('pending', 'uploading') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN sync_state = 'synced' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN sync_state = 'conflict' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN sync_state = 'naming_blocked' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN sync_state = 'failed' THEN 1 ELSE 0 END), 0)
		FROM local_file_index
		WHERE job_id = ?`, job.ID,
	).Scan(&view.PendingCount, &view.SyncedCount, &view.ConflictCount, &view.NamingBlockedCount, &view.FailedCount)

	return view, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanJobRow(sc rowScanner) (Job, error) {
	var (
		j           Job
		enInt       int
		excludeJSON string
		createdStr  string
		updatedStr  string
	)
	if err := sc.Scan(
		&j.ID, &j.AccountID, &j.Name, &j.LocalRoot, &j.RemoteCID, &j.RemotePathDisplay,
		&enInt, &j.ScheduleCron, &j.Concurrency, &j.FileIntervalMS, &j.JitterMS,
		&j.RateLimitKBps, &j.MinFileSizeBytes, &excludeJSON, &j.ConflictPolicy,
		&createdStr, &updatedStr,
	); err != nil {
		return Job{}, err
	}
	j.Enabled = enInt == 1
	if err := json.Unmarshal([]byte(excludeJSON), &j.ExcludeRules); err != nil || j.ExcludeRules == nil {
		j.ExcludeRules = []string{}
	}
	j.CreatedAt = parseTS(createdStr)
	j.UpdatedAt = parseTS(updatedStr)
	return j, nil
}

func scanRunRow(sc rowScanner) (Run, error) {
	var (
		r           Run
		startedStr  string
		finishedStr sql.NullString
	)
	if err := sc.Scan(
		&r.ID, &r.JobID, &r.TriggerType, &r.AuthChannelUsed, &r.Status,
		&r.ScannedFiles, &r.SkippedFiles, &r.UploadedRapid, &r.UploadedOSS,
		&r.ConflictCount, &r.NamingBlockedCount, &r.FailedCount, &r.BytesUploaded,
		&r.ErrorMessage, &startedStr, &finishedStr,
	); err != nil {
		return Run{}, err
	}
	r.StartedAt = parseTS(startedStr)
	if finishedStr.Valid && strings.TrimSpace(finishedStr.String) != "" {
		t := parseTS(finishedStr.String)
		r.FinishedAt = &t
	}
	return r, nil
}

func scanFileIndexRow(sc rowScanner) (FileIndexItem, error) {
	var (
		it            FileIndexItem
		lastSyncedStr sql.NullString
		updatedStr    string
	)
	if err := sc.Scan(
		&it.ID, &it.JobID, &it.RelPath, &it.Size, &it.MtimeNS, &it.PreSHA1, &it.FullSHA1, &it.SyncState,
		&it.RemoteFileID, &it.RemotePickCode, &it.ConflictReason, &it.NamingIssue, &it.LastError,
		&lastSyncedStr, &updatedStr,
	); err != nil {
		return FileIndexItem{}, err
	}
	if lastSyncedStr.Valid && strings.TrimSpace(lastSyncedStr.String) != "" {
		t := parseTS(lastSyncedStr.String)
		it.LastSyncedAt = &t
	}
	it.UpdatedAt = parseTS(updatedStr)
	return it, nil
}

func cleanStringList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func normalizePaging(page, pageSize, defaultSize, maxSize int) (int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = defaultSize
	}
	if pageSize > maxSize {
		pageSize = maxSize
	}
	return page, pageSize
}

func parseTS(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
