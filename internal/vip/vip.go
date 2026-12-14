// Package vip 提供「读取用户有效 VIP 等级」的唯一 SQL 实现。
//
// membership.Service.Level 面向业务层（持有订单/账本依赖），本包的 Level 只依赖
// *gorm.DB，供 revenue / affiliate 这类只需要一个数字的包使用，避免它们反向依赖
// 会员业务包（会员业务依赖订单与账本，反向依赖会形成环）。
package vip

import (
	"context"

	"gorm.io/gorm"
)

// Level 返回用户当前有效 VIP 等级；未开通或已过期返回 0。
func Level(ctx context.Context, db *gorm.DB, userID int64) int {
	if db == nil || userID <= 0 {
		return 0
	}
	var level int
	_ = db.WithContext(ctx).Raw(
		"SELECT COALESCE(level,0) FROM user_memberships WHERE user_id = ? AND level > 0 AND (expires_at IS NULL OR expires_at > now())",
		userID).Scan(&level).Error
	return level
}
