package recommend

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// 曝光与点击的 Redis 写缓冲（铁律 6）。
//
// 区块渲染是前台最热的路径之一：每次首页/频道页渲染都会写一次曝光。
// 直接 UPDATE PostgreSQL 会让同一本书在一秒内产生成百上千次行锁竞争，
// 因此这里只做 HINCRBY + 脏标记，由 Asynq 每分钟批量落库。
//
// 冲刷用「比较后 HDEL」的 Lua：写库期间新产生的曝光值已经变大，
// 脚本比对快照值后才会删除，绝不吞掉并发写入。这与
// internal/novel/reads.go 的 readFlushLua 是同一套语义。

// counterFlushLua 在数据库写入成功后清理缓冲中的指定字段。
//
//	KEYS[1] = 计数器 HASH
//	ARGV[1..] = field, value 交替（冲刷开始时的快照值）
var counterFlushLua = redis.NewScript(`
local key = KEYS[1]
for i = 1, #ARGV, 2 do
  if redis.call('HGET', key, ARGV[i]) == ARGV[i+1] then
    redis.call('HDEL', key, ARGV[i])
  end
end
return 1
`)

// RecordImpressions 记录一次推荐区块的曝光。
//
// 只写 Redis；Redis 不可用时静默返回——曝光统计缺失可以接受，
// 区块渲染失败不可以接受。
func (s *Service) RecordImpressions(ctx context.Context, bookIDs []int64) {
	s.recordCounter(ctx, impBufKey, bookIDs)
}

// RecordClick 记录一次来自推荐区块的点击（书籍详情页 ?src=horse）。
func (s *Service) RecordClick(ctx context.Context, bookID int64) {
	s.recordCounter(ctx, clickBufKey, []int64{bookID})
}

func (s *Service) recordCounter(ctx context.Context, key string, bookIDs []int64) {
	if s == nil || s.rdb == nil || len(bookIDs) == 0 {
		return
	}
	pipe := s.rdb.TxPipeline()
	for _, id := range bookIDs {
		if id <= 0 {
			continue
		}
		pipe.HIncrBy(ctx, key, strconv.FormatInt(id, 10), 1)
	}
	pipe.Expire(ctx, key, counterTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		s.log.Warn("写推荐计数缓冲失败（下次轮询重试）", "key", key, "err", err)
	}
}

// FlushCounters 把曝光/点击缓冲批量写入内容池表，返回处理的书籍数。
//
// 曝光用 GREATEST(quota_remaining - n, 0) 做原子条件更新（铁律 4）：
//   - 并发冲刷（多 worker）时每个 value 只会被扣一次（Lua 比对快照）；
//   - 配额已被其它实例扣到 0 时不会再扣成负数；
//   - 配额为 0 的行不再累加曝光（投放已停止，计数无意义），
//     由评估任务晋级后重新注满配额再恢复统计。
//
// 点击**不**消耗配额：点击是曝光之后的行为，再扣一次会让剩余曝光
// 变成两倍速下降，运营看到的配额也会失真。
func (s *Service) FlushCounters(ctx context.Context, limit int) (int, error) {
	if s == nil || s.rdb == nil || s.db == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 500
	}
	n := 0
	for _, c := range []struct{ key, column string }{
		{impBufKey, "impressions_count"},
		{clickBufKey, "clicks_count"},
	} {
		done, err := s.flushOneCounter(ctx, c.key, c.column, limit)
		if err != nil {
			return n, err
		}
		n += done
	}
	return n, nil
}

func (s *Service) flushOneCounter(ctx context.Context, key, column string, limit int) (int, error) {
	vals, err := s.rdb.HGetAll(ctx, key).Result()
	if err != nil {
		return 0, err
	}
	if len(vals) == 0 {
		return 0, nil
	}

	type pending struct {
		field string
		id    int64
		delta int64
	}
	items := make([]pending, 0, len(vals))
	for field, raw := range vals {
		id, convErr := strconv.ParseInt(field, 10, 64)
		if convErr != nil || id <= 0 {
			continue
		}
		delta, convErr := strconv.ParseInt(raw, 10, 64)
		if convErr != nil || delta <= 0 {
			continue
		}
		items = append(items, pending{field: field, id: id, delta: delta})
		if len(items) >= limit {
			break
		}
	}
	if len(items) == 0 {
		return 0, nil
	}

	flushed := make([]pending, 0, len(items))
	for _, it := range items {
		// 只有曝光消耗配额：点击是曝光之后的行为，再扣一次会把配额
		// 扣成两倍速，运营看到的「剩余曝光次数」也会失真。
		sql := `UPDATE content_recommend_pools SET ` + column + ` = ` + column + ` + ?
			WHERE content_type = 'novel' AND target_id = ?`
		args := []any{it.delta, it.id}
		if column == "impressions_count" {
			sql = `UPDATE content_recommend_pools
				SET impressions_count = impressions_count + ?,
				    quota_remaining = GREATEST(quota_remaining - ?, 0)
				WHERE content_type = 'novel' AND target_id = ? AND quota_remaining > 0`
			args = []any{it.delta, it.delta, it.id}
		}
		res := s.db.WithContext(ctx).Exec(sql, args...)
		if res.Error != nil {
			// 单条失败不中断整批：已经成功的会照常清理，失败的下一轮重试。
			s.log.Warn("写推荐计数失败", "column", column, "book_id", it.id, "err", res.Error)
			continue
		}
		// RowsAffected == 0 表示配额已耗尽（条件不成立）。此时计数同样应清理，
		// 否则这些字段会永远滞留在缓冲里、每轮都被重新读出来。
		flushed = append(flushed, it)
	}
	if len(flushed) == 0 {
		return 0, nil
	}

	args := make([]any, 0, len(flushed)*2)
	for _, it := range flushed {
		args = append(args, it.field, strconv.FormatInt(it.delta, 10))
	}
	if err := counterFlushLua.Run(ctx, s.rdb, []string{key}, args...).Err(); err != nil {
		// 数据库已经写入成功，缓冲清理失败只会导致下一轮重复累加。
		// 用 Warn 记录，留给运维观测（不能回滚已落库的计数）。
		s.log.Warn("清理推荐计数缓冲失败", "key", key, "err", err)
	}
	return len(flushed), nil
}

// PendingCounterBookIDs 返回缓冲中待落库的书籍数（后台监控用）。
func (s *Service) PendingCounters(ctx context.Context) (impressions, clicks int64) {
	if s == nil || s.rdb == nil {
		return 0, 0
	}
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	impressions, _ = s.rdb.HLen(ctx, impBufKey).Result()
	clicks, _ = s.rdb.HLen(ctx, clickBufKey).Result()
	return impressions, clicks
}
