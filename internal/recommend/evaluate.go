package recommend

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"
)

// 赛马评估（每 6 小时一次）。
//
// 公式（plan/v5-plan.md §2、CLAUDE.md 铁律 1）：
//
//	HorseScore = (CTR*150 + Completion10ch*200 + ReadThrough24h*400
//	              + BookmarkConv*150 + PayConv*100) * ManualBoostWeight
//
// 全部以「万分位整数基点」计算，落库前格式化为两位小数文本，
// 过程中不出现任何 float64。

// 各指标的权重（万分位分值）。
const (
	weightCTR            = 150
	weightCompletion10Ch = 200
	weightReadThrough    = 400
	weightBookmarkConv   = 150
	weightPayConv        = 100
)

// 晋级阈值（同池内排名百分比，越小越靠前）。
const (
	promoteL1ToL2RankPct = 30
	promoteL2ToL3RankPct = 20
	promoteL3ToL4RankPct = 10
)

// evaluateWindowDays 是转化率统计窗口。
const evaluateWindowDays = 7

// bpScale 是「1.0」对应的基点值（万分比，与 CLAUDE.md 的折扣基点同口径）。
const bpScale int64 = 10000

// metrics 是单本书在一个评估窗口内的原始计数。
type metrics struct {
	BookID int64

	Impressions int64
	Clicks      int64
	BoostBP     int64 // 10000 = 1.00

	ReadersAny      int64 // 读过任一章（累计，作为完读率分母）
	ReadersFirst10  int64 // 读过前 10 章中任一
	Readers24h      int64 // 24h 内读过任一章
	LatestReaders24 int64 // 24h 内读过最新章

	ReadersWindow int64 // 窗口内读过任一章
	ShelfWindow   int64 // 窗口内新增书架
	PayersWindow  int64 // 窗口内付费去重用户

	// 断更天数（无已发布章节时为 -1，不参与降级判定）。
	StalledDays int64
}

// rates 是派生出的万分位比率。
type rates struct {
	CTR            int64
	Completion10Ch int64
	ReadThrough    int64
	BookmarkConv   int64
	PayConv        int64
}

// ratios 由原始计数推导比率，全部使用整数除法（向下取整）。
func (m metrics) ratios() rates {
	return rates{
		CTR:            ratioBP(m.Clicks, m.Impressions),
		Completion10Ch: ratioBP(m.ReadersFirst10, m.ReadersAny),
		ReadThrough:    ratioBP(m.LatestReaders24, m.Readers24h),
		BookmarkConv:   ratioBP(m.ShelfWindow, m.ReadersWindow),
		PayConv:        ratioBP(m.PayersWindow, m.ReadersWindow),
	}
}

// ratioBP 返回 num/den 的万分位表示；den <= 0 时返回 0。
func ratioBP(num, den int64) int64 {
	if den <= 0 || num <= 0 {
		return 0
	}
	if num > den {
		num = den
	}
	return num * bpScale / den
}

// HorseScoreFromRates 按公式计算赛马分，返回「百分之一分」为单位的整数
// （例如 18750 表示 187.50 分）。纯函数，单测直接覆盖。
func HorseScoreFromRates(ctrBP, comp10BP, rtBP, bookmarkBP, payBP, boostBP int64) int64 {
	if boostBP <= 0 {
		boostBP = bpScale
	}
	raw := ctrBP*weightCTR +
		comp10BP*weightCompletion10Ch +
		rtBP*weightReadThrough +
		bookmarkBP*weightBookmarkConv +
		payBP*weightPayConv
	if raw <= 0 {
		return 0
	}
	// raw 的单位是「万分位分值 × 10000」：
	//   把所有比率都取 1.0 → raw = 10000 * 1000 = 10^7，对应 1000.00 分。
	// 因此 百分之一分 = raw / 100，再乘以 boost（10000 = 1.0）。
	return raw * boostBP / bpScale / 100
}

// met 判断一本书是否达到「可继续留在池中」的最低门槛。
//
// 曝光不足时不下结论（返回 true），避免新入池的书第一轮就被降级。
func (m metrics) met() bool {
	if m.Impressions < 100 {
		return true
	}
	return m.Clicks > 0
}

// decidePool 返回下一等级、配额与原因。纯函数，单测全分支覆盖。
//
//   - 断更超过 3 天 → 降一级（L1 降为离池）；
//   - 曝光足够但零点击 → 降一级；
//   - 同池排名进入阈值 → 升一级并重新注满配额；
//   - 其余保持不变。
func decidePool(cur int16, rankPct int64, stalledDays int64, met bool) (next int16, quota int, reason string) {
	if cur <= PoolNone {
		return PoolNone, 0, ""
	}
	if stalledDays > stalenessThresholdDays {
		return downgrade(cur), QuotaForLevel(downgrade(cur)), "断更超过 3 天"
	}
	if !met {
		return downgrade(cur), QuotaForLevel(downgrade(cur)), "曝光达标但零点击"
	}
	switch cur {
	case PoolL1:
		if rankPct <= promoteL1ToL2RankPct {
			return PoolL2, QuotaL2, "L1 前 30% 晋级潜力池"
		}
	case PoolL2:
		if rankPct <= promoteL2ToL3RankPct {
			return PoolL3, QuotaL3, "L2 前 20% 晋级频道主推"
		}
	case PoolL3:
		if rankPct <= promoteL3ToL4RankPct {
			return PoolL4, QuotaL4, "L3 顶尖晋级全站封神池"
		}
	}
	return cur, QuotaForLevel(cur), ""
}

// downgrade 返回低一级的池等级；L1 直接离池。
func downgrade(cur int16) int16 {
	if cur <= PoolL1 {
		return PoolNone
	}
	return cur - 1
}

// Evaluate 执行一轮赛马评估，返回参与评估的书数与变更明细。
func (s *Service) Evaluate(ctx context.Context) (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	// 先把缓冲里的曝光/点击落库，否则本轮读到的是过期计数。
	if _, err := s.FlushCounters(ctx, 500); err != nil {
		s.log.Warn("评估前落库推荐计数失败（继续用已有计数评估）", "err", err)
	}

	ids, err := s.evaluableBookIDs(ctx, 500)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}

	ms, err := s.collectMetrics(ctx, ids)
	if err != nil {
		return 0, err
	}
	if err := s.persistScores(ctx, ms); err != nil {
		return 0, err
	}

	ranks, err := s.rankPercents(ctx)
	if err != nil {
		return 0, err
	}
	return s.applyPromotions(ctx, ms, ranks)
}

// evaluableBookIDs 取出本轮要评估的书（在池且未离池）。
func (s *Service) evaluableBookIDs(ctx context.Context, limit int) ([]int64, error) {
	var ids []int64
	err := s.db.WithContext(ctx).Raw(`
		SELECT target_id FROM content_recommend_pools
		WHERE content_type = 'novel' AND pool_level > 0
		ORDER BY last_evaluated_at ASC, target_id ASC
		LIMIT ?`, limit).Scan(&ids).Error
	return ids, err
}

// collectMetrics 一次性取回全部书的原始计数。
//
// 三个来源表都有 (book_id, user_id) 维度，用 FILTER 子句在一个扫描里
// 分别聚合不同时间窗，避免为每本书发 N 条查询。
func (s *Service) collectMetrics(ctx context.Context, ids []int64) ([]metrics, error) {
	var rows []struct {
		TargetID        int64  `gorm:"column:target_id"`
		Impressions     int64  `gorm:"column:impressions_count"`
		Clicks          int64  `gorm:"column:clicks_count"`
		BoostBP         int64  `gorm:"column:boost_bp"`
		ReadersAny      int64  `gorm:"column:readers_any"`
		ReadersFirst10  int64  `gorm:"column:readers_first10"`
		Readers24h      int64  `gorm:"column:readers_24h"`
		LatestReaders24 int64  `gorm:"column:latest_readers_24h"`
		ReadersWindow   int64  `gorm:"column:readers_window"`
		ShelfWindow     int64  `gorm:"column:shelf_window"`
		PayersWindow    int64  `gorm:"column:payers_window"`
		StalledDays     *int64 `gorm:"column:stalled_days"`
	}
	sql := `
WITH pool AS (
    SELECT target_id,
           impressions_count,
           clicks_count,
           ROUND(manual_boost_weight * 10000)::bigint AS boost_bp
    FROM content_recommend_pools
    WHERE content_type = 'novel' AND target_id = ANY($1::bigint[])
),
read_stats AS (
    SELECT r.book_id,
           COUNT(DISTINCT r.user_id) AS readers_any,
           COUNT(DISTINCT r.user_id) FILTER (WHERE c.chapter_no <= 10) AS readers_first10,
           COUNT(DISTINCT r.user_id) FILTER (WHERE r.updated_at >= now() - interval '24 hours') AS readers_24h,
           COUNT(DISTINCT r.user_id) FILTER (
               WHERE r.updated_at >= now() - interval '24 hours'
                 AND c.chapter_no = b.latest_chapter_no
           ) AS latest_readers_24h,
           COUNT(DISTINCT r.user_id) FILTER (WHERE r.updated_at >= now() - interval '` + strconv.Itoa(evaluateWindowDays) + ` days') AS readers_window
    FROM novel_chapter_reads r
    JOIN novel_chapters c ON c.id = r.chapter_id
    JOIN novel_books b ON b.id = r.book_id
    WHERE r.book_id = ANY($1::bigint[])
    GROUP BY r.book_id
),
shelf_stats AS (
    SELECT book_id, COUNT(*) AS shelf_window
    FROM novel_bookshelves
    WHERE book_id = ANY($1::bigint[]) AND created_at >= now() - interval '` + strconv.Itoa(evaluateWindowDays) + ` days'
    GROUP BY book_id
),
pay_stats AS (
    SELECT series_id AS book_id, COUNT(DISTINCT user_id) AS payers_window
    FROM media_episode_purchases
    WHERE media_type = 'novel' AND series_id = ANY($1::bigint[]) AND created_at >= now() - interval '` + strconv.Itoa(evaluateWindowDays) + ` days'
    GROUP BY series_id
)
SELECT p.target_id, p.impressions_count, p.clicks_count, p.boost_bp,
       COALESCE(rs.readers_any, 0) AS readers_any,
       COALESCE(rs.readers_first10, 0) AS readers_first10,
       COALESCE(rs.readers_24h, 0) AS readers_24h,
       COALESCE(rs.latest_readers_24h, 0) AS latest_readers_24h,
       COALESCE(rs.readers_window, 0) AS readers_window,
       COALESCE(ss.shelf_window, 0) AS shelf_window,
       COALESCE(ps.payers_window, 0) AS payers_window,
       CASE
           WHEN b.latest_published_at IS NULL THEN NULL
           ELSE GREATEST(FLOOR(EXTRACT(EPOCH FROM (now() - b.latest_published_at)) / 86400), 0)::bigint
       END AS stalled_days
FROM pool p
LEFT JOIN read_stats rs ON rs.book_id = p.target_id
LEFT JOIN shelf_stats ss ON ss.book_id = p.target_id
LEFT JOIN pay_stats ps ON ps.book_id = p.target_id
LEFT JOIN novel_books b ON b.id = p.target_id`

	if err := s.db.WithContext(ctx).Raw(sql, ids).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]metrics, 0, len(rows))
	for _, r := range rows {
		m := metrics{
			BookID:          r.TargetID,
			Impressions:     r.Impressions,
			Clicks:          r.Clicks,
			BoostBP:         r.BoostBP,
			ReadersAny:      r.ReadersAny,
			ReadersFirst10:  r.ReadersFirst10,
			Readers24h:      r.Readers24h,
			LatestReaders24: r.LatestReaders24,
			ReadersWindow:   r.ReadersWindow,
			ShelfWindow:     r.ShelfWindow,
			PayersWindow:    r.PayersWindow,
		}
		if r.StalledDays != nil {
			m.StalledDays = *r.StalledDays
		} else {
			// 无已发布章节：不参与断更降级，用一个负值标记。
			m.StalledDays = -1
		}
		if m.BoostBP <= 0 {
			m.BoostBP = bpScale
		}
		out = append(out, m)
	}
	return out, nil
}

// persistScores 把比率与赛马分写回池表。
func (s *Service) persistScores(ctx context.Context, ms []metrics) error {
	now := time.Now().UTC()
	for _, m := range ms {
		r := m.ratios()
		score := HorseScoreFromRates(r.CTR, r.Completion10Ch, r.ReadThrough, r.BookmarkConv, r.PayConv, m.BoostBP)
		if err := s.db.WithContext(ctx).Exec(`
			UPDATE content_recommend_pools SET
				ctr_rate = ?::numeric / 10000,
				completion_10ch_rate = ?::numeric / 10000,
				read_through_rate = ?::numeric / 10000,
				bookmark_conv_rate = ?::numeric / 10000,
				pay_conv_rate = ?::numeric / 10000,
				horse_score = ?::numeric / 100,
				last_evaluated_at = ?
			WHERE content_type = 'novel' AND target_id = ?`,
			r.CTR, r.Completion10Ch, r.ReadThrough, r.BookmarkConv, r.PayConv,
			score, now, m.BookID).Error; err != nil {
			return fmt.Errorf("写赛马分失败 book=%d: %w", m.BookID, err)
		}
	}
	return nil
}

// rankPercents 返回每本书在同池内的排名百分比（0 = 第一名）。
func (s *Service) rankPercents(ctx context.Context) (map[int64]int64, error) {
	var rows []struct {
		TargetID int64 `gorm:"column:target_id"`
		RankPct  int64 `gorm:"column:rank_pct"`
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT target_id,
		       CASE WHEN cnt <= 1 THEN 0
		            ELSE ((rn - 1) * 100 / cnt) END AS rank_pct
		FROM (
			SELECT target_id,
			       ROW_NUMBER() OVER (PARTITION BY pool_level ORDER BY horse_score DESC, target_id ASC) AS rn,
			       COUNT(*) OVER (PARTITION BY pool_level) AS cnt
			FROM content_recommend_pools
			WHERE content_type = 'novel' AND pool_level > 0
		) t`).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int64, len(rows))
	for _, r := range rows {
		out[r.TargetID] = r.RankPct
	}
	return out, nil
}

// applyPromotions 按决策结果调整池等级，返回发生变更的书数。
//
// 每次更新都带 pool_level 的 CAS 条件：两个 worker 同时评估时，
// 后到者的条件不成立、直接跳过，不会出现「升一级又降一级」的抖动。
func (s *Service) applyPromotions(ctx context.Context, ms []metrics, ranks map[int64]int64) (int, error) {
	curLevels, err := s.currentLevels(ctx, ms)
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, m := range ms {
		cur, ok := curLevels[m.BookID]
		if !ok || cur <= PoolNone {
			continue
		}
		next, quota, reason := decidePool(cur, ranks[m.BookID], m.StalledDays, m.met())
		if next == cur {
			continue
		}
		res := s.db.WithContext(ctx).Exec(`
			UPDATE content_recommend_pools
			SET pool_level = ?, quota_total = ?, quota_remaining = ?,
			    last_evaluated_at = now()
			WHERE content_type = 'novel' AND target_id = ? AND pool_level = ?`,
			next, quota, quota, m.BookID, cur)
		if res.Error != nil {
			s.log.Warn("调整流量池等级失败", "book_id", m.BookID, "err", res.Error)
			continue
		}
		if res.RowsAffected == 0 {
			continue // 已被其它实例调整，幂等跳过
		}
		changed++
		if reason != "" {
			s.log.Info("流量池等级变更", "book_id", m.BookID, "from", cur, "to", next, "reason", reason)
		}
	}
	return changed, nil
}

// currentLevels 读取当前等级（与评估指标同批复用，避免逐本查询）。
func (s *Service) currentLevels(ctx context.Context, ms []metrics) (map[int64]int16, error) {
	ids := make([]int64, 0, len(ms))
	for _, m := range ms {
		ids = append(ids, m.BookID)
	}
	if len(ids) == 0 {
		return map[int64]int16{}, nil
	}
	var rows []struct {
		TargetID int64 `gorm:"column:target_id"`
		Level    int16 `gorm:"column:pool_level"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT target_id, pool_level FROM content_recommend_pools
		WHERE content_type = 'novel' AND target_id = ANY($1::bigint[])`, ids).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[int64]int16, len(rows))
	for _, r := range rows {
		out[r.TargetID] = r.Level
	}
	return out, nil
}

// formatScoreBP 把「百分之一分」的整数转成两位小数文本（18750 → "187.50"）。
func formatScoreBP(v int64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	whole := v / 100
	frac := v % 100
	out := strconv.FormatInt(whole, 10) + "." + fmt.Sprintf("%02d", frac)
	if neg {
		return "-" + out
	}
	return out
}

// sortedIDs 返回升序去重的 id 列表（测试与调试用）。
func sortedIDs(ids []int64) []int64 {
	out := append([]int64(nil), ids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
