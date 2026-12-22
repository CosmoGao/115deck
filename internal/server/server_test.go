package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/module"
	"github.com/go-chi/chi/v5"
)

type demoMod struct{}

func (demoMod) Meta() module.ModuleMeta {
	return module.ModuleMeta{
		ID:                   "demo",
		Name:                 "Demo Module",
		Version:              "0.1.0",
		Enabled:              true,
		Description:          "Test module",
		ProvidedCapabilities: []module.Capability{module.CapUpload},
	}
}

func (demoMod) RegisterRoutes(r chi.Router) {
	r.Get("/status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"module": "demo"})
	})
}

func TestHealthCapabilitiesAPINotFoundAndSPAFallback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	fl, err := lock.Acquire(filepath.Join(dir, "115deck.lock"))
	if err != nil {
		t.Fatalf("lock.Acquire failed: %v", err)
	}
	defer func() { _ = fl.Release() }()

	database, err := db.Open(ctx, filepath.Join(dir, "115deck.db"))
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate failed: %v", err)
	}

	reg := module.NewRegistry()
	if err := reg.Register(demoMod{}); err != nil {
		t.Fatalf("Register demoMod failed: %v", err)
	}

	authSvc := authweb.NewService(database, true)
	staticFS := fstest.MapFS{
		"index.html":    {Data: []byte("<!doctype html><html><body>115Deck SPA</body></html>")},
		"assets/app.js": {Data: []byte("console.log('ok');")},
		".gitkeep":      {Data: []byte("")},
	}

	srv := New(Options{
		Config:   config.Config{DataDir: dir, ListenAddr: ":8115", AllowInsecureHTTP: true},
		DB:       database,
		Lock:     fl,
		Auth:     authSvc,
		Registry: reg,
		Events:   events.NewMemoryBus(),
		StaticFS: staticFS,
	})

	// 1. GET /api/v1/health 公开可访问，返回版本、DB 状态与锁状态。
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/health, got %d: %s", rec.Code, rec.Body.String())
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("unmarshal health failed: %v", err)
	}
	if health["status"] != "ok" {
		t.Fatalf("expected health status=ok, got %+v", health)
	}
	dbMap, ok := health["db"].(map[string]any)
	if !ok || dbMap["status"] != "ok" || dbMap["journal_mode"] != "wal" {
		t.Fatalf("unexpected db health payload: %+v", health["db"])
	}
	lockMap, ok := health["lock"].(map[string]any)
	if !ok || lockMap["held"] != true || lockMap["status"] != "ok" {
		t.Fatalf("unexpected lock health payload: %+v", health["lock"])
	}

	// 2. 未鉴权访问 /api/v1/capabilities 返回 401。
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /api/v1/capabilities, got %d", rec.Code)
	}

	// 3. 初始化管理员并携带会话 Cookie 访问 /api/v1/capabilities。
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", bytes.NewBufferString(`{"username":"admin","password":"strong-password-123"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("setup failed: %d %s", rec.Code, rec.Body.String())
	}
	sessionCookie := rec.Result().Cookies()[0]

	reqCap := httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil)
	reqCap.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, reqCap)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/capabilities, got %d: %s", rec.Code, rec.Body.String())
	}
	var caps struct {
		FileOpsEnabled *bool               `json:"fileops_enabled"`
		Version        string              `json:"version"`
		Modules        []module.ModuleMeta `json:"modules"`
		Capabilities   []module.Capability `json:"capabilities"`
		Auth           struct {
			Kind    string   `json:"kind"`
			Scopes  []string `json:"scopes"`
			IsAdmin bool     `json:"is_admin"`
		} `json:"auth"`
		DownloadStorage struct {
			Configured bool `json:"configured"`
			Enabled    bool `json:"enabled"`
			Isolated   bool `json:"isolated"`
		} `json:"download_storage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("unmarshal capabilities failed: %v", err)
	}
	if len(caps.Modules) != 1 || caps.Modules[0].ID != "demo" || len(caps.Capabilities) != 1 || caps.Capabilities[0] != module.CapUpload {
		t.Fatalf("unexpected capabilities payload: %+v", caps)
	}
	if caps.Auth.Kind != "session" || !caps.Auth.IsAdmin || len(caps.Auth.Scopes) != 2 {
		t.Fatalf("unexpected capabilities auth payload: %+v", caps.Auth)
	}
	if caps.FileOpsEnabled == nil || *caps.FileOpsEnabled {
		t.Fatal("未装配文件管理时应显式返回关闭")
	}
	if caps.DownloadStorage.Configured || caps.DownloadStorage.Enabled {
		t.Fatalf("expected disabled download_storage when unconfigured, got %+v", caps.DownloadStorage)
	}

	// 4. 未命中的 /api/* 路由必须返回 JSON 404，不回落 index.html。
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/does-not-exist", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("expected JSON 404 for unknown API route, got %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}

	// 5. 静态资源正常服务（含不可变缓存头）、缺失资产与点文件返回 404、前端路由回落 index.html。
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "console.log") {
		t.Fatalf("expected static asset 200, got %d %q", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("expected immutable Cache-Control on /assets/*, got %q", cc)
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/missing-chunk.js", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected missing /assets/* to return 404, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/brand/missing.svg", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected missing /brand/* to return 404, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.gitkeep", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected hidden dotfile 404, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sync/jobs/123", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "115Deck SPA") {
		t.Fatalf("expected SPA fallback 200, got %d %q", rec.Code, rec.Body.String())
	}
}
