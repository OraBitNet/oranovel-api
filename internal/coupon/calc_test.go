package coupon

import (
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// TestComputeDiscountFixed 固定面额：直接抵扣券面额。
func TestComputeDiscountFixed(t *testing.T) {
	c := &payment.Coupon{Type: payment.TypeFixed, Value: 500}
	d, err := computeDiscount(2000, c)
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	if d != 500 {
		t.Fatalf("优惠 = %d, want 500", d)
	}
}

// TestComputeDiscountFixedCapped 固定面额超过订单时封顶为 amount-1（最低实付 1 分）。
func TestComputeDiscountFixedCapped(t *testing.T) {
	c := &payment.Coupon{Type: payment.TypeFixed, Value: 5000}
	d, err := computeDiscount(2000, c)
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	if d != 1999 {
		t.Fatalf("优惠 = %d, want 1999（amount-1）", d)
	}
}

// TestComputeDiscountPercentFloor 折扣：floor(amount*value/100)。
func TestComputeDiscountPercentFloor(t *testing.T) {
	c := &payment.Coupon{Type: payment.TypePercent, Value: 25}
	d, err := computeDiscount(1999, c) // 1999*25/100 = 499.75 → 499
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	if d != 499 {
		t.Fatalf("优惠 = %d, want 499", d)
	}
}

// TestComputeDiscountPercentMaxCap 折扣受 max_discount_minor 上限约束。
func TestComputeDiscountPercentMaxCap(t *testing.T) {
	c := &payment.Coupon{Type: payment.TypePercent, Value: 50, MaxDiscountMinor: 300}
	d, err := computeDiscount(2000, c) // 1000 封顶到 300
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	if d != 300 {
		t.Fatalf("优惠 = %d, want 300", d)
	}
}

// TestComputeDiscountPercentNoMax 上限为 0 表示不限。
func TestComputeDiscountPercentNoMax(t *testing.T) {
	c := &payment.Coupon{Type: payment.TypePercent, Value: 50}
	d, err := computeDiscount(2000, c)
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	if d != 1000 {
		t.Fatalf("优惠 = %d, want 1000", d)
	}
}

// TestComputeDiscountMinPay 最低实付 1 分：100% 折扣也只能减到 amount-1。
func TestComputeDiscountMinPay(t *testing.T) {
	c := &payment.Coupon{Type: payment.TypePercent, Value: 100}
	d, err := computeDiscount(100, c)
	if err != nil {
		t.Fatalf("错误: %v", err)
	}
	if d != 99 {
		t.Fatalf("优惠 = %d, want 99（amount-1）", d)
	}
}

// TestComputeDiscountAmountTooLow amount<=1 一律报错。
func TestComputeDiscountAmountTooLow(t *testing.T) {
	c := &payment.Coupon{Type: payment.TypeFixed, Value: 100}
	for _, amount := range []int64{0, 1} {
		if _, err := computeDiscount(amount, c); err == nil {
			t.Fatalf("amount=%d 应报错", amount)
		}
	}
}

// TestMeetsMinAmount 门槛判断。
func TestMeetsMinAmount(t *testing.T) {
	if !meetsMinAmount(1000, 1000) {
		t.Fatal("等于门槛应通过")
	}
	if meetsMinAmount(999, 1000) {
		t.Fatal("低于门槛应拒绝")
	}
	if !meetsMinAmount(1, 0) {
		t.Fatal("门槛为 0 时任意金额都应通过")
	}
}

// TestScopeAllows 产品范围解析：空=全部，兼容 []any 与 []string。
func TestScopeAllows(t *testing.T) {
	if !scopeAllows(payment.JSONMap{}, payment.ProductRecharge) {
		t.Fatal("空范围应允许全部商品")
	}
	if !scopeAllows(nil, payment.ProductVIP) {
		t.Fatal("nil 范围应允许全部商品")
	}
	anyScope := payment.JSONMap{"product_types": []any{"recharge", "vip"}}
	if !scopeAllows(anyScope, payment.ProductVIP) {
		t.Fatal("[]any 中 vip 应命中")
	}
	if scopeAllows(anyScope, payment.ProductColumn) {
		t.Fatal("column 不应命中")
	}
	strScope := payment.JSONMap{"product_types": []string{"recharge"}}
	if !scopeAllows(strScope, payment.ProductRecharge) {
		t.Fatal("[]string 应可解析")
	}
	if scopeAllows(strScope, payment.ProductVIP) {
		t.Fatal("vip 不应命中 []string{recharge}")
	}
}
