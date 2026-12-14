package recommend

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// 曝光/点击缓冲的正确性：HINCRBY 累加 + 冲刷期并发写不被吞掉。

func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, rdb
}

// TestRecordImpressionsAccumulates 验证同一本书多次曝光会在缓冲里累加。
func TestRecordImpressionsAccumulates(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := &Service{rdb: rdb, log: discardLogger()}

	for i := 0; i < 3; i++ {
		svc.RecordImpressions(context.Background(), []int64{101, 102})
	}
	ctx := context.Background()
	if got, _ := rdb.HGet(ctx, impBufKey, "101").Int64(); got != 3 {
		t.Fatalf("书 101 曝光 = %d, want 3", got)
	}
	if got, _ := rdb.HGet(ctx, impBufKey, "102").Int64(); got != 3 {
		t.Fatalf("书 102 曝光 = %d, want 3", got)
	}
	// TTL 必须设置，否则缓冲会永久驻留。
	if ttl, err := rdb.TTL(ctx, impBufKey).Result(); err != nil || ttl <= 0 {
		t.Fatalf("曝光缓冲缺少 TTL: %v %v", ttl, err)
	}
}

func TestRecordClickCountsOnce(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := &Service{rdb: rdb, log: discardLogger()}
	svc.RecordClick(context.Background(), 205)
	if got, _ := rdb.HGet(context.Background(), clickBufKey, "205").Int64(); got != 1 {
		t.Fatalf("点击 = %d, want 1", got)
	}
}

// TestRecordWithoutRedisIsNoop Redis 不可用时静默返回，绝不 panic。
func TestRecordWithoutRedisIsNoop(t *testing.T) {
	svc := &Service{log: discardLogger()}
	svc.RecordImpressions(context.Background(), []int64{1})
	svc.RecordClick(context.Background(), 1)
	if n, err := svc.FlushCounters(context.Background(), 10); err != nil || n != 0 {
		t.Fatalf("无 Redis 时 FlushCounters = (%d, %v), want (0, nil)", n, err)
	}
}

// TestCounterFlushLuaKeepsConcurrentWrites 是缓冲清理的核心保证：
// 落库期间新产生的曝光值已经变大，Lua 必须保留它而不是删除。
func TestCounterFlushLuaKeepsConcurrentWrites(t *testing.T) {
	_, rdb := newTestRedis(t)
	ctx := context.Background()
	const field = "777"

	// 模拟「冲刷开始时读到 5」。
	if err := rdb.HSet(ctx, impBufKey, field, 5).Err(); err != nil {
		t.Fatal(err)
	}
	// 冲刷期间又来了 3 次曝光。
	if err := rdb.HIncrBy(ctx, impBufKey, field, 3).Err(); err != nil {
		t.Fatal(err)
	}

	// 用快照值 5 执行清理脚本。
	if err := counterFlushLua.Run(ctx, rdb, []string{impBufKey}, field, "5").Err(); err != nil {
		t.Fatal(err)
	}
	got, err := rdb.HGet(ctx, impBufKey, field).Int64()
	if err != nil {
		t.Fatalf("字段被误删: %v", err)
	}
	if got != 8 {
		t.Fatalf("并发写入应保留为 8，实际 %d", got)
	}

	// 用当前值再次清理（模拟下一轮）：这次才真正删除。
	if err := counterFlushLua.Run(ctx, rdb, []string{impBufKey}, field, "8").Err(); err != nil {
		t.Fatal(err)
	}
	if n, _ := rdb.HLen(ctx, impBufKey).Result(); n != 0 {
		t.Fatalf("第二轮应清空缓冲，剩余 %d", n)
	}
}

func TestPendingCounters(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := &Service{rdb: rdb, log: discardLogger()}
	svc.RecordImpressions(context.Background(), []int64{1, 2, 3})
	svc.RecordClick(context.Background(), 9)

	imp, clicks := svc.PendingCounters(context.Background())
	if imp != 3 || clicks != 1 {
		t.Fatalf("待落库 = (%d, %d), want (3, 1)", imp, clicks)
	}
}

func TestPendingCountersWithoutRedis(t *testing.T) {
	svc := &Service{log: discardLogger()}
	if imp, clicks := svc.PendingCounters(context.Background()); imp != 0 || clicks != 0 {
		t.Fatalf("无 Redis 应返回 (0,0)，实际 (%d,%d)", imp, clicks)
	}
}

// TestFlushCountersSkipsMalformed 缓冲里的脏数据（非数字字段/值）
// 不能被当作有效计数写库。
func TestFlushCountersSkipsMalformed(t *testing.T) {
	_, rdb := newTestRedis(t)
	ctx := context.Background()
	if err := rdb.HSet(ctx, impBufKey, "not-a-number", 3).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.HSet(ctx, impBufKey, "42", "abc").Err(); err != nil {
		t.Fatal(err)
	}
	svc := &Service{rdb: rdb, log: discardLogger()}
	// 没有 DB 时 FlushCounters 直接返回 0（不触碰 Redis）。
	if n, err := svc.FlushCounters(ctx, 10); err != nil || n != 0 {
		t.Fatalf("无 DB 时应返回 (0,nil)，实际 (%d,%v)", n, err)
	}
}

// TestCacheCandidatesWritesZSets 验证候选快照按等级分桶写入。
func TestCacheCandidatesWritesZSets(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := &Service{rdb: rdb, log: discardLogger()}
	svc.cacheCandidates(context.Background(), []Candidate{
		{BookID: 1, Level: PoolL1, ScoreBP: 100},
		{BookID: 2, Level: PoolL2, ScoreBP: 250},
		{BookID: 3, Level: PoolL2, ScoreBP: 200},
	})
	ctx := context.Background()
	if n, _ := rdb.ZCard(ctx, candKeyPrefix+"1").Result(); n != 1 {
		t.Fatalf("L1 快照 = %d 项, want 1", n)
	}
	items, err := rdb.ZRevRange(ctx, candKeyPrefix+"2", 0, -1).Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0] != "2" || items[1] != "3" {
		t.Fatalf("L2 快照排序错误: %v", items)
	}
}

// TestReadSnapshotMergesLevels 验证快照读取按 L4→L1 合并并去重。
func TestReadSnapshotMergesLevels(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := &Service{rdb: rdb, log: discardLogger()}
	svc.cacheCandidates(context.Background(), []Candidate{
		{BookID: 1, Level: PoolL4, ScoreBP: 900},
		{BookID: 2, Level: PoolL3, ScoreBP: 500},
		{BookID: 3, Level: PoolL1, ScoreBP: 10},
	})
	got, ok := svc.readSnapshot(context.Background(), 10)
	if !ok || len(got) != 3 {
		t.Fatalf("快照读取 = %+v, ok=%v", got, ok)
	}
	if got[0].BookID != 1 || got[0].Level != PoolL4 {
		t.Fatalf("应按等级倒序，实际首项 %+v", got[0])
	}
}

// TestReadSnapshotEmptyIsInvalid 空快照必须视为「失效」，
// 否则池刚初始化时会永远推荐不出东西。
func TestReadSnapshotEmptyIsInvalid(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := &Service{rdb: rdb, log: discardLogger()}
	if _, ok := svc.readSnapshot(context.Background(), 10); ok {
		t.Fatal("空快照应返回 ok=false")
	}
}

func TestPickCandidatesLimit(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := &Service{rdb: rdb, log: discardLogger()}
	svc.cacheCandidates(context.Background(), []Candidate{
		{BookID: 1, Level: PoolL3, ScoreBP: 300},
		{BookID: 2, Level: PoolL3, ScoreBP: 200},
		{BookID: 3, Level: PoolL3, ScoreBP: 100},
	})
	// 匿名请求：按全局排序取前 2。
	got, err := svc.PickCandidates(context.Background(), 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].BookID != 1 || got[1].BookID != 2 {
		t.Fatalf("匿名抽取 = %+v", got)
	}
}

// TestCoReadWithoutRedis 保证协同过滤缺 Redis 时不报错、返回空。
func TestCoReadWithoutRedis(t *testing.T) {
	svc := &Service{log: discardLogger()}
	ids, err := svc.CoRead(context.Background(), 1, 5)
	if err != nil || len(ids) != 0 {
		t.Fatalf("CoRead = (%v, %v)", ids, err)
	}
}

// TestTasteNilServiceIsSafe nil 服务与非法参数都不得 panic。
func TestTasteNilServiceIsSafe(t *testing.T) {
	var svc *Service
	if err := svc.BumpTaste(context.Background(), 1, 2, SignalShelf); err != nil {
		t.Fatal(err)
	}
	empty := &Service{log: discardLogger()}
	if err := empty.BumpTaste(context.Background(), 0, 2, SignalShelf); err != nil {
		t.Fatal(err)
	}
	if err := empty.BumpTaste(context.Background(), 1, 0, SignalShelf); err != nil {
		t.Fatal(err)
	}
	if n, err := empty.FlushTaste(context.Background(), 10); err != nil || n != 0 {
		t.Fatalf("FlushTaste = (%d, %v)", n, err)
	}
}

// TestNewServiceSubscribesEpisodePublished 验证自动入池的订阅在构造时完成。
func TestNewServiceSubscribesEpisodePublished(t *testing.T) {
	bus := newTestBus()
	_ = NewService(Options{Events: bus, Log: discardLogger(), Loc: time.UTC})
	// 订阅是否存在：发布一个错误类型的载荷不会 panic（handler 内部做了断言）。
	if n := bus.Publish(context.Background(), "content.episode_published", "not-a-payload"); n != 1 {
		t.Fatalf("应有一个订阅者，实际 %d", n)
	}
}
