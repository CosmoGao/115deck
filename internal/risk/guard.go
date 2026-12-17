package risk

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/CosmoGao/115deck/internal/events"
)

const (
	// DefaultRequestsPerSecond 单账号默认全局令牌桶速率（<= 1 req/s）。
	DefaultRequestsPerSecond = 1.0
	// DefaultBurst 单账号默认令牌桶突发容量。
	DefaultBurst = 1
	// DefaultFileInterval 单文件请求默认基础间隔。
	DefaultFileInterval = 2000 * time.Millisecond
	// DefaultFileJitter 单文件请求默认随机抖动上限。
	DefaultFileJitter = 500 * time.Millisecond

	// EventCircuitOpened 风控熔断开启事件类型。
	EventCircuitOpened = "risk.circuit_opened"
	// EventCircuitResumed 风控熔断解除恢复事件类型。
	EventCircuitResumed = "risk.circuit_resumed"
)

// DefaultBackoffLadder 为 405/429/验证码熔断的默认指数退避阶梯：1m -> 5m -> 15m -> 60m。
var DefaultBackoffLadder = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	60 * time.Minute,
}

// ErrCircuitOpen 表示该账号当前处于风控熔断退避窗口内。
var ErrCircuitOpen = errors.New("account is paused by risk circuit breaker")

// TriggerKind 表示触发风控熔断的原因分类。
type TriggerKind string

const (
	TriggerRateLimit TriggerKind = "rate_limited"
	TriggerCaptcha   TriggerKind = "captcha_required"
)

// CircuitOpenError 描述熔断中的退避详情，并可用 errors.Is(..., ErrCircuitOpen) 匹配。
type CircuitOpenError struct {
	AccountID   string
	Trigger     TriggerKind
	Reason      string
	TripCount   int
	PausedUntil time.Time
	Remaining   time.Duration
}

func (e *CircuitOpenError) Error() string {
	return fmt.Sprintf(
		"%s: account=%s trigger=%s trip=%d remaining=%s reason=%s",
		ErrCircuitOpen.Error(),
		e.AccountID,
		e.Trigger,
		e.TripCount,
		e.Remaining.Round(time.Second),
		e.Reason,
	)
}

func (e *CircuitOpenError) Unwrap() error {
	return ErrCircuitOpen
}

// Config 定义全局单账号风控守卫配置。
type Config struct {
	RequestsPerSecond float64
	Burst             int
	FileInterval      time.Duration
	FileJitter        time.Duration
	BackoffLadder     []time.Duration
	EventBus          events.Bus
	OnStateChange     func(state AccountState)
	Clock             func() time.Time
	Sleep             func(ctx context.Context, d time.Duration) error
	JitterInt64       func(maxExclusive int64) int64
}

// AccountState 表示单个账号的实时风控状态快照（供状态机、API 与前端展示）。
type AccountState struct {
	AccountID         string        `json:"account_id"`
	Paused            bool          `json:"paused"`
	PausedUntil       *time.Time    `json:"paused_until,omitempty"`
	Remaining         time.Duration `json:"remaining"`
	TripCount         int           `json:"trip_count"`
	Trigger           TriggerKind   `json:"trigger,omitempty"`
	Reason            string        `json:"reason,omitempty"`
	RequestsPerSecond float64       `json:"requests_per_second"`
	Burst             int           `json:"burst"`
}

type accountSlot struct {
	limiter     *rate.Limiter
	customRate  bool
	rps         float64
	burst       int
	paused      bool
	pausedUntil time.Time
	tripCount   int
	trigger     TriggerKind
	reason      string
}

// Guard 管理全局单账号令牌桶限流、单文件随机抖动与 405/429/验证码熔断退避。
type Guard struct {
	mu            sync.Mutex
	rps           float64
	burst         int
	fileInterval  time.Duration
	fileJitter    time.Duration
	backoffLadder []time.Duration
	eventBus      events.Bus
	onStateChange func(state AccountState)
	now           func() time.Time
	sleep         func(ctx context.Context, d time.Duration) error
	jitterInt64   func(maxExclusive int64) int64
	accounts      map[string]*accountSlot
}

// NewGuard 创建全局单账号风控守卫实例。
func NewGuard(cfg Config) *Guard {
	rps := cfg.RequestsPerSecond
	if rps <= 0 {
		rps = DefaultRequestsPerSecond
	}
	burst := cfg.Burst
	if burst <= 0 {
		burst = DefaultBurst
	}
	interval := cfg.FileInterval
	if interval < 0 {
		interval = DefaultFileInterval
	}
	if cfg.FileInterval == 0 && cfg.FileJitter == 0 {
		interval = DefaultFileInterval
		cfg.FileJitter = DefaultFileJitter
	}
	jitter := cfg.FileJitter
	if jitter < 0 {
		jitter = 0
	}

	ladder := make([]time.Duration, 0, len(DefaultBackoffLadder))
	if len(cfg.BackoffLadder) > 0 {
		for _, d := range cfg.BackoffLadder {
			if d > 0 {
				ladder = append(ladder, d)
			}
		}
	}
	if len(ladder) == 0 {
		ladder = append(ladder, DefaultBackoffLadder...)
	}

	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}
	jitterFn := cfg.JitterInt64
	if jitterFn == nil {
		jitterFn = cryptoRandInt64
	}

	return &Guard{
		rps:           rps,
		burst:         burst,
		fileInterval:  interval,
		fileJitter:    jitter,
		backoffLadder: ladder,
		eventBus:      cfg.EventBus,
		onStateChange: cfg.OnStateChange,
		now:           clock,
		sleep:         sleepFn,
		jitterInt64:   jitterFn,
		accounts:      make(map[string]*accountSlot),
	}
}

// UpdateConfig 热更新默认限流速率、抖动参数与退避阶梯，立即对未单独覆盖的账号生效。
func (g *Guard) UpdateConfig(rps float64, burst int, fileInterval, fileJitter time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if rps > 0 {
		g.rps = rps
	}
	if burst > 0 {
		g.burst = burst
	}
	if fileInterval >= 0 {
		g.fileInterval = fileInterval
	}
	if fileJitter >= 0 {
		g.fileJitter = fileJitter
	}

	for _, slot := range g.accounts {
		if !slot.customRate {
			slot.rps = g.rps
			slot.burst = g.burst
			slot.limiter.SetLimit(rate.Limit(g.rps))
			slot.limiter.SetBurst(g.burst)
		}
	}
}

// SetAccountRate 为指定账号热调整独立令牌桶限流速率与突发容量。
func (g *Guard) SetAccountRate(accountID string, rps float64, burst int) {
	if rps <= 0 {
		return
	}
	if burst <= 0 {
		burst = 1
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	slot := g.getOrCreateLocked(accountID)
	slot.customRate = true
	slot.rps = rps
	slot.burst = burst
	slot.limiter.SetLimit(rate.Limit(rps))
	slot.limiter.SetBurst(burst)
}

// CheckCircuit 检查账号是否正处于熔断窗口内；若退避已期满，则自动退出暂停态但保留连续计数直到成功恢复。
func (g *Guard) CheckCircuit(accountID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.checkCircuitLocked(accountID, g.now())
}

// WaitRequest 校验熔断状态后从该账号令牌桶申请 1 个请求配额。
func (g *Guard) WaitRequest(ctx context.Context, accountID string) error {
	if ctx == nil {
		ctx = context.Background()
	}

	g.mu.Lock()
	if err := g.checkCircuitLocked(accountID, g.now()); err != nil {
		g.mu.Unlock()
		return err
	}
	limiter := g.getOrCreateLocked(accountID).limiter
	g.mu.Unlock()

	if err := limiter.Wait(ctx); err != nil {
		return err
	}

	// 令牌等待期间若被其他协程触发熔断，立刻阻断放行。
	return g.CheckCircuit(accountID)
}

// WaitFileInterval 按单文件请求间隔 + 随机抖动等待，优先响应熔断与 context 取消。
// 当 overrideInterval < 0 或 overrideJitter < 0 时使用守卫默认配置。
func (g *Guard) WaitFileInterval(ctx context.Context, accountID string, overrideInterval, overrideJitter time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}

	g.mu.Lock()
	if err := g.checkCircuitLocked(accountID, g.now()); err != nil {
		g.mu.Unlock()
		return err
	}
	interval := g.fileInterval
	if overrideInterval >= 0 {
		interval = overrideInterval
	}
	jitter := g.fileJitter
	if overrideJitter >= 0 {
		jitter = overrideJitter
	}
	g.mu.Unlock()

	delay := interval
	if jitter > 0 {
		extra := g.jitterInt64(int64(jitter) + 1)
		if extra > 0 {
			delay += time.Duration(extra)
		}
	}
	if delay <= 0 {
		return nil
	}

	if err := g.sleep(ctx, delay); err != nil {
		return err
	}
	return g.CheckCircuit(accountID)
}

// TriggerCircuit 记录一次 405/429 或验证码事件，按退避阶梯开启全局单账号熔断。
func (g *Guard) TriggerCircuit(accountID string, trigger TriggerKind, reason string) AccountState {
	g.mu.Lock()
	slot := g.getOrCreateLocked(accountID)
	now := g.now()

	slot.tripCount++
	idx := slot.tripCount - 1
	if idx >= len(g.backoffLadder) {
		idx = len(g.backoffLadder) - 1
	}
	backoff := g.backoffLadder[idx]

	slot.paused = true
	slot.pausedUntil = now.Add(backoff)
	slot.trigger = trigger
	slot.reason = reason
	state := g.snapshotLocked(accountID, slot, now)
	cb := g.onStateChange
	bus := g.eventBus
	g.mu.Unlock()

	if cb != nil {
		cb(state)
	}
	if bus != nil {
		bus.Publish(events.Event{
			Type:      EventCircuitOpened,
			Timestamp: now,
			Payload:   state,
		})
	}
	return state
}

// RecordSuccess 记录账号一次成功请求：重置连续熔断计数并清理已过期的暂停记录。
func (g *Guard) RecordSuccess(accountID string) {
	g.mu.Lock()
	slot, ok := g.accounts[accountID]
	if !ok {
		g.mu.Unlock()
		return
	}
	now := g.now()
	if slot.paused && now.Before(slot.pausedUntil) {
		// 仍在人工未解除的熔断期内，不因并发晚到响应清除熔断。
		g.mu.Unlock()
		return
	}
	changed := slot.paused || slot.tripCount > 0 || slot.reason != ""
	slot.paused = false
	slot.pausedUntil = time.Time{}
	slot.tripCount = 0
	slot.trigger = ""
	slot.reason = ""
	state := g.snapshotLocked(accountID, slot, now)
	cb := g.onStateChange
	g.mu.Unlock()

	if changed && cb != nil {
		cb(state)
	}
}

// ResumeAccount 人工解除指定账号的风控熔断，立刻恢复调度并广播恢复事件。
func (g *Guard) ResumeAccount(accountID string) AccountState {
	g.mu.Lock()
	slot := g.getOrCreateLocked(accountID)
	now := g.now()
	slot.paused = false
	slot.pausedUntil = time.Time{}
	slot.tripCount = 0
	slot.trigger = ""
	slot.reason = ""
	state := g.snapshotLocked(accountID, slot, now)
	cb := g.onStateChange
	bus := g.eventBus
	g.mu.Unlock()

	if cb != nil {
		cb(state)
	}
	if bus != nil {
		bus.Publish(events.Event{
			Type:      EventCircuitResumed,
			Timestamp: now,
			Payload:   state,
		})
	}
	return state
}

// State 返回指定账号当前的风控状态快照。
func (g *Guard) State(accountID string) AccountState {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	slot := g.getOrCreateLocked(accountID)
	if slot.paused && !now.Before(slot.pausedUntil) {
		slot.paused = false
	}
	return g.snapshotLocked(accountID, slot, now)
}

func (g *Guard) getOrCreateLocked(accountID string) *accountSlot {
	slot, ok := g.accounts[accountID]
	if !ok {
		slot = &accountSlot{
			limiter: rate.NewLimiter(rate.Limit(g.rps), g.burst),
			rps:     g.rps,
			burst:   g.burst,
		}
		g.accounts[accountID] = slot
	}
	return slot
}

func (g *Guard) checkCircuitLocked(accountID string, now time.Time) error {
	slot, ok := g.accounts[accountID]
	if !ok || !slot.paused {
		return nil
	}
	if now.Before(slot.pausedUntil) {
		return &CircuitOpenError{
			AccountID:   accountID,
			Trigger:     slot.trigger,
			Reason:      slot.reason,
			TripCount:   slot.tripCount,
			PausedUntil: slot.pausedUntil,
			Remaining:   slot.pausedUntil.Sub(now),
		}
	}
	// 退避期满，允许试探性恢复；tripCount 留待 RecordSuccess 清零以支持阶梯升级。
	slot.paused = false
	return nil
}

func (g *Guard) snapshotLocked(accountID string, slot *accountSlot, now time.Time) AccountState {
	st := AccountState{
		AccountID:         accountID,
		Paused:            slot.paused && now.Before(slot.pausedUntil),
		TripCount:         slot.tripCount,
		Trigger:           slot.trigger,
		Reason:            slot.reason,
		RequestsPerSecond: slot.rps,
		Burst:             slot.burst,
	}
	if st.Paused {
		until := slot.pausedUntil
		st.PausedUntil = &until
		st.Remaining = until.Sub(now)
	}
	return st
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func cryptoRandInt64(maxExclusive int64) int64 {
	if maxExclusive <= 1 {
		return 0
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0
	}
	return int64(binary.LittleEndian.Uint64(buf[:]) % uint64(maxExclusive))
}
