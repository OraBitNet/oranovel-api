package paywall

import (
	"context"
	"encoding/json"
)

// 批量解锁范围。
const (
	ScopeNext10 = "next10" // 读者当前章之后 10 章
	ScopeNext50 = "next50" // 读者当前章之后 50 章
	ScopeRest   = "rest"   // 剩余全部章节
)

// BatchDiscount 是批量解锁的折扣基点。默认值与 基线迁移的
// novel_books.batch_discount_json 列默认值一致：后 10 章 9 折、后 50 章 85 折、
// 剩余全订 75 折。
type BatchDiscount struct {
	Next10BP int64
	Next50BP int64
	AllBP    int64
}

// DefaultBatchDiscount 是缺省折扣表。
var DefaultBatchDiscount = BatchDiscount{Next10BP: 9000, Next50BP: 8500, AllBP: 7500}

// ParseBatchDiscount 解析 batch_discount_json。
//
// 列形状为 {"10":9000,"50":8500,"all":7500}。任何一个键缺失或取值非法
// （<=0 或 >=10000）都回落到默认值——折扣是营销参数，宁可回到默认，
// 也不能因为脏数据变成 0 折白送。
func ParseBatchDiscount(raw []byte) BatchDiscount {
	out := DefaultBatchDiscount
	if len(raw) == 0 {
		return out
	}
	var m map[string]json.Number
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return out
	}
	read := func(key string, fallback int64) int64 {
		v, ok := m[key]
		if !ok {
			return fallback
		}
		n, err := v.Int64()
		if err != nil || n <= 0 || n >= BasisPointsFull {
			return fallback
		}
		return n
	}
	out.Next10BP = read("10", out.Next10BP)
	out.Next50BP = read("50", out.Next50BP)
	out.AllBP = read("all", out.AllBP)
	return out
}

// BPFor 返回某个范围的折扣基点。
func (d BatchDiscount) BPFor(scope string) int64 {
	switch scope {
	case ScopeNext10:
		return d.Next10BP
	case ScopeNext50:
		return d.Next50BP
	case ScopeRest:
		return d.AllBP
	}
	return BasisPointsFull
}

// ValidScope 判断范围取值是否合法。
func ValidScope(scope string) bool {
	switch scope {
	case ScopeNext10, ScopeNext50, ScopeRest:
		return true
	}
	return false
}

// UnlockQuote 是一次批量解锁的报价。
type UnlockQuote struct {
	Scope         string  `json:"scope"`
	ChapterIDs    []int64 `json:"chapter_ids"`
	OriginalCoins int64   `json:"original_coins"`
	FinalCoins    int64   `json:"final_coins"`
	DiscountBP    int64   `json:"discount_bp"`
}

// Empty 表示没有可解锁的章节（已全部购买或无需付费）。
func (q UnlockQuote) Empty() bool { return len(q.ChapterIDs) == 0 }

// QuoteBatchUnlock 计算批量解锁的章节集合与应付书币。
//
// 语义：
//   - 只考虑 afterNo 之后的章节（读者当前阅读位置之后），避免回补已读过的免费章；
//   - 已购买（purchased）、免费或命中限免/免登录放行的章节不进入报价；
//   - next10 / next50 取前 10 / 50 个「需付费且未购」的章节，rest 取全部；
//   - 折扣作用在合计原价上，整数向下取整（ApplyBasisPoints）；
//   - 有需付章节时最终价至少 1 币。
//
// 章节按 No 升序传入；本函数不改入参。
func QuoteBatchUnlock(ctx context.Context, flash FlashFreeChecker, series SeriesPolicy,
	chapters []ChapterRef, purchased map[int64]bool, afterNo int,
	scope string, disc BatchDiscount, user UserContext) UnlockQuote {
	quote := UnlockQuote{Scope: scope, DiscountBP: BasisPointsFull}
	if !ValidScope(scope) {
		return quote
	}

	limit := -1
	switch scope {
	case ScopeNext10:
		limit = 10
	case ScopeNext50:
		limit = 50
	}

	ids := make([]int64, 0, 16)
	var original int64
	for _, ch := range chapters {
		if len(ids) == limit {
			break
		}
		if ch.No <= afterNo || purchased[ch.ID] {
			continue
		}
		// 逐章走一遍四级判定：免费章、限免章、override 免费章都不进收费集合。
		d := NewResolver(flash).Resolve(ctx, series, EpisodeTarget{
			EpisodeID: ch.ID, EpisodeNo: ch.No, AccessType: ch.AccessType,
			BasePriceCoins: ch.PriceCoins, IsAccessOverride: ch.IsAccessOverride,
		}, user)
		if d.Allowed || d.FinalCoins <= 0 {
			continue
		}
		ids = append(ids, ch.ID)
		original += d.FinalCoins
	}
	if len(ids) == 0 {
		return quote
	}

	bp := disc.BPFor(scope)
	final := ApplyBasisPoints(original, bp)
	if final < 1 {
		final = 1
	}
	quote.ChapterIDs = ids
	quote.OriginalCoins = original
	quote.FinalCoins = final
	quote.DiscountBP = bp
	return quote
}
