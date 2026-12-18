package offline

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/module"
	offlinesvc "github.com/CosmoGao/115deck/internal/offline"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
)

// Module 实现 115Deck v0.3 离线下载编排（offline）DeckModule 注册契约与 REST API 路由处理器。
// 严格坚守云端零删改红线：仅支持提交、只读配额/远端列表查询、本地历史查询与仅删本地记录，
// 严禁声明或暴露任何删除、清空、覆盖或重命名 115 云端任务或云端文件的端点。
type Module struct {
	svc *offlinesvc.Service
}

var _ module.DeckModule = (*Module)(nil)

// NewModule 装配 offline DeckModule。
func NewModule(svc *offlinesvc.Service) *Module {
	return &Module{svc: svc}
}

// Service 返回底层离线下载编排领域服务实例（供服务端装配与 MCP/测试复用）。
func (m *Module) Service() *offlinesvc.Service {
	return m.svc
}

// Start 启动底层离线下载低频远端状态同步轮询器。
func (m *Module) Start(ctx context.Context) error {
	if m.svc == nil {
		return nil
	}
	return m.svc.Start(ctx)
}

// Stop 优雅排空并停止底层离线下载后台轮询器。
func (m *Module) Stop(ctx context.Context) {
	if m.svc == nil {
		return
	}
	m.svc.Stop(ctx)
}

// Meta 声明 offline 模块元数据与能力契约。
func (m *Module) Meta() module.ModuleMeta {
	return module.ModuleMeta{
		ID:                   "offline",
		Name:                 "离线下载编排",
		Version:              "0.3.0",
		Enabled:              true,
		Description:          "115 离线下载与转存链接提交、低频风控保护远端进度同步与脱敏通知（严格云端零删改）",
		RequiredCapabilities: []module.Capability{module.CapOfflineTask},
		ProvidedCapabilities: []module.Capability{module.CapOfflineTask},
	}
}

// RegisterRoutes 在 /api/v1/modules/offline 下挂载全部离线下载编排 REST 路由。
// 注意：DELETE /tasks/{id} 严格仅删除本地 SQLite 编排记录，绝不触碰 115 云端。
func (m *Module) RegisterRoutes(r chi.Router) {
	r.Get("/summary", m.handleSummary)
	r.Get("/quota", m.handleQuota)
	r.Get("/tasks", m.handleListTasks)
	r.Post("/tasks", m.handleSubmitTasks)
	r.Get("/tasks/{id}", m.handleGetTask)
	r.Delete("/tasks/{id}", m.handleDeleteLocalTask)
	r.Get("/remote-tasks", m.handleListRemoteTasks)
	r.Post("/sync-remote", m.handleSyncRemote)
}

func (m *Module) handleSummary(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "offline service is not initialized")
		return
	}
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	sum, err := m.svc.Summary(r.Context(), accountID)
	if err != nil {
		writeOfflineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (m *Module) handleQuota(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "offline service is not initialized")
		return
	}
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	if accountID == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "query parameter 'account_id' is required")
		return
	}
	quota, err := m.svc.GetQuota(r.Context(), accountID)
	if err != nil {
		writeOfflineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, quota)
}

func (m *Module) handleListTasks(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "offline service is not initialized")
		return
	}
	q := r.URL.Query()
	page, pageSize, err := parsePageParams(r, offlinesvc.DefaultPageSize, offlinesvc.MaxPageSize)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	status := strings.TrimSpace(q.Get("status"))
	if status != "" && !offlinesvc.ValidStatus(status) {
		writeError(w, http.StatusBadRequest, "invalid_input", "query parameter 'status' is invalid")
		return
	}
	res, err := m.svc.ListTasks(r.Context(), offlinesvc.ListTasksFilter{
		AccountID: strings.TrimSpace(q.Get("account_id")),
		Status:    status,
		Page:      page,
		PageSize:  pageSize,
	})
	if err != nil {
		writeOfflineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *Module) handleSubmitTasks(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "offline service is not initialized")
		return
	}
	var in offlinesvc.SubmitInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", "invalid JSON request body")
		return
	}
	res, err := m.svc.SubmitTasks(r.Context(), in)
	if err != nil {
		writeOfflineError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (m *Module) handleGetTask(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "offline service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	task, err := m.svc.GetTask(r.Context(), id)
	if err != nil {
		writeOfflineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

// handleDeleteLocalTask 严格仅删除本地 SQLite offline_tasks 编排记录，绝不向 115 上游发出任何删除请求。
func (m *Module) handleDeleteLocalTask(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "offline service is not initialized")
		return
	}
	id := chi.URLParam(r, "id")
	if err := m.svc.DeleteLocalTask(r.Context(), id); err != nil {
		writeOfflineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"local_only": true,
	})
}

func (m *Module) handleListRemoteTasks(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "offline service is not initialized")
		return
	}
	q := r.URL.Query()
	accountID := strings.TrimSpace(q.Get("account_id"))
	if accountID == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "query parameter 'account_id' is required")
		return
	}
	page := 1
	if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
		v, err := strconv.Atoi(rawPage)
		if err != nil || v <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_input", "query parameter 'page' must be a positive integer")
			return
		}
		page = v
	}
	res, err := m.svc.ListRemoteTasks(r.Context(), accountID, page)
	if err != nil {
		writeOfflineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type syncRemoteRequest struct {
	AccountID string `json:"account_id"`
}

func (m *Module) handleSyncRemote(w http.ResponseWriter, r *http.Request) {
	if m.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "offline service is not initialized")
		return
	}
	var req syncRemoteRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_input", "invalid JSON request body")
		return
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" {
		accountID = strings.TrimSpace(r.URL.Query().Get("account_id"))
	}
	if accountID == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "account_id is required")
		return
	}
	res, err := m.svc.SyncAccount(r.Context(), accountID)
	if err != nil {
		writeOfflineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// writeOfflineError 统一映射离线编排领域错误与 115 上游错误码：
//   - 上游认证过期返回 409 upstream_auth_expired（严禁返回 401）；
//   - 风控熔断或限流返回 429；
//   - 能力不支持返回 409 unsupported_capability；
//   - 非法链接/入参返回 400 invalid_input（批量校验附带脱敏逐条明细）。
func writeOfflineError(w http.ResponseWriter, err error) {
	msg := redact.Text(err.Error())

	var valErr *offlinesvc.ValidationError
	if errors.As(err, &valErr) {
		payload := map[string]any{
			"code":    "invalid_input",
			"message": redact.Text(valErr.Error()),
		}
		if len(valErr.Items) > 0 {
			payload["items"] = valErr.Items
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": payload})
		return
	}

	switch {
	case errors.Is(err, provider.ErrAuthExpired):
		writeError(w, http.StatusConflict, "upstream_auth_expired", msg)
	case errors.Is(err, risk.ErrCircuitOpen):
		writeError(w, http.StatusTooManyRequests, "risk_circuit_open", msg)
	case errors.Is(err, provider.ErrRateLimited), errors.Is(err, provider.ErrCaptchaRequired):
		writeError(w, http.StatusTooManyRequests, "upstream_rate_limited", msg)
	case errors.Is(err, provider.ErrUnsupportedCapability):
		writeError(w, http.StatusConflict, "unsupported_capability", msg)
	case errors.Is(err, provider.ErrChannelNotConfigured):
		writeError(w, http.StatusConflict, "channel_not_configured", msg)
	case errors.Is(err, provider.ErrFallbackDisabled):
		writeError(w, http.StatusConflict, "fallback_disabled", msg)
	case errors.Is(err, provider.ErrOpenAPIUnavailable):
		writeError(w, http.StatusServiceUnavailable, "upstream_unavailable", msg)
	case errors.Is(err, offlinesvc.ErrAccountNotFound),
		errors.Is(err, accounts.ErrAccountNotFound),
		errors.Is(err, offlinesvc.ErrTaskNotFound):
		writeError(w, http.StatusNotFound, "not_found", msg)
	case errors.Is(err, offlinesvc.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_input", msg)
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", msg)
	}
}

func parsePageParams(r *http.Request, defaultSize, maxSize int) (int, int, error) {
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
		if v > maxSize {
			v = maxSize
		}
		pageSize = v
	}
	return page, pageSize, nil
}

func decodeJSON(r *http.Request, dst any) error {
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// 拒绝尾随多余 JSON 内容。
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

func decodeOptionalJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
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
