package leaderboard

import (
	"context"
	"time"
)

// 实时榜单写入。
//
// 全部走 Redis 的多键事务管道，单次消费最多 1 个往返：
//   - bestseller（真金畅销）：只累加 paid_coins_used，赠币绝不进畅销榜；
//   - fan（粉丝应援）：真金 + 赠币都算贡献；
//   - readthrough（大热追读）：按 (作品, 章节) 维护读者集合，新读者才 +1。
//
// 分值统一是 int64 的「最小货币单位」或「人数」，Redis 的 float64 只用来承载
// 整数（|v| < 2^53），不做任何业务浮点运算。

// PurchaseRecord 是一次成功消费的榜单归因。
//
// BonusMinor 只对 fan 榜生效——Bestseller 严格只认真金（CLAUDE.md 铁律 3 的
// 防洗钱方向：赠币自产自销不得制造「畅销」假象）。
type PurchaseRecord struct {
	MediaType  string
	SeriesID   int64
	AuthorID   int64
	UserID     int64
	PaidMinor  int64
	BonusMinor int64
}

// RecordPaidPurchase 在购买成功后更新畅销榜与粉丝应援榜。
//
// 参数用基本类型（而不是 PurchaseRecord）是为了让 purchase 包可以直接把
// 本方法当作它的 BoardRecorder 接口实现——两边不需要共享 DTO 类型。
//
// Redis 不可用时静默返回：榜单是派生数据，绝不因为缓存故障阻断已经成功的购买。
func (s *Service) RecordPaidPurchase(ctx context.Context, mediaType string, seriesID, authorID, userID, paidMinor, bonusMinor int64) {
	rec := PurchaseRecord{
		MediaType: mediaType, SeriesID: seriesID, AuthorID: authorID,
		UserID: userID, PaidMinor: paidMinor, BonusMinor: bonusMinor,
	}
	if s == nil || s.rdb == nil || rec.SeriesID <= 0 {
		return
	}
	m := Media(rec.MediaType)
	if !ValidMedia(m) || m == MediaAll {
		return
	}
	now := s.now()
	pipe := s.rdb.TxPipeline()

	// 1) 真金畅销榜：四周期累加 paid。
	if rec.PaidMinor > 0 {
		for _, p := range Periods {
			key := seriesKey(BoardBestseller, m, p, now, s.loc)
			pipe.ZIncrBy(ctx, key, float64(rec.PaidMinor), memberText(rec.SeriesID))
			pipe.Expire(ctx, key, TTLFor(p))
		}
	}

	// 2) 粉丝应援榜：单书榜按用户累计贡献，全站榜同样按用户累计。
	fanScore := rec.PaidMinor + rec.BonusMinor
	if fanScore > 0 && rec.UserID > 0 {
		for _, p := range Periods {
			// 单书应援：reader 对某作品的贡献。
			bookKey := fanSeriesKey(m, rec.SeriesID, p, now, s.loc)
			pipe.ZIncrBy(ctx, bookKey, float64(fanScore), memberText(rec.UserID))
			pipe.Expire(ctx, bookKey, TTLFor(p))
			// 全站应援：同一读者跨作品累计。
			siteKey := seriesKey(BoardFan, MediaAll, p, now, s.loc)
			pipe.ZIncrBy(ctx, siteKey, float64(fanScore), memberText(rec.UserID))
			pipe.Expire(ctx, siteKey, TTLFor(p))
		}
	}

	if _, err := pipe.Exec(ctx); err != nil {
		s.log.Warn("写入实时榜单失败", "media", rec.MediaType, "series_id", rec.SeriesID, "err", err)
	}
}

// RecordReader 记录一次追读（阅读心跳调用）。
//
// 去重语义：同一读者对同一章节在周期内只计一次。用 SADD 的返回值判断是否为
// 新读者，只有新读者才让榜分 +1——这样刷新页面不会把追读数刷爆。
func (s *Service) RecordReader(_ context.Context, mediaType string, seriesID, episodeID, userID int64) {
	if s == nil || s.rdb == nil || seriesID <= 0 || episodeID <= 0 || userID <= 0 {
		return
	}
	m := Media(mediaType)
	if !ValidMedia(m) || m == MediaAll {
		return
	}
	// 心跳是高频路径，用独立的短超时避免 Redis 抖动拖慢阅读器。
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	now := s.now()
	for _, p := range Periods {
		readers := readersKey(m, seriesID, episodeID, p, now, s.loc)
		added, err := s.rdb.SAdd(ctx, readers, memberText(userID)).Result()
		if err != nil {
			s.log.Warn("记录追读读者失败", "media", mediaType, "series_id", seriesID, "err", err)
			continue
		}
		// 每次 SADD 都刷新 TTL：活跃章节的读者集合不应在周期中途过期。
		s.rdb.Expire(ctx, readers, TTLFor(p))
		if added != 1 {
			continue
		}
		key := seriesKey(BoardReadthrough, m, p, now, s.loc)
		if err := s.rdb.ZIncrBy(ctx, key, 1, memberText(seriesID)).Err(); err != nil {
			s.log.Warn("累加追读榜失败", "media", mediaType, "series_id", seriesID, "err", err)
			continue
		}
		s.rdb.Expire(ctx, key, TTLFor(p))
	}
}

// ResetFanSeries 清空单书粉丝应援榜（后台运营工具用）。
func (s *Service) ResetFanSeries(mediaType string, seriesID int64) error {
	if s == nil || s.rdb == nil || seriesID <= 0 {
		return nil
	}
	m := Media(mediaType)
	if !ValidMedia(m) || m == MediaAll {
		return nil
	}
	now := s.now()
	keys := make([]string, 0, len(Periods))
	for _, p := range Periods {
		keys = append(keys, fanSeriesKey(m, seriesID, p, now, s.loc))
	}
	if err := s.rdb.Del(context.Background(), keys...).Err(); err != nil {
		return wrapErr("reset fan series", err)
	}
	return nil
}

// redisKeyExists 是测试与后台诊断用的小工具。
func (s *Service) redisKeyExists(ctx context.Context, key string) bool {
	if s == nil || s.rdb == nil {
		return false
	}
	n, err := s.rdb.Exists(ctx, key).Result()
	return err == nil && n > 0
}
