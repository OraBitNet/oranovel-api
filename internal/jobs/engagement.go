package jobs

import "context"

// TaskHistoryFlush 把 Redis 中的历史足迹写缓冲批量刷入 PostgreSQL。
const TaskHistoryFlush = "engagement:history-flush"

// HistoryFlush 由调度器每 30 秒调用。
//
// 幂等性：即使上一轮尚未完成（多实例并发），重复 upsert 同一行会被
// ON CONFLICT 吸收；缓冲的清理用 Lua 比较后删除，不会误删冲刷期间的新写入。
func HistoryFlush(ctx context.Context, d Deps) (int, error) {
	if d.Engagement == nil {
		return 0, nil
	}
	n, err := d.Engagement.Flush(ctx, 500)
	if err != nil {
		return n, err
	}
	if n > 0 {
		d.Log.Info("已刷新历史足迹缓冲", "count", n)
	}
	return n, nil
}
