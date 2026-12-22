package authweb

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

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
			pr.Use(s.RequireAdminSession)
			pr.Post("/logout", s.handleLogout)
			pr.Get("/me", s.handleMe)
		})
	})
}

// RequireAuth 是保护业务 API 的双模鉴权中间件（Bearer API Key 或管理员 Session Cookie）。
// 一旦携带 Authorization: Bearer 头则强制按 API Key 鉴权，失败立即返回 401，绝不静默回退到 Cookie。
func (s *Service) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, isBearer := extractBearerHeader(r); isBearer {
			principal, err := s.ValidateAPIKey(r.Context(), token)
			if err != nil {
				if errors.Is(err, ErrUnauthorized) {
					writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired api key")
					return
				}
				writeError(w, http.StatusInternalServerError, "internal_error", "authentication failed")
				return
			}
			next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), principal)))
			return
		}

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
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), SessionPrincipal(user))))
	})
}

// RequireAdminSession 强制要求请求主体为管理员 Session；任何 API Key 均返回 403 admin_session_required。
func (s *Service) RequireAdminSession(next http.Handler) http.Handler {
	return RequireAdminSession(next)
}

// RequireScope 强制要求当前主体具备指定最小权限。
func (s *Service) RequireScope(scope Scope) func(http.Handler) http.Handler {
	return RequireScope(scope)
}

// RequireAnyScope 要求当前主体至少具备一个指定权限。
func (s *Service) RequireAnyScope(scopes ...Scope) func(http.Handler) http.Handler {
	return RequireAnyScope(scopes...)
}

// MethodMiddleware 按 HTTP 方法分发权限中间件：GET/HEAD 走 readMW，其余方法走 writeMW。
func (s *Service) MethodMiddleware(readMW, writeMW func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return MethodMiddleware(readMW, writeMW)
}

// MethodScopeMiddleware 为模块路由分组提供按方法分级的 Scope 中间件（GET/HEAD 用 readScope，其余方法用 writeScope）。
func (s *Service) MethodScopeMiddleware(readScope, writeScope Scope) func(http.Handler) http.Handler {
	return MethodScopeMiddleware(readScope, writeScope)
}

// MethodAdminWriteMiddleware 为仅允许管理员写入的模块提供辅助中间件（GET/HEAD 用 readScope，其余方法要求 Admin Session）。
func (s *Service) MethodAdminWriteMiddleware(readScope Scope) func(http.Handler) http.Handler {
	return MethodAdminWriteMiddleware(readScope)
}

// RequireAdminSession 强制要求请求主体为管理员 Session；未鉴权返 401，任何 API Key 返 403 admin_session_required。
func RequireAdminSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := PrincipalFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if !principal.IsAdminSession() {
			writeError(w, http.StatusForbidden, "admin_session_required", "admin session required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireScope 强制要求当前主体具备指定最小权限；未鉴权返 401，不足返 403 insufficient_scope。
func RequireScope(scope Scope) func(http.Handler) http.Handler {
	return RequireAnyScope(scope)
}

// RequireAnyScope 仅检查入口权限，服务层仍须逐项核验动作、账号与目录。
func RequireAnyScope(scopes ...Scope) func(http.Handler) http.Handler {
	required := slices.Clone(scopes)
	message := "insufficient scope: requires " + formatScopeList(required, " or ")
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := PrincipalFromContext(r.Context())
			if !ok {
				writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
				return
			}
			if !principal.HasAnyScope(required...) {
				writeError(w, http.StatusForbidden, "insufficient_scope", message)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// MethodMiddleware 按 HTTP 方法分发权限策略：GET/HEAD 使用 readMW，其余方法使用 writeMW。
// 任一策略为空时默认收口至 RequireAdminSession，避免漏配越权。
func MethodMiddleware(readMW, writeMW func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	if readMW == nil {
		readMW = RequireAdminSession
	}
	if writeMW == nil {
		writeMW = RequireAdminSession
	}
	return func(next http.Handler) http.Handler {
		readHandler := readMW(next)
		writeHandler := writeMW(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				readHandler.ServeHTTP(w, r)
				return
			}
			writeHandler.ServeHTTP(w, r)
		})
	}
}

// MethodScopeMiddleware 为模块路由分组提供按方法分级的 Scope 中间件：
// GET/HEAD 要求 readScope，其他方法（POST/PUT/PATCH/DELETE 等）要求 writeScope。
func MethodScopeMiddleware(readScope, writeScope Scope) func(http.Handler) http.Handler {
	return MethodMiddleware(RequireScope(readScope), RequireScope(writeScope))
}

// MethodAdminWriteMiddleware 为仅允许管理员写入的模块提供辅助中间件：
// GET/HEAD 要求 readScope，其他方法强制要求 RequireAdminSession。
func MethodAdminWriteMiddleware(readScope Scope) func(http.Handler) http.Handler {
	return MethodMiddleware(RequireScope(readScope), RequireAdminSession)
}

func extractBearerHeader(r *http.Request) (string, bool) {
	for _, raw := range r.Header.Values("Authorization") {
		trimmed := strings.TrimSpace(raw)
		if len(trimmed) < len("bearer") || !strings.EqualFold(trimmed[:len("bearer")], "bearer") {
			continue
		}
		rest := trimmed[len("bearer"):]
		if rest == "" {
			return "", true
		}
		if rest[0] == ' ' || rest[0] == '\t' {
			return strings.TrimSpace(rest), true
		}
	}
	return "", false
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
