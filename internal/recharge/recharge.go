// Package recharge 是 ProductRecharge 的履约与冲正器。
//
// 充值把现实货币换成读者侧的书币：订单置 paid 的同一事务内，
// coins_paid 增加 note.paid_minor；档位带赠送时再发一批 coins_bonus（带有效期）。
//
// 为什么赠币走批次而不是直接加 coins_paid：赠币消费只进作者的 subsidy_pool，
// 永远不成为可提现现金（见 internal/ledger/dual_currency.go 的包注释）。把赠送
// 额直接记成真金书币，等于每次充值活动都在向外流出现金。
//
// balance（余额）不参与充值：它属于创作者与服务商的收益科目，读者侧只有书币。
package recharge

import (
	"context"
	"strconv"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// BonusExpireDays 是充值赠送币的有效期。赠币是活动性资产，过期后由
// jobs/ledger 的批次过期任务按 FIFO 冲正，不长期挂账。
const BonusExpireDays = 365

// Register 把充值履约器挂到订单服务。
func Register(orders *payment.Service, led *ledger.Service) {
	if orders == nil || led == nil {
		return
	}
	orders.RegisterProduct(payment.ProductRecharge,
		func(ctx context.Context, tx *gorm.DB, o *payment.Order) error {
			return Fulfill(ctx, led, tx, o)
		},
		func(ctx context.Context, tx *gorm.DB, o *payment.Order) error {
			return Reverse(ctx, led, tx, o)
		})
}

// Fulfill 在订单事务内把充值入账。
//
// 幂等由账本 operation_key（由订单号派生）保证：网关回调重放时返回已落库结果，
// 不会重复加币。
func Fulfill(ctx context.Context, led *ledger.Service, tx *gorm.DB, o *payment.Order) error {
	if o.ProductType != payment.ProductRecharge {
		return nil
	}
	paid := noteAmount(o.Note, "paid_minor")
	if paid <= 0 {
		// 老订单没有 note：退回订单金额，避免历史数据无法履约。
		paid = o.AmountMinor
	}
	if paid <= 0 {
		return httpx.BadRequest("invalid_recharge_order", "充值订单缺少金额")
	}
	title, _ := o.Note["title"].(string)
	remark := "充值书币"
	if title != "" {
		remark = "充值书币：" + title
	}
	if _, err := led.PostInTx(ctx, tx, &ledger.Command{
		OperationKey: ident.Deterministic("recharge", o.OrderNumber),
		Reason:       "recharge",
		Entries: []ledger.Entry{{
			UserID: o.UserID, Asset: string(money.AssetCoinsPaid), DeltaMinor: paid,
			EntryType: "coins_credit", Remark: remark,
		}},
		RefType: "order", RefKey: o.OrderNumber, ActorUserID: o.UserID,
		Metadata: map[string]any{"order_number": o.OrderNumber, "paid_minor": paid},
	}, ledger.Options{}); err != nil {
		return err
	}

	bonus := noteAmount(o.Note, "bonus_minor")
	if bonus <= 0 {
		return nil
	}
	_, err := led.GrantBonusCoinsInTx(ctx, tx, &ledger.GrantBonusRequest{
		UserID:       o.UserID,
		SourceOpKey:  "recharge:" + o.OrderNumber,
		InitialCoins: bonus,
		ExpiresAt:    time.Now().UTC().AddDate(0, 0, BonusExpireDays),
		Metadata:     map[string]any{"order_number": o.OrderNumber, "kind": "recharge_bonus"},
	}, ledger.Options{})
	return err
}

// Reverse 是退款冲正：扣回真金书币。
//
// 币已经被花掉时账本会因余额不足而拒绝——这是刻意的：已经转化为内容消费的
// 金额不能凭空撤回，退款必须由运营按实际情况处理（或先退回用户的消费）。
// 赠币批次不在这里回收，随有效期自然过期。
func Reverse(ctx context.Context, led *ledger.Service, tx *gorm.DB, o *payment.Order) error {
	if o.ProductType != payment.ProductRecharge {
		return nil
	}
	paid := noteAmount(o.Note, "paid_minor")
	if paid <= 0 {
		paid = o.AmountMinor
	}
	if paid <= 0 {
		return nil
	}
	_, err := led.PostInTx(ctx, tx, &ledger.Command{
		OperationKey: ident.Deterministic("recharge-refund", o.OrderNumber),
		Reason:       "recharge_refund",
		Entries: []ledger.Entry{{
			UserID: o.UserID, Asset: string(money.AssetCoinsPaid), DeltaMinor: -paid,
			EntryType: "coins_debit", Remark: "充值退款：" + o.OrderNumber,
		}},
		RefType: "order", RefKey: o.OrderNumber, ActorUserID: o.UserID,
		Metadata: map[string]any{"order_number": o.OrderNumber},
	}, ledger.Options{})
	return err
}

// noteAmount 读取订单 note 里的金额字段。
//
// note 经 JSONB 往返后数值一律是 float64；这里同时兼容整型，避免测试里
// 直接构造 map 注入 int 时静默归零。金额本身就是整数分，float64 → int64 的
// 转换在 2^53 以内是精确的。
func noteAmount(note map[string]any, key string) int64 {
	switch v := note[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case string:
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil {
			return parsed
		}
		if parsed, err := money.ParseBalance(v); err == nil {
			return parsed
		}
	}
	return 0
}
