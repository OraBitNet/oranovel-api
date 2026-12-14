package setting

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// 版本号比对是「多机部署时设置改动能否及时生效」的核心机制，
// 用 miniredis 覆盖真实 Redis 语义（INCR / GET / 键不存在）。

func newVersionRedis(t *testing.T) (*miniredis.Miniredis, *versionTracker) {
	t.Helper()
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })
	return mr, newVersionTracker(c)
}

func TestVersionTrackerFirstReadAlwaysStale(t *testing.T) {
	_, ver := newVersionRedis(t)
	// 首次读取时本地还没有可信版本号，必须强制重载一次——
	// 否则节点刚启动就会用空缓存应答。
	if ver.fresh(context.Background()) {
		t.Fatal("首次读取应判定为「不新鲜」")
	}
}

func TestVersionTrackerStableAfterMark(t *testing.T) {
	_, ver := newVersionRedis(t)
	ctx := context.Background()

	ver.mark(ctx) // 模拟一次加载完成
	if !ver.fresh(ctx) {
		t.Fatal("加载后版本未变，应判定为新鲜")
	}
}

func TestVersionTrackerBumpInvalidates(t *testing.T) {
	_, ver := newVersionRedis(t)
	ctx := context.Background()

	ver.mark(ctx)
	if !ver.fresh(ctx) {
		t.Fatal("前置条件：应新鲜")
	}

	// 模拟「另一台机器写了设置」。
	_, other := newVersionRedis(t)
	_ = other
	if err := ver.v.(redisVersion).rdb.Incr(ctx, settingVersionKey).Err(); err != nil {
		t.Fatal(err)
	}

	if ver.fresh(ctx) {
		t.Fatal("远端版本递增后，本地缓存必须判定为失效")
	}
}

func TestVersionTrackerLocalBumpKeepsSelfFresh(t *testing.T) {
	// 本节点自己写入后不应立刻把自己的缓存判为失效（会多一次无谓重载）。
	_, ver := newVersionRedis(t)
	ctx := context.Background()
	ver.mark(ctx)
	ver.bump(ctx)
	if !ver.fresh(ctx) {
		t.Fatal("本节点 bump 后应保持自身缓存新鲜")
	}
}

func TestVersionTrackerNilRedisDegradesToTrue(t *testing.T) {
	// Redis 不可用时不能因为「不知道版本」就把所有缓存判失效——
	// 那会在 Redis 故障时让每次设置读取都打一次数据库。
	ver := newVersionTracker(nil)
	if !ver.fresh(context.Background()) {
		t.Fatal("无 Redis 时应判定为新鲜（退化为纯进程内缓存）")
	}
}

func TestFacadeInvalidateBumpsVersion(t *testing.T) {
	mr, ver := newVersionRedis(t)
	f := &Facade{cache: map[string]sectionMap{}, ver: ver}
	ctx := context.Background()

	before, _ := mr.Get(settingVersionKey)
	f.InvalidateCtx(ctx)
	after, _ := mr.Get(settingVersionKey)
	if before == after {
		t.Fatalf("Invalidate 应递增版本号，实际 before=%q after=%q", before, after)
	}
}

func TestFacadeCachedDropsOnRemoteBump(t *testing.T) {
	_, ver := newVersionRedis(t)
	ctx := context.Background()
	f := &Facade{cache: map[string]sectionMap{}, ver: ver}

	// 写入本地缓存并标记版本。
	f.store(ctx, "global", sectionMap{"common": {"site_name": "旧名"}})
	if _, ok := f.cached(ctx, "global"); !ok {
		t.Fatal("前置条件：应命中本地缓存")
	}

	// 另一台机器改了设置。
	ver.v.(redisVersion).rdb.Incr(ctx, settingVersionKey)

	if _, ok := f.cached(ctx, "global"); ok {
		t.Fatal("远端版本变化后不应再命中本地缓存")
	}
	// 且本地缓存已被整体清空（不是只丢这一个 domain）。
	if len(f.cache) != 0 {
		t.Fatalf("失效应清空整个缓存，实际还剩 %d 项", len(f.cache))
	}
}
