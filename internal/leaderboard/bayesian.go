package leaderboard

import "strconv"

// 加权贝叶斯评分的整数实现。
//
// 与 internal/novel/rating.go 同口径（C=10、m=4.0/5、10 分制、百分之一分），
// 但刻意在本包重新实现一份：
//   - leaderboard 是核心包，不得 import 任何 internal/module/*（铁律 5）；
//   - 两个实现的输入完全一致，rating_test.go 用同一组输入断言两边结果相同，
//     口径漂移会在测试里暴露。
const (
	bayesPriorCountW = 10 * 100
	bayesPriorMean   = 4
	// RatingMaxHundredths 是 10 分制上限（1000 = 10.00）。
	RatingMaxHundredths = 1000
)

// 评价权重，单位是百分之一：普通 1.00 → 100，全订 3.00 → 300。
const (
	WeightNormalHundredths  = 100
	WeightFullSubHundredths = 300
)

// BayesianRating 计算 10 分制贝叶斯评分，返回百分之一分（800 = 8.00）。
//
//	R = ((C·m + Σ w_i·r_i) / (C + Σ w_i)) × 2
//
// sumW 传 Σ(w_i×100)，sumWR 传 Σ(w_i×100×r_i)。无评价时返回 800。
func BayesianRating(sumW, sumWR int64) int64 {
	if sumW < 0 {
		sumW = 0
	}
	if sumWR < 0 {
		sumWR = 0
	}
	den := bayesPriorCountW + sumW
	num := bayesPriorCountW*bayesPriorMean + sumWR
	out := (200*num + den/2) / den
	if out < 0 {
		return 0
	}
	if out > RatingMaxHundredths {
		return RatingMaxHundredths
	}
	return out
}

// FormatRating 把百分之一分格式化成两位小数（850 → "8.50"）。
func FormatRating(v int64) string {
	if v < 0 {
		v = 0
	}
	whole := v / 100
	frac := v % 100
	if frac < 10 {
		return strconv.FormatInt(whole, 10) + ".0" + strconv.FormatInt(frac, 10)
	}
	return strconv.FormatInt(whole, 10) + "." + strconv.FormatInt(frac, 10)
}
