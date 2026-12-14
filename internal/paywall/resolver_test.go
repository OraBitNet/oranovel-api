package paywall

import (
	"context"
	"testing"
)

// stubFlash 是 FlashFreeChecker 的固定返回值实现，供纯逻辑测试使用。
type stubFlash struct{ hit bool }

func (s stubFlash) IsInFlashFree(context.Context, string, int64) bool { return s.hit }

// paidSeries 是「已签约 + 前 20 章免费 + 千字 5 币 + VIP 8 折」的基准作品。
func paidSeries() SeriesPolicy {
	return SeriesPolicy{
		MediaType: "novel", SeriesID: 1, IsVIPContract: true,
		PaywallMode: ModeFreeNThenPaid, FreeEpisodeCount: 20,
		PricePerThousand: 5, VIPDiscountBP: 8000, BuyoutPriceCoins: 3000,
	}
}

func paidChapter(no int) EpisodeTarget {
	return EpisodeTarget{EpisodeID: int64(1000 + no), EpisodeNo: no, AccessType: AccessPaid, BasePriceCoins: 10}
}

func TestResolvePriority(t *testing.T) {
	ctx := context.Background()
	vipOn := UserContext{UserID: 7, IsVIP: true, AutoSubscribeOn: true}

	cases := []struct {
		name       string
		flash      FlashFreeChecker
		series     SeriesPolicy
		ep         EpisodeTarget
		user       UserContext
		wantRule   string
		wantPay    bool
		wantCoin   int64
		wantAccess string
	}{
		{
			name:  "L1 限免压过买断与已购",
			flash: stubFlash{true}, series: paidSeries(), ep: paidChapter(80),
			user:     UserContext{UserID: 7, HasBoughtFullBook: true, HasBoughtEpisode: true},
			wantRule: RuleFlashFree,
		},
		{
			name:   "L1 限免压过全本免费（不能提前短路）",
			flash:  stubFlash{true},
			series: SeriesPolicy{MediaType: "novel", PaywallMode: ModeFreeAll},
			ep:     paidChapter(1), wantRule: RuleFlashFree,
		},
		{
			name:   "L2 全本买断优先于单章",
			series: paidSeries(), ep: paidChapter(80),
			user:     UserContext{UserID: 7, HasBoughtFullBook: true, HasBoughtEpisode: true},
			wantRule: RuleFullBuyout,
		},
		{
			name:   "L2 单章已购",
			series: paidSeries(), ep: paidChapter(80),
			user:     UserContext{UserID: 7, HasBoughtEpisode: true},
			wantRule: RuleEpisodePurchased,
		},
		{
			name:     "L3 特例免费（第 80 章请假条）",
			series:   paidSeries(),
			ep:       EpisodeTarget{EpisodeNo: 80, AccessType: AccessPaid, BasePriceCoins: 0, IsAccessOverride: true},
			wantRule: RuleOverrideFree,
		},
		{
			name:     "L3 特例付费压过前 N 章免费区间",
			series:   paidSeries(),
			ep:       EpisodeTarget{EpisodeNo: 5, AccessType: AccessPaid, BasePriceCoins: 10, IsAccessOverride: true},
			wantRule: RuleOverridePaid, wantPay: true, wantCoin: 10,
		},
		{
			name: "L3 manual 模式只认章节自身设置",
			series: SeriesPolicy{MediaType: "novel", IsVIPContract: true, PaywallMode: ModeManual,
				FreeEpisodeCount: 999, VIPDiscountBP: 10000},
			ep:       EpisodeTarget{EpisodeNo: 3, AccessType: AccessPaid, BasePriceCoins: 7},
			wantRule: RuleOverridePaid, wantPay: true, wantCoin: 7,
		},
		{
			name:   "L4 未签约强制免费",
			series: SeriesPolicy{MediaType: "novel", PaywallMode: ModeFreeNThenPaid, FreeEpisodeCount: 1},
			ep:     paidChapter(50), wantRule: RuleFreeMode,
		},
		{
			name:   "L4 free_all 强制免费",
			series: SeriesPolicy{MediaType: "novel", IsVIPContract: true, PaywallMode: ModeFreeAll},
			ep:     paidChapter(50), wantRule: RuleFreeMode,
		},
		{
			name:   "L4 前 N 章边界章仍免费",
			series: paidSeries(), ep: paidChapter(20), wantRule: RuleFreeTier,
		},
		{
			name:   "L4 第 N+1 章起收费",
			series: paidSeries(), ep: paidChapter(21), wantRule: RulePaid, wantPay: true, wantCoin: 10,
		},
		{
			name:   "L4 VIP 全免（bp=0）",
			series: func() SeriesPolicy { s := paidSeries(); s.VIPDiscountBP = 0; return s }(),
			ep:     paidChapter(21), user: vipOn, wantRule: RuleVIPFree,
		},
		{
			name:   "L4 VIP 8 折",
			series: func() SeriesPolicy { s := paidSeries(); s.VIPDiscountBP = 8000; return s }(),
			ep:     paidChapter(21), user: vipOn, wantRule: RulePaid, wantPay: true, wantCoin: 8,
		},
		{
			name:   "L4 VIP 不打折（bp=10000）",
			series: func() SeriesPolicy { s := paidSeries(); s.VIPDiscountBP = 10000; return s }(),
			ep:     paidChapter(21), user: vipOn, wantRule: RulePaid, wantPay: true, wantCoin: 10,
		},
		{
			name:   "L4 VIP 折扣后不足 1 币时钳到 1",
			series: func() SeriesPolicy { s := paidSeries(); s.VIPDiscountBP = 1; return s }(),
			ep:     paidChapter(21), user: vipOn, wantRule: RulePaid, wantPay: true, wantCoin: 1,
		},
		{
			name:   "L4 free_n_then_vip 标记为 VIP 章节",
			series: func() SeriesPolicy { s := paidSeries(); s.PaywallMode = ModeFreeNThenVIP; return s }(),
			ep:     paidChapter(21), wantRule: RulePaid, wantPay: true, wantCoin: 10,
			wantAccess: AccessVIP,
		},
		{
			name:   "L4 buyout 按整本价收费",
			series: func() SeriesPolicy { s := paidSeries(); s.PaywallMode = ModeBuyout; return s }(),
			ep:     paidChapter(21), wantRule: RuleBuyout, wantPay: true, wantCoin: 3000,
		},
		{
			name:     "L4 章节未配置价格不拦人",
			series:   paidSeries(),
			ep:       EpisodeTarget{EpisodeNo: 21, AccessType: AccessPaid, BasePriceCoins: 0},
			wantRule: RuleFreeTier,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := NewResolver(c.flash).Resolve(ctx, c.series, c.ep, c.user)
			if got.Rule != c.wantRule {
				t.Fatalf("Rule = %q，期望 %q（决策 %+v）", got.Rule, c.wantRule, got)
			}
			if c.wantPay && (!got.RequirePay || got.Allowed) {
				t.Fatalf("应要求付费，实际 %+v", got)
			}
			if c.wantCoin > 0 && got.FinalCoins != c.wantCoin {
				t.Fatalf("FinalCoins = %d，期望 %d", got.FinalCoins, c.wantCoin)
			}
			if !c.wantPay && !got.Allowed {
				t.Fatalf("应放行，实际 %+v", got)
			}
			if c.wantAccess != "" && got.AccessType != c.wantAccess {
				t.Fatalf("AccessType = %q，期望 %q", got.AccessType, c.wantAccess)
			}
		})
	}
}

func TestResolveAutoSubscribeGate(t *testing.T) {
	ctx := context.Background()
	s := paidSeries()
	ep := paidChapter(21)

	if d := NewResolver(nil).Resolve(ctx, s, ep, UserContext{}); d.CanAutoSubscribe {
		t.Fatal("未登录不应允许自动订阅")
	}
	if d := NewResolver(nil).Resolve(ctx, s, ep, UserContext{UserID: 1}); d.CanAutoSubscribe {
		t.Fatal("未开启自动订阅开关不应允许")
	}
	if d := NewResolver(nil).Resolve(ctx, s, ep, UserContext{UserID: 1, AutoSubscribeOn: true}); !d.CanAutoSubscribe {
		t.Fatal("登录 + 开关 + 需付费应允许自动订阅")
	}
	// 免费章不产生扣费，也就不存在自动订阅。
	if d := NewResolver(nil).Resolve(ctx, s, paidChapter(3), UserContext{UserID: 1, AutoSubscribeOn: true}); d.CanAutoSubscribe {
		t.Fatal("免费章不应允许自动订阅")
	}
	// 买断模式不支持逐章自动订阅（整本价 ≠ 单章价）。
	buyout := s
	buyout.PaywallMode = ModeBuyout
	if d := NewResolver(nil).Resolve(ctx, buyout, ep, UserContext{UserID: 1, AutoSubscribeOn: true}); d.CanAutoSubscribe {
		t.Fatal("买断模式不应允许自动订阅")
	}
}

func TestResolveBuyoutAction(t *testing.T) {
	ctx := context.Background()
	s := paidSeries()

	d := NewResolver(nil).DecideBuyout(ctx, s, UserContext{UserID: 1})
	if d.Allowed || !d.RequirePay || d.FinalCoins != 3000 {
		t.Fatalf("应要求支付买断价 3000，实际 %+v", d)
	}
	if d := NewResolver(nil).DecideBuyout(ctx, s, UserContext{UserID: 1, HasBoughtFullBook: true}); !d.Allowed {
		t.Fatal("已买断应放行")
	}
	noBuyout := s
	noBuyout.BuyoutPriceCoins = 0
	if d := NewResolver(nil).DecideBuyout(ctx, noBuyout, UserContext{UserID: 1}); d.Allowed || d.RequirePay {
		t.Fatalf("未配置买断价时不可购买，实际 %+v", d)
	}
	if d := NewResolver(stubFlash{true}).DecideBuyout(ctx, s, UserContext{UserID: 1}); !d.Allowed || d.Rule != RuleFlashFree {
		t.Fatalf("限免期间买断应放行，实际 %+v", d)
	}
}

func TestApplyBasisPoints(t *testing.T) {
	cases := []struct{ amount, bp, want int64 }{
		{100, 8000, 80},
		{100, 10000, 100},
		{100, 0, 0},
		{0, 8000, 0},
		{1, 8000, 0}, // 向下取整，调用方负责钳到 1
		{999, 7500, 749},
	}
	for _, c := range cases {
		if got := ApplyBasisPoints(c.amount, c.bp); got != c.want {
			t.Errorf("ApplyBasisPoints(%d,%d) = %d，期望 %d", c.amount, c.bp, got, c.want)
		}
	}
}
