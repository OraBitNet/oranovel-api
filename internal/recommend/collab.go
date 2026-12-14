package recommend

import (
	"context"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// 协同过滤：「读过这本书的人还读了」。
//
// 数据源是 novel_bookshelves 的自连接（同一用户同时收藏两本书即为共读）。
// 全表自连接在百万级书架上是不可接受的，因此：
//   - 只对「在池的书」做左表过滤（左表通常几百到几千本）；
//   - 结果按共读人数排序后只保留前 N 个邻居；
//   - 结果缓存在 Redis ZSET，TTL 8 天，由每日任务整体重建。

// coReadLimit 是每本书保留的邻居数。
const coReadLimit = 60

// coReadMinUsers 是形成「共读关系」的最小人数（1 人共读只是巧合）。
const coReadMinUsers = 2

// BuildCoReadCache 重建共读缓存，返回写入的边数。
//
// 分页处理：每轮取一批源书，避免一次自连接把连接池占满。
func (s *Service) BuildCoReadCache(ctx context.Context) (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	var sources []int64
	if err := s.db.WithContext(ctx).Raw(`
		SELECT target_id FROM content_recommend_pools
		WHERE content_type = 'novel' AND pool_level > 0
		ORDER BY target_id`).Scan(&sources).Error; err != nil {
		return 0, err
	}
	if len(sources) == 0 {
		return 0, nil
	}

	const batch = 50
	edges := 0
	for start := 0; start < len(sources); start += batch {
		end := start + batch
		if end > len(sources) {
			end = len(sources)
		}
		chunk := sources[start:end]

		var rows []struct {
			Src int64 `gorm:"column:src"`
			Dst int64 `gorm:"column:dst"`
			N   int64 `gorm:"column:n"`
		}
		err := s.db.WithContext(ctx).Raw(`
			SELECT a.book_id AS src, b.book_id AS dst, COUNT(*) AS n
			FROM novel_bookshelves a
			JOIN novel_bookshelves b
			  ON b.user_id = a.user_id
			 AND b.book_id <> a.book_id
			 AND b.book_id = ANY($1::bigint[])
			WHERE a.book_id = ANY($1::bigint[])
			GROUP BY a.book_id, b.book_id
			HAVING COUNT(*) >= $2`, chunk, coReadMinUsers).Scan(&rows).Error
		if err != nil {
			return edges, err
		}
		if len(rows) == 0 {
			continue
		}
		edges += s.writeCoReadRows(ctx, rows)
	}
	return edges, nil
}

// writeCoReadRows 把一批共读边写进 Redis；Redis 不可用时静默返回 0
// （协同过滤是锦上添花，缺了不影响赛马主链路）。
func (s *Service) writeCoReadRows(ctx context.Context, rows []struct {
	Src int64 `gorm:"column:src"`
	Dst int64 `gorm:"column:dst"`
	N   int64 `gorm:"column:n"`
}) int {
	if s.rdb == nil {
		return 0
	}
	bySrc := map[int64][]redis.Z{}
	for _, r := range rows {
		bySrc[r.Src] = append(bySrc[r.Src], redis.Z{
			Score:  float64(r.N),
			Member: strconv.FormatInt(r.Dst, 10),
		})
	}
	written := 0
	for src, zs := range bySrc {
		key := coReadPrefix + strconv.FormatInt(src, 10)
		pipe := s.rdb.TxPipeline()
		pipe.Del(ctx, key)
		// 只保留共读人数最高的 coReadLimit 个邻居：ZADD 后按分数裁剪。
		pipe.ZAdd(ctx, key, zs...)
		pipe.ZRemRangeByRank(ctx, key, 0, int64(-(coReadLimit + 1)))
		pipe.Expire(ctx, key, coReadTTL)
		if _, err := pipe.Exec(ctx); err != nil {
			s.log.Warn("写共读缓存失败", "src", src, "err", err)
			continue
		}
		written += len(zs)
	}
	return written
}

// coReadScoresFor 汇总「用户已收藏的书」与候选书的共读强度。
//
// 取用户最近收藏的 30 本书作为「种子」，累加它们在各自共读 ZSET 中
// 指向候选书的分数。Redis 不可用或用户无书架时返回空 map
// （**不回落全表 JOIN**：那是每日任务的职责，绝不能在请求热路径上跑）。
func (s *Service) coReadScoresFor(ctx context.Context, userID int64, candidateIDs []int64) (map[int64]int64, error) {
	out := map[int64]int64{}
	if s == nil || s.rdb == nil || len(candidateIDs) == 0 {
		return out, nil
	}
	seeds, err := s.userSeedBooks(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(seeds) == 0 {
		return out, nil
	}
	wanted := make(map[int64]bool, len(candidateIDs))
	for _, id := range candidateIDs {
		wanted[id] = true
	}

	pipe := s.rdb.Pipeline()
	cmds := make([]*redis.ZSliceCmd, 0, len(seeds))
	for _, seed := range seeds {
		cmds = append(cmds, pipe.ZRevRangeWithScores(ctx, coReadPrefix+strconv.FormatInt(seed, 10), 0, coReadLimit-1))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	for _, cmd := range cmds {
		items, err := cmd.Result()
		if err != nil {
			continue
		}
		for _, z := range items {
			member, _ := z.Member.(string)
			id, convErr := strconv.ParseInt(member, 10, 64)
			if convErr != nil || !wanted[id] {
				continue
			}
			out[id] += int64(z.Score)
		}
	}
	return out, nil
}

// userSeedBooks 返回用户最近收藏的书籍（最多 30 本）。
//
// userID 为 0 时返回空：匿名请求没有个性化种子。
func (s *Service) userSeedBooks(ctx context.Context, userID int64) ([]int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return nil, nil
	}
	var ids []int64
	err := s.db.WithContext(ctx).Raw(`
		SELECT book_id FROM novel_bookshelves
		WHERE user_id = ?
		ORDER BY last_read_at DESC, id DESC
		LIMIT 30`, userID).Scan(&ids).Error
	return ids, err
}

// CoRead 返回与指定书籍共读度最高的 N 本（供后台/调试展示）。
func (s *Service) CoRead(ctx context.Context, bookID int64, limit int) ([]int64, error) {
	out := []int64{}
	if s == nil || s.rdb == nil || bookID <= 0 {
		return out, nil
	}
	if limit <= 0 {
		limit = 10
	}
	items, err := s.rdb.ZRevRange(ctx, coReadPrefix+strconv.FormatInt(bookID, 10), 0, int64(limit-1)).Result()
	if err != nil {
		return out, nil
	}
	for _, raw := range items {
		if id, convErr := strconv.ParseInt(raw, 10, 64); convErr == nil {
			out = append(out, id)
		}
	}
	return out, nil
}
