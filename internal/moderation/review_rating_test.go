package moderation

import "testing"

// bayesianHundredths 是 novel.BayesianRating 的核心包副本（铁律 5 不允许
// moderation 反向 import 模块，因此无法直接做对照测试）。
//
// 这里用**预先算好的固定期望值**锁定口径：与 novel/rating_test.go 里的
// 同一组输入、同一组输出。任何一边改动公式，两个测试会同时失败。
func TestBayesianHundredthsMatchesNovelCaliber(t *testing.T) {
	cases := []struct {
		name        string
		sumW, sumWR int64
		want        int64
	}{
		// 零评价 → 先验 8.00。
		{"无评价", 0, 0, 800},
		// 1 条普通 5 星：den=1100, num=4000+500=4500 → 200*4500/1100 = 818.18 → 818
		{"一条普通 5 星", 100, 500, 818},
		// 1 条全订 3 星：den=1300, num=4000+900=4900 → 200*4900/1300 = 753.8 → 754
		{"一条全订 3 星", 300, 900, 754},
		// 10 条普通 4 星：den=2000, num=4000+4000=8000 → 800
		{"十条普通 4 星", 1000, 4000, 800},
		// 1 条普通 1 星：den=1100, num=4000+100=4100 → 200*4100/1100 = 745.45 → 745
		{"一条普通 1 星", 100, 100, 745},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := bayesianHundredths(c.sumW, c.sumWR); got != c.want {
				t.Fatalf("bayesianHundredths(%d,%d) = %d, want %d",
					c.sumW, c.sumWR, got, c.want)
			}
		})
	}
}

func TestBayesianHundredthsClamps(t *testing.T) {
	// 海量满分：结果不得超过 10.00（1000）。
	if got := bayesianHundredths(1_000_000, 5_000_000); got != 1000 {
		t.Fatalf("满分封顶失败: %d", got)
	}
	// 脏数据按 0 处理，不产生负分。
	if got := bayesianHundredths(-1, -1); got != 800 {
		t.Fatalf("负值应退回先验分: %d", got)
	}
}

func TestFormatHundredths(t *testing.T) {
	cases := map[int64]string{
		800: "8.00", 850: "8.50", 5: "0.05", 1000: "10.00", 0: "0.00",
	}
	for in, want := range cases {
		if got := formatHundredths(in); got != want {
			t.Fatalf("formatHundredths(%d) = %s, want %s", in, got, want)
		}
	}
}
