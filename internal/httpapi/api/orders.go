package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// MyOrders 当前用户订单列表。
func (d *Deps) MyOrders(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	page, size := httpx.Paginate(c)
	items, total, err := d.Orders.List(c.Request.Context(), payment.ListFilter{
		UserID: uid, Status: c.Query("status"), Page: page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(orderViews(items), total, page, size), "")
}

// MyOrder 单个订单（校验归属）。
func (d *Deps) MyOrder(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	o, err := d.Orders.GetForUser(c.Request.Context(), c.Param("number"), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"order": orderView(o)}, "")
}

// CancelOrder 取消未支付订单。
func (d *Deps) CancelOrder(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	o, err := d.Orders.GetForUser(c.Request.Context(), c.Param("number"), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if err := d.Orders.Close(c.Request.Context(), o.OrderNumber); err != nil {
		httpx.Fail(c, err)
		return
	}
	// 微信侧订单同步关闭，避免用户之后仍能扫码付款（失败只记日志）。
	if o.Gateway == payment.MethodWechat && d.Gateways != nil {
		if gw, ok := d.Gateways.Get(payment.MethodWechat); ok {
			if wg, ok := gw.(*payment.WechatGateway); ok {
				if err := wg.CloseOrder(c.Request.Context(), o.OrderNumber); err != nil {
					d.Log.Warn("关闭微信订单失败", "order", o.OrderNumber, "err", err)
				}
			}
		}
	}
	httpx.OK(c, nil, "订单已关闭")
}

// PaymentNotify 网关异步回调（前台公开路由）。
//
// POST /payment/:gateway/notify
func (d *Deps) PaymentNotify(c *gin.Context) {
	gwID := normaliseGatewayID(c.Param("gateway"))
	gw, ok := d.Gateways.Get(gwID)
	if !ok || !gw.Configured() {
		c.String(404, "gateway not found")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		gw.AckFail(c.Writer, "read body failed")
		return
	}
	cb, err := gw.VerifyCallback(c.Request.Context(), c.Request, raw)
	if err != nil {
		d.Log.Warn("回调校验失败", "gateway", gwID, "err", err)
		gw.AckFail(c.Writer, "verify failed")
		return
	}
	out := d.Orders.CompleteFromCallback(c.Request.Context(), gwID, cb)
	if out.ACKSuccess {
		gw.AckSuccess(c.Writer)
		return
	}
	d.Log.Warn("回调处理失败", "gateway", gwID, "reason", out.Reason, "out_trade_no", cb.OutTradeNo)
	gw.AckFail(c.Writer, out.Reason)
}

// MockCheckout 返回模拟收银台所需的订单信息（仅模拟网关）。
//
// 这是纯 JSON 接口：收银台页面由前端 /pay/mock 渲染，前端据此展示金额，
// 再调用 MockPay 完成支付。服务端不再输出任何 HTML。
func (d *Deps) MockCheckout(c *gin.Context) {
	gw, ok := d.Gateways.Get("mock")
	if !ok || !gw.Configured() {
		httpx.Fail(c, httpx.NotFound("模拟支付未启用"))
		return
	}
	outTradeNo := strings.TrimSpace(c.Query("out_trade_no"))
	o, err := d.Orders.Get(c.Request.Context(), outTradeNo)
	if err != nil {
		httpx.Fail(c, httpx.NotFound("订单不存在"))
		return
	}
	c.Header("Cache-Control", "no-store")
	httpx.OK(c, gin.H{
		"order_number":   o.OrderNumber,
		"out_trade_no":   outTradeNo,
		"amount":         o.Amount(),
		"payment_method": o.PaymentMethod,
		"status":         o.Status,
		"note":           "开发联调用的模拟网关，不会产生真实扣款。",
	}, "")
}

// MockPay 模拟支付成功/失败，内部走与真实网关相同的回调校验。
//
// 入参同时接受 JSON 与表单：旧调用方用表单提交，前端用 JSON。
// 返回 JSON 而不是 303 重定向，跳转交给前端页面自己完成。
func (d *Deps) MockPay(c *gin.Context) {
	gw, ok := d.Gateways.Get("mock")
	if !ok || !gw.Configured() {
		httpx.Fail(c, httpx.NotFound("模拟支付未启用"))
		return
	}
	var body struct {
		OutTradeNo string `json:"out_trade_no" form:"out_trade_no"`
		Result     string `json:"result" form:"result"`
		Amount     string `json:"amount" form:"amount"`
	}
	if err := c.ShouldBind(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	outTradeNo := strings.TrimSpace(body.OutTradeNo)
	if outTradeNo == "" {
		httpx.Fail(c, httpx.BadRequest("missing_order", "缺少订单号"))
		return
	}
	if body.Result != "success" {
		httpx.OK(c, gin.H{"paid": false, "order_number": outTradeNo, "status": "cancelled"}, "已取消支付")
		return
	}
	cb := &payment.Callback{
		OutTradeNo: outTradeNo, Amount: body.Amount, Currency: "CNY",
		TransactionID: "MOCK" + outTradeNo, Success: true,
	}
	out := d.Orders.CompleteFromCallback(c.Request.Context(), "mock", cb)
	if !out.ACKSuccess {
		httpx.Fail(c, httpx.New(http.StatusConflict, "payment_failed", out.Reason, nil))
		return
	}
	httpx.OK(c, gin.H{"paid": true, "order_number": outTradeNo}, "支付成功")
}

// AdminListOrders 后台订单列表。
func (d *Deps) AdminListOrders(c *gin.Context) {
	page, size := httpx.Paginate(c)
	items, total, err := d.Orders.List(c.Request.Context(), payment.ListFilter{
		Status: c.Query("status"), ProductType: c.Query("product_type"),
		Keyword: c.Query("keyword"), Page: page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(orderViews(items), total, page, size), "")
}

// AdminGetOrder 后台订单详情。
func (d *Deps) AdminGetOrder(c *gin.Context) {
	o, err := d.Orders.Get(c.Request.Context(), c.Param("number"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"order": orderView(o)}, "")
}

// AdminRefundOrder 后台退款。
func (d *Deps) AdminRefundOrder(c *gin.Context) {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&body)
	ctx := c.Request.Context()
	// 先读订单：网关退款需要网关类型、金额与交易号。
	pre, err := d.Orders.Get(ctx, c.Param("number"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	providerRefundID := ""
	gatewayRefunded := false
	// 微信退款是异步的：受理后本地记为 pending，等退款结果通知回填终态。
	refundStatus := payment.RefundDone
	// 自动退款：已配置网关且开启自动退款时，先向网关发起退款。
	// 网关退款失败不影响本地冲正——资金流向以网关后台为准，日志留痕供人工核对。
	if d.autoRefundEnabled() && pre.PaymentMethod != payment.MethodBalance && pre.PaymentMethod != payment.MethodPoints {
		id, err := d.gatewayRefund(ctx, pre, body.Reason)
		if err != nil {
			d.Log.Error("网关退款失败，仅完成本地冲正", "order", pre.OrderNumber,
				"gateway", pre.PaymentMethod, "err", err)
		} else {
			providerRefundID = id
			gatewayRefunded = true
			if pre.PaymentMethod == payment.MethodWechat {
				refundStatus = payment.RefundPending
			}
		}
	}
	o, err := d.Orders.RefundWithStatus(ctx, pre.OrderNumber, middleware.UserID(c), body.Reason,
		providerRefundID, refundStatus)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	msg := "已退款"
	switch {
	case refundStatus == payment.RefundPending:
		msg = "退款已受理，等待微信处理结果（到账后自动确认）"
	case providerRefundID != "":
		msg = "已退款（网关退款成功）"
	case d.autoRefundEnabled() && !gatewayRefunded:
		msg = "本地已冲正；网关退款未成功，请到网关后台手工退款"
	}
	httpx.OK(c, gin.H{"order": orderView(o), "gateway_refunded": gatewayRefunded}, msg)
}

// autoRefundEnabled 判断是否开启自动退款（环境变量 + 后台设置）。
func (d *Deps) autoRefundEnabled() bool {
	if d.Config != nil && d.Config.Payment.AutoRefund {
		return true
	}
	if d.Setting != nil {
		if v, ok := d.Setting.Get(context.Background(), "payment", "gateway", "auto_refund", false).(bool); ok {
			return v
		}
	}
	return false
}

// gatewayRefund 调用网关退款，返回网关退款单号（可为空）。
func (d *Deps) gatewayRefund(ctx context.Context, o *payment.Order, reason string) (string, error) {
	if d.Gateways == nil {
		return "", errors.New("网关未装配")
	}
	gw, ok := d.Gateways.Get(o.PaymentMethod)
	if !ok || gw == nil || !gw.Configured() {
		return "", errors.New("网关未配置")
	}
	switch g := gw.(type) {
	case *payment.AlipayGateway:
		// 支付宝退款以商户单号为幂等键（同一单全额退一次），同步返回结果。
		if err := g.Refund(ctx, o.OrderNumber, o.OrderNumber+"-R1", o.AmountMinor, reason); err != nil {
			return "", err
		}
		return "alipay:" + o.OrderNumber + "-R1", nil
	case *payment.WechatGateway:
		// 微信退款是异步的：这里只代表「受理成功」，最终结果由退款结果通知回填。
		res, err := g.Refund(ctx, o.OrderNumber, o.OrderNumber+"-R1", o.AmountMinor, o.AmountMinor, reason)
		if err != nil {
			return "", err
		}
		if res.Status == "CLOSED" || res.Status == "ABNORMAL" {
			return "", fmt.Errorf("微信退款受理状态异常: %s", res.Status)
		}
		return "wechat:" + res.OutRefundNo, nil
	}
	return "", errors.New("该网关不支持自动退款")
}

// idemKey 取请求的幂等键（缺省用会话+时间生成）。
func idemKey(c *gin.Context) string {
	if key := strings.TrimSpace(c.GetHeader("Idempotency-Key")); key != "" {
		return key
	}
	return ""
}

func orderViews(items []payment.Order) []gin.H {
	out := make([]gin.H, 0, len(items))
	for i := range items {
		out = append(out, orderView(&items[i]))
	}
	return out
}

func orderView(o *payment.Order) gin.H {
	return gin.H{
		"order_number": o.OrderNumber, "user_id": o.UserID,
		"product_type": o.ProductType, "product_id": o.ProductID,
		"amount": o.Amount(), "amount_minor": o.AmountMinor, "currency": o.Currency,
		"original_amount": o.OriginalAmount(), "discount": o.DiscountAmount(),
		"coupon_code": o.CouponCode,
		"status":      o.Status, "payment_method": o.PaymentMethod, "gateway": o.Gateway,
		"transaction_id": o.PaymentTransactionID,
		"created_at":     o.CreatedAt, "paid_at": o.PaidAt,
		"expires_at": o.ExpiresAt, "refunded_at": o.RefundedAt,
	}
}

func paymentGatewayID(method string) string {
	switch method {
	case payment.MethodAlipay:
		return "alipay"
	case payment.MethodWechat:
		return "wechat"
	case payment.MethodMock:
		return "mock"
	}
	return method
}

func normaliseGatewayID(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "wechatpay", "wechat_pay":
		return "wechat"
	}
	return strings.ToLower(strings.TrimSpace(v))
}
