package api

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// RedeemChargeCard 兑换卡密。需登录，按用户限流（在路由层挂 RateLimit）。
//
// POST /user/me/redeem  body: {"card_no","password"}
func (d *Deps) RedeemChargeCard(c *gin.Context) {
	if d.ChargeCards == nil || d.Ledger == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "兑换码服务不可用", nil))
		return
	}
	var body struct {
		CardNo   string `json:"card_no"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	res, err := d.ChargeCards.Redeem(c.Request.Context(), middleware.SessionUserID(c), body.CardNo, body.Password)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	msg := "兑换成功"
	if res.Replayed {
		msg = "该卡密已兑换"
	}
	// 展示文本按资产类型格式化：积分输出整数，书币输出两位小数，VIP 无金额。
	amount := ""
	switch res.Type {
	case "coins":
		amount = money.FormatDecimal(res.AmountMinor)
	case "points":
		amount = money.FormatAssetMust(money.AssetPoints, res.Points)
	}
	httpx.OK(c, gin.H{
		"type": res.Type, "amount_minor": res.AmountMinor, "amount": amount,
		"points": res.Points, "vip_level": res.VIPLevel, "vip_days": res.VIPDays,
		"replayed": res.Replayed,
	}, msg)
}
