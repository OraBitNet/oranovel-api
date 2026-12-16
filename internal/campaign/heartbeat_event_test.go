package campaign

import (
	"context"
	"testing"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/event"
)

// TestReadingHeartbeatFromMapParsesNovelPayload 守住任务 11 的事件载荷契约。
//
// novel 阅读心跳（HeartbeatRead）发布 map[string]any，键名固定为
// user_id / media_type / series_id / episode_id / effective_seconds / occurred_at。
// 这里用同样的键名构造载荷，验证活动引擎能正确解析——键名漂移会让
// SubscribeEvents 静默丢弃事件，进度永远不动，却没有任何报错。
func TestReadingHeartbeatFromMapParsesNovelPayload(t *testing.T) {
	now := time.Now()
	payload := map[string]any{
		"user_id":           int64(7),
		"media_type":        "novel",
		"series_id":         int64(12),
		"episode_id":        int64(345),
		"effective_seconds": 60,
		"occurred_at":       now,
	}
	ev, ok := readingHeartbeatFromMap(payload)
	if !ok {
		t.Fatal("合法的 novel 心跳载荷应被解析")
	}
	if ev.UserID != 7 || ev.SeriesID != 12 || ev.EpisodeID != 345 {
		t.Fatalf("id 解析错误: %+v", ev)
	}
	if ev.MediaType != "novel" {
		t.Fatalf("media_type = %q, want novel", ev.MediaType)
	}
	if ev.EffectiveSeconds != 60 {
		t.Fatalf("effective_seconds = %d, want 60", ev.EffectiveSeconds)
	}
	if !ev.OccurredAt.Equal(now) {
		t.Fatalf("occurred_at = %v, want %v", ev.OccurredAt, now)
	}
}

// TestReadingHeartbeatFromPayloadRejectsMissingUser 无 user_id 的事件应被丢弃。
func TestReadingHeartbeatFromPayloadRejectsMissingUser(t *testing.T) {
	if _, ok := readingHeartbeatFromPayload(map[string]any{"series_id": int64(1)}); ok {
		t.Fatal("缺少 user_id 的载荷应被丢弃")
	}
}

// TestSubscribeEventsConsumesHeartbeat 验证 SubscribeEvents 注册了
// reading.heartbeat 主题，并能消费 map 形态的载荷（不 panic、订阅者被调用）。
//
// Service 的 db 为 nil 时 HandleEvent 会安全早退，因此这里只验证「订阅生效、
// 载荷可被解析消费」，不需要真实数据库。真实落库由 testdb 集成测试覆盖。
func TestSubscribeEventsConsumesHeartbeat(t *testing.T) {
	bus := event.New(nil)
	svc := NewService(Options{Events: bus})
	svc.SubscribeEvents(bus)

	registered := false
	for _, topic := range bus.Topics() {
		if topic == TopicReadingHeartbeat {
			registered = true
			break
		}
	}
	if !registered {
		t.Fatalf("SubscribeEvents 应订阅 %q", TopicReadingHeartbeat)
	}

	n := bus.Publish(context.Background(), TopicReadingHeartbeat, map[string]any{
		"user_id":           int64(7),
		"media_type":        "novel",
		"series_id":         int64(12),
		"episode_id":        int64(345),
		"effective_seconds": 45,
		"occurred_at":       time.Now(),
	})
	if n != 1 {
		t.Fatalf("reading.heartbeat 订阅者应被调用一次, 实际 %d", n)
	}
}
