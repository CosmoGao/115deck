package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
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

	// 1. 收集已知敏感字面量（如 app_id、local_root）用于二次全量擦除。
	if s.opts.DB != nil {
		if rows, err := s.opts.DB.QueryContext(ctx, `SELECT app_id FROM accounts WHERE app_id <> ''`); err == nil {
			for rows.Next() {
				var appID string
				if err := rows.Scan(&appID); err == nil && appID != "" {
					sensitiveLiterals = append(sensitiveLiterals, appID)
				}
			}
			_ = rows.Close()
		}
		if rows, err := s.opts.DB.QueryContext(ctx, `SELECT local_root FROM sync_jobs WHERE local_root <> ''`); err == nil {
			for rows.Next() {
				var root string
				if err := rows.Scan(&root); err == nil && root != "" {
					sensitiveLiterals = append(sensitiveLiterals, root)
				}
			}
			_ = rows.Close()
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
	}

	filename := fmt.Sprintf("115deck-diagnostics-%s.json", now.Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(bundle)
}
