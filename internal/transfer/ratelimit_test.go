package transfer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

func TestRateLimiterUnlimitedAndFixedRate(t *testing.T) {
	data := makeDeterministicData(128 * int(KiB))

	// 1. 0 表示不限速，应毫秒级完成。
	unlimited := NewRateLimiter(0)
	start := time.Now()
	got, err := io.ReadAll(NewRateLimitedReader(context.Background(), bytes.NewReader(data), unlimited))
	if err != nil {
		t.Fatalf("unlimited read failed: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("unlimited data mismatch")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("expected unlimited read < 200ms, got %v", elapsed)
	}

	// 2. 限速 160 KB/s 读取 128 KiB，理论耗时约 0.8s（扣除首片 ~50ms 突发约 0.75s）。
	limited := NewRateLimiter(160)
	if limited.LimitKBps() != 160 {
		t.Fatalf("expected LimitKBps=160, got %d", limited.LimitKBps())
	}
	start = time.Now()
	got, err = io.ReadAll(NewRateLimitedReader(context.Background(), bytes.NewReader(data), limited))
	if err != nil {
		t.Fatalf("limited read failed: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("limited data mismatch")
	}
	elapsed := time.Since(start)
	if elapsed < 550*time.Millisecond || elapsed > 1400*time.Millisecond {
		t.Fatalf("expected 128KiB @ 160KB/s to take within [550ms, 1400ms], got %v", elapsed)
	}
}

func TestRateLimiterHotAdjustmentAndCancel(t *testing.T) {
	// 1. 运行中热调速：初始 16 KB/s（读 128 KiB 理论需 8s），120ms 后热调至不限速，应在 1s 内快速完成。
	data := makeDeterministicData(128 * int(KiB))
	limiter := NewRateLimiter(16)

	go func() {
		time.Sleep(120 * time.Millisecond)
		limiter.SetLimitKBps(0)
	}()

	start := time.Now()
	got, err := io.ReadAll(NewRateLimitedReader(context.Background(), bytes.NewReader(data), limiter))
	if err != nil {
		t.Fatalf("hot-adjusted read failed: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("hot-adjusted data mismatch")
	}
	elapsed := time.Since(start)
	if elapsed < 100*time.Millisecond || elapsed > 1000*time.Millisecond {
		t.Fatalf("expected hot-adjusted read within [100ms, 1000ms], got %v", elapsed)
	}

	// 2. 运行中动态下调速率并响应 ctx.Done() 立即取消。
	slow := NewRateLimiter(4) // 4 KB/s
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()

	start = time.Now()
	_, err = io.ReadAll(NewRateLimitedReader(ctx, bytes.NewReader(data), slow))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("expected prompt cancellation < 400ms, got %v", elapsed)
	}
}

func TestRateLimiterConcurrentSharedHotUpdate(t *testing.T) {
	// 多协程共享同一 RateLimiter 且同时热调速率，用于 -race 竞态验证。
	limiter := NewRateLimiter(512)
	payload := makeDeterministicData(32 * int(KiB))

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := io.ReadAll(NewRateLimitedReader(context.Background(), bytes.NewReader(payload), limiter))
			if err != nil {
				t.Errorf("concurrent read failed: %v", err)
				return
			}
			if !bytes.Equal(got, payload) {
				t.Errorf("concurrent payload mismatch")
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		rates := []int64{256, 1024, 0, 512, 0}
		for _, r := range rates {
			limiter.SetLimitKBps(r)
			time.Sleep(15 * time.Millisecond)
		}
	}()

	wg.Wait()
}
