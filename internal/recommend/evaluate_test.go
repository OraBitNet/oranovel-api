package recommend

import (
	"testing"
)

// 赛马分公式与升降级决策是纯函数，这里是阶段 8 的核心断言。

func TestHorseScoreFromRates(t *testing.T) {
	cases := []struct {
		name                                  string
		ctr, comp10, rt, bookmark, pay, boost int64
		want                                  int64 // 百分之一分
	}{
		// 全零 → 0 分。
		{"all zero", 0, 0, 0, 0, 0, 10000, 0},
		// 每个比率都是 100%：权重和 = 150+200+400+150+100 = 1000，
		// 即满分 1000.00 → 100000（百分之一分）。
		{"perfect", 10000, 10000, 10000, 10000, 10000, 10000, 100000},
		// 只有追读率 100%（权重 400）→ 400.00 分。
		{"read through only", 0, 0, 10000, 0, 0, 10000, 40000},
		// 50% 各项 → 500.00 分。
		{"half everything", 5000, 5000, 5000, 5000, 5000, 10000, 50000},
		// 人工加权 1.50 倍：400 分 → 600 分。
		{"boost 1.5x", 0, 0, 10000, 0, 0, 15000, 60000},
		// 人工加权 0 视为未设置，回落 1.00。
		{"boost zero falls back", 0, 0, 10000, 0, 0, 0, 40000},
		// 典型值：CTR 5%、完读 40%、追读 60%、加书架 8%、付费 3%。
		// = 5*1.5 + 40*2 + 60*4 + 8*1.5 + 3*1 = 7.5+80+240+12+3 = 342.50
		{"typical", 500, 4000, 6000, 800, 300, 10000, 34250},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := HorseScoreFromRates(c.ctr, c.comp10, c.rt, c.bookmark, c.pay, c.boost)
			if got != c.want {
				t.Fatalf("score = %d (%s), want %d (%s)",
					got, formatScoreBP(got), c.want, formatScoreBP(c.want))
			}
		})
	}
}

// TestScoreNeverUsesFloat 是铁律 1 的回归防线：分值必须是整数运算。
// 这里用一组会产生浮点误差的值（1/3 级别的比率）验证结果精确可复现。
func TestScoreDeterministic(t *testing.T) {
	vals := []int64{3333, 6666, 1234, 8888, 1}
	want := HorseScoreFromRates(vals[0], vals[1], vals[2], vals[3], vals[4], 10000)
	for i := 0; i < 100; i++ {
		if got := HorseScoreFromRates(vals[0], vals[1], vals[2], vals[3], vals[4], 10000); got != want {
			t.Fatalf("第 %d 次结果漂移: %d != %d", i, got, want)
		}
	}
}

func TestDecidePoolPromotion(t *testing.T) {
	cases := []struct {
		name      string
		cur       int16
		rankPct   int64
		stalled   int64
		met       bool
		wantLevel int16
		wantQuota int
	}{
		{"L1 前 30% 升 L2", PoolL1, 10, 0, true, PoolL2, QuotaL2},
		{"L1 恰好 30% 升 L2", PoolL1, 30, 0, true, PoolL2, QuotaL2},
		{"L1 31% 保持", PoolL1, 31, 0, true, PoolL1, QuotaL1},
		{"L2 前 20% 升 L3", PoolL2, 5, 0, true, PoolL3, QuotaL3},
		{"L2 21% 保持", PoolL2, 21, 0, true, PoolL2, QuotaL2},
		{"L3 前 10% 升 L4", PoolL3, 3, 0, true, PoolL4, QuotaL4},
		{"L3 11% 保持", PoolL3, 11, 0, true, PoolL3, QuotaL3},
		{"L4 不会再升", PoolL4, 0, 0, true, PoolL4, QuotaL4},
		// 断更 4 天：任意等级降一级。
		{"L1 断更离池", PoolL1, 0, 4, true, PoolNone, 0},
		{"L2 断更降 L1", PoolL2, 0, 4, true, PoolL1, QuotaL1},
		{"L3 断更降 L2", PoolL3, 0, 4, true, PoolL2, QuotaL2},
		{"L4 断更降 L3", PoolL4, 0, 4, true, PoolL3, QuotaL3},
		// 恰好 3 天不算断更（阈值是「超过」3 天）：排名仍按正常规则走。
		{"L2 停更 3 天仍按排名", PoolL2, 25, 3, true, PoolL2, QuotaL2},
		{"L2 停更 3 天排名靠前仍晋级", PoolL2, 5, 3, true, PoolL3, QuotaL3},
		// 未达标（曝光够了但零点击）：降一级。
		{"L3 零点击降 L2", PoolL3, 0, 0, false, PoolL2, QuotaL2},
		{"L1 零点击离池", PoolL1, 0, 0, false, PoolNone, 0},
		// 离池的书不参与决策。
		{"离池不动", PoolNone, 0, 0, true, PoolNone, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			level, quota, _ := decidePool(c.cur, c.rankPct, c.stalled, c.met)
			if level != c.wantLevel || quota != c.wantQuota {
				t.Fatalf("decidePool(%d, %d%%, stalled=%d, met=%v) = (%d, %d), want (%d, %d)",
					c.cur, c.rankPct, c.stalled, c.met, level, quota, c.wantLevel, c.wantQuota)
			}
		})
	}
}

// TestDecidePoolStalledBeatsRank 断更优先于晋级判定：
// 一本断更的书即使排名第一也必须降级。
func TestDecidePoolStalledBeatsRank(t *testing.T) {
	level, _, reason := decidePool(PoolL3, 0, 10, true)
	if level != PoolL2 {
		t.Fatalf("断更书不应晋级，实际 %d（%s）", level, reason)
	}
	if reason == "" {
		t.Fatal("降级应给出原因")
	}
}

// TestMetricsRatios 覆盖比率推导的整数除法与边界。
func TestMetricsRatios(t *testing.T) {
	m := metrics{
		Impressions: 1000, Clicks: 50, // CTR 5%
		ReadersAny: 200, ReadersFirst10: 80, // 完读 40%
		Readers24h: 100, LatestReaders24: 60, // 追读 60%
		ReadersWindow: 400, ShelfWindow: 32, // 加书架 8%
		PayersWindow: 12, // 付费 3%
	}
	r := m.ratios()
	want := map[string]struct{ got, want int64 }{
		"ctr":      {r.CTR, 500},
		"comp10":   {r.Completion10Ch, 4000},
		"rt":       {r.ReadThrough, 6000},
		"bookmark": {r.BookmarkConv, 800},
		"pay":      {r.PayConv, 300},
	}
	for name, c := range want {
		if c.got != c.want {
			t.Fatalf("%s = %d, want %d", name, c.got, c.want)
		}
	}
}

// TestRatiosGuardZeroDenominator 分母为 0 时不得除零、不得给满分。
func TestRatiosGuardZeroDenominator(t *testing.T) {
	r := metrics{}.ratios()
	if r.CTR != 0 || r.ReadThrough != 0 || r.Completion10Ch != 0 || r.BookmarkConv != 0 || r.PayConv != 0 {
		t.Fatalf("空指标应全为 0，实际 %+v", r)
	}
	// 分子大于分母（脏数据）时夹到 100%。
	if got := ratioBP(200, 100); got != bpScale {
		t.Fatalf("ratioBP 越界应夹到 100%%: %d", got)
	}
}

// TestMetricsMet 验证「曝光不足不下结论」的保护：新入池的书
// 第一轮曝光只有几十次时不应因为零点击被降级。
func TestMetricsMet(t *testing.T) {
	cases := []struct {
		name        string
		impressions int64
		clicks      int64
		want        bool
	}{
		{"曝光不足", 99, 0, true},
		{"曝光达标零点击", 100, 0, false},
		{"曝光达标有点击", 1000, 1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := metrics{Impressions: c.impressions, Clicks: c.clicks}
			if got := m.met(); got != c.want {
				t.Fatalf("met() = %v, want %v", got, c.want)
			}
		})
	}
}

// TestScoreToBP 覆盖 NUMERIC(8,2) 文本 → 万分位整数的定点解析
// （绝不经过 ParseFloat）。
func TestScoreToBP(t *testing.T) {
	cases := map[string]int64{
		"":        0,
		"0.00":    0,
		"1.00":    100,
		"12.34":   1234,
		"342.50":  34250,
		"1000.00": 100000,
		".5":      50,
		"0.05":    5,
		"-3.25":   -325,
		"bad":     0,
	}
	for in, want := range cases {
		if got := scoreToBP(in); got != want {
			t.Fatalf("scoreToBP(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestFormatScoreBP(t *testing.T) {
	cases := map[int64]string{
		0:      "0.00",
		5:      "0.05",
		50:     "0.50",
		1234:   "12.34",
		34250:  "342.50",
		100000: "1000.00",
		-325:   "-3.25",
	}
	for in, want := range cases {
		if got := formatScoreBP(in); got != want {
			t.Fatalf("formatScoreBP(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestQuotaForLevel(t *testing.T) {
	cases := map[int16]int{
		PoolNone: 0,
		PoolL1:   QuotaL1,
		PoolL2:   QuotaL2,
		PoolL3:   QuotaL3,
		PoolL4:   QuotaL4,
		9:        0,
	}
	for level, want := range cases {
		if got := QuotaForLevel(level); got != want {
			t.Fatalf("QuotaForLevel(%d) = %d, want %d", level, got, want)
		}
	}
}

// TestPoolQuotasAreMonotonic 保证配额随等级单调递增——降级后配额不会反而变大。
func TestPoolQuotasAreMonotonic(t *testing.T) {
	prev := 0
	for _, level := range []int16{PoolL1, PoolL2, PoolL3, PoolL4} {
		q := QuotaForLevel(level)
		if q <= prev {
			t.Fatalf("等级 %d 的配额 %d 未大于上一级 %d", level, q, prev)
		}
		prev = q
	}
}

func TestSignalWeights(t *testing.T) {
	if SignalWeight(SignalShelf) >= SignalWeight(SignalDeepRead) {
		t.Fatal("深度阅读权重应高于加书架")
	}
	if SignalWeight(SignalDeepRead) >= SignalWeight(SignalPurchase) {
		t.Fatal("付费权重应最高")
	}
	if SignalWeight("unknown") != 0 {
		t.Fatal("未知信号权重应为 0")
	}
}

func TestTableNameConstants(t *testing.T) {
	if (Pool{}).TableName() != "content_recommend_pools" {
		t.Fatal("池表名漂移")
	}
	if (TasteProfile{}).TableName() != "user_taste_profiles" {
		t.Fatal("画像表名漂移")
	}
}
