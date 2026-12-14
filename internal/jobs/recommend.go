package jobs

import "context"

// 赛马推荐模块的定时任务名。
const (
	// TaskEvaluateHorseRacing 每 6 小时重算赛马分并晋级/降级。
	TaskEvaluateHorseRacing = "recommend:evaluate_horse_racing"
	// TaskFlushRecommendCounters 把曝光/点击缓冲批量落库（每分钟）。
	TaskFlushRecommendCounters = "recommend:flush_counters"
	// TaskFlushRecommendTaste 把兴趣画像缓冲批量落库。
	TaskFlushRecommendTaste = "recommend:flush_taste"
	// TaskRebuildCoRead 重建「读过本书的人还读了」共读缓存（每日）。
	TaskRebuildCoRead = "recommend:collab_rebuild"
)

// 单次执行上限。
const (
	recommendFlushBatch = 500
	recommendTasteBatch = 200
)

// EvaluateHorseRacing 执行一轮赛马评估。
func EvaluateHorseRacing(ctx context.Context, d Deps) (int, error) {
	if d.Recommend == nil {
		return 0, nil
	}
	return d.Recommend.Evaluate(ctx)
}

// FlushRecommendCounters 落库曝光/点击计数。
func FlushRecommendCounters(ctx context.Context, d Deps) (int, error) {
	if d.Recommend == nil {
		return 0, nil
	}
	return d.Recommend.FlushCounters(ctx, recommendFlushBatch)
}

// FlushRecommendTaste 落库兴趣画像缓冲。
func FlushRecommendTaste(ctx context.Context, d Deps) (int, error) {
	if d.Recommend == nil {
		return 0, nil
	}
	return d.Recommend.FlushTaste(ctx, recommendTasteBatch)
}

// RebuildCoReadCache 重建共读缓存。Redis 不可用时 Recommend 内部返回 0。
func RebuildCoReadCache(ctx context.Context, d Deps) (int, error) {
	if d.Recommend == nil {
		return 0, nil
	}
	return d.Recommend.BuildCoReadCache(ctx)
}
