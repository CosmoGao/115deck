package transfer

import (
	"context"
	"io"
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	minRateLimiterBurst = 256
	maxRateLimiterBurst = 128 * 1024
)

// RateLimiter 提供可跨流共享、支持运行中热更新的上行令牌桶限速控制器。
// 速率为 0 表示不限速；大于 0 时按字节/秒（或 KB/s，1 KB = 1024 字节）精确限流。
type RateLimiter struct {
	mu          sync.RWMutex
	bytesPerSec int64
	burst       int
	limiter     *rate.Limiter
	changed     chan struct{}
}

// NewRateLimiter 创建按 KB/s 限速的共享限速器；kbps <= 0 表示不限速。
func NewRateLimiter(kbps int64) *RateLimiter {
	rl := &RateLimiter{
		changed: make(chan struct{}),
	}
	rl.SetLimitKBps(kbps)
	return rl
}

// NewRateLimiterBytesPerSec 创建按 B/s 限速的共享限速器；bytesPerSec <= 0 表示不限速。
func NewRateLimiterBytesPerSec(bytesPerSec int64) *RateLimiter {
	rl := &RateLimiter{
		changed: make(chan struct{}),
	}
	rl.SetLimitBytesPerSec(bytesPerSec)
	return rl
}

// SetLimitKBps 热更新限速上限（单位 KB/s，1 KB = 1024 B）；<= 0 表示取消限速。
// 正在阻塞等待令牌的读协程会被立即唤醒并按新速率重新计算等待时间。
func (l *RateLimiter) SetLimitKBps(kbps int64) {
	if kbps <= 0 {
		l.SetLimitBytesPerSec(0)
		return
	}
	if kbps > math.MaxInt64/KiB {
		l.SetLimitBytesPerSec(math.MaxInt64)
		return
	}
	l.SetLimitBytesPerSec(kbps * KiB)
}

// SetLimitBytesPerSec 热更新限速上限（单位 B/s）；<= 0 表示取消限速。
func (l *RateLimiter) SetLimitBytesPerSec(bytesPerSec int64) {
	if bytesPerSec < 0 {
		bytesPerSec = 0
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.bytesPerSec == bytesPerSec && (bytesPerSec == 0 || l.limiter != nil) {
		return
	}

	l.bytesPerSec = bytesPerSec
	if bytesPerSec == 0 {
		l.limiter = nil
		l.burst = 0
	} else {
		burst := computeRateBurst(bytesPerSec)
		l.burst = burst
		l.limiter = rate.NewLimiter(rate.Limit(bytesPerSec), burst)
	}

	// 广播速率变更，立即唤醒处于长睡眠中的等待协程。
	close(l.changed)
	l.changed = make(chan struct{})
}

// LimitKBps 返回当前限速上限（KB/s）；0 表示不限速。
func (l *RateLimiter) LimitKBps() int64 {
	return l.LimitBytesPerSec() / KiB
}

// LimitBytesPerSec 返回当前限速上限（B/s）；0 表示不限速。
func (l *RateLimiter) LimitBytesPerSec() int64 {
	if l == nil {
		return 0
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.bytesPerSec
}

// MaxChunkSize 返回当前建议的单次读取切片大小，保证读切片与突发配额及热调速灵敏度匹配。
// 当不限速时返回 0（表示无需收窄读切片）。
func (l *RateLimiter) MaxChunkSize() int {
	if l == nil {
		return 0
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.burst
}

// Wait 按当前限速策略消耗 n 字节对应的令牌；支持运行中热更新与 ctx 取消立即中断。
func (l *RateLimiter) Wait(ctx context.Context, n int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if l == nil || n <= 0 {
		return nil
	}

	remaining := n
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}

		l.mu.RLock()
		lim := l.limiter
		burst := l.burst
		changed := l.changed
		l.mu.RUnlock()

		if lim == nil {
			return nil
		}

		take := remaining
		if take > burst {
			take = burst
		}

		now := time.Now()
		res := lim.ReserveN(now, take)
		if !res.OK() {
			// 新建 limiter 与 burst 始终同步；此处仅作极端并发兜底。
			continue
		}

		delay := res.DelayFrom(now)
		if delay <= 0 {
			remaining -= take
			continue
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			res.CancelAt(time.Now())
			return ctx.Err()
		case <-changed:
			timer.Stop()
			res.CancelAt(time.Now())
			// 速率已热调整，立即按最新速率重新评估剩余字节。
			continue
		case <-timer.C:
			remaining -= take
		}
	}
	return nil
}

// RateLimitedReader 将底层 io.Reader 包装为受 RateLimiter 与 context 管控的限速读取流。
type RateLimitedReader struct {
	ctx     context.Context
	r       io.Reader
	limiter *RateLimiter
}

// NewRateLimitedReader 构造限速读取流；limiter 为 nil 时不限速，但仍实时响应 ctx 取消。
func NewRateLimitedReader(ctx context.Context, r io.Reader, limiter *RateLimiter) *RateLimitedReader {
	if ctx == nil {
		ctx = context.Background()
	}
	return &RateLimitedReader{
		ctx:     ctx,
		r:       r,
		limiter: limiter,
	}
}

// Read 从底层读取数据并在返回前按令牌桶等待配额；ctx 取消时立即返回 ctx.Err()。
func (r *RateLimitedReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}

	buf := p
	if r.limiter != nil {
		if maxChunk := r.limiter.MaxChunkSize(); maxChunk > 0 && len(buf) > maxChunk {
			buf = buf[:maxChunk]
		}
	}

	n, readErr := r.r.Read(buf)
	if n > 0 && r.limiter != nil {
		if err := r.limiter.Wait(r.ctx, n); err != nil {
			return 0, err
		}
	}
	return n, readErr
}

// computeRateBurst 按约 50ms 传输量计算令牌桶突发容量，兼顾短窗口限速精度与低 CPU 唤醒频率。
func computeRateBurst(bytesPerSec int64) int {
	if bytesPerSec <= 0 {
		return 0
	}
	// 目标约 50ms 流量切片。
	burst := bytesPerSec / 20
	if burst < minRateLimiterBurst {
		if bytesPerSec < minRateLimiterBurst {
			burst = bytesPerSec
		} else {
			burst = minRateLimiterBurst
		}
	}
	if burst > maxRateLimiterBurst {
		burst = maxRateLimiterBurst
	}
	if burst < 1 {
		burst = 1
	}
	return int(burst)
}
