package leaderboard

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return mr, rdb
}

func newRedisService(t *testing.T, rdb *redis.Client) *Service {
	t.Helper()
	return &Service{rdb: rdb, log: discardLogger(), loc: time.UTC}
}

// TestRecordPaidPurchaseOnlyCountsPaid 是铁律 3 的榜单侧防线：
// 畅销榜只认真金，赠币再多也不能制造「畅销」。
func TestRecordPaidPurchaseOnlyCountsPaid(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := newRedisService(t, rdb)
	ctx := context.Background()

	svc.RecordPaidPurchase(ctx, "novel", 7, 3, 99, 300, 5000)

	now := svc.now()
	key := seriesKey(BoardBestseller, MediaNovel, PeriodDaily, now, time.UTC)
	score, err := rdb.ZScore(ctx, key, "7").Result()
	if err != nil {
		t.Fatalf("畅销榜分数读取失败: %v", err)
	}
	if entryScore(score) != 300 {
		t.Fatalf("畅销榜分数 = %v, want 300（赠币不得计入）", score)
	}

	// 粉丝应援榜：真金 + 赠币都算。
	fanKey := fanSeriesKey(MediaNovel, 7, PeriodDaily, now, time.UTC)
	fanScore, err := rdb.ZScore(ctx, fanKey, "99").Result()
	if err != nil {
		t.Fatalf("粉丝榜分数读取失败: %v", err)
	}
	if entryScore(fanScore) != 5300 {
		t.Fatalf("粉丝榜分数 = %v, want 5300", fanScore)
	}

	// 全站粉丝榜同样累计。
	siteKey := seriesKey(BoardFan, MediaAll, PeriodDaily, now, time.UTC)
	siteScore, err := rdb.ZScore(ctx, siteKey, "99").Result()
	if err != nil {
		t.Fatalf("全站粉丝榜读取失败: %v", err)
	}
	if entryScore(siteScore) != 5300 {
		t.Fatalf("全站粉丝榜分数 = %v, want 5300", siteScore)
	}

	// 四周期都必须写。
	for _, p := range Periods {
		k := seriesKey(BoardBestseller, MediaNovel, p, now, time.UTC)
		if !svc.redisKeyExists(ctx, k) {
			t.Fatalf("周期 %s 的畅销榜键缺失: %s", p, k)
		}
		if ttl := rdb.TTL(ctx, k).Val(); ttl <= 0 {
			t.Fatalf("周期 %s 的键没有 TTL", p)
		}
	}
}

// TestRecordPaidPurchaseWithoutRedisIsNoop Redis 不可用时绝不影响已成功的购买。
func TestRecordPaidPurchaseWithoutRedisIsNoop(t *testing.T) {
	svc := &Service{log: discardLogger()}
	svc.RecordPaidPurchase(context.Background(), "novel", 1, 0, 1, 100, 0)
	svc.RecordReader(context.Background(), "novel", 1, 2, 3)
	svc.ResetReadthrough("novel", 1)
}

// TestRecordReaderDedupesPerEpisode 同一读者对同一章只计一次。
func TestRecordReaderDedupesPerEpisode(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := newRedisService(t, rdb)
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		svc.RecordReader(ctx, "novel", 42, 1001, 8)
	}
	now := svc.now()
	key := seriesKey(BoardReadthrough, MediaNovel, PeriodDaily, now, time.UTC)
	score, err := rdb.ZScore(ctx, key, "42").Result()
	if err != nil {
		t.Fatalf("追读榜读取失败: %v", err)
	}
	if entryScore(score) != 1 {
		t.Fatalf("追读人数 = %v, want 1（重复心跳不得重复计数）", score)
	}

	// 换一个章节：读者集合按 episode 隔离，新章从 0 开始，所以同一读者会再 +1。
	svc.RecordReader(ctx, "novel", 42, 1002, 8)
	score, _ = rdb.ZScore(ctx, key, "42").Result()
	if entryScore(score) != 2 {
		t.Fatalf("换章后追读人数 = %v, want 2", score)
	}
}

// TestResetReadthroughZeroesAllPeriods 章节发布后四周期分数归零。
func TestResetReadthroughZeroesAllPeriods(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := newRedisService(t, rdb)
	ctx := context.Background()

	svc.RecordPaidPurchase(ctx, "novel", 5, 0, 1, 10, 0)
	now := svc.now()
	for _, p := range Periods {
		key := seriesKey(BoardReadthrough, MediaNovel, p, now, time.UTC)
		rdb.ZIncrBy(ctx, key, 9, "5")
	}

	svc.ResetReadthrough("novel", 5)
	for _, p := range Periods {
		key := seriesKey(BoardReadthrough, MediaNovel, p, now, time.UTC)
		score, err := rdb.ZScore(ctx, key, "5").Result()
		if err != nil {
			t.Fatalf("周期 %s 读取失败: %v", p, err)
		}
		if score != 0 {
			t.Fatalf("周期 %s 追读分 = %v, want 0", p, score)
		}
	}

	// 非法品类/作品不应写任何键。
	svc.ResetReadthrough("all", 5)
	svc.ResetReadthrough("novel", 0)
}

// TestSortEntriesIsStable 同分时按 id 升序，保证每次请求名次一致。
func TestSortEntriesIsStable(t *testing.T) {
	rows := []Entry{
		{MemberID: 9, Score: 100},
		{MemberID: 3, Score: 100},
		{MemberID: 11, Score: 250},
		{MemberID: 1, Score: 0},
	}
	sortEntries(rows)
	want := []int64{11, 3, 9, 1}
	for i, w := range want {
		if rows[i].MemberID != w || rows[i].Rank != i+1 {
			t.Fatalf("第 %d 名 = %d(rank %d), want %d", i, rows[i].MemberID, rows[i].Rank, w)
		}
	}
}
