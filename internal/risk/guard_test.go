package risk

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/events"
)

func TestGuard_BackoffLadderAndManualResume(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	bus := events.NewMemoryBus()
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	evCh, unsub := bus.Subscribe(subCtx, 16)
	defer unsub()

	var observedStates []AccountState
	guard := NewGuard(Config{
		Clock:    clock,
		EventBus: bus,
		OnStateChange: func(st AccountState) {
			observedStates = append(observedStates, st)
		},
	})

	expectedBackoffs := []time.Duration{
		1 * time.Minute,
		5 * time.Minute,
		15 * time.Minute,
		60 * time.Minute,
		60 * time.Minute, // 封顶保持 60m
	}

	for i, wantBackoff := range expectedBackoffs {
		st := guard.TriggerCircuit("acc-1", TriggerRateLimit, "http 429")
		if !st.Paused {
			t.Fatalf("trip %d: expected Paused=true", i+1)
		}
		if st.TripCount != i+1 {
			t.Fatalf("trip %d: got tripCount=%d want %d", i+1, st.TripCount, i+1)
		}
		if st.Remaining != wantBackoff {
			t.Fatalf("trip %d: got remaining=%s want %s", i+1, st.Remaining, wantBackoff)
		}

		// 退避窗口内立即拒绝放行。
		err := guard.WaitRequest(context.Background(), "acc-1")
		if !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("trip %d: expected ErrCircuitOpen, got %v", i+1, err)
		}
		var openErr *CircuitOpenError
		if !errors.As(err, &openErr) || openErr.TripCount != i+1 {
			t.Fatalf("trip %d: unexpected CircuitOpenError: %#v", i+1, openErr)
		}

		// 窗口过半时仍处于熔断状态。
		advance(wantBackoff / 2)
		if err := guard.CheckCircuit("acc-1"); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("trip %d midpoint: expected ErrCircuitOpen, got %v", i+1, err)
		}

		// 推进至窗口期满后允许试探放行，且不重置 tripCount 以便连续失败升级退避。
		advance(wantBackoff - wantBackoff/2)
		if err := guard.CheckCircuit("acc-1"); err != nil {
			t.Fatalf("trip %d after expiry: expected nil, got %v", i+1, err)
		}
	}

	// 再次触发验证码熔断并通过人工解除恢复。
	st := guard.TriggerCircuit("acc-1", TriggerCaptcha, "captcha 911")
	if !st.Paused || st.Trigger != TriggerCaptcha {
		t.Fatalf("expected captcha pause state, got %+v", st)
	}
	resumed := guard.ResumeAccount("acc-1")
	if resumed.Paused || resumed.TripCount != 0 || resumed.Reason != "" {
		t.Fatalf("expected clean resumed state, got %+v", resumed)
	}
	if err := guard.CheckCircuit("acc-1"); err != nil {
		t.Fatalf("expected circuit closed after manual resume, got %v", err)
	}

	// 解除恢复后再次触发应从第 1 阶 1m 重新开始。
	stReset := guard.TriggerCircuit("acc-1", TriggerRateLimit, "http 405")
	if stReset.TripCount != 1 || stReset.Remaining != 1*time.Minute {
		t.Fatalf("expected reset backoff to 1m, got trip=%d remaining=%s", stReset.TripCount, stReset.Remaining)
	}

	// 验证退避期满后 RecordSuccess 清零阶梯计数。
	advance(1 * time.Minute)
	guard.RecordSuccess("acc-1")
	afterSuccess := guard.State("acc-1")
	if afterSuccess.Paused || afterSuccess.TripCount != 0 {
		t.Fatalf("expected zeroed state after success, got %+v", afterSuccess)
	}

	// 确认事件总线收到开启与解除事件。
	var openedCount, resumedCount int
	for {
		select {
		case ev := <-evCh:
			switch ev.Type {
			case EventCircuitOpened:
				openedCount++
			case EventCircuitResumed:
				resumedCount++
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	if openedCount != 7 || resumedCount != 1 {
		t.Fatalf("unexpected events: opened=%d resumed=%d", openedCount, resumedCount)
	}
	if len(observedStates) == 0 {
		t.Fatalf("expected OnStateChange callbacks to be invoked")
	}
}

func TestGuard_FileIntervalJitterAndCancel(t *testing.T) {
	var slept []time.Duration
	guard := NewGuard(Config{
		FileInterval: 2000 * time.Millisecond,
		FileJitter:   500 * time.Millisecond,
		JitterInt64: func(maxExclusive int64) int64 {
			if maxExclusive != int64(500*time.Millisecond)+1 {
				t.Errorf("unexpected jitter upper bound: %d", maxExclusive)
			}
			return int64(321 * time.Millisecond)
		},
		Sleep: func(ctx context.Context, d time.Duration) error {
			slept = append(slept, d)
			return ctx.Err()
		},
	})

	if err := guard.WaitFileInterval(context.Background(), "acc-2", -1, -1); err != nil {
		t.Fatalf("WaitFileInterval failed: %v", err)
	}
	if len(slept) != 1 || slept[0] != 2321*time.Millisecond {
		t.Fatalf("expected sleep 2321ms, got %v", slept)
	}

	// 取消上下文应立即返回错误。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := guard.WaitFileInterval(ctx, "acc-2", 50*time.Millisecond, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestGuard_HotRateLimitAdjustmentAndConcurrency(t *testing.T) {
	guard := NewGuard(Config{
		RequestsPerSecond: 1.0,
		Burst:             1,
	})

	// 默认 1 req/s，先消费突发令牌，再热调整至高吞吐验证无需重启即可生效。
	if err := guard.WaitRequest(context.Background(), "acc-rate"); err != nil {
		t.Fatalf("first request failed: %v", err)
	}

	guard.UpdateConfig(500.0, 10, 0, 0)
	st := guard.State("acc-rate")
	if st.RequestsPerSecond != 500.0 || st.Burst != 10 {
		t.Fatalf("expected hot-updated rate 500/10, got %+v", st)
	}

	// 单账号独立覆盖速率。
	guard.SetAccountRate("acc-custom", 200.0, 5)
	guard.UpdateConfig(100.0, 2, 0, 0)
	if custom := guard.State("acc-custom"); custom.RequestsPerSecond != 200.0 {
		t.Fatalf("expected custom account rate preserved at 200, got %+v", custom)
	}

	// 并发安全测试（配合 -race）。
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = guard.WaitRequest(context.Background(), "acc-rate")
			if idx%5 == 0 {
				guard.RecordSuccess("acc-rate")
			}
		}(i)
	}
	wg.Wait()
}
