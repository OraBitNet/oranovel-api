package novel

import (
	"context"
	"time"
)

// 创作台统计的派生查询。
//
// 口径统一原则：
//   - 所有比率用整数基点（万分位），与 recommend/evaluate.go 的 ratioBP 同口径；
//   - 分母为 0 时返回 0 而不是 NaN，界面上再决定显示「—」还是 0%；
//   - 「曝光/点击」按去重访客计（novel_book_traffic_daily），
//     「阅读/完读/留存」按登录读者计（novel_chapter_reads），两者不同源，
//     界面上分别标注，绝不把访客数当读者数。

// StudioFunnel 是转化漏斗的六段人数。
type StudioFunnel struct {
	Impressions int64 // 曝光（去重访客）
	Clicks      int64 // 点击（去重访客）
	Readers     int64 // 试读：区间内打开过任一章节的登录读者
	Bookmarks   int64 // 加入书架（主动收藏事件）
	Followed    int64 // 追读：区间内读了 ≥3 章
	Payers      int64 // 付费：区间内买过至少一章
	PayCount    int64 // 付费：区间内购买章节的总笔数（复购用）

	// 各段相对上一段的转化率（万分位）；上一段为 0 时为 0。
	CTRBP       int64
	ReadConvBP  int64
	ShelfConvBP int64
	FollowBP    int64
	PayConvBP   int64
}

// StudioChapterStat 是章节明细的一行。
type StudioChapterStat struct {
	ChapterID    int64
	ChapterNo    int
	Title        string
	Opens        int64 // 区间内打开人数
	Completions  int64 // 区间内达到 90% 的人数
	Bounces      int64 // 区间内读到该章即停止的人数
	Purchases    int64 // 区间内该章购买人数
	NewShelves   int64 // 区间内读完该章后加入书架的人数（按事件 chapter_id）
	ReadSeconds  int64 // 区间内累计阅读秒数
	AvgSeconds   int64 // 人均阅读秒数
	CompletionBP int64
}

// StudioRetention 是次日/三日留存。
type StudioRetention struct {
	CohortD1   int64 // 可计算次日留存的读者数
	RetainedD1 int64
	CohortD3   int64
	RetainedD3 int64
	D1BP       int64
	D3BP       int64
}

// StudioSource 是来源分布的一行。
type StudioSource struct {
	Channel     string
	Impressions int64
	Clicks      int64
	CTRBP       int64
}

// StudioInteractions 是互动与履约指标。
type StudioInteractions struct {
	Comments     int64
	CommentLikes int64
	UrgeCoins    int64
	StalledDays  int64 // 距最新章节发布的天数（无已发布章节时为 -1）
	AvgGapDays   int64 // 平均更新间隔（按已发布章节的发布日去重后的平均间隔）
}

// StudioPeerBenchmark 是同池作品的中位数，用于「我的数据算好还是差」。
type StudioPeerBenchmark struct {
	Samples        int64
	ReadThroughBP  int64
	BookmarkConvBP int64
}

// StudioAnalytics 把概览需要的派生数据一次取回，避免 handler 里连发十条查询。
type StudioAnalytics struct {
	Funnel       StudioFunnel
	Retention    StudioRetention
	Sources      []StudioSource
	Interactions StudioInteractions
	Peers        StudioPeerBenchmark
	// ReadSeconds 是区间内全书累计阅读秒数（人均时长用）。
	ReadSeconds int64
	// ChapterOpens / ChapterCompletions 是区间内的章节打开次数与完读次数，
	// 完读率用它们相除；与逐日序列分开统计，避免「完读日」与「首次阅读日」
	// 不在同一天时比率被拆散。
	ChapterOpens       int64
	ChapterCompletions int64
	// ShelfAdds / ShelfRemoves 是区间内书架增删。
	ShelfAdds    int64
	ShelfRemoves int64
	// PublishedChapters / PublishedWords 是区间内新发布章节的章数与字数，
	// 「日均更新字数」用它们除以区间天数。
	//
	// 只数发布动作落在区间内的章节：改旧章节不产生更新量，
	// 与「断更天数」共用 published_at 口径。
	PublishedChapters int64
	PublishedWords    int64
}

// daysWindow 把区间收敛到 [1, 366]，与 StudioSeries 的约束一致。
func daysWindow(days int) int {
	if days <= 0 || days > 366 {
		return 30
	}
	return days
}

// windowStart 是区间起点的「自然日零点」：所有按日聚合的查询共用同一基准，
// 图表与指标在边界日不会差一天。
func windowStart(days int) time.Time {
	d := daysWindow(days)
	now := time.Now().UTC()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(d - 1))
}

// StudioAnalytics 汇总概览所需的数据。
func (s *Service) StudioAnalytics(ctx context.Context, bookID, authorID int64, days int) (*StudioAnalytics, error) {
	if _, err := s.ownedBook(ctx, bookID, authorID); err != nil {
		return nil, err
	}
	days = daysWindow(days)
	out := &StudioAnalytics{}
	var err error
	if out.Funnel, err = s.studioFunnel(ctx, bookID, days); err != nil {
		return nil, err
	}
	if out.Retention, err = s.studioRetention(ctx, bookID, days); err != nil {
		return nil, err
	}
	if out.Sources, err = s.StudioSources(ctx, bookID, days); err != nil {
		return nil, err
	}
	if out.Interactions, err = s.StudioInteractions(ctx, bookID, days); err != nil {
		return nil, err
	}
	if out.Peers, err = s.StudioPeerBenchmark(ctx); err != nil {
		return nil, err
	}
	var read struct {
		Seconds int64 `gorm:"column:seconds"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(SUM(seconds), 0) AS seconds FROM novel_read_daily
		WHERE book_id = ? AND day >= ?::date`,
		bookID, windowStart(days).Format("2006-01-02")).Scan(&read).Error; err != nil {
		return nil, err
	}
	out.ReadSeconds = read.Seconds
	var shelf struct {
		Adds    int64 `gorm:"column:adds"`
		Removes int64 `gorm:"column:removes"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FILTER (WHERE action = 'add')    AS adds,
		       COUNT(*) FILTER (WHERE action = 'remove') AS removes
		FROM novel_shelf_events WHERE book_id = ? AND created_at >= ?`,
		bookID, windowStart(days)).Scan(&shelf).Error; err != nil {
		return nil, err
	}
	out.ShelfAdds = shelf.Adds
	out.ShelfRemoves = shelf.Removes
	var done struct {
		Opens       int64 `gorm:"column:opens"`
		Completions int64 `gorm:"column:completions"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) AS opens,
		       COUNT(*) FILTER (WHERE completed_at >= ?) AS completions
		FROM novel_chapter_reads
		WHERE book_id = ? AND updated_at >= ?`,
		windowStart(days), bookID, windowStart(days)).Scan(&done).Error; err != nil {
		return nil, err
	}
	out.ChapterOpens = done.Opens
	out.ChapterCompletions = done.Completions
	var published struct {
		Chapters int64 `gorm:"column:chapters"`
		Words    int64 `gorm:"column:words"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) AS chapters, COALESCE(SUM(word_count), 0) AS words
		FROM novel_chapters
		WHERE book_id = ? AND status = 'published' AND published_at >= ?`,
		bookID, windowStart(days)).Scan(&published).Error; err != nil {
		return nil, err
	}
	out.PublishedChapters = published.Chapters
	out.PublishedWords = published.Words
	return out, nil
}

// studioFunnel 计算六段漏斗。
func (s *Service) studioFunnel(ctx context.Context, bookID int64, days int) (StudioFunnel, error) {
	var f StudioFunnel
	start := windowStart(days)

	var traffic struct {
		Impressions int64 `gorm:"column:impressions"`
		Clicks      int64 `gorm:"column:clicks"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(SUM(impressions), 0) AS impressions,
		       COALESCE(SUM(clicks), 0)      AS clicks
		FROM novel_book_traffic_daily WHERE book_id = ? AND day >= ?::date`,
		bookID, start.Format("2006-01-02")).Scan(&traffic).Error; err != nil {
		return f, err
	}
	f.Impressions = traffic.Impressions
	f.Clicks = traffic.Clicks

	var readers struct {
		Readers  int64 `gorm:"column:readers"`
		Followed int64 `gorm:"column:followed"`
	}
	// 「追读」= 区间内读了 ≥3 章的人。用 3 而不是「下一章」：后者要求
	// 按章节顺序逐对判定，代价高且对跳读的读者过于苛刻。
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) AS readers,
		       COUNT(*) FILTER (WHERE cnt >= 3) AS followed
		FROM (
			SELECT user_id, COUNT(*) AS cnt FROM novel_chapter_reads
			WHERE book_id = ? AND updated_at >= ?
			GROUP BY user_id
		) t`, bookID, start).Scan(&readers).Error; err != nil {
		return f, err
	}
	f.Readers = readers.Readers
	f.Followed = readers.Followed

	var shelf struct {
		Adds int64 `gorm:"column:adds"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(DISTINCT user_id) AS adds FROM novel_shelf_events
		WHERE book_id = ? AND action = 'add' AND channel <> 'legacy' AND created_at >= ?`,
		bookID, start).Scan(&shelf).Error; err != nil {
		return f, err
	}
	f.Bookmarks = shelf.Adds

	var payers struct {
		Payers int64 `gorm:"column:payers"`
		Count  int64 `gorm:"column:count"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(DISTINCT user_id) AS payers, COUNT(*) AS count
		FROM media_episode_purchases
		WHERE media_type = 'novel' AND series_id = ? AND created_at >= ?`,
		bookID, start).Scan(&payers).Error; err != nil {
		return f, err
	}
	f.Payers = payers.Payers
	f.PayCount = payers.Count

	f.CTRBP = ratioBP(f.Clicks, f.Impressions)
	f.ReadConvBP = ratioBP(f.Readers, f.Clicks)
	f.ShelfConvBP = ratioBP(f.Bookmarks, f.Readers)
	f.FollowBP = ratioBP(f.Followed, f.Readers)
	f.PayConvBP = ratioBP(f.Payers, f.Readers)
	return f, nil
}

// studioRetention 计算次日与三日留存。
//
// 队列定义：首次阅读日落在窗口内的读者。次日留存要求「首次阅读日的次日
// 仍有任意章节的 first_read_at」——注意首次阅读日之后的阅读不会再更新
// first_read_at，因此这里用 updated_at 判定「当天是否还在读」。
// 队列尚未走完的日期（今天与昨天）从分母剔除，否则留存率会被系统性算低。
func (s *Service) studioRetention(ctx context.Context, bookID int64, days int) (StudioRetention, error) {
	var r StudioRetention
	start := windowStart(days)
	// D1 队列：首次阅读日 <= 昨天；D3 队列：首次阅读日 <= 三天前。
	// 注意截断的是「今天」而不是窗口起点：队列窗口只决定取哪些首次阅读日，
	// 能不能算留存只取决于「距今天过了几天」。
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	cut1 := today.AddDate(0, 0, -1)
	cut3 := today.AddDate(0, 0, -3)
	var row struct {
		CohortD1   int64 `gorm:"column:cohort_d1"`
		RetainedD1 int64 `gorm:"column:retained_d1"`
		CohortD3   int64 `gorm:"column:cohort_d3"`
		RetainedD3 int64 `gorm:"column:retained_d3"`
	}
	// 用 join 而不是两条查询：同一读者可能同时进入 D1 与 D3 队列，合并扫描更省。
	if err := s.db.WithContext(ctx).Raw(`
		WITH firsts AS (
			SELECT user_id, MIN(date_trunc('day', first_read_at)) AS first_day
			FROM novel_chapter_reads WHERE book_id = ? AND first_read_at >= ?
			GROUP BY user_id
		),
		activity AS (
			SELECT DISTINCT user_id, date_trunc('day', updated_at) AS day
			FROM novel_chapter_reads WHERE book_id = ?
		)
		SELECT
			COUNT(*) FILTER (WHERE f.first_day <= $4::timestamptz) AS cohort_d1,
			COUNT(*) FILTER (WHERE f.first_day <= $4::timestamptz AND a1.user_id IS NOT NULL) AS retained_d1,
			COUNT(*) FILTER (WHERE f.first_day <= $5::timestamptz) AS cohort_d3,
			COUNT(*) FILTER (WHERE f.first_day <= $5::timestamptz AND a3.user_id IS NOT NULL) AS retained_d3
		FROM firsts f
		LEFT JOIN activity a1 ON a1.user_id = f.user_id AND a1.day = f.first_day + interval '1 day'
		LEFT JOIN activity a3 ON a3.user_id = f.user_id AND a3.day = f.first_day + interval '3 days'`,
		bookID, start, bookID, cut1, cut3).Scan(&row).Error; err != nil {
		return r, err
	}
	r.CohortD1, r.RetainedD1 = row.CohortD1, row.RetainedD1
	r.CohortD3, r.RetainedD3 = row.CohortD3, row.RetainedD3
	r.D1BP = ratioBP(r.RetainedD1, r.CohortD1)
	r.D3BP = ratioBP(r.RetainedD3, r.CohortD3)
	return r, nil
}

// StudioSources 返回区间内的来源分布，按曝光降序。
func (s *Service) StudioSources(ctx context.Context, bookID int64, days int) ([]StudioSource, error) {
	var rows []struct {
		Channel     string `gorm:"column:channel"`
		Impressions int64  `gorm:"column:impressions"`
		Clicks      int64  `gorm:"column:clicks"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT channel, SUM(impressions) AS impressions, SUM(clicks) AS clicks
		FROM novel_book_traffic_daily
		WHERE book_id = ? AND day >= ?::date
		GROUP BY channel
		ORDER BY impressions DESC, channel ASC`,
		bookID, windowStart(days).Format("2006-01-02")).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]StudioSource, 0, len(rows))
	for _, r := range rows {
		out = append(out, StudioSource{
			Channel: r.Channel, Impressions: r.Impressions, Clicks: r.Clicks,
			CTRBP: ratioBP(r.Clicks, r.Impressions),
		})
	}
	return out, nil
}

// StudioInteractions 汇总互动与更新履约。
func (s *Service) StudioInteractions(ctx context.Context, bookID int64, days int) (StudioInteractions, error) {
	var out StudioInteractions
	start := windowStart(days)
	var c struct {
		Comments int64 `gorm:"column:comments"`
		Likes    int64 `gorm:"column:likes"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) AS comments,
		       COALESCE(SUM(like_count), 0) AS likes
		FROM novel_paragraph_comments
		WHERE book_id = ? AND created_at >= ? AND visibility_mode <> 'blocked'`,
		bookID, start).Scan(&c).Error; err != nil {
		return out, err
	}
	out.Comments = c.Comments
	out.CommentLikes = c.Likes

	var urge struct {
		Coins int64 `gorm:"column:coins"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(SUM(coins_contributed), 0) AS coins
		FROM novel_urge_contributions c
		JOIN novel_urge_stakes s ON s.id = c.stake_id
		WHERE s.book_id = ? AND c.created_at >= ?`, bookID, start).Scan(&urge).Error; err != nil {
		return out, err
	}
	out.UrgeCoins = urge.Coins

	var cadence struct {
		StalledDays *int64 `gorm:"column:stalled_days"`
		AvgGapDays  *int64 `gorm:"column:avg_gap_days"`
	}
	// 更新间隔按「发布日」去重：一天发三章不算三次更新，避免平均间隔被压到 0。
	if err := s.db.WithContext(ctx).Raw(`
		WITH days AS (
			SELECT DISTINCT date_trunc('day', published_at) AS d
			FROM novel_chapters WHERE book_id = ? AND status = 'published' AND published_at IS NOT NULL
		), gaps AS (
			SELECT EXTRACT(EPOCH FROM (d - LAG(d) OVER (ORDER BY d))) / 86400 AS gap FROM days
		)
		SELECT
			(SELECT GREATEST(FLOOR(EXTRACT(EPOCH FROM (now() - MAX(published_at))) / 86400), 0)
			   FROM novel_chapters WHERE book_id = ? AND status = 'published' AND published_at IS NOT NULL) AS stalled_days,
			(SELECT ROUND(AVG(gap)) FROM gaps) AS avg_gap_days`,
		bookID, bookID).Scan(&cadence).Error; err != nil {
		return out, err
	}
	out.StalledDays = -1
	if cadence.StalledDays != nil {
		out.StalledDays = *cadence.StalledDays
	}
	if cadence.AvgGapDays != nil {
		out.AvgGapDays = *cadence.AvgGapDays
	}
	return out, nil
}

// StudioPeerBenchmark 取同池作品的中位数做对照。
//
// 数据源是赛马评估已经沉淀的比率（万分位），不另外算一遍；
// 样本不足 10 本时返回 Samples<10，界面显示「样本不足」而不是拿 3 本书当基准。
func (s *Service) StudioPeerBenchmark(ctx context.Context) (StudioPeerBenchmark, error) {
	var row struct {
		Samples      int64 `gorm:"column:samples"`
		ReadThrough  int64 `gorm:"column:read_through"`
		BookmarkConv int64 `gorm:"column:bookmark_conv"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) AS samples,
		       COALESCE(PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY read_through_rate), 0) AS read_through,
		       COALESCE(PERCENTILE_CONT(0.5) WITHIN GROUP (ORDER BY bookmark_conv_rate), 0) AS bookmark_conv
		FROM content_recommend_pools
		WHERE content_type = 'novel' AND pool_level > 0`).Scan(&row).Error; err != nil {
		return StudioPeerBenchmark{}, err
	}
	// 库里存的是小数（0–1 的 NUMERIC），统一转成万分位与界面口径一致。
	return StudioPeerBenchmark{
		Samples:        row.Samples,
		ReadThroughBP:  row.ReadThrough * 10000,
		BookmarkConvBP: row.BookmarkConv * 10000,
	}, nil
}

// StudioChapterStats 返回区间内的章节明细。
//
// 每一行的口径：
//   - 打开人数：区间内该章有活动（updated_at 落在窗口）的去重读者；
//   - 完读人数：completed_at 落在窗口内的人数；
//   - 跳出人数：该章是读者在窗口内读到的最大章节号；
//   - 购买人数：该章的购买去重用户；
//   - 本章新增收藏：加架事件里 chapter_id 命中该章的条数。
func (s *Service) StudioChapterStats(ctx context.Context, bookID, authorID int64, days, page, size int) ([]StudioChapterStat, int64, error) {
	if _, err := s.ownedBook(ctx, bookID, authorID); err != nil {
		return nil, 0, err
	}
	days = daysWindow(days)
	if page < 1 {
		page = 1
	}
	if size <= 0 || size > 100 {
		size = 20
	}
	start := windowStart(days)
	var total int64
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM novel_chapters WHERE book_id = ? AND status = 'published'`,
		bookID).Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []struct {
		ID          int64  `gorm:"column:id"`
		ChapterNo   int    `gorm:"column:chapter_no"`
		Title       string `gorm:"column:title"`
		Opens       int64  `gorm:"column:opens"`
		Completions int64  `gorm:"column:completions"`
		Bounces     int64  `gorm:"column:bounces"`
		Purchases   int64  `gorm:"column:purchases"`
		NewShelves  int64  `gorm:"column:new_shelves"`
		ReadSeconds int64  `gorm:"column:read_seconds"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		WITH opens AS (
			SELECT chapter_id,
			       COUNT(*) AS opens,
			       COUNT(*) FILTER (WHERE completed_at >= $1::timestamptz) AS completions
			FROM novel_chapter_reads
			WHERE book_id = $2 AND updated_at >= $1::timestamptz
			GROUP BY chapter_id
		),
		last_chapter AS (
			-- 每个读者在窗口内读到的最大章节号，其对应的章节即为「跳出点」。
			SELECT c.id AS chapter_id, COUNT(*) AS bounces
			FROM (
				SELECT user_id, MAX(c2.chapter_no) AS max_no
				FROM novel_chapter_reads r2
				JOIN novel_chapters c2 ON c2.id = r2.chapter_id
				WHERE r2.book_id = $2 AND r2.updated_at >= $1::timestamptz
				GROUP BY user_id
			) t
			JOIN novel_chapters c ON c.book_id = $2 AND c.chapter_no = t.max_no
			GROUP BY c.id
		),
		buys AS (
			SELECT episode_id AS chapter_id, COUNT(DISTINCT user_id) AS purchases
			FROM media_episode_purchases
			WHERE media_type = 'novel' AND series_id = $2 AND created_at >= $1::timestamptz
			GROUP BY episode_id
		),
		shelves AS (
			SELECT chapter_id, COUNT(DISTINCT user_id) AS new_shelves
			FROM novel_shelf_events
			WHERE book_id = $2 AND action = 'add' AND chapter_id > 0 AND created_at >= $1::timestamptz
			GROUP BY chapter_id
		),
		seconds AS (
			SELECT chapter_id, SUM(seconds) AS read_seconds
			FROM novel_read_daily WHERE book_id = $2 AND day >= $3::date
			GROUP BY chapter_id
		)
		SELECT ch.id, ch.chapter_no, ch.title,
		       COALESCE(o.opens, 0) AS opens,
		       COALESCE(o.completions, 0) AS completions,
		       COALESCE(l.bounces, 0) AS bounces,
		       COALESCE(b.purchases, 0) AS purchases,
		       COALESCE(s.new_shelves, 0) AS new_shelves,
		       COALESCE(sec.read_seconds, 0) AS read_seconds
		FROM novel_chapters ch
		LEFT JOIN opens o ON o.chapter_id = ch.id
		LEFT JOIN last_chapter l ON l.chapter_id = ch.id
		LEFT JOIN buys b ON b.chapter_id = ch.id
		LEFT JOIN shelves s ON s.chapter_id = ch.id
		LEFT JOIN seconds sec ON sec.chapter_id = ch.id
		WHERE ch.book_id = $2 AND ch.status = 'published'
		ORDER BY ch.chapter_no DESC
		LIMIT $4 OFFSET $5`,
		start, bookID, start.Format("2006-01-02"), size, (page-1)*size).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]StudioChapterStat, 0, len(rows))
	for _, r := range rows {
		st := StudioChapterStat{
			ChapterID: r.ID, ChapterNo: r.ChapterNo, Title: r.Title,
			Opens: r.Opens, Completions: r.Completions, Bounces: r.Bounces,
			Purchases: r.Purchases, NewShelves: r.NewShelves, ReadSeconds: r.ReadSeconds,
			CompletionBP: ratioBP(r.Completions, r.Opens),
		}
		if r.Opens > 0 {
			st.AvgSeconds = r.ReadSeconds / r.Opens
		}
		out = append(out, st)
	}
	return out, total, nil
}

// StudioChapterPageCount 返回章节明细的总页数。
func StudioChapterPageCount(total int64, size int) int {
	if size <= 0 {
		size = 20
	}
	if total <= 0 {
		return 1
	}
	n := int((total + int64(size) - 1) / int64(size))
	if n < 1 {
		n = 1
	}
	return n
}

// ratioBP 返回 num/den 的万分位表示；den <= 0 时返回 0。
//
// 与 recommend/evaluate.go 的同名函数保持同一口径：所有比率都是整数基点，
// 展示层只做小数点移位，比较与存储都不出现浮点。
func ratioBP(num, den int64) int64 {
	if den <= 0 || num <= 0 {
		return 0
	}
	if num > den {
		num = den
	}
	return num * 10000 / den
}

// ShelfChannelLabel 把渠道键翻成中文，模板与图表共用。
func ShelfChannelLabel(channel string) string {
	switch channel {
	case TrafficHome:
		return "首页"
	case TrafficLibrary:
		return "书库"
	case TrafficSearch:
		return "搜索"
	case TrafficLeaderboard:
		return "榜单"
	case TrafficShelf:
		return "书架"
	case TrafficCircle:
		return "书友圈"
	case TrafficExternal:
		return "站外"
	case TrafficDirect:
		return "直接访问"
	case "detail":
		return "作品页"
	case "legacy":
		return "历史数据"
	}
	return channel
}

// RecentChapterTitles 返回最近若干章的标题，用于章节明细的空状态提示。
func (s *Service) RecentChapterTitles(ctx context.Context, bookID int64, limit int) []string {
	if limit <= 0 {
		limit = 5
	}
	var rows []struct {
		Title string `gorm:"column:title"`
	}
	_ = s.db.WithContext(ctx).Raw(`
		SELECT title FROM novel_chapters WHERE book_id = ? AND status = 'published'
		ORDER BY chapter_no DESC LIMIT ?`, bookID, limit).Scan(&rows).Error
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Title)
	}
	return out
}
