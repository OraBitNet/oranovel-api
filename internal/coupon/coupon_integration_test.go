//go:build integration

package coupon_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/coupon"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

func newService(t *testing.T, db *gorm.DB) *coupon.Service {
	t.Helper()
	return coupon.NewService(db, nil)
}

// cleanup 清空本测试涉及的三张表（testdb 的默认 truncate 列表不含它们）。
func cleanup(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec("TRUNCATE TABLE coupon_usages, coupons, orders RESTART IDENTITY CASCADE").Error; err != nil {
		t.Fatalf("清理历史数据失败: %v", err)
	}
}

func reserve(t *testing.T, db *gorm.DB, svc *coupon.Service, userID int64, code, orderNumber string, amount int64) *payment.DiscountResult {
	t.Helper()
	var res *payment.DiscountResult
	err := db.Transaction(func(tx *gorm.DB) error {
		r, e := svc.Reserve(context.Background(), tx, payment.DiscountInput{
			UserID: userID, CouponCode: code, ProductType: payment.ProductRecharge,
			OrderNumber: orderNumber, OriginalAmountMinor: amount,
		})
		res = r
		return e
	})
	if err != nil {
		t.Fatalf("Reserve 失败: %v", err)
	}
	return res
}

// TestReserveConfirmReleaseFlow 覆盖创建→预留→确认→退款释放，used_count 回到 0。
func TestReserveConfirmReleaseFlow(t *testing.T) {
	db := testdb.Start(t)
	cleanup(t, db)
	svc := newService(t, db)
	ctx := context.Background()

	c, err := svc.Create(ctx, coupon.CouponInput{
		Title: "满十减五", Type: payment.TypeFixed, Value: 500, MinAmountMinor: 1000,
	}, 1)
	if err != nil {
		t.Fatalf("创建券失败: %v", err)
	}

	res := reserve(t, db, svc, 7, c.Code, "ORDER-FLOW-1", 2000)
	if res.DiscountMinor != 500 || res.AmountMinor != 1500 {
		t.Fatalf("预留结果 = %+v, want discount 500 amount 1500", res)
	}
	var afterReserve payment.Coupon
	db.Where("id = ?", c.ID).Take(&afterReserve)
	if afterReserve.UsedCount != 1 {
		t.Fatalf("预留后 used_count = %d, want 1", afterReserve.UsedCount)
	}

	order := &payment.Order{OrderNumber: "ORDER-FLOW-1", CouponID: c.ID, CouponCode: c.Code}
	if err := db.Transaction(func(tx *gorm.DB) error { return svc.Confirm(ctx, tx, order) }); err != nil {
		t.Fatalf("Confirm 失败: %v", err)
	}
	var usage payment.CouponUsage
	db.Where("order_number = ?", "ORDER-FLOW-1").Take(&usage)
	if usage.Status != payment.CouponUsageStatusUsed {
		t.Fatalf("确认后状态 = %s, want used", usage.Status)
	}

	// 退款释放
	if err := db.Transaction(func(tx *gorm.DB) error { return svc.Release(ctx, tx, order) }); err != nil {
		t.Fatalf("Release 失败: %v", err)
	}
	var afterRelease payment.Coupon
	db.Where("id = ?", c.ID).Take(&afterRelease)
	if afterRelease.UsedCount != 0 {
		t.Fatalf("释放后 used_count = %d, want 0", afterRelease.UsedCount)
	}
	db.Where("order_number = ?", "ORDER-FLOW-1").Take(&usage)
	if usage.Status != payment.CouponUsageStatusReleased {
		t.Fatalf("释放后状态 = %s, want released", usage.Status)
	}

	// 幂等：再次 Release 不应把 used_count 减成负数。
	if err := db.Transaction(func(tx *gorm.DB) error { return svc.Release(ctx, tx, order) }); err != nil {
		t.Fatalf("二次 Release 失败: %v", err)
	}
	db.Where("id = ?", c.ID).Take(&afterRelease)
	if afterRelease.UsedCount != 0 {
		t.Fatalf("二次释放后 used_count = %d, want 0", afterRelease.UsedCount)
	}
}

// TestPerUserLimit 单用户次数限制。
func TestPerUserLimit(t *testing.T) {
	db := testdb.Start(t)
	cleanup(t, db)
	svc := newService(t, db)
	ctx := context.Background()

	c, err := svc.Create(ctx, coupon.CouponInput{
		Title: "单用户限一次", Type: payment.TypeFixed, Value: 100,
		UsageLimit: 10, PerUserLimit: 1,
	}, 1)
	if err != nil {
		t.Fatalf("创建券失败: %v", err)
	}

	reserve(t, db, svc, 5, c.Code, "ORDER-PU-1", 2000)

	var res *payment.DiscountResult
	err = db.Transaction(func(tx *gorm.DB) error {
		r, e := svc.Reserve(ctx, tx, payment.DiscountInput{
			UserID: 5, CouponCode: c.Code, ProductType: payment.ProductRecharge,
			OrderNumber: "ORDER-PU-2", OriginalAmountMinor: 2000,
		})
		res = r
		return e
	})
	if err == nil {
		t.Fatalf("同一用户第二次使用应被拒绝, got %+v", res)
	}
	var ae *httpx.APIError
	if !errors.As(err, &ae) || ae.Code != "coupon_user_limit" {
		t.Fatalf("错误码 = %v, want coupon_user_limit", err)
	}
}

// TestExpiredAndDisabledRejected 过期与停用券应被拒绝。
func TestExpiredAndDisabledRejected(t *testing.T) {
	db := testdb.Start(t)
	cleanup(t, db)
	svc := newService(t, db)
	ctx := context.Background()

	past := time.Now().Add(-time.Hour)
	expired, err := svc.Create(ctx, coupon.CouponInput{
		Title: "过期券", Type: payment.TypeFixed, Value: 100, ExpiresAt: &past,
	}, 1)
	if err != nil {
		t.Fatalf("创建过期券失败: %v", err)
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		_, e := svc.Reserve(ctx, tx, payment.DiscountInput{
			UserID: 1, CouponCode: expired.Code, ProductType: payment.ProductRecharge,
			OrderNumber: "ORDER-EXP-1", OriginalAmountMinor: 2000,
		})
		return e
	})
	var ae *httpx.APIError
	if !errors.As(err, &ae) || ae.Code != "coupon_expired" {
		t.Fatalf("过期券错误码 = %v, want coupon_expired", err)
	}

	disabled, err := svc.Create(ctx, coupon.CouponInput{
		Title: "待停用", Type: payment.TypeFixed, Value: 100,
	}, 1)
	if err != nil {
		t.Fatalf("创建券失败: %v", err)
	}
	if _, err := svc.SetStatus(ctx, disabled.ID, payment.StatusDisabled); err != nil {
		t.Fatalf("停用失败: %v", err)
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		_, e := svc.Reserve(ctx, tx, payment.DiscountInput{
			UserID: 1, CouponCode: disabled.Code, ProductType: payment.ProductRecharge,
			OrderNumber: "ORDER-DIS-1", OriginalAmountMinor: 2000,
		})
		return e
	})
	if !errors.As(err, &ae) || ae.Code != "coupon_disabled" {
		t.Fatalf("停用券错误码 = %v, want coupon_disabled", err)
	}
}
