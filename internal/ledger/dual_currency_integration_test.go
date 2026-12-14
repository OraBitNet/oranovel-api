//go:build integration

package ledger_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// dualFixture 是双轨货币用例的共享夹具。
type dualFixture struct {
	svc *ledger.Service
	db  *gorm.DB
	ctx context.Context
}

func newDualFixture(t *testing.T) *dualFixture {
	t.Helper()
	svc, db := newService(t)
	// 双轨用例需要干净的批次表与账户表；testdb.Start 已经 TRUNCATE 过，
	// 这里再显式清一次，避免与同包其它用例共享容器时互相污染。
	for _, stmt := range []string{
		"TRUNCATE TABLE user_bonus_coin_lots RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE ledger_entries, ledger_transactions, ledger_accounts, financial_flows RESTART IDENTITY CASCADE",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("准备数据失败: %v", err)
		}
	}
	return &dualFixture{svc: svc, db: db, ctx: context.Background()}
}

// creditPaid 给用户充真金书币。
func (f *dualFixture) creditPaid(t *testing.T, userID, amount int64, key string) {
	t.Helper()
	if _, err := f.svc.Post(f.ctx, &ledger.Command{
		OperationKey: key, Reason: "test_credit",
		Entries: []ledger.Entry{{
			UserID: userID, Asset: string(money.AssetCoinsPaid),
			DeltaMinor: amount, EntryType: "credit",
		}},
	}, ledger.Options{}); err != nil {
		t.Fatalf("充值真金失败: %v", err)
	}
}

// grant 发放一批赠币。
func (f *dualFixture) grant(t *testing.T, userID, coins int64, expires time.Time, key string) *ledger.GrantBonusResult {
	t.Helper()
	res, err := f.svc.GrantBonusCoins(f.ctx, &ledger.GrantBonusRequest{
		UserID: userID, SourceOpKey: key, InitialCoins: coins, ExpiresAt: expires,
	}, ledger.Options{})
	if err != nil {
		t.Fatalf("发放赠币失败: %v", err)
	}
	return res
}

// balance 读取某账户余额（不存在时返回 0）。
func (f *dualFixture) balance(t *testing.T, userID int64, asset string) int64 {
	t.Helper()
	var v int64
	if err := f.db.Raw(
		"SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = ? AND asset = ?",
		userID, asset).Scan(&v).Error; err != nil {
		t.Fatalf("读取余额失败: %v", err)
	}
	return v
}

// TestConcurrentDualCurrencyConsume 是阶段 3 的核心验收用例：
// 50 协程并发消费同一账户的赠币与真金币，必须账平且零超扣。
func TestConcurrentDualCurrencyConsume(t *testing.T) {
	const (
		userID   = int64(1)
		authorID = int64(2)
		paidInit = int64(1000) // 真金 10.00 元
		shareBP  = 5000        // 作者分成 50%
		workers  = 50
		amount   = int64(100) // 每次消费 100 书币
	)
	// 两个有效批次共 1200 书币，一个已过期批次 900 书币（不得参与消费）。
	// 可消费总额 = 1000 + 1200 = 2200 → 恰好 22 次成功。
	const bonusA, bonusB, bonusExpired = int64(500), int64(700), int64(900)

	f := newDualFixture(t)
	seedUser(t, f.db, userID)
	seedUser(t, f.db, authorID)
	f.creditPaid(t, userID, paidInit, "test:dual:seed:paid")

	now := time.Now().UTC()
	f.grant(t, userID, bonusA, now.Add(24*time.Hour), "test:dual:lot:a")
	f.grant(t, userID, bonusB, now.Add(72*time.Hour), "test:dual:lot:b")
	f.grant(t, userID, bonusExpired, now.Add(-time.Hour), "test:dual:lot:expired")

	var wg sync.WaitGroup
	var mu sync.Mutex
	var successes int
	var insufficient int
	var otherErrs []error
	results := make([]*ledger.DualConsumeResult, workers)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := f.svc.ConsumeDualCurrency(ctx, &ledger.DualConsumeRequest{
				OperationKey:  fmt.Sprintf("test:dual:consume:%d", idx),
				UserID:        userID,
				AmountMinor:   amount,
				AuthorID:      authorID,
				AuthorShareBP: shareBP,
				Reason:        "chapter_purchase",
				RefType:       "chapter",
				RefKey:        fmt.Sprintf("ch-%d", idx),
			}, ledger.Options{})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if e, ok := ledger.IsError(err); ok && e.Status == 402 {
					insufficient++
					return
				}
				otherErrs = append(otherErrs, err)
				return
			}
			results[idx] = res
			successes++
		}(i)
	}
	wg.Wait()

	if len(otherErrs) > 0 {
		t.Fatalf("出现非余额不足的错误 %d 笔，首个: %v", len(otherErrs), otherErrs[0])
	}
	// 可消费总额 2200 / 100 = 22 次；其余 28 次必须因余额不足失败。
	const wantSuccess = 22
	if successes != wantSuccess {
		t.Fatalf("成功笔数 = %d，期望 %d（总可消费 2200 / 单笔 100）", successes, wantSuccess)
	}
	if insufficient != workers-wantSuccess {
		t.Fatalf("余额不足笔数 = %d，期望 %d", insufficient, workers-wantSuccess)
	}

	// ---- 账平校验 ----
	bonusAcct := f.balance(t, userID, string(money.AssetCoinsBonus))
	paidAcct := f.balance(t, userID, string(money.AssetCoinsPaid))
	// 过期批次在冲正任务运行前仍是 active，仍计入账户余额——这是不变量的一部分：
	// 账户余额 == SUM(active 批次 remaining)，过期任务负责同时清零批次与账户。
	if bonusAcct != bonusExpired {
		t.Errorf("赠币余额 = %d，期望 %d（两个有效批次已耗尽，过期批次待冲正）", bonusAcct, bonusExpired)
	}
	if paidAcct != paidInit-(wantSuccess*amount-bonusA-bonusB) {
		t.Errorf("真金余额 = %d，期望 %d", paidAcct, paidInit-(wantSuccess*amount-bonusA-bonusB))
	}

	// 批次守恒：active 批次余量之和必须等于赠币账户余额。
	var activeSum int64
	if err := f.db.Raw(
		"SELECT COALESCE(SUM(remaining_coins),0) FROM user_bonus_coin_lots WHERE user_id = ? AND status = 'active'",
		userID).Scan(&activeSum).Error; err != nil {
		t.Fatal(err)
	}
	if activeSum != bonusAcct {
		t.Errorf("不变量破裂：active 批次余量 %d != 赠币账户 %d", activeSum, bonusAcct)
	}

	// 过期批次不得被消费。
	var expiredLot ledger.BonusLot
	if err := f.db.Where("source_op_key = ?", "test:dual:lot:expired").Take(&expiredLot).Error; err != nil {
		t.Fatal(err)
	}
	if expiredLot.RemainingCoins != bonusExpired || expiredLot.Status != ledger.LotActive {
		t.Errorf("过期批次被消费了: remaining=%d status=%s", expiredLot.RemainingCoins, expiredLot.Status)
	}

	// 零超扣：没有批次越界，也没有负余额账户。
	var badLots int64
	f.db.Raw(`SELECT COUNT(*) FROM user_bonus_coin_lots
		WHERE remaining_coins < 0 OR remaining_coins > initial_coins`).Scan(&badLots)
	if badLots != 0 {
		t.Errorf("有 %d 个批次余量越界", badLots)
	}
	var negative int64
	f.db.Raw("SELECT COUNT(*) FROM ledger_accounts WHERE balance_minor < 0").Scan(&negative)
	if negative != 0 {
		t.Errorf("出现 %d 个负余额账户", negative)
	}

	// ---- 隔离分账校验 ----
	var bonusDelta, paidDelta int64
	f.db.Raw(`SELECT COALESCE(SUM(-delta_minor),0) FROM ledger_entries
		WHERE user_id = ? AND asset = ? AND delta_minor < 0`,
		userID, string(money.AssetCoinsBonus)).Scan(&bonusDelta)
	f.db.Raw(`SELECT COALESCE(SUM(-delta_minor),0) FROM ledger_entries
		WHERE user_id = ? AND asset = ? AND delta_minor < 0`,
		userID, string(money.AssetCoinsPaid)).Scan(&paidDelta)
	if bonusDelta != bonusA+bonusB {
		t.Errorf("赠币总消耗 = %d，期望 %d", bonusDelta, bonusA+bonusB)
	}
	if paidDelta != wantSuccess*amount-(bonusA+bonusB) {
		t.Errorf("真金总消耗 = %d，期望 %d", paidDelta, wantSuccess*amount-(bonusA+bonusB))
	}

	cashAcct := f.balance(t, authorID, string(money.AssetRoyaltyCash))
	subsidyAcct := f.balance(t, authorID, string(money.AssetSubsidyPool))
	if want := roundBP(paidDelta, shareBP); cashAcct != want {
		t.Errorf("作者现金 = %d，期望 %d（只应来自真金）", cashAcct, want)
	}
	if want := bonusDelta; subsidyAcct != want {
		t.Errorf("作者补贴池 = %d，期望 %d（只应来自赠币）", subsidyAcct, want)
	}

	// 交叉污染：royalty_cash 上不能有赠币来源的分录，反之亦然。
	var polluted int64
	f.db.Raw(`SELECT COUNT(*) FROM ledger_entries
		WHERE (asset = ? AND entry_type = 'bonus_debit')
		   OR (asset = ? AND entry_type = 'coins_debit')`,
		string(money.AssetRoyaltyCash), string(money.AssetSubsidyPool)).Scan(&polluted)
	if polluted != 0 {
		t.Errorf("隔离分账被污染：%d 条", polluted)
	}

	// 每笔成功的消费都必须 bonus+paid == amount。
	for i, r := range results {
		if r == nil {
			continue
		}
		if r.BonusConsumedMinor+r.PaidConsumedMinor != amount {
			t.Errorf("协程 %d 拆分合计 = %d，期望 %d", i, r.BonusConsumedMinor+r.PaidConsumedMinor, amount)
		}
		if r.CashShareMinor != roundBP(r.PaidConsumedMinor, shareBP) {
			t.Errorf("协程 %d 现金分成 = %d，期望 %d", i, r.CashShareMinor, roundBP(r.PaidConsumedMinor, shareBP))
		}
		if r.SubsidyShareMinor != r.BonusConsumedMinor {
			t.Errorf("协程 %d 补贴 = %d，期望 %d", i, r.SubsidyShareMinor, r.BonusConsumedMinor)
		}
	}

	// 对账：账户物化余额必须等于最后一条分录的 balance_after_minor。
	type mismatch struct {
		UserID int64
		Asset  string
	}
	var mismatches []mismatch
	if err := f.db.Raw(`
		SELECT a.user_id, a.asset FROM ledger_accounts a
		JOIN LATERAL (
			SELECT balance_after_minor FROM ledger_entries e
			WHERE e.user_id = a.user_id AND e.asset = a.asset
			ORDER BY e.id DESC LIMIT 1
		) last ON true
		WHERE a.balance_minor <> last.balance_after_minor`).Scan(&mismatches).Error; err != nil {
		t.Fatal(err)
	}
	if len(mismatches) != 0 {
		t.Fatalf("对账差异 %d 条: %#v", len(mismatches), mismatches)
	}
}

func TestDualConsumeIdempotentReplay(t *testing.T) {
	const userID, authorID = int64(1), int64(2)
	f := newDualFixture(t)
	seedUser(t, f.db, userID)
	seedUser(t, f.db, authorID)
	f.creditPaid(t, userID, 1000, "test:replay:paid")
	f.grant(t, userID, 300, time.Now().Add(time.Hour), "test:replay:lot")

	req := &ledger.DualConsumeRequest{
		OperationKey: "test:replay:consume", UserID: userID, AmountMinor: 200,
		AuthorID: authorID, AuthorShareBP: 5000, Reason: "chapter_purchase",
	}
	mutations := 0
	opts := ledger.Options{Mutation: func(context.Context, *gorm.DB, *ledger.Result) error {
		mutations++
		return nil
	}}

	first, err := f.svc.ConsumeDualCurrency(f.ctx, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if first.Replayed {
		t.Fatal("首次消费不应是重放")
	}

	var entriesAfterFirst int64
	f.db.Table("ledger_entries").Count(&entriesAfterFirst)

	second, err := f.svc.ConsumeDualCurrency(f.ctx, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Replayed {
		t.Error("同键同载荷应为重放")
	}
	if second.TransactionID != first.TransactionID {
		t.Error("重放必须返回同一事务")
	}
	if mutations != 1 {
		t.Errorf("Mutation 执行 %d 次，重放不应重复执行业务写入", mutations)
	}
	var entriesAfterSecond int64
	f.db.Table("ledger_entries").Count(&entriesAfterSecond)
	if entriesAfterSecond != entriesAfterFirst {
		t.Errorf("重放新增了分录: %d -> %d", entriesAfterFirst, entriesAfterSecond)
	}
	if second.BonusConsumedMinor != first.BonusConsumedMinor ||
		second.PaidConsumedMinor != first.PaidConsumedMinor {
		t.Errorf("重放拆分与首次不一致: %#v vs %#v", second, first)
	}
}

func TestDualConsumeIdempotencyConflict(t *testing.T) {
	const userID = int64(1)
	f := newDualFixture(t)
	seedUser(t, f.db, userID)
	f.creditPaid(t, userID, 1000, "test:conflict:paid")

	req := &ledger.DualConsumeRequest{
		OperationKey: "test:conflict:consume", UserID: userID, AmountMinor: 100,
		Reason: "chapter_purchase",
	}
	if _, err := f.svc.ConsumeDualCurrency(f.ctx, req, ledger.Options{}); err != nil {
		t.Fatal(err)
	}
	changed := *req
	changed.AmountMinor = 200
	_, err := f.svc.ConsumeDualCurrency(f.ctx, &changed, ledger.Options{})
	e, ok := ledger.IsError(err)
	if !ok || e.Code != ledger.CodeIdempotencyConflict || e.Status != 409 {
		t.Fatalf("期望 409 idempotency_conflict，实际 %#v", err)
	}
}

func TestDualConsumeInsufficientLeavesNoTrace(t *testing.T) {
	const userID = int64(1)
	f := newDualFixture(t)
	seedUser(t, f.db, userID)
	f.creditPaid(t, userID, 100, "test:ins:paid")
	f.grant(t, userID, 50, time.Now().Add(time.Hour), "test:ins:lot")

	_, err := f.svc.ConsumeDualCurrency(f.ctx, &ledger.DualConsumeRequest{
		OperationKey: "test:ins:consume", UserID: userID, AmountMinor: 500,
		Reason: "chapter_purchase",
	}, ledger.Options{})
	e, ok := ledger.IsError(err)
	if !ok || e.Status != 402 {
		t.Fatalf("期望 402，实际 %#v", err)
	}

	// 失败事务必须整体回滚：余额、批次、账本头、分录都不留痕。
	if got := f.balance(t, userID, string(money.AssetCoinsPaid)); got != 100 {
		t.Errorf("真金余额 = %d，期望 100（失败不应扣款）", got)
	}
	if got := f.balance(t, userID, string(money.AssetCoinsBonus)); got != 50 {
		t.Errorf("赠币余额 = %d，期望 50（失败不应扣批次）", got)
	}
	var lot ledger.BonusLot
	f.db.Where("source_op_key = ?", "test:ins:lot").Take(&lot)
	if lot.RemainingCoins != 50 || lot.Version != 1 {
		t.Errorf("批次被失败事务污染: remaining=%d version=%d", lot.RemainingCoins, lot.Version)
	}
	var headers int64
	f.db.Table("ledger_transactions").Count(&headers)
	if headers != 2 { // 两笔 seed 入账
		t.Errorf("账本头 = %d，期望 2（失败不应留头）", headers)
	}
}

func TestDualConsumeWithoutAuthorBurnsCoins(t *testing.T) {
	const userID = int64(1)
	f := newDualFixture(t)
	seedUser(t, f.db, userID)
	f.creditPaid(t, userID, 500, "test:noauthor:paid")

	res, err := f.svc.ConsumeDualCurrency(f.ctx, &ledger.DualConsumeRequest{
		OperationKey: "test:noauthor:consume", UserID: userID, AmountMinor: 200,
		AuthorID: 0, Reason: "instance_renew",
	}, ledger.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 1 || res.PaidConsumedMinor != 200 {
		t.Fatalf("无作者应只产生一条真金扣款分录: %#v", res.Entries)
	}
	if res.CashShareMinor != 0 || res.SubsidyShareMinor != 0 {
		t.Error("无作者不应产生分账")
	}
}

func TestGrantBonusCoinsIdempotent(t *testing.T) {
	const userID = int64(1)
	f := newDualFixture(t)
	seedUser(t, f.db, userID)

	req := &ledger.GrantBonusRequest{
		UserID: userID, SourceOpKey: "test:grant:idem",
		InitialCoins: 400, ExpiresAt: time.Now().Add(time.Hour),
	}
	first, err := f.svc.GrantBonusCoins(f.ctx, req, ledger.Options{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.svc.GrantBonusCoins(f.ctx, req, ledger.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !second.Replayed {
		t.Error("同发放键应为重放")
	}
	if second.LotID != first.LotID {
		t.Errorf("重放批次 id 不一致: %d vs %d", second.LotID, first.LotID)
	}
	var lots, credits int64
	f.db.Table("user_bonus_coin_lots").Count(&lots)
	f.db.Table("ledger_entries").Where("asset = ?", string(money.AssetCoinsBonus)).Count(&credits)
	if lots != 1 || credits != 1 {
		t.Errorf("重复发放产生了重复数据: lots=%d credits=%d", lots, credits)
	}
	if got := f.balance(t, userID, string(money.AssetCoinsBonus)); got != 400 {
		t.Errorf("赠币余额 = %d，期望 400", got)
	}
}

func TestExpireBonusCoinLotsConcurrent(t *testing.T) {
	const userID = int64(1)
	f := newDualFixture(t)
	seedUser(t, f.db, userID)

	past := time.Now().Add(-time.Hour)
	f.grant(t, userID, 300, past, "test:expire:lot:a")
	f.grant(t, userID, 200, past, "test:expire:lot:b")

	// 两个 worker 并发跑同一批过期批次。
	var wg sync.WaitGroup
	stats := make([]ledger.ExpireStats, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			stats[idx], errs[idx] = f.svc.ExpireBonusCoinLots(context.Background(), 100)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d 失败: %v", i, err)
		}
	}
	if total := stats[0].Processed + stats[1].Processed; total != 2 {
		t.Errorf("总处理批次数 = %d，期望 2（每个批次恰好冲正一次）", total)
	}

	var expired int64
	f.db.Raw("SELECT COUNT(*) FROM user_bonus_coin_lots WHERE status = 'expired'").Scan(&expired)
	if expired != 2 {
		t.Errorf("已过期批次 = %d，期望 2", expired)
	}
	var expireEntries int64
	f.db.Table("ledger_entries").Where("entry_type = 'bonus_expire'").Count(&expireEntries)
	if expireEntries != 2 {
		t.Errorf("冲正分录 = %d，期望 2（不得重复）", expireEntries)
	}
	if got := f.balance(t, userID, string(money.AssetCoinsBonus)); got != 0 {
		t.Errorf("过期后赠币余额 = %d，期望 0", got)
	}
	var remaining int64
	f.db.Raw("SELECT COALESCE(SUM(remaining_coins),0) FROM user_bonus_coin_lots").Scan(&remaining)
	if remaining != 0 {
		t.Errorf("过期后批次余量 = %d，期望 0", remaining)
	}
}

func TestMutualPurchaseNoDeadlock(t *testing.T) {
	const rounds = 20
	f := newDualFixture(t)
	for _, id := range []int64{1, 2} {
		seedUser(t, f.db, id)
		f.creditPaid(t, id, 100_000, fmt.Sprintf("test:mutual:paid:%d", id))
		f.grant(t, id, 1000, time.Now().Add(time.Hour), fmt.Sprintf("test:mutual:lot:%d", id))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, rounds*2)
	for _, pair := range [][2]int64{{1, 2}, {2, 1}} {
		buyer, author := pair[0], pair[1]
		for i := 0; i < rounds; i++ {
			wg.Add(1)
			go func(buyer, author int64, i int) {
				defer wg.Done()
				_, err := f.svc.ConsumeDualCurrency(ctx, &ledger.DualConsumeRequest{
					OperationKey:  fmt.Sprintf("test:mutual:%d:%d", buyer, i),
					UserID:        buyer,
					AmountMinor:   50,
					AuthorID:      author,
					AuthorShareBP: 5000,
					Reason:        "chapter_purchase",
				}, ledger.Options{})
				if err != nil {
					errs <- err
				}
			}(buyer, author, i)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("互买出现错误（疑似死锁）: %v", err)
	}

	// 总量守恒，按币种分别算：真金按 50% 分成进 royalty_cash，赠币 100% 进
	// subsidy_pool（dual_currency.go 头部的隔离不变量）。这里给每个用户发了
	// 1000 赠币，扣减优先走赠币，所以「分成 == 消耗/2」这个旧断言不再成立——
	// 它假设了赠币也参与分成，与隔离分账的规则相反。
	for _, id := range []int64{1, 2} {
		var paidConsumed, bonusConsumed int64
		f.db.Raw(`SELECT COALESCE(SUM(-delta_minor),0) FROM ledger_entries
			WHERE user_id = ? AND asset = ? AND delta_minor < 0`,
			id, string(money.AssetCoinsPaid)).Scan(&paidConsumed)
		f.db.Raw(`SELECT COALESCE(SUM(-delta_minor),0) FROM ledger_entries
			WHERE user_id = ? AND asset = ? AND delta_minor < 0`,
			id, string(money.AssetCoinsBonus)).Scan(&bonusConsumed)

		var earned int64
		f.db.Raw(`SELECT COALESCE(SUM(delta_minor),0) FROM ledger_entries
			WHERE user_id = ? AND asset IN (?,?) AND delta_minor > 0`,
			id, string(money.AssetRoyaltyCash), string(money.AssetSubsidyPool)).Scan(&earned)

		want := roundBP(paidConsumed, 5000) + bonusConsumed
		if earned != want {
			t.Errorf("用户 %d 收支不平: 真金消耗 %d、赠币消耗 %d，分成 %d（期望 %d）",
				id, paidConsumed, bonusConsumed, earned, want)
		}
	}
}

// roundBP 与 ledger 内部的分成算法保持一致，供断言使用。
func roundBP(amount int64, bp int) int64 {
	if amount <= 0 || bp <= 0 {
		return 0
	}
	whole := (amount / 10000) * int64(bp)
	rem := (amount % 10000) * int64(bp)
	return whole + (rem+5000)/10000
}
