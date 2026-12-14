//go:build integration

package monetization_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/affiliate"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
	"git.orabit.net/orabit/oranovel-api/internal/withdraw"
)

type fx struct {
	db     *gorm.DB
	led    *ledger.Service
	orders *payment.Service
	aff    *affiliate.Service
	comm   *affiliate.Recorder
	wd     *withdraw.Service
	loc    *time.Location
}

func setup(t *testing.T) *fx {
	t.Helper()
	db := testdb.Start(t)
	for _, stmt := range []string{
		"TRUNCATE TABLE withdrawals, commission_adjustments, commission_debts, commissions, affiliate_relations, referral_codes RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE coupon_usages, coupons, payment_attempts, refunds, entitlements, orders RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE user_memberships RESTART IDENTITY CASCADE",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("清理失败: %v", err)
		}
	}
	loc, _ := time.LoadLocation("Asia/Shanghai")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	led := ledger.NewService(db, loc, log)

	for _, id := range []int64{1, 2, 3} {
		u := map[string]any{"id": id, "username": "u" + itoa(id), "email": "u" + itoa(id) + "@x.com"}
		if err := db.Table("users").Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}

	aff := affiliate.NewService(db, log)
	comm := affiliate.NewRecorder(db, led, aff, func(context.Context) affiliate.Settings {
		return affiliate.Settings{Enabled: true, RatioUser: 10, RatioVIP1: 15, RatioVIP2: 20}
	})
	wd := withdraw.NewService(db, led, log, loc, func(context.Context) withdraw.Settings {
		return withdraw.Settings{Enabled: true, MinAmount: 1000, FeeRate: 5, DailyCount: 3, DailyLimit: 100000, ResetTime: "00:00", Timezone: loc}
	})
	orders := payment.NewService(payment.Options{DB: db, Loc: loc, Log: log})
	return &fx{db: db, led: led, orders: orders, aff: aff, comm: comm, wd: wd, loc: loc}
}

func itoa(n int64) string { return money.FormatAssetMust(money.AssetPoints, n) }

func (f *fx) balance(t *testing.T, userID int64, asset money.AssetType) int64 {
	t.Helper()
	var v int64
	f.db.Table("ledger_accounts").Where("user_id = ? AND asset = ?", userID, string(asset)).Select("balance_minor").Scan(&v)
	return v
}

func TestCommissionOnPaidOrder(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	code, err := f.aff.CodeFor(ctx, 1) // 推广人 = 用户1
	if err != nil {
		t.Fatal(err)
	}
	if err := f.aff.BindOnRegister(ctx, 2, code, "1.1.1.1"); err != nil { // 买家 = 用户2
		t.Fatal(err)
	}
	if p, _ := f.aff.PromoterOf(ctx, 2); p != 1 {
		t.Fatalf("推广人 = %d 期望 1", p)
	}

	got, err := f.comm.RecordPaidOrder(ctx, affiliate.OrderLike{
		OrderNumber: "ORD-A", UserID: 2, ProductType: "resource", AmountMinor: 10000, Currency: "CNY",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != 1000 { // 10%
		t.Fatalf("佣金 = %d 期望 1000", got)
	}
	if pool := f.balance(t, 1, money.AssetCommission); pool != 1000 {
		t.Errorf("佣金池 = %d 期望 1000", pool)
	}

	// 幂等重复调用不重复入账。
	if again, _ := f.comm.RecordPaidOrder(ctx, affiliate.OrderLike{
		OrderNumber: "ORD-A", UserID: 2, ProductType: "resource", AmountMinor: 10000, Currency: "CNY",
	}); again != 1000 {
		t.Errorf("重放返回值 = %d", again)
	}
	if pool := f.balance(t, 1, money.AssetCommission); pool != 1000 {
		t.Errorf("重放后佣金池 = %d 期望仍为 1000", pool)
	}
}

func TestPointsOrderPaysNoCommission(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	code, _ := f.aff.CodeFor(ctx, 1)
	f.aff.BindOnRegister(ctx, 2, code, "")
	got, err := f.comm.RecordPaidOrder(ctx, affiliate.OrderLike{
		OrderNumber: "ORD-P", UserID: 2, ProductType: "resource", AmountMinor: 10000, Currency: "points",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Fatalf("积分订单不应计佣，实际 %d", got)
	}
}

func TestRefundClawsBackCommissionAndRecordsDebt(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	code, _ := f.aff.CodeFor(ctx, 1)
	f.aff.BindOnRegister(ctx, 2, code, "")

	f.comm.RecordPaidOrder(ctx, affiliate.OrderLike{OrderNumber: "ORD-R", UserID: 2, ProductType: "resource", AmountMinor: 10000, Currency: "CNY"})
	// 推广人把佣金提走（模拟已结算），使池子不足以扣回。
	if err := f.db.Exec("UPDATE ledger_accounts SET balance_minor = 0 WHERE user_id = 1 AND asset = 'commission'").Error; err != nil {
		t.Fatal(err)
	}

	if err := f.comm.RefundCommission(ctx, "ORD-R"); err != nil {
		t.Fatal(err)
	}
	var status string
	f.db.Table("commissions").Where("order_number = 'ORD-R'").Select("status").Scan(&status)
	if status != "cancelled" {
		t.Errorf("佣金状态 = %s 期望 cancelled", status)
	}
	var debt int64
	f.db.Table("commission_debts").Where("user_id = 1").Select("debt_minor").Scan(&debt)
	if debt != 1000 {
		t.Errorf("欠款 = %d 期望 1000", debt)
	}

	// 新佣金入账时优先抵扣欠款。
	f.comm.RecordPaidOrder(ctx, affiliate.OrderLike{OrderNumber: "ORD-R2", UserID: 2, ProductType: "resource", AmountMinor: 10000, Currency: "CNY"})
	var debt2 int64
	f.db.Table("commission_debts").Where("user_id = 1").Select("debt_minor").Scan(&debt2)
	if debt2 != 0 {
		t.Errorf("抵扣后欠款 = %d 期望 0", debt2)
	}
	if pool := f.balance(t, 1, money.AssetCommission); pool != 0 {
		t.Errorf("新佣金已被欠款抵消，池子 = %d 期望 0", pool)
	}
}

func TestWithdrawalFullFlow(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	// 给用户1充值 500 元。
	if _, err := f.led.Post(ctx, &ledger.Command{
		OperationKey: "seed:w1", Reason: "test_seed",
		Entries: []ledger.Entry{{UserID: 1, Asset: "balance", DeltaMinor: 50000, EntryType: "credit"}},
	}, ledger.Options{}); err != nil {
		t.Fatal(err)
	}

	res, err := f.wd.Create(ctx, withdraw.CreateInput{
		UserID: 1, Source: "balance", GrossMinor: 10000, Method: "alipay",
		Account: map[string]any{"account": "a@b.com"}, OperationKey: "wd-op-1",
	})
	if err != nil {
		t.Fatalf("申请失败: %v", err)
	}
	w := res.Withdrawal
	if w.FeeMinor != 500 || w.NetMinor != 9500 {
		t.Errorf("手续费/净额 = %d/%d 期望 500/9500", w.FeeMinor, w.NetMinor)
	}
	if bal := f.balance(t, 1, money.AssetBalance); bal != 40000 {
		t.Errorf("冻结后余额 = %d 期望 40000", bal)
	}
	// 同来源第二笔在途应被拒。
	if _, err := f.wd.Create(ctx, withdraw.CreateInput{
		UserID: 1, Source: "balance", GrossMinor: 10000, Method: "alipay", Account: map[string]any{},
	}); err == nil {
		t.Fatal("同来源应有在途限制")
	}
	// 幂等重放。
	again, err := f.wd.Create(ctx, withdraw.CreateInput{
		UserID: 1, Source: "balance", GrossMinor: 10000, Method: "alipay",
		Account: map[string]any{"account": "a@b.com"}, OperationKey: "wd-op-1",
	})
	if err != nil || !again.Replayed {
		t.Fatalf("应幂等重放: err=%v replayed=%v", err, again.Replayed)
	}

	// processing → completed。
	if _, err := f.wd.ChangeStatus(ctx, w.ID, withdraw.StatusProcessing, "处理中", "op-proc"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.wd.ChangeStatus(ctx, w.ID, withdraw.StatusCompleted, "已打款", "op-done"); err != nil {
		t.Fatal(err)
	}
	if bal := f.balance(t, 1, money.AssetBalance); bal != 40000 {
		t.Errorf("完成后余额 = %d 期望仍 40000", bal)
	}
}

func TestWithdrawalRejectRefunds(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.led.Post(ctx, &ledger.Command{
		OperationKey: "seed:w2", Reason: "test_seed",
		Entries: []ledger.Entry{{UserID: 1, Asset: "balance", DeltaMinor: 50000, EntryType: "credit"}},
	}, ledger.Options{})
	res, err := f.wd.Create(ctx, withdraw.CreateInput{UserID: 1, Source: "balance", GrossMinor: 10000, Method: "alipay"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.wd.ChangeStatus(ctx, res.Withdrawal.ID, withdraw.StatusRejected, "信息有误", "op-rej"); err != nil {
		t.Fatal(err)
	}
	if bal := f.balance(t, 1, money.AssetBalance); bal != 50000 {
		t.Errorf("驳回后余额 = %d 期望 50000（全额退回）", bal)
	}
	// 状态幂等。
	if _, err := f.wd.ChangeStatus(ctx, res.Withdrawal.ID, withdraw.StatusRejected, "信息有误", "op-rej"); err != nil {
		t.Errorf("同载荷重复应幂等: %v", err)
	}
}

func TestWithdrawalLimits(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.led.Post(ctx, &ledger.Command{
		OperationKey: "seed:w3", Reason: "test_seed",
		Entries: []ledger.Entry{{UserID: 1, Asset: "balance", DeltaMinor: 50000, EntryType: "credit"}},
	}, ledger.Options{})
	// 低于最低金额（设置 1000 = 10 元）。
	if _, err := f.wd.Create(ctx, withdraw.CreateInput{UserID: 1, GrossMinor: 500}); err == nil {
		t.Fatal("低于最低金额应拒绝")
	}
	// 余额不足 → 402。
	_, err := f.wd.Create(ctx, withdraw.CreateInput{UserID: 1, GrossMinor: 90000})
	if err == nil {
		t.Fatal("余额不足应失败")
	}
	if le, ok := ledger.IsError(err); !ok || le.Status != 402 {
		t.Fatalf("期望 402，实际 %#v", err)
	}
}

var _ = httpx.BadRequest
