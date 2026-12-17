package server

import (
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/buildinfo"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/module"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// Options 聚合 HTTP 服务构造所需的核心组件。
type Options struct {
	Config               config.Config
	DB                   *db.DB
	Lock                 *lock.FileLock
	Auth                 *authweb.Service
	Accounts             *accounts.Manager
	RiskGuard            *risk.Guard
	Registry             *module.Registry
	Events               events.Bus
	StaticFS             fs.FS
	Logger               *slog.Logger
	SSEHeartbeatInterval time.Duration
	ShutdownCtx          context.Context
	OnDensityThreshold   func(threshold int)
}

// Server 封装 115Deck 的 chi 路由器与核心接口处理器。
type Server struct {
	opts   Options
	router *chi.Mux
}

// New 组装 API 与内嵌前端静态路由。
func New(opts Options) *Server {
	if opts.Registry == nil {
		opts.Registry = module.NewRegistry()
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	s := &Server{
		opts:   opts,
		router: chi.NewRouter(),
	}

	s.router.Use(middleware.RequestID)
	s.router.Use(middleware.RealIP)
	s.router.Use(middleware.Recoverer)
	s.router.Use(securityHeaders)

	s.router.Route("/api/v1", func(r chi.Router) {
		r.Get("/health", s.handleHealth)

		if opts.Auth != nil {
			opts.Auth.MountRoutes(r)
		}

		r.Group(func(pr chi.Router) {
			if opts.Auth != nil {
				pr.Use(opts.Auth.RequireAuth)
			}
			pr.Get("/capabilities", s.handleCapabilities)
			pr.Get("/events", s.handleEvents)
			pr.Get("/settings", s.handleGetSettings)
			pr.Put("/settings", s.handleUpdateSettings)
			pr.Patch("/settings", s.handleUpdateSettings)
			pr.Post("/settings/password", s.handleChangePassword)
			pr.Get("/diagnostics/export", s.handleExportDiagnostics)

			s.mountAccountRoutes(pr)
			opts.Registry.MountRoutes(pr)
		})

		r.NotFound(apiNotFound)
		r.MethodNotAllowed(apiMethodNotAllowed)
	})

	// 任何未命中的 /api/* 路径一律返回 JSON 404，不回落到前端 index.html。
	s.router.HandleFunc("/api", apiNotFound)
	s.router.HandleFunc("/api/*", apiNotFound)

	// 其余路径由内嵌前端 SPA 处理器托管。
	s.router.NotFound(newSPAHandler(opts.StaticFS).ServeHTTP)

	return s
}

// Handler 返回标准 http.Handler。
func (s *Server) Handler() http.Handler {
	return s.router
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	info := buildinfo.Current()
	overallStatus := "ok"
	httpStatus := http.StatusOK

	dbResp := map[string]any{"status": "unavailable"}
	if s.opts.DB != nil {
		if err := s.opts.DB.PingContext(r.Context()); err != nil {
			overallStatus = "degraded"
			httpStatus = http.StatusServiceUnavailable
			dbResp = map[string]any{"status": "error"}
		} else {
			pragmas, pErr := s.opts.DB.InspectPragmas(r.Context())
			ver, vErr := s.opts.DB.SchemaVersion(r.Context())
			dbResp = map[string]any{
				"status":         "ok",
				"journal_mode":   pragmas.JournalMode,
				"foreign_keys":   pragmas.ForeignKeys,
				"synchronous":    pragmas.Synchronous,
				"schema_version": ver,
			}
			if pErr != nil || vErr != nil {
				overallStatus = "degraded"
				dbResp["status"] = "degraded"
			}
		}
	}

	lockHeld := s.opts.Lock != nil && s.opts.Lock.Held()
	lockStatus := "unlocked"
	if lockHeld {
		lockStatus = "ok"
	}

	writeJSON(w, httpStatus, map[string]any{
		"status":     overallStatus,
		"version":    info.Version,
		"commit":     info.Commit,
		"build_date": info.BuildDate,
		"go_version": info.GoVersion,
		"db":         dbResp,
		"lock": map[string]any{
			"held":   lockHeld,
			"status": lockStatus,
		},
	})
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	info := buildinfo.Current()
	accountCaps := []accounts.CapabilitySummary{}
	if s.opts.Accounts != nil {
		if list, err := s.opts.Accounts.ListCapabilitySummaries(r.Context()); err == nil && list != nil {
			accountCaps = list
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":      info.Version,
		"modules":      s.opts.Registry.ListMeta(),
		"capabilities": s.opts.Registry.EnabledCapabilities(),
		"accounts":     accountCaps,
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func apiNotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error": map[string]string{
			"code":    "not_found",
			"message": "api endpoint not found",
		},
	})
}

func apiMethodNotAllowed(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{
		"error": map[string]string{
			"code":    "method_not_allowed",
			"message": "method not allowed",
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
