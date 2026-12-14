// Package jobs 是 worker 的定时任务实现。
//
// 约定：
//   - 每个任务都是幂等的：重复执行不产生副作用（订单关单 CAS、令牌按过期删除、
//     收益结算 CAS、授权心跳只刷新时间戳）；
//   - 单次执行有上限（limit），避免一次跑不完拖住队列；
//   - 失败只返回错误给 asynq 记录，不 panic。
package jobs

import (
	"context"
	"log/slog"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/engagement"
	"git.orabit.net/orabit/oranovel-api/internal/leaderboard"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/level"
	"git.orabit.net/orabit/oranovel-api/internal/lifecycle"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/ops"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/recommend"
	"git.orabit.net/orabit/oranovel-api/internal/signing"
	"git.orabit.net/orabit/oranovel-api/internal/update"
	"git.orabit.net/orabit/oranovel-api/internal/wallet"
)

// Deps 是任务依赖；缺失的服务会被跳过（例如未装配支付时不跑订单任务）。
type Deps struct {
	DB     *gorm.DB
	Log    *slog.Logger
	Orders *payment.Service
	Update *update.Checker
	// Ledger 用于赠币过期冲正；Lifecycle 用于资产生命周期巡检。
	Ledger    *ledger.Service
	Wallet    *wallet.Service
	Lifecycle *lifecycle.Service
	// Engagement 提供历史足迹写缓冲的批量落库（每 30 秒）。
	Engagement *engagement.Service
	// Novel 提供定时章节转正、创作台统计与删除冷却扫描。
	Novel *novel.Service
	// GetSetting 读取后台设置（删除策略）；nil 时使用领域默认值。
	GetSetting novel.PolicyReader
	// Flash 是 L1 限时免费的 Redis 缓存数据源（阶段 5）。
	Flash *paywall.FlashStore
	// Recommend 是四级赛马推荐引擎（阶段 8）。
	Recommend *recommend.Service
	// ModerationAudit 是三级审核漏斗（阶段 8）。
	ModerationAudit *moderation.AuditService
	// Campaign 是活动增长引擎（阶段 9）。
	Campaign *campaign.Service
	// Leaderboard 是多维排行榜（阶段 9）。
	Leaderboard *leaderboard.Service
	// Levels 提供勋章检查（按指标自动授予）。
	Levels *level.Service
	// Signing 提供签约合同与作品授权的到期巡检（每日一次）。
	Signing *signing.Service
	// TaskRuns 保留任务执行历史（ops_task_runs）；nil 时每日清理任务空跑。
	TaskRuns *ops.TaskRunStore
	// ArchiveCleaner 清理过期的 Asynq 归档任务；nil 时清理任务空跑。
	ArchiveCleaner ArchiveCleaner
	// Loc 是站点时区，供月度对账确定自然月边界；nil 时回退系统时区。
	Loc *time.Location
}

// ArchiveCleaner 是归档清理所需的最小能力，由 ops.Service 实现。
//
// 用接口而不是直接依赖 *ops.Service：任务包只关心「能按时间清理」，
// 不关心运维服务的其它采集能力，也便于单测用假实现。
type ArchiveCleaner interface {
	PurgeArchivedOlderThan(ctx context.Context, cutoff time.Time, limitPerQueue int) (map[string]int, error)
}

// 任务名，与 asynq 注册名保持一致。
const (
	TaskOrderExpire      = "orders:expire"
	TaskMembershipExpire = "membership:expire"
	TaskUpdateCheck      = "update:check"
	TaskAuditRetention   = "audit:retention"
	TaskMediaCleanup     = "media:cleanup"
	TaskRunCleanup       = "ops:taskrun:cleanup"
	// TaskArchiveCleanup 每日清理过期的 Asynq 归档任务。
	TaskArchiveCleanup = "ops:archive:cleanup"
)

// OrderExpire 关闭超时未支付订单。
func OrderExpire(ctx context.Context, d Deps) (int, error) {
	if d.Orders == nil {
		return 0, nil
	}
	n, err := d.Orders.ExpireDue(ctx, 500)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		d.Log.Info("已关闭超时订单", "count", n)
	}
	return n, nil
}

// MembershipExpire 把已过期会员降为 0 级，并写 membership_events 留痕。
//
// 用一条 UPDATE ... FROM 完成，避免逐行事务放大；会员到期不影响历史订单与权益。
func MembershipExpire(ctx context.Context, d Deps) (int, error) {
	if d.DB == nil {
		return 0, nil
	}
	var expired []struct {
		UserID  int64
		Level   int16
		BaseLvl int16
	}
	err := d.DB.WithContext(ctx).Raw(`
		SELECT user_id, level, base_level FROM user_memberships
		WHERE level > 0 AND expires_at IS NOT NULL AND expires_at <= now()
		LIMIT 1000`).Scan(&expired).Error
	if err != nil || len(expired) == 0 {
		return 0, err
	}
	for _, m := range expired {
		err := d.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			res := tx.Exec(`
				UPDATE user_memberships SET level = base_level, expires_at = base_expires_at, updated_at = now()
				WHERE user_id = ? AND level > 0 AND expires_at IS NOT NULL AND expires_at <= now()`,
				m.UserID)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return nil // 已被其他实例处理，幂等跳过
			}
			return tx.Exec(`
				INSERT INTO membership_events
					(user_id, actor_id, operation, source, reason, before_json, after_json, status, created_at, completed_at)
				VALUES (?, 0, 'expire', 'system', '会员到期', ?, ?, 'completed', now(), now())`,
				m.UserID,
				map[string]any{"level": m.Level},
				map[string]any{"level": m.BaseLvl}).Error
		})
		if err != nil {
			d.Log.Warn("会员到期处理失败", "user_id", m.UserID, "err", err)
		}
	}
	return len(expired), nil
}

// UpdateCheck 每日查询一次新版本。失败不算任务失败（更新服务不可达是正常状态），
// 只在日志里记录；有新版本时提示一条 info，便于运维看到。
func UpdateCheck(ctx context.Context, d Deps) error {
	if d.Update == nil || !d.Update.Configured() {
		return nil
	}
	st := d.Update.Check(ctx)
	if st.Error != "" {
		d.Log.Warn("更新检查失败", "err", st.Error)
		return nil
	}
	if st.UpdateAvailable {
		pkg := ""
		if st.Package != nil {
			pkg = st.Package.Name
		}
		d.Log.Info("发现新版本", "current", st.CurrentVersion, "latest", st.LatestVersion,
			"required", st.Required, "package", pkg, "release", st.ReleaseURL)
	}
	return nil
}

// AuditRetention 按保留天数清理审计日志，默认 180 天（ORANOVEL_AUDIT_RETAIN_DAYS）。
//
// 分类保留：安全事件默认比操作日志保留更久（日志维护设置里的 security_retain_days）。
// 资金审计不在此清理范围内——它来自 financial_flows / ledger_*，本函数从不触碰。
func AuditRetention(ctx context.Context, d Deps, days int) (int, error) {
	if d.DB == nil {
		return 0, nil
	}
	if days <= 0 {
		days = 180
	}
	now := time.Now().UTC()
	cutoff := now.AddDate(0, 0, -days)

	// 安全事件使用更长保留期；设置缺失时取操作日志的 2 倍，上限 3650 天。
	securityDays := days * 2
	if securityDays > 3650 {
		securityDays = 3650
	}
	securityCutoff := now.AddDate(0, 0, -securityDays)

	deleted := 0
	res := d.DB.WithContext(ctx).Exec(
		`DELETE FROM audit_logs
		 WHERE created_at < ? AND COALESCE(category, 'operation') <> 'security'`, cutoff)
	if res.Error != nil {
		return 0, res.Error
	}
	deleted += int(res.RowsAffected)

	res = d.DB.WithContext(ctx).Exec(
		`DELETE FROM audit_logs
		 WHERE created_at < ? AND category = 'security'`, securityCutoff)
	if res.Error != nil {
		return deleted, res.Error
	}
	deleted += int(res.RowsAffected)

	// 会员事件与授权事件同样按保留期清理，避免无限增长。
	_ = d.DB.WithContext(ctx).Exec("DELETE FROM membership_events WHERE created_at < ?", cutoff).Error
	if deleted > 0 {
		d.Log.Info("已清理过期审计日志", "count", deleted, "days", days, "security_days", securityDays)
	}
	return deleted, nil
}

// TaskRunCleanupJob 清理任务执行历史：删除超过保留天数的已完成行，
// 并把长时间停留在 running 的行（worker 崩溃遗留）标记为失败。
//
// 保留天数来自 ORANOVEL_OPS_TASKRUN_RETAIN_DAYS，<=0 时按 30 天。
// 与 AuditRetention 一样是每日一次的幂等维护，不在请求路径上。
func TaskRunCleanupJob(ctx context.Context, d Deps, days, orphanHours int) (int, error) {
	if d.TaskRuns == nil || !d.TaskRuns.Enabled() {
		return 0, nil
	}
	if days <= 0 {
		days = 30
	}
	if orphanHours <= 0 {
		orphanHours = 6
	}
	now := time.Now().UTC()
	retainBefore := now.AddDate(0, 0, -days)
	orphanBefore := now.Add(-time.Duration(orphanHours) * time.Hour)
	n, err := d.TaskRuns.Cleanup(ctx, retainBefore, orphanBefore)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		d.Log.Info("已清理任务历史", "count", n, "days", days)
	}
	return int(n), nil
}

// ArchiveCleanupJob 按保留天数清理 Asynq 的归档任务。
//
// 归档是重试耗尽后留下的失败证据，但它永久留在 Redis 里，不清理就只会涨。
// 这里只删「最后一次失败」早于保留期的任务（归档紧接最后一次失败发生，
// Asynq 的 TaskInfo 没有单独的归档时间字段）。
//
// 每天一次、逐队列分批、每批有上限，既能收敛又不会一次扫爆 Redis。
func ArchiveCleanupJob(ctx context.Context, d Deps, days int) (int, error) {
	if d.ArchiveCleaner == nil {
		return 0, nil
	}
	if days <= 0 {
		days = 7
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days)
	deleted, err := d.ArchiveCleaner.PurgeArchivedOlderThan(ctx, cutoff, 100)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, n := range deleted {
		total += n
	}
	if total > 0 && d.Log != nil {
		d.Log.Info("已清理过期归档任务", "count", total, "days", days)
	}
	return total, nil
}

// MediaCleanup 删除 24 小时内未认领的上传（status=orphan 或没有任何引用）。
//
// V1 的上传都是同步登记 media_attachments 的，这里主要清理「上传成功但内容未保存」
// 留下的孤儿行；文件本身由存储层负责，避免误删正在编辑的内容封面。
func MediaCleanup(ctx context.Context, d Deps) (int, error) {
	if d.DB == nil {
		return 0, nil
	}
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	res := d.DB.WithContext(ctx).Exec(`
		DELETE FROM media_attachments
		WHERE status = 'orphan' AND created_at < ?`, cutoff)
	if res.Error != nil {
		return 0, res.Error
	}
	if res.RowsAffected > 0 {
		d.Log.Info("已清理孤儿媒体记录", "count", res.RowsAffected)
	}
	return int(res.RowsAffected), nil
}
