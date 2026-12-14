package jobs

import (
	"context"

	"git.orabit.net/orabit/oranovel-api/internal/level"
)

// TaskLevelBadgeCheck 按指标检查并授予勋章。
//
// 10 分钟一次，与 level.BadgeCheckInterval 一致：同一个用户在节流窗口内
// 只会被真正评估一次，即时触发（发帖/回复/阅读）与这里重复调用都无副作用。
const TaskLevelBadgeCheck = "level:badge_check"

// badgeCheckBatch 是单次扫描的用户上限。每人一次节流查询 + 若干指标查询，
// 200 个用户远低于 asynq 的单任务超时。
const badgeCheckBatch = 200

// BadgeCheck 扫描节流窗口已过期的活跃用户，逐个检查勋章。
//
// 驱动源刻意是 users 而不是 user_levels：新注册、只阅读不发言的读者不会有
// user_levels 行，只查后者会永远漏掉他们。CheckBadges 首次调用时会补插行。
func BadgeCheck(ctx context.Context, d Deps) (int, error) {
	if d.Levels == nil || d.DB == nil {
		return 0, nil
	}
	// 节流时长取自核心包的常量，避免 SQL 里的 interval 与 Go 里的判断漂移。
	cutoff := d.DB.NowFunc().Add(-level.BadgeCheckInterval)
	var ids []int64
	if err := d.DB.WithContext(ctx).Raw(`
		SELECT u.id
		FROM users u
		LEFT JOIN user_levels ul ON ul.user_id = u.id
		WHERE u.deleted_at IS NULL AND u.status = 'active'
		  AND (ul.badge_checked_at IS NULL OR ul.badge_checked_at < ?)
		ORDER BY ul.badge_checked_at NULLS FIRST
		LIMIT ?`, cutoff, badgeCheckBatch).Scan(&ids).Error; err != nil {
		return 0, err
	}
	checked := 0
	for _, uid := range ids {
		if _, err := d.Levels.CheckBadges(ctx, uid); err != nil {
			// 单个用户失败不中断这一轮：下一个节流窗口会重新覆盖到他。
			d.Log.Warn("勋章检查失败", "user_id", uid, "err", err)
			continue
		}
		checked++
	}
	return checked, nil
}
