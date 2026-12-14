package leaderboard

import (
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// 与 internal/novel/rating.go 的算法对齐：同一组输入必须给出同一结果。
// 两边各有一份实现（模块边界不允许 leaderboard import module），
// 这个测试就是两份实现之间的「口径合同」。
func TestBayesianRatingMatchesNovelModule(t *testing.T) {
	cases := []struct{ sumW, sumWR int64 }{
		{0, 0},
		{100, 500},       // 1 条普通 5 星
		{300, 900},       // 1 条全订 3 星
		{1000, 4000},     // 10 条普通 4 星
		{100, 100},       // 1 条普通 1 星
		{300000, 900000}, // 1000 条全订 3 星
		{1, 5},           // 极小权重
		{-1, -1},         // 脏数据按 0 处理
	}
	for _, c := range cases {
		got := BayesianRating(c.sumW, c.sumWR)
		want := novel.BayesianRating(c.sumW, c.sumWR)
		if got != want {
			t.Fatalf("BayesianRating(%d,%d) = %d, novel 实现 = %d", c.sumW, c.sumWR, got, want)
		}
	}
}

func TestBayesianRatingDefaults(t *testing.T) {
	// 零评价必须是 8.00 分（新书不该被埋到榜尾）。
	if got := BayesianRating(0, 0); got != 800 {
		t.Fatalf("零评价 = %d, want 800", got)
	}
	if got := FormatRating(800); got != "8.00" {
		t.Fatalf("格式化 = %s", got)
	}
	// 满分封顶。
	if got := BayesianRating(100000, 500000); got > RatingMaxHundredths {
		t.Fatalf("评分溢出上限: %d", got)
	}
	if got := FormatRating(1000); got != "10.00" {
		t.Fatalf("格式化 = %s", got)
	}
	if got := FormatRating(5); got != "0.05" {
		t.Fatalf("补零格式 = %s", got)
	}
}

func TestBayesianWeightConstants(t *testing.T) {
	// 与 novel 包的常量保持一致：全订 3 倍权重、先验 C=10、m=4。
	if WeightFullSubHundredths != novel.ReviewWeightFullSubHundredths ||
		WeightNormalHundredths != novel.ReviewWeightNormalHundredths {
		t.Fatal("权重常量与 novel 模块漂移")
	}
	if RatingMaxHundredths != novel.RatingMaxHundredths {
		t.Fatal("评分上限与 novel 模块漂移")
	}
}
