package authweb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// AuthKind 标识请求认证主体类型（管理员会话或分级 API Key）。
type AuthKind string

const (
	AuthKindSession AuthKind = "session"
	AuthKindAPIKey  AuthKind = "api_key"
)

// Scope 标识最小权限范围。除默认 read 外，其余权限均需独立授予。
type Scope string

const (
	ScopeRead          Scope = "read"
	ScopeOperate       Scope = "operate"
	ScopeCloudOrganize Scope = "cloud_organize"
	ScopeCloudRecycle  Scope = "cloud_recycle"

	MaxFileOpsRootCIDs = 50
)

var (
	scopeOrder        = [...]Scope{ScopeRead, ScopeOperate, ScopeCloudOrganize, ScopeCloudRecycle}
	ErrInvalidScope   = errors.New("invalid api key scope")
	ErrAPIKeyNotFound = errors.New("api key not found")
	ErrAPIKeyInactive = errors.New("api key is inactive")
)

type principalCtxKey struct{}

// FileOpsGrant 限定密钥可操作的单一账号和目录子树，实际权限还需与账号策略取交集。
type FileOpsGrant struct {
	AccountID       string   `json:"account_id"`
	AllowedRootCIDs []string `json:"allowed_root_cids"`
}

func (g *FileOpsGrant) valid() bool {
	if g == nil || g.AccountID == "" || strings.TrimSpace(g.AccountID) != g.AccountID ||
		len(g.AllowedRootCIDs) == 0 || len(g.AllowedRootCIDs) > MaxFileOpsRootCIDs {
		return false
	}
	for _, cid := range g.AllowedRootCIDs {
		// 与双通道协议一致，根目录为单个 0，其余 CID 为无前导零的十进制 uint64。
		if len(cid) > 1 && cid[0] == '0' {
			return false
		}
		if _, err := strconv.ParseUint(cid, 10, 64); err != nil {
			return false
		}
	}
	return true
}

func (g *FileOpsGrant) clone() *FileOpsGrant {
	if g == nil {
		return nil
	}
	return &FileOpsGrant{AccountID: g.AccountID, AllowedRootCIDs: slices.Clone(g.AllowedRootCIDs)}
}

func (g *FileOpsGrant) equal(other *FileOpsGrant) bool {
	if g == nil || other == nil {
		return g == other
	}
	return g.AccountID == other.AccountID && slices.Equal(g.AllowedRootCIDs, other.AllowedRootCIDs)
}

// Principal 表示已通过鉴权的请求主体（管理员 Session 或分级 API Key）。
type Principal struct {
	Kind         AuthKind      `json:"kind"`
	User         *User         `json:"user,omitempty"`
	APIKeyID     string        `json:"api_key_id,omitempty"`
	APIKeyName   string        `json:"api_key_name,omitempty"`
	KeyPrefix    string        `json:"key_prefix,omitempty"`
	Scopes       []Scope       `json:"scopes"`
	FileOpsGrant *FileOpsGrant `json:"fileops_grant,omitempty"`
}

// SessionPrincipal 构造管理员 Session 对应的认证主体。
func SessionPrincipal(u User) Principal {
	userCopy := u
	return Principal{
		Kind:   AuthKindSession,
		User:   &userCopy,
		Scopes: []Scope{ScopeRead, ScopeOperate},
	}
}

// IsAdminSession 仅当当前主体为有效管理员会话时返回 true；任何 API Key 均返回 false。
func (p Principal) IsAdminSession() bool {
	return p.Kind == AuthKindSession && p.User != nil
}

// HasScope 判断当前主体是否拥有指定最小权限范围。
// 管理员拥有全部合法权限。密钥只认显式权限，云端写还要求有效绑定。
func (p Principal) HasScope(target Scope) bool {
	if !slices.Contains(scopeOrder[:], target) {
		return false
	}
	if p.IsAdminSession() {
		return true
	}
	if p.Kind != AuthKindAPIKey || !slices.Contains(p.Scopes, target) {
		return false
	}
	if target == ScopeCloudOrganize || target == ScopeCloudRecycle {
		return p.FileOpsGrant.valid()
	}
	return true
}

// HasAnyScope 判断是否至少拥有一个目标权限，空列表不放行。
func (p Principal) HasAnyScope(targets ...Scope) bool {
	for _, target := range targets {
		if p.HasScope(target) {
			return true
		}
	}
	return false
}

// EffectiveScopes 用于能力展示。会话沿用既有两项，云端权限由 HasScope 和服务层策略判定。
func (p Principal) EffectiveScopes() []Scope {
	if p.IsAdminSession() {
		return []Scope{ScopeRead, ScopeOperate}
	}
	out := make([]Scope, 0, len(scopeOrder))
	for _, scope := range scopeOrder {
		if p.HasScope(scope) {
			out = append(out, scope)
		}
	}
	return out
}

func (p Principal) clone() Principal {
	cp := p
	cp.FileOpsGrant = p.FileOpsGrant.clone()
	if p.User != nil {
		u := *p.User
		cp.User = &u
	}
	if len(p.Scopes) > 0 {
		cp.Scopes = append([]Scope(nil), p.Scopes...)
	} else {
		cp.Scopes = []Scope{}
	}
	return cp
}

// NormalizeScopes 去重并按固定顺序返回权限。所有组合仅隐含 read。
func NormalizeScopes(raw []Scope) ([]Scope, error) {
	seen := map[Scope]bool{ScopeRead: true}
	for _, item := range raw {
		norm := Scope(strings.ToLower(strings.TrimSpace(string(item))))
		if !slices.Contains(scopeOrder[:], norm) {
			return nil, fmt.Errorf("%w: unsupported scope %q", ErrInvalidScope, string(item))
		}
		seen[norm] = true
	}
	out := make([]Scope, 0, len(seen))
	for _, scope := range scopeOrder {
		if seen[scope] {
			out = append(out, scope)
		}
	}
	return out, nil
}

// ParseScopes 将字符串切片校验并归一化为标准 Scope 切片。
func ParseScopes(raw []string) ([]Scope, error) {
	if len(raw) == 0 {
		return NormalizeScopes(nil)
	}
	scopes := make([]Scope, len(raw))
	for i, s := range raw {
		scopes[i] = Scope(s)
	}
	return NormalizeScopes(scopes)
}

// WithPrincipal 将认证主体注入请求上下文；若主体为 Admin Session 则同步兼容 UserFromContext。
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	cp := p.clone()
	ctx = context.WithValue(ctx, principalCtxKey{}, cp)
	if cp.IsAdminSession() {
		ctx = withUser(ctx, *cp.User)
	}
	return ctx
}

// PrincipalFromContext 从请求上下文读取已认证主体。
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	if ctx == nil {
		return Principal{}, false
	}
	p, ok := ctx.Value(principalCtxKey{}).(Principal)
	if !ok {
		return Principal{}, false
	}
	return p.clone(), true
}
