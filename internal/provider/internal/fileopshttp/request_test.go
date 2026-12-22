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
	if client, err := ClientForSend(ctx, base); client != base || err != nil {
		t.Fatal("unrelated client changed")
	}
	blocked := errors.New("blocked")
	var waits, checks int
	ctx = WithGuard(ctx, func(context.Context) error {
		waits++
		return nil
	}, func() error {
		checks++
		if checks > 1 {
			return blocked
		}
		return nil
	})
	ctx = ForRequest(ctx)
	c, err := ClientForSend(ctx, base)
	if err != nil || waits != 0 || checks != 1 {
		t.Fatalf("unexpected initial guard: waits=%d checks=%d err=%v", waits, checks, err)
	}
	if c.CheckRedirect == nil || c.CheckRedirect(nil, nil) == nil || base.CheckRedirect != nil {
		t.Fatal("redirect policy missing or leaked")
	}
	if err := WaitExtra(ctx); err != nil {
		t.Fatal(err)
	}
	if client, err := ClientForSend(ctx, base); client != nil || !errors.Is(err, blocked) || waits != 1 || checks != 2 {
		t.Fatalf("unexpected retry guard: waits=%d checks=%d err=%v", waits, checks, err)
	}
	cancelled, cancel := context.WithCancel(ForRequest(t.Context()))
	cancel()
	if client, err := ClientForSend(cancelled, base); client != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled request: %v", err)
	}
}
