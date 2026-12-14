package api

import (
	"context"
	"strings"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// wirePayment 构造订单服务并注册支付网关。
//
// 这一步必须最先跑：会员、推广佣金、作者收益、工单/举报/实名都挂在订单服务上。
// 它在 wireMembership / wireMonetization 之前调用，那两步都以 d.Orders != nil 为前提；
// 订单缺失时它们会静默跳过，后台的会员、提现、工单、举报、实名页面就全空了。
func (d *Deps) wirePayment(loc *time.Location) {
	if d.DB == nil || d.Ledger == nil {
		if d.Log != nil {
			d.Log.Warn("支付依赖不完整，跳过支付装配", "db", d.DB != nil, "ledger", d.Ledger != nil)
		}
		return
	}

	d.Orders = payment.NewService(payment.Options{
		DB: d.DB, Loc: loc, Log: d.Log, OrderTTL: d.orderTTL(),
	})

	d.Gateways = payment.NewRegistry()
	d.Gateways.Register(payment.NewBalanceGateway())
	if d.mockEnabled() {
		d.Gateways.Register(payment.NewMockGateway(true))
	}
	d.Gateways.Register(payment.NewWechatGateway(d.wechatGatewayConfig()))
	d.Gateways.Register(payment.NewAlipayGateway(d.alipayGatewayConfig()))
}

// wechatGatewayConfig 读取微信支付参数：设置表优先，环境变量兜底。
func (d *Deps) wechatGatewayConfig() payment.WechatConfig {
	cfg := payment.WechatConfig{}
	if d.Config != nil {
		w := d.Config.Payment.Wechat
		cfg.MchID, cfg.AppID, cfg.APIv3Key = w.MchID, w.AppID, w.APIv3Key
		cfg.SerialNo, cfg.PrivateKey, cfg.NotifyURL = w.SerialNo, w.PrivateKey, w.NotifyURL
	}
	if d.Setting != nil {
		ctx := context.Background()
		g := func(key string) string {
			return toStringValue(d.Setting.Get(ctx, "payment", "gateway", key, ""))
		}
		if v := g("wechat_mch_id"); v != "" {
			cfg.MchID = v
		}
		if v := g("wechat_app_id"); v != "" {
			cfg.AppID = v
		}
		if v := g("wechat_api_v3_key"); v != "" {
			cfg.APIv3Key = v
		}
		if v := g("wechat_serial_no"); v != "" {
			cfg.SerialNo = v
		}
		if v := g("wechat_private_key"); v != "" {
			cfg.PrivateKey = v
		}
		if v := g("wechat_notify_url"); v != "" {
			cfg.NotifyURL = v
		}
		if v := g("wechat_trade_type"); v != "" {
			cfg.TradeType = v
		}
	}
	// 回调地址留空时按站点地址推导，避免客户漏配。
	if base := d.siteURL(); base != "" {
		if strings.TrimSpace(cfg.NotifyURL) == "" {
			cfg.NotifyURL = base + "/api/v1/user/payment/wechat/notify"
		}
		if strings.TrimSpace(cfg.RefundNotifyURL) == "" {
			cfg.RefundNotifyURL = base + "/api/v1/user/payment/wechat/refund-notify"
		}
	}
	return cfg
}

// alipayGatewayConfig 读取支付宝参数：设置表优先，环境变量兜底。
func (d *Deps) alipayGatewayConfig() payment.AlipayConfig {
	cfg := payment.AlipayConfig{}
	if d.Config != nil {
		a := d.Config.Payment.Alipay
		cfg.AppID, cfg.PrivateKey, cfg.PublicKey, cfg.NotifyURL = a.AppID, a.PrivateKey, a.PublicKey, a.NotifyURL
	}
	if d.Setting != nil {
		ctx := context.Background()
		g := func(key string) string {
			return toStringValue(d.Setting.Get(ctx, "payment", "gateway", key, ""))
		}
		if v := g("alipay_app_id"); v != "" {
			cfg.AppID = v
		}
		if v := g("alipay_private_key"); v != "" {
			cfg.PrivateKey = v
		}
		if v := g("alipay_public_key"); v != "" {
			cfg.PublicKey = v
		}
		if v := g("alipay_notify_url"); v != "" {
			cfg.NotifyURL = v
		}
		if v, ok := d.Setting.Get(ctx, "payment", "gateway", "alipay_sandbox", false).(bool); ok {
			cfg.Sandbox = v
		}
		if v := g("alipay_product"); v != "" {
			cfg.Product = v
		}
	}
	if strings.TrimSpace(cfg.NotifyURL) == "" {
		if base := d.siteURL(); base != "" {
			cfg.NotifyURL = base + "/api/v1/user/payment/alipay/notify"
		}
	}
	return cfg
}

// siteURL 返回对外站点地址（设置优先，配置兜底）。
func (d *Deps) siteURL() string {
	if d.Setting != nil {
		if v, ok := d.Setting.Get(context.Background(), "global", "common", "site_url", "").(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimRight(strings.TrimSpace(v), "/")
		}
	}
	if d.Config != nil {
		return strings.TrimRight(strings.TrimSpace(d.Config.SiteURL), "/")
	}
	return ""
}

// toStringValue 把设置值转成字符串（设置里可能是 string 或其它类型）。
func toStringValue(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// orderTTL 读取订单超时设置（分钟，默认 30，范围 5–1440）。
func (d *Deps) orderTTL() time.Duration {
	minutes := int64(30)
	if d.Setting != nil {
		if v, ok := d.Setting.Get(context.Background(), "payment", "gateway", "order_expiry_minutes", int64(30)).(int64); ok && v >= 5 && v <= 1440 {
			minutes = v
		}
	}
	return time.Duration(minutes) * time.Minute
}

// mockEnabled 模拟支付只在非生产且设置开启时可用。
func (d *Deps) mockEnabled() bool {
	if d.Config != nil && !d.Config.IsDev() {
		return false
	}
	if d.Setting == nil {
		return true
	}
	v, _ := d.Setting.Get(context.Background(), "payment", "gateway", "mock_enabled", true).(bool)
	return v
}
