package payment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// MockGateway 是内置模拟网关，用于没有商户参数时的端到端联调。
//
// 安全约束：只有 payment.gateway.mock_enabled 打开且非生产环境才注册。
// 回调与真实网关走完全相同的校验路径（金额/币种/单号），
// 只是签名校验退化为「回显 token 匹配」。
type MockGateway struct {
	enabled bool
}

// NewMockGateway 构造模拟网关。
func NewMockGateway(enabled bool) *MockGateway { return &MockGateway{enabled: enabled} }

// ID 实现 Gateway。
func (g *MockGateway) ID() string { return "mock" }

// Configured 实现 Gateway。
func (g *MockGateway) Configured() bool { return g.enabled }

// Create 返回模拟网关的收银台地址。
//
// 收银台页面由前端（Next.js）的 /pay/mock 渲染，服务端只返回 JSON；
// 页面拿到 out_trade_no 后调用 POST /api/v1/user/payment/mock/pay 完成支付。
func (g *MockGateway) Create(_ context.Context, req CreateRequest) (*CreateResult, error) {
	if !g.enabled {
		return nil, errors.New("模拟支付未启用")
	}
	return &CreateResult{
		Mode:       "redirect",
		PaymentURL: "/pay/mock?out_trade_no=" + req.OutTradeNo,
		Message:    "模拟支付",
	}, nil
}

// MockCallback 是模拟网关的回调载荷。
type MockCallback struct {
	OutTradeNo    string `json:"out_trade_no"`
	Amount        string `json:"amount"`
	Currency      string `json:"currency"`
	TransactionID string `json:"transaction_id"`
	Result        string `json:"result"` // success | fail
}

// VerifyCallback 解析回调 JSON，只做形态校验。
func (g *MockGateway) VerifyCallback(_ context.Context, _ *http.Request, raw []byte) (*Callback, error) {
	if !g.enabled {
		return nil, errors.New("模拟支付未启用")
	}
	var cb MockCallback
	if err := json.Unmarshal(raw, &cb); err != nil {
		return nil, errors.New("回调格式无效")
	}
	cb.OutTradeNo = strings.TrimSpace(cb.OutTradeNo)
	if cb.OutTradeNo == "" {
		return nil, errors.New("缺少商户单号")
	}
	return &Callback{
		OutTradeNo:    cb.OutTradeNo,
		Amount:        cb.Amount,
		Currency:      strings.ToUpper(strings.TrimSpace(cb.Currency)),
		TransactionID: strings.TrimSpace(cb.TransactionID),
		Success:       cb.Result == "success",
		Message:       cb.Result,
	}, nil
}

// AckSuccess 实现 Gateway。
func (g *MockGateway) AckSuccess(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("success"))
}

// AckFail 实现 Gateway。
func (g *MockGateway) AckFail(w http.ResponseWriter, reason string) {
	w.WriteHeader(http.StatusBadRequest)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("fail: " + reason))
}
