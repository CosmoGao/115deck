package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
)

type channelRecord struct {
	ID          string
	Name        string
	ChannelType string
	Enabled     bool
	Config      ChannelSecretConfig
	Events      []string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// ServiceConfig 配置通知告警服务。
type ServiceConfig struct {
	DB         *db.DB
	Vault      *crypto.Vault
	EventBus   events.Bus
	HTTPClient *http.Client
	Clock      func() time.Time
}

// Service 管理加密存储的通知渠道、告警脱敏分发及进程内事件总线订阅。
type Service struct {
	db         *db.DB
	vault      *crypto.Vault
	eventBus   events.Bus
	httpClient *http.Client
	now        func() time.Time
}

// NewService 创建通知告警服务。
func NewService(cfg ServiceConfig) *Service {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		db:         cfg.DB,
		vault:      cfg.Vault,
		eventBus:   cfg.EventBus,
		httpClient: hc,
		now:        clock,
	}
}

// Start 订阅进程内事件总线，自动将认证过期、风控熔断、同步失败与冲突摘要转发至已启用通知渠道。
func (s *Service) Start(ctx context.Context) {
	if s.eventBus == nil {
		return
	}
	ch, cancel := s.eventBus.Subscribe(ctx, 64)
	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				alert, ok := s.eventToAlert(ev)
				if !ok {
					continue
				}
				sendCtx, sendCancel := context.WithTimeout(ctx, 15*time.Second)
				_, _ = s.Dispatch(sendCtx, alert)
				sendCancel()
			}
		}
	}()
}

// CreateChannel 加密保存新通知渠道。
func (s *Service) CreateChannel(ctx context.Context, in CreateChannelInput) (*ChannelView, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, fmt.Errorf("%w: channel name is required", ErrInvalidChannel)
	}
	chType, err := ValidateChannelType(in.ChannelType)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidChannel, err)
	}
	webhookURL, err := ValidateWebhookURL(in.WebhookURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidChannel, err)
	}
	evs, err := NormalizeEvents(in.Events)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidChannel, err)
	}

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	cfg := ChannelSecretConfig{
		WebhookURL:    webhookURL,
		Secret:        strings.TrimSpace(in.Secret),
		CustomHeaders: sanitizeHeaderMap(in.CustomHeaders),
	}
	encConfig, err := s.vault.EncryptJSON(cfg)
	if err != nil {
		return nil, fmt.Errorf("encrypt notification channel config: %w", err)
	}
	eventsJSON, err := json.Marshal(evs)
	if err != nil {
		return nil, err
	}

	now := s.now()
	nowStr := now.UTC().Format(utcTimestampLayout)
	id := uuid.NewString()
	enInt := 0
	if enabled {
		enInt = 1
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO notification_channels (
			id, name, channel_type, enabled, encrypted_config, events_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, name, chType, enInt, encConfig, string(eventsJSON), nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("insert notification channel: %w", err)
	}

	rec := channelRecord{
		ID:          id,
		Name:        name,
		ChannelType: chType,
		Enabled:     enabled,
		Config:      cfg,
		Events:      evs,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	view := toChannelView(rec)
	return &view, nil
}

// UpdateChannel 更新通知渠道；未传入的敏感字段保留原加密配置。
func (s *Service) UpdateChannel(ctx context.Context, id string, in UpdateChannelInput) (*ChannelView, error) {
	rec, err := s.getChannelRecord(ctx, id)
	if err != nil {
		return nil, err
	}

	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: channel name must not be empty", ErrInvalidChannel)
		}
		rec.Name = trimmed
	}
	if in.ChannelType != nil {
		chType, err := ValidateChannelType(*in.ChannelType)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidChannel, err)
		}
		rec.ChannelType = chType
	}
	if in.Enabled != nil {
		rec.Enabled = *in.Enabled
	}
	if in.WebhookURL != nil && strings.TrimSpace(*in.WebhookURL) != "" {
		u, err := ValidateWebhookURL(*in.WebhookURL)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidChannel, err)
		}
		rec.Config.WebhookURL = u
	}
	if in.ClearSecret {
		rec.Config.Secret = ""
	} else if in.Secret != nil && strings.TrimSpace(*in.Secret) != "" {
		rec.Config.Secret = strings.TrimSpace(*in.Secret)
	}
	if in.CustomHeaders != nil {
		rec.Config.CustomHeaders = sanitizeHeaderMap(in.CustomHeaders)
	}
	if in.Events != nil {
		evs, err := NormalizeEvents(*in.Events)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidChannel, err)
		}
		rec.Events = evs
	}

	encConfig, err := s.vault.EncryptJSON(rec.Config)
	if err != nil {
		return nil, fmt.Errorf("encrypt updated notification channel config: %w", err)
	}
	eventsJSON, err := json.Marshal(rec.Events)
	if err != nil {
		return nil, err
	}
	now := s.now()
	enInt := 0
	if rec.Enabled {
		enInt = 1
	}

	if _, err := s.db.ExecContext(ctx, `
		UPDATE notification_channels
		SET name = ?, channel_type = ?, enabled = ?, encrypted_config = ?, events_json = ?, updated_at = ?
		WHERE id = ?`,
		rec.Name, rec.ChannelType, enInt, encConfig, string(eventsJSON), now.UTC().Format(utcTimestampLayout), id,
	); err != nil {
		return nil, fmt.Errorf("update notification channel %s: %w", id, err)
	}
	rec.UpdatedAt = now
	view := toChannelView(*rec)
	return &view, nil
}

// DeleteChannel 删除指定通知渠道。
func (s *Service) DeleteChannel(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM notification_channels WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete notification channel %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrChannelNotFound
	}
	return nil
}

// GetChannel 返回脱敏后的单个通知渠道视图。
func (s *Service) GetChannel(ctx context.Context, id string) (*ChannelView, error) {
	rec, err := s.getChannelRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	view := toChannelView(*rec)
	return &view, nil
}

// ListChannels 返回全部脱敏后的通知渠道视图。
func (s *Service) ListChannels(ctx context.Context) ([]ChannelView, error) {
	recs, err := s.listChannelRecords(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelView, 0, len(recs))
	for _, r := range recs {
		out = append(out, toChannelView(r))
	}
	return out, nil
}

// SendTest 向指定渠道发送一条脱敏测试消息并返回投递结果。
func (s *Service) SendTest(ctx context.Context, id string) (*DeliveryResult, error) {
	rec, err := s.getChannelRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	alert := Alert{
		EventType:  EventTest,
		Severity:   "info",
		Title:      "115Deck 通知渠道测试消息",
		Message:    "这是一条来自 115Deck 的测试通知，用于确认告警渠道连通性与加签配置正常。",
		OccurredAt: s.now(),
		Details: map[string]any{
			"channel_name": rec.Name,
			"channel_type": rec.ChannelType,
		},
	}
	res := s.deliverToChannel(ctx, *rec, alert)
	s.recordDeliveryAudit(ctx, alert, res)
	return &res, nil
}

// Dispatch 将脱敏告警分发给全部已启用且订阅该事件类型的通知渠道。
func (s *Service) Dispatch(ctx context.Context, alert Alert) ([]DeliveryResult, error) {
	recs, err := s.listChannelRecords(ctx)
	if err != nil {
		return nil, err
	}
	safeAlert := SanitizeAlert(alert)
	if safeAlert.OccurredAt.IsZero() {
		safeAlert.OccurredAt = s.now()
	}

	var results []DeliveryResult
	for _, rec := range recs {
		if !rec.Enabled {
			continue
		}
		if !channelSubscribes(rec.Events, safeAlert.EventType) {
			continue
		}
		res := s.deliverToChannel(ctx, rec, safeAlert)
		results = append(results, res)
		s.recordDeliveryAudit(ctx, safeAlert, res)
	}
	return results, nil
}

func (s *Service) eventToAlert(ev events.Event) (Alert, bool) {
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = s.now()
	}

	switch ev.Type {
	case auth.EventAuthExpired, auth.EventCookieExpired:
		var p auth.AlertPayload
		if v, ok := ev.Payload.(auth.AlertPayload); ok {
			p = v
		} else {
			_ = remarshal(ev.Payload, &p)
		}
		authLabel := "OpenAPI"
		if p.AuthType == auth.AuthTypeCookie || ev.Type == auth.EventCookieExpired {
			authLabel = "独立端 Cookie"
		}
		return Alert{
			EventType:  EventAuthExpired,
			Severity:   "error",
			Title:      fmt.Sprintf("115 账号 %s 凭据已过期", authLabel),
			Message:    fmt.Sprintf("账号凭据已失效，受影响同步任务已自动暂停，请重新扫码授权。原因：%s", redact.Text(p.Reason)),
			AccountID:  p.AccountID,
			OccurredAt: ts,
			Details: map[string]any{
				"auth_type": p.AuthType,
			},
		}, true

	case risk.EventCircuitOpened:
		var st risk.AccountState
		if v, ok := ev.Payload.(risk.AccountState); ok {
			st = v
		} else {
			_ = remarshal(ev.Payload, &st)
		}
		details := map[string]any{
			"trigger":    string(st.Trigger),
			"trip_count": st.TripCount,
		}
		if st.PausedUntil != nil {
			details["paused_until"] = st.PausedUntil.UTC().Format(time.RFC3339)
		}
		return Alert{
			EventType:  EventRiskCircuit,
			Severity:   "warning",
			Title:      "115 账号触发风控熔断，已自动退避暂停",
			Message:    fmt.Sprintf("触发风控保护（%s），同步调度已暂停退避，请等待退避期满或确认正常后在面板人工解除。原因：%s", st.Trigger, redact.Text(st.Reason)),
			AccountID:  st.AccountID,
			OccurredAt: ts,
			Details:    details,
		}, true

	case BusEventSyncRunFailed:
		var m map[string]any
		_ = remarshal(ev.Payload, &m)
		jobName := stringFromMap(m, "job_name")
		errMsg := redact.Text(stringFromMap(m, "error_message"))
		return Alert{
			EventType:  EventSyncFailed,
			Severity:   "error",
			Title:      fmt.Sprintf("同步任务「%s」执行异常", nonEmpty(jobName, stringFromMap(m, "job_id"))),
			Message:    fmt.Sprintf("批次状态：%s，失败文件数：%v。摘要：%s", stringFromMap(m, "status"), m["failed_count"], errMsg),
			AccountID:  stringFromMap(m, "account_id"),
			JobID:      stringFromMap(m, "job_id"),
			RunID:      stringFromMap(m, "run_id"),
			OccurredAt: ts,
			Details: map[string]any{
				"status":       stringFromMap(m, "status"),
				"failed_count": m["failed_count"],
			},
		}, true

	case BusEventSyncRunConflict:
		var m map[string]any
		_ = remarshal(ev.Payload, &m)
		jobName := stringFromMap(m, "job_name")
		return Alert{
			EventType:  EventSyncConflict,
			Severity:   "warning",
			Title:      fmt.Sprintf("同步任务「%s」发现冲突或命名异常（已跳过未覆盖）", nonEmpty(jobName, stringFromMap(m, "job_id"))),
			Message:    fmt.Sprintf("本次扫描/同步检测到同名异哈希冲突 %v 项、命名异常 %v 项；按只增不删原则已全部跳过并记入待核查清单。", m["conflict_count"], m["naming_blocked_count"]),
			AccountID:  stringFromMap(m, "account_id"),
			JobID:      stringFromMap(m, "job_id"),
			RunID:      stringFromMap(m, "run_id"),
			OccurredAt: ts,
			Details: map[string]any{
				"conflict_count":       m["conflict_count"],
				"naming_blocked_count": m["naming_blocked_count"],
			},
		}, true

	case BusEventInsightsPatrolCompleted, BusEventInsightsPatrolFailed:
		return buildInsightsPatrolAlert(ev.Type, ev.Payload, ts), true

	case BusEventDownloadTaskCompleted, BusEventDownloadTaskFailed:
		return buildDownloadTaskAlert(ev.Type, ev.Payload, ts), true

	case BusEventFileOpsPlanCompleted, BusEventFileOpsPlanFailed, BusEventFileOpsItemReverted:
		var payload map[string]any
		_ = remarshal(ev.Payload, &payload)
		return fileOpsSummary(ev.Type, payload, ts), true

	case BusEventOfflineTaskCompleted, BusEventOfflineTaskFailed:
		return buildOfflineTaskAlert(ev.Type, ev.Payload, ts), true

	default:
		return Alert{}, false
	}
}

func buildInsightsPatrolAlert(busEventType string, payload any, ts time.Time) Alert {
	var m map[string]any
	_ = remarshal(payload, &m)

	// 采集可能误入载荷的敏感字面量仅用于强制擦除，绝不输出到通知内容。
	sensitiveHints := collectSensitiveHints(m)
	sanitize := func(raw string) string {
		if strings.TrimSpace(raw) == "" {
			return ""
		}
		return redact.SanitizeHostPaths(raw, sensitiveHints...)
	}

	scheduleID := strings.TrimSpace(stringFromMap(m, "schedule_id"))
	rawScheduleName := nonEmpty(
		stringFromMap(m, "schedule_name"),
		nonEmpty(stringFromMap(m, "patrol_name"), nonEmpty(stringFromMap(m, "name"), scheduleID)),
	)
	scheduleName := sanitize(rawScheduleName)
	if scheduleName == "" {
		scheduleName = "盘库巡检"
	}

	accountID := strings.TrimSpace(stringFromMap(m, "account_id"))
	runID := strings.TrimSpace(stringFromMap(m, "run_id"))
	totalFiles := int64FromMap(m, "total_files")
	reclaimableBytes := int64FromMap(m, "reclaimable_bytes")
	if reclaimableBytes < 0 {
		reclaimableBytes = 0
	}
	reclaimableHuman := formatHumanBytes(reclaimableBytes)
	duplicateGroups := int64FromMap(m, "duplicate_groups")
	localOnlyCount := int64FromMap(m, "local_only_count")
	conflictCount := int64FromMap(m, "conflict_count")
	namingIssueCount := int64FromMap(m, "naming_issue_count")

	isFailed := busEventType == BusEventInsightsPatrolFailed
	status := strings.TrimSpace(stringFromMap(m, "status"))
	if status == "" {
		if isFailed {
			status = "failed"
		} else {
			status = "completed"
		}
	}

	details := map[string]any{
		"schedule_name":      scheduleName,
		"status":             status,
		"total_files":        totalFiles,
		"reclaimable_bytes":  reclaimableBytes,
		"reclaimable_human":  reclaimableHuman,
		"duplicate_groups":   duplicateGroups,
		"local_only_count":   localOnlyCount,
		"conflict_count":     conflictCount,
		"naming_issue_count": namingIssueCount,
	}
	if scheduleID != "" {
		details["schedule_id"] = scheduleID
	}

	if isFailed {
		errSummary := sanitize(nonEmpty(stringFromMap(m, "error_message"), stringFromMap(m, "error_summary")))
		if errSummary == "" {
			errSummary = "巡检执行异常，请前往 115Deck 面板查看详情"
		}
		details["error_summary"] = errSummary
		return Alert{
			EventType:  EventInsightsPatrol,
			Severity:   "error",
			Title:      fmt.Sprintf("盘库巡检「%s」执行异常", scheduleName),
			Message:    fmt.Sprintf("巡检状态：%s；总文件数：%d；重复组数：%d（可回收冗余：%s / %d B）；本地独有：%d；同名冲突：%d；命名异常：%d。摘要：%s", status, totalFiles, duplicateGroups, reclaimableHuman, reclaimableBytes, localOnlyCount, conflictCount, namingIssueCount, errSummary),
			AccountID:  accountID,
			RunID:      runID,
			OccurredAt: ts,
			Details:    details,
		}
	}

	severity := "info"
	if conflictCount > 0 || namingIssueCount > 0 {
		severity = "warning"
	}
	return Alert{
		EventType:  EventInsightsPatrol,
		Severity:   severity,
		Title:      fmt.Sprintf("盘库巡检「%s」已完成", scheduleName),
		Message:    fmt.Sprintf("巡检状态：%s；总文件数：%d；重复组数：%d（可回收冗余：%s / %d B）；本地独有：%d；同名冲突：%d；命名异常：%d。", status, totalFiles, duplicateGroups, reclaimableHuman, reclaimableBytes, localOnlyCount, conflictCount, namingIssueCount),
		AccountID:  accountID,
		RunID:      runID,
		OccurredAt: ts,
		Details:    details,
	}
}

func buildDownloadTaskAlert(busEventType string, payload any, ts time.Time) Alert {
	var m map[string]any
	_ = remarshal(payload, &m)

	sensitiveHints := collectSensitiveHints(m)
	sanitize := func(raw string) string {
		if strings.TrimSpace(raw) == "" {
			return ""
		}
		return redact.SanitizeHostPaths(raw, sensitiveHints...)
	}

	taskID := strings.TrimSpace(nonEmpty(stringFromMap(m, "task_id"), stringFromMap(m, "id")))
	rawTaskName := nonEmpty(stringFromMap(m, "task_name"), nonEmpty(stringFromMap(m, "name"), taskID))
	taskName := sanitize(rawTaskName)
	if taskName == "" {
		taskName = "校验补全下载任务"
	}

	accountID := strings.TrimSpace(stringFromMap(m, "account_id"))
	totalFiles := int64FromMap(m, "total_files")
	completedFiles := int64FromMap(m, "completed_files")
	skippedFiles := int64FromMap(m, "skipped_files")
	conflictFiles := int64FromMap(m, "conflict_files")
	failedFiles := int64FromMap(m, "failed_files")
	downloadedBytes := int64FromMap(m, "downloaded_bytes")
	if downloadedBytes < 0 {
		downloadedBytes = 0
	}
	downloadedHuman := formatHumanBytes(downloadedBytes)

	isFailed := busEventType == BusEventDownloadTaskFailed
	status := strings.TrimSpace(stringFromMap(m, "status"))
	if status == "" {
		if isFailed {
			status = "failed"
		} else if conflictFiles > 0 || failedFiles > 0 {
			status = "completed_with_issues"
		} else {
			status = "completed"
		}
	}

	details := map[string]any{
		"task_name":        taskName,
		"status":           status,
		"total_files":      totalFiles,
		"completed_files":  completedFiles,
		"skipped_files":    skippedFiles,
		"conflict_files":   conflictFiles,
		"failed_files":     failedFiles,
		"downloaded_bytes": downloadedBytes,
		"downloaded_human": downloadedHuman,
	}
	if taskID != "" {
		details["task_id"] = taskID
	}

	if isFailed {
		errSummary := sanitize(nonEmpty(stringFromMap(m, "error_message"), stringFromMap(m, "error_summary")))
		if errSummary == "" {
			errSummary = "下载任务执行异常，请前往 115Deck 面板查看详情"
		}
		details["error_summary"] = errSummary
		return Alert{
			EventType:  EventDownloadTask,
			Severity:   "error",
			Title:      fmt.Sprintf("校验补全下载「%s」执行失败", taskName),
			Message:    fmt.Sprintf("任务状态：%s；总文件数：%d；已完成：%d；已跳过：%d；冲突：%d；失败：%d；已下载：%s。摘要：%s", status, totalFiles, completedFiles, skippedFiles, conflictFiles, failedFiles, downloadedHuman, errSummary),
			AccountID:  accountID,
			RunID:      taskID,
			OccurredAt: ts,
			Details:    details,
		}
	}

	severity := "info"
	title := fmt.Sprintf("校验补全下载「%s」已完成", taskName)
	if conflictFiles > 0 || failedFiles > 0 || status == "completed_with_issues" {
		severity = "warning"
		title = fmt.Sprintf("校验补全下载「%s」完成（存在冲突或失败项）", taskName)
	}
	return Alert{
		EventType:  EventDownloadTask,
		Severity:   severity,
		Title:      title,
		Message:    fmt.Sprintf("任务状态：%s；总文件数：%d；已完成：%d；已跳过：%d；冲突：%d；失败：%d；已下载：%s。", status, totalFiles, completedFiles, skippedFiles, conflictFiles, failedFiles, downloadedHuman),
		AccountID:  accountID,
		RunID:      taskID,
		OccurredAt: ts,
		Details:    details,
	}
}

func buildOfflineTaskAlert(busEventType string, payload any, ts time.Time) Alert {
	var m map[string]any
	_ = remarshal(payload, &m)

	sensitiveHints := collectSensitiveHints(m)
	sanitize := func(raw string) string {
		if strings.TrimSpace(raw) == "" {
			return ""
		}
		return redact.SanitizeHostPaths(raw, sensitiveHints...)
	}

	taskID := strings.TrimSpace(nonEmpty(stringFromMap(m, "task_id"), stringFromMap(m, "id")))
	accountID := strings.TrimSpace(stringFromMap(m, "account_id"))
	urlScheme := strings.ToLower(strings.TrimSpace(stringFromMap(m, "url_scheme")))
	sizeBytes := int64FromMap(m, "size_bytes")
	if sizeBytes < 0 {
		sizeBytes = 0
	}
	sizeHuman := formatHumanBytes(sizeBytes)
	completedCount := int64FromMap(m, "completed_count")
	failedCount := int64FromMap(m, "failed_count")
	progress := float64FromMap(m, "progress_percent")
	if progress < 0 {
		progress = 0
	} else if progress > 100 {
		progress = 100
	}

	isFailed := busEventType == BusEventOfflineTaskFailed
	status := strings.TrimSpace(stringFromMap(m, "status"))
	if status == "" {
		if isFailed {
			status = "failed"
		} else {
			status = "completed"
		}
	}

	details := map[string]any{
		"status":           status,
		"progress_percent": progress,
		"size_bytes":       sizeBytes,
		"size_human":       sizeHuman,
	}
	if taskID != "" {
		details["task_id"] = taskID
	}
	if urlScheme != "" {
		details["url_scheme"] = urlScheme
	}
	if completedCount > 0 {
		details["completed_count"] = completedCount
	}
	if failedCount > 0 {
		details["failed_count"] = failedCount
	}

	if isFailed {
		errSummary := sanitize(nonEmpty(stringFromMap(m, "error_message"), stringFromMap(m, "error_summary")))
		if errSummary == "" {
			errSummary = "离线下载任务执行异常，请前往 115Deck 面板查看详情"
		}
		details["error_summary"] = errSummary
		return Alert{
			EventType:  EventOfflineTask,
			Severity:   "error",
			Title:      "115 离线下载任务执行失败",
			Message:    fmt.Sprintf("任务状态：%s；协议：%s；进度：%.1f%%；摘要：%s", status, nonEmpty(urlScheme, "unknown"), progress, errSummary),
			AccountID:  accountID,
			RunID:      taskID,
			OccurredAt: ts,
			Details:    details,
		}
	}

	return Alert{
		EventType:  EventOfflineTask,
		Severity:   "info",
		Title:      "115 离线下载任务已完成",
		Message:    fmt.Sprintf("任务状态：%s；协议：%s；进度：%.1f%%；体积：%s。", status, nonEmpty(urlScheme, "unknown"), progress, sizeHuman),
		AccountID:  accountID,
		RunID:      taskID,
		OccurredAt: ts,
		Details:    details,
	}
}

func (s *Service) recordDeliveryAudit(ctx context.Context, alert Alert, res DeliveryResult) {
	if s.db == nil {
		return
	}
	severity := "info"
	evType := "notify.sent"
	summary := fmt.Sprintf("notification sent via %s (%s) for %s", res.ChannelName, res.ChannelType, alert.EventType)
	if !res.OK {
		severity = "warning"
		evType = "notify.failed"
		summary = fmt.Sprintf("notification failed via %s (%s) for %s: %s", res.ChannelName, res.ChannelType, alert.EventType, redact.Text(res.Error))
	}
	_, _ = s.db.ExecContext(ctx, `
		INSERT INTO audit_events (id, account_id, job_id, run_id, category, severity, event_type, summary, details_json, created_at)
		VALUES (?, ?, ?, ?, 'notify', ?, ?, ?, '{}', ?)`,
		uuid.NewString(),
		nullableText(alert.AccountID),
		nullableText(alert.JobID),
		nullableText(alert.RunID),
		severity,
		evType,
		summary,
		s.now().UTC().Format(utcTimestampLayout),
	)
}

func (s *Service) listChannelRecords(ctx context.Context) ([]channelRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, channel_type, enabled, encrypted_config, events_json, created_at, updated_at
		FROM notification_channels
		ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list notification channels: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []channelRecord
	for rows.Next() {
		rec, err := s.scanChannelRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Service) getChannelRecord(ctx context.Context, id string) (*channelRecord, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, channel_type, enabled, encrypted_config, events_json, created_at, updated_at
		FROM notification_channels
		WHERE id = ?`, id)
	rec, err := s.scanChannelRecord(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrChannelNotFound
		}
		return nil, err
	}
	return &rec, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *Service) scanChannelRecord(sc rowScanner) (channelRecord, error) {
	var (
		rec        channelRecord
		enInt      int
		encCfg     string
		eventsJSON string
		createdStr string
		updatedStr string
	)
	if err := sc.Scan(&rec.ID, &rec.Name, &rec.ChannelType, &enInt, &encCfg, &eventsJSON, &createdStr, &updatedStr); err != nil {
		return channelRecord{}, err
	}
	rec.Enabled = enInt == 1
	if err := s.vault.DecryptJSON(encCfg, &rec.Config); err != nil {
		return channelRecord{}, fmt.Errorf("decrypt notification channel %s: %w", rec.ID, err)
	}
	if err := json.Unmarshal([]byte(eventsJSON), &rec.Events); err != nil {
		rec.Events = []string{}
	}
	if rec.Events == nil {
		rec.Events = []string{}
	}
	rec.CreatedAt = parseTS(createdStr)
	rec.UpdatedAt = parseTS(updatedStr)
	return rec, nil
}

func toChannelView(rec channelRecord) ChannelView {
	headerKeys := make([]string, 0, len(rec.Config.CustomHeaders))
	for k := range rec.Config.CustomHeaders {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)

	evs := rec.Events
	if evs == nil {
		evs = []string{}
	}
	return ChannelView{
		ID:               rec.ID,
		Name:             rec.Name,
		ChannelType:      rec.ChannelType,
		Enabled:          rec.Enabled,
		Events:           evs,
		WebhookURLMasked: redact.MaskURL(rec.Config.WebhookURL),
		HasSecret:        strings.TrimSpace(rec.Config.Secret) != "",
		CustomHeaderKeys: headerKeys,
		CreatedAt:        rec.CreatedAt,
		UpdatedAt:        rec.UpdatedAt,
	}
}

func channelSubscribes(subscribed []string, eventType string) bool {
	if eventType == EventTest || len(subscribed) == 0 {
		return true
	}
	for _, ev := range subscribed {
		if strings.EqualFold(ev, eventType) {
			return true
		}
	}
	return false
}

func sanitizeHeaderMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		hk := strings.TrimSpace(k)
		if hk == "" {
			continue
		}
		out[hk] = strings.TrimSpace(v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func remarshal(src any, dst any) error {
	if src == nil {
		return nil
	}
	b, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

func stringFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func int64FromMap(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		if iv, err := v.Int64(); err == nil {
			return iv
		}
	}
	return 0
}

func float64FromMap(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int64:
		return float64(v)
	case int:
		return float64(v)
	case json.Number:
		if fv, err := v.Float64(); err == nil {
			return fv
		}
	}
	return 0
}

func collectSensitiveHints(m map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	keys := []string{
		"local_root", "source_path", "host_path", "download_dir", "dest_subdir",
		"file_name", "filename", "rel_path", "file_path", "remote_path", "local_path",
		"part_rel_path", "final_rel_path", "remote_name",
		"download_url", "source_url", "url", "api_key", "secret_key",
	}
	hints := make([]string, 0, len(keys))
	for _, k := range keys {
		if v := strings.TrimSpace(stringFromMap(m, k)); len(v) >= 2 {
			hints = append(hints, v)
		}
	}
	return hints
}

func formatHumanBytes(b int64) string {
	if b < 0 {
		b = 0
	}
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	val := float64(b)
	idx := -1
	for val >= unit && idx < len(units)-1 {
		val /= unit
		idx++
	}
	return fmt.Sprintf("%.2f %s", val, units[idx])
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func nullableText(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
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

// fileOpsSummary 仅拷贝计数，不转发事件中的标识、自由文本、嵌套对象或路径。
func fileOpsSummary(event string, m map[string]any, ts time.Time) Alert {
	title, severity := "云端文件管理摘要", "info"
	switch event {
	case BusEventFileOpsPlanCompleted:
		title = "云端文件管理计划已完成"
	case BusEventFileOpsPlanFailed:
		title, severity = "云端文件管理计划失败", "error"
	case BusEventFileOpsItemReverted:
		title = "云端回收项已还原"
	}
	counts := map[string]any{}
	for _, key := range []string{"total_items", "planned_mkdir_count", "succeeded_count", "skipped_count", "failed_count", "needs_manual_count", "reverted_count"} {
		counts[key] = max(int64FromMap(m, key), 0)
	}
	msg := fmt.Sprintf("共 %d 项，成功 %d，跳过 %d，失败 %d，需人工处理 %d，已还原 %d。", counts["total_items"], counts["succeeded_count"], counts["skipped_count"], counts["failed_count"], counts["needs_manual_count"], counts["reverted_count"])
	return Alert{EventType: EventFileOps, fileOpsEvent: event, Title: title, Severity: severity, Message: msg, Details: counts, OccurredAt: ts}
}
