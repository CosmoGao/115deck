package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/buildinfo"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/redact"
)

// handleExportDiagnostics 导出严格脱敏的系统诊断 JSON 快照：
// 绝不输出任何 Cookie、Token、AppID、Secret、Webhook URL 凭据或宿主机真实目录路径。
func (s *Server) handleExportDiagnostics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := time.Now().UTC()
	info := buildinfo.Current()

	var sensitiveLiterals []string
	seenSensitive := make(map[string]struct{})
	addSensitive := func(raw string, isPath bool) {
		trimmed := strings.TrimSpace(raw)
		if len(trimmed) < 2 {
			return
		}
		candidates := []string{trimmed}
		if isPath {
			if cleaned := filepath.Clean(trimmed); cleaned != "" && cleaned != "." && cleaned != "/" {
				candidates = append(candidates, cleaned)
			}
			if slash := filepath.ToSlash(trimmed); slash != "" && slash != "." && slash != "/" {
				candidates = append(candidates, slash)
			}
		}
		for _, c := range candidates {
			if _, ok := seenSensitive[c]; !ok {
				seenSensitive[c] = struct{}{}
				sensitiveLiterals = append(sensitiveLiterals, c)
			}
		}
	}

	// 1. 收集已知敏感字面量（app_id 及全部表的 local_root）用于二次全量擦除。
	if s.opts.DB != nil {
		if rows, err := s.opts.DB.QueryContext(ctx, `SELECT app_id FROM accounts WHERE app_id <> ''`); err == nil {
			for rows.Next() {
				var appID string
				if err := rows.Scan(&appID); err == nil && appID != "" {
					addSensitive(appID, false)
				}
			}
			_ = rows.Close()
		}
		localRootQueries := []string{
			`SELECT local_root FROM sync_jobs WHERE local_root <> ''`,
			`SELECT local_root FROM compare_runs WHERE local_root <> ''`,
			`SELECT local_root FROM naming_audit_runs WHERE local_root <> ''`,
			`SELECT local_root FROM patrol_schedules WHERE local_root <> ''`,
		}
		for _, q := range localRootQueries {
			if rows, err := s.opts.DB.QueryContext(ctx, q); err == nil {
				for rows.Next() {
					var root string
					if err := rows.Scan(&root); err == nil && root != "" {
						addSensitive(root, true)
					}
				}
				_ = rows.Close()
			}
		}
	}

	scrub := func(s string) string {
		return redact.SanitizeHostPaths(s, sensitiveLiterals...)
	}

	// 2. 数据库状态。
	dbSummary := map[string]any{"status": "unavailable"}
	if s.opts.DB != nil {
		if pragmas, err := s.opts.DB.InspectPragmas(ctx); err == nil {
			ver, _ := s.opts.DB.SchemaVersion(ctx)
			dbSummary = map[string]any{
				"status":         "ok",
				"journal_mode":   pragmas.JournalMode,
				"foreign_keys":   pragmas.ForeignKeys,
				"busy_timeout":   pragmas.BusyTimeout,
				"synchronous":    pragmas.Synchronous,
				"schema_version": ver,
			}
		}
	}

	// 3. 全局配置。
	settings, _ := LoadGlobalSettings(ctx, s.opts.DB)

	// 4. 账号脱敏摘要（不含 app_id / token / cookie）。
	accountsOut := make([]map[string]any, 0)
	if s.opts.Accounts != nil {
		if list, err := s.opts.Accounts.ListAccounts(ctx); err == nil {
			for _, a := range list {
				accountsOut = append(accountsOut, map[string]any{
					"id":                    a.ID,
					"name":                  a.Name,
					"routing_mode":          a.RoutingMode,
					"allow_cookie_fallback": a.AllowCookieFallback,
					"status":                a.Status,
					"active_channel":        a.ActiveChannel,
					"degraded":              a.Degraded,
					"space_total":           a.SpaceTotal,
					"space_used":            a.SpaceUsed,
					"openapi_configured":    a.OpenAPI.Configured,
					"openapi_token_version": a.OpenAPI.TokenVersion,
					"openapi_status":        a.OpenAPI.RefreshStatus,
					"cookie_configured":     a.Cookie.Configured,
					"cookie_channel":        a.Cookie.ClientChannel,
					"cookie_status":         a.Cookie.RefreshStatus,
					"risk_paused":           a.Risk.Paused,
					"risk_trip_count":       a.Risk.TripCount,
					"risk_reason":           scrub(a.Risk.Reason),
				})
			}
		}
	}

	// 5. 同步任务脱敏摘要（严禁输出 local_root 宿主机绝对路径）。
	jobsOut := make([]map[string]any, 0)
	if s.opts.DB != nil {
		if rows, err := s.opts.DB.QueryContext(ctx, `
			SELECT id, account_id, name, local_root, remote_cid, enabled, schedule_cron,
			       concurrency, file_interval_ms, jitter_ms, rate_limit_kbps, min_file_size_bytes, conflict_policy
			FROM sync_jobs ORDER BY created_at ASC`); err == nil {
			for rows.Next() {
				var (
					id, accountID, name, localRoot, remoteCID, cronExpr, policy string
					enabled, concurrency, intervalMS, jitterMS, rateKBps        int
					minSize                                                     int64
				)
				if err := rows.Scan(&id, &accountID, &name, &localRoot, &remoteCID, &enabled, &cronExpr,
					&concurrency, &intervalMS, &jitterMS, &rateKBps, &minSize, &policy); err == nil {
					mount := syncmod.CheckSourceMount(localRoot)
					jobsOut = append(jobsOut, map[string]any{
						"id":                      id,
						"account_id":              accountID,
						"name":                    name,
						"remote_cid":              remoteCID,
						"enabled":                 enabled == 1,
						"schedule_cron":           cronExpr,
						"concurrency":             concurrency,
						"file_interval_ms":        intervalMS,
						"jitter_ms":               jitterMS,
						"rate_limit_kbps":         rateKBps,
						"min_file_size_bytes":     minSize,
						"conflict_policy":         policy,
						"source_mount_status":     mount.Status,
						"source_writable_warning": mount.SourceWritableWarning,
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 6. 最近 50 条同步批次。
	runsOut := make([]map[string]any, 0)
	if s.opts.DB != nil {
		if rows, err := s.opts.DB.QueryContext(ctx, `
			SELECT id, job_id, trigger_type, auth_channel_used, status,
			       scanned_files, skipped_files, uploaded_rapid, uploaded_oss,
			       conflict_count, naming_blocked_count, failed_count, bytes_uploaded,
			       error_message, started_at, finished_at
			FROM sync_runs ORDER BY started_at DESC LIMIT 50`); err == nil {
			for rows.Next() {
				var (
					id, jobID, trigger, channel, status, errMsg, startedAt string
					finishedAt                                             sql.NullString
					scanned, skipped, rapid, ossCnt, conf, naming, failed  int64
					bytesUp                                                int64
				)
				if err := rows.Scan(&id, &jobID, &trigger, &channel, &status,
					&scanned, &skipped, &rapid, &ossCnt, &conf, &naming, &failed, &bytesUp,
					&errMsg, &startedAt, &finishedAt); err == nil {
					runsOut = append(runsOut, map[string]any{
						"id":                   id,
						"job_id":               jobID,
						"trigger_type":         trigger,
						"auth_channel_used":    channel,
						"status":               status,
						"scanned_files":        scanned,
						"skipped_files":        skipped,
						"uploaded_rapid":       rapid,
						"uploaded_oss":         ossCnt,
						"conflict_count":       conf,
						"naming_blocked_count": naming,
						"failed_count":         failed,
						"bytes_uploaded":       bytesUp,
						"error_message":        scrub(errMsg),
						"started_at":           startedAt,
						"finished_at":          finishedAt.String,
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 7. 通知渠道元数据（绝不含 Webhook URL、Secret 或 Header）。
	channelsOut := make([]map[string]any, 0)
	if s.opts.DB != nil {
		if rows, err := s.opts.DB.QueryContext(ctx, `
			SELECT id, name, channel_type, enabled, events_json
			FROM notification_channels ORDER BY created_at ASC`); err == nil {
			for rows.Next() {
				var (
					id, name, chType, eventsJSON string
					enabled                      int
				)
				if err := rows.Scan(&id, &name, &chType, &enabled, &eventsJSON); err == nil {
					var evs []string
					_ = json.Unmarshal([]byte(eventsJSON), &evs)
					channelsOut = append(channelsOut, map[string]any{
						"id":           id,
						"name":         name,
						"channel_type": chType,
						"enabled":      enabled == 1,
						"events":       evs,
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 8. 最近 200 条脱敏审计事件。
	auditsOut := make([]map[string]any, 0)
	if s.opts.DB != nil {
		if rows, err := s.opts.DB.QueryContext(ctx, `
			SELECT id, account_id, job_id, run_id, category, severity, event_type, summary, details_json, created_at
			FROM audit_events ORDER BY created_at DESC LIMIT 200`); err == nil {
			for rows.Next() {
				var (
					id, category, severity, eventType, summary, detailsJSON, createdAt string
					accountID, jobID, runID                                            sql.NullString
				)
				if err := rows.Scan(&id, &accountID, &jobID, &runID, &category, &severity, &eventType, &summary, &detailsJSON, &createdAt); err == nil {
					auditsOut = append(auditsOut, map[string]any{
						"id":         id,
						"account_id": accountID.String,
						"job_id":     jobID.String,
						"run_id":     runID.String,
						"category":   category,
						"severity":   severity,
						"event_type": eventType,
						"summary":    scrub(summary),
						"details":    scrub(detailsJSON),
						"created_at": createdAt,
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 9. 盘库治理（v0.2）脱敏摘要：严格剔除 local_root、root_path_display、隐私文件名与凭据。
	recentSnapshotsOut := make([]map[string]any, 0)
	patrolSchedulesOut := make([]map[string]any, 0)
	recentPatrolRunsOut := make([]map[string]any, 0)
	recentCompareRunsOut := make([]map[string]any, 0)
	recentNamingAuditsOut := make([]map[string]any, 0)
	if s.opts.DB != nil {
		if rows, err := s.opts.DB.QueryContext(ctx, `
			SELECT id, account_id, root_cid, mode_requested, strategy_used, channel_used,
			       status, page_size, dirs_scanned, files_scanned, total_bytes,
			       pending_dirs, requests_made, error_message, started_at, finished_at
			FROM tree_snapshots ORDER BY started_at DESC LIMIT 20`); err == nil {
			for rows.Next() {
				var (
					id, accID, rootCID, modeReq, stratUsed, chUsed, status, errMsg, startedAt string
					finishedAt                                                                sql.NullString
					pageSize                                                                  int
					dirsScanned, filesScanned, totalBytes, pendingDirs, requestsMade          int64
				)
				if err := rows.Scan(&id, &accID, &rootCID, &modeReq, &stratUsed, &chUsed,
					&status, &pageSize, &dirsScanned, &filesScanned, &totalBytes,
					&pendingDirs, &requestsMade, &errMsg, &startedAt, &finishedAt); err == nil {
					recentSnapshotsOut = append(recentSnapshotsOut, map[string]any{
						"id":             id,
						"account_id":     accID,
						"root_cid":       rootCID,
						"mode_requested": modeReq,
						"strategy_used":  stratUsed,
						"channel_used":   chUsed,
						"status":         status,
						"page_size":      pageSize,
						"dirs_scanned":   dirsScanned,
						"files_scanned":  filesScanned,
						"total_bytes":    totalBytes,
						"pending_dirs":   pendingDirs,
						"requests_made":  requestsMade,
						"error_message":  scrub(errMsg),
						"started_at":     startedAt,
						"finished_at":    finishedAt.String,
					})
				}
			}
			_ = rows.Close()
		}

		if rows, err := s.opts.DB.QueryContext(ctx, `
			SELECT id, account_id, name, enabled, schedule_cron, root_cid, snapshot_mode,
			       sync_job_id, local_root, run_compare, run_naming_audit, run_storage_insights,
			       notify_on_complete, notify_only_on_issues, last_run_at
			FROM patrol_schedules ORDER BY created_at ASC`); err == nil {
			for rows.Next() {
				var (
					id, accID, name, cronExpr, rootCID, snapMode, localRoot string
					syncJobID, lastRunAt                                    sql.NullString
					enabled, runCmp, runNaming, runStorage, notifyOn, onlyI int
				)
				if err := rows.Scan(&id, &accID, &name, &enabled, &cronExpr, &rootCID, &snapMode,
					&syncJobID, &localRoot, &runCmp, &runNaming, &runStorage,
					&notifyOn, &onlyI, &lastRunAt); err == nil {
					entry := map[string]any{
						"id":                    id,
						"account_id":            accID,
						"name":                  scrub(name),
						"enabled":               enabled == 1,
						"schedule_cron":         cronExpr,
						"root_cid":              rootCID,
						"snapshot_mode":         snapMode,
						"sync_job_id":           syncJobID.String,
						"has_local_source":      strings.TrimSpace(localRoot) != "" || strings.TrimSpace(syncJobID.String) != "",
						"run_compare":           runCmp == 1,
						"run_naming_audit":      runNaming == 1,
						"run_storage_insights":  runStorage == 1,
						"notify_on_complete":    notifyOn == 1,
						"notify_only_on_issues": onlyI == 1,
						"last_run_at":           lastRunAt.String,
					}
					if strings.TrimSpace(localRoot) != "" {
						mount := syncmod.CheckSourceMount(localRoot)
						entry["source_mount_status"] = mount.Status
						entry["source_writable_warning"] = mount.SourceWritableWarning
					}
					patrolSchedulesOut = append(patrolSchedulesOut, entry)
				}
			}
			_ = rows.Close()
		}

		if rows, err := s.opts.DB.QueryContext(ctx, `
			SELECT id, schedule_id, account_id, trigger_type, status,
			       snapshot_id, compare_run_id, naming_run_id,
			       total_files, total_bytes, reclaimable_bytes, duplicate_groups,
			       local_only_count, conflict_count, naming_issue_count,
			       error_message, started_at, finished_at
			FROM patrol_runs ORDER BY started_at DESC LIMIT 20`); err == nil {
			for rows.Next() {
				var (
					id, schedID, accID, trig, status, errMsg, startedAt       string
					snapID, cmpID, namingID, finishedAt                       sql.NullString
					totalFiles, totalBytes, reclaimable, dupGroups            int64
					localOnly, conflictCnt, namingIssues                      int64
				)
				if err := rows.Scan(&id, &schedID, &accID, &trig, &status,
					&snapID, &cmpID, &namingID,
					&totalFiles, &totalBytes, &reclaimable, &dupGroups,
					&localOnly, &conflictCnt, &namingIssues,
					&errMsg, &startedAt, &finishedAt); err == nil {
					recentPatrolRunsOut = append(recentPatrolRunsOut, map[string]any{
						"id":                 id,
						"schedule_id":        schedID,
						"account_id":         accID,
						"trigger_type":       trig,
						"status":             status,
						"snapshot_id":        snapID.String,
						"compare_run_id":     cmpID.String,
						"naming_run_id":      namingID.String,
						"total_files":        totalFiles,
						"total_bytes":        totalBytes,
						"reclaimable_bytes":  reclaimable,
						"duplicate_groups":   dupGroups,
						"local_only_count":   localOnly,
						"conflict_count":     conflictCnt,
						"naming_issue_count": namingIssues,
						"error_message":      scrub(errMsg),
						"started_at":         startedAt,
						"finished_at":        finishedAt.String,
					})
				}
			}
			_ = rows.Close()
		}

		if rows, err := s.opts.DB.QueryContext(ctx, `
			SELECT id, account_id, snapshot_id, sync_job_id, source_mount_status,
			       source_writable_warning, remote_cid, verify_sha1, status,
			       local_files_scanned, remote_files_loaded, matched_count, local_only_count,
			       remote_only_count, conflict_sha1_count, moved_or_renamed_count,
			       error_message, started_at, finished_at
			FROM compare_runs ORDER BY started_at DESC LIMIT 20`); err == nil {
			for rows.Next() {
				var (
					id, accID, mountSt, remoteCID, status, errMsg, startedAt string
					snapID, syncJobID, finishedAt                            sql.NullString
					writableWarn, verifySHA1                                 int
					localScanned, remoteLoaded, matched, localOnly           int64
					remoteOnly, conflictSHA1, moved                          int64
				)
				if err := rows.Scan(&id, &accID, &snapID, &syncJobID, &mountSt,
					&writableWarn, &remoteCID, &verifySHA1, &status,
					&localScanned, &remoteLoaded, &matched, &localOnly,
					&remoteOnly, &conflictSHA1, &moved,
					&errMsg, &startedAt, &finishedAt); err == nil {
					recentCompareRunsOut = append(recentCompareRunsOut, map[string]any{
						"id":                      id,
						"account_id":              accID,
						"snapshot_id":             snapID.String,
						"sync_job_id":             syncJobID.String,
						"source_mount_status":     mountSt,
						"source_writable_warning": writableWarn == 1,
						"remote_cid":              remoteCID,
						"verify_sha1":             verifySHA1 == 1,
						"status":                  status,
						"local_files_scanned":     localScanned,
						"remote_files_loaded":     remoteLoaded,
						"matched_count":           matched,
						"local_only_count":        localOnly,
						"remote_only_count":       remoteOnly,
						"conflict_sha1_count":     conflictSHA1,
						"moved_or_renamed_count":  moved,
						"error_message":           scrub(errMsg),
						"started_at":              startedAt,
						"finished_at":             finishedAt.String,
					})
				}
			}
			_ = rows.Close()
		}

		if rows, err := s.opts.DB.QueryContext(ctx, `
			SELECT id, source_type, account_id, snapshot_id, sync_job_id,
			       source_mount_status, source_writable_warning, remote_cid, status,
			       scanned_entries, issue_count, error_count, warning_count, fixable_count,
			       error_message, started_at, finished_at
			FROM naming_audit_runs ORDER BY started_at DESC LIMIT 20`); err == nil {
			for rows.Next() {
				var (
					id, srcType, mountSt, remoteCID, status, errMsg, startedAt string
					accID, snapID, syncJobID, finishedAt                       sql.NullString
					writableWarn                                               int
					scanned, issues, errs, warns, fixable                      int64
				)
				if err := rows.Scan(&id, &srcType, &accID, &snapID, &syncJobID,
					&mountSt, &writableWarn, &remoteCID, &status,
					&scanned, &issues, &errs, &warns, &fixable,
					&errMsg, &startedAt, &finishedAt); err == nil {
					recentNamingAuditsOut = append(recentNamingAuditsOut, map[string]any{
						"id":                      id,
						"source_type":             srcType,
						"account_id":              accID.String,
						"snapshot_id":             snapID.String,
						"sync_job_id":             syncJobID.String,
						"source_mount_status":     mountSt,
						"source_writable_warning": writableWarn == 1,
						"remote_cid":              remoteCID,
						"status":                  status,
						"scanned_entries":         scanned,
						"issue_count":             issues,
						"error_count":             errs,
						"warning_count":           warns,
						"fixable_count":           fixable,
						"error_message":           scrub(errMsg),
						"started_at":              startedAt,
						"finished_at":             finishedAt.String,
					})
				}
			}
			_ = rows.Close()
		}
	}

	bundle := map[string]any{
		"exported_at":           now.Format(time.RFC3339),
		"sanitized":             true,
		"build_info":            info,
		"db":                    dbSummary,
		"modules":               s.opts.Registry.ListMeta(),
		"settings":              settings,
		"accounts":              accountsOut,
		"sync_jobs":             jobsOut,
		"recent_runs":           runsOut,
		"notification_channels": channelsOut,
		"recent_audit_events":   auditsOut,
		"insights": map[string]any{
			"recent_snapshots":     recentSnapshotsOut,
			"patrol_schedules":     patrolSchedulesOut,
			"recent_patrol_runs":   recentPatrolRunsOut,
			"recent_compare_runs":  recentCompareRunsOut,
			"recent_naming_audits": recentNamingAuditsOut,
		},
	}

	filename := fmt.Sprintf("115deck-diagnostics-%s.json", now.Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(bundle)
}
