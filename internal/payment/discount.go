package payment

import (
	"context"
	"strings"

	"gorm.io/gorm"
)

// DiscountInput 优惠券预留入参。金额一律最小单位。
type DiscountInput struct {
	UserID              int64
	CouponCode          string
	ProductType         string
	OrderNumber         string
	OriginalAmountMinor int64
}

// DiscountResult 优惠券预留结果，用于回写订单金额字段。
type DiscountResult struct {
	CouponID      int64
	CouponCode    string
	Title         string
	DiscountMinor int64
	AmountMinor   int64
}

// DiscountProvider 由优惠券服务实现。支付层只依赖该接口，避免与 coupon 包循环引用。
//
// Reserve 必须与建单在同一事务内执行；Confirm / Release 在订单状态迁移事务内调用。
type DiscountProvider interface {
	Reserve(ctx context.Context, tx *gorm.DB, in DiscountInput) (*DiscountResult, error)
	Confirm(ctx context.Context, tx *gorm.DB, order *Order) error
	Release(ctx context.Context, tx *gorm.DB, order *Order) error
}

// normalizeCouponCode 券码统一大写去空白，作为幂等比对与写入口径。
func normalizeCouponCode(code string) string {
	return strings.ToUpper(strings.TrimSpace(code))
}
