package module

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
)

// Capability 标识 115Deck 平台与模块依赖或提供的能力键。
type Capability string

const (
	CapUpload       Capability = "upload"
	CapExportDir    Capability = "export_dir"
	CapInsights     Capability = "insights"
	CapDownloadURL  Capability = "download_url"
	CapOfflineTask  Capability = "offline_task"
	CapCloudFileOps Capability = "cloud_fileops"
	CapNotify       Capability = "notify"
)

// ModuleMeta 描述单个 DeckModule 的元数据与能力声明。
type ModuleMeta struct {
	ID                   string       `json:"id"`
	Name                 string       `json:"name"`
	Version              string       `json:"version"`
	Enabled              bool         `json:"enabled"`
	Description          string       `json:"description"`
	RequiredCapabilities []Capability `json:"required_capabilities"`
	ProvidedCapabilities []Capability `json:"provided_capabilities"`
}

// DeckModule 定义编译期强类型功能模块的统一注册契约。
type DeckModule interface {
	Meta() ModuleMeta
	RegisterRoutes(r chi.Router)
}

// Registry 管理已注册的 DeckModule 列表并提供路由挂载与能力汇总。
type Registry struct {
	mu      sync.RWMutex
	order   []string
	modules map[string]DeckModule
}

// NewRegistry 创建空的模块注册表。
func NewRegistry() *Registry {
	return &Registry{
		modules: make(map[string]DeckModule),
	}
}

// Register 注册模块；模块 ID 为空或重复时返回错误。
func (reg *Registry) Register(m DeckModule) error {
	if m == nil {
		return errors.New("module must not be nil")
	}
	meta := m.Meta()
	id := strings.TrimSpace(meta.ID)
	if id == "" {
		return errors.New("module id must not be empty")
	}

	reg.mu.Lock()
	defer reg.mu.Unlock()
	if _, exists := reg.modules[id]; exists {
		return fmt.Errorf("module %q already registered", id)
	}
	reg.order = append(reg.order, id)
	reg.modules[id] = m
	return nil
}

// Modules 按注册顺序返回模块列表。
func (reg *Registry) Modules() []DeckModule {
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	out := make([]DeckModule, 0, len(reg.order))
	for _, id := range reg.order {
		out = append(out, reg.modules[id])
	}
	return out
}

// ListMeta 返回所有已注册模块的元数据副本（切片字段确保不为 nil，便于 JSON 序列化）。
func (reg *Registry) ListMeta() []ModuleMeta {
	mods := reg.Modules()
	out := make([]ModuleMeta, 0, len(mods))
	for _, m := range mods {
		meta := m.Meta()
		if meta.RequiredCapabilities == nil {
			meta.RequiredCapabilities = []Capability{}
		}
		if meta.ProvidedCapabilities == nil {
			meta.ProvidedCapabilities = []Capability{}
		}
		out = append(out, meta)
	}
	return out
}

// EnabledCapabilities 汇总全部已启用模块所声明提供的能力集合（去重排序）。
func (reg *Registry) EnabledCapabilities() []Capability {
	mods := reg.Modules()
	set := make(map[Capability]struct{})
	for _, m := range mods {
		meta := m.Meta()
		if !meta.Enabled {
			continue
		}
		for _, c := range meta.ProvidedCapabilities {
			set[c] = struct{}{}
		}
	}
	caps := make([]Capability, 0, len(set))
	for c := range set {
		caps = append(caps, c)
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i] < caps[j] })
	return caps
}

// MountRoutes 将全部已启用模块的路由挂载至 /modules/{id} 命名空间下。
func (reg *Registry) MountRoutes(r chi.Router) {
	for _, m := range reg.Modules() {
		meta := m.Meta()
		if !meta.Enabled {
			continue
		}
		r.Route("/modules/"+meta.ID, func(sub chi.Router) {
			m.RegisterRoutes(sub)
		})
	}
}
