package api

import "git.orabit.net/orabit/oranovel-api/internal/chargecard"

// wireChargeCards 装配兑换码服务。
//
// DB 与账本都要有：兑换履约要么走账本入账（coins / points），要么授予会员，
// 账本缺失时无法完成入账，因此缺账本就不装配，相关 handler 因 d.ChargeCards == nil
// 返回 503。
func (d *Deps) wireChargeCards() {
	if d.DB == nil || d.Ledger == nil {
		return
	}
	d.ChargeCards = chargecard.NewService(d.DB, d.Ledger)
}
