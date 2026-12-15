package payment

import (
	"testing"
)

// TestOrderOriginalAmountFallback 覆盖 orderView 金额回退：无券（原价为 0）时
// 原价必须回落实付金额，有券时原价与优惠各自独立。
func TestOrderOriginalAmountFallback(t *testing.T) {
	// 无券：原价字段为 0，回落到实付。
	noCoupon := &Order{AmountMinor: 2000}
	if got := noCoupon.OriginalAmount(); got != "20.00" {
		t.Fatalf("无券原价 = %s, want 20.00", got)
	}
	if got := noCoupon.DiscountAmount(); got != "0.00" {
		t.Fatalf("无券优惠 = %s, want 0.00", got)
	}
	if got := noCoupon.OriginalAmountMinorValue(); got != 2000 {
		t.Fatalf("无券原价最小单位 = %d, want 2000", got)
	}

	// 有券：原价 2000，优惠 500，实付 1500。
	withCoupon := &Order{OriginalAmountMinor: 2000, DiscountMinor: 500, AmountMinor: 1500}
	if got := withCoupon.OriginalAmount(); got != "20.00" {
		t.Fatalf("有券原价 = %s, want 20.00", got)
	}
	if got := withCoupon.DiscountAmount(); got != "5.00" {
		t.Fatalf("有券优惠 = %s, want 5.00", got)
	}
	if got := withCoupon.Amount(); got != "15.00" {
		t.Fatalf("有券实付 = %s, want 15.00", got)
	}
}

// TestNormalizeCouponCode 券码归一化用于幂等比对。
func TestNormalizeCouponCode(t *testing.T) {
	if got := normalizeCouponCode("  abc-123 "); got != "ABC-123" {
		t.Fatalf("归一化结果 = %q, want ABC-123", got)
	}
}

// TestSameBusinessPayloadCoupon 幂等载荷比对需区分券码，并用原价作为金额口径。
func TestSameBusinessPayloadCoupon(t *testing.T) {
	in := CreateInput{
		UserID: 1, ProductType: ProductRecharge, ProductID: 0,
		AmountMinor: 2000, PaymentMethod: MethodMock,
	}
	// 用券订单：库里金额是折后价，比对必须用原价 2000。
	existing := &Order{
		UserID: 1, ProductType: ProductRecharge, ProductID: 0,
		OriginalAmountMinor: 2000, DiscountMinor: 500, AmountMinor: 1500,
		Currency: "CNY", PaymentMethod: MethodMock, CouponCode: "SAVE5",
	}
	if !sameBusinessPayload(existing, in, "CNY", "SAVE5") {
		t.Fatalf("相同券码应视为同一载荷")
	}
	if sameBusinessPayload(existing, in, "CNY", "OTHER") {
		t.Fatalf("不同券码不应视为同一载荷")
	}
	// 无券订单：原价字段为 0，回落实付后应匹配。
	plain := &Order{UserID: 1, ProductType: ProductRecharge, ProductID: 0,
		AmountMinor: 2000, Currency: "CNY", PaymentMethod: MethodMock}
	if !sameBusinessPayload(plain, in, "CNY", "") {
		t.Fatalf("无券订单应匹配无券请求")
	}
}
