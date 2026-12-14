package api

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/ident"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// studioCreateKey 取建章幂等键。
//
// 与资金操作不同，这里允许缺省：老客户端不带请求头时行为不变（每次都是
// 新建）。带了就必须是合法键 —— 幂等键格式不对说明客户端在瞎拼，宁可当场
// 报错，也不要让它落到库里变成一个永远只命中自己的「伪幂等」。
func studioCreateKey(c *gin.Context) (string, bool) {
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" {
		return "", true
	}
	if !ident.ValidOperationKey(key) {
		httpx.Fail(c, httpx.BadRequest("invalid_idempotency_key", "幂等键格式无效"))
		return "", false
	}
	return key, true
}

// 创作者工作台 /studio 的 JSON 接口。
//
// 鉴权模型：必须是已登录用户，并且是该作品的 author_id；管理员可代管任意
// 作品。归属不符一律 404（不返回 403），避免泄漏作品是否存在。
//
// 与旧实现的差异：码字台的自动保存不再返回 HTML 片段，而是 JSON 回执；
// 发布与定时发布也不再 303 跳转，由前端决定下一步去哪。

// requireStudio 校验登录 + 小说模块可用。
func (d *Deps) requireStudio(c *gin.Context) (int64, bool) {
	if d.Novel == nil {
		httpx.Fail(c, httpx.NotFound("创作台未启用"))
		return 0, false
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return 0, false
	}
	return uid, true
}

// ownBook 读取作品并校验归属（管理员可代管）。
func (d *Deps) ownBook(c *gin.Context, bookID, uid int64) (*novel.NovelBook, bool) {
	book, err := d.Novel.GetBook(c.Request.Context(), bookID)
	if err != nil || book == nil || (book.AuthorID != uid && !isAdminSession(c)) {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return nil, false
	}
	return book, true
}

// StudioHome 创作台首页：我的作品与稿费概览。
//
// GET /api/v1/user/studio
func (d *Deps) StudioHome(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	books, err := d.Novel.StudioBooks(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if books == nil {
		books = nil
	}
	httpx.OK(c, gin.H{"books": books}, "")
}

// StudioBookCreate 新建作品。
//
// POST /api/v1/user/studio/books  {title, synopsis, cover_url, category_id, channel, tag_ids, ...}
func (d *Deps) StudioBookCreate(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	var body struct {
		Title     string  `json:"title"`
		Synopsis  string  `json:"synopsis"`
		CoverURL  string  `json:"cover_url"`
		Category  int64   `json:"category_id"`
		Channel   string  `json:"channel"`
		FreeCount *int    `json:"free_chapter_count"`
		Per1000   *int64  `json:"price_per_thousand"`
		VipBP     *int64  `json:"vip_discount_bp"`
		Buyout    *int64  `json:"buyout_price_coins"`
		Paywall   string  `json:"paywall_mode"`
		TagIDs    []int64 `json:"tag_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		httpx.Fail(c, httpx.BadRequest("invalid_title", "作品标题不能为空"))
		return
	}
	if body.Category <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_category", "请选择作品分类"))
		return
	}
	in := novel.BookInput{
		AuthorID: uid, CategoryID: body.Category, Channel: strings.TrimSpace(body.Channel),
		Title: title, Synopsis: strings.TrimSpace(body.Synopsis),
		CoverURL: strings.TrimSpace(body.CoverURL), PaywallMode: strings.TrimSpace(body.Paywall),
		FreeChapterCount: body.FreeCount,
		PricePerThousand: body.Per1000, VIPDiscountBP: body.VipBP, BuyoutPriceCoins: body.Buyout,
	}
	book, err := d.Novel.CreateBook(c.Request.Context(), in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 标签是创建之后的独立写入；失败不回滚作品——书已经建好了，
	// 作者可以在作品页补标签。
	tagIDs := d.emptyValidTags(c, body.TagIDs)
	if len(tagIDs) > 0 && d.NovelTaxonomy != nil {
		if err := d.NovelTaxonomy.SetBookTags(c.Request.Context(), book.ID, tagIDs); err != nil && d.Log != nil {
			d.Log.Warn("保存作品标签失败", "book_id", book.ID, "err", err)
		}
	}
	d.audit(c, "studio.book.create", "novel_book", intToString(book.ID),
		map[string]any{"title": book.Title})
	httpx.OK(c, gin.H{"book": book}, "作品已创建")
}

// StudioBook 作品详情：元数据 + 收费设置 + 统计 + 章节分页。
//
// GET /api/v1/user/studio/books/:id?status=&audit=&q=&order=&page=
func (d *Deps) StudioBook(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	page, size := httpx.Paginate(c)
	chapters, total, err := d.Novel.ListChaptersPage(ctx, novel.ChapterQuery{
		BookID: bookID, Status: strings.TrimSpace(c.Query("status")),
		AuditStatus: strings.TrimSpace(c.Query("audit")),
		Keyword:     strings.TrimSpace(c.Query("q")),
		Desc:        c.Query("order") != "asc",
		Page:        page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 没有章节时 ListChaptersPage 返回 nil 切片，JSON 会序列化成 null。
	// 前端 `chapters.items.map(...)` 撞上 null 直接抛 TypeError，
	// 整个创作台作品页 500（React error #441）。与 catalog 的首页同样的问题。
	if chapters == nil {
		chapters = []novel.ChapterListRow{}
	}
	stats, _ := d.Novel.StudioStats(ctx, bookID, book.AuthorID)
	resp := gin.H{
		"book":     book,
		"stats":    stats,
		"chapters": httpx.NewPage(chapters, total, page, size),
	}
	// 「上次写到哪」：新建章节页用它提示还有草稿没写完。取不到就不给这个键
	// （前端据此不显示提示），不让一条提示把整个作品详情带成 500。
	if recent, rerr := d.Novel.LatestChapter(ctx, bookID); rerr == nil && recent != nil {
		resp["recent_chapter"] = recent
	}
	if d.NovelTaxonomy != nil {
		if ids, terr := d.NovelTaxonomy.BookTagIDs(ctx, bookID); terr == nil {
			resp["tag_ids"] = ids
		}
	}
	httpx.OK(c, resp, "")
}

// StudioUpdateBook 保存作品信息（标题、简介、封面、分类、频道、标签）。
//
// PATCH /api/v1/user/studio/books/:id
//
// 未出现的字段不修改；出现且为空串表示清空（简介、封面）。封面走
// /books/:id/cover 上传，这里接受空串只是为了「移除封面」这一步。
func (d *Deps) StudioUpdateBook(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	if _, ok := d.ownBook(c, bookID, uid); !ok {
		return
	}
	var body struct {
		Title    *string  `json:"title"`
		Synopsis *string  `json:"synopsis"`
		CoverURL *string  `json:"cover_url"`
		Category *int64   `json:"category_id"`
		Channel  *string  `json:"channel"`
		TagIDs   *[]int64 `json:"tag_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	in := novel.BookPatch{
		Title:      body.Title,
		Synopsis:   body.Synopsis,
		CoverURL:   body.CoverURL,
		CategoryID: body.Category,
		Channel:    body.Channel,
	}
	if _, err := d.Novel.PatchBook(c.Request.Context(), bookID, uid, in); err != nil {
		httpx.Fail(c, err)
		return
	}
	// 标签用「谁提交谁替换」：未提交就原样保留。
	if body.TagIDs != nil && d.NovelTaxonomy != nil {
		if err := d.NovelTaxonomy.SetBookTags(c.Request.Context(), bookID,
			d.emptyValidTags(c, *body.TagIDs)); err != nil {
			httpx.Fail(c, err)
			return
		}
	}
	d.audit(c, "studio.book.update", "novel_book", intToString(bookID), nil)
	httpx.OK(c, gin.H{"saved": true}, "已保存")
}

// emptyValidTags 过滤掉不存在的标签 id（id 由客户端提交，不可直接信任）。
func (d *Deps) emptyValidTags(c *gin.Context, ids []int64) []int64 {
	if len(ids) == 0 || d.NovelTaxonomy == nil {
		return nil
	}
	list, err := d.NovelTaxonomy.ListTags(c.Request.Context(), "novel")
	if err != nil {
		return nil
	}
	valid := make(map[int64]bool, len(list))
	for _, t := range list {
		valid[t.ID] = true
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if valid[id] {
			out = append(out, id)
		}
	}
	return out
}

// StudioSetVisibility 切换隐藏 / 下架 / 公开。
//
// PUT /api/v1/user/studio/books/:id/visibility  {visibility, note}
func (d *Deps) StudioSetVisibility(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	var body struct {
		Visibility string `json:"visibility"`
		Note       string `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Novel.SetVisibility(c.Request.Context(), book.ID, book.AuthorID,
		novel.VisibilityInput{Visibility: body.Visibility, Note: body.Note}); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.book.visibility", "novel_book", intToString(bookID),
		map[string]any{"visibility": body.Visibility})
	msg := map[string]string{
		novel.VisibilityHidden:   "作品已隐藏：读者搜不到，你仍可继续写章节。",
		novel.VisibilityOffShelf: "作品已下架：读者无法阅读，章节写作暂停。",
		novel.VisibilityPublic:   "作品已恢复公开。",
	}[body.Visibility]
	httpx.OK(c, gin.H{"visibility": body.Visibility}, msg)
}

// StudioRequestDeletion 申请删除作品（进入冷却冻结）。
//
// POST /api/v1/user/studio/books/:id/delete  {reason}
func (d *Deps) StudioRequestDeletion(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&body)
	policy := novel.DeletePolicy{}
	if d.Setting != nil {
		policy = novel.DeletePolicyFrom(c.Request.Context(), d.Setting.Get)
	}
	updated, err := d.Novel.RequestDeletion(c.Request.Context(), book.ID, book.AuthorID,
		novel.RequestDeletionInput{Reason: body.Reason, Cooldown: policy.Cooldown})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.book.delete_request", "novel_book", intToString(bookID),
		map[string]any{"reason": body.Reason})
	httpx.OK(c, gin.H{"book": updated, "manual_review": policy.ManualReview},
		"删除申请已提交，作品进入冻结状态")
}

// StudioCancelDeletion 撤销删除申请。
//
// POST /api/v1/user/studio/books/:id/delete/cancel
func (d *Deps) StudioCancelDeletion(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	if err := d.Novel.CancelDeletion(c.Request.Context(), book.ID, book.AuthorID); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.book.delete_cancel", "novel_book", intToString(bookID), nil)
	httpx.OK(c, gin.H{"cancelled": true}, "已撤销删除申请")
}

// StudioUpdatePaywall 保存收费设置并立即重算整本书的章节定价。
//
// PUT /api/v1/user/studio/books/:id/paywall
func (d *Deps) StudioUpdatePaywall(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	var body struct {
		PaywallMode      string  `json:"paywall_mode"`
		FreeChapterCount *int    `json:"free_chapter_count"`
		PricePerThousand *int64  `json:"price_per_thousand"`
		VIPDiscountBP    *int64  `json:"vip_discount_bp"`
		BuyoutPriceCoins *int64  `json:"buyout_price_coins"`
		BatchDiscount    *string `json:"batch_discount_json"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	in := novel.PaywallInput{
		PaywallMode:      strings.TrimSpace(body.PaywallMode),
		FreeChapterCount: body.FreeChapterCount, PricePerThousand: body.PricePerThousand,
		VIPDiscountBP: body.VIPDiscountBP, BuyoutPriceCoins: body.BuyoutPriceCoins,
	}
	if body.BatchDiscount != nil {
		in.BatchDiscountJSON = strings.TrimSpace(*body.BatchDiscount)
	}
	updated, affected, err := d.Novel.UpdatePaywallSettings(c.Request.Context(), bookID, book.AuthorID, in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.book.paywall", "novel_book", intToString(bookID),
		map[string]any{"affected": affected})
	httpx.OK(c, gin.H{"book": updated, "affected": affected},
		"已保存并重算 "+intToString(int64(affected))+" 章")
}

// StudioChapter 码字台：读取单个章节（含待审副本状态）。
//
// GET /api/v1/user/studio/books/:id/chapters/:cid
func (d *Deps) StudioChapter(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	if _, ok := d.ownBook(c, bookID, uid); !ok {
		return
	}
	ch, err := d.Novel.GetChapter(c.Request.Context(), chapterID)
	if err != nil || ch == nil || ch.BookID != bookID {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	httpx.OK(c, gin.H{"chapter": studioChapterView(ch)}, "")
}

// studioChapterView 是码字台需要的章节视图。
//
// NovelChapter.ContentText 的 json tag 是 `-`：正文刻意不被通用序列化带出，
// 以免某个列表接口顺手把全文吐给读者。码字台是唯一的例外，因此在这里
// 显式挑字段返回，而不是放宽模型上的 tag。
func studioChapterView(ch *novel.NovelChapter) gin.H {
	return gin.H{
		"id": ch.ID, "book_id": ch.BookID, "volume_id": ch.VolumeID,
		"chapter_no": ch.ChapterNo, "title": ch.Title, "word_count": ch.WordCount,
		"access_type": ch.AccessType, "price_coins": ch.PriceCoins,
		"is_access_override": ch.IsAccessOverride,
		"status":             ch.Status, "audit_status": ch.AuditStatus,
		"content_text":         ch.ContentText,
		"author_note":          ch.AuthorNote,
		"pending_title":        ch.PendingTitle,
		"has_pending":          ch.AuditStatus == novel.AuditPending,
		"audit_reject_reason":  ch.AuditRejectReason,
		"tts_status":           ch.TTSStatus,
		"published_at":         ch.PublishedAt,
		"scheduled_publish_at": ch.ScheduledPublishAt,
		"created_at":           ch.CreatedAt,
		"updated_at":           ch.UpdatedAt,
	}
}

// studioChapterInput 是章节保存的请求体。
type studioChapterInput struct {
	Title            string `json:"title"`
	ContentText      string `json:"content_text"`
	AuthorNote       string `json:"author_note"`
	VolumeID         int64  `json:"volume_id"`
	AccessType       string `json:"access_type"`
	PriceCoins       int64  `json:"price_coins"`
	IsAccessOverride bool   `json:"is_access_override"`
	// Publish 为真时保存后立即发布（等价于旧表单的 action=publish）。
	Publish bool `json:"publish"`
}

func (in studioChapterInput) toNovel() novel.ChapterInput {
	return novel.ChapterInput{
		Title:            strings.TrimSpace(in.Title),
		ContentText:      strings.ReplaceAll(in.ContentText, "\r\n", "\n"),
		AuthorNote:       strings.TrimSpace(in.AuthorNote),
		VolumeID:         in.VolumeID,
		AccessType:       strings.TrimSpace(in.AccessType),
		PriceCoins:       in.PriceCoins,
		IsAccessOverride: in.IsAccessOverride,
	}
}

// StudioChapterCreate 新建章节（草稿），可选立即发布。
//
// POST /api/v1/user/studio/books/:id/chapters
//
// 带 Idempotency-Key 时幂等：同一个键重复提交只会建出一章，重放的那次
// 响应里 replayed 为真。码字台的自动建章正是靠它挡住「响应丢了就再来一笔」。
func (d *Deps) StudioChapterCreate(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.NotFound("作品不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	var body studioChapterInput
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	createKey, ok := studioCreateKey(c)
	if !ok {
		return
	}
	input := body.toNovel()
	input.CreateKey = createKey
	// 发布即对外可见：Gate 前置在落库之前，block 命中时整笔建章不发生。
	// targetID 未知（章节还没建），任务由落库后的 bindGateTarget 回填投递。
	var gateTaskID int64
	if body.Publish {
		var ok bool
		gateTaskID, ok = d.gateChapterContent(c, book.AuthorID, input.Title, input.ContentText, 0)
		if !ok {
			return
		}
	}
	ch, err := d.Novel.SaveChapter(c.Request.Context(), bookID, book.AuthorID, input)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	replayed := ch.Replayed
	if body.Publish {
		published, err := d.Novel.PublishChapter(c.Request.Context(), ch.ID, book.AuthorID)
		if err != nil {
			httpx.Fail(c, err)
			return
		}
		ch = published
	}
	d.bindGateTarget(c, gateTaskID, ch.ID)
	msg := "章节已保存"
	if replayed {
		msg = "章节已存在"
	}
	httpx.OK(c, gin.H{"chapter": studioChapterView(ch), "replayed": replayed}, msg)
}

// StudioChapterUpdate 保存章节。已上架章节的正文走 A/B 待审副本。
//
// PUT /api/v1/user/studio/books/:id/chapters/:cid
func (d *Deps) StudioChapterUpdate(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	var body studioChapterInput
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	// 保存/发布前的审核门禁：已发布章节的修文拦 block 级词，发布动作走
	// 完整漏斗。语义见 gateChapterSave。
	if _, ok := d.gateChapterSave(c, book.AuthorID, chapterID, body.toNovel(), body.Publish); !ok {
		return
	}
	ch, err := d.Novel.UpdateChapter(c.Request.Context(), chapterID, book.AuthorID, body.toNovel())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 已上架章节的修订副本需要投递 L3 语义审核才会被转正。
	d.enqueueChapterRevision(c, chapterID, book.AuthorID)
	if body.Publish {
		if _, err := d.Novel.PublishChapter(c.Request.Context(), ch.ID, book.AuthorID); err != nil {
			httpx.Fail(c, err)
			return
		}
	}
	httpx.OK(c, gin.H{"chapter": ch}, "已保存")
}

// enqueueChapterRevision 把已发布章节的待审修文副本投递到 L3 语义审核。
func (d *Deps) enqueueChapterRevision(c *gin.Context, chapterID, authorID int64) {
	if d.ModerationAudit == nil || d.Novel == nil || chapterID <= 0 {
		return
	}
	ctx := c.Request.Context()
	ch, err := d.Novel.GetChapter(ctx, chapterID)
	if err != nil || ch == nil || ch.AuditStatus != novel.AuditPending {
		return
	}
	if _, err := d.ModerationAudit.SubmitChapterRevision(
		ctx, chapterID, authorID, ch.PendingTitle, ch.PendingContentText); err != nil && d.Log != nil {
		d.Log.Warn("投递章节修文审核失败", "chapter_id", chapterID, "err", err)
	}
}

// gateChapterContent 对即将对外可见的章节正文跑三级审核漏斗。
//
// block → 写好 403 响应并返回 ok=false，调用方直接 return（不入库不发布）；
// review → 建审核任务返回 taskID：targetID 已知时立即入队，未知（建章阶段）
// 由调用方落库后 bindGateTarget 回填投递；其余放行。
//
// 章节没有可见性列，review 命中一律「先发后审」：任务仅供 L3 抽样与人工
// 把关，发现违规由后台下架。不做草稿卡审——L3 safe 后没有自动发布的
// 闭环，作者侧会出现永远发不出去的章节。
func (d *Deps) gateChapterContent(c *gin.Context, authorID int64, title, content string, targetID int64) (int64, bool) {
	if d.ModerationAudit == nil {
		return 0, true
	}
	res, err := d.ModerationAudit.Gate(c.Request.Context(), moderation.GateInput{
		TargetType: moderation.TargetNovelChapter, TargetID: targetID, AuthorID: authorID,
		Title: title, Content: title + "\n" + content,
		SupportsShadow: false,
		DeferEnqueue:   targetID <= 0,
	})
	if err != nil {
		if ae, ok := gateBlockedError(err); ok {
			httpx.Fail(c, ae)
		} else {
			httpx.Fail(c, err)
		}
		return 0, false
	}
	return res.TaskID, true
}

// precheckChapterContent 只跑 L1：block 级词直接 403 拒绝，不生成待审副本。
// review 级词放行——副本的 L2/L3 由 enqueueChapterRevision →
// SubmitChapterRevision 闭环负责，这里不重复建任务。
// 返回 ok=false 时已写好响应，调用方直接 return。
func (d *Deps) precheckChapterContent(c *gin.Context, title, content string) bool {
	if d.ModerationAudit == nil {
		return true
	}
	r := d.ModerationAudit.Precheck(title + "\n" + content)
	if !r.IsBlocked() {
		return true
	}
	httpx.Fail(c, httpx.New(403, "content_blocked",
		"内容含违禁词："+r.Blocked[0].Word, map[string]any{"hits": r.Blocked}))
	return false
}

// gateChapterSave 章节保存（含自动保存）与发布动作前的审核门禁。
//
//   - 已发布章节内容有变：只拦 block 级词（修文副本的 L2/L3 由
//     SubmitChapterRevision 闭环）；publish=true 会立即转正副本上线，
//     与首发同漏斗建任务（先发后审）。
//   - 未发布章节带发布动作：完整漏斗建任务（首发审核）。
//   - 其余（草稿保存、无变更的空保存）放行。
//
// 读不到章节时放行——业务路径会给出准确的 404 / 权限错误。
// 返回 taskID 供落库后 bindGateTarget 回填；ok=false 时已写好响应。
func (d *Deps) gateChapterSave(c *gin.Context, authorID, chapterID int64, in novel.ChapterInput, publish bool) (int64, bool) {
	if d.ModerationAudit == nil || d.Novel == nil {
		return 0, true
	}
	ch, err := d.Novel.GetChapter(c.Request.Context(), chapterID)
	if err != nil || ch == nil || ch.ID == 0 {
		return 0, true
	}
	if ch.Status == novel.ChapterPublished {
		// 基线与 UpdateChapter 的待审副本逻辑一致：已进入待审时副本是
		// 基线，否则线上正文是基线。内容没变不拦截，避免打开编辑页
		// 的空保存误伤。
		baseTitle, baseContent := ch.Title, ch.ContentText
		if ch.AuditStatus == novel.AuditPending {
			baseTitle, baseContent = ch.PendingTitle, ch.PendingContentText
		}
		if in.Title == baseTitle && in.ContentText == baseContent {
			return 0, true
		}
		if publish {
			return d.gateChapterContent(c, authorID, in.Title, in.ContentText, chapterID)
		}
		return 0, d.precheckChapterContent(c, in.Title, in.ContentText)
	}
	if !publish {
		return 0, true
	}
	return d.gateChapterContent(c, authorID, in.Title, in.ContentText, chapterID)
}

// StudioChapterPublish 立即发布章节。
//
// POST /api/v1/user/studio/books/:id/chapters/:cid/publish
func (d *Deps) StudioChapterPublish(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	// 发布前的审核门禁。即将上线的文本以待审副本为优先：已发布章节带
	// 待审副本时，PublishChapter 会先转正副本再置为 published，审的必须
	// 是副本内容。首发（draft 章节）审线上正文。block 拒绝发布，review
	// 建任务先发后审。
	if d.ModerationAudit != nil && d.Novel != nil {
		cur, gerr := d.Novel.GetChapter(c.Request.Context(), chapterID)
		if gerr == nil && cur != nil && cur.ID != 0 {
			title, content := cur.Title, cur.ContentText
			if cur.AuditStatus == novel.AuditPending && cur.PendingContentText != "" {
				title, content = cur.PendingTitle, cur.PendingContentText
			}
			gateTask, gok := d.gateChapterContent(c, book.AuthorID, title, content, chapterID)
			if !gok {
				return
			}
			_ = gateTask // targetID 已知，Gate 内部已直接入队
		}
	}
	ch, err := d.Novel.PublishChapter(c.Request.Context(), chapterID, book.AuthorID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"chapter": studioChapterView(ch)}, "已发布")
}

// StudioChapterSchedule 定时发布。
//
// POST /api/v1/user/studio/books/:id/chapters/:cid/schedule  {schedule_at: RFC3339}
func (d *Deps) StudioChapterSchedule(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	var body struct {
		ScheduleAt string `json:"schedule_at"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	at, perr := parseStudioTime(body.ScheduleAt, d.Loc)
	if perr != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_schedule_at", "发布时间格式无效，请用 YYYY-MM-DD HH:MM"))
		return
	}
	ch, err := d.Novel.ScheduleChapter(c.Request.Context(), chapterID, book.AuthorID, at)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"chapter": studioChapterView(ch)}, "已设置定时发布")
}

// StudioChapterAutosave 30 秒自动保存：只写正文与标题，不改变发布状态。
//
// POST /api/v1/user/studio/books/:id/chapters/:cid/autosave
func (d *Deps) StudioChapterAutosave(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	var body studioChapterInput
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	// 自动保存也会为已发布章节生成待审副本：block 级词在这里拦下，
	// 让作者在编辑器里立刻看到拒绝原因，而不是等人工审核驳回。
	// autosave 不改发布状态，publish 恒为 false。
	if _, ok := d.gateChapterSave(c, book.AuthorID, chapterID, body.toNovel(), false); !ok {
		return
	}
	ch, err := d.Novel.UpdateChapter(c.Request.Context(), chapterID, book.AuthorID, body.toNovel())
	if err != nil {
		httpx.Fail(c, httpx.New(422, "autosave_failed", "自动保存失败", nil))
		return
	}
	d.enqueueChapterRevision(c, chapterID, book.AuthorID)
	httpx.OK(c, gin.H{
		"chapter_id": ch.ID, "saved_at": time.Now().In(d.Loc).Format(time.RFC3339),
	}, "已自动保存")
}

// StudioChapterDelete 删除草稿 / 定时章节。
//
// DELETE /api/v1/user/studio/books/:id/chapters/:cid
func (d *Deps) StudioChapterDelete(c *gin.Context) {
	uid, ok := d.requireStudio(c)
	if !ok {
		return
	}
	bookID, ok1 := pathID(c, "id")
	chapterID, ok2 := pathID(c, "cid")
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.NotFound("章节不存在"))
		return
	}
	book, ok := d.ownBook(c, bookID, uid)
	if !ok {
		return
	}
	if err := d.Novel.DeleteChapter(c.Request.Context(), chapterID, book.AuthorID); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"deleted": true}, "已删除")
}

// StudioPrecheck 编辑器实时敏感词预检（只跑 L1，不写库）。
//
// POST /api/v1/user/studio/precheck  {text}
func (d *Deps) StudioPrecheck(c *gin.Context) {
	if _, ok := d.requireStudio(c); !ok {
		return
	}
	if d.ModerationAudit == nil {
		httpx.OK(c, gin.H{"blocked": false, "hits": []any{}}, "")
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	res := d.ModerationAudit.Precheck(body.Text)
	httpx.OK(c, gin.H{
		"blocked": res.IsBlocked(),
		"hits":    res.HitWords(),
	}, "")
}

// intToString 是 int64 → string 的局部快捷方式。
func intToString(v int64) string {
	return strconv.FormatInt(v, 10)
}

// parseStudioTime 解析 <input type="datetime-local"> 的值（站点时区）。
//
// 浏览器提交的是 "2006-01-02T15:04"（不带时区），必须按站点时区解释，
// 否则跨时区作者会看到「设的是 20:00，实际上线是 12:00」。
func parseStudioTime(v string, loc *time.Location) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, errors.New("请填写定时发布时间")
	}
	if loc == nil {
		loc = time.Local
	}
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, v, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("定时发布时间格式不正确")
}
