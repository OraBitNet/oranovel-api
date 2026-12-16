package jobs

import (
	"context"

	"git.orabit.net/orabit/oranovel-api/internal/leaderboard"
)

// 阶段 9 的定时任务名。
const (
	// TaskContestStreakScan 扫描征文全勤（每天凌晨按站点时区判定）。
	TaskContestStreakScan = "campaign:contest_scan"
	// TaskRepairClaimGrants 补发停在 grant_pending 的活动奖励。
	TaskRepairClaimGrants = "campaign:claim_repair"
	// TaskCampaignProgressFlush 把活动进度的 Redis 热计数批量落库（每分钟一次）。
	TaskCampaignProgressFlush = "campaign:progress_flush"
	// TaskRebuildRising 重算新书飙升榜。
	TaskRebuildRising = "leaderboard:rising"
	// TaskRebuildCreator 重算作家创作榜。
	TaskRebuildCreator = "leaderboard:creator"
	// TaskRebuildRating 重算硬核口碑榜。
	TaskRebuildRating = "leaderboard:rating"
)

// 单次执行上限。
const (
	repairClaimBatch = 200
)

// ContestStreakScan 执行一轮征文扫描。
//
// 调度频率是每小时，但内部只在站点本地时间 00:00–00:59 生效：这样既不依赖
// asynq 的时区支持，也不会因为一天跑多次重复累加（CAS 条件里包含
// last_update_date <> 当日，天然幂等）。
func ContestStreakScan(ctx context.Context, d Deps) (int, error) {
	if d.Campaign == nil {
		return 0, nil
	}
	if !d.Campaign.ShouldScanContestNow() {
		return 0, nil
	}
	res, err := d.Campaign.ScanContestStreaks(ctx)
	if err != nil {
		return 0, err
	}
	return res.Streaked, nil
}

// RepairClaimGrants 重放发奖失败的领奖记录。
func RepairClaimGrants(ctx context.Context, d Deps) (int, error) {
	if d.Campaign == nil {
		return 0, nil
	}
	return d.Campaign.RepairPendingGrants(ctx, repairClaimBatch)
}

// CampaignProgressFlush 把活动进度的 Redis 热计数批量落库，返回落库的指标行数。
func CampaignProgressFlush(ctx context.Context, d Deps) (int, error) {
	if d.Campaign == nil {
		return 0, nil
	}
	return d.Campaign.FlushProgress(ctx, 500)
}

// RebuildRising 重算新书飙升榜（三品类 × 四周期）。
func RebuildRising(ctx context.Context, d Deps) (int, error) {
	return rebuildBoard(ctx, d, leaderboard.BoardRising)
}

// RebuildCreator 重算作家创作榜。
func RebuildCreator(ctx context.Context, d Deps) (int, error) {
	return rebuildBoard(ctx, d, leaderboard.BoardCreator)
}

// RebuildRating 重算硬核口碑榜。
func RebuildRating(ctx context.Context, d Deps) (int, error) {
	return rebuildBoard(ctx, d, leaderboard.BoardRating)
}

// rebuildBoard 是三个离线榜任务的共用实现。
func rebuildBoard(ctx context.Context, d Deps, board leaderboard.Board) (int, error) {
	if d.Leaderboard == nil {
		return 0, nil
	}
	total := 0
	for _, m := range leaderboard.Medias {
		res, err := d.Leaderboard.RebuildOffline(ctx, board, m)
		total += len(res)
		if err != nil {
			// 一个品类失败不该中断另外两个：返回错误让 asynq 记录，
			// 下一轮仍会全量重算。
			d.Log.Warn("重算榜单失败", "board", board, "media", m, "err", err)
			return total, err
		}
	}
	return total, nil
}
