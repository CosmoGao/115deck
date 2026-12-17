package events

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Event 表示 115Deck 进程内事件总线广播的结构化事件（供 SSE 等消费者订阅）。
type Event struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Payload   any       `json:"payload,omitempty"`
}

// Bus 定义进程内发布/订阅事件总线契约。
type Bus interface {
	Publish(event Event)
	Subscribe(ctx context.Context, buffer int) (<-chan Event, func())
}

// MemoryBus 是线程安全的内存事件总线实现，慢消费者自动丢弃新事件，绝不阻塞发布方。
type MemoryBus struct {
	mu          sync.RWMutex
	nextID      atomic.Uint64
	nextEventID atomic.Uint64
	subs        map[uint64]chan Event
}

// NewMemoryBus 创建内存事件总线。
func NewMemoryBus() *MemoryBus {
	return &MemoryBus{
		subs: make(map[uint64]chan Event),
	}
}

// Publish 向当前全部订阅者广播事件；若未填 ID 或 Timestamp 则自动填充。
func (b *MemoryBus) Publish(event Event) {
	if event.ID == "" {
		event.ID = strconv.FormatUint(b.nextEventID.Add(1), 10)
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}

	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, ch := range b.subs {
		select {
		case ch <- event:
		default:
			// 丢弃慢消费者积压事件，避免拖慢同步与认证核心协程。
		}
	}
}

// Subscribe 注册新订阅者；当调用返回的 cancel 函数或 ctx 结束时自动注销并关闭通道。
func (b *MemoryBus) Subscribe(ctx context.Context, buffer int) (<-chan Event, func()) {
	if buffer <= 0 {
		buffer = 32
	}
	id := b.nextID.Add(1)
	ch := make(chan Event, buffer)

	b.mu.Lock()
	b.subs[id] = ch
	b.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			if existing, ok := b.subs[id]; ok {
				delete(b.subs, id)
				close(existing)
			}
			b.mu.Unlock()
		})
	}

	if ctx != nil {
		go func() {
			<-ctx.Done()
			cancel()
		}()
	}

	return ch, cancel
}

// SubscriberCount 返回当前活跃订阅者数量。
func (b *MemoryBus) SubscriberCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subs)
}
