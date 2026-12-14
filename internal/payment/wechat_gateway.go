package payment

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/wechatpay-apiv3/wechatpay-go/core"
	"github.com/wechatpay-apiv3/wechatpay-go/core/auth/verifiers"
	"github.com/wechatpay-apiv3/wechatpay-go/core/downloader"
	"github.com/wechatpay-apiv3/wechatpay-go/core/notify"
	"github.com/wechatpay-apiv3/wechatpay-go/core/option"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/h5"
	"github.com/wechatpay-apiv3/wechatpay-go/services/payments/native"
	"github.com/wechatpay-apiv3/wechatpay-go/services/refunddomestic"
	"github.com/wechatpay-apiv3/wechatpay-go/utils"
)

// 微信支付 v3 网关（官方 SDK github.com/wechatpay-apiv3/wechatpay-go）。
//
// 只实现「服务端」能力：统一下单拿 code_url / h5_url、回调解密验签。
// 客户端不需要 SDK——PC 端展示二维码扫码，H5 端跳转 h5_url。
//
// 资金安全要点：
//   - 私钥与 APIv3 密钥只在本进程内存中使用，绝不回传前端；
//   - 回调走 SDK 的验签 + AES-GCM 解密，金额/单号由 CompleteFromCallback 二次校验；
//   - 平台证书由 SDK 自动下载并定时轮换，无需人工导入。
type WechatGateway struct {
	mchID      string
	appID      string
	apiV3Key   string
	serialNo   string
	privateKey *rsa.PrivateKey
	notifyURL  string
	// refundNotifyURL 是退款结果通知地址（留空则由微信使用商户平台配置的地址）。
	refundNotifyURL string
	tradeType       string
	client          *core.Client
	handler         *notify.Handler
	configured      bool
	initErr         error
	mu              sync.Mutex
}

// WechatConfig 是微信网关的运行参数（由装配层从配置/设置中读取）。
type WechatConfig struct {
	MchID      string
	AppID      string
	APIv3Key   string
	SerialNo   string
	PrivateKey string // PEM 文本
	NotifyURL  string
	// RefundNotifyURL 退款结果通知地址；留空时使用站点地址推导。
	RefundNotifyURL string
	TradeType       string // native | h5
}

// NewWechatGateway 构造微信网关。这里只做参数校验与私钥解析，不发起任何网络请求：
// 客户端与平台证书在首次使用（下单/验签）时惰性初始化，避免商户号填错或网络不通时
// 拖慢进程启动。参数不全或无效时 Configured()=false，initErr 保留原因供后台展示。
func NewWechatGateway(cfg WechatConfig) *WechatGateway {
	g := &WechatGateway{
		mchID: cfg.MchID, appID: cfg.AppID, apiV3Key: cfg.APIv3Key,
		serialNo: cfg.SerialNo, notifyURL: strings.TrimSpace(cfg.NotifyURL),
		refundNotifyURL: strings.TrimSpace(cfg.RefundNotifyURL),
		tradeType:       strings.ToLower(strings.TrimSpace(cfg.TradeType)),
	}
	if g.tradeType == "" {
		g.tradeType = "native"
	}
	if strings.TrimSpace(cfg.MchID) == "" || strings.TrimSpace(cfg.APIv3Key) == "" ||
		strings.TrimSpace(cfg.SerialNo) == "" || strings.TrimSpace(cfg.PrivateKey) == "" {
		return g // 未配置完整，Configured() 返回 false
	}
	if len(g.apiV3Key) != 32 {
		g.initErr = fmt.Errorf("微信 APIv3 密钥必须是 32 位，当前 %d 位", len(g.apiV3Key))
		return g
	}
	key, err := utils.LoadPrivateKey(cfg.PrivateKey)
	if err != nil {
		g.initErr = fmt.Errorf("解析商户私钥失败: %w", err)
		return g
	}
	g.privateKey = key
	g.configured = true
	return g
}

// ensureClient 惰性初始化 SDK 客户端与回调处理器（幂等）。
func (g *WechatGateway) ensureClient(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.client != nil && g.handler != nil {
		return nil
	}
	if g.privateKey == nil {
		return errors.New("微信支付未配置")
	}
	client, err := core.NewClient(ctx,
		option.WithWechatPayAutoAuthCipher(g.mchID, g.serialNo, g.privateKey, g.apiV3Key))
	if err != nil {
		return fmt.Errorf("初始化微信支付客户端失败: %w", err)
	}
	// 回调验签需要平台证书；SDK 会自动下载并定时更新。
	verifier := verifiers.NewSHA256WithRSAVerifier(downloader.MgrInstance().GetCertificateVisitor(g.mchID))
	handler, err := notify.NewRSANotifyHandler(g.apiV3Key, verifier)
	if err != nil {
		return fmt.Errorf("初始化回调处理器失败: %w", err)
	}
	g.client = client
	g.handler = handler
	return nil
}

// ID 实现 Gateway。
func (g *WechatGateway) ID() string { return "wechat" }

// Configured 实现 Gateway。
func (g *WechatGateway) Configured() bool { return g != nil && g.configured }

// InitError 返回初始化错误（供后台健康检查展示）。
func (g *WechatGateway) InitError() string {
	if g == nil || g.initErr == nil {
		return ""
	}
	return g.initErr.Error()
}

// Create 统一下单，返回二维码内容（native）或跳转地址（h5）。
func (g *WechatGateway) Create(ctx context.Context, req CreateRequest) (*CreateResult, error) {
	if !g.Configured() {
		return nil, errors.New("微信支付未配置")
	}
	if err := g.ensureClient(ctx); err != nil {
		return nil, err
	}
	if req.Order == nil || req.Order.AmountMinor <= 0 {
		return nil, errors.New("订单金额无效")
	}
	notifyURL := g.notifyURL
	if notifyURL == "" {
		return nil, errors.New("未配置微信支付回调地址")
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		subject = "订单 " + req.OutTradeNo
	}
	if len([]rune(subject)) > 127 {
		subject = string([]rune(subject)[:127])
	}
	// 微信金额单位为分，本项目最小单位即分，直接透传。
	total := req.Order.AmountMinor
	currency := "CNY"

	if g.tradeType == "h5" {
		return g.createH5(ctx, req, subject, notifyURL, total, currency)
	}
	return g.createNative(ctx, req, subject, notifyURL, total, currency)
}

func (g *WechatGateway) createNative(ctx context.Context, req CreateRequest, subject, notifyURL string,
	total int64, currency string) (*CreateResult, error) {
	svc := native.NativeApiService{Client: g.client}
	appID, mchID, outTradeNo, notify, desc, cur := g.appID, g.mchID, req.OutTradeNo, notifyURL, subject, currency
	resp, _, err := svc.Prepay(ctx, native.PrepayRequest{
		Appid:       &appID,
		Mchid:       &mchID,
		Description: &desc,
		OutTradeNo:  &outTradeNo,
		NotifyUrl:   &notify,
		Amount:      &native.Amount{Total: &total, Currency: &cur},
	})
	if err != nil {
		return nil, fmt.Errorf("微信下单失败: %w", err)
	}
	if resp == nil || resp.CodeUrl == nil || *resp.CodeUrl == "" {
		return nil, errors.New("微信未返回二维码链接")
	}
	return &CreateResult{
		Mode:    "qrcode",
		CodeURL: *resp.CodeUrl,
		Message: "请使用微信扫码支付",
	}, nil
}

func (g *WechatGateway) createH5(ctx context.Context, req CreateRequest, subject, notifyURL string,
	total int64, currency string) (*CreateResult, error) {
	svc := h5.H5ApiService{Client: g.client}
	appID, mchID, outTradeNo, notify, desc, cur := g.appID, g.mchID, req.OutTradeNo, notifyURL, subject, currency
	clientIP := strings.TrimSpace(req.ClientIP)
	if clientIP == "" {
		clientIP = "127.0.0.1"
	}
	scene := h5.SceneInfo{PayerClientIp: &clientIP}
	if req.ReturnURL != "" {
		scene.H5Info = &h5.H5Info{Type: strPtr("Wap"), AppName: strPtr("OraBit"), AppUrl: strPtr(req.ReturnURL)}
	}
	resp, _, err := svc.Prepay(ctx, h5.PrepayRequest{
		Appid:       &appID,
		Mchid:       &mchID,
		Description: &desc,
		OutTradeNo:  &outTradeNo,
		NotifyUrl:   &notify,
		Amount:      &h5.Amount{Total: &total, Currency: &cur},
		SceneInfo:   &scene,
	})
	if err != nil {
		return nil, fmt.Errorf("微信 H5 下单失败: %w", err)
	}
	if resp == nil || resp.H5Url == nil || *resp.H5Url == "" {
		return nil, errors.New("微信未返回 H5 支付链接")
	}
	// H5 链接需要拼回跳地址（微信要求 referer 与配置域名一致）。
	returnURL := req.ReturnURL
	if returnURL == "" {
		returnURL = "/"
	}
	h5url := *resp.H5Url + "&redirect_url=" + url.QueryEscape(returnURL)
	return &CreateResult{
		Mode:       "redirect",
		PaymentURL: h5url,
		Message:    "正在跳转微信支付",
	}, nil
}

// VerifyCallback 使用 SDK 验签并解密回调，转换成统一 Callback。
func (g *WechatGateway) VerifyCallback(ctx context.Context, r *http.Request, _ []byte) (*Callback, error) {
	if !g.Configured() {
		return nil, errors.New("微信支付未配置")
	}
	if err := g.ensureClient(ctx); err != nil {
		return nil, err
	}
	txn := new(payments.Transaction)
	notifyReq, err := g.handler.ParseNotifyRequest(ctx, r, txn)
	if err != nil {
		return nil, fmt.Errorf("微信回调验签/解密失败: %w", err)
	}
	if notifyReq.EventType != "TRANSACTION.SUCCESS" {
		return &Callback{Success: false, Message: "非支付成功事件: " + notifyReq.EventType}, nil
	}
	if txn == nil || txn.OutTradeNo == nil {
		return nil, errors.New("回调缺少商户单号")
	}
	state := derefStr(txn.TradeState)
	success := state == "SUCCESS"
	amount := ""
	currency := "CNY"
	if txn.Amount != nil {
		if txn.Amount.Total != nil {
			amount = formatMinor(*txn.Amount.Total)
		}
		if txn.Amount.Currency != nil && *txn.Amount.Currency != "" {
			currency = *txn.Amount.Currency
		}
	}
	return &Callback{
		OutTradeNo:    derefStr(txn.OutTradeNo),
		Amount:        amount,
		Currency:      currency,
		TransactionID: derefStr(txn.TransactionId),
		Success:       success,
		Message:       derefStr(txn.TradeStateDesc),
	}, nil
}

// RefundResult 是一次退款申请的结果。
//
// 微信退款是异步的：Create 返回 PROCESSING 只代表「受理成功」，最终结果需要
// 通过退款结果通知（/api/v1/user/payment/wechat/refund-notify）或主动查询确认。
type RefundResult struct {
	RefundID    string // 微信支付退款号
	OutRefundNo string // 商户退款单号
	Status      string // SUCCESS | PROCESSING | CLOSED | ABNORMAL
}

// Refund 发起微信退款申请。
//
// outRefundNo 是商户退款单号，同一单号重复请求只退一笔（幂等）。
// 返回 Status 为 PROCESSING 时表示已受理，需等待退款结果通知。
func (g *WechatGateway) Refund(ctx context.Context, outTradeNo, outRefundNo string,
	refundMinor, totalMinor int64, reason string) (*RefundResult, error) {
	if !g.Configured() {
		return nil, errors.New("微信支付未配置")
	}
	if err := g.ensureClient(ctx); err != nil {
		return nil, err
	}
	if refundMinor <= 0 || refundMinor > totalMinor {
		return nil, errors.New("退款金额无效")
	}
	if strings.TrimSpace(outRefundNo) == "" {
		return nil, errors.New("缺少商户退款单号")
	}
	currency := "CNY"
	req := refunddomestic.CreateRequest{
		OutTradeNo:  &outTradeNo,
		OutRefundNo: &outRefundNo,
		Amount: &refunddomestic.AmountReq{
			Refund:   &refundMinor,
			Total:    &totalMinor,
			Currency: &currency,
		},
	}
	if r := strings.TrimSpace(reason); r != "" {
		if len([]rune(r)) > 80 {
			r = string([]rune(r)[:80])
		}
		req.Reason = &r
	}
	if g.refundNotifyURL != "" {
		req.NotifyUrl = &g.refundNotifyURL
	}
	svc := refunddomestic.RefundsApiService{Client: g.client}
	resp, _, err := svc.Create(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("微信退款申请失败: %w", err)
	}
	if resp == nil {
		return nil, errors.New("微信退款未返回结果")
	}
	return &RefundResult{
		RefundID:    derefStr(resp.RefundId),
		OutRefundNo: derefStr(resp.OutRefundNo),
		Status:      string(derefStatus(resp.Status)),
	}, nil
}

// QueryRefund 主动查询退款结果（退款回调未到达时的兜底）。
func (g *WechatGateway) QueryRefund(ctx context.Context, outRefundNo string) (*RefundResult, error) {
	if !g.Configured() {
		return nil, errors.New("微信支付未配置")
	}
	if err := g.ensureClient(ctx); err != nil {
		return nil, err
	}
	svc := refunddomestic.RefundsApiService{Client: g.client}
	resp, _, err := svc.QueryByOutRefundNo(ctx, refunddomestic.QueryByOutRefundNoRequest{
		OutRefundNo: &outRefundNo,
	})
	if err != nil {
		return nil, fmt.Errorf("查询微信退款失败: %w", err)
	}
	if resp == nil {
		return nil, errors.New("微信退款查询未返回结果")
	}
	return &RefundResult{
		RefundID:    derefStr(resp.RefundId),
		OutRefundNo: derefStr(resp.OutRefundNo),
		Status:      string(derefStatus(resp.Status)),
	}, nil
}

// VerifyRefundCallback 验签并解密退款结果通知，返回商户退款单号与状态。
func (g *WechatGateway) VerifyRefundCallback(ctx context.Context, r *http.Request) (outRefundNo, status string, err error) {
	if !g.Configured() {
		return "", "", errors.New("微信支付未配置")
	}
	if err := g.ensureClient(ctx); err != nil {
		return "", "", err
	}
	refund := new(refunddomestic.Refund)
	if _, err := g.handler.ParseNotifyRequest(ctx, r, refund); err != nil {
		return "", "", fmt.Errorf("微信退款回调验签/解密失败: %w", err)
	}
	if refund == nil {
		return "", "", errors.New("退款回调内容为空")
	}
	return derefStr(refund.OutRefundNo), string(derefStatus(refund.Status)), nil
}

// AckSuccess 返回微信要求的成功应答。
func (g *WechatGateway) AckSuccess(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"code":"SUCCESS","message":"成功"}`))
}

// AckFail 返回微信要求的失败应答（非 2xx 会让微信重试）。
func (g *WechatGateway) AckFail(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"code":"FAIL","message":"` + sanitizeJSONMsg(reason) + `"}`))
}

// CloseOrder 关闭微信侧订单（订单超时/取消时调用，失败不影响主流程）。
func (g *WechatGateway) CloseOrder(ctx context.Context, outTradeNo string) error {
	if !g.Configured() {
		return errors.New("微信支付未配置")
	}
	if err := g.ensureClient(ctx); err != nil {
		return err
	}
	svc := native.NativeApiService{Client: g.client}
	mchID, no := g.mchID, outTradeNo
	_, err := svc.CloseOrder(ctx, native.CloseOrderRequest{Mchid: &mchID, OutTradeNo: &no})
	return err
}

// ParsePlatformCert 从 PEM 文本解析平台证书（用于需要手工导入证书的部署方式）。
func ParsePlatformCert(pemText string) (*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("证书 PEM 解析失败")
	}
	return x509.ParseCertificate(block.Bytes)
}

func strPtr(v string) *string { return &v }

// derefStatus 解引用退款状态枚举。
func derefStatus(v *refunddomestic.Status) string {
	if v == nil {
		return ""
	}
	return string(*v)
}

func derefStr(v *string) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(*v)
}

// sanitizeJSONMsg 去掉可能破坏 JSON 的字符。
func sanitizeJSONMsg(v string) string {
	v = strings.ReplaceAll(v, `\`, "")
	v = strings.ReplaceAll(v, `"`, "")
	v = strings.ReplaceAll(v, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	if len(v) > 200 {
		v = v[:200]
	}
	return v
}
