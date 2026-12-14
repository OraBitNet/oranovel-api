package payment

import (
	"context"
	"errors"
	"testing"

	"gorm.io/gorm"
)

// 按产品类型分派履约/冲正：注册过的类型优先，未注册回落到单履约器。
func TestRegisterProductDispatch(t *testing.T) {
	var fallbackFulfilled, fallbackReversed bool
	svc := NewService(Options{
		Fulfill: func(context.Context, *gorm.DB, *Order) error {
			fallbackFulfilled = true
			return nil
		},
		Reverse: func(context.Context, *gorm.DB, *Order) error {
			fallbackReversed = true
			return nil
		},
	})

	var subFulfilled, colReversed bool
	svc.RegisterProduct(ProductSubscription,
		func(context.Context, *gorm.DB, *Order) error { subFulfilled = true; return nil }, nil)
	svc.RegisterProduct(ProductColumn, nil,
		func(context.Context, *gorm.DB, *Order) error { colReversed = true; return nil })

	if !svc.HasProduct(ProductSubscription) || svc.HasProduct("unknown") {
		t.Fatalf("HasProduct 判定错误")
	}

	// 已注册类型：走专属履约器，不调用回落。
	if err := svc.fulfillFor(context.Background(), nil, &Order{ProductType: ProductSubscription}); err != nil {
		t.Fatalf("履约失败: %v", err)
	}
	if !subFulfilled || fallbackFulfilled {
		t.Fatalf("订阅履约分派错误 sub=%v fallback=%v", subFulfilled, fallbackFulfilled)
	}

	// 未注册类型：回落。
	if err := svc.fulfillFor(context.Background(), nil, &Order{ProductType: ProductRecharge}); err != nil {
		t.Fatalf("履约失败: %v", err)
	}
	if !fallbackFulfilled {
		t.Fatalf("未注册类型未回落到单履约器")
	}

	// 注册但未提供 reverse：该类型不做任何事，也不误用回落。
	fallbackReversed = false
	if err := svc.reverseFor(context.Background(), nil, &Order{ProductType: ProductColumn}); err != nil {
		t.Fatalf("冲正失败: %v", err)
	}
	if !colReversed || fallbackReversed {
		t.Fatalf("专栏冲正分派错误 col=%v fallback=%v", colReversed, fallbackReversed)
	}

	if err := svc.reverseFor(context.Background(), nil, &Order{ProductType: ProductVIP}); err != nil {
		t.Fatalf("冲正失败: %v", err)
	}
	if !fallbackReversed {
		t.Fatalf("未注册类型未回落到单冲正器")
	}
}

// nil 履约器与未知类型都不应 panic 或报错。
func TestFulfillForNoHooks(t *testing.T) {
	svc := NewService(Options{})
	if err := svc.fulfillFor(context.Background(), nil, &Order{ProductType: ProductVIP}); err != nil {
		t.Fatalf("空履约器应无错: %v", err)
	}
	if err := svc.reverseFor(context.Background(), nil, &Order{ProductType: ProductVIP}); err != nil {
		t.Fatalf("空冲正器应无错: %v", err)
	}
}

// 履约器返回错误时必须向上传播（保证订单事务回滚）。
func TestFulfillForPropagatesError(t *testing.T) {
	want := errors.New("boom")
	svc := NewService(Options{})
	svc.RegisterProduct(ProductSubscription, func(context.Context, *gorm.DB, *Order) error { return want }, nil)
	if err := svc.fulfillFor(context.Background(), nil, &Order{ProductType: ProductSubscription}); !errors.Is(err, want) {
		t.Fatalf("错误未传播: %v", err)
	}
}
