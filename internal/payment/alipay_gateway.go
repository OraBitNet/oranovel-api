package payment

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	alipay "github.com/smartwalle/alipay/v3"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// 支付宝网关（社区 SDK github.com/smartwalle/alipay/v3）。
//
// 只实现服务端能力：
//   - 电脑网站支付（alipay.trade.page.pay）返回跳转 URL；
//   - 手机网站支付（alipay.trade.wap.pay）供移动端浏览器；
//   - 异步回调走 SDK 验签（RSA2）；
//   - 关单与退款。
//
// 支付宝没有官方 Go SDK（官方只提供 Java/PHP/Node/.NET/Python），
// smartwalle/alipay 是社区里维护最活跃、接口覆盖最全的实现。
//
// 资金安全：应用私钥只在进程内存中使用；回调金额由 CompleteFromCallback 二次校验。
type AlipayGateway struct {
	appID      string
	privateKey string
	publicKey  string
	notifyURL  string
	sandbox    bool
	product    string // page | wap

	mu     sync.Mutex
	client *alipay.Client
	err    error
	ready  bool
}

// AlipayConfig 是支付宝网关的运行参数。
type AlipayConfig struct {
	AppID      string
	PrivateKey string // 应用私钥（PKCS#8 或 PKCS#1）
	PublicKey  string // 支付宝公钥（非应用公钥）
	NotifyURL  string
	Sandbox    bool
	Product    string // page | wap
}

// NewAlipayGateway 构造支付宝网关。只做参数校验，不发起网络请求。
func NewAlipayGateway(cfg AlipayConfig) *AlipayGateway {
	g := &AlipayGateway{
		appID:      strings.TrimSpace(cfg.AppID),
		privateKey: strings.TrimSpace(cfg.PrivateKey),
		publicKey:  strings.TrimSpace(cfg.PublicKey),
		notifyURL:  strings.TrimSpace(cfg.NotifyURL),
		sandbox:    cfg.Sandbox,
		product:    strings.ToLower(strings.TrimSpace(cfg.Product)),
	}
	if g.product == "" {
		g.product = "page"
	}
	if g.appID == "" || g.privateKey == "" {
		return g // 未配置完整，Configured() 返回 false
	}
	// 私钥在构造时解析，密钥格式错误立即暴露（无需等到首次下单）。
	client, err := g.newClient()
	if err != nil {
		g.err = err
		return g
	}
	g.client = client
	g.ready = true
	return g
}

func (g *AlipayGateway) newClient() (*alipay.Client, error) {
	client, err := alipay.New(g.appID, normalizePEM(g.privateKey), !g.sandbox)
	if err != nil {
		return nil, fmt.Errorf("初始化支付宝客户端失败: %w", err)
	}
	// 回调与响应验签需要支付宝公钥；未配置时下单可用但回调无法验签。
	if g.publicKey != "" {
		if err := client.LoadAliPayPublicKey(normalizePEM(g.publicKey)); err != nil {
			return nil, fmt.Errorf("加载支付宝公钥失败: %w", err)
		}
	}
	return client, nil
}

// ID 实现 Gateway。
func (g *AlipayGateway) ID() string { return "alipay" }

// Configured 实现 Gateway。
func (g *AlipayGateway) Configured() bool { return g != nil && g.ready }

// InitError 返回初始化错误（供后台健康检查展示）。
func (g *AlipayGateway) InitError() string {
	if g == nil || g.err == nil {
		return ""
	}
	return g.err.Error()
}

// Create 电脑网站/手机网站下单，返回跳转地址。
func (g *AlipayGateway) Create(ctx context.Context, req CreateRequest) (*CreateResult, error) {
	if !g.Configured() {
		return nil, errors.New("支付宝未配置")
	}
	if req.Order == nil || req.Order.AmountMinor <= 0 {
		return nil, errors.New("订单金额无效")
	}
	if g.notifyURL == "" {
		return nil, errors.New("未配置支付宝回调地址")
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		subject = "订单 " + req.OutTradeNo
	}
	if len([]rune(subject)) > 128 {
		subject = string([]rune(subject)[:128])
	}
	// 支付宝金额单位为元（两位小数），由最小单位转换。
	total := money.FormatDecimal(req.Order.AmountMinor)

	base := alipay.Trade{
		NotifyURL:   g.notifyURL,
		ReturnURL:   req.ReturnURL,
		Subject:     subject,
		OutTradeNo:  req.OutTradeNo,
		TotalAmount: total,
		ProductCode: "FAST_INSTANT_TRADE_PAY",
	}

	var u *url.URL
	var err error
	if g.product == "wap" {
		base.ProductCode = "QUICK_WAP_WAY"
		u, err = g.client.TradeWapPay(alipay.TradeWapPay{Trade: base})
	} else {
		u, err = g.client.TradePagePay(alipay.TradePagePay{Trade: base})
	}
	if err != nil {
		return nil, fmt.Errorf("支付宝下单失败: %w", err)
	}
	if u == nil {
		return nil, errors.New("支付宝未返回支付链接")
	}
	return &CreateResult{
		Mode:       "redirect",
		PaymentURL: u.String(),
		Message:    "正在跳转支付宝",
	}, nil
}

// VerifyCallback 使用 SDK 验签并解析异步回调。
func (g *AlipayGateway) VerifyCallback(ctx context.Context, r *http.Request, raw []byte) (*Callback, error) {
	if !g.Configured() {
		return nil, errors.New("支付宝未配置")
	}
	if g.publicKey == "" {
		return nil, errors.New("未配置支付宝公钥，无法验签回调")
	}
	if err := r.ParseForm(); err != nil {
		return nil, fmt.Errorf("解析回调表单失败: %w", err)
	}
	n, err := g.client.DecodeNotification(ctx, r.PostForm)
	if err != nil {
		return nil, fmt.Errorf("支付宝回调验签失败: %w", err)
	}
	if n == nil || n.OutTradeNo == "" {
		return nil, errors.New("回调缺少商户单号")
	}
	success := n.TradeStatus == alipay.TradeStatusSuccess || n.TradeStatus == alipay.TradeStatusFinished
	return &Callback{
		OutTradeNo:    n.OutTradeNo,
		Amount:        n.TotalAmount,
		Currency:      "CNY",
		TransactionID: n.TradeNo,
		Success:       success,
		Message:       string(n.TradeStatus),
	}, nil
}

// AckSuccess 返回支付宝要求的纯文本 success。
func (g *AlipayGateway) AckSuccess(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("success"))
}

// AckFail 返回非 success，支付宝会重试。
func (g *AlipayGateway) AckFail(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("fail: " + sanitizeText(reason)))
}

// CloseOrder 关闭支付宝侧订单（用户取消/超时）。
func (g *AlipayGateway) CloseOrder(ctx context.Context, outTradeNo string) error {
	if !g.Configured() {
		return errors.New("支付宝未配置")
	}
	_, err := g.client.TradeClose(ctx, alipay.TradeClose{OutTradeNo: outTradeNo})
	return err
}

// Refund 发起支付宝退款。
//
// outRequestNo 用于标识一次退款请求：同一笔交易多次部分退款时必须唯一。
func (g *AlipayGateway) Refund(ctx context.Context, outTradeNo, outRequestNo string, amountMinor int64,
	reason string) error {
	if !g.Configured() {
		return errors.New("支付宝未配置")
	}
	if amountMinor <= 0 {
		return errors.New("退款金额无效")
	}
	if outRequestNo == "" {
		outRequestNo = outTradeNo + "-R1"
	}
	res, err := g.client.TradeRefund(ctx, alipay.TradeRefund{
		OutTradeNo:   outTradeNo,
		RefundAmount: money.FormatDecimal(amountMinor),
		OutRequestNo: outRequestNo,
		RefundReason: reason,
	})
	if err != nil {
		return fmt.Errorf("支付宝退款失败: %w", err)
	}
	if res == nil {
		return errors.New("支付宝退款未返回结果")
	}
	return nil
}

// normalizePEM 还原环境变量里写成字面 \n 的换行，并去掉多余的空白包裹。
func normalizePEM(v string) string {
	v = strings.ReplaceAll(v, `\n`, "\n")
	return strings.TrimSpace(v)
}

// sanitizeText 去掉可能影响纯文本应答的换行。
func sanitizeText(v string) string {
	v = strings.ReplaceAll(v, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	if len(v) > 200 {
		v = v[:200]
	}
	return v
}
