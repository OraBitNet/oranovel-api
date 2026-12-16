package campaign

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

func progressTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newProgressRedis 起一个进程内 miniredis 并返回 go-redis 客户端。
func newProgressRedis(t *testing.T) *redis.Client {
	t.Helper()
	mr := miniredis.RunT(t)
	return redis.NewClient(&redis.Options{Addr: mr.Addr()})
}

// TestParseProgressHotKey 覆盖热计数键的构造与解析（纯函数，不依赖 Redis/DB）。
func TestParseProgressHotKey(t *testing.T) {
	t.Run("构造与解析往返一致", func(t *testing.T) {
		key := progressHotKey(12, 34, "20260101")
		if want := "campaign:progress:hot:12:34:20260101"; key != want {
			t.Fatalf("progressHotKey = %q, want %q", key, want)
		}
		cid, uid, cycle, err := parseProgressHotKey(key)
		if err != nil {
			t.Fatalf("解析失败: %v", err)
		}
		if cid != 12 || uid != 34 || cycle != "20260101" {
			t.Fatalf("解析结果 = (%d,%d,%q), want (12,34,20260101)", cid, uid, cycle)
		}
	})

	t.Run("非法键报错", func(t *testing.T) {
		bad := []string{
			"campaign:progress:hot:",             // 缺少三段
			"campaign:progress:hot:1:2",          // 缺少 cycleKey
			"campaign:progress:hot:abc:2:202601", // campaignID 非数字
			"campaign:progress:hot:1:abc:202601", // userID 非数字
			"other:prefix:1:2:202601",            // 前缀不符
		}
		for _, k := range bad {
			if _, _, _, err := parseProgressHotKey(k); err == nil {
				t.Fatalf("键 %q 应解析失败", k)
			}
		}
	})
}

// TestMergeProgress 覆盖快照合并逻辑：DB 历史值 + 热计数增量逐指标相加。
func TestMergeProgress(t *testing.T) {
	got := mergeProgress(
		map[string]int64{"read_seconds": 10, "chapters": 5},
		map[string]int64{"read_seconds": 3, "checkin": 7},
	)
	want := map[string]int64{"read_seconds": 13, "chapters": 5, "checkin": 7}
	if len(got) != len(want) {
		t.Fatalf("合并结果条数 = %d, want %d (%+v)", len(got), len(want), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("合并结果[%s] = %d, want %d", k, got[k], v)
		}
	}
}

// TestProgressSnapshotHotOnly 验证 Snapshot 在无 DB（db=nil）时也能读取热计数。
func TestProgressSnapshotHotOnly(t *testing.T) {
	ctx := context.Background()
	rdb := newProgressRedis(t)
	store := NewDBProgressStore(nil, rdb, time.UTC, progressTestLogger())

	if err := store.AddHot(ctx, 1, 2, "read_seconds", "20260101", 60); err != nil {
		t.Fatalf("AddHot: %v", err)
	}
	if err := store.AddHot(ctx, 1, 2, "read_seconds", "20260101", 30); err != nil {
		t.Fatalf("AddHot: %v", err)
	}
	if err := store.AddHot(ctx, 1, 2, "chapters", "20260101", 2); err != nil {
		t.Fatalf("AddHot: %v", err)
	}

	snap, err := store.Snapshot(ctx, 1, 2, "20260101")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap["read_seconds"] != 90 || snap["chapters"] != 2 {
		t.Fatalf("快照 = %+v, want read_seconds=90 chapters=2", snap)
	}
	if empty, err := store.Snapshot(ctx, 1, 2, "20990101"); err != nil || len(empty) != 0 {
		t.Fatalf("空周期快照 = (%+v, %v), want 空 map 且无错误", empty, err)
	}
}

// TestProgressAddHotThenSnapshot 验证 AddHot 写入后 Snapshot 能读到热计数；
// 并验证无 Redis 时 AddHot 返回错误（可据此跳过依赖真实 Redis 的用例）。
func TestProgressAddHotThenSnapshot(t *testing.T) {
	ctx := context.Background()
	rdb := newProgressRedis(t)
	store := NewDBProgressStore(nil, rdb, time.UTC, progressTestLogger())

	if err := store.AddHot(ctx, 9, 8, "read_seconds", "20261216", 45); err != nil {
		t.Fatalf("AddHot: %v", err)
	}
	snap, err := store.Snapshot(ctx, 9, 8, "20261216")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap["read_seconds"] != 45 {
		t.Fatalf("热计数快照 read_seconds = %d, want 45", snap["read_seconds"])
	}

	noRedis := NewDBProgressStore(nil, nil, time.UTC, progressTestLogger())
	if err := noRedis.AddHot(ctx, 9, 8, "read_seconds", "20261216", 1); err == nil {
		t.Fatal("无 Redis 时 AddHot 应返回错误")
	}
}

// TestProgressAddIdempotent 验证重复 eventKey 只计一次、多指标互不影响、Set 幂等。
//
// 依赖真实 PostgreSQL（testdb.Start 在无 Docker 时自动 t.Skip）。
func TestProgressAddIdempotent(t *testing.T) {
	db := testdb.Start(t)
	ctx := context.Background()
	// testdb.reset 不清理活动引擎的三张新表，这里主动清一次避免跨用例串扰。
	if err := db.Exec("DELETE FROM campaign_event_ledger").Error; err != nil {
		t.Fatalf("清理事件账本失败: %v", err)
	}
	if err := db.Exec("DELETE FROM user_campaign_progress").Error; err != nil {
		t.Fatalf("清理进度表失败: %v", err)
	}
	store := NewDBProgressStore(db, nil, time.UTC, progressTestLogger())
	at := time.Now().UTC()

	// 同一 eventKey 投递两次，只累加一次。
	if err := store.Add(ctx, nil, 100, 200, "read_seconds", "20260101", 60, "evt-1", at); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := store.Add(ctx, nil, 100, 200, "read_seconds", "20260101", 60, "evt-1", at); err != nil {
		t.Fatalf("重复 Add 应静默忽略: %v", err)
	}
	if got, err := store.Get(ctx, 100, 200, "read_seconds", "20260101"); err != nil || got != 60 {
		t.Fatalf("重复事件后进度 = (%d, %v), want (60, nil)", got, err)
	}

	// 不同 eventKey 正常累加；多指标各自成行、互不影响。
	if err := store.Add(ctx, nil, 100, 200, "read_seconds", "20260101", 40, "evt-2", at); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := store.Add(ctx, nil, 100, 200, "chapters", "20260101", 3, "evt-3", at); err != nil {
		t.Fatalf("Add: %v", err)
	}
	rs, _ := store.Get(ctx, 100, 200, "read_seconds", "20260101")
	ch, _ := store.Get(ctx, 100, 200, "chapters", "20260101")
	if rs != 100 || ch != 3 {
		t.Fatalf("多指标进度 = read_seconds:%d chapters:%d, want 100 / 3", rs, ch)
	}

	// Set 为覆盖语义，且同一 eventKey 只生效一次。
	if err := store.Set(ctx, nil, 100, 200, "max_pos", "20260101", 100, "set-1", at); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := store.Set(ctx, nil, 100, 200, "max_pos", "20260101", 999, "set-1", at); err != nil {
		t.Fatalf("重复 Set 应静默忽略: %v", err)
	}
	if mp, _ := store.Get(ctx, 100, 200, "max_pos", "20260101"); mp != 100 {
		t.Fatalf("Set 重复事件只应生效一次, max_pos = %d, want 100", mp)
	}
}

// TestProgressFlushHot 验证热计数经 FlushHot 落库后不重复计、热计数被清空。
func TestProgressFlushHot(t *testing.T) {
	db := testdb.Start(t)
	ctx := context.Background()
	if err := db.Exec("DELETE FROM campaign_event_ledger").Error; err != nil {
		t.Fatalf("清理事件账本失败: %v", err)
	}
	if err := db.Exec("DELETE FROM user_campaign_progress").Error; err != nil {
		t.Fatalf("清理进度表失败: %v", err)
	}
	rdb := newProgressRedis(t)
	store := NewDBProgressStore(db, rdb, time.UTC, progressTestLogger())

	if err := store.AddHot(ctx, 300, 400, "read_seconds", "20260101", 120); err != nil {
		t.Fatalf("AddHot: %v", err)
	}
	if err := store.AddHot(ctx, 300, 400, "chapters", "20260101", 2); err != nil {
		t.Fatalf("AddHot: %v", err)
	}

	// 落库前：DB 无值，但快照能看到热计数。
	if v, _ := store.Get(ctx, 300, 400, "read_seconds", "20260101"); v != 0 {
		t.Fatalf("落库前 DB 值 = %d, want 0", v)
	}
	if snap, _ := store.Snapshot(ctx, 300, 400, "20260101"); snap["read_seconds"] != 120 {
		t.Fatalf("落库前快照 = %+v, want read_seconds=120", snap)
	}

	n, err := store.FlushHot(ctx, 100)
	if err != nil {
		t.Fatalf("FlushHot: %v", err)
	}
	if n != 2 {
		t.Fatalf("落库行数 = %d, want 2", n)
	}

	// 落库后：DB 有值、热计数清空、快照仍等于原值（不重复计）。
	if rs, _ := store.Get(ctx, 300, 400, "read_seconds", "20260101"); rs != 120 {
		t.Fatalf("落库后 read_seconds = %d, want 120", rs)
	}
	if ch, _ := store.Get(ctx, 300, 400, "chapters", "20260101"); ch != 2 {
		t.Fatalf("落库后 chapters = %d, want 2", ch)
	}
	snap2, _ := store.Snapshot(ctx, 300, 400, "20260101")
	if snap2["read_seconds"] != 120 || snap2["chapters"] != 2 {
		t.Fatalf("落库后快照 = %+v, want 不重复计 (120, 2)", snap2)
	}
	if hot, _ := store.HotSnapshot(ctx, 300, 400, "20260101"); len(hot) != 0 {
		t.Fatalf("落库后热计数应清空, 实际 %+v", hot)
	}
}

// TestCycleKeyForCampaign 覆盖从 rule_config.cycle 解析周期键的辅助函数。
func TestCycleKeyForCampaign(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 1, 0, 0, fixedCST)

	t.Run("无 cycle 默认 daily", func(t *testing.T) {
		c := &Campaign{RuleConfig: []byte(`{"tiers":[]}`)}
		got, err := CycleKeyForCampaign(c, now, fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		if got != "20260102" {
			t.Fatalf("周期键 = %q, want 20260102", got)
		}
	})

	t.Run("once 周期恒为 all", func(t *testing.T) {
		c := &Campaign{RuleConfig: []byte(`{"cycle":{"kind":"once"}}`)}
		got, err := CycleKeyForCampaign(c, now, fixedCST)
		if err != nil {
			t.Fatalf("不应报错: %v", err)
		}
		if got != "all" {
			t.Fatalf("周期键 = %q, want all", got)
		}
	})

	t.Run("脏 cycle JSON 报错", func(t *testing.T) {
		c := &Campaign{RuleConfig: []byte(`{"cycle":`)}
		if _, err := CycleKeyForCampaign(c, now, fixedCST); err == nil {
			t.Fatal("脏 cycle JSON 应报错")
		}
	})
}
