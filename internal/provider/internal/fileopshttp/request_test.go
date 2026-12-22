package fileopshttp

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestScopedRequest(t *testing.T) {
	base := &http.Client{}
	ctx := context.Background()
	if Client(ctx, base) != base {
		t.Fatal("unrelated client changed")
	}
	blocked := errors.New("blocked")
	ctx = WithQuota(ctx, func(context.Context) error { return blocked })
	ctx = ForRequest(ctx)
	if !errors.Is(WaitExtra(ctx), blocked) {
		t.Fatal("quota callback lost")
	}
	c := Client(ctx, base)
	if c.CheckRedirect == nil || c.CheckRedirect(nil, nil) == nil || base.CheckRedirect != nil {
		t.Fatal("redirect policy missing or leaked")
	}
}
