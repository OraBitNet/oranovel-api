package paywall

import (
	"context"
	"testing"
)

func batchSeries() SeriesPolicy {
	return SeriesPolicy{
		MediaType: "novel", SeriesID: 1, IsVIPContract: true,
		PaywallMode: ModeFreeNThenPaid, FreeEpisodeCount: 5,
		PricePerThousand: 5, VIPDiscountBP: 10000, BuyoutPriceCoins: 3000,
	}
}

// paidChapters 造 n 个每章 10 币的付费章节（第 1..n 章）。
func paidChapters(n int) []ChapterRef {
	out := make([]ChapterRef, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, ChapterRef{ID: int64(100 + i), No: i, WordCount: 2000, AccessType: AccessPaid, PriceCoins: 10})
	}
	return out
}

func TestParseBatchDiscount(t *testing.T) {
	t.Run("默认值", func(t *testing.T) {
		got := ParseBatchDiscount(nil)
		if got != DefaultBatchDiscount {
			t.Fatalf("空输入应回落默认折扣，实际 %+v", got)
		}
	})
	t.Run("合法值", func(t *testing.T) {
		got := ParseBatchDiscount([]byte(`{"10":9500,"50":8000,"all":7000}`))
		want := BatchDiscount{Next10BP: 9500, Next50BP: 8000, AllBP: 7000}
		if got != want {
			t.Fatalf("解析结果 %+v，期望 %+v", got, want)
		}
	})
	t.Run("缺键回落默认", func(t *testing.T) {
		got := ParseBatchDiscount([]byte(`{"10":9500}`))
		if got.Next10BP != 9500 || got.Next50BP != DefaultBatchDiscount.Next50BP || got.AllBP != DefaultBatchDiscount.AllBP {
			t.Fatalf("缺失键应各自回落默认，实际 %+v", got)
		}
	})
	t.Run("非法值回落默认（0 折 = 白送，必须挡住）", func(t *testing.T) {
		got := ParseBatchDiscount([]byte(`{"10":0,"50":12000,"all":-5}`))
		if got != DefaultBatchDiscount {
			t.Fatalf("非法折扣应回落默认，实际 %+v", got)
		}
	})
	t.Run("脏 JSON 回落默认", func(t *testing.T) {
		if got := ParseBatchDiscount([]byte(`{not json`)); got != DefaultBatchDiscount {
			t.Fatalf("非法 JSON 应回落默认，实际 %+v", got)
		}
	})
	t.Run("BPFor", func(t *testing.T) {
		d := BatchDiscount{Next10BP: 9000, Next50BP: 8500, AllBP: 7500}
		if d.BPFor(ScopeNext10) != 9000 || d.BPFor(ScopeNext50) != 8500 || d.BPFor(ScopeRest) != 7500 {
			t.Fatalf("BPFor 映射错误: %+v", d)
		}
		if d.BPFor("bogus") != BasisPointsFull {
			t.Fatal("未知范围应返回满值折扣")
		}
	})
}

func TestQuoteBatchUnlock(t *testing.T) {
	ctx := context.Background()
	s := batchSeries()
	// 10 章：1..5 免费区间，6..10 付费（每章 10 币）。
	chapters := paidChapters(10)
	disc := DefaultBatchDiscount

	t.Run("next10 全取且 9 折", func(t *testing.T) {
		q := QuoteBatchUnlock(ctx, nil, s, chapters, nil, 0, ScopeNext10, disc, UserContext{})
		if len(q.ChapterIDs) != 5 {
			t.Fatalf("应解锁 5 个付费章，实际 %d：%v", len(q.ChapterIDs), q.ChapterIDs)
		}
		if q.OriginalCoins != 50 || q.FinalCoins != 45 || q.DiscountBP != 9000 {
			t.Fatalf("10 章应 50→45（9 折），实际 %+v", q)
		}
	})

	t.Run("rest 取全部且 75 折", func(t *testing.T) {
		q := QuoteBatchUnlock(ctx, nil, s, chapters, nil, 0, ScopeRest, disc, UserContext{})
		if q.OriginalCoins != 50 || q.FinalCoins != 37 || q.DiscountBP != 7500 {
			t.Fatalf("全订应 50→37（75 折向下取整），实际 %+v", q)
		}
	})

	t.Run("按当前章截断", func(t *testing.T) {
		q := QuoteBatchUnlock(ctx, nil, s, chapters, nil, 8, ScopeRest, disc, UserContext{})
		if len(q.ChapterIDs) != 2 || q.OriginalCoins != 20 {
			t.Fatalf("第 8 章之后应只剩 2 章，实际 %+v", q)
		}
	})

	t.Run("已购章节剔除", func(t *testing.T) {
		purchased := map[int64]bool{106: true, 107: true}
		q := QuoteBatchUnlock(ctx, nil, s, chapters, purchased, 5, ScopeRest, disc, UserContext{})
		if len(q.ChapterIDs) != 3 {
			t.Fatalf("已购 2 章应剔除，实际 %v", q.ChapterIDs)
		}
	})

	t.Run("全部已购返回空", func(t *testing.T) {
		purchased := map[int64]bool{}
		for _, c := range chapters {
			purchased[c.ID] = true
		}
		q := QuoteBatchUnlock(ctx, nil, s, chapters, purchased, 0, ScopeRest, disc, UserContext{})
		if !q.Empty() || q.FinalCoins != 0 {
			t.Fatalf("全已购应返回空报价，实际 %+v", q)
		}
	})

	t.Run("限免期间无需付费", func(t *testing.T) {
		q := QuoteBatchUnlock(ctx, stubFlash{true}, s, chapters, nil, 0, ScopeRest, disc, UserContext{})
		if !q.Empty() {
			t.Fatalf("限免期间不应产生报价，实际 %+v", q)
		}
	})

	t.Run("override 免费章不进集合", func(t *testing.T) {
		override := append([]ChapterRef(nil), chapters...)
		override[5].IsAccessOverride = true // 第 6 章设为免费特例
		override[5].AccessType = AccessFree
		override[5].PriceCoins = 0
		q := QuoteBatchUnlock(ctx, nil, s, override, nil, 0, ScopeRest, disc, UserContext{})
		if len(q.ChapterIDs) != 4 {
			t.Fatalf("特例免费章应剔除，实际 %v", q.ChapterIDs)
		}
	})

	t.Run("非法范围返回空", func(t *testing.T) {
		if q := QuoteBatchUnlock(ctx, nil, s, chapters, nil, 0, "bogus", disc, UserContext{}); !q.Empty() {
			t.Fatalf("非法范围应返回空报价，实际 %+v", q)
		}
	})

	t.Run("next10 只取前 10 个付费章", func(t *testing.T) {
		many := paidChapters(30)
		q := QuoteBatchUnlock(ctx, nil, s, many, nil, 0, ScopeNext10, disc, UserContext{})
		if len(q.ChapterIDs) != 10 {
			t.Fatalf("next10 应只取 10 章，实际 %d", len(q.ChapterIDs))
		}
		if q.OriginalCoins != 100 || q.FinalCoins != 90 {
			t.Fatalf("10 章 100→90，实际 %+v", q)
		}
	})

	t.Run("next50 在章节不足时取全部", func(t *testing.T) {
		many := paidChapters(30)
		q := QuoteBatchUnlock(ctx, nil, s, many, nil, 0, ScopeNext50, disc, UserContext{})
		if len(q.ChapterIDs) != 25 { // 30 - 前 5 章免费
			t.Fatalf("应取 25 个付费章，实际 %d", len(q.ChapterIDs))
		}
		if q.DiscountBP != 8500 {
			t.Fatalf("next50 应为 85 折，实际 %d", q.DiscountBP)
		}
	})

	t.Run("报价不为 0 币", func(t *testing.T) {
		tiny := []ChapterRef{{ID: 1, No: 6, WordCount: 2000, AccessType: AccessPaid, PriceCoins: 1}}
		q := QuoteBatchUnlock(ctx, nil, s, tiny, nil, 0, ScopeRest, BatchDiscount{AllBP: 1}, UserContext{})
		if q.FinalCoins < 1 {
			t.Fatalf("有需付章节时最终价至少 1 币，实际 %+v", q)
		}
	})
}
