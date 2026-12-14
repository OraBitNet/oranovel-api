package leaderboard

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// 榜单查询：Redis 优先，PostgreSQL 回落。
//
// 回落不是「兜底彩蛋」而是自愈机制：Redis 被清空、节点重启、或者历史上
// 从未写入过实时榜时，榜单页依然应该显示正确数据（与 novel/fans.go 同语义）。

// TopN 返回榜单前 limit 名（含展示元数据）。
func (s *Service) TopN(ctx context.Context, q Query) ([]Entry, error) {
	q = q.Normalize()
	if s == nil || s.db == nil {
		return nil, errors.New("leaderboard: 数据库未装配")
	}

	rows, err := s.readScores(ctx, q)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		rows, err = s.fallbackScores(ctx, q)
		if err != nil {
			return nil, err
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	sortEntries(rows)
	if err := s.fillMeta(ctx, q, rows); err != nil {
		return nil, err
	}
	for i := range rows {
		if q.ViewerID > 0 && rows[i].MemberID == q.ViewerID {
			rows[i].IsMe = true
		}
		rows[i].ScoreText = scoreText(q.Board, rows[i].Score)
	}
	return rows, nil
}

// scoreText 把分数字段格式化成前台可直接展示的文本。
func scoreText(b Board, v int64) string {
	switch b {
	case BoardBestseller, BoardFan:
		return strconv.FormatInt(v, 10) + " 书币"
	case BoardReadthrough:
		return strconv.FormatInt(v, 10) + " 人追读"
	case BoardRating:
		return FormatRating(v) + " 分"
	default:
		return strconv.FormatInt(v, 10) + " 热度"
	}
}

// readScores 从 Redis 读取 ZSET。
func (s *Service) readScores(ctx context.Context, q Query) ([]Entry, error) {
	if s.rdb == nil {
		return nil, nil
	}
	key := s.queryKey(q)
	zs, err := s.rdb.ZRevRangeWithScores(ctx, key, 0, int64(q.Limit-1)).Result()
	if err != nil {
		// Redis 故障时回落 PG，而不是让榜单页 500。
		s.log.Warn("读取榜单缓存失败，回落到数据库", "key", key, "err", err)
		return nil, nil
	}
	out := make([]Entry, 0, len(zs))
	for _, z := range zs {
		member, ok := z.Member.(string)
		if !ok {
			continue
		}
		id, perr := strconv.ParseInt(member, 10, 64)
		if perr != nil || id <= 0 {
			continue
		}
		out = append(out, Entry{MemberID: id, Score: entryScore(z.Score)})
	}
	return out, nil
}

// queryKey 解析查询对应的正式键。
func (s *Service) queryKey(q Query) string {
	now := s.now()
	if q.Board == BoardFan && q.SeriesID > 0 {
		return fanSeriesKey(q.Media, q.SeriesID, q.Period, now, s.loc)
	}
	return seriesKey(q.Board, q.Media, q.Period, now, s.loc)
}

// fallbackScores 在 Redis 为空时直接从权威表计算。
//
// 只覆盖实时两榜（bestseller / fan）：离线三榜的聚合成本高，留给 Asynq
// 重算；Redis 彻底不可用时它们返回空列表（前台显示「榜单计算中」）。
func (s *Service) fallbackScores(ctx context.Context, q Query) ([]Entry, error) {
	switch q.Board {
	case BoardBestseller:
		return s.fallbackPaid(ctx, q, false)
	case BoardFan:
		if q.SeriesID > 0 {
			return s.fallbackFanSeries(ctx, q)
		}
		return s.fallbackFanSite(ctx)
	}
	return nil, nil
}

// paidUnionSQL 是「按作品汇总消费」的公共 SQL 片段。
//
// 单章与买断凭证均按 media_type + series_id 统一汇总。
// 参数约定：$1=start, $2=end。
func (s *Service) paidUnionSQL(q Query) string {
	return `
		SELECT p.series_id AS series_id,
		       SUM(p.paid_coins_used) AS paid,
		       SUM(p.bonus_coins_used) AS bonus
		FROM media_episode_purchases p
		WHERE p.media_type = 'novel' AND p.created_at >= $1 AND p.created_at < $2
		GROUP BY p.series_id
		UNION ALL
		SELECT b.series_id AS series_id,
		       SUM(b.paid_coins_used) AS paid,
		       SUM(b.bonus_coins_used) AS bonus
		FROM media_full_buyouts b
		WHERE b.media_type = 'novel' AND b.created_at >= $1 AND b.created_at < $2
		GROUP BY b.series_id`
}

// fallbackPaid 汇总周期内真金（includeBonus=false）或真金+赠币（true）。
func (s *Service) fallbackPaid(ctx context.Context, q Query, includeBonus bool) ([]Entry, error) {
	union := s.paidUnionSQL(q)
	if union == "" {
		return nil, nil
	}
	start, end := s.periodWindow(q.Period, s.now())
	start, end = s.windowArgs(start, end)

	col := "paid"
	if includeBonus {
		col = "paid + bonus"
	}
	sql := fmt.Sprintf(`
		SELECT series_id, SUM(%[1]s) AS score
		FROM (%[2]s) t
		GROUP BY series_id
		HAVING SUM(%[1]s) > 0
		ORDER BY score DESC, series_id ASC
		LIMIT $3`, col, union)
	args := []any{start, end, q.Limit}

	var rows []struct {
		SeriesID int64 `gorm:"column:series_id"`
		Score    int64 `gorm:"column:score"`
	}
	if err := s.db.WithContext(ctx).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("leaderboard fallback(%s): %w", q.Board, err)
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		if r.SeriesID > 0 && r.Score > 0 {
			out = append(out, Entry{MemberID: r.SeriesID, Score: r.Score})
		}
	}
	return out, nil
}

// fallbackFanSeries 汇总单书粉丝贡献（按用户维度）。
//
// 与畅销榜不同，粉丝榜的 member 是**读者**而不是作品，所以必须按 user_id
// 聚合，并限定在指定作品上。
func (s *Service) fallbackFanSeries(ctx context.Context, q Query) ([]Entry, error) {
	start, end := s.periodWindow(q.Period, s.now())
	start, end = s.windowArgs(start, end)

	sql := `
		SELECT user_id, SUM(score) AS score FROM (
			SELECT user_id, SUM(paid_coins_used + bonus_coins_used) AS score
			FROM media_episode_purchases
			WHERE media_type = 'novel' AND series_id = $1 AND created_at >= $2 AND created_at < $3
			GROUP BY user_id
			UNION ALL
			SELECT user_id, SUM(paid_coins_used + bonus_coins_used) AS score
			FROM media_full_buyouts
			WHERE media_type = 'novel' AND series_id = $1
			  AND created_at >= $2 AND created_at < $3
			GROUP BY user_id
		) t
		GROUP BY user_id
		HAVING SUM(score) > 0
		ORDER BY score DESC, user_id ASC
		LIMIT $4`
	args := []any{q.SeriesID, start, end, q.Limit}

	var rows []struct {
		UserID int64 `gorm:"column:user_id"`
		Score  int64 `gorm:"column:score"`
	}
	if err := s.db.WithContext(ctx).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("leaderboard fallback(fan series): %w", err)
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		if r.UserID > 0 && r.Score > 0 {
			out = append(out, Entry{MemberID: r.UserID, Score: r.Score})
		}
	}
	return out, nil
}

// fallbackFanSite 汇总全站粉丝贡献（按用户维度，总榜口径）。
func (s *Service) fallbackFanSite(ctx context.Context) ([]Entry, error) {
	sql := `
		SELECT user_id, SUM(score) AS score FROM (
			SELECT user_id, SUM(paid_coins_used + bonus_coins_used) AS score
			FROM media_episode_purchases WHERE media_type = 'novel' GROUP BY user_id
			UNION ALL
			SELECT user_id, SUM(paid_coins_used + bonus_coins_used) AS score
			FROM media_episode_purchases GROUP BY user_id
			UNION ALL
			SELECT user_id, SUM(paid_coins_used + bonus_coins_used) AS score
			FROM media_full_buyouts GROUP BY user_id
		) t
		GROUP BY user_id
		HAVING SUM(score) > 0
		ORDER BY score DESC, user_id ASC
		LIMIT $1`
	var rows []struct {
		UserID int64 `gorm:"column:user_id"`
		Score  int64 `gorm:"column:score"`
	}
	if err := s.db.WithContext(ctx).Raw(sql, DefaultLimit).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("leaderboard fallback(fan): %w", err)
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		if r.UserID > 0 && r.Score > 0 {
			out = append(out, Entry{MemberID: r.UserID, Score: r.Score})
		}
	}
	return out, nil
}

// fillMeta 批量补齐标题/封面/链接/昵称。
func (s *Service) fillMeta(ctx context.Context, q Query, rows []Entry) error {
	if len(rows) == 0 {
		return nil
	}
	switch q.Board {
	case BoardCreator:
		return s.fillUsers(ctx, rows, false)
	case BoardFan:
		if q.SeriesID > 0 {
			return s.fillUsers(ctx, rows, true)
		}
		return s.fillUsers(ctx, rows, false)
	}
	return s.fillSeries(ctx, rows)
}

// fillSeries 补齐作品元数据。
func (s *Service) fillSeries(ctx context.Context, rows []Entry) error {
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.MemberID)
	}
	type metaRow struct {
		ID      int64  `gorm:"column:id"`
		Title   string `gorm:"column:title"`
		Cover   string `gorm:"column:cover_url"`
		Author  int64  `gorm:"column:author_id"`
		Words   int64  `gorm:"column:words"`
		Rating  string `gorm:"column:rating"`
		Chapter int    `gorm:"column:chapters"`
		State   string `gorm:"column:status"`
	}
	sql := `
		SELECT id, title, cover_url, author_id, total_words AS words,
		       bayesian_rating::text AS rating, total_chapters AS chapters, status
		FROM novel_books WHERE id IN ? AND deleted_at IS NULL`
	var meta []metaRow
	if err := s.db.WithContext(ctx).Raw(sql, ids).Scan(&meta).Error; err != nil {
		return err
	}
	byID := make(map[int64]metaRow, len(meta))
	for _, m := range meta {
		byID[m.ID] = m
	}
	for i := range rows {
		m, ok := byID[rows[i].MemberID]
		if !ok {
			// 作品被删除或状态失效：榜单里保留名次但清空展示字段，
			// 前台渲染成「已下架」而不是空白卡片。
			rows[i].Name = "已下架"
			rows[i].Title = "已下架"
			rows[i].Href = "#"
			continue
		}
		rows[i].Name = m.Title
		rows[i].Title = m.Title
		rows[i].CoverURL = m.Cover
		rows[i].Href = "/books/" + strconv.FormatInt(m.ID, 10)
	}
	return nil
}

// fillUsers 补齐用户昵称；withHref 为 true 时把人物链接指向个人页。
func (s *Service) fillUsers(ctx context.Context, rows []Entry, withHref bool) error {
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.MemberID)
	}
	var users []struct {
		ID          int64  `gorm:"column:id"`
		Username    string `gorm:"column:username"`
		DisplayName string `gorm:"column:display_name"`
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, username, display_name FROM users WHERE id IN ? AND deleted_at IS NULL`,
		ids).Scan(&users).Error; err != nil {
		return err
	}
	byID := make(map[int64]struct{ Display, User string }, len(users))
	for _, u := range users {
		byID[u.ID] = struct{ Display, User string }{u.DisplayName, u.Username}
	}
	for i := range rows {
		u, ok := byID[rows[i].MemberID]
		if !ok {
			rows[i].Name = "已注销用户"
			if withHref {
				rows[i].Href = "#"
			}
			continue
		}
		name := strings.TrimSpace(u.Display)
		if name == "" {
			name = u.User
		}
		rows[i].Name = name
		rows[i].Title = name
		if withHref {
			rows[i].Href = "/users/" + strconv.FormatInt(rows[i].MemberID, 10)
		}
	}
	return nil
}

// Config 读取 platform_leaderboards 配置（后台榜单页用）。
func (s *Service) Config(ctx context.Context) ([]PlatformBoard, error) {
	var rows []PlatformBoard
	if err := s.db.WithContext(ctx).
		Where("content_type = ?", "novel").
		Order("sort ASC, code ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// PlatformBoard 对应 platform_leaderboards 一行。
type PlatformBoard struct {
	ID           int64  `gorm:"column:id;primaryKey" json:"id"`
	Code         string `gorm:"column:code" json:"code"`
	Title        string `gorm:"column:title" json:"title"`
	ContentType  string `gorm:"column:content_type" json:"content_type"`
	SortMetric   string `gorm:"column:sort_metric" json:"sort_metric"`
	Sort         int    `gorm:"column:sort" json:"sort"`
	DisplayLimit int16  `gorm:"column:display_limit" json:"display_limit"`
	IsActive     bool   `gorm:"column:is_active" json:"is_active"`
	UpdatedAt    string `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (PlatformBoard) TableName() string { return "platform_leaderboards" }

// UpdateConfig 修改榜单配置（只开放展示条数与启停；code 不可改）。
func (s *Service) UpdateConfig(ctx context.Context, code string, limit int16, active bool) error {
	if code == "" {
		return errors.New("leaderboard: code 不能为空")
	}
	if limit < 1 || limit > maxLimit {
		return fmt.Errorf("leaderboard: 展示条数需在 1 到 %d 之间", maxLimit)
	}
	res := s.db.WithContext(ctx).Exec(
		`UPDATE platform_leaderboards SET display_limit = ?, is_active = ? WHERE code = ?`,
		limit, active, code)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("leaderboard: 榜单 %s 不存在", code)
	}
	return nil
}

// ReorderConfig 按给定 code 顺序重写榜单展示顺序（0 起）。
//
// 只在事务内写 sort，不动展示条数与启停；未知 code 直接报错，避免把顺序写坏。
func (s *Service) ReorderConfig(ctx context.Context, codes []string) error {
	if len(codes) == 0 {
		return errors.New("leaderboard: 排序列表为空")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for index, code := range codes {
			res := tx.Exec(
				`UPDATE platform_leaderboards SET sort = ? WHERE code = ?`, index, code)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return fmt.Errorf("leaderboard: 榜单 %s 不存在", code)
			}
		}
		return nil
	})
}

var _ = redis.Nil
