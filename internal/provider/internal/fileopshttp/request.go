// Package fileopshttp 仅对文件管理请求施加附加的传输约束。
package fileopshttp

import (
	"context"
	"errors"
	"net/http"
)

type guardKey struct{}
type requestGuard struct {
	waitExtra  func(context.Context) error
	beforeSend func() error
}

// WithGuard 首次配额已由路由器申请。凭据就绪后的检查不再扣减配额。
func WithGuard(ctx context.Context, waitExtra func(context.Context) error, beforeSend func() error) context.Context {
	return context.WithValue(ctx, guardKey{}, requestGuard{waitExtra, beforeSend})
}

// ForRequest 直接使用适配器时也禁止重定向，不覆盖路由器传入的检查。
func ForRequest(ctx context.Context) context.Context {
	if _, ok := ctx.Value(guardKey{}).(requestGuard); ok {
		return ctx
	}
	return WithGuard(ctx, nil, nil)
}

// WaitExtra 目录补查或刷新后重试前重新检查熔断并申请配额。
func WaitExtra(ctx context.Context) error {
	if guard, ok := ctx.Value(guardKey{}).(requestGuard); ok && guard.waitExtra != nil {
		return guard.waitExtra(ctx)
	}
	return ctx.Err()
}

// ClientForSend 在每次 HTTP 发送前复查凭据等待期间的熔断和策略变化，并禁止重定向重放。
func ClientForSend(ctx context.Context, base *http.Client) (*http.Client, error) {
	guard, ok := ctx.Value(guardKey{}).(requestGuard)
	if !ok {
		return base, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if guard.beforeSend != nil {
		if err := guard.beforeSend(); err != nil {
			return nil, err
		}
	}
	c := *base
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("file operation redirect refused") }
	return &c, nil
}
