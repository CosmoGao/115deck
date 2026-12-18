package authweb

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// AuthKind 标识请求认证主体类型（管理员会话或分级 API Key）。
type AuthKind string

const (
	AuthKindSession AuthKind = "session"
	AuthKindAPIKey  AuthKind = "api_key"
)

// Scope 标识分级最小权限范围：仅允许 read（默认）与 operate 两级，严禁宽泛或越权 Scope。
type Scope string

const (
	ScopeRead    Scope = "read"
	ScopeOperate Scope = "operate"
)

var (
	ErrInvalidScope   = errors.New("invalid api key scope")
	ErrAPIKeyNotFound = errors.New("api key not found")
)

type principalCtxKey struct{}

// Principal 表示已通过鉴权的请求主体（管理员 Session 或分级 API Key）。
type Principal struct {
	Kind       AuthKind `json:"kind"`
	User       *User    `json:"user,omitempty"`
	APIKeyID   string   `json:"api_key_id,omitempty"`
	APIKeyName string   `json:"api_key_name,omitempty"`
	KeyPrefix  string   `json:"key_prefix,omitempty"`
	Scopes     []Scope  `json:"scopes"`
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
// Admin Session 拥有 read 与 operate；API Key 严格按自身 Scopes 判定；非法 Scope 一律返回 false。
func (p Principal) HasScope(target Scope) bool {
	if target != ScopeRead && target != ScopeOperate {
		return false
	}
	if p.IsAdminSession() {
		return true
	}
	if p.Kind != AuthKindAPIKey {
		return false
	}
	for _, s := range p.Scopes {
		if s == target {
			return true
		}
	}
	return false
}

// EffectiveScopes 返回主体当前生效且去重有序的合法 Scope 列表。
func (p Principal) EffectiveScopes() []Scope {
	if p.IsAdminSession() {
		return []Scope{ScopeRead, ScopeOperate}
	}
	if p.Kind != AuthKindAPIKey {
		return []Scope{}
	}
	hasRead := false
	hasOperate := false
	for _, s := range p.Scopes {
		switch s {
		case ScopeRead:
			hasRead = true
		case ScopeOperate:
			hasOperate = true
		}
	}
	out := make([]Scope, 0, 2)
	if hasRead {
		out = append(out, ScopeRead)
	}
	if hasOperate {
		out = append(out, ScopeOperate)
	}
	return out
}

func (p Principal) clone() Principal {
	cp := p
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

// NormalizeScopes 校验并归一化 API Key 权限列表：
// - 空输入默认归一化为 ["read"]；
// - 授予 operate 时自动归一化为去重有序的 ["read", "operate"]；
// - 任何非法或越权 Scope（如 admin、write、*、空字符串）均返回 ErrInvalidScope。
func NormalizeScopes(raw []Scope) ([]Scope, error) {
	if len(raw) == 0 {
		return []Scope{ScopeRead}, nil
	}
	hasRead := false
	hasOperate := false
	for _, item := range raw {
		norm := Scope(strings.ToLower(strings.TrimSpace(string(item))))
		switch norm {
		case ScopeRead:
			hasRead = true
		case ScopeOperate:
			hasOperate = true
		default:
			return nil, fmt.Errorf("%w: unsupported scope %q", ErrInvalidScope, string(item))
		}
	}
	if hasOperate {
		return []Scope{ScopeRead, ScopeOperate}, nil
	}
	if hasRead {
		return []Scope{ScopeRead}, nil
	}
	return []Scope{ScopeRead}, nil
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
