package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// WechatRefundNotify 处理微信退款结果通知。
//
// 微信退款是异步的：退款申请只代表「受理成功」，最终结果通过这里回填。
// 路由：POST /api/v1/user/payment/wechat/refund-notify
//
// 幂等：同一退款单号重复通知只更新一次；状态已终态时直接 ACK。
func (d *Deps) WechatRefundNotify(c *gin.Context) {
	wg := d.wechatGateway()
	if wg == nil {
		c.String(http.StatusNotFound, "gateway not found")
		return
	}
	ctx := c.Request.Context()
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	outRefundNo, status, err := wg.VerifyRefundCallback(ctx, c.Request)
	if err != nil {
		d.Log.Warn("微信退款回调校验失败", "err", err)
		wg.AckFail(c.Writer, "verify failed")
		return
	}
	if err := d.applyWechatRefundStatus(ctx, "wechat:"+outRefundNo, status); err != nil {
		if errors.Is(err, errRefundNotFound) {
			// 非本站发起的退款：ACK 掉避免微信无限重试。
			d.Log.Warn("微信退款回调找不到本地记录", "refund", outRefundNo)
			wg.AckSuccess(c.Writer)
			return
		}
		d.Log.Error("更新微信退款状态失败", "refund", outRefundNo, "status", status, "err", err)
		wg.AckFail(c.Writer, "update failed")
		return
	}
	wg.AckSuccess(c.Writer)
}

// errRefundNotFound 表示本地没有对应的退款记录。
var errRefundNotFound = errors.New("refund_not_found")

// applyWechatRefundStatus 把微信退款状态映射到本地退款单状态。
//
// SUCCESS → done；CLOSED / ABNORMAL → failed；PROCESSING 保持 pending。
func (d *Deps) applyWechatRefundStatus(ctx context.Context, providerRefundID, status string) error {
	var local string
	switch status {
	case "SUCCESS":
		local = payment.RefundDone
	case "CLOSED", "ABNORMAL":
		local = payment.RefundFailed
	default:
		return nil // PROCESSING 或未知状态：等下一次通知
	}
	if _, err := d.Orders.MarkRefundStatus(ctx, providerRefundID, local); err != nil {
		if httpx.FromError(err).Status == http.StatusNotFound {
			return errRefundNotFound
		}
		return err
	}
	return nil
}

// wechatGateway 返回已配置的微信网关；不可用时返回 nil。
func (d *Deps) wechatGateway() *payment.WechatGateway {
	if d.Gateways == nil {
		return nil
	}
	gw, ok := d.Gateways.Get(payment.MethodWechat)
	if !ok || gw == nil || !gw.Configured() {
		return nil
	}
	wg, _ := gw.(*payment.WechatGateway)
	return wg
}

// AdminQueryWechatRefund 主动查询微信退款状态并回填（退款回调未到达时的兜底）。
//
// POST /admin/orders/:number/refund-query
func (d *Deps) AdminQueryWechatRefund(c *gin.Context) {
	wg := d.wechatGateway()
	if wg == nil {
		httpx.Fail(c, httpx.BadRequest("gateway_unavailable", "微信支付未配置"))
		return
	}
	ctx := c.Request.Context()
	o, err := d.Orders.Get(ctx, c.Param("number"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if o.PaymentMethod != payment.MethodWechat {
		httpx.Fail(c, httpx.BadRequest("not_wechat_order", "该订单不是微信支付"))
		return
	}
	providerRefundID := "wechat:" + o.OrderNumber + "-R1"
	res, err := wg.QueryRefund(ctx, o.OrderNumber+"-R1")
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	applied := ""
	if err := d.applyWechatRefundStatus(ctx, providerRefundID, res.Status); err == nil {
		applied = res.Status
	} else if !errors.Is(err, errRefundNotFound) {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"refund_id":      res.RefundID,
		"out_refund_no":  res.OutRefundNo,
		"gateway_status": res.Status,
		"applied":        applied != "",
	}, "已查询")
}
