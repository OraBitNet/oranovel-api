package payment

import (
	"context"
	"errors"
	"net/http"
)

// BalanceGateway 表示「钱包即时支付」。
//
// 真正的余额/积分扣款由 PurchaseService 在同一事务内完成（账本 → 建单 → 置 paid → 授权益）。
// 这个网关不产生外部支付单、没有回调，只用于注册表展示与支付方式校验。
type BalanceGateway struct{}

// NewBalanceGateway 构造钱包网关。
func NewBalanceGateway() *BalanceGateway { return &BalanceGateway{} }

// ID 实现 Gateway。
func (g *BalanceGateway) ID() string { return "balance" }

// Configured 实现 Gateway。
func (g *BalanceGateway) Configured() bool { return true }

// Create 由 PurchaseService 处理，这里不应被调用。
func (g *BalanceGateway) Create(context.Context, CreateRequest) (*CreateResult, error) {
	return nil, errors.New("钱包支付不经过网关创建接口")
}

// VerifyCallback 钱包没有回调。
func (g *BalanceGateway) VerifyCallback(context.Context, *http.Request, []byte) (*Callback, error) {
	return nil, errors.New("钱包支付没有回调")
}

// AckSuccess 实现 Gateway。
func (g *BalanceGateway) AckSuccess(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) }

// AckFail 实现 Gateway。
func (g *BalanceGateway) AckFail(w http.ResponseWriter, reason string) {
	http.Error(w, reason, http.StatusBadRequest)
}
