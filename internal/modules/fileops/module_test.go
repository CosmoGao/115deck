package fileops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	core "github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/module"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/go-chi/chi/v5"
)

type runtime struct {
	provider.CloudProvider
	router *provider.Router
	guard  *risk.Guard
	name   string
}

func (r *runtime) GetRouter(context.Context, string) (*provider.Router, error) { return r.router, nil }

func (r *runtime) RiskGuard() *risk.Guard { return r.guard }

func (r *runtime) InspectRemoteFile(ctx context.Context, account, id string) (*provider.FileInfo, error) {
	return r.router.GetFileInfo(ctx, id)
}

func (r *runtime) Capabilities() provider.Capabilities {
	return provider.Capabilities{Channel: provider.ChannelOpenAPI, FileInfo: true, ListDir: true, Rename: true}
}

func (r *runtime) GetFileInfo(_ context.Context, id string) (*provider.FileInfo, error) {
	f := &provider.FileInfo{FileID: id, ParentCID: "0", Name: "library", Ancestors: []provider.PathAncestor{{CID: "0"}}, IsDir: true}
	if id == "21" {
		f.IsDir = false
		f.ParentCID = "10"
		f.Name = r.name
		f.Ancestors = append(f.Ancestors, provider.PathAncestor{CID: "10"})
	}
	return f, nil
}

func (r *runtime) ListDir(_ context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	return &provider.DirListing{CID: cid, Total: 1, Entries: []provider.DirEntry{{FileID: "21", Name: r.name, ParentCID: "10"}}}, nil
}

func (r *runtime) Rename(_ context.Context, id, name string) (*provider.RenameResult, error) {
	r.name = name
	return &provider.RenameResult{FileID: id, Name: name}, nil
}

func (r *runtime) Move(context.Context, string, string) (*provider.MoveResult, error) {
	panic("意外移动")
}

func setup(t *testing.T, enabled bool, actor ActorExtractor) (http.Handler, events.Bus) {
	ctx := t.Context()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "demo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err = database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = database.Exec("INSERT INTO accounts(id,name,created_at,updated_at) VALUES('demo','demo','','')"); err != nil {
		t.Fatal(err)
	}
	r := &runtime{guard: risk.NewGuard(risk.Config{Burst: 100, Sleep: func(context.Context, time.Duration) error { return nil }}), name: "a"}
	r.router = provider.NewRouter(provider.RouterConfig{AccountID: "demo", RiskGuard: r.guard, OpenAPI: r})
	bus := events.NewMemoryBus()
	m := NewModule(core.NewService(core.ServiceConfig{DB: database, Accounts: r, Enabled: enabled, EventBus: bus}), actor)
	if err = m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Stop(context.Background()) })
	reg := module.NewRegistry()
	if err = reg.Register(m); err != nil {
		t.Fatal(err)
	}
	caps := reg.EnabledCapabilities()
	if len(caps) != 1 || caps[0] != module.CapCloudFileOps || m.Service().Enabled() != enabled {
		t.Fatal(m.Meta())
	}
	router := chi.NewRouter()
	router.Route("/api/v1", reg.MountRoutes)
	return router, bus
}

const policy = `{"enabled":true,"allowed_root_cids":["10"],"allowed_actions":["rename"]}`
const preview = `{"account_id":"demo","items":[{"action":"rename","file_id":"21","target_name":"b"}]}`

func call(t *testing.T, h http.Handler, ctx context.Context, method, path, body string, status int, code string) string {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, method, "/api/v1/modules/fileops"+path, strings.NewReader(body))
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != status || !strings.Contains(res.Body.String(), code) {
		t.Fatalf("%s %s 预期 %d/%s，实际 %d %s", method, path, status, code, res.Code, res.Body)
	}
	return res.Body.String()
}

func TestDefaultActorAndDisabled(t *testing.T) {
	h, _ := setup(t, false, nil)
	admin := authweb.WithPrincipal(t.Context(), authweb.SessionPrincipal(authweb.User{ID: "demo"}))
	key := authweb.WithPrincipal(t.Context(), authweb.Principal{Kind: authweb.AuthKindAPIKey, APIKeyID: "reader", Scopes: []authweb.Scope{authweb.ScopeRead, authweb.ScopeOperate}})
	call(t, h, t.Context(), "GET", "/plans", "", 403, "insufficient_scope")
	call(t, h, key, "PUT", "/policies/demo", policy, 403, "admin_session_required")
	call(t, h, admin, "PUT", "/policies/demo", policy, 200, "allowed_actions")
	call(t, h, key, "GET", "/policies/demo", "", 200, "rename")
	for path, body := range map[string]string{"/plans": preview, "/plans/a/execute": "{}", "/plans/a/retry-failed": "", "/plans/a/items/b/revert": ""} {
		call(t, h, admin, "POST", path, body, 409, "fileops_disabled")
	}
	h, _ = setup(t, true, nil)
	call(t, h, admin, "PUT", "/policies/demo", policy, 200, "enabled")
	call(t, h, key, "POST", "/plans", preview, 403, "insufficient_scope")
	for _, invalid := range []string{"null", preview + "{}", `{"is_admin":true}`, "{"} {
		call(t, h, admin, "POST", "/plans", invalid, 400, "invalid_input")
	}
	call(t, h, admin, "GET", "/plans?page=-1", "", 400, "invalid_input")
	call(t, h, admin, "POST", "/plans/a/items/b/revert", `{"recycle_item_id":"1"}`, 400, "invalid_input")
}

func TestInjectedActorAndRoutes(t *testing.T) {
	ctx := t.Context()
	actor := core.ActorAuth{Kind: "session", IsAdmin: true, ActorID: "admin"}
	h, bus := setup(t, true, func(context.Context) core.ActorAuth { return actor })
	call(t, h, ctx, "PUT", "/policies/demo", policy, 200, "rename")
	actor = core.ActorAuth{Kind: "api_key", ActorID: "demo", CanOrganize: true, BoundAccountID: "demo", BoundRootCIDs: []string{"10"}}
	start := func() core.Plan {
		var p core.Plan
		if err := json.Unmarshal([]byte(call(t, h, ctx, "POST", "/plans", preview, 201, "planned_mkdirs")), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := start()
	call(t, h, ctx, "POST", "/plans/"+p.ID+"/cancel", "", 200, "cancelled")
	p = start()
	base := "/plans/" + p.ID
	call(t, h, ctx, "GET", "/plans?account_id=demo&limit=1&status=previewed", "", 200, p.ID)
	call(t, h, ctx, "GET", base, "", 200, p.PlanDigest)
	call(t, h, ctx, "POST", base+"/execute", `{"plan_digest":"wrong","idempotency_key":"key"}`, 409, "plan_digest_mismatch")
	ch, unsubscribe := bus.Subscribe(ctx, 32)
	defer unsubscribe()
	call(t, h, ctx, "POST", base+"/execute", fmt.Sprintf(`{"plan_digest":"%s","idempotency_key":"key"}`, p.PlanDigest), 202, "running")
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e := <-ch:
			if e.Type == "fileops.plan_completed" {
				call(t, h, ctx, "GET", base+"/items?page_size=1&status=succeeded", "", 200, `"actual_name":"b"`)
				call(t, h, ctx, "POST", base+"/retry-failed", "", 202, "completed")
				call(t, h, ctx, "POST", base+"/items/"+p.Items[0].ID+"/revert", "{}", 403, "insufficient_scope")
				return
			}
		case <-timeout:
			t.Fatal("未收到终态事件")
		}
	}
}
