package leaderboard

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// 离线榜单重算与原子替换。
//
// 统一模式：先写临时键 lb:...:tmp:<runID>，写满后 RENAME 到正式键。
// RENAME 在 Redis 内是原子的，替换瞬间生效；替换窗口内旧键始终可读，
// 不会出现「榜单已被清空但新数据还没写进来」的空窗。
//
// 所有分母/增速都在 SQL 里用整数算，Go 只做加权与截断——铁律 1。

// maxOfflineRows 是单次重算的上限。榜单只展示 Top N，超出部分没有意义，
// 但截断必须显式记录日志（不能静默丢数据）。
const maxOfflineRows = 500

// risingWindowDays 是新书飙升榜的资格窗口（上架 30 天内）。
const risingWindowDays = 30

// ratingMinCount 是口碑榜的入榜门槛：至少 3 条评价，避免 1 条 5 星霸榜。
const ratingMinCount = 3

// RebuildResult 是一次重算的统计。
type RebuildResult struct {
	Board   Board         `json:"board"`
	Media   Media         `json:"media"`
	Period  Period        `json:"period"`
	Members int           `json:"members"`
	Trimmed int           `json:"trimmed"`
	Took    time.Duration `json:"-"`
}

// memberScore 是重算结果的一行。
type memberScore struct {
	id    int64
	score int64
}

// RebuildOffline 重算指定品类在全部周期上的 rising / rating / creator 榜。
// board 只能是这三个离线榜之一。
func (s *Service) RebuildOffline(ctx context.Context, board Board, media Media) ([]RebuildResult, error) {
	if board != BoardRising && board != BoardRating && board != BoardCreator {
		return nil, fmt.Errorf("leaderboard: %s 不是离线榜单", board)
	}
	if media != MediaNovel {
		return nil, fmt.Errorf("leaderboard: 当前仅支持小说榜单，不能重算 %s", media)
	}
	// 参数校验先于依赖检查：非法参数在任何部署形态下都应报错，
	// 而不是因为「这台机器没配 Redis」被静默吞掉。
	if s == nil || s.rdb == nil {
		return nil, nil
	}
	out := make([]RebuildResult, 0, len(Periods))
	for _, p := range Periods {
		start := time.Now()
		res, err := s.rebuildOne(ctx, board, media, p)
		res.Took = time.Since(start)
		if err != nil {
			return out, err
		}
		out = append(out, res)
		if res.Trimmed > 0 {
			s.log.Info("榜单重算被截断", "board", board, "media", media,
				"period", p, "kept", res.Members, "trimmed", res.Trimmed, "limit", maxOfflineRows)
		}
	}
	return out, nil
}

// RebuildAll 供后台「一键重算」使用：三榜 × 三品类。
func (s *Service) RebuildAll(ctx context.Context) ([]RebuildResult, error) {
	var all []RebuildResult
	for _, b := range []Board{BoardRising, BoardRating, BoardCreator} {
		for _, m := range Medias {
			res, err := s.RebuildOffline(ctx, b, m)
			all = append(all, res...)
			if err != nil {
				return all, err
			}
		}
	}
	return all, nil
}

// rebuildOne 重算单个 (board, media, period)。
func (s *Service) rebuildOne(ctx context.Context, board Board, media Media, period Period) (RebuildResult, error) {
	now := s.now()
	start, end := s.periodWindow(period, now)
	res := RebuildResult{Board: board, Media: media, Period: period}

	var (
		kept []memberScore
		rows []memberScore
		err  error
	)
	switch board {
	case BoardRising:
		rows, err = s.risingRows(ctx, now)
	case BoardRating:
		rows, err = s.ratingRows(ctx, start, end)
	case BoardCreator:
		rows, err = s.creatorRows(ctx, start, end)
	}
	if err != nil {
		return res, err
	}

	if len(rows) > maxOfflineRows {
		res.Trimmed = len(rows) - maxOfflineRows
		kept = rows[:maxOfflineRows]
	} else {
		kept = rows
	}
	res.Members = len(kept)

	key := seriesKey(board, media, period, now, s.loc)
	runID := strconv.FormatInt(now.UnixNano(), 36)
	tmp := tmpKey(key, runID)

	// 空结果直接清空目标键：RENAME 要求源键存在，而且「周期内无人上榜」
	// 本来就该让榜单消失，而不是保留上一轮的陈旧数据。
	if len(kept) == 0 {
		if err := s.rdb.Del(ctx, key, tmp).Err(); err != nil {
			return res, wrapErr("clear "+string(board), err)
		}
		return res, nil
	}

	zs := make([]redis.Z, 0, len(kept))
	for _, r := range kept {
		zs = append(zs, redis.Z{Score: float64(r.score), Member: memberText(r.id)})
	}
	pipe := s.rdb.TxPipeline()
	pipe.Del(ctx, tmp)
	pipe.ZAdd(ctx, tmp, zs...)
	pipe.Expire(ctx, tmp, TTLFor(period))
	if _, err := pipe.Exec(ctx); err != nil {
		s.rdb.Del(ctx, tmp)
		return res, wrapErr("rebuild "+string(board), err)
	}
	// RENAME 原子替换：替换前旧键可读，替换后新键立即生效。
	if err := s.rdb.Rename(ctx, tmp, key).Err(); err != nil {
		s.rdb.Del(ctx, tmp)
		return res, wrapErr("rename "+string(board), err)
	}
	s.rdb.Expire(ctx, key, TTLFor(period))
	return res, nil
}

// periodWindow 返回周期的 [start, end) 时间窗（total 返回零值表示不限）。
//
// 日/周/月都以站点时区的自然边界为准：用户在 00:05 看到的「日榜」应该是
// 当天 0 点起的消费，而不是「最近 24 小时」。
func (s *Service) periodWindow(p Period, now time.Time) (time.Time, time.Time) {
	loc := s.loc
	if loc == nil {
		loc = time.Local
	}
	t := now.In(loc)
	switch p {
	case PeriodDaily:
		start := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
		return start, start.AddDate(0, 0, 1)
	case PeriodWeekly:
		// ISO 周从周一开始。
		offset := (int(t.Weekday()) + 6) % 7
		start := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -offset)
		return start, start.AddDate(0, 0, 7)
	case PeriodMonthly:
		start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc)
		return start, start.AddDate(0, 1, 0)
	}
	return time.Time{}, time.Time{}
}

// windowArgs 把周期窗口转成 SQL 参数；total 用足够宽的区间代替。
//
// 用 1970→9999 而不是三条 SQL 分支：保持索引可用与语句唯一，
// 也避免把 NULL 传进比较。
func (s *Service) windowArgs(start, end time.Time) (time.Time, time.Time) {
	if start.IsZero() {
		return time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	}
	return start, end
}

// risingRow 是 risingRows 的查询结果行。
type risingRow struct {
	ID      int64 `gorm:"column:id"`
	Adds24H int64 `gorm:"column:adds_24h"`
	Prev24H int64 `gorm:"column:adds_prev_24h"`
}

// risingRows 计算新书飙升榜：上架 30 天内、按书架增长加速度打分。
//
//	score = adds_24h*1000 + max(0, adds_24h - adds_prev24h)*500
//
// 存量项保证「本来就火的书」不会因为加速度为 0 而消失；加速度项让
// 「刚起量」的新作能压过缓慢增长的老作。
func (s *Service) risingRows(ctx context.Context, now time.Time) ([]memberScore, error) {
	since := now.AddDate(0, 0, -risingWindowDays)
	from := now.Add(-24 * time.Hour)
	prevFrom := now.Add(-48 * time.Hour)

	// 书架 + 收藏两种信号合并；两段 24h 窗口各算一次。
	sql := `
		SELECT b.id AS id,
		       COALESCE(g.adds_24h, 0) AS adds_24h,
		       COALESCE(g.adds_prev_24h, 0) AS adds_prev_24h
		FROM novel_books b
		LEFT JOIN LATERAL (
			SELECT
				(SELECT COUNT(*) FROM novel_bookshelves s
				  WHERE s.book_id = b.id AND s.created_at >= $1) +
				(SELECT COUNT(*) FROM user_bookmarks m
				  WHERE m.target_type = 'novel' AND m.target_id = b.id AND m.created_at >= $1) AS adds_24h,
				(SELECT COUNT(*) FROM novel_bookshelves s
				  WHERE s.book_id = b.id AND s.created_at >= $2 AND s.created_at < $1) +
				(SELECT COUNT(*) FROM user_bookmarks m
				  WHERE m.target_type = 'novel' AND m.target_id = b.id
				    AND m.created_at >= $2 AND m.created_at < $1) AS adds_prev_24h
		) g ON TRUE
		WHERE b.deleted_at IS NULL AND b.created_at >= $3
		ORDER BY adds_24h DESC, adds_prev_24h ASC, b.id ASC
		LIMIT $4`
	args := []any{from, prevFrom, since, maxOfflineRows + 1}

	var rows []risingRow
	if err := s.db.WithContext(ctx).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("leaderboard rising: %w", err)
	}
	out := make([]memberScore, 0, len(rows))
	for _, r := range rows {
		if r.ID <= 0 {
			continue
		}
		accel := r.Adds24H - r.Prev24H
		if accel < 0 {
			accel = 0
		}
		score := r.Adds24H*1000 + accel*500
		if score <= 0 {
			continue
		}
		out = append(out, memberScore{id: r.ID, score: score})
	}
	sortMemberScores(out)
	return out, nil
}

// ratingRow 是 ratingRows 的查询结果行。
type ratingRow struct {
	SeriesID int64 `gorm:"column:series_id"`
	SumW     int64 `gorm:"column:sum_w"`
	SumWR    int64 `gorm:"column:sum_wr"`
	Count    int64 `gorm:"column:cnt"`
}

// ratingRows 计算口碑榜：周期内评价的加权贝叶斯分（百分之一分）。
func (s *Service) ratingRows(ctx context.Context, start, end time.Time) ([]memberScore, error) {
	start, end = s.windowArgs(start, end)

	// 只统计已通过审核的书评（00209 补了 status 列）。
	sql := `
		SELECT book_id AS series_id,
		       COALESCE(SUM(ROUND(weight_score * 100)::bigint), 0) AS sum_w,
		       COALESCE(SUM(ROUND(weight_score * 100)::bigint * rating), 0) AS sum_wr,
		       COUNT(*) AS cnt
		FROM novel_reviews
		WHERE status = 'approved' AND created_at >= $1 AND created_at < $2
		GROUP BY book_id
		HAVING COUNT(*) >= $3
		ORDER BY book_id ASC
		LIMIT $4`
	args := []any{start, end, ratingMinCount, maxOfflineRows + 1}

	var rows []ratingRow
	if err := s.db.WithContext(ctx).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("leaderboard rating: %w", err)
	}
	out := make([]memberScore, 0, len(rows))
	for _, r := range rows {
		if r.SeriesID <= 0 {
			continue
		}
		out = append(out, memberScore{id: r.SeriesID, score: BayesianRating(r.SumW, r.SumWR)})
	}
	sortMemberScores(out)
	return out, nil
}

// creatorRow 是 creatorRows 的查询结果行。
type creatorRow struct {
	AuthorID int64 `gorm:"column:author_id"`
	Words    int64 `gorm:"column:words"`
	Royalty  int64 `gorm:"column:royalty"`
}

// creatorRows 计算作家创作榜：周期内过审字数 + 稿费。
//
// 稿费单位是「分」，与字数（字）量纲不同；这里刻意直接相加而不是做汇率换算：
// 运营关心的是「谁更热」，后台榜单页会展示分项（字数 / 稿费）供解读。
func (s *Service) creatorRows(ctx context.Context, start, end time.Time) ([]memberScore, error) {
	start, end = s.windowArgs(start, end)

	sql := `
		WITH words AS (
			SELECT b.author_id AS author_id, COALESCE(SUM(c.word_count), 0)::bigint AS words
			FROM novel_chapters c
			JOIN novel_books b ON b.id = c.book_id
			WHERE c.status = 'published' AND c.audit_status = 'approved'
			  AND c.published_at >= $1 AND c.published_at < $2
			  AND b.deleted_at IS NULL
			GROUP BY b.author_id
		), royalty AS (
			SELECT user_id AS author_id, COALESCE(SUM(delta_minor), 0)::bigint AS royalty
			FROM ledger_entries
			WHERE asset = 'royalty_cash' AND delta_minor > 0
			  AND created_at >= $1 AND created_at < $2
			GROUP BY user_id
		)
		SELECT COALESCE(w.author_id, r.author_id) AS author_id,
		       COALESCE(w.words, 0) AS words,
		       COALESCE(r.royalty, 0) AS royalty
		FROM words w
		FULL OUTER JOIN royalty r ON r.author_id = w.author_id
		WHERE COALESCE(w.author_id, r.author_id) > 0
		LIMIT $3`
	args := []any{start, end, maxOfflineRows + 1}

	var rows []creatorRow
	if err := s.db.WithContext(ctx).Raw(sql, args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("leaderboard creator: %w", err)
	}
	out := make([]memberScore, 0, len(rows))
	for _, r := range rows {
		if r.AuthorID <= 0 {
			continue
		}
		score := r.Words + r.Royalty
		if score <= 0 {
			continue
		}
		out = append(out, memberScore{id: r.AuthorID, score: score})
	}
	sortMemberScores(out)
	return out, nil
}

// sortMemberScores 按分数降序、id 升序排序（稳定）。
func sortMemberScores(rows []memberScore) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].score != rows[j].score {
			return rows[i].score > rows[j].score
		}
		return rows[i].id < rows[j].id
	})
}
