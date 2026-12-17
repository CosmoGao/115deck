package notify

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/module"
)

// Module 实现通知告警模块的 DeckModule 注册契约与 REST 路由。
type Module struct {
	service *Service
}

// NewModule 创建通知告警 DeckModule。
func NewModule(svc *Service) *Module {
	return &Module{service: svc}
}

// Service 返回底层通知服务实例。
func (m *Module) Service() *Service {
	return m.service
}

// Meta 声明 notify 模块元数据与提供的 notify 能力。
func (m *Module) Meta() module.ModuleMeta {
	return module.ModuleMeta{
		ID:                   "notify",
		Name:                 "通知告警",
		Version:              "0.1.0",
		Enabled:              true,
		Description:          "飞书机器人与通用 Webhook 脱敏告警通知引擎",
		RequiredCapabilities: []module.Capability{},
		ProvidedCapabilities: []module.Capability{module.CapNotify},
	}
}

// RegisterRoutes 在 /api/v1/modules/notify 下挂载渠道 CRUD 与测试发送路由。
func (m *Module) RegisterRoutes(r chi.Router) {
	r.Get("/channels", m.handleListChannels)
	r.Post("/channels", m.handleCreateChannel)
	r.Get("/channels/{id}", m.handleGetChannel)
	r.Put("/channels/{id}", m.handleUpdateChannel)
	r.Patch("/channels/{id}", m.handleUpdateChannel)
	r.Delete("/channels/{id}", m.handleDeleteChannel)
	r.Post("/channels/{id}/test", m.handleTestChannel)
}

func (m *Module) handleListChannels(w http.ResponseWriter, r *http.Request) {
	items, err := m.service.ListChannels(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list notification channels")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	var in CreateChannelInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	view, err := m.service.CreateChannel(r.Context(), in)
	if err != nil {
		if errors.Is(err, ErrInvalidChannel) {
			writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to create notification channel")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"channel": view})
}

func (m *Module) handleGetChannel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	view, err := m.service.GetChannel(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrChannelNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "notification channel not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to get notification channel")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": view})
}

func (m *Module) handleUpdateChannel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in UpdateChannelInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	view, err := m.service.UpdateChannel(r.Context(), id, in)
	if err != nil {
		switch {
		case errors.Is(err, ErrChannelNotFound):
			writeError(w, http.StatusNotFound, "not_found", "notification channel not found")
		case errors.Is(err, ErrInvalidChannel):
			writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to update notification channel")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": view})
}

func (m *Module) handleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := m.service.DeleteChannel(r.Context(), id); err != nil {
		if errors.Is(err, ErrChannelNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "notification channel not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete notification channel")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (m *Module) handleTestChannel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	res, err := m.service.SendTest(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrChannelNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "notification channel not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to send test notification")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res})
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
