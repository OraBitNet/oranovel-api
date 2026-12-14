package paywall

import "context"

// Mode 是作品级收费模式（novel_books.paywall_mode 等列的取值）。
type Mode string

const (
	ModeFreeAll       Mode = "free_all"         // 全本/全剧免费
	ModeFreeNThenPaid Mode = "free_n_then_paid" // 前 N 章/话/集免费，后续按章付费
	ModeFreeNThenVIP  Mode = "free_n_then_vip"  // 前 N 章/话/集免费，后续 VIP 免费或享专属折扣
	ModeBuyout        Mode = "buyout"           // 前 N 章/话/集免费，后续需全本一口价买断
	ModeManual        Mode = "manual"           // 纯手动逐章设置
)

// ValidMode 判断收费模式取值是否合法。
func ValidMode(m Mode) bool {
	switch m {
	case ModeFreeAll, ModeFreeNThenPaid, ModeFreeNThenVIP, ModeBuyout, ModeManual:
		return true
	}
	return false
}

// 章节/单集的访问类型，与 access_type 列取值一致。
const (
	AccessFree = "free"
	AccessVIP  = "vip"
	AccessPaid = "paid"
)

// BasisPointsFull 表示不打折（10000 基点 = 100%）。
const BasisPointsFull int64 = 10000

// 判定规则标识。Rule 是机器可读的「命中哪一级」，UnlockReason 是既有对外字段
// （HTTP 与模板已经依赖这些字符串），两者刻意分开。
const (
	RuleFlashFree        = "L1_flash_free"
	RuleFullBuyout       = "L2_full_buyout"
	RuleEpisodePurchased = "L2_episode"
	RuleOverrideFree     = "L3_override_free"
	RuleOverridePaid     = "L3_override_paid"
	RuleFreeMode         = "L4_free_mode"
	RuleFreeTier         = "L4_free_tier"
	RuleVIPFree          = "L4_vip_free"
	RulePaid             = "L4_paid"
	RuleBuyout           = "L4_buyout"
)

// SeriesPolicy 是作品级（系列级）收费策略。小说、漫画、短剧共用。
type SeriesPolicy struct {
	MediaType        string // "novel" | "comic" | "drama"
	SeriesID         int64
	IsVIPContract    bool
	PaywallMode      Mode
	FreeEpisodeCount int
	// PricePerThousand 是千字价格（书币），只用于批量重算推导单章价。
	PricePerThousand int64
	VIPDiscountBP    int64 // 10000=无折扣原价, 8000=8折, 0=VIP完全免费
	BuyoutPriceCoins int64 // 全本一口价买断价格 (0代表不支持)
}

// EpisodeTarget 是单个章节/单集。
type EpisodeTarget struct {
	EpisodeID        int64
	EpisodeNo        int
	AccessType       string // "free" | "vip" | "paid"
	BasePriceCoins   int64
	IsAccessOverride bool // 单章手动特例锁定
}

// UserContext 是读者侧状态。
type UserContext struct {
	UserID            int64
	IsVIP             bool
	HasBoughtEpisode  bool
	HasBoughtFullBook bool
	AutoSubscribeOn   bool
}

// Decision 是一次付费墙判定的结果。
//
// 金额一律 int64 书币最小单位，折扣用基点表示（CLAUDE.md 铁律 1）。
type Decision struct {
	Allowed       bool   `json:"allowed"`
	Rule          string `json:"rule"`          // 命中的判定级别，见 Rule* 常量
	UnlockReason  string `json:"unlock_reason"` // 既有对外语义（free_mode/flash_free/...）
	AccessType    string `json:"access_type"`   // free | vip | paid
	RequirePay    bool   `json:"require_pay"`
	OriginalCoins int64  `json:"original_coins"`
	FinalCoins    int64  `json:"final_coins"`
	DiscountBP    int64  `json:"discount_bp"` // 实际生效折扣基点，10000=无折扣
	// BuyoutPriceCoins 是作品的整本买断价（0 表示不支持买断）。
	BuyoutPriceCoins int64 `json:"buyout_price_coins"`
	CanAutoSubscribe bool  `json:"can_auto_subscribe"`
}

// FlashFreeChecker 判断作品当前是否处于激活的限时免费活动窗口内。
type FlashFreeChecker interface {
	IsInFlashFree(ctx context.Context, mediaType string, seriesID int64) bool
}

// Resolver 是四级优先级付费墙判定器。
type Resolver struct {
	flashChecker FlashFreeChecker
}

// NewResolver 构造判定器。flashChecker 可为 nil（此时 L1 恒不命中）。
func NewResolver(flashChecker FlashFreeChecker) *Resolver {
	return &Resolver{flashChecker: flashChecker}
}

// FlashFree 返回构造时注入的限免判定器（可能为 nil）。
//
// 批量解锁等「绕过 Resolve 直接报价」的路径需要把同一个实例传进去，
// 否则 L1 会被静默忽略。
func (r *Resolver) FlashFree() FlashFreeChecker {
	if r == nil {
		return nil
	}
	return r.flashChecker
}

// allow 构造放行结果。放行的章节一律 AccessType=free、折扣视为不适用（满值）。
func allow(rule, reason string) Decision {
	return Decision{
		Allowed: true, Rule: rule, UnlockReason: reason,
		AccessType: AccessFree, DiscountBP: BasisPointsFull,
	}
}

// Resolve 按四级优先级判定（高 → 低）：
//
//	L1  限时免费活动覆盖（只读判定，不改数据库原字段）
//	L2  已购凭证（全本买断优先于单章）
//	L3  单章/单集手动特例（is_access_override，或作品处于 manual 模式）
//	L4  作品级收费模式推导（含 VIP 折扣）
//
// 注意：未签约与 free_all 属于 L4，**不能**在 L1 之前短路——运营的限免活动
// 可以覆盖任何作品，且 L2 的已购凭证优先于作品策略。
func (r *Resolver) Resolve(ctx context.Context, series SeriesPolicy, ep EpisodeTarget, user UserContext) Decision {
	// L1. 平台限时免费活动（最高优先级）。
	if r != nil && r.flashChecker != nil && r.flashChecker.IsInFlashFree(ctx, series.MediaType, series.SeriesID) {
		return allow(RuleFlashFree, "flash_free")
	}

	// L2. 已购凭证：全本买断优先于单章购买。
	if user.HasBoughtFullBook {
		return allow(RuleFullBuyout, "full_buyout")
	}
	if user.HasBoughtEpisode {
		return allow(RuleEpisodePurchased, "already_purchased")
	}

	var (
		access   = AccessPaid
		base     int64
		override bool
	)
	// L3. 单章手动特例（或作品整体为 manual 模式，此时章节自身设置即策略）。
	if ep.IsAccessOverride || series.PaywallMode == ModeManual {
		override = true
		access = normalizeAccess(ep.AccessType)
		base = ep.BasePriceCoins
		if access == AccessFree || base <= 0 {
			return allow(RuleOverrideFree, "override_free")
		}
	} else if !series.IsVIPContract || series.PaywallMode == ModeFreeAll {
		// L4a. 未签约或全本免费：所有章节强制免费。
		return allow(RuleFreeMode, "free_mode")
	} else if ep.EpisodeNo <= series.FreeEpisodeCount {
		// L4b. 前 N 章免费区间（边界：chapter_no == N 仍免费）。
		return allow(RuleFreeTier, "free_tier")
	} else if series.PaywallMode == ModeBuyout && series.BuyoutPriceCoins > 0 {
		// L4c. 全本买断：按整本价收费，不参与单章定价，也不支持自动订阅。
		price := series.BuyoutPriceCoins
		return Decision{
			Allowed: false, Rule: RuleBuyout, UnlockReason: "buyout", AccessType: AccessPaid,
			RequirePay: true, OriginalCoins: price, FinalCoins: price,
			DiscountBP: BasisPointsFull, BuyoutPriceCoins: price,
		}
	} else {
		// L4d. 第 N+1 章起自动入 V，按章节自身定价推导。
		base = ep.BasePriceCoins
		if series.PaywallMode == ModeFreeNThenVIP {
			access = AccessVIP
		}
		if base <= 0 {
			// 未配置价格不拦人。
			return allow(RuleFreeTier, "free_tier")
		}
	}

	// VIP 折算（只作用于需要付费的章节）。
	final := base
	bp := BasisPointsFull
	if user.IsVIP {
		switch {
		case series.VIPDiscountBP == 0:
			// vip_discount_bp == 0 表示 VIP 完全免费。
			return allow(RuleVIPFree, "vip_free")
		case series.VIPDiscountBP > 0 && series.VIPDiscountBP < BasisPointsFull:
			final = ApplyBasisPoints(base, series.VIPDiscountBP)
			if final < 1 {
				final = 1
			}
			bp = series.VIPDiscountBP
		}
	}

	rule := RulePaid
	if override {
		rule = RuleOverridePaid
	}
	return Decision{
		Allowed:          false,
		Rule:             rule,
		UnlockReason:     "paid",
		AccessType:       access,
		RequirePay:       true,
		OriginalCoins:    base,
		FinalCoins:       final,
		DiscountBP:       bp,
		BuyoutPriceCoins: series.BuyoutPriceCoins,
		CanAutoSubscribe: user.UserID > 0 && user.AutoSubscribeOn && final > 0,
	}
}

// DecideBuyout 判定「整本买断」这一动作本身（不属于单章消费路径）。
//
// 已买断直接放行；未配置买断价时返回 buyout_unavailable；否则给出买断价。
// 买断价不参与 VIP 单章折扣——VIP 的权益是单章折扣/免费，不是整本折上折。
func (r *Resolver) DecideBuyout(ctx context.Context, series SeriesPolicy, user UserContext) Decision {
	if r != nil && r.flashChecker != nil && r.flashChecker.IsInFlashFree(ctx, series.MediaType, series.SeriesID) {
		return allow(RuleFlashFree, "flash_free")
	}
	if user.HasBoughtFullBook {
		return allow(RuleFullBuyout, "full_buyout")
	}
	price := series.BuyoutPriceCoins
	if price <= 0 {
		return Decision{
			Allowed: false, Rule: RuleBuyout, UnlockReason: "buyout_unavailable",
			AccessType: AccessPaid, DiscountBP: BasisPointsFull,
		}
	}
	return Decision{
		Allowed: false, Rule: RuleBuyout, UnlockReason: "buyout", AccessType: AccessPaid,
		RequirePay: true, OriginalCoins: price, FinalCoins: price,
		DiscountBP: BasisPointsFull, BuyoutPriceCoins: price,
	}
}

// normalizeAccess 把章节的 access_type 收敛到三值白名单，非法值按 paid 处理。
func normalizeAccess(v string) string {
	switch v {
	case AccessFree, AccessVIP, AccessPaid:
		return v
	}
	return AccessPaid
}

// ApplyBasisPoints 按基点折算金额：amount * bp / 10000，整数向下取整。
//
// 与规格公式 finalPrice = (basePrice * vip_discount_bp) / 10000 完全一致；
// 全程 int64，绝不引入浮点（CLAUDE.md 铁律 1）。
func ApplyBasisPoints(amount, bp int64) int64 {
	if amount <= 0 || bp <= 0 {
		return 0
	}
	if bp >= BasisPointsFull {
		return amount
	}
	return amount * bp / BasisPointsFull
}
