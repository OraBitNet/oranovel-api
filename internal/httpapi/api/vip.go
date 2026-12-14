package api

import (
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
// POST /me/vip/purchase  {plan_id, payment_method, request_key}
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
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.PlanID <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if body.PaymentMethod == "" {
		body.PaymentMethod = payment.MethodBalance
	}
	var gw payment.Gateway
	if body.PaymentMethod == payment.MethodMock {
		g, _ := d.Gateways.Get(payment.MethodMock)
		gw = g
	}
	res, err := d.Membership.Buy(c.Request.Context(), uid, body.PlanID, body.PaymentMethod, body.RequestKey, gw)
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
