package novel

import (
	"errors"
	"testing"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ident"
)

// 催更悬赏结算的判定与退款计划。这些用例不碰数据库：
// 结算是「读行 → 算结论 → 写账」中最容易出错的一步，必须能独立回归。

func TestUrgeProgress(t *testing.T) {
	cases := []struct {
		name                  string
		total, baseline, want int64
	}{
		{"正常增长", 12000, 10000, 2000},
		{"持平", 10000, 10000, 0},
		{"删章倒退归零", 9000, 10000, 0},
		{"零基线", 1500, 0, 1500},
	}
	for _, c := range cases {
		if got := UrgeProgress(c.total, c.baseline); got != c.want {
			t.Errorf("%s: UrgeProgress(%d,%d)=%d，期望 %d", c.name, c.total, c.baseline, got, c.want)
		}
	}
}

func TestDecideUrgeSettlement(t *testing.T) {
	cases := []struct {
		name                    string
		total, baseline, target int64
		want                    string
	}{
		{"刚好达标", 12000, 10000, 2000, StakeFulfilled},
		{"超出达标", 15000, 10000, 2000, StakeFulfilled},
		{"差一个字", 11999, 10000, 2000, StakeRefunded},
		{"删章倒退未达标", 9000, 10000, 2000, StakeRefunded},
		{"零目标视为达标", 10000, 10000, 0, StakeFulfilled},
		{"负目标视为达标", 10000, 10000, -5, StakeFulfilled},
		{"基线为零", 2000, 0, 2000, StakeFulfilled},
	}
	for _, c := range cases {
		if got := DecideUrgeSettlement(c.total, c.baseline, c.target); got != c.want {
			t.Errorf("%s: DecideUrgeSettlement(%d,%d,%d)=%s，期望 %s",
				c.name, c.total, c.baseline, c.target, got, c.want)
		}
	}
}

// urgeStake 构造一个已到期的 active 合约。
func urgeStake(pool int64) UrgeStake {
	return UrgeStake{
		ID: 7, BookID: 3, TargetWords: 2000, BaselineWords: 10000,
		TotalPool: pool, DeadlineAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Status: StakeActive,
	}
}

var urgeNow = time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)

func contribs(amounts ...int64) []UrgeContribution {
	out := make([]UrgeContribution, 0, len(amounts))
	for i, v := range amounts {
		out = append(out, UrgeContribution{
			ID: int64(i + 1), StakeID: 7, UserID: int64(100 + i),
			Coins: v, Status: ContributionHeld,
		})
	}
	return out
}

func TestPlanUrgeSettlementFulfilled(t *testing.T) {
	// 基线 10000、当前 12000、目标 2000 → 达标，奖池全额进作者稿费。
	decision, err := PlanUrgeSettlement(urgeStake(400), urgeNow, contribs(100, 250, 50), 12000)
	if err != nil {
		t.Fatalf("PlanUrgeSettlement: %v", err)
	}
	if decision.Status != StakeFulfilled {
		t.Fatalf("状态 = %s，期望 fulfilled", decision.Status)
	}
	if decision.PayoutMinor != 400 {
		t.Fatalf("分账金额 = %d，期望 400", decision.PayoutMinor)
	}
	if decision.SettledCoins != 400 {
		t.Fatalf("结算总额 = %d，期望 400", decision.SettledCoins)
	}
	if len(decision.Refunds) != 0 {
		t.Fatalf("达标不应产生退款，实际 %d 条", len(decision.Refunds))
	}
}

func TestPlanUrgeSettlementEmptyPoolFulfilled(t *testing.T) {
	// 无人参与但已达标：没有任何资金动作，状态仍需推进。
	decision, err := PlanUrgeSettlement(urgeStake(0), urgeNow, nil, 12000)
	if err != nil {
		t.Fatalf("PlanUrgeSettlement: %v", err)
	}
	if decision.Status != StakeFulfilled || decision.PayoutMinor != 0 {
		t.Fatalf("空奖池达标应 0 分账，实际 %+v", decision)
	}
}

func TestPlanUrgeSettlementRefunded(t *testing.T) {
	// 当前 11000、目标 2000 → 未达标，逐笔原路退回。
	decision, err := PlanUrgeSettlement(urgeStake(400), urgeNow, contribs(100, 250, 50), 11000)
	if err != nil {
		t.Fatalf("PlanUrgeSettlement: %v", err)
	}
	if decision.Status != StakeRefunded {
		t.Fatalf("状态 = %s，期望 refunded", decision.Status)
	}
	if decision.PayoutMinor != 0 {
		t.Fatalf("未达标不应分账，实际 %d", decision.PayoutMinor)
	}
	if len(decision.Refunds) != 3 {
		t.Fatalf("应有 3 条退款，实际 %d", len(decision.Refunds))
	}
	var sum int64
	seen := map[string]bool{}
	for i, r := range decision.Refunds {
		sum += r.Coins
		if !ident.ValidOperationKey(r.OpKey) {
			t.Errorf("第 %d 条退款键非法: %q", i, r.OpKey)
		}
		if seen[r.OpKey] {
			t.Errorf("退款键重复: %q", r.OpKey)
		}
		seen[r.OpKey] = true
		// 排序断言：前一条的 (user_id) 不得大于后一条。
		if i > 0 && decision.Refunds[i-1].UserID > r.UserID {
			t.Errorf("退款未按 user_id 升序：%d 在 %d 之前", decision.Refunds[i-1].UserID, r.UserID)
		}
	}
	if sum != 400 {
		t.Fatalf("退款合计 = %d，期望 400（每一分钱都要有去处）", sum)
	}
	if decision.SettledCoins != 400 {
		t.Fatalf("结算总额 = %d，期望 400", decision.SettledCoins)
	}
}

func TestPlanUrgeSettlementOrderStable(t *testing.T) {
	// 同一用户多笔投入也必须稳定排序：分录顺序参与账本 payload hash，
	// 顺序抖动会让重放被误判为载荷冲突。
	stake := urgeStake(300)
	in := []UrgeContribution{
		{ID: 30, StakeID: 7, UserID: 200, Coins: 100, Status: ContributionHeld},
		{ID: 10, StakeID: 7, UserID: 100, Coins: 100, Status: ContributionHeld},
		{ID: 20, StakeID: 7, UserID: 100, Coins: 100, Status: ContributionHeld},
	}
	a, err := PlanUrgeSettlement(stake, urgeNow, in, 10000)
	if err != nil {
		t.Fatalf("PlanUrgeSettlement: %v", err)
	}
	// 打乱输入顺序，输出必须一致。
	b, err := PlanUrgeSettlement(stake, urgeNow, []UrgeContribution{in[2], in[0], in[1]}, 10000)
	if err != nil {
		t.Fatalf("PlanUrgeSettlement: %v", err)
	}
	if len(a.Refunds) != len(b.Refunds) {
		t.Fatalf("退款条数不一致")
	}
	for i := range a.Refunds {
		if a.Refunds[i].ContributionID != b.Refunds[i].ContributionID ||
			a.Refunds[i].OpKey != b.Refunds[i].OpKey {
			t.Fatalf("第 %d 条退款顺序不稳定: %+v vs %+v", i, a.Refunds[i], b.Refunds[i])
		}
	}
	wantOrder := []int64{10, 20, 30}
	for i, want := range wantOrder {
		if a.Refunds[i].ContributionID != want {
			t.Fatalf("第 %d 条应为贡献 %d，实际 %d", i, want, a.Refunds[i].ContributionID)
		}
	}
}

func TestPlanUrgeBeforeDeadlineHolds(t *testing.T) {
	notDue := urgeStake(400)
	notDue.DeadlineAt = urgeNow.Add(time.Hour)
	if _, err := PlanUrgeSettlement(notDue, urgeNow, contribs(400), 12000); !errors.Is(err, ErrUrgeNotDue) {
		t.Fatalf("未到期应返回 ErrUrgeNotDue，实际 %v", err)
	}
}

func TestPlanUrgeNotActiveHolds(t *testing.T) {
	for _, status := range []string{StakeFulfilled, StakeRefunded} {
		s := urgeStake(400)
		s.Status = status
		if _, err := PlanUrgeSettlement(s, urgeNow, contribs(400), 12000); !errors.Is(err, ErrUrgeNotDue) {
			t.Fatalf("状态 %s 不应再次结算，实际 %v", status, err)
		}
	}
}

func TestPlanUrgeSettlingIsResumable(t *testing.T) {
	// 结算流程先把合约 CAS 成 settling 再规划；若这里拒绝 settling，
	// 崩溃恢复与正常结算都会永远算不出结论。
	s := urgeStake(400)
	s.Status = StakeSettling
	decision, err := PlanUrgeSettlement(s, urgeNow, contribs(100, 300), 12000)
	if err != nil {
		t.Fatalf("settling 状态应可重新规划，实际 %v", err)
	}
	if decision.Status != StakeFulfilled || decision.PayoutMinor != 400 {
		t.Fatalf("settling 重算结果不符: %+v", decision)
	}
}

func TestPlanUrgePoolMismatchErrors(t *testing.T) {
	// 奖池 400 但 held 贡献只有 300：绝不能按 300 部分退款。
	if _, err := PlanUrgeSettlement(urgeStake(400), urgeNow, contribs(100, 200), 11000); !errors.Is(err, ErrUrgePoolMismatch) {
		t.Fatalf("奖池与贡献不一致应报错，实际 %v", err)
	}
	// 零/负金额的脏贡献同样视为不一致。
	bad := []UrgeContribution{{ID: 1, UserID: 100, Coins: 0, Status: ContributionHeld}}
	if _, err := PlanUrgeSettlement(urgeStake(0), urgeNow, bad, 11000); !errors.Is(err, ErrUrgePoolMismatch) {
		t.Fatalf("零金额贡献应报错，实际 %v", err)
	}
}

func TestPlanUrgeIgnoresSettledContributions(t *testing.T) {
	// 已 setted/refunded 的贡献不再参与；若奖池仍含它们，说明账实不符。
	in := []UrgeContribution{
		{ID: 1, UserID: 100, Coins: 100, Status: ContributionHeld},
		{ID: 2, UserID: 101, Coins: 300, Status: ContributionRefunded},
	}
	decision, err := PlanUrgeSettlement(urgeStake(100), urgeNow, in, 11000)
	if err != nil {
		t.Fatalf("PlanUrgeSettlement: %v", err)
	}
	if len(decision.Refunds) != 1 || decision.Refunds[0].Coins != 100 {
		t.Fatalf("只应退 held 的 100，实际 %+v", decision.Refunds)
	}
}

func TestNormalizeUrgeBounds(t *testing.T) {
	if got := NormalizeUrgeTarget(0); got != minUrgeTargetWords {
		t.Errorf("目标字数下界：%d", got)
	}
	if got := NormalizeUrgeTarget(1 << 30); got != maxUrgeTargetWords {
		t.Errorf("目标字数上界：%d", got)
	}
	if got := NormalizeUrgeTarget(5000); got != 5000 {
		t.Errorf("合法目标被改写：%d", got)
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if got := NormalizeUrgeDeadline(now, 0); !got.Equal(now.AddDate(0, 0, minUrgeDeadlineDay)) {
		t.Errorf("截止天数下界：%v", got)
	}
	if got := NormalizeUrgeDeadline(now, 999); !got.Equal(now.AddDate(0, 0, maxUrgeDeadlineDay)) {
		t.Errorf("截止天数上界：%v", got)
	}

	for _, in := range []int64{0, -1, maxUrgeCoinsPerContribution + 1} {
		if got := NormalizeUrgeCoins(in); got != 0 {
			t.Errorf("非法投入金额 %d 应归零，实际 %d", in, got)
		}
	}
	if got := NormalizeUrgeCoins(500); got != 500 {
		t.Errorf("合法金额被改写：%d", got)
	}
}

// TestValidateUrgeStake 校验越界输入被明确拒绝，而不是静默夹到边界。
func TestValidateUrgeStake(t *testing.T) {
	valid := []struct {
		name   string
		target int64
		days   int
		coins  int64
	}{
		{"下边界", minUrgeTargetWords, minUrgeDeadlineDay, 1},
		{"上边界", maxUrgeTargetWords, maxUrgeDeadlineDay, maxUrgeCoinsPerContribution},
		{"常见值", 20_000, 7, 100},
	}
	for _, c := range valid {
		if err := ValidateUrgeStake(c.target, c.days, c.coins); err != nil {
			t.Errorf("%s：合法入参被拒 %v", c.name, err)
		}
	}

	invalid := []struct {
		name   string
		target int64
		days   int
		coins  int64
		code   string
	}{
		{"目标过小", minUrgeTargetWords - 1, 7, 100, "invalid_target_words"},
		{"目标过大", maxUrgeTargetWords + 1, 7, 100, "invalid_target_words"},
		{"期限为零", 20_000, 0, 100, "invalid_days"},
		{"期限过长", 20_000, maxUrgeDeadlineDay + 1, 100, "invalid_days"},
		{"投入为零", 20_000, 7, 0, "invalid_coins"},
		{"投入过大", 20_000, 7, maxUrgeCoinsPerContribution + 1, "invalid_coins"},
	}
	for _, c := range invalid {
		var apiErr *httpx.APIError
		if err := ValidateUrgeStake(c.target, c.days, c.coins); !errors.As(err, &apiErr) || apiErr.Code != c.code {
			t.Errorf("%s：期望错误码 %s，实际 %v", c.name, c.code, err)
		}
	}
}
