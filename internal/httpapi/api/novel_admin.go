package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// 小说后台：分类树、标签矩阵与作品元数据。
//
// 权限点（novel.categories.manage / novel.tags.manage / novel.books.manage）
// 由 00202 迁移与模块 Spec 共同声明。
// 模块停用时 Novel/NovelTaxonomy 为 nil，这里统一返回 404。

// requireNovel 是三个小说后台 handler 的共用守卫。
func (d *Deps) requireNovel(c *gin.Context) bool {
	if d.Novel == nil || d.NovelTaxonomy == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "小说模块未启用", nil))
		return false
	}
	return true
}

// AdminListNovelCategories 分类树（后台含隐藏节点）。
//
// GET /admin/novel/categories?content_type=novel
func (d *Deps) AdminListNovelCategories(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	ctype := strings.TrimSpace(c.Query("content_type"))
	if ctype == "" {
		ctype = "novel"
	}
	items, err := d.NovelTaxonomy.ListCategories(c.Request.Context(), ctype, true)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// AdminCreateNovelCategory 新建分类（自动维护物化路径）。
//
// POST /admin/novel/categories
func (d *Deps) AdminCreateNovelCategory(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	var in novel.CategoryInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	cat, err := d.NovelTaxonomy.CreateCategory(c.Request.Context(), in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.category.create", "content_category", strconv.FormatInt(cat.ID, 10),
		map[string]any{"name": cat.Name, "path": cat.Path})
	httpx.OK(c, gin.H{"category": cat}, "已创建")
}

// AdminUpdateNovelCategory 更新分类元数据。
//
// PATCH /admin/novel/categories/:id
func (d *Deps) AdminUpdateNovelCategory(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var in novel.CategoryInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	cat, err := d.NovelTaxonomy.UpdateCategory(c.Request.Context(), id, in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.category.update", "content_category", strconv.FormatInt(id, 10), nil)
	httpx.OK(c, gin.H{"category": cat}, "已保存")
}

// AdminMoveNovelCategory 移动分类（重写整棵子树的物化路径）。
//
// POST /admin/novel/categories/:id/move  {parent_id: 3}
func (d *Deps) AdminMoveNovelCategory(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var body struct {
		ParentID int64 `json:"parent_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.NovelTaxonomy.MoveCategory(c.Request.Context(), id, body.ParentID); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.category.move", "content_category", strconv.FormatInt(id, 10),
		map[string]any{"parent_id": body.ParentID})
	httpx.OK(c, nil, "已移动")
}

// AdminDeleteNovelCategory 删除分类（有子分类或作品引用时 409）。
//
// DELETE /admin/novel/categories/:id
func (d *Deps) AdminDeleteNovelCategory(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if err := d.NovelTaxonomy.DeleteCategory(c.Request.Context(), id); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.category.delete", "content_category", strconv.FormatInt(id, 10), nil)
	httpx.OK(c, nil, "已删除")
}

// AdminListNovelTags 标签列表。
//
// GET /admin/novel/tags?content_type=novel
func (d *Deps) AdminListNovelTags(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	ctype := strings.TrimSpace(c.Query("content_type"))
	if ctype == "" {
		ctype = "novel"
	}
	items, err := d.NovelTaxonomy.ListTags(c.Request.Context(), ctype)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// AdminCreateNovelTag 新建标签。
//
// POST /admin/novel/tags
func (d *Deps) AdminCreateNovelTag(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	var in novel.TagInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	tag, err := d.NovelTaxonomy.CreateTag(c.Request.Context(), in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.tag.create", "content_tag", strconv.FormatInt(tag.ID, 10),
		map[string]any{"name": tag.Name})
	httpx.OK(c, gin.H{"tag": tag}, "已创建")
}

// AdminUpdateNovelTag 更新标签。
//
// PATCH /admin/novel/tags/:id
func (d *Deps) AdminUpdateNovelTag(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var in novel.TagInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	tag, err := d.NovelTaxonomy.UpdateTag(c.Request.Context(), id, in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.tag.update", "content_tag", strconv.FormatInt(id, 10), nil)
	httpx.OK(c, gin.H{"tag": tag}, "已保存")
}

// AdminDeleteNovelTag 删除标签并解除全部关联。
//
// DELETE /admin/novel/tags/:id
func (d *Deps) AdminDeleteNovelTag(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if err := d.NovelTaxonomy.DeleteTag(c.Request.Context(), id); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.tag.delete", "content_tag", strconv.FormatInt(id, 10), nil)
	httpx.OK(c, nil, "已删除")
}

// AdminListNovelBooks 作品列表（后台可含未过审作品）。
//
// GET /admin/novel/books?channel=&category_id=&tag_id=&status=&words=&q=&sort=&page=&page_size=
//
// 列表行额外补 author_name：后台需要一眼看到「这本书是谁的」，逐个查库会把
// 一次请求放大成几十次，因此整页只做一条 IN 查询。
func (d *Deps) AdminListNovelBooks(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	page, size := httpx.Paginate(c)
	// novel.BookFilter 会把 PageSize 夹到 60；这里提前对齐，
	// 避免响应里的 page_size 与实际返回行数不一致。
	if size > 60 {
		size = 60
	}
	catID, _ := strconv.ParseInt(c.Query("category_id"), 10, 64)
	tagID, _ := strconv.ParseInt(c.Query("tag_id"), 10, 64)
	f := novel.BookFilter{
		Channel:           strings.TrimSpace(c.Query("channel")),
		CategoryID:        catID,
		TagID:             tagID,
		Status:            strings.TrimSpace(c.Query("status")),
		WordRange:         strings.TrimSpace(c.Query("words")),
		Keyword:           strings.TrimSpace(c.Query("q")),
		Sort:              strings.TrimSpace(c.Query("sort")),
		IncludeUnapproved: true,
		Page:              page,
		PageSize:          size,
	}
	items, total, err := d.Novel.List(c.Request.Context(), f)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	authorIDs := make([]int64, 0, len(items))
	for _, item := range items {
		authorIDs = append(authorIDs, item.AuthorID)
	}
	names, nerr := d.Novel.AuthorNames(c.Request.Context(), authorIDs)
	if nerr != nil && d.Log != nil {
		// 作者名只影响展示，查不到就打日志并按「#id」展示，不拖垮列表。
		d.Log.Warn("解析作品作者名失败", "err", nerr)
	}
	rows := make([]adminBookRow, 0, len(items))
	for _, item := range items {
		rows = append(rows, adminBookRow{Book: item, AuthorName: names[item.AuthorID]})
	}
	httpx.OK(c, httpx.NewPage(rows, total, page, size), "")
}

// adminBookRow 是后台作品列表的一行：作品字段 + 解析后的作者名。
//
// 用内嵌而不是改 novel.Book：作者名由 HTTP 层批量解析，领域模型不该知道
// 「展示名」这件事，前台目录也不需要这个字段。
type adminBookRow struct {
	novel.Book
	AuthorName string `json:"author_name"`
}

// AdminGetNovelBook 作品详情。
//
// GET /admin/novel/books/:id
func (d *Deps) AdminGetNovelBook(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	book, err := d.Novel.GetBook(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	tags, err := d.NovelTaxonomy.BookTagIDs(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"book": book, "tag_ids": tags}, "")
}

// AdminCreateNovelBook 新建作品（本阶段只做元数据，章节属阶段 5）。
//
// POST /admin/novel/books
func (d *Deps) AdminCreateNovelBook(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	var in novel.BookInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	book, err := d.Novel.CreateBook(c.Request.Context(), in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.book.create", "novel_book", strconv.FormatInt(book.ID, 10),
		map[string]any{"title": book.Title})
	httpx.OK(c, gin.H{"book": book}, "已创建")
}

// AdminUpdateNovelBook 更新作品元数据。
//
// PATCH /admin/novel/books/:id
//
// body 是「只带要改的字段」的补丁：未出现的键不动，出现且为空串表示清空
// （简介、封面）。作者改派、审核状态、可见性都在这里，属于运营强制干预，
// 因此逐项写审计明细，便于追「谁把作者改成了谁」。
func (d *Deps) AdminUpdateNovelBook(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var in novel.BookPatch
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	in.VisibilityNote = "运营在后台调整作品状态"
	book, err := d.Novel.PatchBook(c.Request.Context(), id, d.actorID(c), in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.book.update", "novel_book", strconv.FormatInt(id, 10),
		bookPatchSummary(in))
	httpx.OK(c, gin.H{"book": book}, "已保存")
}

// bookPatchSummary 把补丁收敛成审计明细：只记实际提交的键。
func bookPatchSummary(in novel.BookPatch) map[string]any {
	out := map[string]any{}
	if in.AuthorID != nil {
		out["author_id"] = *in.AuthorID
	}
	if in.CategoryID != nil {
		out["category_id"] = *in.CategoryID
	}
	if in.Title != nil {
		out["title"] = *in.Title
	}
	if in.Status != nil {
		out["status"] = *in.Status
	}
	if in.AuditStatus != nil {
		out["audit_status"] = *in.AuditStatus
	}
	if in.Visibility != nil {
		out["visibility"] = *in.Visibility
	}
	if in.CoverURL != nil {
		out["cover_url"] = *in.CoverURL
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// AdminDeleteNovelBook 软删除作品（保留购买凭证与账本可追溯性）。
//
// DELETE /admin/novel/books/:id
func (d *Deps) AdminDeleteNovelBook(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if err := d.Novel.SoftDeleteBook(c.Request.Context(), id); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.book.delete", "novel_book", strconv.FormatInt(id, 10), nil)
	httpx.OK(c, nil, "已删除")
}

// AdminListNovelDeleteRequests 删除申请列表。
//
// GET /admin/novel/delete-requests?state=pending_review&page=1
func (d *Deps) AdminListNovelDeleteRequests(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	rows, total, err := d.Novel.ListDeleteRequests(c.Request.Context(),
		strings.TrimSpace(c.Query("state")), page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if rows == nil {
		rows = []novel.DeleteRequestRow{}
	}
	httpx.OK(c, gin.H{
		"items": rows, "total": total,
		"page": page, "page_size": size,
	}, "")
}

// AdminApproveNovelDeletion 审核通过：按当前清理设置永久删除。
//
// POST /admin/novel/delete-requests/:id/approve
func (d *Deps) AdminApproveNovelDeletion(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	policy := novel.DeletePolicyFrom(c.Request.Context(), d.settingReader())
	if err := d.Novel.AdminApproveDeletion(c.Request.Context(), id, d.actorID(c), policy.Purge); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.book.delete.approve", "novel_book", strconv.FormatInt(id, 10), nil)
	httpx.OK(c, nil, "已删除")
}

// AdminRejectNovelDeletion 驳回删除申请：作品回到下架。
//
// POST /admin/novel/delete-requests/:id/reject
func (d *Deps) AdminRejectNovelDeletion(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&body)
	if err := d.Novel.AdminRejectDeletion(c.Request.Context(), id, d.actorID(c), body.Reason); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.book.delete.reject", "novel_book", strconv.FormatInt(id, 10), map[string]any{"reason": body.Reason})
	httpx.OK(c, nil, "已驳回")
}

// settingReader 暴露设置门面给领域层的策略读取；未装配时返回 nil。
func (d *Deps) settingReader() novel.PolicyReader {
	if d.Setting == nil {
		return nil
	}
	return d.Setting.Get
}

// actorID 返回当前管理员的用户 id。
func (d *Deps) actorID(c *gin.Context) int64 {
	if v, ok := c.Get("user_id"); ok {
		if id, ok := v.(int64); ok {
			return id
		}
	}
	return 0
}

// AdminSetNovelBookTags 用给定集合替换作品的标签。
//
// PUT /admin/novel/books/:id/tags  {tag_ids:[1,2]}
func (d *Deps) AdminSetNovelBookTags(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var body struct {
		TagIDs []int64 `json:"tag_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.NovelTaxonomy.SetBookTags(c.Request.Context(), id, body.TagIDs); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.book.tags", "novel_book", strconv.FormatInt(id, 10),
		map[string]any{"tag_ids": body.TagIDs})
	httpx.OK(c, gin.H{"tag_ids": body.TagIDs}, "已保存")
}

// ---- 阶段 5：收费配置与章节管理 ----

// AdminUpdateNovelPaywall 保存收费设置并重算全书。
//
// PATCH /admin/novel/books/:id/paywall
func (d *Deps) AdminUpdateNovelPaywall(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	book, err := d.Novel.GetBook(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	var in novel.PaywallInput
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	updated, n, err := d.Novel.UpdatePaywallSettings(c.Request.Context(), id, book.AuthorID, in)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	actorID := middleware.UserID(c)
	d.audit(c, "novel.paywall.update", "novel_book", strconv.FormatInt(id, 10),
		map[string]any{"paywall_mode": updated.PaywallMode, "recalculated": n, "actor": actorID})
	httpx.OK(c, gin.H{"book": updated, "recalculated": n}, "已保存并重算")
}

// AdminRecalculateNovelPaywall 只重算，不改设置。
//
// POST /admin/novel/books/:id/paywall/recalculate
func (d *Deps) AdminRecalculateNovelPaywall(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	n, err := d.Novel.BatchRecalculatePaywall(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.paywall.recalculate", "novel_book", strconv.FormatInt(id, 10),
		map[string]any{"recalculated": n})
	httpx.OK(c, gin.H{"recalculated": n}, "已重算")
}

// AdminListNovelChapters 后台章节列表（含草稿与待审）。
//
// GET /admin/novel/books/:id/chapters?status=&audit_status=&q=&order=&page=&page_size=
//
// 分页在 SQL 层完成，且只投影列表列——正文（content_text / paragraphs_json /
// pending_content_text）单章可达数十 KB，绝不随列表返回。
func (d *Deps) AdminListNovelChapters(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	page, size := httpx.Paginate(c)
	q := novel.ChapterQuery{
		BookID:      id,
		Status:      strings.TrimSpace(c.Query("status")),
		AuditStatus: strings.TrimSpace(c.Query("audit_status")),
		Keyword:     strings.TrimSpace(c.Query("q")),
		// 后台默认最新在前：作者与运营最常看的是最近更新。
		Desc:     c.Query("order") != "asc",
		Page:     page,
		PageSize: size,
	}
	items, total, err := d.Novel.ListChaptersPage(c.Request.Context(), q)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// AdminPublishNovelChapter 发布章节（草稿/定时 → 已发布）。
//
// POST /admin/novel/books/:id/chapters/:cid/publish
func (d *Deps) AdminPublishNovelChapter(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	bookID, ok1 := parseID(c.Param("id"))
	chapterID, ok2 := parseID(c.Param("cid"))
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	book, err := d.Novel.GetBook(c.Request.Context(), bookID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ch, err := d.Novel.PublishChapter(c.Request.Context(), chapterID, book.AuthorID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.chapter.publish", "novel_chapter", strconv.FormatInt(chapterID, 10), nil)
	httpx.OK(c, gin.H{"chapter": ch}, "已发布")
}

// AdminApproveNovelChapter 过审 A/B 修文副本（提升 pending → 线上正文）。
//
// POST /admin/novel/books/:id/chapters/:cid/approve
func (d *Deps) AdminApproveNovelChapter(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	chapterID, ok := parseID(c.Param("cid"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	ch, err := d.Novel.ApprovePendingChapter(c.Request.Context(), chapterID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.chapter.approve", "novel_chapter", strconv.FormatInt(chapterID, 10), nil)
	httpx.OK(c, gin.H{"chapter": ch}, "已过审")
}

// AdminDeleteNovelChapter 后台删除章节（含已发布章节）。
//
// DELETE /admin/novel/books/:id/chapters/:cid
func (d *Deps) AdminDeleteNovelChapter(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	bookID, ok1 := parseID(c.Param("id"))
	chapterID, ok2 := parseID(c.Param("cid"))
	if !ok1 || !ok2 {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if err := d.Novel.AdminDeleteChapter(c.Request.Context(), bookID, chapterID); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.chapter.delete", "novel_chapter", strconv.FormatInt(chapterID, 10),
		map[string]any{"book_id": bookID})
	httpx.OK(c, gin.H{"deleted": true}, "已删除")
}

// AdminNovelStudioStats 创作台统计（后台代管视角）。
//
// GET /admin/novel/books/:id/stats
func (d *Deps) AdminNovelStudioStats(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	book, err := d.Novel.GetBook(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	stats, err := d.Novel.StudioStats(c.Request.Context(), id, book.AuthorID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, stats, "")
}

// AdminReorderNovelCategories 按拖拽后的顺序重写同一父级下分类的 sort_order。
//
// POST /admin/novel/categories/reorder
// body: {"ids":[3,1,2]}
func (d *Deps) AdminReorderNovelCategories(c *gin.Context) {
	if !d.requireNovel(c) {
		return
	}
	var body struct {
		IDs []int64 `json:"ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || len(body.IDs) == 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.NovelTaxonomy.ReorderSiblings(c.Request.Context(), body.IDs); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "novel.category.reorder", "content_category", "", map[string]any{"ids": body.IDs})
	httpx.OK(c, nil, "顺序已保存")
}
