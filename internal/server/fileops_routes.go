package server

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/fileops"
)

// 按注册时的固定路由绑定权限，避免根据请求 URL 后缀分派还原权限。
type fileOpsRouter struct {
	chi.Router
	enabled bool
}

func (r fileOpsRouter) Put(pattern string, h http.HandlerFunc) {
	r.With(authweb.RequireAdminSession).Put(pattern, r.write(h))
}

func (r fileOpsRouter) Post(pattern string, h http.HandlerFunc) {
	var guard func(http.Handler) http.Handler
	switch pattern {
	case "/plans", "/plans/{id}/execute", "/plans/{id}/cancel", "/plans/{id}/retry-failed":
		guard = authweb.RequireAnyScope(authweb.ScopeCloudOrganize, authweb.ScopeCloudRecycle)
	case "/plans/{id}/recycle-receipt", "/plans/{id}/items/{item_id}/revert":
		guard = authweb.RequireScope(authweb.ScopeCloudRecycle)
	default:
		panic("missing fileops scope for " + pattern)
	}
	r.With(guard).Post(pattern, r.write(h))
}

func (r fileOpsRouter) write(h http.HandlerFunc) http.HandlerFunc {
	if r.enabled {
		return h
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		writeAPIError(w, http.StatusConflict, string(fileops.ErrFileOpsDisabled), "cloud file operations are disabled")
	}
}
