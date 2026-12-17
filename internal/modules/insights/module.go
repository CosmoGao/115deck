package insights

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	"github.com/CosmoGao/115deck/internal/module"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
)

// Module 实现 115Deck v0.2 盘库与治理（insights）DeckModule 注册契约、生命周期自愈与完整只读/审计 REST API。
// 严守云端只读审计红线：绝不暴露任何云端文件删除、移动、覆盖或重命名端点。
type Module struct {
	db        *db.DB
	accounts  snapshot.AccountRuntime
	snapshots *snapshot.Service
	compares  *compare.Service
	naming    *naming.Service
	storage   *storage.Service
	patrol    *PatrolService
	now       func() time.Time
}

// NewModule 装配盘库与治理 DeckModule（聚合快照、比对、命名体检、查重空间与定时巡检编排）。
func NewModule(cfg Config) *Module {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	patrolSvc := NewPatrolService(cfg)
	return &Module{
		db:        cfg.DB,
		accounts:  cfg.Accounts,
		snapshots: cfg.Snapshots,
		compares:  cfg.Compares,
		naming:    cfg.Naming,
		storage:   cfg.Storage,
		patrol:    patrolSvc,
		now:       clock,
	}
}

// Patrol 返回底层定时盘库巡检编排服务（供测试与调用方访问）。
func (m *Module) Patrol() *PatrolService {
	return m.patrol
}

// Start 执行服务启动自愈并启动定时盘库巡检 Cron 调度器。
func (m *Module) Start(ctx context.Context) (*RecoverySummary, error) {
	return m.patrol.Start(ctx)
}

// Stop 优雅停止 Cron、进行中的巡检与全部盘库后台任务，完整保留快照断点队列。
func (m *Module) Stop(ctx context.Context) {
	m.patrol.Stop(ctx)
}

// Meta 声明 insights 模块元数据与提供的能力（insights、export_dir）。
func (m *Module) Meta() module.ModuleMeta {
	return module.ModuleMeta{
		ID:                   "insights",
		Name:                 "盘库与治理",
		Version:              "0.2.0",
		Enabled:              true,
		Description:          "零流量云端目录树元数据快照、本地-云端离线比对、115 命名深度体检、SHA-1 查重空间洞察与定时巡检编排",
		RequiredCapabilities: []module.Capability{},
		ProvidedCapabilities: []module.Capability{module.CapInsights, module.CapExportDir},
	}
}

// RegisterRoutes 在 /api/v1/modules/insights 下挂载全部盘库治理 REST 路由（受管理员 Session 保护）。
// 严守云端只读审计红线：绝不暴露任何云端文件删除、移动、覆盖或重命名端点。
func (m *Module) RegisterRoutes(r chi.Router) {
	r.Get("/summary", m.handleSummary)

	// 云端元数据快照（断点续扫 / 取消 / SSE）
	r.Get("/snapshots", m.handleListSnapshots)
	r.Post("/snapshots", m.handleStartSnapshot)
	r.Get("/snapshots/{id}", m.handleGetSnapshot)
	r.Post("/snapshots/{id}/resume", m.handleResumeSnapshot)
	r.Post("/snapshots/{id}/cancel", m.handleCancelSnapshot)

	// 本地 vs 云端零流量离线比对与脱敏导出
	r.Get("/compares", m.handleListCompares)
	r.Post("/compares", m.handleStartCompare)
	r.Get("/compares/{id}", m.handleGetCompare)
	r.Get("/compares/{id}/items", m.handleListCompareItems)
	r.Get("/compares/{id}/export", m.handleExportCompare)
	r.Post("/compares/{id}/cancel", m.handleCancelCompare)

	// 115 命名兼容性深度体检与安全 POSIX 修复脚本（仅限本地体检导出）
	r.Get("/naming/audits", m.handleListNamingAudits)
	r.Post("/naming/audits", m.handleStartNamingAudit)
	r.Get("/naming/audits/{id}", m.handleGetNamingAudit)
	r.Get("/naming/audits/{id}/items", m.handleListNamingAuditItems)
	r.Get("/naming/audits/{id}/fix-script", m.handleNamingFixScript)

	// 云端 SHA-1 查重与目录容量/类别/冷热洞察（纯离线只读）
	r.Get("/storage/overview", m.handleStorageOverview)
	r.Get("/storage/duplicates", m.handleStorageDuplicates)
	r.Get("/storage/top-dirs", m.handleStorageTopDirs)
	r.Get("/storage/types", m.handleStorageTypes)
	r.Get("/storage/temperature", m.handleStorageTemperature)

	// 定时盘库巡检计划 CRUD 与执行记录
	r.Get("/patrols", m.handleListPatrols)
	r.Post("/patrols", m.handleCreatePatrol)
	r.Get("/patrols/runs", m.handleListPatrolRuns)
	r.Get("/patrols/{id}", m.handleGetPatrol)
	r.Put("/patrols/{id}", m.handleUpdatePatrol)
	r.Patch("/patrols/{id}", m.handleUpdatePatrol)
	r.Delete("/patrols/{id}", m.handleDeletePatrol)
	r.Post("/patrols/{id}/run", m.handleRunPatrol)
}

func (m *Module) handleSummary(w http.ResponseWriter, r *http.Request) {
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	sum, err := m.patrol.Summary(r.Context(), accountID)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// --- 云端元数据快照 ---

func (m *Module) handleListSnapshots(w http.ResponseWriter, r *http.Request) {
	if m.snapshots == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "snapshot service is not initialized")
		return
	}
	limit, offset, err := parseLimitOffset(r, 50, 200)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	q := r.URL.Query()
	items, err := m.snapshots.List(r.Context(), snapshot.ListFilter{
		AccountID: q.Get("account_id"),
		RootCID:   q.Get("root_cid"),
		Status:    q.Get("status"),
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) handleStartSnapshot(w http.ResponseWriter, r *http.Request) {
	if m.snapshots == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "snapshot service is not initialized")
		return
	}
	var in snapshot.StartInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	accountID := strings.TrimSpace(in.AccountID)
	if accountID == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "account_id is required")
		return
	}
	if err := m.checkAccountUpstreamReady(r.Context(), accountID); err != nil {
		writeInsightsError(w, err)
		return
	}
	snap, err := m.snapshots.Start(r.Context(), in)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"snapshot": snap})
}

func (m *Module) handleGetSnapshot(w http.ResponseWriter, r *http.Request) {
	if m.snapshots == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "snapshot service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	snap, err := m.snapshots.Get(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshot": snap})
}

func (m *Module) handleResumeSnapshot(w http.ResponseWriter, r *http.Request) {
	if m.snapshots == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "snapshot service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	existing, err := m.snapshots.Get(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	if err := m.checkAccountUpstreamReady(r.Context(), existing.AccountID); err != nil {
		writeInsightsError(w, err)
		return
	}
	snap, err := m.snapshots.Resume(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"snapshot": snap})
}

func (m *Module) handleCancelSnapshot(w http.ResponseWriter, r *http.Request) {
	if m.snapshots == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "snapshot service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	snap, err := m.snapshots.Cancel(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshot": snap})
}

// --- 本地 vs 云端零流量离线比对 ---

func (m *Module) handleListCompares(w http.ResponseWriter, r *http.Request) {
	if m.compares == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "compare service is not initialized")
		return
	}
	limit, offset, err := parseLimitOffset(r, 50, 200)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	q := r.URL.Query()
	items, err := m.compares.ListRuns(r.Context(), compare.ListRunsFilter{
		AccountID: q.Get("account_id"),
		Status:    q.Get("status"),
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) handleStartCompare(w http.ResponseWriter, r *http.Request) {
	if m.compares == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "compare service is not initialized")
		return
	}
	var in compare.StartInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	run, err := m.compares.Start(r.Context(), in)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"run": run})
}

func (m *Module) handleGetCompare(w http.ResponseWriter, r *http.Request) {
	if m.compares == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "compare service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	run, err := m.compares.GetRun(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

func (m *Module) handleListCompareItems(w http.ResponseWriter, r *http.Request) {
	if m.compares == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "compare service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	q := r.URL.Query()

	page, pageSize, err := parseStrictPageParams(r, 50)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	minSize, err := parseOptionalInt64(q.Get("min_size"), "min_size", true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}

	res, err := m.compares.ListItems(r.Context(), id, compare.ItemsFilter{
		Category: q.Get("category"),
		Search:   q.Get("search"),
		MinSize:  minSize,
		Page:     page,
		PageSize: pageSize,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) handleExportCompare(w http.ResponseWriter, r *http.Request) {
	if m.compares == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "compare service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	q := r.URL.Query()
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = compare.ExportFormatJSON
	}
	category := strings.TrimSpace(q.Get("category"))

	var buf bytes.Buffer
	if err := m.compares.ExportReport(r.Context(), id, format, category, &buf); err != nil {
		writeInsightsError(w, err)
		return
	}

	safeID := safeFilenameToken(id, "compare")
	ext := "json"
	contentType := "application/json; charset=utf-8"
	if format == compare.ExportFormatCSV {
		ext = "csv"
		contentType = "text/csv; charset=utf-8"
	}
	filename := fmt.Sprintf("115deck-compare-%s.%s", safeID, ext)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (m *Module) handleCancelCompare(w http.ResponseWriter, r *http.Request) {
	if m.compares == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "compare service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	run, err := m.compares.Cancel(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

// --- 115 命名兼容性深度体检与安全修复脚本 ---

func (m *Module) handleListNamingAudits(w http.ResponseWriter, r *http.Request) {
	if m.naming == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "naming audit service is not initialized")
		return
	}
	limit, offset, err := parseLimitOffset(r, 50, 200)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	q := r.URL.Query()
	items, err := m.naming.ListRuns(r.Context(), naming.ListRunsFilter{
		AccountID:  q.Get("account_id"),
		SourceType: q.Get("source_type"),
		Status:     q.Get("status"),
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) handleStartNamingAudit(w http.ResponseWriter, r *http.Request) {
	if m.naming == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "naming audit service is not initialized")
		return
	}
	var in naming.StartAuditInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	run, err := m.naming.StartAudit(r.Context(), in)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"run": run})
}

func (m *Module) handleGetNamingAudit(w http.ResponseWriter, r *http.Request) {
	if m.naming == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "naming audit service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	run, err := m.naming.GetRun(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

func (m *Module) handleListNamingAuditItems(w http.ResponseWriter, r *http.Request) {
	if m.naming == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "naming audit service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	q := r.URL.Query()

	page, pageSize, err := parseStrictPageParams(r, 50)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}

	severity := strings.TrimSpace(q.Get("severity"))
	if severity != "" && severity != naming.SeverityError && severity != naming.SeverityWarning {
		writeError(w, http.StatusBadRequest, "invalid_input", "severity must be 'error' or 'warning'")
		return
	}

	var fixablePtr *bool
	if rawFix := strings.TrimSpace(q.Get("fixable")); rawFix != "" {
		b, parseErr := strconv.ParseBool(rawFix)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "invalid_input", "fixable must be a boolean")
			return
		}
		fixablePtr = &b
	}

	res, err := m.naming.ListItems(r.Context(), id, naming.ItemsFilter{
		Severity: severity,
		RuleCode: strings.TrimSpace(q.Get("rule_code")),
		Fixable:  fixablePtr,
		Search:   q.Get("search"),
		Page:     page,
		PageSize: pageSize,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) handleNamingFixScript(w http.ResponseWriter, r *http.Request) {
	if m.naming == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "naming audit service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	script, err := m.naming.BuildFixScript(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}

	previewRaw := strings.TrimSpace(r.URL.Query().Get("preview"))
	if previewRaw == "1" || strings.EqualFold(previewRaw, "true") {
		writeJSON(w, http.StatusOK, script)
		return
	}

	ct := script.ContentType
	if ct == "" {
		ct = "text/x-shellscript; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", script.Filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(script.Script))
}

// --- 云端 SHA-1 查重与空间冷热洞察（纯离线只读） ---

func (m *Module) handleStorageOverview(w http.ResponseWriter, r *http.Request) {
	if m.storage == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "storage insights service is not initialized")
		return
	}
	q := r.URL.Query()
	minDupStr := strings.TrimSpace(q.Get("min_duplicate_size"))
	if minDupStr == "" {
		minDupStr = strings.TrimSpace(q.Get("min_size"))
	}
	minDup, err := parseOptionalInt64(minDupStr, "min_duplicate_size", true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	ov, err := m.storage.Overview(r.Context(), storage.OverviewQuery{
		AccountID:        q.Get("account_id"),
		RootCID:          q.Get("root_cid"),
		MinDuplicateSize: minDup,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ov)
}

func (m *Module) handleStorageDuplicates(w http.ResponseWriter, r *http.Request) {
	if m.storage == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "storage insights service is not initialized")
		return
	}
	q := r.URL.Query()
	page, pageSize, err := parseStrictPageParams(r, 20)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	minSize, err := parseOptionalInt64(q.Get("min_size"), "min_size", true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	res, err := m.storage.ListDuplicates(r.Context(), storage.DuplicatesQuery{
		AccountID: q.Get("account_id"),
		RootCID:   q.Get("root_cid"),
		Search:    q.Get("search"),
		MinSize:   minSize,
		Page:      page,
		PageSize:  pageSize,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) handleStorageTopDirs(w http.ResponseWriter, r *http.Request) {
	if m.storage == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "storage insights service is not initialized")
		return
	}
	q := r.URL.Query()
	maxDepth, err := parseOptionalInt(q.Get("max_depth"), "max_depth", false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	limit, err := parseOptionalInt(q.Get("limit"), "limit", false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	res, err := m.storage.TopDirs(r.Context(), storage.TopDirsQuery{
		AccountID: q.Get("account_id"),
		RootCID:   q.Get("root_cid"),
		ParentCID: q.Get("parent_cid"),
		MaxDepth:  maxDepth,
		Limit:     limit,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) handleStorageTypes(w http.ResponseWriter, r *http.Request) {
	if m.storage == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "storage insights service is not initialized")
		return
	}
	q := r.URL.Query()
	extLimit, err := parseOptionalInt(q.Get("ext_limit"), "ext_limit", false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	res, err := m.storage.TypeBreakdown(r.Context(), storage.TypeBreakdownQuery{
		AccountID: q.Get("account_id"),
		RootCID:   q.Get("root_cid"),
		ExtLimit:  extLimit,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) handleStorageTemperature(w http.ResponseWriter, r *http.Request) {
	if m.storage == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "storage insights service is not initialized")
		return
	}
	q := r.URL.Query()
	res, err := m.storage.TemperatureBreakdown(r.Context(), storage.TemperatureQuery{
		AccountID: q.Get("account_id"),
		RootCID:   q.Get("root_cid"),
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- 定时盘库巡检编排 ---

func (m *Module) handleListPatrols(w http.ResponseWriter, r *http.Request) {
	items, err := m.patrol.ListPatrols(r.Context(), ListPatrolsFilter{
		AccountID: r.URL.Query().Get("account_id"),
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) handleCreatePatrol(w http.ResponseWriter, r *http.Request) {
	var in CreatePatrolInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	patrol, err := m.patrol.CreatePatrol(r.Context(), in)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"patrol": patrol})
}

func (m *Module) handleGetPatrol(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	patrol, err := m.patrol.GetPatrol(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"patrol": patrol})
}

func (m *Module) handleUpdatePatrol(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in UpdatePatrolInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	patrol, err := m.patrol.UpdatePatrol(r.Context(), id, in)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"patrol": patrol})
}

func (m *Module) handleDeletePatrol(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := m.patrol.DeletePatrol(r.Context(), id); err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (m *Module) handleRunPatrol(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	sched, err := m.patrol.GetPatrol(r.Context(), id)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	if err := m.checkAccountUpstreamReady(r.Context(), sched.AccountID); err != nil {
		writeInsightsError(w, err)
		return
	}
	run, err := m.patrol.TriggerPatrol(r.Context(), id, TriggerManual)
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"run": run})
}

func (m *Module) handleListPatrolRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, pageSize, err := parseStrictPageParams(r, 20)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	res, err := m.patrol.ListPatrolRuns(r.Context(), ListPatrolRunsFilter{
		ScheduleID: q.Get("schedule_id"),
		AccountID:  q.Get("account_id"),
		Status:     q.Get("status"),
		Page:       page,
		PageSize:   pageSize,
	})
	if err != nil {
		writeInsightsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// checkAccountUpstreamReady 在发起涉及 115 上游请求的快照/巡检接口前执行轻量前置状态校验，
// 确保上游认证失效稳定返回 409 (upstream_auth_expired，严禁返回 401)，风控熔断或限流返回 429。
func (m *Module) checkAccountUpstreamReady(ctx context.Context, accountID string) error {
	if m.db != nil {
		var (
			status          string
			riskPausedUntil sql.NullString
		)
		err := m.db.QueryRowContext(ctx, `SELECT status, risk_paused_until FROM accounts WHERE id = ?`, accountID).
			Scan(&status, &riskPausedUntil)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrAccountNotFound
			}
			return fmt.Errorf("check account upstream status: %w", err)
		}

		if m.accounts != nil && m.accounts.RiskGuard() != nil {
			if circuitErr := m.accounts.RiskGuard().CheckCircuit(accountID); circuitErr != nil {
				return circuitErr
			}
		}

		if status == string(provider.StatusRiskPaused) {
			if !riskPausedUntil.Valid || strings.TrimSpace(riskPausedUntil.String) == "" {
				return risk.ErrCircuitOpen
			}
			if until := parseTS(riskPausedUntil.String); until.IsZero() || until.After(m.now().UTC()) {
				return risk.ErrCircuitOpen
			}
		}
		if status == string(provider.StatusAuthExpired) {
			return fmt.Errorf("%w: 115 account credentials expired; please re-authorize", provider.ErrAuthExpired)
		}
	} else if m.accounts != nil && m.accounts.RiskGuard() != nil {
		if circuitErr := m.accounts.RiskGuard().CheckCircuit(accountID); circuitErr != nil {
			return circuitErr
		}
	}

	if m.accounts != nil {
		if _, err := m.accounts.GetProvider(ctx, accountID); err != nil {
			return err
		}
	}
	return nil
}

// writeInsightsError 统一映射盘库治理领域错误与 115 上游错误码：
//   - 115 上游认证失效统一返回 409 (upstream_auth_expired)，严禁返回 401；
//   - 115 风控熔断或限流返回 429 (risk_circuit_open / upstream_rate_limited)；
//   - 并发任务冲突或状态冲突返回 409；参数错误返回 400；资源不存在返回 404。
func writeInsightsError(w http.ResponseWriter, err error) {
	msg := redact.Text(err.Error())
	switch {
	case errors.Is(err, provider.ErrAuthExpired):
		writeError(w, http.StatusConflict, "upstream_auth_expired", msg)
	case errors.Is(err, risk.ErrCircuitOpen):
		writeError(w, http.StatusTooManyRequests, "risk_circuit_open", msg)
	case errors.Is(err, provider.ErrRateLimited), errors.Is(err, provider.ErrCaptchaRequired):
		writeError(w, http.StatusTooManyRequests, "upstream_rate_limited", msg)
	case errors.Is(err, provider.ErrChannelNotConfigured):
		writeError(w, http.StatusConflict, "channel_not_configured", msg)
	case errors.Is(err, provider.ErrFallbackDisabled):
		writeError(w, http.StatusConflict, "fallback_disabled", msg)
	case errors.Is(err, snapshot.ErrSnapshotAlreadyRunning):
		writeError(w, http.StatusConflict, "snapshot_already_running", msg)
	case errors.Is(err, ErrPatrolAlreadyRunning):
		writeError(w, http.StatusConflict, "patrol_already_running", msg)
	case errors.Is(err, snapshot.ErrSnapshotNotRunning):
		writeError(w, http.StatusConflict, "snapshot_not_running", msg)
	case errors.Is(err, snapshot.ErrSnapshotNotResumable):
		writeError(w, http.StatusConflict, "snapshot_not_resumable", msg)
	case errors.Is(err, compare.ErrRunNotRunning):
		writeError(w, http.StatusConflict, "compare_not_running", msg)
	case errors.Is(err, naming.ErrAuditNotCompleted):
		writeError(w, http.StatusConflict, "naming_audit_not_completed", msg)
	case errors.Is(err, naming.ErrFixScriptLocalOnly):
		writeError(w, http.StatusBadRequest, "fix_script_local_only", msg)
	case errors.Is(err, ErrAccountNotFound),
		errors.Is(err, accounts.ErrAccountNotFound),
		errors.Is(err, snapshot.ErrAccountNotFound),
		errors.Is(err, compare.ErrAccountNotFound),
		errors.Is(err, snapshot.ErrSnapshotNotFound),
		errors.Is(err, compare.ErrRunNotFound),
		errors.Is(err, naming.ErrAuditNotFound),
		errors.Is(err, ErrPatrolNotFound),
		errors.Is(err, ErrPatrolRunNotFound):
		writeError(w, http.StatusNotFound, "not_found", msg)
	case errors.Is(err, snapshot.ErrInvalidInput),
		errors.Is(err, compare.ErrInvalidInput),
		errors.Is(err, compare.ErrUnsupportedFormat),
		errors.Is(err, naming.ErrInvalidInput),
		errors.Is(err, storage.ErrInvalidInput),
		errors.Is(err, ErrInvalidPatrol):
		writeError(w, http.StatusBadRequest, "invalid_input", msg)
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", msg)
	}
}

func parseLimitOffset(r *http.Request, defaultLimit, maxLimit int) (int, int, error) {
	q := r.URL.Query()
	limit := defaultLimit
	offset := 0

	hasLimit := strings.TrimSpace(q.Get("limit")) != ""
	hasOffset := strings.TrimSpace(q.Get("offset")) != ""

	if hasLimit {
		v, err := parseOptionalInt(q.Get("limit"), "limit", false)
		if err != nil {
			return 0, 0, err
		}
		limit = v
	}
	if hasOffset {
		v, err := parseOptionalInt(q.Get("offset"), "offset", true)
		if err != nil {
			return 0, 0, err
		}
		offset = v
	}

	// 兼容 page / page_size 分页参数（当未显式传 limit 时生效）。
	if !hasLimit && (strings.TrimSpace(q.Get("page")) != "" || strings.TrimSpace(q.Get("page_size")) != "") {
		page, pageSize, err := parseStrictPageParams(r, defaultLimit)
		if err != nil {
			return 0, 0, err
		}
		limit = pageSize
		if !hasOffset {
			offset = (page - 1) * pageSize
		}
	}

	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset, nil
}

func parseStrictPageParams(r *http.Request, defaultSize int) (int, int, error) {
	q := r.URL.Query()
	page := 1
	pageSize := defaultSize
	if raw := strings.TrimSpace(q.Get("page")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return 0, 0, errors.New("query parameter 'page' must be a positive integer")
		}
		page = v
	}
	if raw := strings.TrimSpace(q.Get("page_size")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return 0, 0, errors.New("query parameter 'page_size' must be a positive integer")
		}
		pageSize = v
	}
	return page, pageSize, nil
}

func parseOptionalInt(raw, name string, allowZero bool) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	v, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, fmt.Errorf("query parameter %q must be an integer", name)
	}
	if allowZero {
		if v < 0 {
			return 0, fmt.Errorf("query parameter %q must be >= 0", name)
		}
	} else {
		if v <= 0 {
			return 0, fmt.Errorf("query parameter %q must be > 0", name)
		}
	}
	return v, nil
}

func parseOptionalInt64(raw, name string, allowZero bool) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("query parameter %q must be an integer", name)
	}
	if allowZero {
		if v < 0 {
			return 0, fmt.Errorf("query parameter %q must be >= 0", name)
		}
	} else {
		if v <= 0 {
			return 0, fmt.Errorf("query parameter %q must be > 0", name)
		}
	}
	return v, nil
}

func safeFilenameToken(raw, fallback string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return fallback
	}
	if len(out) > 36 {
		out = out[:36]
	}
	return out
}

func decodeJSON(r *http.Request, dst any) error {
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}
