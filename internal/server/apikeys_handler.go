package server

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/redact"
)

func (s *Server) mountAPIKeyRoutes(r chi.Router) {
	r.Get("/api-keys", s.handleListAPIKeys)
	r.Post("/api-keys", s.handleCreateAPIKey)
	r.Patch("/api-keys/{id}", s.handleUpdateAPIKeyPermissions)
	r.Post("/api-keys/{id}/revoke", s.handleRevokeAPIKey)
	r.Delete("/api-keys/{id}", s.handleDeleteAPIKey)
}

func (s *Server) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	if s.opts.Auth == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "auth_unavailable", "auth service is not configured")
		return
	}
	items, err := s.opts.Auth.ListAPIKeys(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to list api keys")
		return
	}
	if items == nil {
		items = []authweb.APIKeyView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	if s.opts.Auth == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "auth_unavailable", "auth service is not configured")
		return
	}
	// 授权范围和 fileops_grant 一并交给鉴权服务在签发事务内校验。
	var in authweb.CreateAPIKeyInput
	if err := decodeJSONBody(r, &in); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	view, secretKey, err := s.opts.Auth.CreateAPIKey(r.Context(), in)
	if err != nil {
		writeAPIKeyError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"api_key":    view,
		"secret_key": secretKey,
	})
}

func (s *Server) handleUpdateAPIKeyPermissions(w http.ResponseWriter, r *http.Request) {
	if s.opts.Auth == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "auth_unavailable", "auth service is not configured")
		return
	}
	var in authweb.APIKeyPermissions
	if err := decodeJSONBody(r, &in); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	view, err := s.opts.Auth.UpdateAPIKeyPermissions(r.Context(), chi.URLParam(r, "id"), in)
	if err != nil {
		writeAPIKeyError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"api_key": view})
}

func (s *Server) handleRevokeAPIKey(w http.ResponseWriter, r *http.Request) {
	if s.opts.Auth == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "auth_unavailable", "auth service is not configured")
		return
	}
	id := chi.URLParam(r, "id")
	view, err := s.opts.Auth.RevokeAPIKey(r.Context(), id)
	if err != nil {
		writeAPIKeyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"api_key": view})
}

func (s *Server) handleDeleteAPIKey(w http.ResponseWriter, r *http.Request) {
	if s.opts.Auth == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "auth_unavailable", "auth service is not configured")
		return
	}
	id := chi.URLParam(r, "id")
	if err := s.opts.Auth.DeleteAPIKey(r.Context(), id); err != nil {
		writeAPIKeyError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeAPIKeyError(w http.ResponseWriter, err error) {
	msg := redact.Text(err.Error())
	switch {
	case errors.Is(err, authweb.ErrAPIKeyNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", msg)
	case errors.Is(err, authweb.ErrAPIKeyInactive):
		writeAPIError(w, http.StatusConflict, "api_key_inactive", msg)
	case errors.Is(err, authweb.ErrInvalidInput), errors.Is(err, authweb.ErrInvalidScope):
		writeAPIError(w, http.StatusBadRequest, "invalid_input", msg)
	default:
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "api key operation failed")
	}
}
