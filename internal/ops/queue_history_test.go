package ops

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

// newQueueHistoryService 起一个 miniredis 并构造带缓存的运维服务。
func newQueueHistoryService(t *testing.T) (*Service, *miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	s := New(Options{
		Log:        slog.Default(),
		Redis:      client,
		AsynqRedis: asynq.RedisClientOpt{Addr: mr.Addr()},
	})
	return s, mr, client
}

func (s *Service) cacheQueueSnapshot() {
	s.lastMu.Lock()
	s.lastQueue = QueueSnapshot{
		Available: true,
		Queues: []QueueInfo{
			{Queue: "default", Pending: 5, Active: 2, Retry: 1, Archived: 3, LatencyMS: 12.5},
			{Queue: "io", Pending: 0, Active: 1, Retry: 0, Archived: 7, LatencyMS: 3.25},
		},
	}
	s.lastMu.Unlock()
}

func TestPushQueueHistoryWritesBoundedList(t *testing.T) {
	s, _, client := newQueueHistoryService(t)
	s.cacheQueueSnapshot()
	ctx := context.Background()

	s.pushQueueHistory(ctx)
	for _, queue := range []string{"default", "io"} {
		key := queueHistoryKey(queue)
		if n, err := client.LLen(ctx, key).Result(); err != nil || n != 1 {
			t.Fatalf("队列 %s 应有 1 个历史点，实际 %d（err=%v）", queue, n, err)
		}
		if ttl, err := client.TTL(ctx, key).Result(); err != nil || ttl <= 0 {
			t.Fatalf("队列 %s 的历史键应有过期时间，实际 %v（err=%v）", queue, ttl, err)
		}
	}
	points, err := s.QueueHistory(ctx, "default", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 {
		t.Fatalf("应读到 1 个点，实际 %d", len(points))
	}
	p := points[0]
	if p.Pending != 5 || p.Active != 2 || p.Retry != 1 || p.Archived != 3 || p.LatencyMS != 12.5 {
		t.Fatalf("点位字段不符: %+v", p)
	}
	if time.Since(time.Unix(p.TS, 0)) > 2*time.Minute {
		t.Fatalf("点位时间戳异常: %d", p.TS)
	}
}

func TestPushQueueHistorySlotLockPreventsDuplicates(t *testing.T) {
	s, _, client := newQueueHistoryService(t)
	s.cacheQueueSnapshot()
	ctx := context.Background()

	// 两个进程（共用 Redis）在同一分钟先后采集：只有一个能落盘。
	s.pushQueueHistory(ctx)
	other := New(Options{Redis: client, AsynqRedis: asynq.RedisClientOpt{Addr: "127.0.0.1:0"}})
	other.cacheQueueSnapshot()
	other.pushQueueHistory(ctx)

	for _, queue := range []string{"default", "io"} {
		if n, _ := client.LLen(ctx, queueHistoryKey(queue)).Result(); n != 1 {
			t.Fatalf("分钟槽位锁未去重：队列 %s 有 %d 个点", queue, n)
		}
	}
}

func TestQueueHistoryReadsAscendingAndRespectsLimit(t *testing.T) {
	s, _, client := newQueueHistoryService(t)
	ctx := context.Background()

	// LPush 是「最新在前」：按升序逐个 LPush 后，列表里是 [3000, 2000, 1000]，
	// 与 pushQueueHistory 的真实存储一致；读取端反转成升序。
	pts := []QueueHistoryPoint{
		{TS: 1000, Pending: 1},
		{TS: 2000, Pending: 2},
		{TS: 3000, Pending: 3},
	}
	for _, p := range pts {
		if err := client.LPush(ctx, queueHistoryKey("default"), mustJSON(p)).Err(); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.QueueHistory(ctx, "default", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].TS != 1000 || got[2].TS != 3000 {
		t.Fatalf("应按时间升序返回 3 个点，实际 %+v", got)
	}

	got, err = s.QueueHistory(ctx, "default", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].TS != 2000 || got[1].TS != 3000 {
		t.Fatalf("limit 应截取最新的 2 个点并保持升序，实际 %+v", got)
	}
}

func TestQueueHistoryWithoutRedisReturnsEmpty(t *testing.T) {
	var s *Service
	points, err := s.QueueHistory(context.Background(), "default", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 0 {
		t.Fatalf("服务未启用应返回空切片，实际 %+v", points)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
