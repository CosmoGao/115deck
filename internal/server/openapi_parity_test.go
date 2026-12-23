package server_test

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/mcp"
	"github.com/CosmoGao/115deck/internal/module"
	downloadmod "github.com/CosmoGao/115deck/internal/modules/download"
	fileopsmod "github.com/CosmoGao/115deck/internal/modules/fileops"
	insightsmod "github.com/CosmoGao/115deck/internal/modules/insights"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	offlinemod "github.com/CosmoGao/115deck/internal/modules/offline"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/offline"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/server"
	"github.com/CosmoGao/115deck/internal/server/fileopsapi"
	"github.com/CosmoGao/115deck/internal/transfer"
)

type parsedOpenAPI struct {
	Version         string
	SecuritySchemes map[string]bool
	Routes          map[string]string // "METHOD /api/v1/..." -> x-required-scope
}

// parseOpenAPISpec 纯 Go 零外部依赖解析 docs/openapi.yaml 的关键结构：
// openapi 版本、components.securitySchemes 以及 paths 下全部 /api/v1/* 路径、HTTP 方法与 x-required-scope。
func parseOpenAPISpec(t *testing.T, path string) parsedOpenAPI {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()

	res := parsedOpenAPI{
		SecuritySchemes: make(map[string]bool),
		Routes:          make(map[string]string),
	}

	section := ""
	subSection := ""
	currentPath := ""
	currentMethod := ""
	validHTTPMethods := map[string]bool{
		"get": true, "post": true, "put": true, "patch": true, "delete": true, "head": true, "options": true,
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := scanner.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " "))

		if indent == 0 {
			currentPath = ""
			currentMethod = ""
			subSection = ""
			if strings.HasPrefix(trimmed, "openapi:") {
				res.Version = strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "openapi:")), `"'`)
				section = ""
				continue
			}
			key := strings.TrimSuffix(trimmed, ":")
			section = key
			continue
		}

		switch section {
		case "paths":
			switch indent {
			case 2:
				if !strings.HasSuffix(trimmed, ":") {
					continue
				}
				currentPath = strings.Trim(strings.TrimSuffix(trimmed, ":"), `"'`)
				currentMethod = ""
			case 4:
				if currentPath == "" || !strings.HasSuffix(trimmed, ":") {
					continue
				}
				method := strings.ToLower(strings.Trim(strings.TrimSuffix(trimmed, ":"), `"'`))
				if validHTTPMethods[method] {
					currentMethod = strings.ToUpper(method)
					routeKey := currentMethod + " " + normalizeRoutePath(currentPath)
					if _, dup := res.Routes[routeKey]; dup {
						t.Fatalf("openapi.yaml:%d duplicate route declaration: %s", lineNo, routeKey)
					}
					res.Routes[routeKey] = ""
				} else {
					currentMethod = ""
				}
			case 6:
				if currentPath != "" && currentMethod != "" && strings.HasPrefix(trimmed, "x-required-scope:") {
					scopeVal := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, "x-required-scope:")), `"'`)
					routeKey := currentMethod + " " + normalizeRoutePath(currentPath)
					res.Routes[routeKey] = scopeVal
				}
			}
		case "components":
			switch indent {
			case 2:
				if strings.HasSuffix(trimmed, ":") {
					subSection = strings.TrimSuffix(trimmed, ":")
				}
			case 4:
				if subSection == "securitySchemes" && strings.HasSuffix(trimmed, ":") {
					name := strings.Trim(strings.TrimSuffix(trimmed, ":"), `"'`)
					res.SecuritySchemes[name] = true
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan %s: %v", path, err)
	}
	return res
}

func normalizeRoutePath(p string) string {
	trimmed := strings.TrimSpace(p)
	for strings.Contains(trimmed, "//") {
		trimmed = strings.ReplaceAll(trimmed, "//", "/")
	}
	if len(trimmed) > 1 {
		trimmed = strings.TrimRight(trimmed, "/")
	}
	return trimmed
}

func TestOpenAPISpecMatchesChiRoutesBidirectionally(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	fl, err := lock.Acquire(filepath.Join(dir, "115deck.lock"))
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	t.Cleanup(func() { _ = fl.Release() })

	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	database, err := db.Open(ctx, filepath.Join(dir, "115deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	bus := events.NewMemoryBus()
	authSvc := authweb.NewService(database, true)
	authStore := auth.NewStore(database, vault, dir)
	guard := risk.NewGuard(risk.Config{EventBus: bus})
	accMgr := accounts.NewManager(accounts.ManagerConfig{
		DB:        database,
		Vault:     vault,
		AuthStore: authStore,
		RiskGuard: guard,
		EventBus:  bus,
	})

	reg := module.NewRegistry()
	notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: vault, EventBus: bus})
	_ = reg.Register(notify.NewModule(notifySvc))

	cpStore := transfer.NewSQLiteCheckpointStore(database)
	exec := syncmod.NewExecutor(syncmod.ExecutorConfig{DB: database, Accounts: accMgr, CheckpointStore: cpStore, EventBus: bus})
	sched := syncmod.NewScheduler(syncmod.SchedulerConfig{DB: database, Executor: exec, CheckpointStore: cpStore, EventBus: bus})
	_ = reg.Register(syncmod.NewModule(sched))

	snapSvc := snapshot.NewService(snapshot.ServiceConfig{DB: database, Accounts: accMgr, EventBus: bus})
	cmpSvc := compare.NewService(compare.ServiceConfig{DB: database, EventBus: bus})
	namingSvc := naming.NewService(naming.ServiceConfig{DB: database, EventBus: bus})
	storageSvc := storage.NewService(storage.ServiceConfig{DB: database})
	insMod := insightsmod.NewModule(insightsmod.Config{
		DB:        database,
		Accounts:  accMgr,
		Snapshots: snapSvc,
		Compares:  cmpSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		EventBus:  bus,
	})
	_ = reg.Register(insMod)

	dlSvc := download.NewService(download.ServiceConfig{DB: database, Accounts: accMgr, EventBus: bus, DataDir: dir})
	_ = reg.Register(downloadmod.NewModule(dlSvc))

	offSvc := offline.NewService(offline.ServiceConfig{DB: database, Accounts: accMgr, EventBus: bus, PollInterval: -1})
	_ = reg.Register(offlinemod.NewModule(offSvc))

	fileOpsSvc := fileops.NewService(fileops.ServiceConfig{DB: database, Accounts: accMgr, EventBus: bus})
	if err := reg.Register(fileopsmod.NewModule(fileOpsSvc, fileopsapi.ActorFromContext)); err != nil {
		t.Fatal(err)
	}

	mcpSrv := mcp.NewServer(mcp.Dependencies{
		DB:        database,
		Lock:      fl,
		Registry:  reg,
		Accounts:  accMgr,
		Sync:      sched,
		Insights:  insMod.Patrol(),
		Snapshots: snapSvc,
		Compares:  cmpSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		Download:  dlSvc,
		Offline:   offSvc,
		FileOps:   fileOpsSvc,
	})

	srv := server.New(server.Options{
		Config:   config.Config{DataDir: dir, ListenAddr: ":8115", AllowInsecureHTTP: true},
		DB:       database,
		Lock:     fl,
		Auth:     authSvc,
		Accounts: accMgr,
		Registry: reg,
		Events:   bus,
		Download: dlSvc,
		Offline:  offSvc,
		MCP:      mcpSrv,
		StaticFS: fstest.MapFS{"index.html": {Data: []byte("<html>ok</html>")}},
	})

	chiRoutes, ok := srv.Handler().(chi.Routes)
	if !ok {
		t.Fatalf("expected Server.Handler() to implement chi.Routes")
	}

	actualRoutes := make(map[string]bool)
	if err := chi.Walk(chiRoutes, func(method string, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		norm := normalizeRoutePath(route)
		if !strings.HasPrefix(norm, "/api/v1/") {
			return nil
		}
		if strings.Contains(norm, "*") {
			return nil
		}
		key := strings.ToUpper(method) + " " + norm
		actualRoutes[key] = true
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk failed: %v", err)
	}

	specPath := filepath.Join("..", "..", "docs", "openapi.yaml")
	spec := parseOpenAPISpec(t, specPath)

	if spec.Version != "3.1.0" {
		t.Fatalf("expected openapi version 3.1.0, got %q", spec.Version)
	}
	if !spec.SecuritySchemes["sessionCookie"] || !spec.SecuritySchemes["bearerApiKey"] {
		t.Fatalf("expected securitySchemes sessionCookie and bearerApiKey, got %+v", spec.SecuritySchemes)
	}

	allowedScopes := map[string]bool{
		"public":                       true,
		"read":                         true,
		"operate":                      true,
		"admin_session":                true,
		"cloud_organize|cloud_recycle": true, "cloud_recycle": true,
	}
	const prefix = "/api/v1/modules/fileops"
	for route, want := range map[string]string{
		"GET /api/v1/accounts/{id}/files/{file_id}":             "read",
		"GET " + prefix + "/policies/{account_id}":              "read",
		"PUT " + prefix + "/policies/{account_id}":              "admin_session",
		"GET " + prefix + "/plans":                              "read",
		"GET " + prefix + "/plans/{id}":                         "read",
		"GET " + prefix + "/plans/{id}/items":                   "read",
		"POST " + prefix + "/plans":                             "cloud_organize|cloud_recycle",
		"POST " + prefix + "/plans/{id}/execute":                "cloud_organize|cloud_recycle",
		"POST " + prefix + "/plans/{id}/cancel":                 "cloud_organize|cloud_recycle",
		"POST " + prefix + "/plans/{id}/retry-failed":           "cloud_organize|cloud_recycle",
		"POST " + prefix + "/plans/{id}/recycle-receipt":        "cloud_recycle",
		"POST " + prefix + "/plans/{id}/items/{item_id}/revert": "cloud_recycle",
	} {
		if got := spec.Routes[route]; got != want {
			t.Errorf("%s scope = %q, want %q", route, got, want)
		}
	}
	var missingScope []string
	for route, scopeVal := range spec.Routes {
		if !allowedScopes[scopeVal] {
			missingScope = append(missingScope, route+" (x-required-scope="+scopeVal+")")
		}
	}
	if len(missingScope) > 0 {
		sort.Strings(missingScope)
		t.Fatalf("openapi.yaml operations missing valid x-required-scope:\n  - %s", strings.Join(missingScope, "\n  - "))
	}

	var missingInSpec []string
	for route := range actualRoutes {
		if _, exists := spec.Routes[route]; !exists {
			missingInSpec = append(missingInSpec, route)
		}
	}
	var extraInSpec []string
	for route := range spec.Routes {
		if !actualRoutes[route] {
			extraInSpec = append(extraInSpec, route)
		}
	}

	if len(missingInSpec) > 0 || len(extraInSpec) > 0 {
		sort.Strings(missingInSpec)
		sort.Strings(extraInSpec)
		t.Fatalf(
			"OpenAPI / chi route parity mismatch!\nMissing in docs/openapi.yaml (%d):\n  %s\nExtra in docs/openapi.yaml not mounted in chi (%d):\n  %s",
			len(missingInSpec), strings.Join(missingInSpec, "\n  "),
			len(extraInSpec), strings.Join(extraInSpec, "\n  "),
		)
	}

	if len(actualRoutes) < 100 {
		t.Fatalf("unexpectedly low /api/v1/* route count (%d); expected >= 100 routes across all 6 modules", len(actualRoutes))
	}
	t.Logf("OpenAPI 3.1.0 <-> chi route parity verified: %d /api/v1/* operations 100%% matched", len(actualRoutes))
}
