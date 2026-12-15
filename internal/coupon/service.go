// Package coupon 实现优惠券的预留 / 确认 / 释放、后台管理与用户预览。
//
// 它是 payment.DiscountProvider 的实现：支付层在下单事务内调用 Reserve 锁定券并
// 落核销记录，支付成功调 Confirm，关单 / 超时 / 退款调 Release 回退次数。
package coupon

import (
	"log/slog"

	"gorm.io/gorm"
)

// Service 优惠券服务。只持数据库与日志，无其它可变状态。
type Service struct {
	db  *gorm.DB
	log *slog.Logger
}

// NewService 构造优惠券服务。
func NewService(db *gorm.DB, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{db: db, log: log}
}
