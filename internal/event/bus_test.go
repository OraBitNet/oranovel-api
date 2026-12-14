package event

import (
	"context"
	"testing"
)

func TestPublishSubscribe(t *testing.T) {
	bus := New(nil)
	var got []string
	bus.Subscribe("topic", func(ctx context.Context, payload any) {
		got = append(got, payload.(string))
	})
	bus.Subscribe("topic", func(ctx context.Context, payload any) {
		got = append(got, "second:"+payload.(string))
	})
	n := bus.Publish(context.Background(), "topic", "x")
	if n != 2 {
		t.Fatalf("publish delivered to %d, want 2", n)
	}
	if len(got) != 2 || got[0] != "x" || got[1] != "second:x" {
		t.Fatalf("handlers got %v", got)
	}
}

func TestPublishRecoversPanic(t *testing.T) {
	bus := New(nil)
	bus.Subscribe("t", func(context.Context, any) { panic("boom") })
	bus.Subscribe("t", func(context.Context, any) {})
	n := bus.Publish(context.Background(), "t", nil)
	if n != 1 {
		t.Fatalf("panicking handler should be skipped, delivered %d", n)
	}
}

func TestNilBus(t *testing.T) {
	var bus *Bus
	bus.Subscribe("t", func(context.Context, any) {})
	if bus.Publish(context.Background(), "t", nil) != 0 {
		t.Fatal("nil bus should not deliver")
	}
	if bus.Topics() != nil {
		t.Fatal("nil bus topics should be nil")
	}
}

func TestSubscribeDuringPublish(t *testing.T) {
	bus := New(nil)
	bus.Subscribe("t", func(ctx context.Context, _ any) {
		// 回调内订阅不应死锁。
		bus.Subscribe("t", func(context.Context, any) {})
	})
	if n := bus.Publish(context.Background(), "t", nil); n != 1 {
		t.Fatalf("delivered %d, want 1", n)
	}
}
