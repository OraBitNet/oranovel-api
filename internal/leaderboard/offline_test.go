package leaderboard

import (
	"context"
	"testing"
	"time"
)

// TestRebuildOfflineRenamesAtomically 验证离线重算的 RENAME 语义：
// 替换前旧榜可读、替换后新值生效、临时键不残留。
func TestRebuildOfflineRenamesAtomically(t *testing.T) {
	db := startTestDB(t)
	_, rdb := newTestRedis(t)
	svc := newServiceWithDB(t, db, rdb)

	ctx := context.Background()
	now := svc.now()
	key := seriesKey(BoardRating, MediaNovel, PeriodDaily, now, time.UTC)

	// 旧榜：放一个明显不同的值，证明重算确实替换而不是追加。
	rdb.ZAdd(ctx, key, redisZ(999999, "888"))

	seedRatingFixture(t, db)

	res, err := svc.RebuildOffline(ctx, BoardRating, MediaNovel)
	if err != nil {
		t.Fatalf("RebuildOffline: %v", err)
	}
	if len(res) != len(Periods) {
		t.Fatalf("重算周期数 = %d, want %d", len(res), len(Periods))
	}

	// 旧成员 888 必须消失（RENAME 覆盖整个键）。
	if _, err := rdb.ZScore(ctx, key, "888").Result(); err == nil {
		t.Fatal("旧键内容未被替换")
	}
	score, err := rdb.ZScore(ctx, key, "11").Result()
	if err != nil {
		t.Fatalf("新榜未写入书 11: %v", err)
	}
	if entryScore(score) <= 0 {
		t.Fatalf("书 11 的评分 = %v, 应为正数", score)
	}

	// 临时键必须清理干净。
	keys, _ := rdb.Keys(ctx, "*:tmp:*").Result()
	if len(keys) != 0 {
		t.Fatalf("临时键残留: %v", keys)
	}
}

// TestRebuildOfflineEmptyClearsBoard 周期内无人上榜时清空目标键，
// 而不是保留上一轮的陈旧数据。
func TestRebuildOfflineEmptyClearsBoard(t *testing.T) {
	db := startTestDB(t)
	_, rdb := newTestRedis(t)
	svc := newServiceWithDB(t, db, rdb)
	ctx := context.Background()

	key := seriesKey(BoardRising, MediaNovel, PeriodDaily, svc.now(), time.UTC)
	rdb.ZAdd(ctx, key, redisZ(5000, "123"))

	if _, err := svc.RebuildOffline(ctx, BoardRising, MediaNovel); err != nil {
		t.Fatalf("RebuildOffline: %v", err)
	}
	if svc.redisKeyExists(ctx, key) {
		t.Fatal("空结果必须清空旧榜")
	}
}

// TestRebuildOfflineRejectsRealtimeBoards 实时榜不允许走离线重算。
func TestRebuildOfflineRejectsRealtimeBoards(t *testing.T) {
	_, rdb := newTestRedis(t)
	svc := &Service{rdb: rdb, log: discardLogger()}
	if _, err := svc.RebuildOffline(context.Background(), BoardBestseller, MediaNovel); err == nil {
		t.Fatal("bestseller 不是离线榜单，应报错")
	}
	if _, err := svc.RebuildOffline(context.Background(), BoardRising, MediaAll); err == nil {
		t.Fatal("全站品类不是合法目标，应报错")
	}
}
