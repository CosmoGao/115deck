// Package fileops 装配云端文件管理模块。路由外层仍需服务端的逐项权限中间件。
package fileops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/authweb"
	core "github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/module"
)

type ActorExtractor func(context.Context) core.ActorAuth

type Module struct {
	svc   *core.Service
	actor ActorExtractor
}

var _ module.DeckModule = (*Module)(nil)

func NewModule(svc *core.Service, extract ActorExtractor) *Module {
	if extract == nil {
		extract = defaultActor
	}
	return &Module{svc, extract}
}

func defaultActor(ctx context.Context) core.ActorAuth {
	p, ok := authweb.PrincipalFromContext(ctx)
	if !ok || !p.HasScope(authweb.ScopeRead) {
		return core.ActorAuth{}
	}
	a := core.ActorAuth{Kind: string(p.Kind), ActorID: p.APIKeyID}
	if p.IsAdminSession() {
		a.IsAdmin = true
		a.ActorID = p.User.ID
	}
	return a
}

func (m *Module) Service() *core.Service { return m.svc }

func (m *Module) Start(ctx context.Context) error { return m.svc.Start(ctx) }

func (m *Module) Stop(ctx context.Context) { m.svc.Stop(ctx) }

func (m *Module) Meta() module.ModuleMeta {
	// 关闭写开关时仍挂载历史和策略查询。
	return module.ModuleMeta{ID: "fileops", Name: "云端文件管理", Version: "0.4.0", Enabled: true, Description: "授权目录内的逐项预览、确认、整理与回收还原",
		RequiredCapabilities: []module.Capability{module.CapCloudFileOps}, ProvidedCapabilities: []module.Capability{module.CapCloudFileOps}}
}

type handler func(context.Context, *http.Request, core.ActorAuth) (any, error)

func (m *Module) wrap(status int, handle handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := m.actor(r.Context())
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if m.svc == nil {
			writeError(w, core.ErrorCode("service_unavailable"))
			return
		}
		if a.Kind == "" && !a.IsAdmin {
			writeError(w, core.ErrInsufficientScope)
			return
		}
		result, err := handle(r.Context(), r, a)
		if err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(result)
	}
}

func (m *Module) RegisterRoutes(r chi.Router) {
	r.Get("/policies/{account_id}", m.wrap(http.StatusOK, func(ctx context.Context, r *http.Request, _ core.ActorAuth) (any, error) {
		return m.svc.GetPolicy(ctx, chi.URLParam(r, "account_id"))
	}))
	r.Put("/policies/{account_id}", m.wrap(http.StatusOK, func(ctx context.Context, r *http.Request, a core.ActorAuth) (any, error) {
		if !a.IsAdmin {
			return nil, core.ErrAdminRequired
		}
		var req core.UpdatePolicyRequest
		if err := decode(r, &req, false); err != nil {
			return nil, err
		}
		return m.svc.UpdatePolicy(ctx, a, chi.URLParam(r, "account_id"), req)
	}))
	r.Post("/plans", m.wrap(http.StatusCreated, func(ctx context.Context, r *http.Request, a core.ActorAuth) (any, error) {
		var req core.CreatePlanRequest
		if err := decode(r, &req, false); err != nil {
			return nil, err
		}
		return m.svc.CreatePlan(ctx, a, req)
	}))
	r.Get("/plans", m.wrap(http.StatusOK, func(ctx context.Context, r *http.Request, _ core.ActorAuth) (any, error) {
		f, err := filter(r)
		if err != nil {
			return nil, err
		}
		return m.svc.ListPlans(ctx, f)
	}))
	r.Get("/plans/{id}", m.wrap(http.StatusOK, func(ctx context.Context, r *http.Request, _ core.ActorAuth) (any, error) {
		return m.svc.GetPlan(ctx, chi.URLParam(r, "id"))
	}))
	r.Get("/plans/{id}/items", m.wrap(http.StatusOK, func(ctx context.Context, r *http.Request, _ core.ActorAuth) (any, error) {
		f, err := filter(r)
		if err != nil {
			return nil, err
		}
		return m.svc.ListItems(ctx, chi.URLParam(r, "id"), f)
	}))
	r.Post("/plans/{id}/execute", m.wrap(http.StatusAccepted, func(ctx context.Context, r *http.Request, a core.ActorAuth) (any, error) {
		var req core.ExecuteRequest
		if err := decode(r, &req, false); err != nil {
			return nil, err
		}
		return m.svc.ExecutePlan(ctx, a, chi.URLParam(r, "id"), req)
	}))
	r.Post("/plans/{id}/cancel", m.wrap(http.StatusOK, func(ctx context.Context, r *http.Request, a core.ActorAuth) (any, error) {
		if err := decode(r, &struct{}{}, true); err != nil {
			return nil, err
		}
		return m.svc.CancelPlan(ctx, a, chi.URLParam(r, "id"))
	}))
	r.Post("/plans/{id}/retry-failed", m.wrap(http.StatusAccepted, func(ctx context.Context, r *http.Request, a core.ActorAuth) (any, error) {
		var req core.RetryRequest
		if err := decode(r, &req, true); err != nil {
			return nil, err
		}
		return m.svc.RetryFailed(ctx, a, chi.URLParam(r, "id"), req)
	}))
	r.Post("/plans/{id}/recycle-receipt", m.wrap(http.StatusOK, func(ctx context.Context, r *http.Request, a core.ActorAuth) (any, error) {
		var req struct {
			Mode string `json:"mode"`
		}
		if err := decode(r, &req, false); err != nil {
			return nil, err
		}
		return m.svc.VerifyRecycleReceipt(ctx, a, chi.URLParam(r, "id"), req.Mode)
	}))
	r.Post("/plans/{id}/items/{item_id}/revert", m.wrap(http.StatusOK, func(ctx context.Context, r *http.Request, a core.ActorAuth) (any, error) {
		if err := decode(r, &struct{}{}, true); err != nil {
			return nil, err
		}
		return m.svc.RevertRecycledItem(ctx, a, chi.URLParam(r, "id"), chi.URLParam(r, "item_id"))
	}))
}

func filter(r *http.Request) (core.ListFilter, error) {
	q := r.URL.Query()
	f := core.ListFilter{AccountID: q.Get("account_id"), Status: q.Get("status")}
	for name, field := range map[string]*int{"page": &f.Page, "page_size": &f.PageSize, "limit": &f.PageSize} {
		if !q.Has(name) {
			continue
		}
		n, err := strconv.Atoi(q.Get(name))
		if err != nil || n < 1 || n > 1<<30 || *field != 0 {
			return f, core.ErrInvalid
		}
		*field = n
	}
	return f, nil
}

func decode[T any](r *http.Request, dst *T, optional bool) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 2<<20))
	dec.DisallowUnknownFields()
	err := dec.Decode(&dst)
	if errors.Is(err, io.EOF) && optional {
		return nil
	}
	if err != nil || dst == nil || dec.Decode(new(any)) != io.EOF {
		return core.ErrInvalid
	}
	return nil
}

func writeError(w http.ResponseWriter, err error) {
	c := core.Code(err)
	status := http.StatusConflict
	switch c {
	case core.ErrInsufficientScope, core.ErrAdminRequired, core.ErrOutOfScope, core.ErrPolicyDisabled, core.ErrRecycleDenied, "action_not_allowed":
		status = http.StatusForbidden
	case core.ErrInvalid, "root_confirmation_required", "batch_limit_exceeded", "invalid_name":
		status = http.StatusBadRequest
	case core.ErrNotFound:
		status = http.StatusNotFound
	case "risk_circuit_open":
		status = http.StatusTooManyRequests
	case "service_unavailable":
		status = http.StatusServiceUnavailable
	case "operation_failed":
		status = http.StatusInternalServerError
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": string(c), "message": string(c)}})
}
