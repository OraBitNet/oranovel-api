package novel

import (
	"context"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 创作台的数据看板：作品卡片、千字均订与可提现稿费。
//
// 金额口径遵循铁律 1：所有数字都是 int64 最小单位（书币 = 分），
// 均订用整数除法，绝不出现浮点。

// royaltyWindowDays 是「近期稿费」的统计窗口。
const royaltyWindowDays = 30

// StudioBookCard 是创作台首页的一张作品卡。
type StudioBookCard struct {
	ID                int64  `json:"id"`
	Title             string `json:"title"`
	CoverURL          string `json:"cover_url"`
	Status            string `json:"status"`
	PaywallMode       string `json:"paywall_mode"`
	TotalWords        int64  `json:"total_words"`
	TotalChapters     int    `json:"total_chapters"`
	LatestChapterNo   int    `json:"latest_chapter_no"`
	TotalViews        int64  `json:"total_views"`
	BookmarkCount     int    `json:"bookmark_count"`
	RoyaltyMinor      int64  `json:"royalty_minor"`       // 近 30 天本书稿费（真金分成）
	AvgSubscribeMinor int64  `json:"avg_subscribe_minor"` // 千字均订（稿费 / 千字）

	// 以下是「继续写」需要的定位信息：作者打开创作台的第一诉求是接着上次
	// 的章节写下去，而不是从作品页再点两下。取最近改动的一章（含草稿）。
	LatestChapterID    int64     `json:"latest_chapter_id"`
	LatestChapterTitle string    `json:"latest_chapter_title"`
	DraftCount         int       `json:"draft_count"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// RecentChapter 是「上次写到哪」的定位信息。
//
// 新建章节页拿它提示作者「还有一章没写完」，避免他以为关掉标签页就丢了、
// 在 /new 里把同一段重写一遍（那会多出一个内容重复的草稿）。
type RecentChapter struct {
	ID        int64     `json:"id"`
	ChapterNo int       `json:"chapter_no"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	WordCount int       `json:"word_count"`
	UpdatedAt time.Time `json:"updated_at"`
}

// LatestChapter 返回本书最近改动的一章；没有章节时返回 nil。
//
// 口径与首页「继续写」一致：按 updated_at 倒序，草稿也算 —— 作者要接的
// 往往是那一章没写完的草稿，而不是章号最大的已发布章。只取一行，不读正文。
//
// 用切片接结果是为了区分「没有章节」与「章节字段全为零」：gorm 对单行
// 扫描的空结果不报错，只会留下一个零值结构体，那会被误当成一章 id=0 的章节。
func (s *Service) LatestChapter(ctx context.Context, bookID int64) (*RecentChapter, error) {
	var rows []RecentChapter
	if err := s.db.WithContext(ctx).Raw(`
		SELECT id, chapter_no, title, status, word_count, updated_at
		FROM novel_chapters
		WHERE book_id = ?
		ORDER BY updated_at DESC
		LIMIT 1`, bookID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// StudioStats 是单本书的详细看板。
type StudioStats struct {
	BookID               int64 `json:"book_id"`
	TotalWords           int64 `json:"total_words"`
	TotalChapters        int   `json:"total_chapters"`
	MonthlyRoyaltyMinor  int64 `json:"monthly_royalty_minor"` // 近 30 天稿费
	AvgSubscriptionMinor int64 `json:"avg_subscription_minor"`
	WithdrawableMinor    int64 `json:"withdrawable_minor"` // royalty_cash 余额
	SubsidyMinor         int64 `json:"subsidy_minor"`      // subsidy_pool 余额
	Subscribers          int64 `json:"subscribers"`
}

// StudioBooks 返回作者的全部作品与近期稿费概览。
func (s *Service) StudioBooks(ctx context.Context, authorID int64) ([]StudioBookCard, error) {
	if authorID <= 0 {
		return nil, httpx.BadRequest("invalid_author", "作者无效")
	}
	var rows []StudioBookCard
	// 稿费按「账本交易」归属作品：购买凭证里的 ledger_entry_id 指向本次扣款的
	// 第一条分录，据此反查 transaction_id，再取出该交易里作者名下的 royalty_cash。
	//
	// 批量解锁是「一笔交易 N 张凭证」，DISTINCT 保证同一笔交易不会被重复累加。
	err := s.db.WithContext(ctx).Raw(`
		SELECT b.id, b.title, b.cover_url, b.status, b.paywall_mode,
		       b.total_words, b.total_chapters, b.latest_chapter_no,
		       b.total_views, b.bookmark_count, b.updated_at,
		       COALESCE(r.royalty_minor, 0) AS royalty_minor,
		       COALESCE(last.id, 0) AS latest_chapter_id,
		       COALESCE(last.title, '') AS latest_chapter_title,
		       COALESCE(d.draft_count, 0) AS draft_count
		FROM novel_books b
		LEFT JOIN (
			SELECT t.series_id, SUM(e2.delta_minor) AS royalty_minor
			FROM (
				SELECT DISTINCT p.series_id, le.transaction_id
				FROM media_episode_purchases p
				JOIN ledger_entries le ON le.id = p.ledger_entry_id
				JOIN novel_books nb ON nb.id = p.series_id
				WHERE p.media_type = 'novel' AND nb.author_id = ?
			) t
			JOIN ledger_entries e2 ON e2.transaction_id = t.transaction_id
			JOIN ledger_transactions lt ON lt.id = t.transaction_id
			WHERE e2.user_id = ? AND e2.asset = 'royalty_cash' AND e2.delta_minor > 0
			  AND lt.created_at >= now() - make_interval(days => ?)
			GROUP BY t.series_id
		) r ON r.series_id = b.id
		-- 最近改动的一章：草稿也算，作者要接着写的就是它。
		-- 章节删除是物理删除，status 只有 draft / scheduled / published 三态，
		-- 因此这里不需要再排除「已删除」。
		LEFT JOIN LATERAL (
			SELECT c.id, c.title
			FROM novel_chapters c
			WHERE c.book_id = b.id
			ORDER BY c.updated_at DESC
			LIMIT 1
		) last ON TRUE
		-- 草稿数：首页用它提示「还有几章没发」。
		LEFT JOIN (
			SELECT book_id, COUNT(*) AS draft_count
			FROM novel_chapters
			WHERE status = 'draft'
			GROUP BY book_id
		) d ON d.book_id = b.id
		WHERE b.author_id = ? AND b.deleted_at IS NULL
		ORDER BY b.updated_at DESC`, authorID, authorID, royaltyWindowDays, authorID).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].AvgSubscribeMinor = avgSubscriptionMinor(rows[i].RoyaltyMinor, rows[i].TotalWords)
	}
	return rows, nil
}

// StudioStats 返回单本书的详细看板（含可提现稿费与活动补贴）。
func (s *Service) StudioStats(ctx context.Context, bookID, authorID int64) (*StudioStats, error) {
	book, err := s.ownedBook(ctx, bookID, authorID)
	if err != nil {
		return nil, err
	}
	out := &StudioStats{
		BookID:        book.ID,
		TotalWords:    book.TotalWords,
		TotalChapters: book.TotalChapters,
	}

	// 近 30 天本书稿费。
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(SUM(e2.delta_minor), 0)
		FROM (
			SELECT DISTINCT le.transaction_id
			FROM media_episode_purchases p
			JOIN ledger_entries le ON le.id = p.ledger_entry_id
			WHERE p.media_type = 'novel' AND p.series_id = ?
		) t
		JOIN ledger_entries e2 ON e2.transaction_id = t.transaction_id
		JOIN ledger_transactions lt ON lt.id = t.transaction_id
		WHERE e2.user_id = ? AND e2.asset = 'royalty_cash' AND e2.delta_minor > 0
		  AND lt.created_at >= now() - make_interval(days => ?)`,
		bookID, authorID, royaltyWindowDays).Scan(&out.MonthlyRoyaltyMinor).Error; err != nil {
		return nil, err
	}
	out.AvgSubscriptionMinor = avgSubscriptionMinor(out.MonthlyRoyaltyMinor, book.TotalWords)

	// 可提现现金与活动补贴池：两个科目分开读，赠币消费永不进 royalty_cash。
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(MAX(CASE WHEN asset = 'royalty_cash' THEN balance_minor END), 0),
		       COALESCE(MAX(CASE WHEN asset = 'subsidy_pool' THEN balance_minor END), 0)
		FROM ledger_accounts WHERE user_id = ?`, authorID).
		Row().Scan(&out.WithdrawableMinor, &out.SubsidyMinor); err != nil {
		return nil, err
	}

	// 书架读者只数主动收藏：打开章节自动建出的进度行不算收藏。
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM novel_bookshelves WHERE book_id = ? AND bookmarked`, bookID).
		Scan(&out.Subscribers).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// ownedBook 读取作品并校验归属。
func (s *Service) ownedBook(ctx context.Context, bookID, authorID int64) (*NovelBook, error) {
	var b struct {
		ID            int64 `gorm:"column:id"`
		AuthorID      int64 `gorm:"column:author_id"`
		TotalWords    int64 `gorm:"column:total_words"`
		TotalChapters int   `gorm:"column:total_chapters"`
	}
	res := s.db.WithContext(ctx).Raw(
		`SELECT id, author_id, total_words, total_chapters FROM novel_books
		 WHERE id = ? AND deleted_at IS NULL`, bookID).Scan(&b)
	if res.Error != nil {
		return nil, res.Error
	}
	// 归属不符一律按「不存在」处理，避免 403 泄漏他人作品是否存在。
	if b.ID == 0 || (authorID > 0 && b.AuthorID != authorID) {
		return nil, httpx.NotFound("作品不存在")
	}
	return &NovelBook{ID: b.ID, AuthorID: b.AuthorID, TotalWords: b.TotalWords, TotalChapters: b.TotalChapters}, nil
}

// StudioSeriesPoint 是创作台图表的一天。
type StudioSeriesPoint struct {
	Date          string `json:"date"`          // 2006-01-02
	Readers       int64  `json:"readers"`       // 当日首次阅读本书的人数
	Views         int64  `json:"views"`         // 当日被读的章节数（按人+章去重）
	RoyaltyMinor  int64  `json:"royalty_minor"` // 当日本书稿费
	Bookmarks     int64  `json:"bookmarks"`     // 当日新增主动收藏
	Subscriptions int64  `json:"subscriptions"` // 当日购买章节笔数
	Payers        int64  `json:"payers"`        // 当日购买过章节的人数（付费转化率的分母口径）
	SubCoins      int64  `json:"sub_coins"`     // 当日购买消耗的书币（含赠币）
	// 以下四项是转化趋势与时长趋势的数据源。
	Impressions  int64 `json:"impressions"`   // 当日去重曝光
	Clicks       int64 `json:"clicks"`        // 当日去重点击
	Completions  int64 `json:"completions"`   // 当日完读本数（按人+章）
	ReadSeconds  int64 `json:"read_seconds"`  // 当日累计阅读秒数
	AvgSeconds   int64 `json:"avg_seconds"`   // 当日人均阅读秒数
	ShelfAdds    int64 `json:"shelf_adds"`    // 当日加入书架
	ShelfRemoves int64 `json:"shelf_removes"` // 当日移出书架
	// 派生比率（万分位），图表按 percent 口径显示。
	CTRBP        int64 `json:"ctr_bp"`
	CompletionBP int64 `json:"completion_bp"`
	ShelfConvBP  int64 `json:"shelf_conv_bp"`
	PayConvBP    int64 `json:"pay_conv_bp"` // 当日购买人数 ÷ 当日读者
}

// StudioBreakdown 是一段时间内的构成明细，供甜甜圈与华夫图使用。
type StudioBreakdown struct {
	// FreeChapters / PaidChapters 按章节的 access_type 划分。
	//
	// gorm 标签不能省：gorm.Raw().Scan() 按 column 标签映射，
	// 只写 json 标签会让所有字段静默扫成 0。
	FreeChapters int64 `gorm:"column:free_chapters" json:"free_chapters"`
	PaidChapters int64 `gorm:"column:paid_chapters" json:"paid_chapters"`
	VIPChapters  int64 `gorm:"column:vip_chapters" json:"vip_chapters"`
	// PaidCoins / BonusCoins 是区间内购买消耗的真实书币与赠币。
	PaidCoins  int64 `gorm:"column:paid_coins" json:"paid_coins"`
	BonusCoins int64 `gorm:"column:bonus_coins" json:"bonus_coins"`
	// Readers / Repeats 是区间内读过本书的人数与回访人数（读过 2 章以上）。
	Readers int64 `gorm:"column:readers" json:"readers"`
	Repeats int64 `gorm:"column:repeats" json:"repeats"`
}

// StudioBreakdown 汇总统计 Tab 需要的构成数据。
//
// 每条查询写到各自的结构体再合并：gorm 的 Scan 以结果集的列为准，
// 把多条聚合查询复用同一个目标时，后面一次的空结果会覆盖前一次读到的值。
func (s *Service) StudioBreakdown(ctx context.Context, bookID, authorID int64, days int) (*StudioBreakdown, error) {
	if _, err := s.ownedBook(ctx, bookID, authorID); err != nil {
		return nil, err
	}
	if days <= 0 || days > 366 {
		days = 30
	}
	var chapters struct {
		Free int64 `gorm:"column:free_chapters"`
		Paid int64 `gorm:"column:paid_chapters"`
		VIP  int64 `gorm:"column:vip_chapters"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT
			COUNT(*) FILTER (WHERE access_type = 'free') AS free_chapters,
			COUNT(*) FILTER (WHERE access_type = 'paid') AS paid_chapters,
			COUNT(*) FILTER (WHERE access_type = 'vip')  AS vip_chapters
		FROM novel_chapters WHERE book_id = ? AND status = 'published'`, bookID).
		Scan(&chapters).Error; err != nil {
		return nil, err
	}
	var coins struct {
		Paid  int64 `gorm:"column:paid_coins"`
		Bonus int64 `gorm:"column:bonus_coins"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(SUM(paid_coins_used), 0) AS paid_coins,
		       COALESCE(SUM(bonus_coins_used), 0) AS bonus_coins
		FROM media_episode_purchases
		WHERE media_type = 'novel' AND series_id = ?
		  AND created_at >= date_trunc('day', now()) - make_interval(days => ?)`,
		bookID, days-1).Scan(&coins).Error; err != nil {
		return nil, err
	}
	var retention struct {
		Readers int64 `gorm:"column:readers"`
		Repeats int64 `gorm:"column:repeats"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) AS readers,
		       COUNT(*) FILTER (WHERE cnt > 1) AS repeats
		FROM (
			SELECT user_id, COUNT(*) AS cnt FROM novel_chapter_reads
			WHERE book_id = ? AND first_read_at >= date_trunc('day', now()) - make_interval(days => ?)
			GROUP BY user_id
		) t`, bookID, days-1).Scan(&retention).Error; err != nil {
		return nil, err
	}
	return &StudioBreakdown{
		FreeChapters: chapters.Free,
		PaidChapters: chapters.Paid,
		VIPChapters:  chapters.VIP,
		PaidCoins:    coins.Paid,
		BonusCoins:   coins.Bonus,
		Readers:      retention.Readers,
		Repeats:      retention.Repeats,
	}, nil
}

// StudioSeries 返回近 days 天按日补齐的读者与稿费序列。
//
// 读者口径是「当天第一次读本书的人」：同一用户隔天再读会再次计数，
// 同一天读多章只算一次。稿费沿用 StudioStats 的账本口径按交易日切分。
// 没有数据的日子补 0，图表因此不会把稀疏数据画成错误的斜率。
// 统计区间。RangeAll 表示从作品创建日算起，最多回溯一年。
const (
	SeriesRange7   = 7
	SeriesRange14  = 14
	SeriesRange30  = 30
	SeriesRangeAll = 0
)

// StudioSeriesDays 把区间收敛成实际天数：all 用作品创建日到今天的跨度，
// 其余按白名单取值，非法输入回落到 30。
func StudioSeriesDays(rangeDays int, book *NovelBook) int {
	switch rangeDays {
	case 7, 14, 30:
		return rangeDays
	}
	if book.CreatedAt.IsZero() {
		return 30
	}
	days := int(time.Since(book.CreatedAt).Hours()/24) + 1
	// 新书「全部」不等于「只看今天」：少于 30 天时与 30 天视图同宽，
	// 否则刚建的书点开全部是一片空白，看起来像坏了。
	if days < 30 {
		days = 30
	}
	if days > 366 {
		days = 366
	}
	return days
}

func (s *Service) StudioSeries(ctx context.Context, bookID, authorID int64, days int) ([]StudioSeriesPoint, error) {
	if _, err := s.ownedBook(ctx, bookID, authorID); err != nil {
		return nil, err
	}
	days = daysWindow(days)
	out := make([]StudioSeriesPoint, 0, days)
	today := time.Now().UTC()
	for i := days - 1; i >= 0; i-- {
		out = append(out, StudioSeriesPoint{
			Date: today.AddDate(0, 0, -i).Format("2006-01-02"),
		})
	}
	index := make(map[string]int, len(out))
	for i := range out {
		index[out[i].Date] = i
	}

	// 读者与浏览同源：一行 = 某人第一次打开某章。
	// 当日去重人数给出「读者」，行数给出「浏览章节数」——两者口径一致，
	// 作者能分清「来了一百人」和「读了一千章」。
	var reads []struct {
		Day     time.Time
		Readers int64
		Views   int64
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT date_trunc('day', first_read_at) AS day,
		       COUNT(DISTINCT user_id) AS readers, COUNT(*) AS views
		FROM novel_chapter_reads
		WHERE book_id = ? AND first_read_at >= date_trunc('day', now()) - make_interval(days => ?)
		GROUP BY 1`, bookID, days-1).Scan(&reads).Error; err != nil {
		return nil, err
	}
	for _, r := range reads {
		if i, ok := index[r.Day.UTC().Format("2006-01-02")]; ok {
			out[i].Readers = r.Readers
			out[i].Views = r.Views
		}
	}

	// 收藏：只数主动加入书架。书架行本身会在读者打开章节时自动创建，
	// 用 created_at 会把「读过一章」算成收藏，所以改为读增删事件。
	var bookmarks []struct {
		Day     time.Time
		Adds    int64
		Removes int64
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT date_trunc('day', created_at) AS day,
		       COUNT(*) FILTER (WHERE action = 'add')    AS adds,
		       COUNT(*) FILTER (WHERE action = 'remove') AS removes
		FROM novel_shelf_events
		WHERE book_id = ? AND created_at >= date_trunc('day', now()) - make_interval(days => ?)
		GROUP BY 1`, bookID, days-1).Scan(&bookmarks).Error; err != nil {
		return nil, err
	}
	for _, r := range bookmarks {
		if i, ok := index[r.Day.UTC().Format("2006-01-02")]; ok {
			out[i].Bookmarks = r.Adds
			out[i].ShelfAdds = r.Adds
			out[i].ShelfRemoves = r.Removes
		}
	}

	// 曝光与点击：去重访客，按来源汇总到日。
	var traffic []struct {
		Day         time.Time
		Impressions int64
		Clicks      int64
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT day::timestamptz AS day,
		       SUM(impressions) AS impressions, SUM(clicks) AS clicks
		FROM novel_book_traffic_daily
		WHERE book_id = ? AND day >= (date_trunc('day', now()) - make_interval(days => ?))::date
		GROUP BY day`, bookID, days-1).Scan(&traffic).Error; err != nil {
		return nil, err
	}
	for _, r := range traffic {
		if i, ok := index[r.Day.UTC().Format("2006-01-02")]; ok {
			out[i].Impressions = r.Impressions
			out[i].Clicks = r.Clicks
		}
	}

	// 完读与阅读时长：完读按 completed_at 归日，时长来自 novel_read_daily。
	var daily []struct {
		Day         time.Time
		Completions int64
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT date_trunc('day', completed_at) AS day, COUNT(*) AS completions
		FROM novel_chapter_reads
		WHERE book_id = ? AND completed_at >= date_trunc('day', now()) - make_interval(days => ?)
		GROUP BY 1`, bookID, days-1).Scan(&daily).Error; err != nil {
		return nil, err
	}
	for _, r := range daily {
		if i, ok := index[r.Day.UTC().Format("2006-01-02")]; ok {
			out[i].Completions = r.Completions
		}
	}
	var seconds []struct {
		Day   time.Time
		Total int64
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT day::timestamptz AS day, SUM(seconds) AS total
		FROM novel_read_daily
		WHERE book_id = ? AND day >= (date_trunc('day', now()) - make_interval(days => ?))::date
		GROUP BY day`, bookID, days-1).Scan(&seconds).Error; err != nil {
		return nil, err
	}
	for _, r := range seconds {
		if i, ok := index[r.Day.UTC().Format("2006-01-02")]; ok {
			out[i].ReadSeconds = r.Total
		}
	}
	// 派生比率：图表按日画趋势，分母为 0 的日子保持 0，缺口就是缺口。
	for i := range out {
		out[i].CTRBP = ratioBP(out[i].Clicks, out[i].Impressions)
		out[i].CompletionBP = ratioBP(out[i].Completions, out[i].Views)
		out[i].ShelfConvBP = ratioBP(out[i].ShelfAdds, out[i].Readers)
		if out[i].Readers > 0 {
			out[i].AvgSeconds = out[i].ReadSeconds / out[i].Readers
		}
	}

	// 订阅：章节购买笔数与消耗书币。赠币也算进消费额，读者看到的是「花了多少」。
	var subs []struct {
		Day    time.Time
		Count  int64
		Payers int64
		Coins  int64
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT date_trunc('day', created_at) AS day,
		       COUNT(*) AS count,
		       COUNT(DISTINCT user_id) AS payers,
		       COALESCE(SUM(paid_coins_used + bonus_coins_used), 0) AS coins
		FROM media_episode_purchases
		WHERE media_type = 'novel' AND series_id = ?
		  AND created_at >= date_trunc('day', now()) - make_interval(days => ?)
		GROUP BY 1`, bookID, days-1).Scan(&subs).Error; err != nil {
		return nil, err
	}
	for _, r := range subs {
		if i, ok := index[r.Day.UTC().Format("2006-01-02")]; ok {
			out[i].Subscriptions = r.Count
			out[i].Payers = r.Payers
			out[i].SubCoins = r.Coins
		}
	}
	// 付费转化率必须在订阅查询之后算：derived 比率循环跑在前面时 Payers 还是 0。
	for i := range out {
		out[i].PayConvBP = ratioBP(out[i].Payers, out[i].Readers)
	}

	// 稿费按交易日归集，与 StudioStats 的月度口径同源，保证两处数字对得上。
	var royalties []struct {
		Day   time.Time
		Minor int64
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT date_trunc('day', lt.created_at) AS day, SUM(e2.delta_minor) AS minor
		FROM (
			SELECT DISTINCT le.transaction_id
			FROM media_episode_purchases p
			JOIN ledger_entries le ON le.id = p.ledger_entry_id
			WHERE p.media_type = 'novel' AND p.series_id = ?
		) t
		JOIN ledger_entries e2 ON e2.transaction_id = t.transaction_id
		JOIN ledger_transactions lt ON lt.id = t.transaction_id
		WHERE e2.user_id = ? AND e2.asset = 'royalty_cash' AND e2.delta_minor > 0
		  AND lt.created_at >= date_trunc('day', now()) - make_interval(days => ?)
		GROUP BY 1`, bookID, authorID, days-1).Scan(&royalties).Error; err != nil {
		return nil, err
	}
	for _, r := range royalties {
		if i, ok := index[r.Day.UTC().Format("2006-01-02")]; ok {
			out[i].RoyaltyMinor = r.Minor
		}
	}
	return out, nil
}

// avgSubscriptionMinor 计算千字均订：稿费 * 1000 / 字数，整数除法。
//
// 这是作者最关心的指标之一，但它只是「均订」的一个近似口径：稿费已经按分成
// 比例折算过，所以严格说是「千字稿费」。产品文案沿用「千字均订」。
func avgSubscriptionMinor(royaltyMinor, totalWords int64) int64 {
	if totalWords <= 0 || royaltyMinor <= 0 {
		return 0
	}
	return royaltyMinor * 1000 / totalWords
}
