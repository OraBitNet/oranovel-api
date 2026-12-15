package coupon

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
)

// 确保 Service 实现支付层的优惠券挂载接口。
var _ payment.DiscountProvider = (*Service)(nil)

// validateCoupon 校验券可用性并试算优惠金额。lock=true 时对券行加锁（下单预留）。
func (s *Service) validateCoupon(ctx context.Context, db *gorm.DB, code string, userID int64,
	productType string, amount int64, lock bool) (*payment.Coupon, int64, error) {
	if code == "" {
		return nil, 0, httpx.BadRequest("coupon_not_found", "请填写优惠券码")
	}
	q := db.WithContext(ctx)
	if lock {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var c payment.Coupon
	if err := q.Where("code = ?", code).Take(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, 0, httpx.BadRequest("coupon_not_found", "优惠券不存在")
		}
		return nil, 0, err
	}
	if c.Status != payment.StatusActive {
		return nil, 0, httpx.BadRequest("coupon_disabled", "该优惠券已停用")
	}
	now := time.Now().UTC()
	if c.ExpiresAt != nil && !c.ExpiresAt.After(now) {
		return nil, 0, httpx.BadRequest("coupon_expired", "该优惠券已过期")
	}
	if !scopeAllows(c.ProductScope, productType) {
		return nil, 0, httpx.BadRequest("coupon_not_applicable", "该优惠券不适用于当前商品")
	}
	if !meetsMinAmount(amount, c.MinAmountMinor) {
		return nil, 0, httpx.BadRequest("coupon_min_amount", "未达到使用门槛")
	}
	if c.UsageLimit > 0 && c.UsedCount >= c.UsageLimit {
		return nil, 0, httpx.BadRequest("coupon_exhausted", "该优惠券已领完")
	}
	if c.PerUserLimit > 0 {
		var used int64
		if err := db.WithContext(ctx).Model(&payment.CouponUsage{}).
			Where("coupon_id = ? AND user_id = ? AND status IN ?", c.ID, userID,
				[]string{payment.CouponUsageStatusReserved, payment.CouponUsageStatusUsed}).
			Count(&used).Error; err != nil {
			return nil, 0, err
		}
		if used >= int64(c.PerUserLimit) {
			return nil, 0, httpx.BadRequest("coupon_user_limit", "您已使用过该优惠券")
		}
	}
	discount, err := computeDiscount(amount, &c)
	if err != nil {
		return nil, 0, err
	}
	return &c, discount, nil
}

// Reserve 在订单事务内预留优惠券：锁定券行、校验、写核销记录、占用次数。
func (s *Service) Reserve(ctx context.Context, tx *gorm.DB, in payment.DiscountInput) (*payment.DiscountResult, error) {
	code := normalizeCode(in.CouponCode)
	c, discount, err := s.validateCoupon(ctx, tx, code, in.UserID, in.ProductType, in.OriginalAmountMinor, true)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	usage := &payment.CouponUsage{
		CouponID: c.ID, CouponCode: c.Code, UserID: in.UserID, OrderNumber: in.OrderNumber,
		OriginalAmountMinor: in.OriginalAmountMinor, DiscountMinor: discount,
		Status: payment.CouponUsageStatusReserved, CreatedAt: now,
	}
	if err := tx.WithContext(ctx).Create(usage).Error; err != nil {
		return nil, err
	}
	if err := tx.WithContext(ctx).Model(&payment.Coupon{}).
		Where("id = ?", c.ID).Update("used_count", gorm.Expr("used_count + 1")).Error; err != nil {
		return nil, err
	}
	return &payment.DiscountResult{
		CouponID: c.ID, CouponCode: c.Code, Title: c.Title,
		DiscountMinor: discount, AmountMinor: in.OriginalAmountMinor - discount,
	}, nil
}

// Confirm 把该订单的占用记录置为已使用。
func (s *Service) Confirm(ctx context.Context, tx *gorm.DB, order *payment.Order) error {
	if order == nil || order.OrderNumber == "" {
		return nil
	}
	return tx.WithContext(ctx).Model(&payment.CouponUsage{}).
		Where("order_number = ? AND status = ?", order.OrderNumber, payment.CouponUsageStatusReserved).
		Update("status", payment.CouponUsageStatusUsed).Error
}

// Release 释放该订单占用的优惠券（幂等）：记录置为已释放并回退次数。
func (s *Service) Release(ctx context.Context, tx *gorm.DB, order *payment.Order) error {
	if order == nil || order.OrderNumber == "" {
		return nil
	}
	var usage payment.CouponUsage
	err := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("order_number = ?", order.OrderNumber).Take(&usage).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if usage.Status == payment.CouponUsageStatusReleased {
		return nil
	}
	now := time.Now().UTC()
	if err := tx.WithContext(ctx).Model(&payment.CouponUsage{}).
		Where("id = ? AND status <> ?", usage.ID, payment.CouponUsageStatusReleased).
		Updates(map[string]any{"status": payment.CouponUsageStatusReleased, "released_at": now}).Error; err != nil {
		return err
	}
	return tx.WithContext(ctx).Model(&payment.Coupon{}).
		Where("id = ?", usage.CouponID).
		Update("used_count", gorm.Expr("GREATEST(used_count - 1, 0)")).Error
}

// PreviewInput 优惠预览入参。
type PreviewInput struct {
	Code        string
	ProductType string
	AmountMinor int64
}

// PreviewResult 优惠预览结果，金额同时给出最小单位与展示字符串。
type PreviewResult struct {
	Coupon struct {
		Code  string `json:"code"`
		Title string `json:"title"`
	} `json:"coupon"`
	DiscountMinor int64  `json:"discount_minor"`
	Discount      string `json:"discount"`
	AmountMinor   int64  `json:"amount_minor"`
	Amount        string `json:"amount"`
}

// Preview 只读校验并试算优惠，不占用券次数。
func (s *Service) Preview(ctx context.Context, userID int64, in PreviewInput) (*PreviewResult, error) {
	code := normalizeCode(in.Code)
	c, discount, err := s.validateCoupon(ctx, s.db, code, userID, in.ProductType, in.AmountMinor, false)
	if err != nil {
		return nil, err
	}
	out := &PreviewResult{
		DiscountMinor: discount,
		Discount:      money.FormatDecimal(discount),
		AmountMinor:   in.AmountMinor - discount,
		Amount:        money.FormatDecimal(in.AmountMinor - discount),
	}
	out.Coupon.Code = c.Code
	out.Coupon.Title = c.Title
	return out, nil
}
