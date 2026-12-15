package api

import (
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// VipPlans 前台会员套餐列表。
//
// GET /vip/plans
func (d *Deps) VipPlans(c *gin.Context) {
	if d.Membership == nil {
		httpx.OK(c, gin.H{"items": []any{}}, "")
		return
	}
	items, err := d.Membership.Plans(c.Request.Context())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// MyVip 当前用户会员状态。
//
// GET /me/vip
func (d *Deps) MyVip(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	if d.Membership == nil {
		httpx.OK(c, gin.H{"level": 0}, "")
		return
	}
	snap, err := d.Membership.Snapshot(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"level":     d.Membership.Level(c.Request.Context(), uid),
		"snapshot":  snap,
		"is_member": d.Membership.Level(c.Request.Context(), uid) > 0,
	}, "")
}

// PurchaseVip 购买会员套餐。
//
// POST /me/vip/purchase  {plan_id, payment_method, request_key, coupon_code}
func (d *Deps) PurchaseVip(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录后再购买"))
		return
	}
	if d.Membership == nil {
		httpx.Fail(c, httpx.New(503, "membership_unavailable", "会员服务不可用", nil))
		return
	}
	var body struct {
		PlanID        int64  `json:"plan_id"`
		PaymentMethod string `json:"payment_method"`
		RequestKey    string `json:"request_key"`
		CouponCode    string `json:"coupon_code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.PlanID <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	// 幂等键：优先取请求体 request_key，缺失时回退到 Idempotency-Key 头。
	// 前端写请求统一带 Idempotency-Key，这里兜底保证网关/余额两条路径都能去重。
	requestKey := vipRequestKey(body.RequestKey, c.GetHeader("Idempotency-Key"))

	method := strings.TrimSpace(body.PaymentMethod)
	if method == "" {
		method = payment.MethodBalance
	}
	var gw payment.Gateway
	switch method {
	case payment.MethodBalance, payment.MethodPoints:
		// 余额/积分是同步扣款，不经过支付网关。
	case payment.MethodWechat, payment.MethodAlipay, payment.MethodMock:
		var g payment.Gateway
		if d.Gateways != nil {
			g, _ = d.Gateways.Get(method)
		}
		if g == nil || !g.Configured() {
			httpx.Fail(c, httpx.BadRequest("method_unavailable", "当前支付方式不可用"))
			return
		}
		gw = g
	default:
		httpx.Fail(c, httpx.BadRequest("invalid_method", "支付方式无效"))
		return
	}
	res, err := d.Membership.BuyWithCoupon(c.Request.Context(), uid, body.PlanID, method, requestKey, body.CouponCode, gw)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	msg := res.Message
	if msg == "" {
		msg = "会员已开通"
	}
	httpx.OK(c, gin.H{
		"order":       orderView(res.Order),
		"paid":        res.Paid,
		"replayed":    res.Replayed,
		"payment_url": res.PaymentURL,
	}, msg)
}

// vipRequestKey 解析会员购买的幂等键：优先使用请求体中的 request_key，
// 缺失时回退到 Idempotency-Key 请求头；两者都做去空格处理。
func vipRequestKey(bodyKey, headerKey string) string {
	if k := strings.TrimSpace(bodyKey); k != "" {
		return k
	}
	return strings.TrimSpace(headerKey)
}
