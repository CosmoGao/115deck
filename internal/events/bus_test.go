package events

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestMemoryBusPublishSubscribeAndSlowConsumer(t *testing.T) {
	bus := NewMemoryBus()
	ctx, cancelCtx := context.WithCancel(context.Background())
	defer cancelCtx()

	ch, unsub := bus.Subscribe(ctx, 4)
	defer unsub()

	if bus.SubscriberCount() != 1 {
		t.Fatalf("expected 1 subscriber, got %d", bus.SubscriberCount())
	}

	bus.Publish(Event{ID: "1", Type: "sync.progress", Payload: map[string]int{"pct": 50}})
	select {
	case ev := <-ch:
		if ev.Type != "sync.progress" || ev.Timestamp.IsZero() {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for published event")
	}

	// 慢消费者测试：连续发布超过缓冲区容量的事件不能阻塞发布者。
	slowCh, slowUnsub := bus.Subscribe(context.Background(), 1)
	defer slowUnsub()
	for i := range 20 {
		bus.Publish(Event{ID: "flood", Type: "ping", Payload: i})
	}
	<-slowCh

	// 并发读写竞态测试（配合 -race）。
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, u := bus.Subscribe(context.Background(), 2)
			bus.Publish(Event{Type: "concurrent"})
			u()
		}()
	}
	wg.Wait()

	unsub()
	slowUnsub()
	if bus.SubscriberCount() != 0 {
		t.Fatalf("expected 0 subscribers after unsubscribe, got %d", bus.SubscriberCount())
	}
}
