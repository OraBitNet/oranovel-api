package payment

import (
	"context"
	"log/slog"
	"strings"

	"gorm.io/gorm"
)

// CallbackOutcome 回调处理的最终结果，供 handler 决定 ACK。
type CallbackOutcome struct {
	Order      *Order
	ACKSuccess bool
	Reason     string
	Replayed   bool
}

// CompleteFromCallback 是所有网关回调的唯一入口：
// 解析外部单号 → 校验网关/币种/金额/交易号 → CAS 置 paid → 同事务履约。
func (s *Service) CompleteFromCallback(ctx context.Context, gatewayID string, cb *Callback) CallbackOutcome {
	out := CallbackOutcome{}
	if cb == nil || cb.OutTradeNo == "" {
		out.Reason = "缺少商户单号"
		return out
	}
	if !cb.Success {
		out.Reason = choose(cb.Message, "网关判定支付失败")
		return out
	}

	order, err := s.resolveOrder(ctx, cb.OutTradeNo)
	if err != nil {
		s.log.Warn("回调找不到订单", "gateway", gatewayID, "out_trade_no", cb.OutTradeNo, "err", err)
		out.Reason = "订单不存在"
		return out
	}

	// 网关一致性：订单记录的网关必须与回调来源一致。
	if order.Gateway != "" && order.Gateway != gatewayID {
		s.log.Warn("回调网关与订单不一致", "order", order.OrderNumber, "order_gateway", order.Gateway, "callback", gatewayID)
		out.Reason = "网关不匹配"
		return out
	}
	// 币种一致。
	if cb.Currency != "" && !strings.EqualFold(cb.Currency, order.Currency) {
		out.Reason = "币种不一致"
		return out
	}
	// 金额一致（最小单位精确比较）。
	if !sameMinor(cb.Amount, order.AmountMinor) {
		s.log.Warn("回调金额不一致", "order", order.OrderNumber, "want", order.AmountMinor, "got", cb.Amount)
		out.Reason = "金额不一致"
		return out
	}
	if strings.TrimSpace(cb.TransactionID) == "" {
		out.Reason = "缺少交易号"
		return out
	}

	updated, replayed, err := s.MarkPaid(ctx, order.OrderNumber, order.PaymentMethod, cb.TransactionID, gatewayID)
	if err != nil {
		s.log.Warn("订单置为已支付失败", "order", order.OrderNumber, "err", err)
		out.Reason = err.Error()
		return out
	}
	out.Order = updated
	out.ACKSuccess = true
	out.Replayed = replayed
	// 副作用幂等，重放也执行——这样回调重试能自愈「已提交但副作用失败」的情况。
	s.RunAfterPaid(ctx, updated)
	return out
}

// resolveOrder 从外部单号找回订单：先直连订单号，再走 payment_attempts，最后尝试 P{n} 后缀。
func (s *Service) resolveOrder(ctx context.Context, outTradeNo string) (*Order, error) {
	if o, err := s.Get(ctx, outTradeNo); err == nil {
		return o, nil
	}
	var attempt PaymentAttempt
	if err := s.db.WithContext(ctx).Where("out_trade_no = ?", outTradeNo).Take(&attempt).Error; err == nil {
		return s.getByID(ctx, attempt.OrderID)
	}
	// 去掉重试后缀 P{n}。
	if idx := strings.LastIndex(outTradeNo, "P"); idx > 0 {
		if o, err := s.Get(ctx, outTradeNo[:idx]); err == nil {
			return o, nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}

func (s *Service) getByID(ctx context.Context, id int64) (*Order, error) {
	var o Order
	if err := s.db.WithContext(ctx).Take(&o, id).Error; err != nil {
		return nil, err
	}
	return &o, nil
}

// normaliseGateway 把配置里的别名统一到网关 id。
func normaliseGateway(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "mock":
		return "mock"
	case "alipay", "alipay_direct":
		return "alipay"
	case "wechat", "wechatpay", "wechat_pay":
		return "wechat"
	}
	return strings.ToLower(strings.TrimSpace(v))
}

func choose(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

var _ = slog.LevelInfo
