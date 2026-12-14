// Package entitlement 维护订单授予的产品权益（entitlements 表）。
//
// 表是通用的「用户在某产品上的权益」记录，论坛的付费主题 / 付费版块靠它
// 判定解锁；独立成包，避免业务包之间互相依赖。
package entitlement

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Entitlement 对应 entitlements 表。
type Entitlement struct {
	ID          int64      `gorm:"column:id;primaryKey" json:"id"`
	UserID      int64      `gorm:"column:user_id" json:"user_id"`
	ProductType string     `gorm:"column:product_type" json:"product_type"`
	ProductID   int64      `gorm:"column:product_id" json:"product_id"`
	OrderNumber string     `gorm:"column:order_number" json:"order_number"`
	GrantedAt   time.Time  `gorm:"column:granted_at" json:"granted_at"`
	RevokedAt   *time.Time `gorm:"column:revoked_at" json:"revoked_at,omitempty"`
}

// TableName 固定表名。
func (Entitlement) TableName() string { return "entitlements" }

// Grant 在订单支付成功时授予权益（幂等）。
func Grant(tx *gorm.DB, userID int64, productType string, productID int64, orderNumber string) error {
	return tx.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&Entitlement{
			UserID: userID, ProductType: productType, ProductID: productID,
			OrderNumber: orderNumber, GrantedAt: time.Now().UTC(),
		}).Error
}

// Revoke 在退款时收回权益。
func Revoke(tx *gorm.DB, orderNumber string) error {
	return tx.Model(&Entitlement{}).
		Where("order_number = ? AND revoked_at IS NULL", orderNumber).
		Update("revoked_at", time.Now().UTC()).Error
}

// Has 查询指定产品类型的有效权益。
func Has(ctx context.Context, db *gorm.DB, userID int64, productType string, productID int64) (bool, error) {
	var n int64
	err := db.WithContext(ctx).Model(&Entitlement{}).
		Where("user_id = ? AND product_type = ? AND product_id = ? AND revoked_at IS NULL",
			userID, productType, productID).
		Count(&n).Error
	return err == nil && n > 0, err
}
