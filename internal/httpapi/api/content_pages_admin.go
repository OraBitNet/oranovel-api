package api

import (
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/page"
)

// 后台站点内容页接口。
//
// 契约要点（§5.3）：
//   - PATCH 只改编辑态，绝不触碰快照；
//   - 发布与回滚都会新建快照，指针回拨会让 revision_no 语义断裂；
//   - slug 创建后不可修改（外链会被长期引用）；
//   - 删除是软删，已发布内容必须先下线。

// parsePageID 解析路径参数 :id。
func parsePageID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "内容编号无效"))
		return 0, false
	}
	return id, true
}

// AdminListPages 返回后台内容页列表。
func (d *Deps) AdminListPages(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	pg, size := httpx.Paginate(c)
	items, total, err := d.Pages.AdminList(c.Request.Context(), page.AdminFilter{
		Kind:           c.Query("kind"),
		Status:         c.Query("status"),
		Keyword:        c.Query("keyword"),
		IncludeDeleted: c.Query("include_deleted") == "1",
		Page:           pg,
		PageSize:       size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, pg, size), "")
}

type createPageReq struct {
	Slug           string `json:"slug"`
	Kind           string `json:"kind"`
	Title          string `json:"title"`
	Excerpt        string `json:"excerpt"`
	Body           string `json:"body"`
	Version        string `json:"version"`
	IsPinned       bool   `json:"is_pinned"`
	SortOrder      int    `json:"sort_order"`
	EffectiveAt    string `json:"effective_at"`
	SeoTitle       string `json:"seo_title"`
	SeoDescription string `json:"seo_description"`
}

// AdminCreatePage 创建一条草稿。
func (d *Deps) AdminCreatePage(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	var req createPageReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
		return
	}
	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		kind = page.KindAnnouncement
	}
	in := page.CreateInput{
		Slug: req.Slug, Kind: kind, Title: req.Title, Excerpt: req.Excerpt, Body: req.Body,
		Version: req.Version, IsPinned: req.IsPinned, SortOrder: req.SortOrder,
		SeoTitle: req.SeoTitle, SeoDescription: req.SeoDescription,
	}
	if strings.TrimSpace(req.EffectiveAt) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(req.EffectiveAt))
		if err != nil {
			httpx.Fail(c, httpx.Unprocessable("effective_at 格式应为 RFC3339",
				map[string]any{"effective_at": "格式无效"}))
			return
		}
		in.EffectiveAt = &t
	}
	p, err := d.Pages.Create(c.Request.Context(), in, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "page.create", TargetType: "content_page",
		TargetID: strconv.FormatInt(p.ID, 10),
		Payload:  map[string]any{"slug": p.Slug, "kind": p.Kind},
	})
	httpx.OK(c, p, "已创建草稿")
}

// AdminGetPage 返回编辑态全文与线上态摘要。
func (d *Deps) AdminGetPage(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	id, ok := parsePageID(c)
	if !ok {
		return
	}
	detail, err := d.Pages.AdminGet(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, detail, "")
}

type updatePageReq struct {
	Title           *string `json:"title"`
	Excerpt         *string `json:"excerpt"`
	Body            *string `json:"body"`
	Kind            *string `json:"kind"`
	Version         *string `json:"version"`
	IsPinned        *bool   `json:"is_pinned"`
	SortOrder       *int    `json:"sort_order"`
	EffectiveAt     *string `json:"effective_at"`
	SeoTitle        *string `json:"seo_title"`
	SeoDescription  *string `json:"seo_description"`
	Slug            *string `json:"slug"`
	ExpectedUpdated *string `json:"expected_updated_at"`
}

// AdminUpdatePage 只更新编辑态。
func (d *Deps) AdminUpdatePage(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	id, ok := parsePageID(c)
	if !ok {
		return
	}
	var req updatePageReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
		return
	}
	p, err := d.Pages.Update(c.Request.Context(), id, page.UpdateInput{
		Title: req.Title, Excerpt: req.Excerpt, Body: req.Body, Kind: req.Kind,
		Version: req.Version, IsPinned: req.IsPinned, SortOrder: req.SortOrder,
		EffectiveAt: req.EffectiveAt, SeoTitle: req.SeoTitle, SeoDescription: req.SeoDescription,
		Slug: req.Slug, ExpectedUpdated: req.ExpectedUpdated,
	}, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, p, "已保存")
}

type pageStatusReq struct {
	Action string `json:"action"`
}

// AdminSetPageStatus 执行下线与归档。发布不走这里——它必须生成快照。
func (d *Deps) AdminSetPageStatus(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	id, ok := parsePageID(c)
	if !ok {
		return
	}
	var req pageStatusReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
		return
	}
	p, err := d.Pages.SetStatus(c.Request.Context(), id, strings.TrimSpace(req.Action), middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "page." + req.Action, TargetType: "content_page",
		TargetID: strconv.FormatInt(id, 10),
		Payload:  map[string]any{"status": p.Status},
	})
	httpx.OK(c, p, "状态已更新")
}

// AdminPublishPage 以当前编辑态生成新快照并置为线上。
func (d *Deps) AdminPublishPage(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	id, ok := parsePageID(c)
	if !ok {
		return
	}
	res, err := d.Pages.Publish(c.Request.Context(), id, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "page.publish", TargetType: "content_page",
		TargetID: strconv.FormatInt(id, 10),
		Payload: map[string]any{
			"revision_no":  res.Revision.RevisionNo,
			"content_hash": res.Revision.ContentHash,
			"created":      res.Created,
		},
	})
	msg := "已发布"
	if !res.Created {
		msg = "内容与线上一致，未生成新版本"
	}
	httpx.OK(c, publishResult{
		Page: res.Page, RevisionNo: res.Revision.RevisionNo,
		ContentHash: res.Revision.ContentHash, Created: res.Created,
	}, msg)
}

// AdminPublishRevision 以历史快照内容重新发布（回滚）。
func (d *Deps) AdminPublishRevision(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	id, ok := parsePageID(c)
	if !ok {
		return
	}
	rev, err := strconv.Atoi(c.Param("rev"))
	if err != nil || rev <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "版本序号无效"))
		return
	}
	res, err := d.Pages.PublishRevision(c.Request.Context(), id, rev, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "page.rollback", TargetType: "content_page",
		TargetID: strconv.FormatInt(id, 10),
		Payload: map[string]any{
			"from_revision": rev, "revision_no": res.Revision.RevisionNo,
			"created": res.Created,
		},
	})
	httpx.OK(c, publishResult{
		Page: res.Page, RevisionNo: res.Revision.RevisionNo,
		ContentHash: res.Revision.ContentHash, Created: res.Created,
	}, "已回滚到所选版本")
}

type publishResult struct {
	Page        *page.ContentPage `json:"page"`
	RevisionNo  int               `json:"revision_no"`
	ContentHash string            `json:"content_hash"`
	Created     bool              `json:"created"`
}

// AdminDeletePage 软删。已发布内容必须先下线。
func (d *Deps) AdminDeletePage(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	id, ok := parsePageID(c)
	if !ok {
		return
	}
	if err := d.Pages.Delete(c.Request.Context(), id, middleware.UserID(c)); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "page.delete", TargetType: "content_page",
		TargetID: strconv.FormatInt(id, 10),
	})
	httpx.OK(c, gin.H{"id": id}, "已删除")
}

// AdminRestorePage 从软删恢复。
func (d *Deps) AdminRestorePage(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	id, ok := parsePageID(c)
	if !ok {
		return
	}
	p, err := d.Pages.Restore(c.Request.Context(), id, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "page.restore", TargetType: "content_page",
		TargetID: strconv.FormatInt(id, 10),
	})
	httpx.OK(c, p, "已恢复")
}

// AdminPageRevisions 返回快照列表（不含正文）。
func (d *Deps) AdminPageRevisions(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	id, ok := parsePageID(c)
	if !ok {
		return
	}
	items, err := d.Pages.Revisions(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// AdminPageRevision 返回单条快照全文，用于回滚前预览。
func (d *Deps) AdminPageRevision(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	id, ok := parsePageID(c)
	if !ok {
		return
	}
	rev, err := strconv.Atoi(c.Param("rev"))
	if err != nil || rev <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "版本序号无效"))
		return
	}
	item, err := d.Pages.Revision(c.Request.Context(), id, rev)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, item, "")
}
