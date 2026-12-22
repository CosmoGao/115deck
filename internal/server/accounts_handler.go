package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/server/fileopsapi"
)

func (s *Server) mountAccountRoutes(r chi.Router) {
	if s.opts.Accounts == nil {
		return
	}
	r.Route("/accounts", func(ar chi.Router) {
		// 只读账号摘要与目录浏览（ScopeRead；非 Admin Session 强制擦除 app_id）。
		ar.Group(func(rr chi.Router) {
			if s.opts.Auth != nil {
				rr.Use(s.opts.Auth.RequireScope(authweb.ScopeRead))
			}
			rr.Get("/", s.handleListAccounts)
			rr.Get("/{id}", s.handleGetAccount)
			rr.Get("/{id}/dirs", s.handleListAccountDirs)
			rr.Get("/{id}/files/{file_id}", s.handleInspectFile)
		})

		// 受控探活（ScopeOperate；非 Admin Session 返回中同样擦除 app_id）。
		ar.Group(func(or chi.Router) {
			if s.opts.Auth != nil {
				or.Use(s.opts.Auth.RequireScope(authweb.ScopeOperate))
			}
			or.Post("/{id}/probe", s.handleProbeAccount)
		})

		// 账号凭据与路由高敏管理（Admin Session 独占；任何 API Key 均返 403 admin_session_required）。
		ar.Group(func(adminR chi.Router) {
			if s.opts.Auth != nil {
				adminR.Use(s.opts.Auth.RequireAdminSession)
			}
			adminR.Post("/", s.handleCreateAccount)
			adminR.Put("/{id}", s.handleUpdateAccount)
			adminR.Patch("/{id}", s.handleUpdateAccount)
			adminR.Delete("/{id}", s.handleDeleteAccount)

			adminR.Put("/{id}/routing", s.handleUpdateAccountRouting)
			adminR.Post("/{id}/openapi/qr/start", s.handleStartOpenAPIQR)
			adminR.Get("/{id}/openapi/qr/status", s.handlePollOpenAPIQR)
			adminR.Delete("/{id}/openapi/qr", s.handleCancelOpenAPIQR)

			adminR.Post("/{id}/cookie/qr/start", s.handleStartCookieQR)
			adminR.Get("/{id}/cookie/qr/status", s.handlePollCookieQR)
			adminR.Post("/{id}/cookie/import", s.handleImportCookie)

			adminR.Post("/{id}/resume-risk", s.handleResumeAccountRisk)
		})
	})
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	items, err := s.opts.Accounts.ListAccounts(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to list accounts")
		return
	}
	for i := range items {
		items[i] = sanitizeAccountViewForRequest(r, items[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var in accounts.CreateAccountInput
	if err := decodeJSONBody(r, &in); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	view, err := s.opts.Accounts.CreateAccount(r.Context(), in)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"account": view})
}

func (s *Server) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	view, err := s.opts.Accounts.GetAccount(r.Context(), id)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	sanitized := sanitizeAccountViewForRequest(r, *view)
	writeJSON(w, http.StatusOK, map[string]any{"account": sanitized})
}

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in accounts.UpdateAccountInput
	if err := decodeJSONBody(r, &in); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	view, err := s.opts.Accounts.UpdateAccount(r.Context(), id, in)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": view})
}

func (s *Server) handleUpdateAccountRouting(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var body struct {
		RoutingMode         *provider.RoutingMode `json:"routing_mode"`
		AllowCookieFallback *bool                 `json:"allow_cookie_fallback"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	if body.RoutingMode == nil && body.AllowCookieFallback == nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_input", "routing_mode or allow_cookie_fallback is required")
		return
	}
	view, err := s.opts.Accounts.UpdateAccount(r.Context(), id, accounts.UpdateAccountInput{
		RoutingMode:         body.RoutingMode,
		AllowCookieFallback: body.AllowCookieFallback,
	})
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": view})
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.opts.Accounts.DeleteAccount(r.Context(), id); err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStartOpenAPIQR(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var body struct {
		AppID string `json:"app_id"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	res, err := s.opts.Accounts.StartOpenAPIQR(r.Context(), id, body.AppID)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": res})
}

func (s *Server) handlePollOpenAPIQR(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sessionID == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_input", "query parameter 'session_id' is required")
		return
	}
	res, err := s.opts.Accounts.PollOpenAPIQR(r.Context(), id, sessionID)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res})
}

func (s *Server) handleCancelOpenAPIQR(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sessionID == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_input", "query parameter 'session_id' is required")
		return
	}
	s.opts.Accounts.CancelOpenAPIQR(sessionID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStartCookieQR(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var body struct {
		ClientChannel string `json:"client_channel"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	res, err := s.opts.Accounts.StartCookieQR(r.Context(), id, body.ClientChannel)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session": res})
}

func (s *Server) handlePollCookieQR(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sessionID == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_input", "query parameter 'session_id' is required")
		return
	}
	res, err := s.opts.Accounts.PollCookieQR(r.Context(), id, sessionID)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res})
}

func (s *Server) handleImportCookie(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var body struct {
		Cookie        string `json:"cookie"`
		ClientChannel string `json:"client_channel"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	info, view, err := s.opts.Accounts.ImportCookie(r.Context(), id, body.Cookie, body.ClientChannel)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account":   view,
		"user_info": info,
	})
}

func (s *Server) handleProbeAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	info, view, err := s.opts.Accounts.ProbeAccount(r.Context(), id)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	sanitized := sanitizeAccountViewForRequest(r, *view)
	writeJSON(w, http.StatusOK, map[string]any{
		"account":   sanitized,
		"user_info": info,
	})
}

func sanitizeAccountViewForRequest(r *http.Request, view accounts.AccountView) accounts.AccountView {
	if p, ok := authweb.PrincipalFromContext(r.Context()); !ok || !p.IsAdminSession() {
		// 关键安全边界：禁止 API Key 读取 115 AppID。
		view.AppID = ""
		view.OpenAPI.AppID = ""
	}
	return view
}

func (s *Server) handleResumeAccountRisk(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	view, err := s.opts.Accounts.ResumeRisk(r.Context(), id)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": view})
}

func (s *Server) handleListAccountDirs(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	q := r.URL.Query()
	cid := strings.TrimSpace(q.Get("cid"))
	if cid == "" {
		cid = "0"
	}
	var offset int64
	if v := strings.TrimSpace(q.Get("offset")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			offset = n
		}
	}
	var limit int64 = 200
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			limit = n
		}
	}
	onlyDirs := strings.EqualFold(q.Get("only_dirs"), "true") || q.Get("only_dirs") == "1"

	listing, err := fileopsapi.ListDirs(r.Context(), s.opts.Accounts, id, cid, offset, limit, onlyDirs)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, listing)
}

func (s *Server) handleInspectFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	info, err := fileopsapi.Inspect(ctx, s.opts.FileOps, s.opts.Accounts, fileopsapi.ActorFromContext(ctx), chi.URLParam(r, "id"), chi.URLParam(r, "file_id"))
	w.Header().Set("Cache-Control", "no-store")
	if err == nil {
		writeJSON(w, http.StatusOK, info)
		return
	}
	code := fileopsapi.Code(err)
	status := http.StatusConflict
	switch code {
	case fileops.ErrNotFound:
		status = http.StatusNotFound
	case fileops.ErrInvalid:
		status = http.StatusBadRequest
	case "risk_circuit_open":
		status = http.StatusTooManyRequests
	case "operation_failed":
		status = http.StatusInternalServerError
	}
	writeAPIError(w, status, string(code), string(code))
}

func writeAccountError(w http.ResponseWriter, err error) {
	msg := redact.Text(err.Error())
	switch {
	case errors.Is(err, accounts.ErrAccountNotFound), errors.Is(err, auth.ErrQRSessionNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", msg)
	case errors.Is(err, accounts.ErrInvalidInput),
		errors.Is(err, auth.ErrInvalidAppID),
		errors.Is(err, auth.ErrInvalidCookieFormat),
		errors.Is(err, auth.ErrUnsupportedChannel):
		writeAPIError(w, http.StatusBadRequest, "invalid_input", msg)
	case errors.Is(err, provider.ErrChannelNotConfigured):
		writeAPIError(w, http.StatusConflict, "channel_not_configured", msg)
	case errors.Is(err, provider.ErrFallbackDisabled):
		writeAPIError(w, http.StatusConflict, "fallback_disabled", msg)
	case errors.Is(err, provider.ErrAuthExpired):
		// 注意：严禁使用 HTTP 401 返回 115 上游凭据过期，避免前端误判管理员会话失效而强制登出。
		writeAPIError(w, http.StatusConflict, "upstream_auth_expired", msg)
	case errors.Is(err, risk.ErrCircuitOpen):
		writeAPIError(w, http.StatusTooManyRequests, "risk_circuit_open", msg)
	case errors.Is(err, provider.ErrRateLimited), errors.Is(err, provider.ErrCaptchaRequired):
		writeAPIError(w, http.StatusTooManyRequests, "upstream_rate_limited", msg)
	case errors.Is(err, provider.ErrOpenAPIUnavailable):
		writeAPIError(w, http.StatusServiceUnavailable, "upstream_unavailable", msg)
	default:
		writeAPIError(w, http.StatusInternalServerError, "internal_error", msg)
	}
}

func decodeJSONBody(r *http.Request, dst any) error {
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func decodeOptionalJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	err := decodeJSONBody(r, dst)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}
