package downloadmod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/module"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
)

// Module 实现 115Deck v0.3 校验补全下载（download）DeckModule 注册契约、生命周期代理与 REST 路由。
// 严守独立 /downloads 物理路径隔离、防静默覆盖与云端零删改红线。
type Module struct {
	svc *download.Service
}

// NewModule 创建 download 功能模块实例。
func NewModule(svc *download.Service) *Module {
	return &Module{svc: svc}
}

// Service 返回底层下载引擎服务（供模块装配、MCP 或测试直接访问）。
func (m *Module) Service() *download.Service {
	return m.svc
}

// Start 执行下载服务启动自愈（将残留 running 任务复位为 interrupted，保留 .115deck.part 断点）。
func (m *Module) Start(ctx context.Context) (*download.RecoverySummary, error) {
	if m.svc == nil {
		return &download.RecoverySummary{}, nil
	}
	return m.svc.Start(ctx)
}

// Stop 优雅排空所有运行中的补全下载任务并保留断点。
func (m *Module) Stop(ctx context.Context) {
	if m.svc != nil {
		m.svc.Stop(ctx)
	}
}

// Meta 声明 download 模块元数据与能力（download_url）。
func (m *Module) Meta() module.ModuleMeta {
	return module.ModuleMeta{
		ID:                   "download",
		Name:                 "校验补全下载",
		Version:              "0.3.0",
		Enabled:              true,
		Description:          "基于独立 /downloads 物理隔离卷的低风控 Range 断点续传与全量 SHA-1 校验补全下载引擎",
		RequiredCapabilities: []module.Capability{module.CapDownloadURL},
		ProvidedCapabilities: []module.Capability{module.CapDownloadURL},
	}
}

// RegisterRoutes 在 /api/v1/modules/download 下挂载全部补全下载 REST 路由。
func (m *Module) RegisterRoutes(r chi.Router) {
	r.Get("/summary", m.handleSummary)
	r.Get("/storage-status", m.handleStorageStatus)

	r.Get("/tasks", m.handleListTasks)
	r.Post("/tasks", m.handleCreateTask)
	r.Get("/tasks/{id}", m.handleGetTask)
	r.Get("/tasks/{id}/items", m.handleListTaskItems)
	r.Post("/tasks/{id}/pause", m.handlePauseTask)
	r.Post("/tasks/{id}/resume", m.handleResumeTask)
	r.Post("/tasks/{id}/cancel", m.handleCancelTask)
	r.Delete("/tasks/{id}", m.handleDeleteTask)
}

func (m *Module) handleSummary(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	sum, err := m.svc.Summary(r.Context(), accountID)
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (m *Module) handleStorageStatus(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	st := m.svc.InspectStorage(r.Context())
	writeJSON(w, http.StatusOK, st)
}

func (m *Module) handleListTasks(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	limit, offset, err := parseLimitOffset(r, 50, 200)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	q := r.URL.Query()
	items, total, err := m.svc.ListTasks(r.Context(), download.ListTasksFilter{
		AccountID: q.Get("account_id"),
		Status:    q.Get("status"),
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"total": total,
	})
}

func (m *Module) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	var in download.CreateTaskInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	task, err := m.svc.CreateTask(r.Context(), in)
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": task})
}

func (m *Module) handleGetTask(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	task, err := m.svc.GetTask(r.Context(), id)
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (m *Module) handleListTaskItems(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	page, pageSize, err := parseItemPageParams(r, 50, 200)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	q := r.URL.Query()
	res, err := m.svc.ListItems(r.Context(), id, download.ListItemsFilter{
		Status:   q.Get("status"),
		Search:   q.Get("search"),
		Page:     page,
		PageSize: pageSize,
	})
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) handlePauseTask(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	task, err := m.svc.PauseTask(r.Context(), id)
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (m *Module) handleResumeTask(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	task, err := m.svc.ResumeTask(r.Context(), id)
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (m *Module) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	task, err := m.svc.CancelTask(r.Context(), id)
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (m *Module) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	cleanupPart := false
	if raw := strings.TrimSpace(r.URL.Query().Get("cleanup_part")); raw != "" {
		b, parseErr := strconv.ParseBool(raw)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "invalid_input", "query parameter 'cleanup_part' must be a boolean")
			return
		}
		cleanupPart = b
	}
	res, err := m.svc.DeleteTask(r.Context(), id, cleanupPart)
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 res.Deleted,
		"local_only":         res.LocalOnly,
		"cleaned_part_files": res.CleanedPartFiles,
	})
}

// writeDownloadError 严格按照仓库错误码规范映射下载领域与 115 上游错误：
//   - 上游认证过期统一返回 409 upstream_auth_expired（严禁 401）；
//   - 风控熔断或限流返回 429；
//   - 路径隔离违例返回 400 path_isolation_violation；
//   - 未配置下载目录返回 409 download_dir_not_configured。
func writeDownloadError(w http.ResponseWriter, err error) {
	msg := redact.Text(err.Error())
	switch {
	case errors.Is(err, provider.ErrAuthExpired):
		writeError(w, http.StatusConflict, "upstream_auth_expired", msg)
	case errors.Is(err, risk.ErrCircuitOpen):
		writeError(w, http.StatusTooManyRequests, "risk_circuit_open", msg)
	case errors.Is(err, provider.ErrRateLimited), errors.Is(err, provider.ErrCaptchaRequired):
		writeError(w, http.StatusTooManyRequests, "upstream_rate_limited", msg)
	case errors.Is(err, download.ErrPathIsolationViolation):
		writeError(w, http.StatusBadRequest, "path_isolation_violation", msg)
	case errors.Is(err, download.ErrDownloadDirNotConfigured):
		writeError(w, http.StatusConflict, "download_dir_not_configured", msg)
	case errors.Is(err, download.ErrDownloadDirReadOnly):
		writeError(w, http.StatusConflict, "download_dir_read_only", msg)
	case errors.Is(err, download.ErrDownloadDirUnavailable):
		writeError(w, http.StatusConflict, "download_dir_unavailable", msg)
	case errors.Is(err, provider.ErrChannelNotConfigured):
		writeError(w, http.StatusConflict, "channel_not_configured", msg)
	case errors.Is(err, provider.ErrFallbackDisabled):
		writeError(w, http.StatusConflict, "fallback_disabled", msg)
	case errors.Is(err, provider.ErrUnsupportedCapability):
		writeError(w, http.StatusConflict, "capability_unsupported", msg)
	case errors.Is(err, download.ErrTaskAlreadyRunning):
		writeError(w, http.StatusConflict, "task_already_running", msg)
	case errors.Is(err, download.ErrTaskNotRunning):
		writeError(w, http.StatusConflict, "task_not_running", msg)
	case errors.Is(err, download.ErrTaskNotResumable):
		writeError(w, http.StatusConflict, "task_not_resumable", msg)
	case errors.Is(err, download.ErrTaskNotCancellable):
		writeError(w, http.StatusConflict, "task_not_cancellable", msg)
	case errors.Is(err, download.ErrTaskRunning):
		writeError(w, http.StatusConflict, "task_running", msg)
	case errors.Is(err, download.ErrTaskNotFound),
		errors.Is(err, download.ErrCompareRunNotFound),
		errors.Is(err, download.ErrAccountNotFound),
		errors.Is(err, accounts.ErrAccountNotFound):
		writeError(w, http.StatusNotFound, "not_found", msg)
	case errors.Is(err, download.ErrInvalidInput),
		errors.Is(err, download.ErrUnsupportedConflictPolicy):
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

func parseItemPageParams(r *http.Request, defaultSize, maxSize int) (int, int, error) {
	q := r.URL.Query()
	hasPage := strings.TrimSpace(q.Get("page")) != "" || strings.TrimSpace(q.Get("page_size")) != ""
	hasLimit := strings.TrimSpace(q.Get("limit")) != "" || strings.TrimSpace(q.Get("offset")) != ""
	if !hasPage && hasLimit {
		limit, offset, err := parseLimitOffset(r, defaultSize, maxSize)
		if err != nil {
			return 0, 0, err
		}
		return (offset / limit) + 1, limit, nil
	}
	page, pageSize, err := parseStrictPageParams(r, defaultSize)
	if err != nil {
		return 0, 0, err
	}
	if pageSize > maxSize {
		pageSize = maxSize
	}
	return page, pageSize, nil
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
