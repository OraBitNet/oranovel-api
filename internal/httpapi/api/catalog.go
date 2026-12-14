// Package api 的用户侧读接口。
//
// catalog.go 提供前端 SSR 所需的公开读接口。这些端点原来只以 templ 页面形式
// 存在（旧仓库 internal/httpapi/site），前后端分离后 Next.js 的 Server Component
// 需要一份稳定的 JSON 契约，因此在这里逐项对齐旧 handler 的数据装配：字段名沿用
// 领域模型自带的 json tag，不在 HTTP 层再造一套视图模型。
//
// 全部匿名可读；登录态（OptionalSession）只用于增强（书架状态、已解锁章节、
// 是否已点赞），不影响内容可见性。
package api

import (
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/engagement"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/leaderboard"
	"git.orabit.net/orabit/oranovel-api/internal/module/forum"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// pageData 是分页响应的统一形状，与 admin 侧的 PageData 保持一致。
type pageData[T any] struct {
	Items    []T   `json:"items"`
	Total    int64 `json:"total"`
	Page     int   `json:"page"`
	PageSize int   `json:"page_size"`
}

func queryInt(c *gin.Context, key string, fallback int) int {
	raw := strings.TrimSpace(c.Query(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

func queryInt64(c *gin.Context, key string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(c.Query(key)), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// viewerID 返回当前会话用户 id（0 表示访客）。
func viewerID(c *gin.Context) int64 {
	return middleware.SessionUserID(c)
}

// CatalogHome 返回首页聚合：最新更新、热门推荐与三个榜单速览。
//
// 原实现由 internal/app 直接查服务再渲染 templ；这里把同样的三组数据
// 以 JSON 输出，前端首页 Server Component 一次请求即可完成渲染。
func (d *Deps) CatalogHome(c *gin.Context) {
	ctx := c.Request.Context()
	resp := gin.H{
		"latest":   []novel.Book{},
		"popular":  []novel.Book{},
		"rankings": []gin.H{},
	}
	if d.Novel != nil {
		// 空库时 List 返回 nil 切片，JSON 会序列化成 null；前端直接 .map 会崩。
		// 契约上这三组永远是数组，因此这里统一兜底成空切片。
		if items, _, err := d.Novel.List(ctx, novel.BookFilter{Sort: novel.SortLatest, Page: 1, PageSize: 10}); err == nil && items != nil {
			resp["latest"] = items
		}
		if items, _, err := d.Novel.List(ctx, novel.BookFilter{Sort: novel.SortHorse, Page: 1, PageSize: 10}); err == nil && items != nil {
			resp["popular"] = items
		}
	}
	if d.Leaderboard != nil {
		specs := []struct {
			title string
			board leaderboard.Board
		}{
			{"畅销榜", leaderboard.BoardBestseller},
			{"追读榜", leaderboard.BoardReadthrough},
			{"新书榜", leaderboard.BoardRising},
		}
		rankings := make([]gin.H, 0, len(specs))
		for _, sp := range specs {
			entries, err := d.Leaderboard.TopN(ctx, leaderboard.Query{
				Board: sp.board, Media: leaderboard.MediaNovel, Limit: 5,
			})
			if err != nil || len(entries) == 0 {
				continue
			}
			rankings = append(rankings, gin.H{
				"title":   sp.title,
				"board":   string(sp.board),
				"entries": entries,
			})
		}
		resp["rankings"] = rankings
	}
	httpx.OK(c, resp, "")
}

// CatalogNovels 是书库列表，支持频道、分类、标签、状态、字数、关键词与排序。
func (d *Deps) CatalogNovels(c *gin.Context) {
	if d.Novel == nil {
		httpx.Fail(c, httpx.NotFound("作品库未启用"))
		return
	}
	page := queryInt(c, "page", 1)
	pageSize := queryInt(c, "page_size", 12)
	items, total, err := d.Novel.List(c.Request.Context(), novel.BookFilter{
		Channel:    c.Query("channel"),
		CategoryID: queryInt64(c, "category_id"),
		TagID:      queryInt64(c, "tag_id"),
		Status:     c.Query("status"),
		WordRange:  c.Query("words"),
		Keyword:    c.Query("q"),
		Sort:       c.Query("sort"),
		Page:       page,
		PageSize:   pageSize,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if items == nil {
		items = []novel.Book{}
	}
	httpx.OK(c, pageData[novel.Book]{Items: items, Total: total, Page: page, PageSize: pageSize}, "")
}

// CatalogNovelDetail 返回作品详情：作品本体、目录与读者读态。
//
// 可见性走 GetVisibleBook：隐藏、下架与待删除的作品对读者等同不存在，
// 作者与管理员仍可打开（用于预览）。
func (d *Deps) CatalogNovelDetail(c *gin.Context) {
	if d.Novel == nil {
		httpx.Fail(c, httpx.NotFound("作品库未启用"))
		return
	}
	ctx := c.Request.Context()
	bookID := queryInt64(c, "id")
	if bookID <= 0 {
		bookID, _ = strconv.ParseInt(c.Param("id"), 10, 64)
	}
	if bookID <= 0 {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	uid := viewerID(c)
	book, err := d.Novel.GetVisibleBook(ctx, bookID, uid, isAdminSession(c))
	if err != nil {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	resp := gin.H{
		"book":           book,
		"toc":            []tocItem{},
		"bookmarked":     false,
		"auto_subscribe": false,
		"logged_in":      uid > 0,
		// 上次读到的一章（未登录或没读过时为 null）：详情页据此在
		// 「开始阅读」与「继续阅读」之间切换，不必再拉一次书架。
		"last_chapter": nil,
	}
	// 整本目录：详情页的锚点列表与章数统计都需要全书（PageSize=0 表示不分页）。
	if toc, terr := d.Novel.TOCPage(ctx, novel.TOCQuery{BookID: bookID, UserID: uid, Desc: c.Query("order") == "desc"}); terr == nil {
		resp["toc"] = mapTOC(toc.Entries)
	}
	if shelf, serr := d.Novel.GetShelf(ctx, uid, bookID); serr == nil && shelf != nil {
		resp["bookmarked"] = shelf.Bookmarked
		resp["auto_subscribe"] = shelf.AutoSubscribe
		if shelf.LastChapterID > 0 {
			resp["last_chapter"] = mapChapterNav(d.Novel.ChapterNavByID(ctx, bookID, shelf.LastChapterID))
		}
	}
	if d.Users != nil {
		if author, aerr := d.Users.GetByID(ctx, book.AuthorID); aerr == nil && author != nil {
			resp["author"] = gin.H{
				"id":           author.ID,
				"username":     author.Username,
				"display_name": author.DisplayName,
			}
		}
	}
	httpx.OK(c, resp, "")
}

// tocItem 是目录条目的对外形状。字段名保持与前端路由习惯一致（id 而非 chapter_id）。
type tocItem struct {
	ID               int64  `json:"id"`
	ChapterNo        int    `json:"chapter_no"`
	Title            string `json:"title"`
	WordCount        int    `json:"word_count"`
	AccessType       string `json:"access_type"`
	IsAccessOverride bool   `json:"is_access_override"`
	PriceCoins       int64  `json:"price_coins"`
	VolumeID         int64  `json:"volume_id"`
	VolumeTitle      string `json:"volume_title"`
	State            string `json:"state"`
	Current          bool   `json:"current"`
}

func mapTOC(entries []novel.TOCEntry) []tocItem {
	out := make([]tocItem, 0, len(entries))
	for _, e := range entries {
		out = append(out, tocItem{
			ID: e.ID, ChapterNo: e.ChapterNo, Title: e.Title, WordCount: e.WordCount,
			AccessType: e.AccessType, IsAccessOverride: e.IsAccessOverride,
			PriceCoins: e.PriceCoins, VolumeID: e.VolumeID, VolumeTitle: e.VolumeTitle,
			State: e.State, Current: e.Current,
		})
	}
	return out
}

// CatalogNovelTOC 返回目录窗口，供前端目录抽屉按需加载。
//
// 参数：page / page_size（默认 100，0 表示整本）、current 或 current_id
// （自动定位到当前章所在的页）、volume_id（只看某一卷）、q（按章名搜索）、
// order=desc（倒序）。响应同时给出卷摘要与读者上次阅读位置。
func (d *Deps) CatalogNovelTOC(c *gin.Context) {
	if d.Novel == nil {
		httpx.Fail(c, httpx.NotFound("作品库未启用"))
		return
	}
	bookID, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if bookID <= 0 {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	uid := viewerID(c)
	desc := c.Query("order") == "desc"
	query := novel.TOCQuery{
		BookID:    bookID,
		UserID:    uid,
		Desc:      desc,
		CurrentNo: queryInt(c, "current", 0),
		CurrentID: queryInt64(c, "current_id"),
		VolumeID:  queryInt64(c, "volume_id"),
		Keyword:   c.Query("q"),
		Page:      queryInt(c, "page", 0),
		// 缺省一窗；显式传 0 表示整本（作品详情页与旧调用方的语义）。
		PageSize: queryInt(c, "page_size", 100),
	}
	page, err := d.Novel.TOCPage(c.Request.Context(), query)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"items":     mapTOC(page.Entries),
		"total":     page.Total,
		"page":      page.Page,
		"page_size": page.PageSize,
		"order":     map[bool]string{true: "desc", false: "asc"}[desc],
		"volumes":   page.Volumes,
		"last_read": lastReadPayload(d.Novel.LastReadIn(c.Request.Context(), uid, bookID)),
	}, "")
}

// lastReadPayload 把上次阅读位置拆成对外字段；nil 原样返回，序列化为 null。
func lastReadPayload(last *novel.LastRead) any {
	if last == nil {
		return nil
	}
	return gin.H{
		"chapter_id": last.ChapterID,
		"chapter_no": last.ChapterNo,
		"title":      last.Title,
		"para_hash":  last.ParaHash,
	}
}

// mapChapterNav 把相邻章节投影成对外形状；nil 原样返回，序列化为 null。
func mapChapterNav(nav *novel.ChapterNav) any {
	if nav == nil {
		return nil
	}
	return gin.H{
		"id":         nav.ID,
		"chapter_no": nav.ChapterNo,
		"title":      nav.Title,
	}
}

// CatalogChapter 返回阅读器数据。
//
// 正文是否截断完全由领域层的付费墙判定决定，HTTP 层只负责把结果原样输出：
// 未解锁时 Paragraphs 只有试读段落且 Truncated=true，前端不得假设能拿到全文。
func (d *Deps) CatalogChapter(c *gin.Context) {
	if d.Novel == nil {
		httpx.Fail(c, httpx.NotFound("作品库未启用"))
		return
	}
	bookID, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	chapterID, _ := strconv.ParseInt(c.Param("cid"), 10, 64)
	if bookID <= 0 || chapterID <= 0 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	uid := viewerID(c)
	admin := isAdminSession(c)
	view, err := d.Novel.LoadReader(c.Request.Context(), novel.ReaderRequest{
		UserID: uid, BookID: bookID, ChapterID: chapterID,
		CanPreviewHidden: admin,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// TTSAudioURL 是存储键，绝不直接暴露；只在合成完成后给出可下载的相对路径。
	audioReady := view.TTSAudioURL != ""
	// audio_status 让播放器能区分「没做过」「正在做」与「做失败了」：
	// 前两者显示作者的生成入口，失败则显示重试，读者不会一直等一句空话。
	audioStatus := novel.TTSNone
	if audioReady {
		audioStatus = novel.TTSReady
	} else if view.Chapter.TTSStatus != "" {
		audioStatus = view.Chapter.TTSStatus
	}
	// worker 停机或崩溃时章节会一直停在 generating，按请求时间兜底成失败态。
	stale := false
	if audioStatus == novel.TTSGenerating && view.Chapter.TTSRequestedAt != nil &&
		time.Since(*view.Chapter.TTSRequestedAt) > novel.TTSStaleAfter {
		audioStatus = novel.TTSFailed
		stale = true
	}
	canRequest := uid > 0 && (view.Book.AuthorID == uid || admin) && !audioReady
	// 听书整体开关关闭时不渲染任何入口：连已生成的音频也不暴露，
	// 否则读者会看到一个进了也播不了的胶囊。
	ttsEnabled := d.TTSResolver != nil && d.TTSResolver.Current() != nil
	// 失败原因只给作者与管理员看，读者只需要知道「暂不可用」。
	audioError := ""
	if canRequest {
		audioError = strings.TrimSpace(view.Chapter.TTSError)
		if stale {
			audioError = "合成超时，请重新生成"
		}
	}
	httpx.OK(c, gin.H{
		"book":           view.Book,
		"chapter":        view.Chapter,
		"decision":       view.Decision,
		"paragraphs":     view.Paragraphs,
		"truncated":      view.Truncated,
		"quote":          view.Quote,
		"auto_subscribe": view.AutoSubscribe,
		"logged_in":      view.LoggedIn,
		"prev_chapter":   mapChapterNav(view.Prev),
		"next_chapter":   mapChapterNav(view.Next),
		"para_stats":     view.ParaStats,
		"circle_href":    view.CircleHref,
		"audio_ready":    audioReady,
		"audio_status":   audioStatus,
		// 只有作者与管理员能触发合成（POST .../tts 的权限是同一套判定）。
		// 前端据此决定是显示「生成听书」还是「作者尚未生成」。
		"can_request_audio": canRequest,
		// 前端据此决定是否渲染右下角的听书入口（后台「启用听书」的开关）。
		"tts_enabled":    ttsEnabled,
		"audio_error":    audioError,
		"audio_duration": view.TTSDurationSecs,
		"audio_url": map[bool]string{
			true:  "/api/v1/user/novels/" + strconv.FormatInt(bookID, 10) + "/chapters/" + strconv.FormatInt(chapterID, 10) + "/audio",
			false: "",
		}[audioReady],
	}, "")
}

// CatalogReviews 返回作品书评列表。
func (d *Deps) CatalogReviews(c *gin.Context) {
	if d.Novel == nil {
		httpx.Fail(c, httpx.NotFound("作品库未启用"))
		return
	}
	bookID, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if bookID <= 0 {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	reviews, err := d.Novel.ListReviews(c.Request.Context(), bookID, queryInt(c, "limit", 50))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": reviews}, "")
}

// CatalogCategories 返回分类树。
func (d *Deps) CatalogCategories(c *gin.Context) {
	if d.NovelTaxonomy == nil {
		httpx.Fail(c, httpx.NotFound("分类未启用"))
		return
	}
	items, err := d.NovelTaxonomy.ListCategories(c.Request.Context(), "novel", false)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// CatalogTags 返回标签列表。
func (d *Deps) CatalogTags(c *gin.Context) {
	if d.NovelTaxonomy == nil {
		httpx.Fail(c, httpx.NotFound("标签未启用"))
		return
	}
	items, err := d.NovelTaxonomy.ListTags(c.Request.Context(), "novel")
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// CatalogSearch 同时搜索作品、书友圈主题与用户。
func (d *Deps) CatalogSearch(c *gin.Context) {
	keyword := strings.TrimSpace(c.Query("q"))
	if keyword == "" {
		httpx.OK(c, gin.H{"books": []novel.Book{}, "topics": []any{}, "users": []any{}}, "")
		return
	}
	ctx := c.Request.Context()
	resp := gin.H{
		"books":  []novel.Book{},
		"topics": []any{},
		"users":  []any{},
	}
	if d.Novel != nil {
		if items, _, err := d.Novel.List(ctx, novel.BookFilter{Keyword: keyword, Page: 1, PageSize: 12}); err == nil {
			resp["books"] = items
		}
	}
	// 论坛按模块装配；未启用时返回空列表而不是 404，避免前端区分两套分支。
	if d.Forum != nil {
		if topics, _, err := d.Forum.SearchTopics(ctx, keyword, 1, 10); err == nil {
			resp["topics"] = topics
		}
	}
	if d.Users != nil {
		// 只输出 id/username/display_name：User 的 json tag 已排除邮箱与登录 IP，
		// 但搜索结果仍按最小字段集返回，避免把完整用户对象暴露给匿名访客。
		if users, _, err := d.Users.List(ctx, keyword, "", 1, 20); err == nil {
			out := make([]gin.H, 0, len(users))
			for _, u := range users {
				out = append(out, gin.H{
					"id": u.ID, "username": u.Username, "display_name": chooseDisplayName(u.DisplayName, u.Username),
				})
			}
			resp["users"] = out
		}
	}
	httpx.OK(c, resp, "")
}

// CatalogLists 返回公开书单广场。
func (d *Deps) CatalogLists(c *gin.Context) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.NotFound("书单未启用"))
		return
	}
	page := queryInt(c, "page", 1)
	size := queryInt(c, "page_size", 12)
	items, total, err := d.Engagement.PublicLists(c.Request.Context(), c.Query("type"), c.Query("sort"), page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if items == nil {
		items = []engagement.UserCuratedList{}
	}
	httpx.OK(c, pageData[engagement.UserCuratedList]{
		Items: items, Total: total, Page: page, PageSize: size,
	}, "")
}

// CatalogListDetail 返回书单详情与条目。
func (d *Deps) CatalogListDetail(c *gin.Context) {
	if d.Engagement == nil {
		httpx.Fail(c, httpx.NotFound("书单未启用"))
		return
	}
	listID, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if listID <= 0 {
		httpx.Fail(c, httpx.NotFound("书单不存在"))
		return
	}
	list, items, err := d.Engagement.ListDetail(c.Request.Context(), viewerID(c), listID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"list": list, "items": items}, "")
}

// CatalogForumIndex 返回书友圈版块列表。
func (d *Deps) CatalogForumIndex(c *gin.Context) {
	if d.Forum == nil {
		httpx.Fail(c, httpx.NotFound("书友圈未启用"))
		return
	}
	plates, err := d.Forum.ListPlates(c.Request.Context(), false, 0)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": plates}, "")
}

// CatalogForumPlate 返回单个版块与其主题分页。
func (d *Deps) CatalogForumPlate(c *gin.Context) {
	if d.Forum == nil {
		httpx.Fail(c, httpx.NotFound("书友圈未启用"))
		return
	}
	ctx := c.Request.Context()
	plate, err := d.Forum.PlateBySlug(ctx, c.Param("slug"))
	if err != nil || plate == nil {
		httpx.Fail(c, httpx.NotFound("版块不存在"))
		return
	}
	page := queryInt(c, "page", 1)
	topics, total, err := d.Forum.ListTopics(ctx, forum.TopicFilter{
		PlateID:  plate.ID,
		CircleID: queryInt64(c, "circle_id"),
		Tab:      c.Query("tab"),
	}, page, 20)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if topics == nil {
		topics = []forum.Topic{}
	}
	httpx.OK(c, gin.H{
		"plate": plate,
		"page":  pageData[forum.Topic]{Items: topics, Total: total, Page: page, PageSize: 20},
	}, "")
}

// CatalogForumTopic 返回主题详情（含分页回复）。
//
// 访问判定由领域层的 Decision 决定：未解锁时只给出 preview，hidden_html
// 为空，不泄漏付费内容。
func (d *Deps) CatalogForumTopic(c *gin.Context) {
	if d.Forum == nil {
		httpx.Fail(c, httpx.NotFound("书友圈未启用"))
		return
	}
	topicID, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if topicID <= 0 {
		httpx.Fail(c, httpx.NotFound("主题不存在"))
		return
	}
	view, err := d.Forum.TopicDetail(c.Request.Context(), topicID,
		d.forumViewer(c), queryInt(c, "page", 1), 20)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, view, "")
}

// CatalogProfile 返回公开用户主页。
//
// 只输出公开字段：邮箱、登录 IP 等由 User 的 json tag 排除在外；隐私设置
// （profile 的 prefs）原样带出，由前端决定隐藏哪些板块。
func (d *Deps) CatalogProfile(c *gin.Context) {
	if d.Users == nil {
		httpx.Fail(c, httpx.NotFound("用户服务未启用"))
		return
	}
	ctx := c.Request.Context()
	u, err := d.Users.GetByUsername(ctx, c.Param("username"))
	if err != nil || u == nil || u.Status != "active" {
		httpx.Fail(c, httpx.NotFound("用户不存在"))
		return
	}
	profile, _ := d.Users.GetProfile(ctx, u.ID)
	resp := gin.H{
		"user":       u,
		"avatar_url": d.AvatarURL(ctx, u.AvatarAttachment),
		"profile":    profile,
		"is_self":    viewerID(c) == u.ID,
		"viewer_id":  viewerID(c),
	}
	if d.Levels != nil {
		if progress, lerr := d.Levels.Progress(ctx, u.ID); lerr == nil {
			resp["level"] = progress
		}
		if badges, berr := d.Levels.BadgesOf(ctx, u.ID); berr == nil {
			resp["badges"] = badges
		}
	}
	if d.Novel != nil {
		if books, _, lerr := d.Novel.List(ctx, novel.BookFilter{AuthorID: u.ID, Page: 1, PageSize: 12}); lerr == nil {
			if books == nil {
				books = []novel.Book{}
			}
			resp["works"] = books
		}
	}
	httpx.OK(c, resp, "")
}

// isAdminSession 判断当前会话是否带 admin 角色。
//
// 与 JWT 侧的 RequireAdminRole 不同：这里只是「作者与管理员可以预览未发布
// 作品」的判定，不做准入拦截。
func isAdminSession(c *gin.Context) bool {
	for _, r := range middleware.SessionRoles(c) {
		if r == "admin" {
			return true
		}
	}
	return false
}

// forumViewer 构造论坛访问视图：会员等级、用户等级与管理员标记。
func (d *Deps) forumViewer(c *gin.Context) forum.Viewer {
	uid := viewerID(c)
	v := forum.Viewer{UserID: uid}
	if uid <= 0 {
		return v
	}
	ctx := c.Request.Context()
	if d.Membership != nil {
		v.VIPLevel = d.Membership.Level(ctx, uid)
	}
	if d.Levels != nil {
		v.UserLevel = d.Levels.Level(ctx, uid)
	} else {
		v.UserLevel = 1
	}
	v.IsAdmin = isAdminSession(c)
	return v
}

// chooseDisplayName 昵称为空时回落到用户名。
func chooseDisplayName(display, username string) string {
	if strings.TrimSpace(display) == "" {
		return username
	}
	return display
}
