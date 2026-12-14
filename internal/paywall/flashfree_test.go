package paywall

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestParseFlashScope(t *testing.T) {
	t.Run("完整规则", func(t *testing.T) {
		s, err := ParseFlashScope([]byte(`{"media_types":["novel"],"series_ids":[12,34]}`))
		if err != nil {
			t.Fatal(err)
		}
		if !s.Matches("novel", 12) || !s.Matches("novel", 34) {
			t.Fatal("应命中所列作品")
		}
		if s.Matches("novel", 99) {
			t.Fatal("未列出的作品不应命中")
		}
		if s.Matches("comic", 12) {
			t.Fatal("媒体类型不符不应命中")
		}
		if s.Global() {
			t.Fatal("指定作品时不应是全局活动")
		}
	})
	t.Run("series_ids 为空即该媒体全站", func(t *testing.T) {
		s, err := ParseFlashScope([]byte(`{"media_types":["drama"],"series_ids":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		if !s.Global() || !s.Matches("drama", 1) || !s.Matches("drama", 99999) {
			t.Fatal("空 series_ids 应表示该媒体类型全站")
		}
		if s.Matches("novel", 1) {
			t.Fatal("未列出的媒体类型不应命中")
		}
	})
	t.Run("media_types 为空即全媒体", func(t *testing.T) {
		s, err := ParseFlashScope([]byte(`{"series_ids":[7]}`))
		if err != nil {
			t.Fatal(err)
		}
		if !s.Matches("novel", 7) || !s.Matches("comic", 7) || !s.Matches("drama", 7) {
			t.Fatal("空 media_types 应对全部媒体类型生效")
		}
	})
	t.Run("空规则返回零值范围", func(t *testing.T) {
		s, err := ParseFlashScope(nil)
		if err != nil {
			t.Fatal(err)
		}
		if !s.Global() || len(s.MediaTypes) != 0 {
			t.Fatalf("空规则应得到零值范围，实际 %+v", s)
		}
	})
	t.Run("脏 JSON 返回错误", func(t *testing.T) {
		if _, err := ParseFlashScope([]byte(`{oops`)); err == nil {
			t.Fatal("非法 JSON 应返回错误（调用方据此跳过活动，而不是当成全站限免）")
		}
	})
}

// newTestRedis 起一个进程内 miniredis 并返回 go-redis 客户端。
func newTestRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = c.Close() })
	return mr, c
}

func TestFlashStoreCache(t *testing.T) {
	ctx := context.Background()

	t.Run("nil Redis 保守返回 false", func(t *testing.T) {
		f := NewFlashStore(nil, nil, nil)
		if f.IsInFlashFree(ctx, "novel", 1) {
			t.Fatal("Redis 不可用时必须保守返回 false，绝不误放行")
		}
	})

	t.Run("全站限免", func(t *testing.T) {
		_, c := newTestRedis(t)
		f := NewFlashStore(nil, c, nil)
		f.writeCache(ctx, map[string]bool{"novel": true}, nil)

		if !f.IsInFlashFree(ctx, "novel", 42) {
			t.Fatal("全站限免应命中任意作品")
		}
		if f.IsInFlashFree(ctx, "comic", 42) {
			t.Fatal("未配置的媒体类型不应命中")
		}
	})

	t.Run("指定作品限免", func(t *testing.T) {
		_, c := newTestRedis(t)
		f := NewFlashStore(nil, c, nil)
		f.writeCache(ctx, nil, map[string][]int64{"novel": {7, 8}})

		if !f.IsInFlashFree(ctx, "novel", 7) || !f.IsInFlashFree(ctx, "novel", 8) {
			t.Fatal("清单内作品应命中")
		}
		if f.IsInFlashFree(ctx, "novel", 9) {
			t.Fatal("清单外作品不应命中")
		}
		if f.IsInFlashFree(ctx, "drama", 7) {
			t.Fatal("媒体类型隔离失效")
		}
	})

	t.Run("重建缓存会清掉旧活动", func(t *testing.T) {
		_, c := newTestRedis(t)
		f := NewFlashStore(nil, c, nil)
		f.writeCache(ctx, map[string]bool{"novel": true}, nil)
		if !f.IsInFlashFree(ctx, "novel", 1) {
			t.Fatal("前置条件：应命中")
		}
		// 活动结束：重建为空缓存。
		f.writeCache(ctx, nil, nil)
		if f.IsInFlashFree(ctx, "novel", 1) {
			t.Fatal("活动结束后不应继续放行")
		}
	})

	t.Run("缓存带 TTL", func(t *testing.T) {
		mr, c := newTestRedis(t)
		f := NewFlashStore(nil, c, nil)
		f.writeCache(ctx, map[string]bool{"novel": true}, nil)

		ttl := mr.TTL("campaign:flash_free:novel")
		if ttl <= 0 || ttl > flashFreeTTL {
			t.Fatalf("TTL 应落在 (0, %s]，实际 %s", flashFreeTTL, ttl)
		}
		// 时间快进超过 TTL 后缓存自然失效。
		mr.FastForward(flashFreeTTL + 1)
		if f.IsInFlashFree(ctx, "novel", 1) {
			t.Fatal("TTL 过期后不应继续命中")
		}
	})
}

func TestAutoSubscribeOpKeyStability(t *testing.T) {
	k1 := AutoSubscribeOpKey(7, 42)
	k2 := AutoSubscribeOpKey(7, 42)
	if k1 != k2 {
		t.Fatalf("同一用户同一章必须得到同一幂等键：%q != %q", k1, k2)
	}
	if AutoSubscribeOpKey(7, 43) == k1 {
		t.Fatal("不同章节应得到不同幂等键")
	}
	if AutoSubscribeOpKey(8, 42) == k1 {
		t.Fatal("不同用户应得到不同幂等键")
	}
	if len(k1) > 191 {
		t.Fatalf("幂等键长度 %d 超过 191", len(k1))
	}
	if BatchUnlockOpKey(7, 1, "rest") == BatchUnlockOpKey(7, 1, "next10") {
		t.Fatal("不同批量范围应得到不同幂等键")
	}
	if BuyoutOpKey(7, 1) == AutoSubscribeOpKey(7, 1) {
		t.Fatal("不同类型交易不应共享幂等键（否则会误判为重放）")
	}
}

func TestShouldAutoSubscribe(t *testing.T) {
	payDecision := Decision{RequirePay: true, FinalCoins: 5, CanAutoSubscribe: true}
	on := UserContext{UserID: 1, AutoSubscribeOn: true}

	if !ShouldAutoSubscribe(payDecision, on) {
		t.Fatal("登录 + 开关 + 需付费应走静默扣费")
	}
	if ShouldAutoSubscribe(payDecision, UserContext{UserID: 1}) {
		t.Fatal("未开启开关不应扣费")
	}
	if ShouldAutoSubscribe(payDecision, UserContext{UserID: 0, AutoSubscribeOn: true}) {
		t.Fatal("未登录不应扣费")
	}
	if ShouldAutoSubscribe(Decision{Allowed: true}, on) {
		t.Fatal("已放行章节不应扣费")
	}
	if ShouldAutoSubscribe(Decision{RequirePay: true, FinalCoins: 0, CanAutoSubscribe: true}, on) {
		t.Fatal("0 币不应扣费")
	}
}

// TestFlashFreeCanonicalSetKey 校验阶段 9 规范键：
// campaign:flash_free:{media} 的 "*" 哨兵与具体作品成员都能命中，
// 且缓存只使用规范 Set。
func TestFlashFreeCanonicalSetKey(t *testing.T) {
	ctx := context.Background()

	t.Run("全站限免写哨兵成员", func(t *testing.T) {
		_, c := newTestRedis(t)
		f := NewFlashStore(nil, c, nil)
		f.writeCache(ctx, map[string]bool{"drama": true}, nil)

		if !f.IsInFlashFree(ctx, "drama", 1) || !f.IsInFlashFree(ctx, "drama", 99999) {
			t.Fatal("哨兵成员应对该媒体类型全站生效")
		}
		if f.IsInFlashFree(ctx, "novel", 1) {
			t.Fatal("未配置的媒体类型不应命中")
		}
		ok, err := c.SIsMember(ctx, "campaign:flash_free:drama", "*").Result()
		if err != nil || !ok {
			t.Fatalf("规范键缺少哨兵成员: ok=%v err=%v", ok, err)
		}
		if ttl := c.TTL(ctx, "campaign:flash_free:drama").Val(); ttl <= 0 {
			t.Fatal("规范键必须带 TTL")
		}
	})

	t.Run("指定作品写入规范 Set", func(t *testing.T) {
		_, c := newTestRedis(t)
		f := NewFlashStore(nil, c, nil)
		f.writeCache(ctx, nil, map[string][]int64{"comic": {5, 6}})

		if !f.IsInFlashFree(ctx, "comic", 5) || !f.IsInFlashFree(ctx, "comic", 6) {
			t.Fatal("清单内作品应命中")
		}
		if f.IsInFlashFree(ctx, "comic", 7) {
			t.Fatal("清单外作品不应命中")
		}
		ok, _ := c.SIsMember(ctx, "campaign:flash_free:comic", "5").Result()
		if !ok {
			t.Fatal("规范键缺少作品成员")
		}
	})

	t.Run("重建会清掉旧规范键", func(t *testing.T) {
		_, c := newTestRedis(t)
		f := NewFlashStore(nil, c, nil)
		f.writeCache(ctx, map[string]bool{"novel": true}, nil)
		if !f.IsInFlashFree(ctx, "novel", 1) {
			t.Fatal("前置条件：应命中")
		}
		f.writeCache(ctx, nil, nil)
		if f.IsInFlashFree(ctx, "novel", 1) {
			t.Fatal("重建后旧限免必须失效")
		}
	})

	t.Run("seriesID<=0 仍可判定全站限免", func(t *testing.T) {
		_, c := newTestRedis(t)
		f := NewFlashStore(nil, c, nil)
		f.writeCache(ctx, map[string]bool{"novel": true}, nil)
		if !f.IsInFlashFree(ctx, "novel", 0) {
			t.Fatal("全站限免时 seriesID=0 也应命中")
		}
	})
}
