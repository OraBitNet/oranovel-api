package novel

import (
	"errors"
	"sort"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/ident"
)

// 催更悬赏：结算决策的纯函数部分。
//
// 为什么把决策与执行分开：结算是「读若干行 → 算一个结论 → 写一笔账」的结构，
// 其中真正容易出错、也最值得回归测试的是中间那一步（达标判定、奖池拆分、
// 逐笔退款的顺序与幂等键）。把它抽成不碰数据库的纯函数后，
// `go test ./internal/novel/...`（无需 Docker）就能覆盖全部判定分支；
// 剩下的执行层只做「照着计划写账本」，出错面小得多。

// 催更参数的业务边界。
const (
	minUrgeTargetWords = 1_000
	maxUrgeTargetWords = 200_000
	minUrgeDeadlineDay = 1
	maxUrgeDeadlineDay = 30
	// maxUrgeCoinsPerContribution 是单笔投入上限，防止误填把整月余额砸进一次悬赏。
	maxUrgeCoinsPerContribution = 100_000
)

// UrgeLimits 是催更悬赏的输入边界，随列表接口一并下发。
//
// 前端表单需要与服务端同一组数字：字段的 min/max、提交前的校验都从这里来，
// 否则用户填了 90 天却被静默截成 30 天，前端还显示成功。
type UrgeLimits struct {
	MinTargetWords int64 `json:"min_target_words"`
	MaxTargetWords int64 `json:"max_target_words"`
	MinDays        int   `json:"min_days"`
	MaxDays        int   `json:"max_days"`
	MaxCoins       int64 `json:"max_coins"`
}

// CurrentUrgeLimits 返回当前生效的催更输入边界。
func CurrentUrgeLimits() UrgeLimits {
	return UrgeLimits{
		MinTargetWords: minUrgeTargetWords,
		MaxTargetWords: maxUrgeTargetWords,
		MinDays:        minUrgeDeadlineDay,
		MaxDays:        maxUrgeDeadlineDay,
		MaxCoins:       maxUrgeCoinsPerContribution,
	}
}

// 催更结算相关的错误。
var (
	// ErrUrgePoolMismatch 表示奖池金额与 held 贡献之和不一致。
	// 出现时绝不能部分退款：保持 settling，等待人工对账。
	ErrUrgePoolMismatch = errors.New("urge_pool_mismatch")
	// ErrUrgeNotDue 表示合约还没到验收时间。
	ErrUrgeNotDue = errors.New("urge_not_due")
)

// UrgeProgress 返回「距基线增长的已发布字数」，不足一律归零。
//
// 作者删章会让 total_words 小于基线，此时进度是 0 而不是负数——
// 否则一个负进度会让「距目标还差多少」的展示变成天文数字。
func UrgeProgress(totalWords, baselineWords int64) int64 {
	if totalWords <= baselineWords {
		return 0
	}
	return totalWords - baselineWords
}

// DecideUrgeSettlement 判定合约是否达标。target<=0 视为无门槛，直接达标。
func DecideUrgeSettlement(totalWords, baselineWords, targetWords int64) string {
	if targetWords <= 0 {
		return StakeFulfilled
	}
	if UrgeProgress(totalWords, baselineWords) >= targetWords {
		return StakeFulfilled
	}
	return StakeRefunded
}

// UrgeRefundPlan 是一笔贡献的退款计划。
type UrgeRefundPlan struct {
	ContributionID int64
	UserID         int64
	Coins          int64
	// OpKey 是逐笔可追溯的审计键（不含金额，便于重放时稳定比对）。
	// 真正的账本幂等键是 stake 级的，这里只用于日志与对账。
	OpKey string
}

// UrgeDecision 是一次结算的完整计划。
type UrgeDecision struct {
	// Status 是结算目标状态：fulfilled 或 refunded。
	Status string
	// PayoutMinor 达标时转给作者的金额。
	PayoutMinor int64
	// Refunds 未达标时的逐笔退款计划，已按 (user_id, contribution_id) 升序。
	Refunds []UrgeRefundPlan
	// SettledCoins 是本次结算覆盖的贡献总额（达标 = 奖池，未达标 = 退款合计）。
	SettledCoins int64
}

// PlanUrgeSettlement 依据合约与贡献生成结算计划。
//
// 输入中的所有金额都是书币最小单位（int64）。函数不碰数据库、不看时钟以外的
// 外部状态，因此可以在表驱动测试里穷举边界。
//
// 不变量：
//   - 未到 deadline_at → 返回 ErrUrgeNotDue（调用方保持 active）；
//   - 状态既不是 active 也不是 settling → ErrUrgeNotDue（已经结算过）。
//     允许 settling 是因为结算流程会先 CAS 成 settling 再调用本函数，
//     把它排除在外会让正常结算与崩溃恢复都永远算不出结论；
//   - held 贡献之和必须等于 total_pool_coins，否则 ErrUrgePoolMismatch；
//   - 退款计划的金额之和必须恰好等于奖池（每一分钱都有去处）。
func PlanUrgeSettlement(stake UrgeStake, now time.Time,
	contribs []UrgeContribution, totalWords int64) (UrgeDecision, error) {
	if stake.Status != StakeActive && stake.Status != StakeSettling {
		return UrgeDecision{}, ErrUrgeNotDue
	}
	if stake.DeadlineAt.After(now) {
		return UrgeDecision{}, ErrUrgeNotDue
	}

	held := make([]UrgeContribution, 0, len(contribs))
	var heldSum int64
	for _, c := range contribs {
		if c.Status != ContributionHeld {
			continue
		}
		if c.Coins <= 0 {
			// 脏数据：负数或零金额的贡献既不能退款也不能计入奖池。
			// 直接视为不一致，交给人工对账而不是悄悄吞掉。
			return UrgeDecision{}, ErrUrgePoolMismatch
		}
		held = append(held, c)
		heldSum += c.Coins
	}
	if heldSum != stake.TotalPool {
		return UrgeDecision{}, ErrUrgePoolMismatch
	}

	status := DecideUrgeSettlement(totalWords, stake.BaselineWords, stake.TargetWords)
	if status == StakeFulfilled {
		return UrgeDecision{Status: StakeFulfilled, PayoutMinor: heldSum, SettledCoins: heldSum}, nil
	}

	// 未达标：按 (user_id, id) 排序，让分录顺序稳定——分录顺序参与账本 payload hash，
	// 顺序抖动会让「同一笔业务」在重放时被误判为载荷冲突。
	sort.Slice(held, func(i, j int) bool {
		if held[i].UserID != held[j].UserID {
			return held[i].UserID < held[j].UserID
		}
		return held[i].ID < held[j].ID
	})
	refunds := make([]UrgeRefundPlan, 0, len(held))
	for _, c := range held {
		refunds = append(refunds, UrgeRefundPlan{
			ContributionID: c.ID,
			UserID:         c.UserID,
			Coins:          c.Coins,
			OpKey:          ident.Deterministic("urge-refund-item", itoa64(stake.ID), itoa64(c.ID)),
		})
	}
	return UrgeDecision{Status: StakeRefunded, Refunds: refunds, SettledCoins: heldSum}, nil
}

// NormalizeUrgeTarget 把目标字数夹到业务区间。
func NormalizeUrgeTarget(v int64) int64 {
	if v < minUrgeTargetWords {
		return minUrgeTargetWords
	}
	if v > maxUrgeTargetWords {
		return maxUrgeTargetWords
	}
	return v
}

// NormalizeUrgeDeadline 把截止天数夹到业务区间后返回截止时间。
func NormalizeUrgeDeadline(now time.Time, days int) time.Time {
	if days < minUrgeDeadlineDay {
		days = minUrgeDeadlineDay
	}
	if days > maxUrgeDeadlineDay {
		days = maxUrgeDeadlineDay
	}
	return now.AddDate(0, 0, days)
}

// NormalizeUrgeCoins 校验单笔投入金额。非法值返回 0 表示「不允许」。
func NormalizeUrgeCoins(v int64) int64 {
	if v <= 0 || v > maxUrgeCoinsPerContribution {
		return 0
	}
	return v
}
