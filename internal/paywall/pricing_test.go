package paywall

import "testing"

func recalcSeries(mode Mode, freeCount int) SeriesPolicy {
	return SeriesPolicy{
		MediaType: "novel", SeriesID: 1, IsVIPContract: true,
		PaywallMode: mode, FreeEpisodeCount: freeCount, PricePerThousand: 5,
		VIPDiscountBP: 8000, BuyoutPriceCoins: 3000,
	}
}

// chapters 造一批章节：no → 字数。
func chaptersOf(wordCounts map[int]int) []ChapterRef {
	out := make([]ChapterRef, 0, len(wordCounts))
	for no := 1; no <= len(wordCounts); no++ {
		out = append(out, ChapterRef{ID: int64(no * 10), No: no, WordCount: wordCounts[no]})
	}
	return out
}

func TestChapterPrice(t *testing.T) {
	cases := []struct {
		words       int
		perThousand int64
		want        int64
	}{
		{0, 5, 0},
		{-10, 5, 0},
		{1000, 5, 5},
		{2000, 5, 10},
		{1500, 5, 8}, // 7.5 向上取整
		{1, 5, 1},    // 非零字数至少 1 币
		{999, 1, 1},  // 0.999 向上取整为 1
		{3000, 0, 0}, // 千字价为 0 则免费
	}
	for _, c := range cases {
		if got := ChapterPrice(c.words, c.perThousand); got != c.want {
			t.Errorf("ChapterPrice(%d,%d) = %d，期望 %d", c.words, c.perThousand, got, c.want)
		}
	}
}

func TestPlanBatchRecalculate(t *testing.T) {
	// 20 章：第 1..5 章是通告（<300 字），6..20 章正常，21..22 章正常。
	words := map[int]int{}
	for i := 1; i <= 22; i++ {
		words[i] = 2000
	}
	for i := 1; i <= 5; i++ {
		words[i] = 120
	}
	chapters := chaptersOf(words)
	// 第 22 章挂一个手动特例（请假条，作者已设免费）。
	chapters[21].IsAccessOverride = true
	chapters[21].AccessType = AccessFree

	t.Run("前20章免费改前10章", func(t *testing.T) {
		plan := PlanBatchRecalculate(recalcSeries(ModeFreeNThenPaid, 10), chapters)
		if len(plan) != len(chapters) {
			t.Fatalf("计划条数 %d，期望 %d", len(plan), len(chapters))
		}
		for i, p := range plan {
			no := chapters[i].No
			switch {
			case no == 22:
				if !p.Skip {
					t.Fatalf("第 %d 章为手动特例，应 Skip", no)
				}
			case no <= 10, no <= 5:
				if p.Skip || p.AccessType != AccessFree || p.PriceCoins != 0 {
					t.Fatalf("第 %d 章应免费，实际 %+v", no, p)
				}
			default:
				if p.Skip || p.AccessType != AccessPaid || p.PriceCoins != 10 {
					t.Fatalf("第 %d 章应 10 币付费，实际 %+v", no, p)
				}
			}
		}
	})

	t.Run("通告章自动免费", func(t *testing.T) {
		plan := PlanBatchRecalculate(recalcSeries(ModeFreeNThenPaid, 1), chapters)
		for i, p := range plan {
			no := chapters[i].No
			if no <= 5 && !p.Skip && p.AccessType != AccessFree {
				t.Fatalf("第 %d 章字数 %d < %d，应自动免费，实际 %+v",
					no, chapters[i].WordCount, MinChargeableWords, p)
			}
		}
	})

	t.Run("free_n_then_vip 落 vip", func(t *testing.T) {
		plan := PlanBatchRecalculate(recalcSeries(ModeFreeNThenVIP, 2), chapters)
		if p := plan[9]; p.AccessType != AccessVIP { // 第 10 章
			t.Fatalf("第 10 章应为 vip，实际 %+v", p)
		}
	})

	t.Run("manual 模式全书不动", func(t *testing.T) {
		plan := PlanBatchRecalculate(recalcSeries(ModeManual, 10), chapters)
		for _, p := range plan {
			if !p.Skip {
				t.Fatalf("manual 模式应整本 Skip，实际 %+v", p)
			}
		}
	})

	t.Run("未签约全书免费", func(t *testing.T) {
		s := recalcSeries(ModeFreeNThenPaid, 10)
		s.IsVIPContract = false
		for _, p := range PlanBatchRecalculate(s, chapters) {
			if !p.Skip && p.AccessType != AccessFree {
				t.Fatalf("未签约应全免费，实际 %+v", p)
			}
		}
	})

	t.Run("free_all 全书免费", func(t *testing.T) {
		for _, p := range PlanBatchRecalculate(recalcSeries(ModeFreeAll, 0), chapters) {
			if !p.Skip && p.AccessType != AccessFree {
				t.Fatalf("free_all 应全免费，实际 %+v", p)
			}
		}
	})

	t.Run("buyout 模式不按章计价", func(t *testing.T) {
		for _, p := range PlanBatchRecalculate(recalcSeries(ModeBuyout, 2), chapters) {
			if p.Skip {
				continue
			}
			if p.AccessType == AccessFree && p.PriceCoins != 0 {
				t.Fatalf("免费章不应带价，实际 %+v", p)
			}
			if p.AccessType == AccessPaid && p.PriceCoins != 0 {
				t.Fatalf("买断模式章节不应有单章价，实际 %+v", p)
			}
		}
	})

	t.Run("免费区间边界", func(t *testing.T) {
		plan := PlanBatchRecalculate(recalcSeries(ModeFreeNThenPaid, 12), chapters)
		if plan[11].AccessType != AccessFree { // 第 12 章（边界内）
			t.Fatalf("第 12 章应免费，实际 %+v", plan[11])
		}
		if plan[12].AccessType != AccessPaid { // 第 13 章（越界）
			t.Fatalf("第 13 章应收费，实际 %+v", plan[12])
		}
	})
}
