package jobs

import (
	"context"

	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
)

// 小说的定时任务。
const (
	// TaskScheduledPublish 把到点的定时章节转正。30 秒一次：既保证「准点」的
	// 体感（最多晚 30 秒上线），又不会把 worker 压满。
	TaskScheduledPublish = "novel:scheduled_publish"
	// TaskFlashFreeRefresh 重建 L1 限免的 Redis 缓存。60 秒一次意味着活动启停
	// 最多滞后一分钟；判定路径因此可以完全不碰数据库。
	TaskFlashFreeRefresh = "campaign:flash_free_refresh"
	// TaskSettleUrgeStakes 结算到点的催更悬赏（达标分账 / 未达标退款）。
	TaskSettleUrgeStakes = "novel:urge_settle"
	// TaskReadFlush 把阅读心跳缓冲批量刷入 novel_chapter_reads。
	TaskReadFlush = "novel:read_flush"
	// TaskTTSGenerate 处理待合成的章节音频。
	TaskTTSGenerate = "novel:tts_generate"
	// TaskDeleteSweep 扫描到期的删除申请：自动清理或转入人工审核。
	TaskDeleteSweep = "novel:delete_sweep"
	// TaskTrafficFlush 把曝光/点击缓冲落库到 novel_book_traffic_daily。
	TaskTrafficFlush = "novel:traffic_flush"
)

// scheduledPublishBatch 是单次发布上限，避免一次任务跑太久拖住队列。
const scheduledPublishBatch = 50

// 单次任务的处理上限。
const (
	urgeSettleBatch  = 50
	readFlushBatch   = 500
	ttsGenerateBatch = 5
)

// ScheduledPublish 发布所有到点的定时章节。
//
// 幂等性由 SQL 的 CAS 保证：只有 status='scheduled' 且未过期的行会被选中，
// 两个 worker 并发执行时后到者用 FOR UPDATE SKIP LOCKED 直接跳过已占用的行。
func ScheduledPublish(ctx context.Context, d Deps) (int, error) {
	if d.Novel == nil {
		return 0, nil
	}
	return d.Novel.PublishScheduled(ctx, scheduledPublishBatch)
}

// FlashFreeRefresh 重建限免缓存。Redis 不可用时 Refresh 只读库不写缓存，
// 此时 IsInFlashFree 一律返回 false（保守不放行），不会误伤。
func FlashFreeRefresh(ctx context.Context, d Deps) (int, error) {
	if d.Flash == nil {
		return 0, nil
	}
	return d.Flash.Refresh(ctx)
}

// SettleUrgeStakes 结算到点的催更悬赏。
//
// 每个合约在自己的账本事务里结算，单笔失败不影响其它合约；
// 返回的是「已结算条数」（达标 + 退款），未结算的会保持 settling 等下一轮。
func SettleUrgeStakes(ctx context.Context, d Deps) (int, error) {
	if d.Novel == nil {
		return 0, nil
	}
	res, err := d.Novel.SettleUrgeStakes(ctx, urgeSettleBatch)
	if err != nil {
		return 0, err
	}
	if res.Deferred > 0 {
		d.Log.Warn("部分催更悬赏未能结算，将在下一轮重试", "deferred", res.Deferred)
	}
	return res.Fulfilled + res.Refunded, nil
}

// ReadFlush 刷阅读心跳缓冲。
func ReadFlush(ctx context.Context, d Deps) (int, error) {
	if d.Novel == nil {
		return 0, nil
	}
	n, users, err := d.Novel.FlushReadsWithUsers(ctx, readFlushBatch)
	if err != nil {
		return n, err
	}
	// 顺带检查勋章：小说的「已读章节 / 连续阅读天数」指标只有读者会产生，
	// 他们不经过论坛奖励路径。CheckBadges 自带 10 分钟节流，代价是一条 SELECT。
	if d.Levels != nil {
		for _, uid := range users {
			if _, err := d.Levels.CheckBadges(ctx, uid); err != nil {
				d.Log.Warn("阅读后勋章检查失败", "user_id", uid, "err", err)
			}
		}
	}
	return n, nil
}

// TrafficFlush 把曝光/点击缓冲落库。
//
// 一分钟一次：曝光是「看板数据」，晚一分钟不影响任何前台行为；
// 但积压太久会让 Redis 缓冲在跨天后难以归日，因此不能太懒。
func TrafficFlush(ctx context.Context, d Deps) (int, error) {
	if d.Novel == nil {
		return 0, nil
	}
	return d.Novel.FlushTraffic(ctx, 1000)
}

// TTSGenerate 处理待合成章节；未配置语音驱动时返回 0 而不是错误。
func TTSGenerate(ctx context.Context, d Deps) (int, error) {
	if d.Novel == nil || !d.Novel.TTSAvailable() {
		return 0, nil
	}
	return d.Novel.GeneratePendingTTS(ctx, ttsGenerateBatch)
}

// DeleteSweep 处理到期的删除申请。
//
// auto 模式：按后台配置清理正文/评论/阅读记录并软删除；
// manual_review 模式：只把到期项标记为待审核，等后台处理。
// 单次批量 100，避免一次任务耗时过长拖住队列。
func DeleteSweep(ctx context.Context, d Deps) (int, error) {
	if d.Novel == nil {
		return 0, nil
	}
	policy := novel.DeletePolicyFrom(ctx, d.GetSetting)
	return d.Novel.SweepDueDeletions(ctx, novel.DeleteQueueOptions{
		ManualReview: policy.ManualReview,
		Purge:        policy.Purge,
		Limit:        100,
	})
}

// 编译期确认 FlashStore 满足接口约定（避免字段类型漂移后才发现）。
var _ paywall.FlashFreeChecker = (*paywall.FlashStore)(nil)
