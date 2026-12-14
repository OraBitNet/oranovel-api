package novel

import "testing"

// 贝叶斯加权评分与书评门槛。
//
// 这些数字是产品对外的「评分」，必须逐位可复现：任何改公式的改动都应该
// 让这里的断言失败，而不是悄悄让全站评分漂移。

func TestBayesianRating(t *testing.T) {
	cases := []struct {
		name        string
		sumW, sumWR int64
		want        int64
	}{
		{"无评价回落到先验 8.00", 0, 0, 800},
		{"一条普通 5 星", 100, 500, 818},
		{"一条全订 5 星", 300, 1500, 846},
		{"一条普通 1 星", 100, 100, 745},
		{"五条普通 5 星", 500, 2500, 867},
		{"十条普通 5 星", 1000, 5000, 900},
		{"十条全订 5 星", 3000, 15000, 950},
		// 半进位：den=1100、num=4150 → 200*4150=830000，+550 → 830550/1100=755.04 → 755
		{"半进位向下", 100, 150, 755},
		{"负数权重按零处理", -100, -100, 800},
	}
	for _, c := range cases {
		if got := BayesianRating(c.sumW, c.sumWR); got != c.want {
			t.Errorf("%s: BayesianRating(%d,%d)=%d，期望 %d",
				c.name, c.sumW, c.sumWR, got, c.want)
		}
	}
}

func TestBayesianRatingClamps(t *testing.T) {
	// 极致好评也不能超过 10.00。
	if got := BayesianRating(1_000_000*100, 1_000_000*100*5); got != RatingMaxHundredths {
		t.Fatalf("上界应夹到 %d，实际 %d", RatingMaxHundredths, got)
	}
	// 权重为 0 但加权和极大（脏数据）同样受上界保护。
	if got := BayesianRating(0, 1<<40); got != RatingMaxHundredths {
		t.Fatalf("脏数据应夹到上界，实际 %d", got)
	}
}

func TestFormatRatingHundredths(t *testing.T) {
	cases := map[int64]string{
		0: "0.00", 5: "0.05", 800: "8.00", 818: "8.18", 846: "8.46", 1000: "10.00",
	}
	for in, want := range cases {
		if got := FormatRatingHundredths(in); got != want {
			t.Errorf("FormatRatingHundredths(%d)=%q，期望 %q", in, got, want)
		}
	}
	if got := FormatRatingHundredths(-5); got != "0.00" {
		t.Errorf("负数应归零，实际 %q", got)
	}
}

func TestReviewEligible(t *testing.T) {
	cases := []struct {
		chapters, seconds int
		want              bool
	}{
		{0, 0, false},
		{9, 1799, false},
		{10, 0, true},
		{0, 1800, true},
		{9, 1800, true},
		{10, 1799, true},
		{11, 0, true},
	}
	for _, c := range cases {
		if got := ReviewEligible(c.chapters, c.seconds); got != c.want {
			t.Errorf("ReviewEligible(%d,%d)=%v，期望 %v", c.chapters, c.seconds, got, c.want)
		}
	}
}

func TestReviewWeight(t *testing.T) {
	if got := ReviewWeight(true); got != 300 {
		t.Errorf("全订权重 = %d，期望 300", got)
	}
	if got := ReviewWeight(false); got != 100 {
		t.Errorf("普通权重 = %d，期望 100", got)
	}
}

func TestRatingHundredthsFromStars(t *testing.T) {
	cases := map[int64]int64{0: 200, 1: 200, 3: 600, 5: 1000, 9: 1000}
	for in, want := range cases {
		if got := RatingHundredthsFromStars(in); got != want {
			t.Errorf("RatingHundredthsFromStars(%d)=%d，期望 %d", in, got, want)
		}
	}
}

func TestFanExpAndTitle(t *testing.T) {
	if got := FanExpForCoins(150); got != 150 {
		t.Errorf("FanExpForCoins(150)=%d", got)
	}
	if got := FanExpForCoins(-10); got != 0 {
		t.Errorf("负数应归零，实际 %d", got)
	}

	cases := []struct {
		points int64
		title  string
		next   int64
		level  int
	}{
		{0, FanTitleApprentice, FanThresholdSteward, 0},
		{999, FanTitleApprentice, FanThresholdSteward, 0},
		{1000, FanTitleSteward, FanThresholdHelmsman, 1},
		{9999, FanTitleSteward, FanThresholdHelmsman, 1},
		{10000, FanTitleHelmsman, FanThresholdOverlord, 2},
		{49999, FanTitleHelmsman, FanThresholdOverlord, 2},
		{50000, FanTitleOverlord, 0, 3},
		{100000, FanTitleOverlord, 0, 3},
	}
	for _, c := range cases {
		title, next := FanTitle(c.points)
		if title != c.title || next != c.next {
			t.Errorf("FanTitle(%d)=(%q,%d)，期望 (%q,%d)", c.points, title, next, c.title, c.next)
		}
		if lv := FanLevel(c.points); lv != c.level {
			t.Errorf("FanLevel(%d)=%d，期望 %d", c.points, lv, c.level)
		}
	}
}
