// Package fileopshttp 仅对文件管理请求施加附加的传输约束。
package fileopshttp

import (
	"context"
	"errors"
	"net/http"
)

type quotaKey struct{}
type waitFunc func(context.Context) error

// WithQuota 将本次操作绑定到路由器的账号配额，首个请求已经由路由器限流。
func WithQuota(ctx context.Context, wait waitFunc) context.Context {
	return context.WithValue(ctx, quotaKey{}, wait)
}

// ForRequest 直接使用适配器时也禁止重定向，不覆盖由路由器传入的配额回调。
func ForRequest(ctx context.Context) context.Context {
	if _, ok := ctx.Value(quotaKey{}).(waitFunc); ok {
		return ctx
	}
	return WithQuota(ctx, nil)
}

// WaitExtra 目录补查或刷新后重试前重新检查熔断并申请配额。
func WaitExtra(ctx context.Context) error {
	if wait, ok := ctx.Value(quotaKey{}).(waitFunc); ok && wait != nil {
		return wait(ctx)
	}
	return ctx.Err()
}

// Client 防止重定向重放写请求或跳转到计划外的端点。其他操作沿用原客户端。
func Client(ctx context.Context, base *http.Client) *http.Client {
	if _, ok := ctx.Value(quotaKey{}).(waitFunc); !ok {
		return base
	}
	c := *base
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("file operation redirect refused") }
	return &c
}
