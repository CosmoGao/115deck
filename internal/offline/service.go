package offline

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
)

// Service 实现 115Deck v0.3 离线下载/转存编排引擎与低频远端状态同步轮询器：
//   - 严格坚守云端零删改红线：仅支持提交、只读查配额、只读查远端列表、本地历史查询与仅删本地记录；
//   - 持久化与响应中的来源链接一律脱敏，通知告警仅发脱敏摘要且原子去重（notify_sent 0->1）；
//   - 后台 Poller 仅在数据库存在活跃（submitted/pending/downloading）任务时低频同步，空闲零上游请求。
type Service struct {
	db           *db.DB
	accounts     AccountRuntime
	eventBus     events.Bus
	now          func() time.Time
	pollInterval time.Duration
	pollJitter   time.Duration
	maxSyncPages int
	jitterInt64  func(maxExclusive int64) int64

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	done    chan struct{}

	syncLocksMu sync.Mutex
	syncLocks   map[string]*sync.Mutex
}

// NewService 创建离线下载编排引擎实例。
func NewService(cfg ServiceConfig) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	pollInterval := cfg.PollInterval
	pollJitter := cfg.PollJitter
	if pollInterval == 0 && pollJitter == 0 {
		pollInterval = DefaultPollInterval
		pollJitter = DefaultPollJitter
	} else if pollInterval == 0 {
		pollInterval = DefaultPollInterval
	}
	if pollJitter < 0 {
		pollJitter = 0
	}
	maxPages := cfg.MaxSyncPages
	if maxPages <= 0 {
		maxPages = DefaultMaxSyncPages
	}
	jitterFn := cfg.JitterInt64
	if jitterFn == nil {
		jitterFn = cryptoRandInt64
	}

	return &Service{
		db:           cfg.DB,
		accounts:     cfg.Accounts,
		eventBus:     cfg.EventBus,
		now:          clock,
		pollInterval: pollInterval,
		pollJitter:   pollJitter,
		maxSyncPages: maxPages,
		jitterInt64:  jitterFn,
		syncLocks:    make(map[string]*sync.Mutex),
	}
}

// Start 启动后台低频远端状态同步轮询器；重复调用幂等安全。
// 当 PollInterval < 0 时仅跳过后台轮询循环，仍允许手动调用 SyncAccount。
func (s *Service) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running || s.pollInterval < 0 {
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.running = true
	s.cancel = cancel
	s.done = done
	go s.pollLoop(runCtx, done)
	return nil
}

// Stop 优雅停止后台轮询器并等待当前轮询排空完成（受传入 ctx 超时控制）。
func (s *Service) Stop(ctx context.Context) {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	cancel := s.cancel
	done := s.done
	s.running = false
	s.cancel = nil
	s.done = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done == nil {
		return
	}
	if ctx == nil {
		<-done
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// SubmitTasks 校验并批量提交离线下载链接至指定 115 目录，落库脱敏追踪记录并广播 SSE 事件。
func (s *Service) SubmitTasks(ctx context.Context, in SubmitInput) (*SubmitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}

	accountID := strings.TrimSpace(in.AccountID)
	if accountID == "" {
		return nil, fmt.Errorf("%w: account_id is required", ErrInvalidInput)
	}

	rawURLs := in.URLs
	if len(rawURLs) == 0 && strings.TrimSpace(in.URL) != "" {
		rawURLs = []string{in.URL}
	}
	parsed, err := ParseURLs(rawURLs)
	if err != nil {
		return nil, err
	}

	targetCID := strings.TrimSpace(in.TargetCID)
	if targetCID == "" {
		targetCID = "0"
	}
	targetPathDisplay := strings.TrimSpace(in.TargetPathDisplay)
	if targetPathDisplay == "" {
		targetPathDisplay = "/"
	}

	offlineProv, rawProv, err := s.resolveOfflineProvider(ctx, accountID)
	if err != nil {
		return nil, err
	}

	submitURLs := make([]string, len(parsed))
	for i, p := range parsed {
		submitURLs[i] = p.RawURL
	}

	addRes, err := offlineProv.AddOfflineTasks(ctx, provider.AddOfflineTasksRequest{
		URLs:      submitURLs,
		TargetCID: targetCID,
	})
	if err != nil {
		s.handleUpstreamError(ctx, accountID, rawProv, err)
		return nil, err
	}

	var (
		resItems    []provider.OfflineTaskSubmitItem
		channelUsed provider.ChannelType
	)
	if addRes != nil {
		resItems = addRes.Items
		channelUsed = addRes.ChannelUsed
	}
	if channelUsed == "" {
		channelUsed = resolveActiveChannel(rawProv)
	}

	matchedItems := alignSubmitResults(parsed, resItems)
	now := s.now().UTC()
	nowStr := formatTS(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin offline submit tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	tasks := make([]Task, 0, len(parsed))
	submittedCount := 0
	failedCount := 0

	for i, p := range parsed {
		up := matchedItems[i]
		infoHash := NormalizeInfoHash(up.InfoHash)
		if infoHash == "" {
			infoHash = p.InfoHash
		}
		remoteName := strings.TrimSpace(up.Name)

		status := StatusSubmitted
		remoteCode := 0
		errMsg := ""
		var completedAt *time.Time
		var completedAtVal any

		if up.State {
			submittedCount++
		} else {
			failedCount++
			status = StatusFailed
			remoteCode = int(up.Code)
			rawErr := strings.TrimSpace(up.Message)
			if rawErr == "" {
				if up.Code != 0 {
					rawErr = fmt.Sprintf("upstream rejected offline task (code=%d)", up.Code)
				} else {
					rawErr = "upstream rejected offline task"
				}
			}
			errMsg = redact.Text(rawErr)
			t := now
			completedAt = &t
			completedAtVal = nowStr
		}

		task := Task{
			ID:                uuid.NewString(),
			AccountID:         accountID,
			SourceURLMasked:   p.MaskedURL,
			SourceURLHash:     p.Hash,
			URLScheme:         p.Scheme,
			TargetCID:         targetCID,
			TargetPathDisplay: targetPathDisplay,
			RemoteInfoHash:    infoHash,
			RemoteName:        remoteName,
			SizeBytes:         0,
			Status:            status,
			RemoteStatusCode:  remoteCode,
			ProgressPercent:   0,
			ChannelUsed:       string(channelUsed),
			NotifySent:        false,
			ErrorMessage:      errMsg,
			SubmittedAt:       now,
			CompletedAt:       completedAt,
			UpdatedAt:         now,
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO offline_tasks (
				id, account_id, source_url_masked, source_url_hash, url_scheme,
				target_cid, target_path_display, remote_info_hash, remote_file_id,
				remote_name, size_bytes, status, remote_status_code, progress_percent,
				channel_used, notify_sent, error_message, submitted_at, last_synced_at,
				completed_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, 0, ?, ?, 0, ?, 0, ?, ?, NULL, ?, ?)`,
			task.ID, task.AccountID, task.SourceURLMasked, task.SourceURLHash, task.URLScheme,
			task.TargetCID, task.TargetPathDisplay, task.RemoteInfoHash,
			task.RemoteName, task.Status, task.RemoteStatusCode,
			task.ChannelUsed, task.ErrorMessage, nowStr, completedAtVal, nowStr,
		); err != nil {
			return nil, fmt.Errorf("insert offline task: %w", err)
		}

		tasks = append(tasks, task)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit offline submit tx: %w", err)
	}

	for _, task := range tasks {
		s.publishTaskUpdated(task, now)
	}

	return &SubmitResult{
		AccountID:      accountID,
		TargetCID:      targetCID,
		ChannelUsed:    channelUsed,
		SubmittedCount: submittedCount,
		FailedCount:    failedCount,
		Tasks:          tasks,
	}, nil
}

// GetQuota 只读查询指定账号的离线下载配额；若当前通道暂不支持或未返回配额则平滑降级返回可用结构，不误报 500。
func (s *Service) GetQuota(ctx context.Context, accountID string) (*QuotaResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, fmt.Errorf("%w: account_id is required", ErrInvalidInput)
	}

	offlineProv, rawProv, err := s.resolveOfflineProvider(ctx, accountID)
	if err != nil {
		return nil, err
	}

	info, err := offlineProv.OfflineQuota(ctx)
	if err != nil {
		s.handleUpstreamError(ctx, accountID, rawProv, err)
		// 认证失效、风控限流/熔断、通道未配置与上下文取消必须显式向上传播，严禁掩盖。
		if provider.IsAuthExpired(err) ||
			errors.Is(err, risk.ErrCircuitOpen) ||
			provider.IsRiskTrigger(err) ||
			errors.Is(err, provider.ErrChannelNotConfigured) ||
			errors.Is(err, provider.ErrFallbackDisabled) ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		// 某通道暂不返回配额或配额接口短暂异常时平滑降级返回可用结构，不误报 500。
		return &QuotaResult{
			AccountID:   accountID,
			Available:   false,
			ChannelUsed: resolveActiveChannel(rawProv),
			Message:     redact.Text(err.Error()),
		}, nil
	}

	if info == nil {
		return &QuotaResult{
			AccountID:   accountID,
			Available:   false,
			ChannelUsed: resolveActiveChannel(rawProv),
			Message:     "offline quota information is currently unavailable",
		}, nil
	}

	ch := info.ChannelUsed
	if ch == "" {
		ch = resolveActiveChannel(rawProv)
	}
	return &QuotaResult{
		AccountID:   accountID,
		Available:   true,
		Total:       nonNegativeInt(info.Total),
		Used:        nonNegativeInt(info.Used),
		Remain:      nonNegativeInt(info.Remain),
		ChannelUsed: ch,
	}, nil
}

// ListRemoteTasks 分页只读查询远端实时离线任务列表（受全局风控守卫，且所有 URL 字段严格脱敏）。
func (s *Service) ListRemoteTasks(ctx context.Context, accountID string, page int) (*RemoteTaskList, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, fmt.Errorf("%w: account_id is required", ErrInvalidInput)
	}
	if page <= 0 {
		page = 1
	}

	offlineProv, rawProv, err := s.resolveOfflineProvider(ctx, accountID)
	if err != nil {
		return nil, err
	}

	remote, err := offlineProv.ListOfflineTasks(ctx, page)
	if err != nil {
		s.handleUpstreamError(ctx, accountID, rawProv, err)
		return nil, err
	}

	out := &RemoteTaskList{
		AccountID:   accountID,
		Page:        page,
		Tasks:       []RemoteTask{},
		ChannelUsed: resolveActiveChannel(rawProv),
	}
	if remote == nil {
		return out, nil
	}
	if remote.Page > 0 {
		out.Page = remote.Page
	}
	out.PageCount = nonNegativeInt(remote.PageCount)
	out.PageSize = nonNegativeInt(remote.PageSize)
	out.Total = nonNegativeInt(remote.Total)
	out.QuotaTotal = nonNegativeInt(remote.QuotaTotal)
	out.QuotaRemain = nonNegativeInt(remote.QuotaRemain)
	if remote.ChannelUsed != "" {
		out.ChannelUsed = remote.ChannelUsed
	}

	tasks := make([]RemoteTask, 0, len(remote.Tasks))
	for _, rt := range remote.Tasks {
		var addedAt, updatedAt *time.Time
		if !rt.AddedAt.IsZero() {
			t := rt.AddedAt.UTC()
			addedAt = &t
		}
		if !rt.UpdatedAt.IsZero() {
			t := rt.UpdatedAt.UTC()
			updatedAt = &t
		}
		st := rt.Status
		if st == "" {
			st = provider.NormalizeOfflineStatus(rt.StatusCode)
		}
		tasks = append(tasks, RemoteTask{
			InfoHash:    NormalizeInfoHash(rt.InfoHash),
			Name:        strings.TrimSpace(rt.Name),
			Size:        nonNegativeInt64(rt.Size),
			URLMasked:   MaskSourceURL(rt.URL),
			TargetCID:   strings.TrimSpace(rt.TargetCID),
			FileID:      strings.TrimSpace(rt.FileID),
			StatusCode:  rt.StatusCode,
			Status:      st,
			PercentDone: clampPercent(rt.PercentDone),
			AddedAt:     addedAt,
			UpdatedAt:   updatedAt,
		})
	}
	out.Tasks = tasks
	return out, nil
}

// SyncAccount 拉取指定账号远端离线任务列表（受限最大页数 MaxSyncPages）并与本地活跃任务对账同步，
// 推进状态/进度、广播 SSE，并在任务首次进入 completed/failed 时原子触发单次脱敏通知事件。
func (s *Service) SyncAccount(ctx context.Context, accountID string) (*SyncResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return nil, fmt.Errorf("%w: account_id is required", ErrInvalidInput)
	}

	// 同账号对账串行化，防止手动触发与后台轮询并发产生冗余上游请求。
	acctMu := s.accountSyncLock(accountID)
	acctMu.Lock()
	defer acctMu.Unlock()

	offlineProv, rawProv, err := s.resolveOfflineProvider(ctx, accountID)
	if err != nil {
		return nil, err
	}

	localTasks, err := s.listReconcilableLocalTasks(ctx, accountID)
	if err != nil {
		return nil, err
	}

	// 受限分页拉取远端离线任务（最多 maxSyncPages 页）；若所有活跃本地任务均已在前页匹配则提前停止以降低请求频次。
	var (
		remoteTasks  []provider.OfflineTask
		channelUsed  provider.ChannelType
		pagesFetched int
	)

	seenInfoHashes := make(map[string]struct{})
	seenURLHashes := make(map[string]struct{})

	for page := 1; page <= s.maxSyncPages; page++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		list, err := offlineProv.ListOfflineTasks(ctx, page)
		if err != nil {
			s.handleUpstreamError(ctx, accountID, rawProv, err)
			return nil, err
		}
		pagesFetched++
		if list == nil {
			break
		}
		if list.ChannelUsed != "" {
			channelUsed = list.ChannelUsed
		}
		for _, rt := range list.Tasks {
			remoteTasks = append(remoteTasks, rt)
			if h := NormalizeInfoHash(rt.InfoHash); h != "" {
				seenInfoHashes[h] = struct{}{}
			}
			if strings.TrimSpace(rt.URL) != "" {
				seenURLHashes[HashRawURL(rt.URL)] = struct{}{}
				if mh := extractMagnetInfoHashLoose(rt.URL); mh != "" {
					seenInfoHashes[mh] = struct{}{}
				}
			}
		}

		// 若无本地待对账记录、远端已无更多页或全部本地任务都已精确命中，则立即停止翻页。
		if len(localTasks) == 0 || len(list.Tasks) == 0 {
			break
		}
		if list.PageCount > 0 && page >= list.PageCount {
			break
		}
		if allLocalTasksMatchedExact(localTasks, seenInfoHashes, seenURLHashes) {
			break
		}
	}

	if channelUsed == "" {
		channelUsed = resolveActiveChannel(rawProv)
	}

	now := s.now().UTC()
	nowStr := formatTS(now)

	res := &SyncResult{
		AccountID:    accountID,
		ChannelUsed:  channelUsed,
		PagesFetched: pagesFetched,
		RemoteCount:  len(remoteTasks),
		CheckedLocal: len(localTasks),
		SyncedAt:     now,
	}

	matched := matchLocalToRemote(localTasks, remoteTasks)

	for _, local := range localTasks {
		rt, ok := matched[local.ID]
		if !ok {
			// 未在当前远端窗口中找到的本地任务仅刷新 last_synced_at，不改动既有状态。
			_, _ = s.db.ExecContext(ctx, `
				UPDATE offline_tasks SET last_synced_at = ?, updated_at = ? WHERE id = ?`,
				nowStr, nowStr, local.ID,
			)
			continue
		}

		updated, changed := applyRemoteState(local, rt, channelUsed, now)

		var completedAtVal any
		if updated.CompletedAt != nil {
			completedAtVal = formatTS(*updated.CompletedAt)
		}
		execRes, err := s.db.ExecContext(ctx, `
			UPDATE offline_tasks
			SET remote_info_hash = ?, remote_file_id = ?, remote_name = ?, size_bytes = ?,
			    status = ?, remote_status_code = ?, progress_percent = ?, channel_used = ?,
			    error_message = ?, last_synced_at = ?, completed_at = ?, updated_at = ?
			WHERE id = ?`,
			updated.RemoteInfoHash, updated.RemoteFileID, updated.RemoteName, updated.SizeBytes,
			updated.Status, updated.RemoteStatusCode, updated.ProgressPercent, updated.ChannelUsed,
			updated.ErrorMessage, nowStr, completedAtVal, nowStr, updated.ID,
		)
		if err != nil {
			return nil, fmt.Errorf("update offline task %s during sync: %w", updated.ID, err)
		}
		if affected, affErr := execRes.RowsAffected(); affErr == nil && affected == 0 {
			// 本地记录在对账拉取远端列表期间已被并发 DeleteLocalTask 删除，跳过计数、通知与幽灵 SSE 广播。
			continue
		}

		if updated.Status == StatusCompleted && local.Status != StatusCompleted {
			res.CompletedCount++
		} else if updated.Status == StatusFailed && local.Status != StatusFailed {
			res.FailedCount++
		}

		// 当任务首次进入 completed 或 failed 且 notify_sent == 0 时，通过 SQLite 条件更新原子抢占并仅发一次脱敏通知。
		if (updated.Status == StatusCompleted || updated.Status == StatusFailed) && !updated.NotifySent {
			notified, notifyErr := s.claimAndNotifyTerminal(ctx, &updated, now)
			if notifyErr != nil {
				return nil, notifyErr
			}
			if notified {
				res.NotifiedCount++
			}
		}

		if changed {
			res.UpdatedCount++
			s.publishTaskUpdated(updated, now)
		}
	}

	return res, nil
}

// ListTasks 分页查询本地 SQLite 中的离线任务编排历史（来源链接严格脱敏）。
func (s *Service) ListTasks(ctx context.Context, filter ListTasksFilter) (*TaskListPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}

	page := filter.Page
	if page <= 0 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}

	var (
		clauses []string
		args    []any
	)
	if accID := strings.TrimSpace(filter.AccountID); accID != "" {
		clauses = append(clauses, "account_id = ?")
		args = append(args, accID)
	}
	if st := strings.ToLower(strings.TrimSpace(filter.Status)); st != "" {
		if !ValidStatus(st) {
			return nil, fmt.Errorf("%w: invalid status %q", ErrInvalidInput, filter.Status)
		}
		clauses = append(clauses, "status = ?")
		args = append(args, st)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = "WHERE " + strings.Join(clauses, " AND ")
	}

	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM offline_tasks "+whereSQL, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count offline tasks: %w", err)
	}

	offset := (page - 1) * pageSize
	queryArgs := append(append([]any{}, args...), pageSize, offset)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, source_url_masked, source_url_hash, url_scheme,
		       target_cid, target_path_display, remote_info_hash, remote_file_id,
		       remote_name, size_bytes, status, remote_status_code, progress_percent,
		       channel_used, notify_sent, error_message, submitted_at, last_synced_at,
		       completed_at, updated_at
		FROM offline_tasks `+whereSQL+`
		ORDER BY submitted_at DESC, id ASC
		LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("list offline tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]Task, 0)
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &TaskListPage{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	}, nil
}

// GetTask 返回单条本地离线编排记录详情。
func (s *Service) GetTask(ctx context.Context, id string) (*Task, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("%w: task id is required", ErrInvalidInput)
	}

	row := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, source_url_masked, source_url_hash, url_scheme,
		       target_cid, target_path_display, remote_info_hash, remote_file_id,
		       remote_name, size_bytes, status, remote_status_code, progress_percent,
		       channel_used, notify_sent, error_message, submitted_at, last_synced_at,
		       completed_at, updated_at
		FROM offline_tasks
		WHERE id = ?`, id)
	t, err := scanTask(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrTaskNotFound
		}
		return nil, err
	}
	return &t, nil
}

// DeleteLocalTask 严格仅删除本地 SQLite offline_tasks 编排历史记录。
// 恪守云端零删改红线：本方法不引用任何云端 Provider，绝不向 115 上游发出任何删除请求。
func (s *Service) DeleteLocalTask(ctx context.Context, id string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: task id is required", ErrInvalidInput)
	}

	res, err := s.db.ExecContext(ctx, `DELETE FROM offline_tasks WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete local offline task %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrTaskNotFound
	}
	return nil
}

// Summary 返回按可选 account_id 聚合的离线编排任务统计与最近同步时间。
func (s *Service) Summary(ctx context.Context, accountID string) (*Summary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.db == nil {
		return nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}
	accountID = strings.TrimSpace(accountID)

	var (
		whereSQL string
		args     []any
	)
	if accountID != "" {
		whereSQL = "WHERE account_id = ?"
		args = append(args, accountID)
	}

	var (
		sum          Summary
		lastSyncedNS sql.NullString
	)
	sum.AccountID = accountID

	if err := s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'submitted' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'downloading' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'unknown' THEN 1 ELSE 0 END), 0),
			MAX(last_synced_at)
		FROM offline_tasks `+whereSQL, args...).Scan(
		&sum.TotalTasks,
		&sum.SubmittedTasks,
		&sum.PendingTasks,
		&sum.DownloadingTasks,
		&sum.CompletedTasks,
		&sum.FailedTasks,
		&sum.UnknownTasks,
		&lastSyncedNS,
	); err != nil {
		return nil, fmt.Errorf("query offline summary: %w", err)
	}

	sum.ActiveTasks = sum.SubmittedTasks + sum.PendingTasks + sum.DownloadingTasks
	if lastSyncedNS.Valid && strings.TrimSpace(lastSyncedNS.String) != "" {
		if ts := parseTS(lastSyncedNS.String); !ts.IsZero() {
			sum.LastSyncedAt = &ts
		}
	}
	return &sum, nil
}

// --- 后台低频轮询器 ---

func (s *Service) pollLoop(ctx context.Context, done chan struct{}) {
	defer close(done)

	timer := time.NewTimer(s.nextPollDelay())
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.pollOnce(ctx)
			if ctx.Err() != nil {
				return
			}
			timer.Reset(s.nextPollDelay())
		}
	}
}

func (s *Service) nextPollDelay() time.Duration {
	delay := s.pollInterval
	if delay <= 0 {
		delay = DefaultPollInterval
	}
	if s.pollJitter > 0 && s.jitterInt64 != nil {
		extra := s.jitterInt64(int64(s.pollJitter) + 1)
		if extra > 0 {
			delay += time.Duration(extra)
		}
	}
	return delay
}

// pollOnce 执行单轮低频对账检查：仅在数据库存在活跃离线任务且账号非风控/未过期时发起同步，空闲零上游请求。
func (s *Service) pollOnce(ctx context.Context) {
	if s.db == nil || s.accounts == nil || ctx.Err() != nil {
		return
	}

	accountIDs, err := s.listPollableActiveAccounts(ctx)
	if err != nil || len(accountIDs) == 0 {
		return
	}

	for _, accountID := range accountIDs {
		if ctx.Err() != nil {
			return
		}
		if s.accounts.RiskGuard() != nil && s.accounts.RiskGuard().CheckCircuit(accountID) != nil {
			continue
		}
		_, _ = s.SyncAccount(ctx, accountID)
	}
}

func (s *Service) listPollableActiveAccounts(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT t.account_id, a.status, a.risk_paused_until
		FROM offline_tasks t
		INNER JOIN accounts a ON a.id = t.account_id
		WHERE t.status IN ('submitted', 'pending', 'downloading')
		ORDER BY t.account_id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	now := s.now().UTC()
	var out []string
	for rows.Next() {
		var (
			accountID       string
			status          string
			riskPausedUntil sql.NullString
		)
		if err := rows.Scan(&accountID, &status, &riskPausedUntil); err != nil {
			return nil, err
		}
		// 自动跳过未配置、认证已过期或仍处于风控熔断状态的账号，零上游请求。
		if status == string(provider.StatusAuthExpired) || status == string(provider.StatusUnconfigured) {
			continue
		}
		if status == string(provider.StatusRiskPaused) {
			if !riskPausedUntil.Valid || strings.TrimSpace(riskPausedUntil.String) == "" {
				continue
			}
			if until := parseTS(riskPausedUntil.String); until.IsZero() || until.After(now) {
				continue
			}
		}
		out = append(out, accountID)
	}
	return out, rows.Err()
}

// --- 账号前置校验、对账匹配、通知去重与工具函数 ---

func (s *Service) resolveOfflineProvider(ctx context.Context, accountID string) (provider.OfflineTaskProvider, provider.CloudProvider, error) {
	if s.db == nil {
		return nil, nil, fmt.Errorf("%w: database is not configured", ErrInvalidInput)
	}
	if s.accounts == nil {
		return nil, nil, fmt.Errorf("%w: account runtime is not configured", ErrInvalidInput)
	}

	var (
		status          string
		riskPausedUntil sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `SELECT status, risk_paused_until FROM accounts WHERE id = ?`, accountID).
		Scan(&status, &riskPausedUntil)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrAccountNotFound
		}
		return nil, nil, fmt.Errorf("check account status: %w", err)
	}

	if s.accounts.RiskGuard() != nil {
		if circuitErr := s.accounts.RiskGuard().CheckCircuit(accountID); circuitErr != nil {
			return nil, nil, circuitErr
		}
	}

	if status == string(provider.StatusRiskPaused) {
		if !riskPausedUntil.Valid || strings.TrimSpace(riskPausedUntil.String) == "" {
			return nil, nil, risk.ErrCircuitOpen
		}
		if until := parseTS(riskPausedUntil.String); until.IsZero() || until.After(s.now().UTC()) {
			return nil, nil, risk.ErrCircuitOpen
		}
	}
	if status == string(provider.StatusAuthExpired) {
		return nil, nil, fmt.Errorf("%w: 115 account credentials expired; please re-authorize", provider.ErrAuthExpired)
	}

	prov, err := s.accounts.GetProvider(ctx, accountID)
	if err != nil {
		return nil, nil, err
	}
	if prov == nil {
		return nil, nil, provider.ErrChannelNotConfigured
	}

	if router, ok := prov.(*provider.Router); ok {
		// 仅拦截内存态认证失效；风控熔断窗口已由 RiskGuard.CheckCircuit、DB risk_paused_until
		// 及 Router.waitRiskQuota 三重守卫精确控制，退避期满后必须允许试探请求透传以自动恢复。
		if router.AccountStatus() == provider.StatusAuthExpired {
			return nil, nil, fmt.Errorf("%w: 115 account credentials expired; please re-authorize", provider.ErrAuthExpired)
		}
	}

	offlineProv, ok := prov.(provider.OfflineTaskProvider)
	if !ok || !prov.Capabilities().OfflineTask {
		return nil, nil, &provider.APIError{
			Sentinel:  provider.ErrUnsupportedCapability,
			Operation: "offlineTask",
			Message:   "current account routing channel does not support offline_task capability",
		}
	}
	return offlineProv, prov, nil
}

func (s *Service) handleUpstreamError(ctx context.Context, accountID string, prov provider.CloudProvider, err error) {
	if err == nil || s.accounts == nil {
		return
	}
	if provider.IsAuthExpired(err) {
		ch := resolveAuthChannel(err, prov)
		_ = s.accounts.MarkAuthExpired(ctx, accountID, ch, err.Error())
	}
}

func (s *Service) listReconcilableLocalTasks(ctx context.Context, accountID string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, source_url_masked, source_url_hash, url_scheme,
		       target_cid, target_path_display, remote_info_hash, remote_file_id,
		       remote_name, size_bytes, status, remote_status_code, progress_percent,
		       channel_used, notify_sent, error_message, submitted_at, last_synced_at,
		       completed_at, updated_at
		FROM offline_tasks
		WHERE account_id = ? AND status IN ('submitted', 'pending', 'downloading', 'unknown')
		ORDER BY submitted_at DESC, id ASC`, accountID)
	if err != nil {
		return nil, fmt.Errorf("list reconcilable offline tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Service) claimAndNotifyTerminal(ctx context.Context, task *Task, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE offline_tasks
		SET notify_sent = 1, updated_at = ?
		WHERE id = ? AND notify_sent = 0 AND status IN ('completed', 'failed')`,
		formatTS(now), task.ID,
	)
	if err != nil {
		return false, fmt.Errorf("mark offline task notify_sent %s: %w", task.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		task.NotifySent = true
		return false, nil
	}

	task.NotifySent = true
	if s.eventBus != nil {
		// 通知载荷仅含严格脱敏统计摘要：严禁包含原始 URL、隐私文件名或凭据。
		if task.Status == StatusCompleted {
			s.eventBus.Publish(events.Event{
				Type:      notify.BusEventOfflineTaskCompleted,
				Timestamp: now,
				Payload: notify.OfflineTaskEventPayload{
					TaskID:          task.ID,
					AccountID:       task.AccountID,
					Status:          task.Status,
					URLScheme:       task.URLScheme,
					ProgressPercent: task.ProgressPercent,
					SizeBytes:       task.SizeBytes,
					CompletedCount:  1,
				},
			})
		} else if task.Status == StatusFailed {
			s.eventBus.Publish(events.Event{
				Type:      notify.BusEventOfflineTaskFailed,
				Timestamp: now,
				Payload: notify.OfflineTaskEventPayload{
					TaskID:          task.ID,
					AccountID:       task.AccountID,
					Status:          task.Status,
					URLScheme:       task.URLScheme,
					ProgressPercent: task.ProgressPercent,
					SizeBytes:       task.SizeBytes,
					FailedCount:     1,
					ErrorMessage:    redact.Text(task.ErrorMessage),
				},
			})
		}
	}
	return true, nil
}

func (s *Service) publishTaskUpdated(task Task, ts time.Time) {
	if s.eventBus == nil {
		return
	}
	s.eventBus.Publish(events.Event{
		Type:      EventTaskUpdated,
		Timestamp: ts,
		Payload: TaskUpdatedPayload{
			TaskID:    task.ID,
			AccountID: task.AccountID,
			Status:    task.Status,
			Task:      task,
		},
	})
}

func (s *Service) accountSyncLock(accountID string) *sync.Mutex {
	s.syncLocksMu.Lock()
	defer s.syncLocksMu.Unlock()
	mu, ok := s.syncLocks[accountID]
	if !ok {
		mu = &sync.Mutex{}
		s.syncLocks[accountID] = mu
	}
	return mu
}

func alignSubmitResults(parsed []ParsedURL, items []provider.OfflineTaskSubmitItem) []provider.OfflineTaskSubmitItem {
	out := make([]provider.OfflineTaskSubmitItem, len(parsed))
	assigned := make([]bool, len(parsed))
	used := make([]bool, len(items))

	// 第一轮：优先按精确 URL 匹配，兼容上游乱序返回场景。
	for i, p := range parsed {
		for j, it := range items {
			if used[j] {
				continue
			}
			if strings.TrimSpace(it.URL) == p.RawURL {
				out[i] = it
				assigned[i] = true
				used[j] = true
				break
			}
		}
	}

	// 第二轮：按提交顺序补齐未按 URL 精确匹配的条目。
	nextUnused := 0
	for i := range parsed {
		if assigned[i] {
			continue
		}
		if i < len(items) && !used[i] {
			out[i] = items[i]
			assigned[i] = true
			used[i] = true
			continue
		}
		for nextUnused < len(items) && used[nextUnused] {
			nextUnused++
		}
		if nextUnused < len(items) {
			out[i] = items[nextUnused]
			assigned[i] = true
			used[nextUnused] = true
			continue
		}
		out[i] = provider.OfflineTaskSubmitItem{
			URL:     parsed[i].RawURL,
			State:   false,
			Message: "upstream returned no status for submitted url",
		}
		assigned[i] = true
	}
	return out
}

func allLocalTasksMatchedExact(localTasks []Task, seenInfoHashes, seenURLHashes map[string]struct{}) bool {
	if len(localTasks) == 0 {
		return true
	}
	for _, local := range localTasks {
		matched := false
		if local.RemoteInfoHash != "" {
			if _, ok := seenInfoHashes[NormalizeInfoHash(local.RemoteInfoHash)]; ok {
				matched = true
			}
		}
		if !matched && local.SourceURLHash != "" {
			if _, ok := seenURLHashes[local.SourceURLHash]; ok {
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func matchLocalToRemote(localTasks []Task, remoteTasks []provider.OfflineTask) map[string]provider.OfflineTask {
	matched := make(map[string]provider.OfflineTask, len(localTasks))
	if len(localTasks) == 0 || len(remoteTasks) == 0 {
		return matched
	}

	byInfoHash := make(map[string]int, len(remoteTasks))
	byURLHash := make(map[string]int, len(remoteTasks))
	for i, rt := range remoteTasks {
		if h := NormalizeInfoHash(rt.InfoHash); h != "" {
			if _, exists := byInfoHash[h]; !exists {
				byInfoHash[h] = i
			}
		}
		if raw := strings.TrimSpace(rt.URL); raw != "" {
			uh := HashRawURL(raw)
			if _, exists := byURLHash[uh]; !exists {
				byURLHash[uh] = i
			}
			if mh := extractMagnetInfoHashLoose(raw); mh != "" {
				if _, exists := byInfoHash[mh]; !exists {
					byInfoHash[mh] = i
				}
			}
		}
	}

	claimedRemote := make([]bool, len(remoteTasks))

	// 第一优先级：按 remote_info_hash 精确对账。
	for _, local := range localTasks {
		if h := NormalizeInfoHash(local.RemoteInfoHash); h != "" {
			if idx, ok := byInfoHash[h]; ok {
				matched[local.ID] = remoteTasks[idx]
				claimedRemote[idx] = true
			}
		}
	}

	// 第二优先级：按 source_url_hash（SHA256(rawURL)）精确对账。
	for _, local := range localTasks {
		if _, ok := matched[local.ID]; ok {
			continue
		}
		if local.SourceURLHash != "" {
			if idx, ok := byURLHash[local.SourceURLHash]; ok {
				matched[local.ID] = remoteTasks[idx]
				claimedRemote[idx] = true
			}
		}
	}

	// 第三优先级（兜底）：按规范化名称 + 可选目标目录与提交时间窗（24h）匹配。
	for _, local := range localTasks {
		if _, ok := matched[local.ID]; ok {
			continue
		}
		normLocalName := normalizeTaskName(local.RemoteName)
		if normLocalName == "" {
			continue
		}
		bestIdx := -1
		bestDelta := time.Duration(math.MaxInt64)
		for i, rt := range remoteTasks {
			if claimedRemote[i] {
				continue
			}
			if normalizeTaskName(rt.Name) != normLocalName {
				continue
			}
			if rt.TargetCID != "" && local.TargetCID != "" && rt.TargetCID != local.TargetCID {
				continue
			}
			delta := time.Duration(0)
			if !rt.AddedAt.IsZero() && !local.SubmittedAt.IsZero() {
				delta = absDuration(rt.AddedAt.UTC().Sub(local.SubmittedAt.UTC()))
				if delta > 24*time.Hour {
					continue
				}
			}
			if bestIdx < 0 || delta < bestDelta {
				bestIdx = i
				bestDelta = delta
			}
		}
		if bestIdx >= 0 {
			matched[local.ID] = remoteTasks[bestIdx]
			claimedRemote[bestIdx] = true
		}
	}

	// 第四优先级（兜底）：仅对尚无 remote_info_hash 的任务，按提交时间窗（[-5m, +10m]）与目标目录匹配最近未认领任务。
	for _, local := range localTasks {
		if _, ok := matched[local.ID]; ok {
			continue
		}
		if local.RemoteInfoHash != "" || local.SubmittedAt.IsZero() {
			continue
		}
		bestIdx := -1
		bestDelta := time.Duration(math.MaxInt64)
		for i, rt := range remoteTasks {
			if claimedRemote[i] || rt.AddedAt.IsZero() {
				continue
			}
			if rt.TargetCID != "" && local.TargetCID != "" && rt.TargetCID != local.TargetCID {
				continue
			}
			diff := rt.AddedAt.UTC().Sub(local.SubmittedAt.UTC())
			if diff < -5*time.Minute || diff > 10*time.Minute {
				continue
			}
			delta := absDuration(diff)
			if bestIdx < 0 || delta < bestDelta {
				bestIdx = i
				bestDelta = delta
			}
		}
		if bestIdx >= 0 {
			matched[local.ID] = remoteTasks[bestIdx]
			claimedRemote[bestIdx] = true
		}
	}

	return matched
}

func applyRemoteState(local Task, rt provider.OfflineTask, channelUsed provider.ChannelType, now time.Time) (Task, bool) {
	updated := local

	status := string(rt.Status)
	if !ValidStatus(status) {
		status = string(provider.NormalizeOfflineStatus(rt.StatusCode))
	}
	if !ValidStatus(status) {
		status = StatusUnknown
	}
	updated.Status = status
	updated.RemoteStatusCode = rt.StatusCode

	pct := clampPercent(rt.PercentDone)
	if updated.Status == StatusCompleted && pct == 0 {
		pct = 100
	}
	updated.ProgressPercent = pct

	if h := NormalizeInfoHash(rt.InfoHash); h != "" {
		updated.RemoteInfoHash = h
	}
	if fid := strings.TrimSpace(rt.FileID); fid != "" {
		updated.RemoteFileID = fid
	}
	if name := strings.TrimSpace(rt.Name); name != "" {
		updated.RemoteName = name
	}
	if rt.Size > 0 {
		updated.SizeBytes = rt.Size
	}
	if channelUsed != "" {
		updated.ChannelUsed = string(channelUsed)
	}

	syncedAt := now
	updated.LastSyncedAt = &syncedAt
	updated.UpdatedAt = now

	switch updated.Status {
	case StatusCompleted:
		if updated.CompletedAt == nil {
			t := now
			updated.CompletedAt = &t
		}
		updated.ErrorMessage = ""
	case StatusFailed:
		if updated.CompletedAt == nil {
			t := now
			updated.CompletedAt = &t
		}
		if updated.ErrorMessage == "" {
			updated.ErrorMessage = fmt.Sprintf("remote offline task failed (status_code=%d)", rt.StatusCode)
		}
	}

	changed := updated.Status != local.Status ||
		updated.RemoteStatusCode != local.RemoteStatusCode ||
		updated.ProgressPercent != local.ProgressPercent ||
		updated.RemoteInfoHash != local.RemoteInfoHash ||
		updated.RemoteFileID != local.RemoteFileID ||
		updated.RemoteName != local.RemoteName ||
		updated.SizeBytes != local.SizeBytes ||
		updated.ErrorMessage != local.ErrorMessage

	return updated, changed
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTask(sc rowScanner) (Task, error) {
	var (
		t            Task
		notifySent   int
		submittedStr string
		lastSyncedNS sql.NullString
		completedNS  sql.NullString
		updatedStr   string
	)
	if err := sc.Scan(
		&t.ID, &t.AccountID, &t.SourceURLMasked, &t.SourceURLHash, &t.URLScheme,
		&t.TargetCID, &t.TargetPathDisplay, &t.RemoteInfoHash, &t.RemoteFileID,
		&t.RemoteName, &t.SizeBytes, &t.Status, &t.RemoteStatusCode, &t.ProgressPercent,
		&t.ChannelUsed, &notifySent, &t.ErrorMessage, &submittedStr, &lastSyncedNS,
		&completedNS, &updatedStr,
	); err != nil {
		return Task{}, err
	}
	t.NotifySent = notifySent == 1
	t.SubmittedAt = parseTS(submittedStr)
	t.UpdatedAt = parseTS(updatedStr)
	if lastSyncedNS.Valid && strings.TrimSpace(lastSyncedNS.String) != "" {
		if ts := parseTS(lastSyncedNS.String); !ts.IsZero() {
			t.LastSyncedAt = &ts
		}
	}
	if completedNS.Valid && strings.TrimSpace(completedNS.String) != "" {
		if ts := parseTS(completedNS.String); !ts.IsZero() {
			t.CompletedAt = &ts
		}
	}
	return t, nil
}

func resolveAuthChannel(err error, prov provider.CloudProvider) string {
	var apiErr *provider.APIError
	if errors.As(err, &apiErr) && apiErr.Channel != "" {
		return string(apiErr.Channel)
	}
	if router, ok := prov.(*provider.Router); ok {
		if ch := router.LastChannel(); ch != "" {
			return string(ch)
		}
		if ch := router.ActiveChannel(); ch != "" {
			return string(ch)
		}
	}
	return auth.AuthTypeOpenAPI
}

func resolveActiveChannel(prov provider.CloudProvider) provider.ChannelType {
	if router, ok := prov.(*provider.Router); ok {
		if ch := router.LastChannel(); ch != "" {
			return ch
		}
		return router.ActiveChannel()
	}
	if prov != nil {
		return prov.Capabilities().Channel
	}
	return ""
}

func normalizeTaskName(raw string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(raw)), " "))
}

func clampPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func nonNegativeInt(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func nonNegativeInt64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func formatTS(t time.Time) string {
	return t.UTC().Format(utcTimestampLayout)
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
