package server

import (
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/buildinfo"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/mcp"
	"github.com/CosmoGao/115deck/internal/module"
	insightsmod "github.com/CosmoGao/115deck/internal/modules/insights"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/offline"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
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
	Download             *download.Service
	Offline              *offline.Service
	FileOps              *fileops.Service
	MCP                  *mcp.Server
	StaticFS             fs.FS
	Logger               *slog.Logger
	SSEHeartbeatInterval time.Duration
	ShutdownCtx          context.Context
	OnDensityThreshold   func(threshold int)
}

// Server 封装 115Deck 的 chi 路由器与核心接口处理器。
type Server struct {
	opts      Options
	router    *chi.Mux
	mcpServer *mcp.Server
}

type downloadServiceProvider interface {
	Service() *download.Service
}

type offlineServiceProvider interface {
	Service() *offline.Service
}

type syncSchedulerProvider interface {
	Scheduler() *syncmod.Scheduler
}

type insightsPatrolProvider interface {
	Patrol() *insightsmod.PatrolService
}

// New 组装 API、全路由四层最小权限矩阵、Streamable HTTP MCP 端点与内嵌前端静态路由。
func New(opts Options) *Server {
	if opts.Registry == nil {
		opts.Registry = module.NewRegistry()
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	// 从已注册模块发现领域服务。文件管理使用与模块相同的服务和开关。
	var syncSched *syncmod.Scheduler
	var insightsPatrol *insightsmod.PatrolService
	for _, m := range opts.Registry.Modules() {
		if opts.Download == nil {
			if p, ok := m.(downloadServiceProvider); ok {
				opts.Download = p.Service()
			}
		}
		if opts.Offline == nil {
			if p, ok := m.(offlineServiceProvider); ok {
				opts.Offline = p.Service()
			}
		}
		if p, ok := m.(interface{ Service() *fileops.Service }); ok && m.Meta().ID == "fileops" {
			opts.FileOps = p.Service()
		}
		if syncSched == nil {
			if p, ok := m.(syncSchedulerProvider); ok {
				syncSched = p.Scheduler()
			}
		}
		if insightsPatrol == nil {
			if p, ok := m.(insightsPatrolProvider); ok {
				insightsPatrol = p.Patrol()
			}
		}
	}

	mcpSrv := opts.MCP
	if mcpSrv == nil {
		mcpSrv = mcp.NewServer(mcp.Dependencies{
			Config:   opts.Config,
			DB:       opts.DB,
			Lock:     opts.Lock,
			Registry: opts.Registry,
			Accounts: opts.Accounts,
			Sync:     syncSched,
			Insights: insightsPatrol,
			Download: opts.Download,
			Offline:  opts.Offline,
			FileOps:  opts.FileOps,
		})
	}

	s := &Server{
		opts:      opts,
		router:    chi.NewRouter(),
		mcpServer: mcpSrv,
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

			// 1. 只读权限（ScopeRead）端点：Session、read Key、operate Key 均可访问。
			pr.Group(func(rr chi.Router) {
				if opts.Auth != nil {
					rr.Use(opts.Auth.RequireScope(authweb.ScopeRead))
				}
				rr.Get("/capabilities", s.handleCapabilities)
				rr.Get("/events", s.handleEvents)
				rr.Get("/settings", s.handleGetSettings)
				rr.Get("/diagnostics/export", s.handleExportDiagnostics)
				// Streamable HTTP MCP 入口：外层要求至少 ScopeRead，工具级权限由 MCP 内核二次强检。
				rr.Post("/mcp", s.mcpServer.HandleHTTP)
			})

			// 2. 高敏管理独占（RequireAdminSession）端点：任何 API Key 均返 403 admin_session_required。
			pr.Group(func(adminR chi.Router) {
				if opts.Auth != nil {
					adminR.Use(opts.Auth.RequireAdminSession)
				}
				adminR.Put("/settings", s.handleUpdateSettings)
				adminR.Patch("/settings", s.handleUpdateSettings)
				adminR.Post("/settings/password", s.handleChangePassword)
				s.mountAPIKeyRoutes(adminR)
			})

			// 3. 账号与各 DeckModule 路由均严格按四层最小权限矩阵挂载。
			s.mountAccountRoutes(pr)
			s.mountModuleRoutes(pr)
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

func (s *Server) mountModuleRoutes(r chi.Router) {
	for _, m := range s.opts.Registry.Modules() {
		meta := m.Meta()
		if !meta.Enabled {
			continue
		}
		r.Route("/modules/"+meta.ID, func(mr chi.Router) {
			if meta.ID == "fileops" {
				mr.Use(authweb.RequireScope(authweb.ScopeRead))
				m.RegisterRoutes(fileOpsRouter{mr, s.opts.FileOps != nil && s.opts.FileOps.Enabled()})
				return
			}
			if s.opts.Auth != nil {
				if meta.ID == "notify" {
					// 通知渠道配置修改与测试发送属于高敏管理操作，仅限管理员 Session。
					mr.Use(s.opts.Auth.MethodAdminWriteMiddleware(authweb.ScopeRead))
				} else {
					// sync / insights / download / offline 模块：GET 需 read，写操作需 operate。
					mr.Use(s.opts.Auth.MethodScopeMiddleware(authweb.ScopeRead, authweb.ScopeOperate))
				}
			}
			m.RegisterRoutes(mr)
		})
	}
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

	authInfo := map[string]any{
		"kind":     "",
		"scopes":   []authweb.Scope{},
		"is_admin": false,
	}
	if principal, ok := authweb.PrincipalFromContext(r.Context()); ok {
		authInfo = map[string]any{
			"kind":     principal.Kind,
			"scopes":   principal.EffectiveScopes(),
			"is_admin": principal.IsAdminSession(),
		}
	}

	dlStorage := s.inspectDownloadStorage(r.Context())

	writeJSON(w, http.StatusOK, map[string]any{
		"version":          info.Version,
		"modules":          s.opts.Registry.ListMeta(),
		"capabilities":     s.opts.Registry.EnabledCapabilities(),
		"accounts":         accountCaps,
		"auth":             authInfo,
		"download_storage": dlStorage,
		"fileops_enabled":  s.opts.FileOps != nil && s.opts.FileOps.Enabled(),
	})
}

func (s *Server) inspectDownloadStorage(ctx context.Context) download.StorageStatus {
	if s.opts.Download != nil {
		st := s.opts.Download.InspectStorage(ctx)
		if st.Reason != "" {
			st.Reason = redact.SanitizeHostPaths(st.Reason, s.opts.Config.DownloadDir, s.opts.Config.DataDir)
		}
		return st
	}
	return download.StorageStatus{
		Configured:  false,
		Enabled:     false,
		Isolated:    false,
		MountStatus: "",
		Reason:      "download module is not initialized",
	}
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
