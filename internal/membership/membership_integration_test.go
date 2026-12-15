//go:build integration

package membership_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/membership"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

type fixture struct {
	db     *gorm.DB
	led    *ledger.Service
	orders *payment.Service
	mem    *membership.Service
	loc    *time.Location
}

func setup(t *testing.T) *fixture {
	t.Helper()
	db := testdb.Start(t)
	for _, stmt := range []string{
		"TRUNCATE TABLE payment_attempts, refunds, orders, entitlements, membership_events, user_memberships, membership_plans RESTART IDENTITY CASCADE",
		"TRUNCATE TABLE users RESTART IDENTITY CASCADE",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("准备数据失败: %v", err)
		}
	}
	loc, _ := time.LoadLocation("Asia/Shanghai")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	led := ledger.NewService(db, loc, log)
	orders := payment.NewService(payment.Options{DB: db, Loc: loc, Log: log})
	mem := membership.NewService(db, led, orders, loc)
	membership.Register(orders)
	return &fixture{db: db, led: led, orders: orders, mem: mem, loc: loc}
}

func (f *fixture) seedWallet(t *testing.T, userID int64, amount int64) {
	t.Helper()
	_, err := f.led.Post(context.Background(), &ledger.Command{
		OperationKey: money.NewNumber(time.Now(), f.loc),
		Reason:       "test_seed",
		Entries:      []ledger.Entry{{UserID: userID, Asset: string(money.AssetBalance), DeltaMinor: amount, EntryType: "credit"}},
	}, ledger.Options{})
	if err != nil {
		t.Fatalf("充值失败: %v", err)
	}
}

func (f *fixture) needUser(t *testing.T, id int64) {
	t.Helper()
	if err := f.db.Exec(`INSERT INTO users (id, username, email, password_hash, display_name, status)
		VALUES (?, ?, ?, 'x', ?, 'active')`, id, "u"+itoa(id), "u"+itoa(id)+"@x.com", "U"+itoa(id)).Error; err != nil {
		t.Fatalf("建用户失败: %v", err)
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func TestBuyPlanGrantsMembership(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.needUser(t, 1)
	f.seedWallet(t, 1, 10000)

	plan, err := f.mem.CreatePlan(ctx, membership.PlanInput{
		Level: 1, Name: "月卡", PriceMinor: 1990, DurationDays: 30, Status: "active",
	})
	if err != nil {
		t.Fatalf("建套餐失败: %v", err)
	}
	res, err := f.mem.Buy(ctx, 1, plan.ID, payment.MethodBalance, "req-1", nil)
	if err != nil {
		t.Fatalf("购买失败: %v", err)
	}
	if !res.Paid || res.Order.Status != payment.StatusPaid {
		t.Fatalf("订单未支付: %+v", res)
	}
	if level := f.mem.Level(ctx, 1); level != 1 {
		t.Fatalf("会员等级应为 1，实际 %d", level)
	}
	snap, err := f.mem.Snapshot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if snap.ExpiresAt == nil || time.Since(*snap.ExpiresAt) > 0 {
		t.Fatalf("到期时间应大于当前时间: %+v", snap.ExpiresAt)
	}
	// 余额扣减正确。
	var bal int64
	f.db.Raw("SELECT balance_minor FROM ledger_accounts WHERE user_id = 1 AND asset = 'balance'").Scan(&bal)
	if bal != 10000-1990 {
		t.Fatalf("余额错误: %d", bal)
	}
	// 会员事件已留痕。
	var events int64
	f.db.Model(&struct{}{}).Table("membership_events").Where("user_id = 1").Count(&events)
	if events == 0 {
		t.Fatalf("应写入 membership_events")
	}
}

func TestBuyPlanIdempotent(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.needUser(t, 1)
	f.seedWallet(t, 1, 10000)
	plan, _ := f.mem.CreatePlan(ctx, membership.PlanInput{Level: 1, Name: "月卡", PriceMinor: 1000, DurationDays: 30})

	res1, err := f.mem.Buy(ctx, 1, plan.ID, payment.MethodBalance, "same-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := f.mem.Buy(ctx, 1, plan.ID, payment.MethodBalance, "same-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Replayed || res1.Order.OrderNumber != res2.Order.OrderNumber {
		t.Fatalf("重复请求应返回原订单: %+v %+v", res1.Order.OrderNumber, res2.Order.OrderNumber)
	}
	var bal int64
	f.db.Raw("SELECT balance_minor FROM ledger_accounts WHERE user_id = 1 AND asset = 'balance'").Scan(&bal)
	if bal != 9000 {
		t.Fatalf("重复购买不应重复扣款，余额 %d", bal)
	}
	// 会员到期时间只应延长一次。
	snap, _ := f.mem.Snapshot(ctx, 1)
	if snap.ExpiresAt == nil {
		t.Fatal("会员应有到期时间")
	}
	days := int(time.Until(*snap.ExpiresAt).Hours()/24 + 0.5)
	if days < 29 || days > 31 {
		t.Fatalf("会员时长应约为 30 天，实际 %d", days)
	}
}

func TestRenewExtendsFromExpiry(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.needUser(t, 1)
	f.seedWallet(t, 1, 100000)
	plan, _ := f.mem.CreatePlan(ctx, membership.PlanInput{Level: 1, Name: "月卡", PriceMinor: 1000, DurationDays: 30})

	if _, err := f.mem.Buy(ctx, 1, plan.ID, payment.MethodBalance, "k1", nil); err != nil {
		t.Fatal(err)
	}
	snap1, _ := f.mem.Snapshot(ctx, 1)
	if _, err := f.mem.Buy(ctx, 1, plan.ID, payment.MethodBalance, "k2", nil); err != nil {
		t.Fatal(err)
	}
	snap2, _ := f.mem.Snapshot(ctx, 1)
	diff := snap2.ExpiresAt.Sub(*snap1.ExpiresAt)
	if diff < 29*24*time.Hour || diff > 31*24*time.Hour {
		t.Fatalf("续费应在原到期时间基础上顺延 30 天，实际 %v", diff)
	}
}

func TestRefundRevokesMembership(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.needUser(t, 1)
	f.seedWallet(t, 1, 10000)
	plan, _ := f.mem.CreatePlan(ctx, membership.PlanInput{Level: 1, Name: "月卡", PriceMinor: 1000, DurationDays: 30})

	res, err := f.mem.Buy(ctx, 1, plan.ID, payment.MethodBalance, "k1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.mem.Level(ctx, 1) != 1 {
		t.Fatal("购买后应为会员")
	}
	if _, err := f.orders.Refund(ctx, res.Order.OrderNumber, 99, "test refund", ""); err != nil {
		t.Fatalf("退款失败: %v", err)
	}
	if level := f.mem.Level(ctx, 1); level != 0 {
		t.Fatalf("退款后应失去会员，实际等级 %d", level)
	}
}

func TestPlanValidation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	cases := []struct {
		name string
		in   membership.PlanInput
	}{
		{"档位非法", membership.PlanInput{Level: 3, Name: "x", PriceMinor: 100, DurationDays: 30}},
		{"缺名称", membership.PlanInput{Level: 1, Name: "", PriceMinor: 100, DurationDays: 30}},
		{"负价格", membership.PlanInput{Level: 1, Name: "x", PriceMinor: -1, DurationDays: 30}},
		{"非永久需天数", membership.PlanInput{Level: 1, Name: "x", PriceMinor: 100, DurationDays: 0}},
	}
	for _, c := range cases {
		if _, err := f.mem.CreatePlan(ctx, c.in); err == nil {
			t.Fatalf("%s：应校验失败", c.name)
		}
	}
}

func TestHigherLevelKeepsBase(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.needUser(t, 1)
	f.seedWallet(t, 1, 100000)
	p1, _ := f.mem.CreatePlan(ctx, membership.PlanInput{Level: 1, Name: "一级", PriceMinor: 1000, DurationDays: 30})
	p2, _ := f.mem.CreatePlan(ctx, membership.PlanInput{Level: 2, Name: "二级", PriceMinor: 5000, DurationDays: 365})

	if _, err := f.mem.Buy(ctx, 1, p1.ID, payment.MethodBalance, "a", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mem.Buy(ctx, 1, p2.ID, payment.MethodBalance, "b", nil); err != nil {
		t.Fatal(err)
	}
	if lv := f.mem.Level(ctx, 1); lv != 2 {
		t.Fatalf("应升级到二级，实际 %d", lv)
	}
	snap, _ := f.mem.Snapshot(ctx, 1)
	if snap.BaseLevel != 1 || snap.BaseExpiresAt == nil {
		t.Fatalf("升级时一级会员应冻结为 base: %+v", snap)
	}
}

// TestBuyWithCouponRejectsWallet 校验余额/积分支付携带券码时被拒绝。
//
// 优惠券仅支持在线支付：余额扣款走本地账本，无法与券的金额优惠叠加，
// 因此在扣款前就应返回 400 coupon_not_for_wallet。
func TestBuyWithCouponRejectsWallet(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.needUser(t, 1)
	f.seedWallet(t, 1, 10000)
	plan, err := f.mem.CreatePlan(ctx, membership.PlanInput{Level: 1, Name: "月卡", PriceMinor: 1000, DurationDays: 30})
	if err != nil {
		t.Fatalf("建套餐失败: %v", err)
	}

	for _, method := range []string{payment.MethodBalance, payment.MethodPoints} {
		if method == payment.MethodPoints {
			// 积分账户也预存足够余额，确保失败源于券码而不是余额不足。
			_, _ = f.led.Post(ctx, &ledger.Command{
				OperationKey: money.NewNumber(time.Now(), f.loc),
				Reason:       "test_seed_points",
				Entries:      []ledger.Entry{{UserID: 1, Asset: string(money.AssetPoints), DeltaMinor: 10000, EntryType: "credit"}},
			}, ledger.Options{})
		}
		_, err := f.mem.BuyWithCoupon(ctx, 1, plan.ID, method, "wallet-coupon-"+method, "SAVE5", nil)
		if err == nil {
			t.Fatalf("%s 携带券码应失败", method)
		}
		var ae *httpx.APIError
		if !errors.As(err, &ae) || ae.Code != "coupon_not_for_wallet" || ae.Status != 400 {
			t.Fatalf("%s 期望 400 coupon_not_for_wallet，实际 %v", method, err)
		}
	}
	// 会员未被开通，钱包也未扣款。
	if lv := f.mem.Level(ctx, 1); lv != 0 {
		t.Fatalf("用券被拒后不应开通会员，实际等级 %d", lv)
	}
	var bal int64
	f.db.Raw("SELECT balance_minor FROM ledger_accounts WHERE user_id = 1 AND asset = 'balance'").Scan(&bal)
	if bal != 10000 {
		t.Fatalf("用券被拒后余额不应变化，实际 %d", bal)
	}
}
