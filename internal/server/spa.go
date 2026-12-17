package server

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

type spaHandler struct {
	fsys       fs.FS
	fileServer http.Handler
}

func newSPAHandler(fsys fs.FS) *spaHandler {
	var fileSrv http.Handler
	if fsys != nil {
		fileSrv = http.FileServerFS(fsys)
	}
	return &spaHandler{
		fsys:       fsys,
		fileServer: fileSrv,
	}
}

func (h *spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if h.fsys == nil {
		http.Error(w, "frontend assets not embedded", http.StatusServiceUnavailable)
		return
	}

	cleaned := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")

	// 拒绝暴露隐藏点文件（如 .gitkeep）。
	if hasHiddenSegment(cleaned) {
		http.NotFound(w, r)
		return
	}

	// 命中真实静态文件则直接托管；Vite 哈希产物（assets/*）开启长效不可变缓存。
	if cleaned != "" {
		if info, err := fs.Stat(h.fsys, cleaned); err == nil && !info.IsDir() {
			if strings.HasPrefix(cleaned, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			h.fileServer.ServeHTTP(w, r)
			return
		}
		// 明确缺失的静态资产路径直接返回 404，避免升级后旧版 chunk 请求回落为 text/html 造成 MIME 报错。
		if strings.HasPrefix(cleaned, "assets/") || strings.HasPrefix(cleaned, "brand/") {
			http.NotFound(w, r)
			return
		}
	}

	// SPA 客户端路由统一回落至 index.html。
	indexBytes, err := fs.ReadFile(h.fsys, "index.html")
	if err != nil {
		http.Error(w, "frontend assets not built yet (run npm run build inside web/)", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(indexBytes)
	}
}

func hasHiddenSegment(p string) bool {
	if p == "" {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}
