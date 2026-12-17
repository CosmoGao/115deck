package syncmod

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/module"
)

// Module 实现单向增量同步模块的 DeckModule 注册契约与 REST 路由。
type Module struct {
	scheduler *Scheduler
}

// NewModule 创建同步模块 DeckModule。
func NewModule(scheduler *Scheduler) *Module {
	return &Module{scheduler: scheduler}
}

// Scheduler 返回底层同步持久化调度器。
func (m *Module) Scheduler() *Scheduler {
	return m.scheduler
}

// Meta 声明 sync 模块元数据与 upload 能力。
func (m *Module) Meta() module.ModuleMeta {
	return module.ModuleMeta{
		ID:                   "sync",
		Name:                 "单向增量同步",
		Version:              "0.1.0",
		Enabled:              true,
		Description:          "面向 :ro 只读源盘的低风控单向大文件优先增量秒传与分片续传同步引擎",
		RequiredCapabilities: []module.Capability{module.CapUpload},
		ProvidedCapabilities: []module.Capability{module.CapUpload},
	}
}

// RegisterRoutes 在 /api/v1/modules/sync 下挂载任务、批次、队列、冲突/命名清单与只读探测路由。
// 严格遵循只增不删红线：严禁暴露任何覆盖或删除 115 远端文件的路由。
func (m *Module) RegisterRoutes(r chi.Router) {
	r.Get("/summary", m.handleSummary)
	r.Get("/exclude-defaults", m.handleExcludeDefaults)
	r.Get("/probe-source", m.handleProbeSourceGet)
	r.Post("/probe-source", m.handleProbeSourcePost)

	r.Get("/jobs", m.handleListJobs)
	r.Post("/jobs", m.handleCreateJob)
	r.Get("/jobs/{id}", m.handleGetJob)
	r.Put("/jobs/{id}", m.handleUpdateJob)
	r.Patch("/jobs/{id}", m.handleUpdateJob)
	r.Delete("/jobs/{id}", m.handleDeleteJob)
	r.Post("/jobs/{id}/run", m.handleTriggerJob)
	r.Post("/jobs/{id}/pause", m.handlePauseJob)
	r.Post("/jobs/{id}/cancel", m.handleCancelJob)
	r.Get("/jobs/{id}/files", m.handleListJobFiles)

	r.Get("/runs", m.handleListRuns)
	r.Get("/runs/{id}", m.handleGetRun)

	r.Get("/files", m.handleListFiles)

	r.Get("/issues", m.handleListIssues)
	r.Post("/issues/{id}/acknowledge", m.handleAcknowledgeIssue)
}

func (m *Module) handleSummary(w http.ResponseWriter, r *http.Request) {
	sum, err := m.scheduler.Summary(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to query sync summary")
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (m *Module) handleExcludeDefaults(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, GetExcludeDefaults())
}

func (m *Module) handleProbeSourceGet(w http.ResponseWriter, r *http.Request) {
	targetPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if targetPath == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "query parameter 'path' is required")
		return
	}
	writeJSON(w, http.StatusOK, CheckSourceMount(targetPath))
}

func (m *Module) handleProbeSourcePost(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	if strings.TrimSpace(body.Path) == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "field 'path' is required")
		return
	}
	writeJSON(w, http.StatusOK, CheckSourceMount(body.Path))
}

func (m *Module) handleListJobs(w http.ResponseWriter, r *http.Request) {
	items, err := m.scheduler.ListJobs(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list sync jobs")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	var in CreateJobInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	job, err := m.scheduler.CreateJob(r.Context(), in)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidJob), errors.Is(err, ErrUnsupportedConflictPolicy):
			writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to create sync job")
		}
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"job": job})
}

func (m *Module) handleGetJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	job, err := m.scheduler.GetJob(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrJobNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "sync job not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to get sync job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"job":                   job,
		"default_exclude_rules": GetExcludeDefaults(),
	})
}

func (m *Module) handleUpdateJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in UpdateJobInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	job, err := m.scheduler.UpdateJob(r.Context(), id, in)
	if err != nil {
		switch {
		case errors.Is(err, ErrJobNotFound):
			writeError(w, http.StatusNotFound, "not_found", "sync job not found")
		case errors.Is(err, ErrInvalidJob), errors.Is(err, ErrUnsupportedConflictPolicy):
			writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to update sync job")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

func (m *Module) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := m.scheduler.DeleteJob(r.Context(), id); err != nil {
		if errors.Is(err, ErrJobNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "sync job not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete sync job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (m *Module) handleTriggerJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	run, err := m.scheduler.TriggerJob(r.Context(), id, TriggerManual)
	if err != nil {
		switch {
		case errors.Is(err, ErrJobNotFound):
			writeError(w, http.StatusNotFound, "not_found", "sync job not found")
		case errors.Is(err, ErrJobAlreadyRunning):
			writeError(w, http.StatusConflict, "job_already_running", "sync job is already running")
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to trigger sync job")
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"run": run})
}

func (m *Module) handlePauseJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := m.scheduler.PauseJob(id); err != nil {
		if errors.Is(err, ErrJobNotRunning) {
			writeError(w, http.StatusConflict, "job_not_running", "sync job is not running")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to pause sync job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "pausing"})
}

func (m *Module) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := m.scheduler.CancelJob(id); err != nil {
		if errors.Is(err, ErrJobNotRunning) {
			writeError(w, http.StatusConflict, "job_not_running", "sync job is not running")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to cancel sync job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "cancelling"})
}

func (m *Module) handleListRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, pageSize := parsePageParams(r, 20)
	items, total, err := m.scheduler.ListRuns(r.Context(), q.Get("job_id"), q.Get("status"), page, pageSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list sync runs")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

func (m *Module) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	run, err := m.scheduler.GetRun(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "sync run not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to get sync run")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

func (m *Module) handleListJobFiles(w http.ResponseWriter, r *http.Request) {
	jobID := chi.URLParam(r, "id")
	q := r.URL.Query()
	page, pageSize := parsePageParams(r, 50)
	items, total, err := m.scheduler.ListFiles(r.Context(), jobID, q.Get("state"), q.Get("search"), page, pageSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list sync files")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

func (m *Module) handleListFiles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, pageSize := parsePageParams(r, 50)
	items, total, err := m.scheduler.ListFiles(r.Context(), q.Get("job_id"), q.Get("state"), q.Get("search"), page, pageSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list sync files")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

func (m *Module) handleListIssues(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, pageSize := parsePageParams(r, 50)
	incAck := strings.EqualFold(q.Get("include_acknowledged"), "true") || q.Get("include_acknowledged") == "1"
	items, total, err := m.scheduler.ListIssues(r.Context(), q.Get("job_id"), q.Get("type"), incAck, page, pageSize)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list sync issues")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}

func (m *Module) handleAcknowledgeIssue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	item, err := m.scheduler.AcknowledgeIssue(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrIssueNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "sync issue not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to acknowledge sync issue")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"issue": item})
}

func parsePageParams(r *http.Request, defaultSize int) (int, int) {
	page := 1
	pageSize := defaultSize
	if v := strings.TrimSpace(r.URL.Query().Get("page")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			page = n
		}
	}
	if v := strings.TrimSpace(r.URL.Query().Get("page_size")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			pageSize = n
		}
	}
	return page, pageSize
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
