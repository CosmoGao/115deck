package authweb

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
)

type credentialsRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type apiErrorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// MountRoutes 挂载 /auth/* 认证端点（公开端点与受保护端点严格区分）。
func (s *Service) MountRoutes(r chi.Router) {
	r.Route("/auth", func(ar chi.Router) {
		ar.Get("/status", s.handleStatus)
		ar.Post("/setup", s.handleSetup)
		ar.Post("/login", s.handleLogin)

		ar.Group(func(pr chi.Router) {
			pr.Use(s.RequireAuth)
			pr.Post("/logout", s.handleLogout)
			pr.Get("/me", s.handleMe)
		})
	})
}

// RequireAuth 是保护业务 API 的会话鉴权中间件；未鉴权请求统一返回 JSON 401。
func (s *Service) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(SessionCookieName)
		if err != nil || cookie.Value == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		user, err := s.ValidateSession(r.Context(), cookie.Value)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session")
			return
		}
		next.ServeHTTP(w, r.WithContext(withUser(r.Context(), user)))
	})
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	initialized, err := s.IsInitialized(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to inspect initialization state")
		return
	}

	var currentUser *User
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		if u, err := s.ValidateSession(r.Context(), cookie.Value); err == nil {
			currentUser = &u
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"initialized":         initialized,
		"authenticated":       currentUser != nil,
		"user":                currentUser,
		"allow_insecure_http": s.allowInsecureHTTP,
	})
}

func (s *Service) handleSetup(w http.ResponseWriter, r *http.Request) {
	var req credentialsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}

	user, err := s.SetupAdmin(r.Context(), req.Username, req.Password)
	if err != nil {
		switch {
		case errors.Is(err, ErrAlreadyInitialized):
			writeError(w, http.StatusConflict, "already_initialized", "admin account is already initialized")
		case errors.Is(err, ErrInvalidInput):
			writeError(w, http.StatusBadRequest, "invalid_input", err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to initialize admin account")
		}
		return
	}

	rawToken, expiresAt, err := s.CreateSession(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to create session")
		return
	}
	http.SetCookie(w, s.BuildSessionCookie(rawToken, expiresAt))
	writeJSON(w, http.StatusCreated, map[string]any{"user": user})
}

func (s *Service) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req credentialsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}

	user, err := s.Authenticate(r.Context(), req.Username, req.Password)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotInitialized):
			writeError(w, http.StatusConflict, "not_initialized", "admin account must be initialized first")
		case errors.Is(err, ErrInvalidCredentials):
			writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid username or password")
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
		}
		return
	}

	rawToken, expiresAt, err := s.CreateSession(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to create session")
		return
	}
	http.SetCookie(w, s.BuildSessionCookie(rawToken, expiresAt))
	writeJSON(w, http.StatusOK, map[string]any{"user": user})
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie.Value != "" {
		_ = s.DeleteSession(r.Context(), cookie.Value)
	}
	http.SetCookie(w, s.BuildClearCookie())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) handleMe(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": user})
}

func decodeJSON(r *http.Request, dst any) error {
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	var body apiErrorBody
	body.Error.Code = code
	body.Error.Message = message
	writeJSON(w, status, body)
}
