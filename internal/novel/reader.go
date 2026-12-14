package novel

import (
	"context"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/vip"
)

// 阅读器：读章节 + 四级付费墙判定 + 服务端截断。
//
// 本模块**不扣钱**。自动订阅的静默扣费由 HTTP 层调 purchase.Service 完成，
// 模块只回答「这一章能不能读、读多少、要付多少」。这样模块不持有账本依赖，
// 也让 comic/drama 能复用同一套阅读器语义。

// readerPreviewParagraphs 是试读段落数（前三段）。
const readerPreviewParagraphs = 3

// ReaderRequest 是一次阅读请求。
type ReaderRequest struct {
	UserID    int64
	BookID    int64
	ChapterID int64
	// CanPreviewHidden 为真时（作者本人或管理员）允许读取隐藏/下架作品的正文，
	// 用于工作室预览。普通读者永远为 false。
	CanPreviewHidden bool
	// ViewOnly 为真时不写阅读记录、不计入追更与稿费：预览与已下架作品的阅读
	// 不应被当成真实读者行为。
	ViewOnly bool
}

// ReaderView 是阅读器渲染所需的全部数据。
type ReaderView struct {
	Book    *NovelBook
	Chapter *NovelChapter
	// Decision 是四级付费墙的判定结果（含 L1 限免）。
	Decision paywall.Decision
	// Paragraphs 有权限时是全文，无权限时只有前三段。
	Paragraphs []Paragraph
	Truncated  bool
	// Shelf 是读者对该书的书架状态（未登录或未收藏为 nil）。
	Shelf *NovelBookshelf
	// Quote 是「剩余章节全订」的预报价，供解锁面板展示。
	Quote paywall.UnlockQuote
	// AutoSubscribe 表示读者已开启自动订阅（用于面板文案与自动扣费判断）。
	AutoSubscribe bool
	// LoggedIn 表示请求带有有效登录态（解锁面板据此决定是否显示购买按钮）。
	LoggedIn bool
	// Prev / Next 是相邻章节（nil 表示没有）。带上标题后，前端翻页卡不必
	// 再拉整本目录反查标题。
	Prev *ChapterNav
	Next *ChapterNav
	// ParaStats 是本章各段落的段评数（para_hash -> count），空 map 表示无段评。
	ParaStats map[string]int
	// TTSAudioURL 是已合成音频的**存储键**（空表示未生成）；HTTP 层据此决定
	// 是否渲染 <audio>，绝不把 key 直接拼成对外 URL。
	TTSAudioURL     string
	TTSDurationSecs int
	// CircleHref 是本书书友圈入口（空表示论坛未装配）。
	CircleHref string
}

// LoadReader 装配阅读器数据。
//
// 章节权限判定顺序严格由 paywall.Resolver 决定（L1 限免 → L2 已购 → L3 特例 →
// L4 作品策略），本方法只负责把数据库状态翻译成 resolver 的输入。
func (s *Service) LoadReader(ctx context.Context, req ReaderRequest) (*ReaderView, error) {
	if req.BookID <= 0 || req.ChapterID <= 0 {
		return nil, httpx.BadRequest("invalid_chapter", "章节无效")
	}
	book, err := s.GetBook(ctx, req.BookID)
	if err != nil {
		return nil, err
	}
	// 生命周期：隐藏、下架与申请删除的作品，正文对读者一律不存在。
	// 作者与管理员可预览；备案审核只读公开作品。
	if !req.CanPreviewHidden && (!book.State().ReaderVisible() || book.AuditStatus != AuditApproved) {
		return nil, httpx.NotFound("作品不存在")
	}
	ch, err := s.GetChapter(ctx, req.ChapterID)
	if err != nil {
		return nil, err
	}
	if ch.BookID != book.ID {
		return nil, httpx.NotFound("章节不存在")
	}
	// 未发布章节对读者不可见（作者本人走工作室路径，不经过这里）。
	if ch.Status != ChapterPublished {
		return nil, httpx.NotFound("章节不存在")
	}

	view := &ReaderView{Book: book, Chapter: ch, LoggedIn: req.UserID > 0}

	// 打开章节即记一次书架位置：读者关掉页面立刻重进要能回到这里。
	// 失败静默 —— 记录进度不该让正文打不开。
	if req.UserID > 0 && !req.ViewOnly {
		_ = s.MarkChapterOpened(ctx, req.UserID, book.ID, ch.ID, ch.ChapterNo)
	}

	// 读者侧状态：已购、已买断、VIP、书架自动订阅开关。
	user := paywall.UserContext{UserID: req.UserID}
	if req.UserID > 0 {
		if bought, berr := s.hasChapterPurchase(ctx, req.UserID, ch.ID); berr == nil {
			user.HasBoughtEpisode = bought
		}
		if bought, berr := s.hasFullBuyout(ctx, req.UserID, book.ID); berr == nil {
			user.HasBoughtFullBook = bought
		}
		user.IsVIP = vip.Level(ctx, s.db, req.UserID) > 0
		if shelf, serr := s.GetShelf(ctx, req.UserID, book.ID); serr == nil && shelf != nil {
			view.Shelf = shelf
			user.AutoSubscribeOn = shelf.AutoSubscribe
			view.AutoSubscribe = shelf.AutoSubscribe
		}
	}

	view.Decision = s.resolver.Resolve(ctx, seriesPolicyOf(book), paywall.EpisodeTarget{
		EpisodeID: ch.ID, EpisodeNo: ch.ChapterNo,
		AccessType: ch.AccessType, BasePriceCoins: ch.PriceCoins,
		IsAccessOverride: ch.IsAccessOverride,
	}, user)

	all := ch.Paragraphs()
	if view.Decision.Allowed {
		view.Paragraphs = all
	} else {
		// 截断必须在服务端做：全文不能出现在响应体里。
		view.Paragraphs = PreviewParagraphs(all, readerPreviewParagraphs)
		view.Truncated = len(view.Paragraphs) < len(all)
	}

	// 批量解锁的预报价：以当前章为起点，剩余全部章节。
	if !view.Decision.Allowed {
		quoteUser := user
		// 自动订阅与批量报价无关：报价是「如果要买，要花多少」。
		quoteUser.AutoSubscribeOn = false
		view.Quote = paywall.QuoteBatchUnlock(ctx, s.resolver.FlashFree(), seriesPolicyOf(book),
			s.chapterRefs(ctx, book.ID), s.purchasedChapterIDs(ctx, req.UserID, book.ID),
			ch.ChapterNo, paywall.ScopeRest,
			paywall.ParseBatchDiscount(book.BatchDiscount), quoteUser)
	}

	// 相邻章节（只在已发布章节之间跳转）。
	view.Prev, view.Next = s.neighborChapters(ctx, book.ID, ch.ChapterNo)

	// 阶段 6：段评气泡与已合成的听书音频。
	view.ParaStats = s.ChapterParaStats(ctx, ch.ID)
	if ch.TTSStatus == TTSReady && ch.TTSAudioURL != "" {
		view.TTSAudioURL = ch.TTSAudioURL
		view.TTSDurationSecs = ch.TTSDurationSecs
	}
	return view, nil
}

// seriesPolicyOf 把作品行翻译成付费墙策略。
//
// IsVIPContract 读的是 novel_books.is_vip_contract 派生缓存：授权单生效/撤销时
// 由 internal/signing 原地回写，读路径不再自己查 book_grants。
func seriesPolicyOf(book *NovelBook) paywall.SeriesPolicy {
	mode := paywall.Mode(book.PaywallMode)
	if !paywall.ValidMode(mode) {
		mode = paywall.ModeFreeNThenPaid
	}
	return paywall.SeriesPolicy{
		MediaType:        MediaType,
		SeriesID:         book.ID,
		IsVIPContract:    book.IsVIPContract,
		PaywallMode:      mode,
		FreeEpisodeCount: book.FreeChapterCount,
		PricePerThousand: book.PricePerThousand,
		VIPDiscountBP:    book.VIPDiscountBP,
		BuyoutPriceCoins: book.BuyoutPriceCoins,
	}
}

// MediaType 是小说在全品类契约里的媒体类型标识。
const MediaType = "novel"

// hasChapterPurchase 判断是否已购该章。
func (s *Service) hasChapterPurchase(ctx context.Context, userID, chapterID int64) (bool, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM media_episode_purchases WHERE user_id = ? AND media_type = 'novel' AND episode_id = ?`,
		userID, chapterID).Scan(&n).Error
	return n > 0, err
}

// hasFullBuyout 判断是否已整本买断（media_full_buyouts 通吃三品类）。
func (s *Service) hasFullBuyout(ctx context.Context, userID, bookID int64) (bool, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM media_full_buyouts WHERE user_id = ? AND media_type = 'novel' AND series_id = ?`,
		userID, bookID).Scan(&n).Error
	return n > 0, err
}

// purchasedChapterIDs 返回已购章节集合；未登录返回空集合。
func (s *Service) purchasedChapterIDs(ctx context.Context, userID, bookID int64) map[int64]bool {
	out := map[int64]bool{}
	if userID <= 0 {
		return out
	}
	var ids []int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT episode_id FROM media_episode_purchases WHERE user_id = ? AND media_type = 'novel' AND series_id = ?`,
		userID, bookID).Scan(&ids).Error; err != nil {
		return out
	}
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// chapterRefs 读取全书已发布章节的定价输入。
func (s *Service) chapterRefs(ctx context.Context, bookID int64) []paywall.ChapterRef {
	var rows []struct {
		ID               int64  `gorm:"column:id"`
		ChapterNo        int    `gorm:"column:chapter_no"`
		WordCount        int    `gorm:"column:word_count"`
		AccessType       string `gorm:"column:access_type"`
		PriceCoins       int64  `gorm:"column:price_coins"`
		IsAccessOverride bool   `gorm:"column:is_access_override"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT id, chapter_no, word_count, access_type, price_coins, is_access_override
		FROM novel_chapters WHERE book_id = ? AND status = 'published'
		ORDER BY chapter_no ASC`, bookID).Scan(&rows).Error; err != nil {
		return nil
	}
	out := make([]paywall.ChapterRef, 0, len(rows))
	for _, r := range rows {
		out = append(out, paywall.ChapterRef{
			ID: r.ID, No: r.ChapterNo, WordCount: r.WordCount,
			AccessType: r.AccessType, PriceCoins: r.PriceCoins,
			IsAccessOverride: r.IsAccessOverride,
		})
	}
	return out
}

// ChapterNav 是相邻章节的最小投影。
type ChapterNav struct {
	ID        int64
	ChapterNo int
	Title     string
}

func (s *Service) neighborChapters(ctx context.Context, bookID int64, chapterNo int) (*ChapterNav, *ChapterNav) {
	var prev, next ChapterNav
	_ = s.db.WithContext(ctx).Raw(`
		SELECT id, chapter_no, title FROM novel_chapters
		WHERE book_id = ? AND status = 'published' AND chapter_no < ?
		ORDER BY chapter_no DESC LIMIT 1`, bookID, chapterNo).Scan(&prev).Error
	_ = s.db.WithContext(ctx).Raw(`
		SELECT id, chapter_no, title FROM novel_chapters
		WHERE book_id = ? AND status = 'published' AND chapter_no > ?
		ORDER BY chapter_no ASC LIMIT 1`, bookID, chapterNo).Scan(&next).Error
	var p, n *ChapterNav
	if prev.ID > 0 {
		p = &prev
	}
	if next.ID > 0 {
		n = &next
	}
	return p, n
}

// ChapterNavByID 返回某章的最小投影（含标题），供「继续阅读」等入口使用。
//
// 只按 (书, 章) 定位，不接受外部字符串；章节不存在或已下线时返回 nil，
// 调用方据此退回「从第一章开始」。
func (s *Service) ChapterNavByID(ctx context.Context, bookID, chapterID int64) *ChapterNav {
	if bookID <= 0 || chapterID <= 0 {
		return nil
	}
	var nav ChapterNav
	if err := s.db.WithContext(ctx).Raw(`
		SELECT id, chapter_no, title FROM novel_chapters
		WHERE id = ? AND book_id = ? AND status = 'published'`,
		chapterID, bookID).Scan(&nav).Error; err != nil || nav.ID <= 0 {
		return nil
	}
	return &nav
}

// TOCEntry 是目录中的一行。
type TOCEntry struct {
	ID               int64
	ChapterNo        int
	Title            string
	WordCount        int
	AccessType       string
	IsAccessOverride bool
	PriceCoins       int64
	// VolumeID / VolumeTitle 让前端按卷分组，不必再请求一次卷列表。
	VolumeID    int64
	VolumeTitle string
	// State 是给模板用的四态：free | vip | paid | owned。
	State string
	// Current 标记读者当前所在章。
	Current bool
}

// TOCQuery 是目录查询条件。
//
// PageSize <= 0 表示不分页（一次返回整本）：作品详情页的目录锚点需要全书，
// 阅读器则传 page_size 只取当前章附近的一窗，首屏负载从上百 KB 降到几 KB。
type TOCQuery struct {
	BookID int64
	UserID int64
	Desc   bool
	// CurrentNo 是读者所在章号；为 0 时用 CurrentID 反查。
	CurrentNo int
	CurrentID int64
	// VolumeID 非零时只返回该卷。
	VolumeID int64
	// Keyword 按章名模糊匹配（ILIKE，已参数化）。
	Keyword string
	// Page 从 1 开始；PageSize > 0 且 Page <= 0 时按 CurrentNo 自动定位窗口。
	Page     int
	PageSize int
}

// VolumeRef 是目录里的卷摘要，供前端渲染选卷控件。
//
// 带 json tag：这个结构体是直接进响应体的（不像 TOCEntry 要走 mapTOC），
// 没有 tag 的话 gin 会输出 ID / ChapterCount 这种大写键。
type VolumeRef struct {
	ID             int64  `gorm:"column:id" json:"id"`
	Title          string `gorm:"column:title" json:"title"`
	ChapterCount   int    `gorm:"column:chapter_count" json:"chapter_count"`
	FirstChapterNo int    `gorm:"column:first_chapter_no" json:"first_chapter_no"`
	LastChapterNo  int    `gorm:"column:last_chapter_no" json:"last_chapter_no"`
}

// TOCPage 是目录查询结果。
type TOCPage struct {
	Entries  []TOCEntry
	Total    int64
	Page     int
	PageSize int
	Volumes  []VolumeRef
}

// LastRead 是读者在本书的上次阅读位置。
type LastRead struct {
	ChapterID int64
	ChapterNo int
	Title     string
	ParaHash  string
}

const (
	tocDefaultPageSize = 100
	tocMaxPageSize     = 200
)

// tocWhere 拼装目录过滤条件。prefix 是列前缀（有 JOIN 时传 "c."）。
func tocWhere(prefix string, q TOCQuery) (string, []any) {
	conds := []string{prefix + "book_id = ?", prefix + "status = 'published'"}
	args := []any{q.BookID}
	if q.VolumeID > 0 {
		conds = append(conds, prefix+"volume_id = ?")
		args = append(args, q.VolumeID)
	}
	if kw := strings.TrimSpace(q.Keyword); kw != "" {
		conds = append(conds, prefix+"title ILIKE ?")
		args = append(args, "%"+kw+"%")
	}
	return strings.Join(conds, " AND "), args
}

// TOCPage 返回一窗目录，标出每章的免费 / VIP / 已购 / 锁状态，并附带卷摘要。
//
// State 只做展示区分，真正的判权仍以 LoadReader 的 Resolver 结果为准：
// 目录是列表页，逐章走完整四级判定（含 Redis 限免）会产生 N 次 Redis 读，
// 这里用同一次限免查询的结果近似，保证与阅读器一致。
func (s *Service) TOCPage(ctx context.Context, q TOCQuery) (*TOCPage, error) {
	book, err := s.GetBook(ctx, q.BookID)
	if err != nil {
		return nil, err
	}
	// 目录同样受生命周期约束：隐藏/下架/待删除的作品对读者按不存在处理，
	// 否则详情页 404 但目录接口仍会泄漏章节标题。
	if !book.State().ReaderVisible() || book.AuditStatus != AuditApproved {
		return nil, httpx.NotFound("作品不存在")
	}

	// 只有章 id 时反查章号：章节页拿到的是 cid，让它可以与正文并行请求目录。
	currentNo := q.CurrentNo
	if currentNo <= 0 && q.CurrentID > 0 {
		_ = s.db.WithContext(ctx).Raw(
			`SELECT chapter_no FROM novel_chapters WHERE id = ? AND book_id = ?`,
			q.CurrentID, q.BookID).Scan(&currentNo).Error
	}

	policy := seriesPolicyOf(book)
	flash := s.resolver.FlashFree()
	if flash != nil && flash.IsInFlashFree(ctx, policy.MediaType, policy.SeriesID) {
		// 限免期间全书在目录里都显示为「免费」，与阅读器一致。
		policy.PaywallMode = paywall.ModeFreeAll
	}

	purchased := s.purchasedChapterIDs(ctx, q.UserID, q.BookID)
	hasBuyout := false
	isVIP := false
	if q.UserID > 0 {
		hasBuyout, _ = s.hasFullBuyout(ctx, q.UserID, q.BookID)
		isVIP = vip.Level(ctx, s.db, q.UserID) > 0
	}
	user := paywall.UserContext{UserID: q.UserID, IsVIP: isVIP, HasBoughtFullBook: hasBuyout}

	where, args := tocWhere("", q)
	var total int64
	if err := s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM novel_chapters WHERE `+where, args...).Scan(&total).Error; err != nil {
		return nil, err
	}

	pageSize := q.PageSize
	if pageSize > tocMaxPageSize {
		pageSize = tocMaxPageSize
	}
	page := q.Page
	if pageSize > 0 {
		// 带关键词时固定从第一页开始：搜索结果是新集合，按当前章定位会落到空页。
		if page <= 0 && currentNo > 0 && strings.TrimSpace(q.Keyword) == "" {
			var before int64
			beforeArgs := append(append([]any{}, args...), currentNo)
			if err := s.db.WithContext(ctx).Raw(
				`SELECT COUNT(*) FROM novel_chapters WHERE `+where+` AND chapter_no < ?`,
				beforeArgs...).Scan(&before).Error; err != nil {
				return nil, err
			}
			page = int(before)/pageSize + 1
		}
		if page <= 0 {
			page = 1
		}
	} else {
		page = 1
	}

	order := "ASC"
	if q.Desc {
		order = "DESC"
	}

	listWhere, listArgs := tocWhere("c.", q)
	listSQL := `SELECT c.id, c.chapter_no, c.title, c.word_count, c.access_type, c.price_coins,
	                   c.is_access_override, c.volume_id, COALESCE(v.title, '') AS volume_title
	            FROM novel_chapters c
	            LEFT JOIN novel_volumes v ON v.id = c.volume_id
	            WHERE ` + listWhere + ` ORDER BY c.chapter_no ` + order
	if pageSize > 0 {
		listSQL += ` LIMIT ? OFFSET ?`
		listArgs = append(listArgs, pageSize, (page-1)*pageSize)
	}

	var rows []struct {
		ID               int64  `gorm:"column:id"`
		ChapterNo        int    `gorm:"column:chapter_no"`
		Title            string `gorm:"column:title"`
		WordCount        int    `gorm:"column:word_count"`
		AccessType       string `gorm:"column:access_type"`
		IsAccessOverride bool   `gorm:"column:is_access_override"`
		PriceCoins       int64  `gorm:"column:price_coins"`
		VolumeID         int64  `gorm:"column:volume_id"`
		VolumeTitle      string `gorm:"column:volume_title"`
	}
	if err := s.db.WithContext(ctx).Raw(listSQL, listArgs...).Scan(&rows).Error; err != nil {
		return nil, err
	}

	out := make([]TOCEntry, 0, len(rows))
	for _, r := range rows {
		entry := TOCEntry{
			ID: r.ID, ChapterNo: r.ChapterNo, Title: r.Title,
			WordCount: r.WordCount, AccessType: r.AccessType,
			IsAccessOverride: r.IsAccessOverride, PriceCoins: r.PriceCoins,
			VolumeID: r.VolumeID, VolumeTitle: r.VolumeTitle,
			Current: r.ChapterNo == currentNo,
		}
		switch {
		case purchased[r.ID] || hasBuyout:
			entry.State = "owned"
		default:
			d := s.resolver.Resolve(ctx, policy, paywall.EpisodeTarget{
				EpisodeID: r.ID, EpisodeNo: r.ChapterNo,
				AccessType: r.AccessType, BasePriceCoins: r.PriceCoins,
				IsAccessOverride: r.IsAccessOverride,
			}, user)
			switch {
			case d.Allowed:
				entry.State = "free"
			case d.AccessType == paywall.AccessVIP:
				entry.State = "vip"
			default:
				entry.State = "paid"
			}
		}
		out = append(out, entry)
	}

	return &TOCPage{
		Entries:  out,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		Volumes:  s.tocVolumes(ctx, q.BookID),
	}, nil
}

// tocVolumes 返回本书的卷摘要。按 sort_order 排序，含空卷（chapter_count=0）。
func (s *Service) tocVolumes(ctx context.Context, bookID int64) []VolumeRef {
	out := []VolumeRef{}
	_ = s.db.WithContext(ctx).Raw(`
		SELECT v.id, v.title,
		       COUNT(c.id) AS chapter_count,
		       COALESCE(MIN(c.chapter_no), 0) AS first_chapter_no,
		       COALESCE(MAX(c.chapter_no), 0) AS last_chapter_no
		FROM novel_volumes v
		LEFT JOIN novel_chapters c ON c.volume_id = v.id AND c.status = 'published'
		WHERE v.book_id = ?
		GROUP BY v.id, v.title, v.sort_order
		ORDER BY v.sort_order ASC, v.id ASC`, bookID).Scan(&out).Error
	return out
}

// LastReadIn 返回读者在本书的上次阅读位置；未登录或没有进度时返回 nil。
//
// 书架行由心跳自动创建，因此这里不需要额外的历史表：last_chapter_id 就是
// 读者最后一次停留的章节，last_para_hash 是那一段的锚点。
func (s *Service) LastReadIn(ctx context.Context, userID, bookID int64) *LastRead {
	if userID <= 0 || bookID <= 0 {
		return nil
	}
	var row struct {
		ChapterID int64  `gorm:"column:last_chapter_id"`
		ChapterNo int    `gorm:"column:last_chapter_no"`
		ParaHash  string `gorm:"column:last_para_hash"`
		Title     string `gorm:"column:title"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT b.last_chapter_id, b.last_chapter_no, COALESCE(b.last_para_hash, '') AS last_para_hash,
		       COALESCE(c.title, '') AS title
		FROM novel_bookshelves b
		LEFT JOIN novel_chapters c ON c.id = b.last_chapter_id
		WHERE b.user_id = ? AND b.book_id = ? AND b.last_chapter_id > 0`,
		userID, bookID).Scan(&row).Error; err != nil {
		return nil
	}
	if row.ChapterID <= 0 {
		return nil
	}
	return &LastRead{
		ChapterID: row.ChapterID,
		ChapterNo: row.ChapterNo,
		Title:     row.Title,
		ParaHash:  row.ParaHash,
	}
}
