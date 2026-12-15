package coupon

import (
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// normalizeCode 券码统一大写去空白，作为查库与写入口径。
func normalizeCode(code string) string { return strings.ToUpper(strings.TrimSpace(code)) }

// computeDiscount 按券类型计算优惠金额（最小单位）。
//
//   - fixed：直接取券面额；
//   - percent：floor(amount*value/100)，超过 max_discount_minor 时封顶（0 表示不限）；
//   - 最终优惠不超过 amount-1，保证订单最低实付 1 分；amount<=1 直接报错。
func computeDiscount(amount int64, c *payment.Coupon) (int64, error) {
	if amount <= 1 {
		return 0, httpx.BadRequest("coupon_amount_too_low", "订单金额过低，无法使用优惠券")
	}
	var discount int64
	switch c.Type {
	case payment.TypeFixed:
		discount = c.Value
	case payment.TypePercent:
		discount = amount * c.Value / 100
		if c.MaxDiscountMinor > 0 && discount > c.MaxDiscountMinor {
			discount = c.MaxDiscountMinor
		}
	default:
		return 0, httpx.BadRequest("coupon_not_applicable", "优惠券类型无效")
	}
	if discount > amount-1 {
		discount = amount - 1
	}
	if discount <= 0 {
		return 0, httpx.BadRequest("coupon_not_applicable", "该优惠券不可用于此订单")
	}
	return discount, nil
}

// meetsMinAmount 判断订单金额是否达到使用门槛。
func meetsMinAmount(amount, minAmount int64) bool { return amount >= minAmount }

// scopeProductTypes 解析 product_scope.product_types，兼容 []any 与 []string；空表示全部商品。
func scopeProductTypes(scope payment.JSONMap) []string {
	if scope == nil {
		return nil
	}
	raw, ok := scope["product_types"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return cleanStrings(v)
	case []any:
		out := make([]string, 0, len(v))
		for _, it := range v {
			if s, ok := it.(string); ok {
				out = append(out, s)
			}
		}
		return cleanStrings(out)
	}
	return nil
}

// cleanStrings 去空白并丢弃空串。
func cleanStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// scopeAllows 判断商品类型是否命中适用范围（空=全部）。
func scopeAllows(scope payment.JSONMap, productType string) bool {
	types := scopeProductTypes(scope)
	if len(types) == 0 {
		return true
	}
	for _, t := range types {
		if t == productType {
			return true
		}
	}
	return false
}
