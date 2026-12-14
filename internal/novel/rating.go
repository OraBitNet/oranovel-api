package novel

import "strconv"

// 加权书评的纯计算部分：贝叶斯评分、阅读门槛、权重。
//
// 铁律 1 要求全系统不出现 float64。评分的「10 分制两位小数」天然是定点数，
// 因此本文件的所有中间值都是整数，单位统一为「百分之一分」。

// 贝叶斯先验：C 条虚拟评价、均分 m（5 分制 4.0，对应 10 分制 8.0），与 v5-plan 的公式一致。
const (
	// bayesPriorCountW 是 C 换算到权重单位后的值（10 条 × 100）。
	bayesPriorCountW = 10 * 100
	// bayesPriorMean 是 m 在 5 分制下的整数部分（4.0）。
	// 先验贡献 = C·m·100 = bayesPriorCountW × bayesPriorMean = 4000。
	bayesPriorMean = 4
	// RatingMaxHundredths 是 10 分制的上限（1000 = 10.00）。
	RatingMaxHundredths = 1000
)

// 评价权重，单位与 w 的百分之一一致：普通 1.00 → 100，全订 3.00 → 300。
const (
	ReviewWeightNormalHundredths  = 100
	ReviewWeightFullSubHundredths = 300
	// 阅读门槛：满 10 章或累计 1800 秒（30 分钟）。
	ReviewMinReadChapters = 10
	ReviewMinReadSeconds  = 1800
)

// ReviewWeight 返回评价权重（百分之一）。全订读者权重 3.0，普通读者 1.0。
func ReviewWeight(isFullSubscriber bool) int64 {
	if isFullSubscriber {
		return ReviewWeightFullSubHundredths
	}
	return ReviewWeightNormalHundredths
}

// ReviewEligible 判断读者是否达到打星门槛：满 10 章或累计阅读 1800 秒。
func ReviewEligible(readChapters, readSeconds int) bool {
	return readChapters >= ReviewMinReadChapters || readSeconds >= ReviewMinReadSeconds
}

// BayesianRating 计算 10 分制贝叶斯评分，返回百分之一分（800 = 8.00）。
//
//	R = ((C·m + Σ w_i·r_i) / (C + Σ w_i)) × 2
//
// 其中 C = 10、m = 4.0（5 分制），r_i 为 1..5 原生星数。
// sumW 传 Σ(w_i×100)，sumWR 传 Σ(w_i×100×r_i)，两者都是整数。
//
// 推导（全程整数）：令 den = 1000 + sumW，num = 4000 + sumWR，
// 则 R(5 分制) = num/den，10 分制再 ×2，换成百分之一分即 200·num/den。
// 四舍五入用整数加法完成：(200·num + den/2) / den。
//
// 无评价时 sumW = sumWR = 0，返回 200·4000/1000 = 800，即默认 8.00 分——
// 这是「新书不该因为零评价而被埋到榜尾」的产品约定。
func BayesianRating(sumW, sumWR int64) int64 {
	if sumW < 0 {
		sumW = 0
	}
	if sumWR < 0 {
		sumWR = 0
	}
	// 量级安全：一亿条全订评价也只有 sumW=3e10、sumWR=1.5e11，
	// num < 1.6e11，200·num < 3.2e13，远在 int64 之内，无需溢出分支。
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

// FormatRatingHundredths 把百分之一分格式化成两位小数字符串（850 → "8.50"）。
//
// 只做整数除法与补零：调 money.FormatDecimal 会把 100 当 1.00 分处理，
// 而这里是 10 分制，单位不同，不能复用。
func FormatRatingHundredths(v int64) string {
	if v < 0 {
		v = 0
	}
	whole := v / 100
	frac := v % 100
	s := strconv.FormatInt(whole, 10) + "."
	if frac < 10 {
		return s + "0" + strconv.FormatInt(frac, 10)
	}
	return s + strconv.FormatInt(frac, 10)
}

// RatingHundredthsFromStars 把 1..5 原生星数转成百分之一分（5 → 1000）。
func RatingHundredthsFromStars(stars int64) int64 {
	if stars < 1 {
		stars = 1
	}
	if stars > 5 {
		stars = 5
	}
	return stars * 200
}
