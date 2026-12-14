package api

import (
	"context"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/affiliate"
	"git.orabit.net/orabit/oranovel-api/internal/identity"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/ticket"
	"git.orabit.net/orabit/oranovel-api/internal/withdraw"
)

// wireMonetization 装配推广、收益、提现，并给订单挂上支付后副作用。
func (d *Deps) wireMonetization(loc *time.Location) {
	if d.DB == nil || d.Orders == nil || d.Ledger == nil {
		return
	}
	d.Affiliate = affiliate.NewService(d.DB, d.Log)
	d.Commissions = affiliate.NewRecorder(d.DB, d.Ledger, d.Affiliate, func(ctx context.Context) affiliate.Settings {
		return d.affiliateSettings(ctx)
	})
	d.Withdrawals = withdraw.NewService(d.DB, d.Ledger, d.Log, loc, func(ctx context.Context) withdraw.Settings {
		return d.withdrawSettings(ctx, loc)
	})

	// 工单、举报、实名认证。
	d.Tickets = ticket.NewService(d.DB, loc)
	d.Reports = moderation.NewService(d.DB)
	d.Identity = identity.NewService(d.DB)

	// 订单退款后：冲正佣金与作者收益（幂等）。
	d.Orders.AppendAfterRefund(func(ctx context.Context, o *payment.Order) error {
		if err := d.Commissions.RefundCommission(ctx, o.OrderNumber); err != nil {
			d.Log.Warn("佣金冲正失败", "order", o.OrderNumber, "err", err)
		}
		return nil
	})

	// 订单支付后：佣金入账 + 作者收益（均幂等，重放也会执行）。
	d.Orders.AppendAfterPaid(func(ctx context.Context, o *payment.Order) error {
		if _, err := d.Commissions.RecordPaidOrder(ctx, affiliate.OrderLike{
			OrderNumber: o.OrderNumber, UserID: o.UserID, ProductType: o.ProductType,
			AmountMinor: o.AmountMinor, Currency: o.Currency, Note: map[string]any(o.Note),
		}); err != nil {
			d.Log.Warn("佣金入账失败", "order", o.OrderNumber, "err", err)
		}
		return nil
	})
}

// affiliateSettings 读取推广设置。
func (d *Deps) affiliateSettings(ctx context.Context) affiliate.Settings {
	st := affiliate.Settings{Enabled: true, RatioUser: 10, RatioVIP1: 15, RatioVIP2: 20}
	if d.Setting == nil {
		return st
	}
	st.Enabled, _ = d.Setting.Get(ctx, "payment", "affiliate", "enabled", true).(bool)
	st.RatioUser = settingInt(d.Setting.Get(ctx, "payment", "affiliate", "ratio_user", int64(10)), 10)
	st.RatioVIP1 = settingInt(d.Setting.Get(ctx, "payment", "affiliate", "ratio_vip1", int64(15)), 15)
	st.RatioVIP2 = settingInt(d.Setting.Get(ctx, "payment", "affiliate", "ratio_vip2", int64(20)), 20)
	st.SelfRebate, _ = d.Setting.Get(ctx, "payment", "affiliate", "self_rebate", false).(bool)
	return st
}

// withdrawSettings 读取提现设置。
func (d *Deps) withdrawSettings(ctx context.Context, loc *time.Location) withdraw.Settings {
	st := withdraw.Settings{
		Enabled: true, MinAmount: 5000, FeeRate: 5, DailyCount: 3, DailyLimit: 50000,
		ResetTime: "00:00", Timezone: loc,
	}
	if d.Setting == nil {
		return st
	}
	st.Enabled, _ = d.Setting.Get(ctx, "payment", "withdrawal", "enabled", true).(bool)
	st.FeeRate = settingInt(d.Setting.Get(ctx, "payment", "withdrawal", "fee_rate", int64(5)), 5)
	st.DailyCount = settingInt(d.Setting.Get(ctx, "payment", "withdrawal", "daily_count", int64(3)), 3)
	if s, ok := d.Setting.Get(ctx, "payment", "withdrawal", "min_amount", "50.00").(string); ok {
		if v, err := parseMoney(s); err == nil {
			st.MinAmount = v
		}
	}
	if s, ok := d.Setting.Get(ctx, "payment", "withdrawal", "daily_limit", "500.00").(string); ok {
		if v, err := parseMoney(s); err == nil {
			st.DailyLimit = v
		}
	}
	if s, ok := d.Setting.Get(ctx, "payment", "withdrawal", "reset_time", "00:00").(string); ok && s != "" {
		st.ResetTime = s
	}
	return st
}
