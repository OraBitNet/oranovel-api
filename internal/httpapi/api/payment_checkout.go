package api

import (
	"encoding/base64"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	qrcode "github.com/skip2/go-qrcode"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// 微信 Native 扫码收银台的数据接口。
//
// 收银台页面由前端渲染，服务端只提供二维码图片（data URI）与轮询地址；
// 不再输出任何 HTML，因而也不依赖站内 CSS。

// WechatCheckout 返回扫码支付所需的数据。
//
// GET /api/v1/user/payment/wechat/checkout?out_trade_no=xxx&code_url=xxx
func (d *Deps) WechatCheckout(c *gin.Context) {
	outTradeNo := c.Query("out_trade_no")
	codeURL := c.Query("code_url")
	if outTradeNo == "" || codeURL == "" {
		httpx.Fail(c, httpx.BadRequest("missing_params", "缺少订单号或支付链接"))
		return
	}
	// 只允许订单本人查看收银台（避免凭单号窥探他人订单）。
	order, err := d.Orders.GetForUser(c.Request.Context(), outTradeNo, middleware.SessionUserID(c))
	if err != nil {
		httpx.Fail(c, httpx.Forbidden("forbidden", "无权查看该订单"))
		return
	}
	// 二维码以 data URI 内联，前端直接放进 <img>，不需要额外的图片路由。
	png, qerr := qrcode.Encode(codeURL, qrcode.Medium, 280)
	if qerr != nil {
		httpx.Fail(c, httpx.Internal("生成二维码失败"))
		return
	}
	resp := gin.H{
		"out_trade_no": outTradeNo,
		"code_url":     codeURL,
		"qr_png":       "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
		"status_url":   "/api/v1/user/payment/wechat/status?out_trade_no=" + outTradeNo,
		"return_url":   d.returnURL("/me"),
		"expires_at":   "",
		"amount":       "",
	}
	if order != nil {
		resp["amount"] = "¥" + money.FormatDecimal(order.AmountMinor)
		if order.ExpiresAt != nil {
			resp["expires_at"] = order.ExpiresAt.UTC().Format(time.RFC3339)
		}
	}
	c.Header("Cache-Control", "no-store")
	httpx.OK(c, resp, "")
}

// WechatStatus 轮询订单状态，供收银台前端查询。
//
// GET /api/v1/user/payment/wechat/status?out_trade_no=xxx
func (d *Deps) WechatStatus(c *gin.Context) {
	outTradeNo := c.Query("out_trade_no")
	if outTradeNo == "" {
		httpx.Fail(c, httpx.BadRequest("missing_order", "缺少订单号"))
		return
	}
	o, err := d.Orders.GetForUser(c.Request.Context(), outTradeNo, middleware.SessionUserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"status":       o.Status,
		"order_number": o.OrderNumber,
		"paid":         o.Status == "paid",
	}, "")
}

// returnURL 拼出支付成功后的绝对回跳地址。
//
// 必须是绝对 URL：支付宝的 return_url 与微信的跳转都要求带协议，相对路径
// 会被网关原样拒绝（表现为付款后停在网关的错误页）。前端路由固定为 /me，
// 落地后由页面按产品类型再分流。
func (d *Deps) returnURL(path string) string {
	base := ""
	if d.Config != nil {
		if v := firstNonEmptyString(d.Config.FrontendURL, d.Config.SiteURL); v != "" {
			base = strings.TrimRight(v, "/")
		}
	}
	if base == "" {
		return path
	}
	return base + path
}

// firstNonEmptyString 返回第一个非空字符串。
func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
