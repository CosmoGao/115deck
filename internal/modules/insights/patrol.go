package insights

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/redact"
)

const (
	stopKindNone int32 = iota
	stopKindCancel
	stopKindShutdown
)

type activePatrolHandle struct {
	scheduleID string
	runID      string
	cancel     context.CancelFunc
	stopKind   atomic.Int32
	done       chan struct{}
}

// PatrolService 实现定时盘库巡检计划 CRUD、Cron 热重载、五步巡检流水线编排、
// 脱敏摘要告警联动与服务启动自愈/优雅停机。
type PatrolService struct {
	db         *db.DB
	accounts   snapshot.AccountRuntime
	snapshots  *snapshot.Service
	compares   *compare.Service
	naming     *naming.Service
	storage    *storage.Service
	eventBus   events.Bus
	now        func() time.Time
	checkMount func(localRoot string) syncmod.MountCheckResult

	cronParser cron.Parser
	cronRunner *cron.Cron

	mu            sync.Mutex
	bgCtx         context.Context
	bgCancel      context.CancelFunc
	cronEntries   map[string]cron.EntryID
	activeBySched map[string]*activePatrolHandle
	activeByRunID map[string]*activePatrolHandle
	started       bool
}

// NewPatrolService 创建定时盘库巡检编排服务。
func NewPatrolService(cfg Config) *PatrolService {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	mountFn := cfg.CheckMountFunc
	if mountFn == nil {
		mountFn = syncmod.CheckSourceMount
	}
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	return &PatrolService{
		db:            cfg.DB,
		accounts:      cfg.Accounts,
		snapshots:     cfg.Snapshots,
		compares:      cfg.Compares,
		naming:        cfg.Naming,
		storage:       cfg.Storage,
		eventBus:      cfg.EventBus,
		now:           clock,
		checkMount:    mountFn,
		cronParser:    parser,
		cronRunner:    cron.New(cron.WithParser(parser)),
		cronEntries:   make(map[string]cron.EntryID),
		activeBySched: make(map[string]*activePatrolHandle),
		activeByRunID: make(map[string]*activePatrolHandle),
	}
}

// Start 启动盘库治理模块：串行执行全部子引擎与巡检的启动自愈（标记遗留 running/pending 为 interrupted，
// 完整保留快照断点续扫队列并记录 insights.startup_recovery 审计日志），然后加载启用巡检计划的 Cron 排程。
func (s *PatrolService) Start(ctx context.Context) (*RecoverySummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	recovery := &RecoverySummary{}
	if s.snapshots != nil {
		n, err := s.snapshots.RecoverInterrupted(ctx)
		if err != nil {
			return nil, fmt.Errorf("recover interrupted snapshots: %w", err)
		}
		recovery.RecoveredSnapshots = n
	}
	if s.compares != nil {
		n, err := s.compares.RecoverInterrupted(ctx)
		if err != nil {
			return nil, fmt.Errorf("recover interrupted compares: %w", err)
		}
		recovery.RecoveredCompares = n
	}
	if s.naming != nil {
		n, err := s.naming.RecoverInterrupted(ctx)
		if err != nil {
			return nil, fmt.Errorf("recover interrupted naming audits: %w", err)
		}
		recovery.RecoveredNamingAudits = n
	}
	patrolRecovered, err := s.RecoverInterrupted(ctx)
	if err != nil {
		return nil, err
	}
	recovery.RecoveredPatrolRuns = patrolRecovered

	if s.db != nil && recovery.Total() > 0 {
		nowStr := s.now().UTC().Format(utcTimestampLayout)
		_, _ = s.db.ExecContext(ctx, `
			INSERT INTO audit_events (id, category, severity, event_type, summary, details_json, created_at)
			VALUES (?, 'insights', 'warning', 'insights.startup_recovery', ?, ?, ?)`,
			uuid.NewString(),
			fmt.Sprintf("盘库治理启动自愈：标记中断快照 %d 个（已保留断点队列）、比对 %d 个、命名体检 %d 个、定时巡检 %d 个",
				recovery.RecoveredSnapshots, recovery.RecoveredCompares, recovery.RecoveredNamingAudits, recovery.RecoveredPatrolRuns),
			mustJSON(recovery),
			nowStr,
		)
	}

	// bgCtx 与 Start 入参解耦，统一由 Stop 在收敛快照/比对/命名子引擎后取消，
	// 避免 main.go 先 cancelApp() 断开 SSE 时抢先取消正在落库的巡检流水线。
	s.mu.Lock()
	if !s.started || s.bgCtx == nil {
		if s.bgCancel != nil {
			s.bgCancel()
		}
		bgCtx, bgCancel := context.WithCancel(context.Background())
		s.bgCtx = bgCtx
		s.bgCancel = bgCancel
		s.started = true
	}
	s.mu.Unlock()

	if s.db != nil {
		schedules, err := s.listSchedulesRaw(ctx, "")
		if err != nil {
			return recovery, fmt.Errorf("load patrol schedules for cron: %w", err)
		}
		for _, sched := range schedules {
			if sched.Enabled && strings.TrimSpace(sched.ScheduleCron) != "" {
				_ = s.registerCron(sched.ID, sched.ScheduleCron)
			}
		}
	}
	s.cronRunner.Start()
	return recovery, nil
}

// Stop 优雅停机：停止 Cron 调度、先让快照与子引擎以 shutdown 语义保留断点队列退出，
// 再取消并等待全部巡检协程收敛退出。
func (s *PatrolService) Stop(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	// 先标记停止调度并等待正在执行的 Cron 回调返回（避免新巡检在停机收尾期间漏网启动）。
	s.mu.Lock()
	s.started = false
	cancelBg := s.bgCancel
	s.mu.Unlock()

	cronDoneCtx := s.cronRunner.Stop()
	select {
	case <-cronDoneCtx.Done():
	case <-ctx.Done():
	}

	// 先标记全部活跃巡检进入停机态，但不立即 cancel runCtx，
	// 以便下方 s.snapshots.Stop / s.compares.Stop 将进行中的快照/比对准确落库为 interrupted 并完整保留断点队列。
	s.mu.Lock()
	handles := make([]*activePatrolHandle, 0, len(s.activeByRunID))
	for _, h := range s.activeByRunID {
		h.stopKind.CompareAndSwap(stopKindNone, stopKindShutdown)
		handles = append(handles, h)
	}
	s.mu.Unlock()

	if s.snapshots != nil {
		s.snapshots.Stop(ctx)
	}
	if s.compares != nil {
		s.compares.Stop(ctx)
	}
	if s.naming != nil {
		s.naming.Stop(ctx)
	}

	for _, h := range handles {
		h.cancel()
	}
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
}

// RecoverInterrupted 将 patrol_runs 表中遗留的 running/pending 记录标记为 interrupted。
func (s *PatrolService) RecoverInterrupted(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return 0, nil
	}
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	res, err := s.db.ExecContext(ctx, `
		UPDATE patrol_runs
		SET status = ?,
		    error_message = CASE WHEN error_message = '' THEN 'interrupted by service restart' ELSE error_message END,
		    finished_at = COALESCE(finished_at, ?),
		    updated_at = ?
		WHERE status IN (?, ?)`,
		PatrolStatusInterrupted, nowStr, nowStr, PatrolStatusRunning, PatrolStatusPending,
	)
	if err != nil {
		return 0, fmt.Errorf("recover interrupted patrol_runs: %w", err)
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

// CreatePatrol 创建定时盘库巡检计划并热注册内存 Cron 排程。
func (s *PatrolService) CreatePatrol(ctx context.Context, in CreatePatrolInput) (*PatrolScheduleView, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidPatrol)
	}

	accountID := strings.TrimSpace(in.AccountID)
	if accountID == "" {
		return nil, fmt.Errorf("%w: account_id is required", ErrInvalidPatrol)
	}
	if err := s.ensureAccountExists(ctx, accountID); err != nil {
		return nil, err
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, fmt.Errorf("%w: name is required", ErrInvalidPatrol)
	}

	cronExpr := strings.TrimSpace(in.ScheduleCron)
	if cronExpr == "" {
		return nil, fmt.Errorf("%w: schedule_cron is required", ErrInvalidPatrol)
	}
	if _, err := s.cronParser.Parse(cronExpr); err != nil {
		return nil, fmt.Errorf("%w: invalid schedule_cron %q: %v", ErrInvalidPatrol, cronExpr, err)
	}

	rootCID := strings.TrimSpace(in.RootCID)
	if rootCID == "" {
		rootCID = "0"
	}
	rootDisplay := strings.TrimSpace(in.RootPathDisplay)
	if rootDisplay == "" {
		rootDisplay = "/"
	}

	snapshotMode := strings.TrimSpace(in.SnapshotMode)
	if snapshotMode == "" {
		snapshotMode = snapshot.ModeAuto
	}
	if !isValidSnapshotMode(snapshotMode) {
		return nil, fmt.Errorf("%w: unsupported snapshot_mode %q", ErrInvalidPatrol, snapshotMode)
	}

	syncJobID := strings.TrimSpace(in.SyncJobID)
	if syncJobID != "" {
		if err := s.validateSyncJobForAccount(ctx, syncJobID, accountID); err != nil {
			return nil, err
		}
	}

	localRoot := strings.TrimSpace(in.LocalRoot)
	excludeRules := cleanStringList(in.ExcludeRules)
	if _, err := syncmod.NewExcludeMatcher(excludeRules); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPatrol, err)
	}
	excludeJSON, _ := json.Marshal(excludeRules)

	enabled := boolDefault(in.Enabled, true)
	runCompare := boolDefault(in.RunCompare, true)
	runNaming := boolDefault(in.RunNamingAudit, true)
	runStorage := boolDefault(in.RunStorageInsights, true)
	notifyOnComplete := boolDefault(in.NotifyOnComplete, true)
	notifyOnlyOnIssues := boolDefault(in.NotifyOnlyOnIssues, false)

	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)
	id := uuid.NewString()

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO patrol_schedules (
			id, account_id, name, enabled, schedule_cron, root_cid, root_path_display,
			snapshot_mode, sync_job_id, local_root, exclude_rules_json,
			run_compare, run_naming_audit, run_storage_insights,
			notify_on_complete, notify_only_on_issues, last_run_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`,
		id, accountID, name, boolToInt(enabled), cronExpr, rootCID, rootDisplay,
		snapshotMode, nullableStr(syncJobID), localRoot, string(excludeJSON),
		boolToInt(runCompare), boolToInt(runNaming), boolToInt(runStorage),
		boolToInt(notifyOnComplete), boolToInt(notifyOnlyOnIssues), nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("insert patrol_schedule: %w", err)
	}

	if enabled {
		_ = s.registerCron(id, cronExpr)
	}
	return s.GetPatrol(ctx, id)
}

// UpdatePatrol 更新定时盘库巡检计划并即时热重载内存 Cron 排程。
func (s *PatrolService) UpdatePatrol(ctx context.Context, id string, in UpdatePatrolInput) (*PatrolScheduleView, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sched, err := s.getScheduleRaw(ctx, id)
	if err != nil {
		return nil, err
	}

	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: name must not be empty", ErrInvalidPatrol)
		}
		sched.Name = trimmed
	}
	if in.Enabled != nil {
		sched.Enabled = *in.Enabled
	}
	if in.ScheduleCron != nil {
		expr := strings.TrimSpace(*in.ScheduleCron)
		if expr == "" {
			return nil, fmt.Errorf("%w: schedule_cron must not be empty", ErrInvalidPatrol)
		}
		if _, err := s.cronParser.Parse(expr); err != nil {
			return nil, fmt.Errorf("%w: invalid schedule_cron %q: %v", ErrInvalidPatrol, expr, err)
		}
		sched.ScheduleCron = expr
	}
	if in.RootCID != nil {
		cid := strings.TrimSpace(*in.RootCID)
		if cid == "" {
			cid = "0"
		}
		sched.RootCID = cid
	}
	if in.RootPathDisplay != nil {
		disp := strings.TrimSpace(*in.RootPathDisplay)
		if disp == "" {
			disp = "/"
		}
		sched.RootPathDisplay = disp
	}
	if in.SnapshotMode != nil {
		mode := strings.TrimSpace(*in.SnapshotMode)
		if !isValidSnapshotMode(mode) {
			return nil, fmt.Errorf("%w: unsupported snapshot_mode %q", ErrInvalidPatrol, mode)
		}
		sched.SnapshotMode = mode
	}
	if in.SyncJobID != nil {
		jobID := strings.TrimSpace(*in.SyncJobID)
		if jobID != "" {
			if err := s.validateSyncJobForAccount(ctx, jobID, sched.AccountID); err != nil {
				return nil, err
			}
		}
		sched.SyncJobID = jobID
	}
	if in.LocalRoot != nil {
		sched.LocalRoot = strings.TrimSpace(*in.LocalRoot)
	}
	if in.ExcludeRules != nil {
		cleaned := cleanStringList(*in.ExcludeRules)
		if _, err := syncmod.NewExcludeMatcher(cleaned); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidPatrol, err)
		}
		sched.ExcludeRules = cleaned
	}
	if in.RunCompare != nil {
		sched.RunCompare = *in.RunCompare
	}
	if in.RunNamingAudit != nil {
		sched.RunNamingAudit = *in.RunNamingAudit
	}
	if in.RunStorageInsights != nil {
		sched.RunStorageInsights = *in.RunStorageInsights
	}
	if in.NotifyOnComplete != nil {
		sched.NotifyOnComplete = *in.NotifyOnComplete
	}
	if in.NotifyOnlyOnIssues != nil {
		sched.NotifyOnlyOnIssues = *in.NotifyOnlyOnIssues
	}

	excludeJSON, _ := json.Marshal(sched.ExcludeRules)
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	if _, err := s.db.ExecContext(ctx, `
		UPDATE patrol_schedules
		SET name = ?, enabled = ?, schedule_cron = ?, root_cid = ?, root_path_display = ?,
		    snapshot_mode = ?, sync_job_id = ?, local_root = ?, exclude_rules_json = ?,
		    run_compare = ?, run_naming_audit = ?, run_storage_insights = ?,
		    notify_on_complete = ?, notify_only_on_issues = ?, updated_at = ?
		WHERE id = ?`,
		sched.Name, boolToInt(sched.Enabled), sched.ScheduleCron, sched.RootCID, sched.RootPathDisplay,
		sched.SnapshotMode, nullableStr(sched.SyncJobID), sched.LocalRoot, string(excludeJSON),
		boolToInt(sched.RunCompare), boolToInt(sched.RunNamingAudit), boolToInt(sched.RunStorageInsights),
		boolToInt(sched.NotifyOnComplete), boolToInt(sched.NotifyOnlyOnIssues), nowStr, sched.ID,
	); err != nil {
		return nil, fmt.Errorf("update patrol_schedule %s: %w", sched.ID, err)
	}

	if sched.Enabled && strings.TrimSpace(sched.ScheduleCron) != "" {
		_ = s.registerCron(sched.ID, sched.ScheduleCron)
	} else {
		s.unregisterCron(sched.ID)
	}

	return s.GetPatrol(ctx, sched.ID)
}

// DeletePatrol 注销 Cron、取消进行中的巡检批次并删除巡检计划。
func (s *PatrolService) DeletePatrol(ctx context.Context, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return ErrPatrolNotFound
	}

	s.unregisterCron(trimmed)

	s.mu.Lock()
	h, running := s.activeBySched[trimmed]
	if running {
		h.stopKind.Store(stopKindCancel)
		h.cancel()
	}
	s.mu.Unlock()

	if running {
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
		}
	}

	res, err := s.db.ExecContext(ctx, `DELETE FROM patrol_schedules WHERE id = ?`, trimmed)
	if err != nil {
		return fmt.Errorf("delete patrol_schedule %s: %w", trimmed, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrPatrolNotFound
	}
	return nil
}

// GetPatrol 返回单个定时盘库巡检计划完整视图（含只读源盘挂载状态）。
func (s *PatrolService) GetPatrol(ctx context.Context, id string) (*PatrolScheduleView, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sched, err := s.getScheduleRaw(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.buildScheduleView(ctx, *sched), nil
}

// ListPatrols 返回定时盘库巡检计划列表（支持按 account_id 过滤）。
func (s *PatrolService) ListPatrols(ctx context.Context, filter ListPatrolsFilter) ([]PatrolScheduleView, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	schedules, err := s.listSchedulesRaw(ctx, filter.AccountID)
	if err != nil {
		return nil, err
	}
	out := make([]PatrolScheduleView, 0, len(schedules))
	for _, sched := range schedules {
		out = append(out, *s.buildScheduleView(ctx, sched))
	}
	return out, nil
}

// TriggerPatrol 异步触发指定巡检计划执行一次五步巡检流水线（同计划仅允许 1 个活跃批次，冲突返回 ErrPatrolAlreadyRunning）。
func (s *PatrolService) TriggerPatrol(ctx context.Context, scheduleID, triggerType string) (*PatrolRun, error) {
	run, _, err := s.startPatrolRun(ctx, scheduleID, triggerType)
	return run, err
}

// WaitPatrol 等待指定巡检执行批次后台协程收敛退出，返回最新持久态 PatrolRun。
func (s *PatrolService) WaitPatrol(ctx context.Context, runID string) (*PatrolRun, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	h := s.activeByRunID[strings.TrimSpace(runID)]
	s.mu.Unlock()
	if h != nil {
		select {
		case <-h.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.GetPatrolRun(ctx, runID)
}

// RunPatrolSync 同步阻塞执行一次定时巡检流水线并返回终态记录（便于单测与确定性验证）。
func (s *PatrolService) RunPatrolSync(ctx context.Context, scheduleID, triggerType string) (*PatrolRun, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	run, done, err := s.startPatrolRun(ctx, scheduleID, triggerType)
	if err != nil {
		return nil, err
	}
	select {
	case <-done:
		return s.GetPatrolRun(context.Background(), run.ID)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *PatrolService) startPatrolRun(ctx context.Context, scheduleID, triggerType string) (*PatrolRun, <-chan struct{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sched, err := s.getScheduleRaw(ctx, scheduleID)
	if err != nil {
		return nil, nil, err
	}

	trig := strings.TrimSpace(triggerType)
	switch trig {
	case TriggerManual, TriggerCron, TriggerRecovery:
	default:
		trig = TriggerManual
	}

	now := s.now().UTC()
	nowStr := now.Format(utcTimestampLayout)
	runID := uuid.NewString()

	s.mu.Lock()
	if _, already := s.activeBySched[sched.ID]; already {
		s.mu.Unlock()
		return nil, nil, ErrPatrolAlreadyRunning
	}
	parentCtx := s.bgCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	runCtx, cancelRun := context.WithCancel(parentCtx)
	handle := &activePatrolHandle{
		scheduleID: sched.ID,
		runID:      runID,
		cancel:     cancelRun,
		done:       make(chan struct{}),
	}
	s.activeBySched[sched.ID] = handle
	s.activeByRunID[runID] = handle
	s.mu.Unlock()

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO patrol_runs (
			id, schedule_id, account_id, trigger_type, status,
			snapshot_id, compare_run_id, naming_run_id,
			total_files, total_bytes, reclaimable_bytes, duplicate_groups,
			local_only_count, conflict_count, naming_issue_count,
			summary_json, error_message, started_at, finished_at, updated_at
		) VALUES (?, ?, ?, ?, ?, NULL, NULL, NULL, 0, 0, 0, 0, 0, 0, 0, '{}', '', ?, NULL, ?)`,
		runID, sched.ID, sched.AccountID, trig, PatrolStatusRunning, nowStr, nowStr,
	); err != nil {
		s.releasePatrolHandle(handle)
		cancelRun()
		close(handle.done)
		return nil, nil, fmt.Errorf("insert patrol_run: %w", err)
	}

	_, _ = s.db.ExecContext(ctx, `
		UPDATE patrol_schedules SET last_run_at = ?, updated_at = ? WHERE id = ?`,
		nowStr, nowStr, sched.ID,
	)

	initial := &PatrolRun{
		ID:           runID,
		ScheduleID:   sched.ID,
		ScheduleName: sched.Name,
		AccountID:    sched.AccountID,
		TriggerType:  trig,
		Status:       PatrolStatusRunning,
		StartedAt:    now,
		UpdatedAt:    now,
		Running:      true,
	}

	schedCopy := *sched
	runCopy := *initial
	s.emitPatrolUpdated(schedCopy, runCopy, nil)

	go s.executePatrol(runCtx, handle, schedCopy, runCopy)
	return initial, handle.done, nil
}

func (s *PatrolService) executePatrol(
	runCtx context.Context,
	handle *activePatrolHandle,
	sched PatrolSchedule,
	run PatrolRun,
) {
	defer func() {
		s.releasePatrolHandle(handle)
		handle.cancel()
		close(handle.done)
	}()

	sensitiveRoots := s.collectPatrolSensitiveRoots(context.Background(), sched)
	summary := &PatrolSummary{}

	finalize := func(status, errMsg string, notifyFailed bool) {
		now := s.now().UTC()
		nowStr := now.Format(utcTimestampLayout)
		cleanErr := sanitizeText(errMsg, sensitiveRoots)

		summary.TotalFiles = run.TotalFiles
		summary.TotalBytes = run.TotalBytes
		summary.DuplicateGroups = run.DuplicateGroups
		summary.ReclaimableBytes = run.ReclaimableBytes
		summary.LocalOnlyCount = run.LocalOnlyCount
		summary.ConflictCount = run.ConflictCount
		summary.NamingIssueCount = run.NamingIssueCount
		summary.HasIssues = (run.ConflictCount + run.NamingIssueCount + run.LocalOnlyCount + run.DuplicateGroups) > 0

		run.Status = status
		run.ErrorMessage = cleanErr
		run.Summary = summary
		run.FinishedAt = &now
		run.UpdatedAt = now
		run.Running = false

		summaryJSON := mustJSON(summary)
		_, _ = s.db.ExecContext(context.Background(), `
			UPDATE patrol_runs
			SET status = ?, snapshot_id = ?, compare_run_id = ?, naming_run_id = ?,
			    total_files = ?, total_bytes = ?, reclaimable_bytes = ?, duplicate_groups = ?,
			    local_only_count = ?, conflict_count = ?, naming_issue_count = ?,
			    summary_json = ?, error_message = ?, finished_at = ?, updated_at = ?
			WHERE id = ?`,
			run.Status, nullableStr(run.SnapshotID), nullableStr(run.CompareRunID), nullableStr(run.NamingRunID),
			run.TotalFiles, run.TotalBytes, run.ReclaimableBytes, run.DuplicateGroups,
			run.LocalOnlyCount, run.ConflictCount, run.NamingIssueCount,
			summaryJSON, run.ErrorMessage, nowStr, nowStr, run.ID,
		)
		_, _ = s.db.ExecContext(context.Background(), `
			UPDATE patrol_schedules SET last_run_at = ?, updated_at = ? WHERE id = ?`,
			nowStr, nowStr, sched.ID,
		)

		s.emitPatrolUpdated(sched, run, sensitiveRoots)

		if !sched.NotifyOnComplete {
			return
		}
		if notifyFailed {
			s.emitPatrolNotification(notify.BusEventInsightsPatrolFailed, sched, run, sensitiveRoots)
			return
		}
		if status == PatrolStatusCompleted {
			if !sched.NotifyOnlyOnIssues || summary.HasIssues {
				s.emitPatrolNotification(notify.BusEventInsightsPatrolCompleted, sched, run, sensitiveRoots)
			}
		}
	}

	stopStatus := func() (string, string) {
		switch handle.stopKind.Load() {
		case stopKindCancel:
			return PatrolStatusCancelled, "cancelled"
		default:
			return PatrolStatusInterrupted, "interrupted by service shutdown"
		}
	}

	if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
		st, msg := stopStatus()
		finalize(st, msg, false)
		return
	}

	// 步骤 1：云端元数据快照刷新（严格经由 snapshot.Service 与 internal/risk 守卫）。
	// 先 Start 并立即落库 snapshot_id，确保运行中与停机中断态均完整保留巡检与快照的关联。
	if s.snapshots == nil {
		finalize(PatrolStatusFailed, "snapshot service is not configured", true)
		return
	}
	startedSnap, err := s.snapshots.Start(runCtx, snapshot.StartInput{
		AccountID:       sched.AccountID,
		RootCID:         sched.RootCID,
		RootPathDisplay: sched.RootPathDisplay,
		Mode:            sched.SnapshotMode,
	})
	if err != nil {
		if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
			st, msg := stopStatus()
			finalize(st, msg, false)
			return
		}
		finalize(PatrolStatusFailed, err.Error(), true)
		return
	}
	run.SnapshotID = startedSnap.ID
	s.persistPatrolProgress(&run)
	s.emitPatrolUpdated(sched, run, sensitiveRoots)

	snap, waitErr := s.snapshots.Wait(runCtx, startedSnap.ID)
	if waitErr != nil {
		if handle.stopKind.Load() == stopKindCancel {
			_, _ = s.snapshots.Cancel(context.Background(), startedSnap.ID)
		}
		if latest, gErr := s.snapshots.Get(context.Background(), startedSnap.ID); gErr == nil && latest != nil {
			snap = latest
		} else if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
			st, msg := stopStatus()
			finalize(st, msg, false)
			return
		} else {
			finalize(PatrolStatusFailed, waitErr.Error(), true)
			return
		}
	}
	if snap != nil {
		run.SnapshotID = snap.ID
		run.TotalFiles = snap.FilesScanned
		run.TotalBytes = snap.TotalBytes
		summary.SnapshotStatus = snap.Status
		summary.SnapshotStrategy = snap.StrategyUsed
		summary.SnapshotChannel = snap.ChannelUsed
		s.persistPatrolProgress(&run)
		s.emitPatrolUpdated(sched, run, sensitiveRoots)

		switch snap.Status {
		case snapshot.StatusCompleted:
			// 继续后续离线分析步骤。
		case snapshot.StatusPausedRisk:
			finalize(PatrolStatusPausedRisk, nonEmpty(snap.ErrorMessage, "snapshot paused due to risk circuit"), true)
			return
		case snapshot.StatusInterrupted:
			finalize(PatrolStatusInterrupted, nonEmpty(snap.ErrorMessage, "interrupted by service shutdown"), false)
			return
		case snapshot.StatusCancelled:
			finalize(PatrolStatusCancelled, nonEmpty(snap.ErrorMessage, "cancelled"), false)
			return
		default:
			if handle.stopKind.Load() != stopKindNone {
				st, msg := stopStatus()
				finalize(st, msg, false)
				return
			}
			finalize(PatrolStatusFailed, nonEmpty(snap.ErrorMessage, "snapshot failed"), true)
			return
		}
	}

	if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
		st, msg := stopStatus()
		finalize(st, msg, false)
		return
	}

	effectiveLocalRoot := s.resolveEffectiveLocalRoot(context.Background(), sched)
	hasLocalSource := effectiveLocalRoot != ""

	var excludeArg []string
	if len(sched.ExcludeRules) > 0 {
		excludeArg = append([]string(nil), sched.ExcludeRules...)
	}

	// 步骤 2：可选本地 vs 云端零流量离线比对（仅在启用且存在有效本地源时执行）。
	// 同样采用 Start + 立即落库 compare_run_id + Wait，确保停机中断时保留比对批次关联且绝不误调用 Cancel。
	if sched.RunCompare && hasLocalSource && s.compares != nil {
		startedCmp, cmpErr := s.compares.Start(runCtx, compare.StartInput{
			AccountID:         sched.AccountID,
			SnapshotID:        run.SnapshotID,
			SyncJobID:         sched.SyncJobID,
			LocalRoot:         sched.LocalRoot,
			RemoteCID:         sched.RootCID,
			RemotePathDisplay: sched.RootPathDisplay,
			ExcludeRules:      excludeArg,
		})
		if cmpErr != nil {
			if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
				st, msg := stopStatus()
				finalize(st, msg, false)
				return
			}
			finalize(PatrolStatusFailed, cmpErr.Error(), true)
			return
		}
		run.CompareRunID = startedCmp.ID
		s.persistPatrolProgress(&run)
		s.emitPatrolUpdated(sched, run, sensitiveRoots)

		cmpRun, waitErr := s.compares.Wait(runCtx, startedCmp.ID)
		if waitErr != nil {
			if handle.stopKind.Load() == stopKindCancel {
				_, _ = s.compares.Cancel(context.Background(), startedCmp.ID)
			}
			if latest, gErr := s.compares.GetRun(context.Background(), startedCmp.ID); gErr == nil && latest != nil {
				cmpRun = latest
			} else if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
				st, msg := stopStatus()
				finalize(st, msg, false)
				return
			} else {
				finalize(PatrolStatusFailed, waitErr.Error(), true)
				return
			}
		}
		if cmpRun != nil {
			run.CompareRunID = cmpRun.ID
			run.LocalOnlyCount = cmpRun.LocalOnlyCount
			run.ConflictCount = cmpRun.ConflictSHA1Count
			summary.CompareExecuted = true
			s.persistPatrolProgress(&run)
			s.emitPatrolUpdated(sched, run, sensitiveRoots)

			switch cmpRun.Status {
			case compare.StatusCompleted:
			case compare.StatusInterrupted:
				finalize(PatrolStatusInterrupted, nonEmpty(cmpRun.ErrorMessage, "interrupted by service shutdown"), false)
				return
			case compare.StatusCancelled:
				finalize(PatrolStatusCancelled, nonEmpty(cmpRun.ErrorMessage, "cancelled"), false)
				return
			default:
				if handle.stopKind.Load() != stopKindNone {
					st, msg := stopStatus()
					finalize(st, msg, false)
					return
				}
				finalize(PatrolStatusFailed, nonEmpty(cmpRun.ErrorMessage, "compare run failed"), true)
				return
			}
		}
	}

	if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
		st, msg := stopStatus()
		finalize(st, msg, false)
		return
	}

	// 步骤 3：可选 115 命名兼容性深度体检（优先本地 :ro 源目录，否则云端快照只读扫描）。
	if sched.RunNamingAudit && s.naming != nil {
		namingInput := naming.StartAuditInput{
			AccountID:         sched.AccountID,
			SnapshotID:        run.SnapshotID,
			RemoteCID:         sched.RootCID,
			RemotePathDisplay: sched.RootPathDisplay,
			ExcludeRules:      excludeArg,
		}
		if hasLocalSource {
			namingInput.SourceType = naming.SourceTypeLocal
			namingInput.SyncJobID = sched.SyncJobID
			namingInput.LocalRoot = sched.LocalRoot
		} else {
			namingInput.SourceType = naming.SourceTypeRemoteSnapshot
		}
		summary.NamingSourceType = namingInput.SourceType

		namingRun, namingErr := s.naming.RunAuditSync(runCtx, namingInput)
		if namingErr != nil {
			if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
				st, msg := stopStatus()
				finalize(st, msg, false)
				return
			}
			finalize(PatrolStatusFailed, namingErr.Error(), true)
			return
		}
		if namingRun != nil {
			run.NamingRunID = namingRun.ID
			run.NamingIssueCount = namingRun.IssueCount
			summary.NamingExecuted = true
			s.persistPatrolProgress(&run)
			s.emitPatrolUpdated(sched, run, sensitiveRoots)

			switch namingRun.Status {
			case naming.StatusCompleted:
			case naming.StatusInterrupted:
				finalize(PatrolStatusInterrupted, nonEmpty(namingRun.ErrorMessage, "interrupted by service shutdown"), false)
				return
			case naming.StatusCancelled:
				finalize(PatrolStatusCancelled, nonEmpty(namingRun.ErrorMessage, "cancelled"), false)
				return
			default:
				finalize(PatrolStatusFailed, nonEmpty(namingRun.ErrorMessage, "naming audit failed"), true)
				return
			}
		}
	}

	if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
		st, msg := stopStatus()
		finalize(st, msg, false)
		return
	}

	// 步骤 4：可选离线空间与 SHA-1 查重汇总（零网络请求、云端只读）。
	if sched.RunStorageInsights && s.storage != nil {
		ov, ovErr := s.storage.Overview(runCtx, storage.OverviewQuery{
			AccountID: sched.AccountID,
			RootCID:   sched.RootCID,
		})
		if ovErr != nil {
			if runCtx.Err() != nil || handle.stopKind.Load() != stopKindNone {
				st, msg := stopStatus()
				finalize(st, msg, false)
				return
			}
			finalize(PatrolStatusFailed, ovErr.Error(), true)
			return
		}
		if ov != nil {
			run.DuplicateGroups = ov.DuplicateGroups
			run.ReclaimableBytes = ov.ReclaimableBytes
			if ov.TotalFiles > 0 || run.TotalFiles == 0 {
				run.TotalFiles = ov.TotalFiles
				run.TotalBytes = ov.TotalBytes
			}
			summary.StorageExecuted = true
		}
	}

	// 步骤 5：持久化汇总结果、推送 SSE 状态变更并按需发送严格脱敏巡检摘要通知。
	finalize(PatrolStatusCompleted, "", false)
}

// GetPatrolRun 按 ID 查询单条定时巡检执行记录。
func (s *PatrolService) GetPatrolRun(ctx context.Context, runID string) (*PatrolRun, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return nil, ErrPatrolRunNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT r.id, r.schedule_id, COALESCE(p.name, ''), r.account_id, r.trigger_type, r.status,
		       r.snapshot_id, r.compare_run_id, r.naming_run_id,
		       r.total_files, r.total_bytes, r.reclaimable_bytes, r.duplicate_groups,
		       r.local_only_count, r.conflict_count, r.naming_issue_count,
		       r.summary_json, r.error_message, r.started_at, r.finished_at, r.updated_at
		FROM patrol_runs r
		LEFT JOIN patrol_schedules p ON p.id = r.schedule_id
		WHERE r.id = ?`, id)
	run, err := scanPatrolRunRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrPatrolRunNotFound
		}
		return nil, fmt.Errorf("get patrol run %s: %w", id, err)
	}
	s.decoratePatrolRun(&run)
	return &run, nil
}

// ListPatrolRuns 按条件分页查询定时盘库巡检历史记录（按 started_at DESC 排序）。
func (s *PatrolService) ListPatrolRuns(ctx context.Context, filter ListPatrolRunsFilter) (*PatrolRunsPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	page := filter.Page
	if page <= 0 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}

	var (
		clauses []string
		args    []any
	)
	if sid := strings.TrimSpace(filter.ScheduleID); sid != "" {
		clauses = append(clauses, "r.schedule_id = ?")
		args = append(args, sid)
	}
	if acc := strings.TrimSpace(filter.AccountID); acc != "" {
		clauses = append(clauses, "r.account_id = ?")
		args = append(args, acc)
	}
	if st := strings.TrimSpace(filter.Status); st != "" {
		clauses = append(clauses, "r.status = ?")
		args = append(args, st)
	}

	where := ""
	if len(clauses) > 0 {
		where = "WHERE " + strings.Join(clauses, " AND ")
	}

	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM patrol_runs r "+where, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count patrol_runs: %w", err)
	}

	offset := (page - 1) * pageSize
	qArgs := append(append([]any(nil), args...), pageSize, offset)
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, r.schedule_id, COALESCE(p.name, ''), r.account_id, r.trigger_type, r.status,
		       r.snapshot_id, r.compare_run_id, r.naming_run_id,
		       r.total_files, r.total_bytes, r.reclaimable_bytes, r.duplicate_groups,
		       r.local_only_count, r.conflict_count, r.naming_issue_count,
		       r.summary_json, r.error_message, r.started_at, r.finished_at, r.updated_at
		FROM patrol_runs r
		LEFT JOIN patrol_schedules p ON p.id = r.schedule_id `+where+`
		ORDER BY r.started_at DESC, r.id DESC
		LIMIT ? OFFSET ?`, qArgs...)
	if err != nil {
		return nil, fmt.Errorf("list patrol_runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]PatrolRun, 0)
	for rows.Next() {
		run, scanErr := scanPatrolRunRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		s.decoratePatrolRun(&run)
		items = append(items, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &PatrolRunsPage{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}, nil
}

// Summary 汇总盘库与空间洞察总览指标（accountID 为空时聚合全账号，非空时按单账号过滤）。
func (s *PatrolService) Summary(ctx context.Context, accountID string) (*Summary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	acc := strings.TrimSpace(accountID)
	sum := &Summary{AccountID: acc}
	if s.db == nil {
		return sum, nil
	}

	// 1. 活跃任务与巡检计划计数。
	if acc != "" {
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tree_snapshots WHERE account_id = ? AND status IN ('pending','running')`, acc).Scan(&sum.ActiveSnapshots)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM compare_runs WHERE account_id = ? AND status IN ('pending','running')`, acc).Scan(&sum.ActiveCompares)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM naming_audit_runs WHERE account_id = ? AND status IN ('pending','running')`, acc).Scan(&sum.ActiveNamingAudits)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM patrol_runs WHERE account_id = ? AND status IN ('pending','running')`, acc).Scan(&sum.ActivePatrolRuns)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN enabled = 1 THEN 1 ELSE 0 END), 0) FROM patrol_schedules WHERE account_id = ?`, acc).Scan(&sum.PatrolSchedulesTotal, &sum.PatrolSchedulesEnabled)
	} else {
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tree_snapshots WHERE status IN ('pending','running')`).Scan(&sum.ActiveSnapshots)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM compare_runs WHERE status IN ('pending','running')`).Scan(&sum.ActiveCompares)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM naming_audit_runs WHERE status IN ('pending','running')`).Scan(&sum.ActiveNamingAudits)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM patrol_runs WHERE status IN ('pending','running')`).Scan(&sum.ActivePatrolRuns)
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN enabled = 1 THEN 1 ELSE 0 END), 0) FROM patrol_schedules`).Scan(&sum.PatrolSchedulesTotal, &sum.PatrolSchedulesEnabled)
	}

	// 2. 最近已完成快照（若暂无已完成快照，则回落展示最近一次快照状态）。
	{
		var (
			snapID, snapStatus string
			finishedStr        sql.NullString
			startedStr         string
			err                error
		)
		if acc != "" {
			err = s.db.QueryRowContext(ctx, `
				SELECT id, status, finished_at, started_at
				FROM tree_snapshots
				WHERE account_id = ? AND status = 'completed'
				ORDER BY finished_at DESC, started_at DESC
				LIMIT 1`, acc).Scan(&snapID, &snapStatus, &finishedStr, &startedStr)
			if errors.Is(err, sql.ErrNoRows) {
				err = s.db.QueryRowContext(ctx, `
					SELECT id, status, finished_at, started_at
					FROM tree_snapshots
					WHERE account_id = ?
					ORDER BY started_at DESC
					LIMIT 1`, acc).Scan(&snapID, &snapStatus, &finishedStr, &startedStr)
			}
		} else {
			err = s.db.QueryRowContext(ctx, `
				SELECT id, status, finished_at, started_at
				FROM tree_snapshots
				WHERE status = 'completed'
				ORDER BY finished_at DESC, started_at DESC
				LIMIT 1`).Scan(&snapID, &snapStatus, &finishedStr, &startedStr)
			if errors.Is(err, sql.ErrNoRows) {
				err = s.db.QueryRowContext(ctx, `
					SELECT id, status, finished_at, started_at
					FROM tree_snapshots
					ORDER BY started_at DESC
					LIMIT 1`).Scan(&snapID, &snapStatus, &finishedStr, &startedStr)
			}
		}
		if err == nil {
			sum.LatestSnapshotID = snapID
			sum.LatestSnapshotStatus = snapStatus
			if finishedStr.Valid && strings.TrimSpace(finishedStr.String) != "" {
				t := parseTS(finishedStr.String)
				if !t.IsZero() {
					sum.LatestSnapshotAt = &t
				}
			} else if t := parseTS(startedStr); !t.IsZero() {
				sum.LatestSnapshotAt = &t
			}
		}
	}

	// 3. 离线空间与 SHA-1 查重汇总（严格按账号独立计算后累加，绝不跨账号混算 SHA-1 重复）。
	if s.storage != nil {
		var accountIDs []string
		if acc != "" {
			accountIDs = []string{acc}
		} else {
			rows, err := s.db.QueryContext(ctx, `SELECT id FROM accounts ORDER BY created_at ASC`)
			if err == nil {
				for rows.Next() {
					var id string
					if rows.Scan(&id) == nil && id != "" {
						accountIDs = append(accountIDs, id)
					}
				}
				_ = rows.Close()
			}
		}
		for _, aid := range accountIDs {
			ov, err := s.storage.Overview(ctx, storage.OverviewQuery{AccountID: aid, RootCID: "0"})
			if err != nil || ov == nil {
				continue
			}
			sum.CachedFiles += ov.TotalFiles
			sum.CachedDirs += ov.TotalDirs
			sum.CachedBytes += ov.TotalBytes
			sum.DuplicateGroups += ov.DuplicateGroups
			sum.DuplicateFiles += ov.DuplicateFiles
			sum.ReclaimableBytes += ov.ReclaimableBytes
		}
	}

	// 4. 最近完成的离线比对汇总。
	{
		var (
			runID            string
			conflict, localO int64
			finishedStr      sql.NullString
			err              error
		)
		if acc != "" {
			err = s.db.QueryRowContext(ctx, `
				SELECT id, conflict_sha1_count, local_only_count, finished_at
				FROM compare_runs
				WHERE account_id = ? AND status = 'completed'
				ORDER BY finished_at DESC, started_at DESC
				LIMIT 1`, acc).Scan(&runID, &conflict, &localO, &finishedStr)
		} else {
			err = s.db.QueryRowContext(ctx, `
				SELECT id, conflict_sha1_count, local_only_count, finished_at
				FROM compare_runs
				WHERE status = 'completed'
				ORDER BY finished_at DESC, started_at DESC
				LIMIT 1`).Scan(&runID, &conflict, &localO, &finishedStr)
		}
		if err == nil {
			sum.LatestCompareRunID = runID
			sum.LatestConflictCount = conflict
			sum.LatestLocalOnlyCount = localO
			if finishedStr.Valid && strings.TrimSpace(finishedStr.String) != "" {
				if t := parseTS(finishedStr.String); !t.IsZero() {
					sum.LatestCompareAt = &t
				}
			}
		}
	}

	// 5. 最近完成的命名体检汇总。
	{
		var (
			runID       string
			issueCount  int64
			finishedStr sql.NullString
			err         error
		)
		if acc != "" {
			err = s.db.QueryRowContext(ctx, `
				SELECT id, issue_count, finished_at
				FROM naming_audit_runs
				WHERE account_id = ? AND status = 'completed'
				ORDER BY finished_at DESC, started_at DESC
				LIMIT 1`, acc).Scan(&runID, &issueCount, &finishedStr)
		} else {
			err = s.db.QueryRowContext(ctx, `
				SELECT id, issue_count, finished_at
				FROM naming_audit_runs
				WHERE status = 'completed'
				ORDER BY finished_at DESC, started_at DESC
				LIMIT 1`).Scan(&runID, &issueCount, &finishedStr)
		}
		if err == nil {
			sum.LatestNamingRunID = runID
			sum.LatestNamingIssueCount = issueCount
			if finishedStr.Valid && strings.TrimSpace(finishedStr.String) != "" {
				if t := parseTS(finishedStr.String); !t.IsZero() {
					sum.LatestNamingAt = &t
				}
			}
		}
	}

	// 6. 最近一次定时巡检记录。
	{
		var (
			runID, status string
			finishedStr   sql.NullString
			startedStr    string
			err           error
		)
		if acc != "" {
			err = s.db.QueryRowContext(ctx, `
				SELECT id, status, finished_at, started_at
				FROM patrol_runs
				WHERE account_id = ?
				ORDER BY started_at DESC
				LIMIT 1`, acc).Scan(&runID, &status, &finishedStr, &startedStr)
		} else {
			err = s.db.QueryRowContext(ctx, `
				SELECT id, status, finished_at, started_at
				FROM patrol_runs
				ORDER BY started_at DESC
				LIMIT 1`).Scan(&runID, &status, &finishedStr, &startedStr)
		}
		if err == nil {
			sum.LatestPatrolRunID = runID
			sum.LatestPatrolStatus = status
			if finishedStr.Valid && strings.TrimSpace(finishedStr.String) != "" {
				if t := parseTS(finishedStr.String); !t.IsZero() {
					sum.LatestPatrolAt = &t
				}
			} else if t := parseTS(startedStr); !t.IsZero() {
				sum.LatestPatrolAt = &t
			}
		}
	}

	return sum, nil
}

func (s *PatrolService) registerCron(scheduleID, cronExpr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if oldID, exists := s.cronEntries[scheduleID]; exists {
		s.cronRunner.Remove(oldID)
		delete(s.cronEntries, scheduleID)
	}
	idCopy := scheduleID
	entryID, err := s.cronRunner.AddFunc(cronExpr, func() {
		s.mu.Lock()
		ctx := s.bgCtx
		started := s.started
		s.mu.Unlock()
		if !started {
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}
		_, _ = s.TriggerPatrol(ctx, idCopy, TriggerCron)
	})
	if err != nil {
		return err
	}
	s.cronEntries[scheduleID] = entryID
	return nil
}

func (s *PatrolService) unregisterCron(scheduleID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if oldID, exists := s.cronEntries[scheduleID]; exists {
		s.cronRunner.Remove(oldID)
		delete(s.cronEntries, scheduleID)
	}
}

func (s *PatrolService) hasCronEntry(scheduleID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.cronEntries[scheduleID]
	return ok
}

func (s *PatrolService) releasePatrolHandle(h *activePatrolHandle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.activeBySched[h.scheduleID]; ok && cur == h {
		delete(s.activeBySched, h.scheduleID)
	}
	if cur, ok := s.activeByRunID[h.runID]; ok && cur == h {
		delete(s.activeByRunID, h.runID)
	}
}

func (s *PatrolService) persistPatrolProgress(run *PatrolRun) {
	now := s.now().UTC()
	run.UpdatedAt = now
	_, _ = s.db.ExecContext(context.Background(), `
		UPDATE patrol_runs
		SET snapshot_id = ?, compare_run_id = ?, naming_run_id = ?,
		    total_files = ?, total_bytes = ?, reclaimable_bytes = ?, duplicate_groups = ?,
		    local_only_count = ?, conflict_count = ?, naming_issue_count = ?,
		    updated_at = ?
		WHERE id = ?`,
		nullableStr(run.SnapshotID), nullableStr(run.CompareRunID), nullableStr(run.NamingRunID),
		run.TotalFiles, run.TotalBytes, run.ReclaimableBytes, run.DuplicateGroups,
		run.LocalOnlyCount, run.ConflictCount, run.NamingIssueCount,
		now.Format(utcTimestampLayout), run.ID,
	)
}

func (s *PatrolService) emitPatrolUpdated(sched PatrolSchedule, run PatrolRun, sensitiveRoots []string) {
	if s.eventBus == nil {
		return
	}
	safeName := sanitizeText(sched.Name, sensitiveRoots)
	run.ScheduleName = safeName
	run.ErrorMessage = sanitizeText(run.ErrorMessage, sensitiveRoots)
	s.eventBus.Publish(events.Event{
		Type:      EventPatrolUpdated,
		Timestamp: s.now().UTC(),
		Payload: PatrolUpdatedPayload{
			ScheduleID:   sched.ID,
			ScheduleName: safeName,
			RunID:        run.ID,
			AccountID:    run.AccountID,
			Status:       run.Status,
			Run:          run,
		},
	})
}

func (s *PatrolService) emitPatrolNotification(busEventType string, sched PatrolSchedule, run PatrolRun, sensitiveRoots []string) {
	if s.eventBus == nil {
		return
	}
	// 脱敏铁律：仅发布白名单聚合统计指标，绝不携带任何文件名、相对路径、local_root 绝对路径或凭据。
	payload := notify.InsightsPatrolEventPayload{
		ScheduleID:       sched.ID,
		ScheduleName:     sanitizeText(sched.Name, sensitiveRoots),
		RunID:            run.ID,
		AccountID:        run.AccountID,
		Status:           run.Status,
		TotalFiles:       run.TotalFiles,
		TotalBytes:       run.TotalBytes,
		ReclaimableBytes: run.ReclaimableBytes,
		DuplicateGroups:  run.DuplicateGroups,
		LocalOnlyCount:   run.LocalOnlyCount,
		ConflictCount:    run.ConflictCount,
		NamingIssueCount: run.NamingIssueCount,
		ErrorMessage:     sanitizeText(run.ErrorMessage, sensitiveRoots),
	}
	s.eventBus.Publish(events.Event{
		Type:      busEventType,
		Timestamp: s.now().UTC(),
		Payload:   payload,
	})
}

func (s *PatrolService) ensureAccountExists(ctx context.Context, accountID string) error {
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

func (s *PatrolService) validateSyncJobForAccount(ctx context.Context, syncJobID, accountID string) error {
	var jobAcc string
	err := s.db.QueryRowContext(ctx, `SELECT account_id FROM sync_jobs WHERE id = ?`, syncJobID).Scan(&jobAcc)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: sync_job_id %q not found", ErrInvalidPatrol, syncJobID)
		}
		return fmt.Errorf("lookup sync_job %s: %w", syncJobID, err)
	}
	if jobAcc != accountID {
		return fmt.Errorf("%w: sync_job_id %q belongs to another account", ErrInvalidPatrol, syncJobID)
	}
	return nil
}

func (s *PatrolService) resolveEffectiveLocalRoot(ctx context.Context, sched PatrolSchedule) string {
	if r := strings.TrimSpace(sched.LocalRoot); r != "" {
		return r
	}
	if strings.TrimSpace(sched.SyncJobID) == "" || s.db == nil {
		return ""
	}
	var jobLocal string
	if err := s.db.QueryRowContext(ctx, `SELECT local_root FROM sync_jobs WHERE id = ?`, sched.SyncJobID).Scan(&jobLocal); err == nil {
		return strings.TrimSpace(jobLocal)
	}
	return ""
}

func (s *PatrolService) collectPatrolSensitiveRoots(ctx context.Context, sched PatrolSchedule) []string {
	var out []string
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if len(trimmed) < 2 {
			return
		}
		candidates := []string{trimmed}
		if cleaned := filepath.Clean(trimmed); cleaned != "" && cleaned != "." && cleaned != "/" {
			candidates = append(candidates, cleaned)
		}
		if slash := filepath.ToSlash(trimmed); slash != "" && slash != "." && slash != "/" {
			candidates = append(candidates, slash)
		}
		for _, c := range candidates {
			dup := false
			for _, existing := range out {
				if existing == c {
					dup = true
					break
				}
			}
			if !dup {
				out = append(out, c)
			}
		}
	}
	add(sched.LocalRoot)
	if eff := s.resolveEffectiveLocalRoot(ctx, sched); eff != "" {
		add(eff)
	}
	return out
}

func (s *PatrolService) buildScheduleView(ctx context.Context, sched PatrolSchedule) *PatrolScheduleView {
	s.mu.Lock()
	_, running := s.activeBySched[sched.ID]
	s.mu.Unlock()

	view := &PatrolScheduleView{
		PatrolSchedule: sched,
		Running:        running,
	}

	effectiveLocal := s.resolveEffectiveLocalRoot(ctx, sched)
	if effectiveLocal != "" {
		mount := s.checkMount(effectiveLocal)
		view.SourceMount = &mount
		view.SourceWritableWarning = mount.SourceWritableWarning
	}

	if s.db != nil {
		row := s.db.QueryRowContext(ctx, `
			SELECT r.id, r.schedule_id, ?, r.account_id, r.trigger_type, r.status,
			       r.snapshot_id, r.compare_run_id, r.naming_run_id,
			       r.total_files, r.total_bytes, r.reclaimable_bytes, r.duplicate_groups,
			       r.local_only_count, r.conflict_count, r.naming_issue_count,
			       r.summary_json, r.error_message, r.started_at, r.finished_at, r.updated_at
			FROM patrol_runs r
			WHERE r.schedule_id = ?
			ORDER BY r.started_at DESC, r.id DESC
			LIMIT 1`, sched.Name, sched.ID)
		if lastRun, err := scanPatrolRunRow(row); err == nil {
			s.decoratePatrolRun(&lastRun)
			view.LastRun = &lastRun
		}
	}

	return view
}

func (s *PatrolService) decoratePatrolRun(run *PatrolRun) {
	s.mu.Lock()
	_, isActive := s.activeByRunID[run.ID]
	s.mu.Unlock()
	run.Running = isActive || run.Status == PatrolStatusRunning || run.Status == PatrolStatusPending
}

func (s *PatrolService) getScheduleRaw(ctx context.Context, id string) (*PatrolSchedule, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return nil, ErrPatrolNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, name, enabled, schedule_cron, root_cid, root_path_display,
		       snapshot_mode, sync_job_id, local_root, exclude_rules_json,
		       run_compare, run_naming_audit, run_storage_insights,
		       notify_on_complete, notify_only_on_issues, last_run_at, created_at, updated_at
		FROM patrol_schedules
		WHERE id = ?`, trimmed)
	sched, err := scanPatrolScheduleRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrPatrolNotFound
		}
		return nil, fmt.Errorf("query patrol_schedule %s: %w", trimmed, err)
	}
	return &sched, nil
}

func (s *PatrolService) listSchedulesRaw(ctx context.Context, accountID string) ([]PatrolSchedule, error) {
	query := `
		SELECT id, account_id, name, enabled, schedule_cron, root_cid, root_path_display,
		       snapshot_mode, sync_job_id, local_root, exclude_rules_json,
		       run_compare, run_naming_audit, run_storage_insights,
		       notify_on_complete, notify_only_on_issues, last_run_at, created_at, updated_at
		FROM patrol_schedules`
	var args []any
	if acc := strings.TrimSpace(accountID); acc != "" {
		query += " WHERE account_id = ?"
		args = append(args, acc)
	}
	query += " ORDER BY created_at ASC, id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list patrol_schedules: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]PatrolSchedule, 0)
	for rows.Next() {
		sched, scanErr := scanPatrolScheduleRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, sched)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanPatrolScheduleRow(sc rowScanner) (PatrolSchedule, error) {
	var (
		sched            PatrolSchedule
		enabledInt       int
		syncJobID        sql.NullString
		excludeJSON      string
		runCompareInt    int
		runNamingInt     int
		runStorageInt    int
		notifyComplete   int
		notifyOnlyIssues int
		lastRunAt        sql.NullString
		createdStr       string
		updatedStr       string
	)
	if err := sc.Scan(
		&sched.ID, &sched.AccountID, &sched.Name, &enabledInt, &sched.ScheduleCron,
		&sched.RootCID, &sched.RootPathDisplay, &sched.SnapshotMode, &syncJobID,
		&sched.LocalRoot, &excludeJSON, &runCompareInt, &runNamingInt, &runStorageInt,
		&notifyComplete, &notifyOnlyIssues, &lastRunAt, &createdStr, &updatedStr,
	); err != nil {
		return PatrolSchedule{}, err
	}
	sched.Enabled = enabledInt == 1
	sched.SyncJobID = syncJobID.String
	sched.RunCompare = runCompareInt == 1
	sched.RunNamingAudit = runNamingInt == 1
	sched.RunStorageInsights = runStorageInt == 1
	sched.NotifyOnComplete = notifyComplete == 1
	sched.NotifyOnlyOnIssues = notifyOnlyIssues == 1
	if err := json.Unmarshal([]byte(excludeJSON), &sched.ExcludeRules); err != nil || sched.ExcludeRules == nil {
		sched.ExcludeRules = []string{}
	}
	if lastRunAt.Valid && strings.TrimSpace(lastRunAt.String) != "" {
		if t := parseTS(lastRunAt.String); !t.IsZero() {
			sched.LastRunAt = &t
		}
	}
	sched.CreatedAt = parseTS(createdStr)
	sched.UpdatedAt = parseTS(updatedStr)
	return sched, nil
}

func scanPatrolRunRow(sc rowScanner) (PatrolRun, error) {
	var (
		run          PatrolRun
		snapshotID   sql.NullString
		compareRunID sql.NullString
		namingRunID  sql.NullString
		summaryJSON  string
		startedStr   string
		finishedStr  sql.NullString
		updatedStr   string
	)
	if err := sc.Scan(
		&run.ID, &run.ScheduleID, &run.ScheduleName, &run.AccountID, &run.TriggerType, &run.Status,
		&snapshotID, &compareRunID, &namingRunID,
		&run.TotalFiles, &run.TotalBytes, &run.ReclaimableBytes, &run.DuplicateGroups,
		&run.LocalOnlyCount, &run.ConflictCount, &run.NamingIssueCount,
		&summaryJSON, &run.ErrorMessage, &startedStr, &finishedStr, &updatedStr,
	); err != nil {
		return PatrolRun{}, err
	}
	run.SnapshotID = snapshotID.String
	run.CompareRunID = compareRunID.String
	run.NamingRunID = namingRunID.String
	if trimmed := strings.TrimSpace(summaryJSON); trimmed != "" && trimmed != "{}" {
		var ps PatrolSummary
		if err := json.Unmarshal([]byte(trimmed), &ps); err == nil {
			run.Summary = &ps
		}
	}
	run.StartedAt = parseTS(startedStr)
	if finishedStr.Valid && strings.TrimSpace(finishedStr.String) != "" {
		if t := parseTS(finishedStr.String); !t.IsZero() {
			run.FinishedAt = &t
		}
	}
	run.UpdatedAt = parseTS(updatedStr)
	return run, nil
}

func isValidSnapshotMode(mode string) bool {
	switch mode {
	case snapshot.ModeAuto, snapshot.ModeExportDir, snapshot.ModePagedBFS:
		return true
	default:
		return false
	}
}

func cleanStringList(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func sanitizeText(raw string, sensitiveRoots []string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return redact.SanitizeHostPaths(raw, sensitiveRoots...)
}

func boolDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func nullableStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func parseTS(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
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
