package payment

import (
	"context"
	"net/http"
)

// CreateRequest 拉起支付所需的订单信息。
type CreateRequest struct {
	Order      *Order
	OutTradeNo string
	Subject    string
	NotifyURL  string
	ReturnURL  string
	ClientIP   string
	Mode       string // qrcode | redirect | form | jsapi（由调用方按端决定）
}

// CreateResult 网关响应。同步网关（余额/积分）直接返回 Paid=true。
type CreateResult struct {
	Mode        string            `json:"mode,omitempty"`
	CodeURL     string            `json:"code_url,omitempty"`
	PaymentURL  string            `json:"payment_url,omitempty"`
	FormHTML    string            `json:"form_html,omitempty"`
	JSAPIParams map[string]string `json:"jsapi_params,omitempty"`
	Message     string            `json:"message,omitempty"`
	// Paid 仅用于服务端同步扣款网关：true 表示订单已在服务端完成支付。
	Paid bool `json:"-"`
}

// Callback 回调解析结果。Handler 只用其中与金额/币种/交易号相关的字段做校验。
type Callback struct {
	OutTradeNo    string // 商户外部单号
	Amount        string // 网关返回的金额（元，两位小数）
	Currency      string
	TransactionID string // 网关交易号
	Success       bool
	Message       string
}

// Gateway 支付网关统一接口。
type Gateway interface {
	ID() string
	Configured() bool
	Create(ctx context.Context, req CreateRequest) (*CreateResult, error)
	// VerifyCallback 校验并解析回调；raw 是原始请求体（验签需要）。
	VerifyCallback(ctx context.Context, r *http.Request, raw []byte) (*Callback, error)
	// AckSuccess / AckFail 返回网关要求的确认响应。
	AckSuccess(w http.ResponseWriter)
	AckFail(w http.ResponseWriter, reason string)
}

// Registry 网关注册表。
type Registry struct {
	gateways map[string]Gateway
}

// NewRegistry 构造注册表。
func NewRegistry() *Registry { return &Registry{gateways: map[string]Gateway{}} }

// Register 注册网关。
func (r *Registry) Register(g Gateway) { r.gateways[g.ID()] = g }

// Get 按 id 取网关。
func (r *Registry) Get(id string) (Gateway, bool) {
	g, ok := r.gateways[id]
	return g, ok
}

// Enabled 返回当前配置可用的网关列表。
func (r *Registry) Enabled() []string {
	out := make([]string, 0, len(r.gateways))
	for id, g := range r.gateways {
		if g.Configured() {
			out = append(out, id)
		}
	}
	return out
}

// Default 返回默认网关 id 或空。
func (r *Registry) Default(preferred string) Gateway {
	if g, ok := r.gateways[preferred]; ok && g.Configured() {
		return g
	}
	for _, g := range r.gateways {
		if g.Configured() {
			return g
		}
	}
	return nil
}
