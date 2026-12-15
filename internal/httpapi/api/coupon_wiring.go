package api

import "git.orabit.net/orabit/oranovel-api/internal/coupon"

// wireCoupons 装配优惠券服务并挂到订单服务上。
//
// 只在 DB 与订单服务都存在时装配：订单服务缺失时优惠券无处挂载，
// 相关 handler 会因 d.Coupons == nil 返回 503。
func (d *Deps) wireCoupons() {
	if d.DB == nil || d.Orders == nil {
		return
	}
	d.Coupons = coupon.NewService(d.DB, d.Log)
	d.Orders.SetDiscountProvider(d.Coupons)
}
