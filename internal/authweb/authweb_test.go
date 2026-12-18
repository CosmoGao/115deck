package authweb

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/go-chi/chi/v5"
)

func newTestAuthService(t *testing.T, allowInsecureHTTP bool) (*Service, chi.Router) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate failed: %v", err)
	}

	svc := NewService(database, allowInsecureHTTP)
	r := chi.NewRouter()
	svc.MountRoutes(r)
	r.Group(func(pr chi.Router) {
		pr.Use(svc.RequireAuth)
		pr.Get("/protected", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
	})
	return svc, r
}

func TestSetupLoginLogoutAndProtectedEndpoint(t *testing.T) {
	_, r := newTestAuthService(t, false)

	// 1. 初始状态未初始化。
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on status, got %d", rec.Code)
	}
	var st map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal status failed: %v", err)
	}
	if st["initialized"] != false || st["authenticated"] != false {
		t.Fatalf("unexpected initial status: %+v", st)
	}

	// 2. 未鉴权访问受保护端点返回 401。
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/protected", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated protected endpoint, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/me", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /auth/me, got %d", rec.Code)
	}

	// 3. 首次初始化管理员，默认 DECK_ALLOW_INSECURE_HTTP=false 时 Cookie 必须带 Secure=true。
	body := bytes.NewBufferString(`{"username":"admin","password":"strong-password-123"}`)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/setup", body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 on setup, got %d: %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != SessionCookieName {
		t.Fatalf("expected session cookie on setup, got: %+v", cookies)
	}
	if !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode || !cookies[0].Secure {
		t.Fatalf("expected HttpOnly=true, SameSite=Lax, Secure=true cookie; got %+v", cookies[0])
	}

	// 4. 重复初始化返回 409。
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/setup", bytes.NewBufferString(`{"username":"other","password":"strong-password-123"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate setup, got %d", rec.Code)
	}

	// 5. 携带会话 Cookie 访问 /auth/me 与受保护端点返回 200。
	reqMe := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	reqMe.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqMe)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /auth/me with session, got %d", rec.Code)
	}

	// 6. 登出后原会话立即失效，再访 /auth/me 返回 401。
	reqLogout := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	reqLogout.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqLogout)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on logout, got %d", rec.Code)
	}
	reqMeAfter := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	reqMeAfter.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqMeAfter)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", rec.Code)
	}

	// 7. 错误密码登录返回 401，正确密码登录返回 200。
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewBufferString(`{"username":"admin","password":"wrong-password"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on bad password, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewBufferString(`{"username":"admin","password":"strong-password-123"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid login, got %d", rec.Code)
	}
}

func TestAllowInsecureHTTPControlsCookieSecureFlag(t *testing.T) {
	_, r := newTestAuthService(t, true)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/auth/setup", bytes.NewBufferString(`{"username":"admin","password":"strong-password-123"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 on setup, got %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	if cookies[0].Secure {
		t.Fatalf("expected Secure=false when DECK_ALLOW_INSECURE_HTTP=true")
	}
	if !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected HttpOnly=true and SameSite=Lax even with insecure HTTP allowed")
	}
}

func TestEnsureBootstrapAdminAndChangePassword(t *testing.T) {
	svc, _ := newTestAuthService(t, false)
	ctx := context.Background()

	if err := svc.EnsureBootstrapAdmin(ctx, "bootstrap", "initial-pass-123"); err != nil {
		t.Fatalf("EnsureBootstrapAdmin failed: %v", err)
	}
	// 再次调用应幂等忽略，不覆盖既有管理员。
	if err := svc.EnsureBootstrapAdmin(ctx, "another", "another-pass-123"); err != nil {
		t.Fatalf("second EnsureBootstrapAdmin failed: %v", err)
	}

	user, err := svc.Authenticate(ctx, "bootstrap", "initial-pass-123")
	if err != nil {
		t.Fatalf("Authenticate bootstrap admin failed: %v", err)
	}

	tokKeep, _, err := svc.CreateSession(ctx, user.ID)
	if err != nil {
		t.Fatalf("CreateSession #1 failed: %v", err)
	}
	tokRevoke, _, err := svc.CreateSession(ctx, user.ID)
	if err != nil {
		t.Fatalf("CreateSession #2 failed: %v", err)
	}

	if err := svc.ChangePassword(ctx, user.ID, "initial-pass-123", "rotated-pass-456", tokKeep); err != nil {
		t.Fatalf("ChangePassword failed: %v", err)
	}
	if _, err := svc.ValidateSession(ctx, tokKeep); err != nil {
		t.Fatalf("expected kept session to stay valid: %v", err)
	}
	if _, err := svc.ValidateSession(ctx, tokRevoke); err == nil {
		t.Fatalf("expected other session to be revoked on password change")
	}
	if _, err := svc.Authenticate(ctx, "bootstrap", "rotated-pass-456"); err != nil {
		t.Fatalf("Authenticate with new password failed: %v", err)
	}
}

func TestFixedWidthTimestampOrderingAndExpiredCleanup(t *testing.T) {
	svc, _ := newTestAuthService(t, false)
	ctx := context.Background()

	base := time.Date(2026, 6, 1, 12, 0, 0, 100000000, time.UTC)
	svc.sessionTTL = 200 * time.Millisecond
	svc.now = func() time.Time { return base }

	user, err := svc.SetupAdmin(ctx, "admin", "strong-password-123")
	if err != nil {
		t.Fatalf("SetupAdmin failed: %v", err)
	}

	expiredTok, expAt, err := svc.CreateSession(ctx, user.ID)
	if err != nil {
		t.Fatalf("CreateSession #1 failed: %v", err)
	}
	if len(formatTimestamp(expAt)) != len(utcTimestampLayout) {
		t.Fatalf("expected fixed-width UTC timestamp length %d, got %q", len(utcTimestampLayout), formatTimestamp(expAt))
	}

	// 同秒内推进时间至刚好超过 expiredTok 的过期时间，验证字符串比较与时间序严格一致并清理旧会话。
	svc.now = func() time.Time { return base.Add(250 * time.Millisecond) }
	activeTok, _, err := svc.CreateSession(ctx, user.ID)
	if err != nil {
		t.Fatalf("CreateSession #2 failed: %v", err)
	}
	if _, err := svc.ValidateSession(ctx, expiredTok); err == nil {
		t.Fatalf("expected expired session to be purged and rejected")
	}
	if _, err := svc.ValidateSession(ctx, activeTok); err != nil {
		t.Fatalf("expected active session to remain valid: %v", err)
	}
}

func TestAuthStatusIgnoresBearerAPIKeyAndMountRoutesEnforceAdminSession(t *testing.T) {
	svc, r := newTestAuthService(t, true)
	ctx := context.Background()

	if _, err := svc.SetupAdmin(ctx, "admin", "strong-password-123"); err != nil {
		t.Fatalf("SetupAdmin failed: %v", err)
	}
	_, opKey, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{
		Name:   "status-check-key",
		Scopes: []Scope{ScopeOperate},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey failed: %v", err)
	}

	// /auth/status 仅反映浏览器管理员会话态，携带 Bearer API Key 时 authenticated 仍应为 false。
	reqStatus := httptest.NewRequest(http.MethodGet, "/auth/status", nil)
	reqStatus.Header.Set("Authorization", "Bearer "+opKey)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, reqStatus)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /auth/status, got %d", rec.Code)
	}
	var st map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal /auth/status: %v", err)
	}
	if st["initialized"] != true || st["authenticated"] != false || st["user"] != nil {
		t.Fatalf("expected initialized=true, authenticated=false, user=nil for Bearer key, got %+v", st)
	}

	// /protected 仅挂载 RequireAuth 时支持 Bearer API Key 访问。
	reqProtected := httptest.NewRequest(http.MethodGet, "/protected", nil)
	reqProtected.Header.Set("Authorization", "Bearer "+opKey)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqProtected)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /protected with Bearer key, got %d: %s", rec.Code, rec.Body.String())
	}

	// /auth/me 与 /auth/logout 严格仅限 Admin Session，API Key 返回 403 admin_session_required。
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/auth/me"},
		{http.MethodPost, "/auth/logout"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+opKey)
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with API key = %d, want 403: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		var errBody apiErrorBody
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("unmarshal error body: %v", err)
		}
		if errBody.Error.Code != "admin_session_required" {
			t.Fatalf("%s %s error.code = %q, want admin_session_required", tc.method, tc.path, errBody.Error.Code)
		}
	}
}
