// Package payment 实现订单、支付网关、回调、退款与履约。
//
// 不变量：
//   - 订单状态迁移一律 CAS（WHERE status=旧值），并发回调只有一个赢家；
//   - 首次 pending→paid 在同一事务内履约（授权益/开会员/充值/写收益）；
//   - 回调校验网关、币种与「最小单位金额」完全一致；
//   - 已支付订单只接受同一笔 provider 交易号的重复 ACK；
//   - 金额一律 int64 最小单位。
package payment

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

// JSONMap 把 map[string]any 映射到 jsonb（与 content 包保持相同的序列化语义）。
type JSONMap map[string]any

func (m JSONMap) Value() (driver.Value, error) {
	if m == nil {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

func (m *JSONMap) Scan(src any) error {
	if src == nil {
		*m = nil
		return nil
	}
	var raw []byte
	switch v := src.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return fmt.Errorf("payment.JSONMap: 不支持的类型 %T", src)
	}
	if len(raw) == 0 {
		*m = nil
		return nil
	}
	return json.Unmarshal(raw, m)
}

// 订单状态。refunding 是旧版兼容状态，新系统不再写入。
const (
	StatusPending  = "pending"
	StatusPaid     = "paid"
	StatusRefunded = "refunded"
	StatusClosed   = "closed"
)

// 产品类型。
const (
	ProductVIP            = "vip"
	ProductRecharge       = "recharge"
	ProductSubscription   = "subscription"    // V2 周期订阅
	ProductColumn         = "column"          // V2 专栏买断
	ProductForumTopic     = "forum_topic"     // V3 论坛付费主题
	ProductForumPlate     = "forum_plate"     // V3 论坛付费关注版块
	ProductServiceOrder   = "service_order"   // V4 服务交易订单（资金托管）
	ProductServiceDeposit = "service_deposit" // V4 服务商保证金
)

// 支付方式。
const (
	MethodBalance = "balance"
	MethodPoints  = "points"
	MethodMock    = "mock"
	MethodAlipay  = "alipay"
	MethodWechat  = "wechat"
)

// 优惠券类型。fixed 为固定面额（value 为最小单位金额），percent 为折扣百分比（value 取 1–100）。
const (
	TypeFixed   = "fixed"
	TypePercent = "percent"
)

// 优惠券状态。
const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
)

// 优惠券核销记录状态：reserved 占用 → used 已使用 / released 已释放。
const (
	CouponUsageStatusReserved = "reserved"
	CouponUsageStatusUsed     = "used"
	CouponUsageStatusReleased = "released"
)

// Order 对应 orders 表。
type Order struct {
	ID                   int64      `gorm:"column:id;primaryKey" json:"id"`
	OrderNumber          string     `gorm:"column:order_number" json:"order_number"`
	RequestKey           *string    `gorm:"column:request_key" json:"request_key,omitempty"`
	UserID               int64      `gorm:"column:user_id" json:"user_id"`
	ProductType          string     `gorm:"column:product_type" json:"product_type"`
	ProductID            int64      `gorm:"column:product_id" json:"product_id"`
	OriginalAmountMinor  int64      `gorm:"column:original_amount_minor" json:"original_amount_minor"`
	DiscountMinor        int64      `gorm:"column:discount_minor" json:"discount_minor"`
	AmountMinor          int64      `gorm:"column:amount_minor" json:"amount_minor"`
	CouponID             int64      `gorm:"column:coupon_id" json:"coupon_id"`
	CouponCode           string     `gorm:"column:coupon_code" json:"coupon_code"`
	Currency             string     `gorm:"column:currency" json:"currency"`
	Status               string     `gorm:"column:status" json:"status"`
	PaymentMethod        string     `gorm:"column:payment_method" json:"payment_method"`
	Gateway              string     `gorm:"column:gateway" json:"gateway"`
	PaymentTransactionID string     `gorm:"column:payment_transaction_id" json:"payment_transaction_id"`
	Note                 JSONMap    `gorm:"column:note;type:jsonb" json:"note"`
	ExpiresAt            *time.Time `gorm:"column:expires_at" json:"expires_at,omitempty"`
	PaidAt               *time.Time `gorm:"column:paid_at" json:"paid_at,omitempty"`
	CancelledAt          *time.Time `gorm:"column:cancelled_at" json:"cancelled_at,omitempty"`
	RefundedAt           *time.Time `gorm:"column:refunded_at" json:"refunded_at,omitempty"`
	DeliveredAt          *time.Time `gorm:"column:delivered_at" json:"delivered_at,omitempty"`
	CreatedAt            time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt            time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Order) TableName() string { return "orders" }

// Amount 返回两位小数金额字符串（积分订单仍按最小单位展示由上层决定）。
func (o *Order) Amount() string {
	return formatMinor(o.AmountMinor)
}

// OriginalAmount 返回原价字符串；无优惠（原价为 0）时回落实付金额。
func (o *Order) OriginalAmount() string {
	return formatMinor(o.OriginalAmountMinorValue())
}

// DiscountAmount 返回优惠金额字符串（无券时为 0.00）。
func (o *Order) DiscountAmount() string {
	return formatMinor(o.DiscountMinor)
}

// OriginalAmountMinorValue 返回原价最小单位；原价为 0（无优惠）时回落实付金额。
func (o *Order) OriginalAmountMinorValue() int64 {
	if o.OriginalAmountMinor > 0 {
		return o.OriginalAmountMinor
	}
	return o.AmountMinor
}

// PaymentAttempt 每次拉起支付网关的尝试。
type PaymentAttempt struct {
	ID            int64     `gorm:"column:id;primaryKey" json:"id"`
	OrderID       int64     `gorm:"column:order_id" json:"order_id"`
	Gateway       string    `gorm:"column:gateway" json:"gateway"`
	OutTradeNo    string    `gorm:"column:out_trade_no" json:"out_trade_no"`
	AmountMinor   int64     `gorm:"column:amount_minor" json:"amount_minor"`
	Mode          string    `gorm:"column:mode" json:"mode"`
	Status        string    `gorm:"column:status" json:"status"`
	ProviderTxnID string    `gorm:"column:provider_txn_id" json:"provider_txn_id"`
	Raw           JSONMap   `gorm:"column:raw;type:jsonb" json:"raw"`
	CreatedAt     time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt     time.Time `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (PaymentAttempt) TableName() string { return "payment_attempts" }

// Coupon 优惠券。
type Coupon struct {
	ID               int64      `gorm:"column:id;primaryKey" json:"id"`
	Code             string     `gorm:"column:code" json:"code"`
	Title            string     `gorm:"column:title" json:"title"`
	Description      string     `gorm:"column:description" json:"description"`
	Type             string     `gorm:"column:type" json:"type"`
	Value            int64      `gorm:"column:value" json:"value"`
	MinAmountMinor   int64      `gorm:"column:min_amount_minor" json:"min_amount_minor"`
	MaxDiscountMinor int64      `gorm:"column:max_discount_minor" json:"max_discount_minor"`
	UsageLimit       int        `gorm:"column:usage_limit" json:"usage_limit"`
	UsedCount        int        `gorm:"column:used_count" json:"used_count"`
	PerUserLimit     int        `gorm:"column:per_user_limit" json:"per_user_limit"`
	ProductScope     JSONMap    `gorm:"column:product_scope;type:jsonb" json:"product_scope"`
	Status           string     `gorm:"column:status" json:"status"`
	ExpiresAt        *time.Time `gorm:"column:expires_at" json:"expires_at,omitempty"`
	CreatedBy        int64      `gorm:"column:created_by" json:"created_by"`
	CreatedAt        time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt        time.Time  `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Coupon) TableName() string { return "coupons" }

// CouponUsage 优惠券核销记录（订单号唯一）。
type CouponUsage struct {
	ID                  int64      `gorm:"column:id;primaryKey" json:"id"`
	CouponID            int64      `gorm:"column:coupon_id" json:"coupon_id"`
	CouponCode          string     `gorm:"column:coupon_code" json:"coupon_code"`
	UserID              int64      `gorm:"column:user_id" json:"user_id"`
	OrderNumber         string     `gorm:"column:order_number" json:"order_number"`
	OriginalAmountMinor int64      `gorm:"column:original_amount_minor" json:"original_amount_minor"`
	DiscountMinor       int64      `gorm:"column:discount_minor" json:"discount_minor"`
	Status              string     `gorm:"column:status" json:"status"`
	ReleasedAt          *time.Time `gorm:"column:released_at" json:"released_at,omitempty"`
	CreatedAt           time.Time  `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (CouponUsage) TableName() string { return "coupon_usages" }

// ChargeCard 充值卡（卡密只存哈希）。
type ChargeCard struct {
	ID           int64      `gorm:"column:id;primaryKey" json:"id"`
	CardNo       string     `gorm:"column:card_no" json:"card_no"`
	BatchID      string     `gorm:"column:batch_id" json:"batch_id"`
	PasswordHash string     `gorm:"column:password_hash" json:"-"`
	Type         string     `gorm:"column:type" json:"type"`
	AmountMinor  int64      `gorm:"column:amount_minor" json:"amount_minor"`
	Points       int64      `gorm:"column:points" json:"points"`
	VIPLevel     int16      `gorm:"column:vip_level" json:"vip_level"`
	VIPDays      int        `gorm:"column:vip_days" json:"vip_days"`
	Status       string     `gorm:"column:status" json:"status"`
	UsedBy       int64      `gorm:"column:used_by" json:"used_by"`
	UsedAt       *time.Time `gorm:"column:used_at" json:"used_at,omitempty"`
	ExpiresAt    *time.Time `gorm:"column:expires_at" json:"expires_at,omitempty"`
	Note         string     `gorm:"column:note" json:"note"`
	CreatedBy    int64      `gorm:"column:created_by" json:"created_by"`
	CreatedAt    time.Time  `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (ChargeCard) TableName() string { return "charge_cards" }

// InviteCode 邀请码。
type InviteCode struct {
	ID        int64      `gorm:"column:id;primaryKey" json:"id"`
	Code      string     `gorm:"column:code" json:"code"`
	BatchID   string     `gorm:"column:batch_id" json:"batch_id"`
	Remark    string     `gorm:"column:remark" json:"remark"`
	Rewards   JSONMap    `gorm:"column:rewards;type:jsonb" json:"rewards"`
	MaxUses   int        `gorm:"column:max_uses" json:"max_uses"`
	UsedCount int        `gorm:"column:used_count" json:"used_count"`
	Status    string     `gorm:"column:status" json:"status"`
	ExpiresAt *time.Time `gorm:"column:expires_at" json:"expires_at,omitempty"`
	CreatedBy int64      `gorm:"column:created_by" json:"created_by"`
	CreatedAt time.Time  `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (InviteCode) TableName() string { return "invite_codes" }

// InviteUsage 邀请码使用记录。
type InviteUsage struct {
	ID     int64     `gorm:"column:id;primaryKey" json:"id"`
	CodeID int64     `gorm:"column:code_id" json:"code_id"`
	UserID int64     `gorm:"column:user_id" json:"user_id"`
	UsedAt time.Time `gorm:"column:used_at" json:"used_at"`
}

// TableName 固定表名。
func (InviteUsage) TableName() string { return "invite_usages" }

// Refund 退款记录。
type Refund struct {
	ID               int64     `gorm:"column:id;primaryKey" json:"id"`
	OrderNumber      string    `gorm:"column:order_number" json:"order_number"`
	AmountMinor      int64     `gorm:"column:amount_minor" json:"amount_minor"`
	Reason           string    `gorm:"column:reason" json:"reason"`
	OperatorID       int64     `gorm:"column:operator_id" json:"operator_id"`
	ProviderRefundID string    `gorm:"column:provider_refund_id" json:"provider_refund_id"`
	Status           string    `gorm:"column:status" json:"status"`
	CreatedAt        time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Refund) TableName() string { return "refunds" }
