package api

import (
	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/legal"
	"git.orabit.net/orabit/oranovel-api/internal/signing"
)

// CatalogLegal 返回协议文档的元信息与正文。
//
// 文本由 internal/legal 以 //go:embed 内嵌，随二进制发布：不存在运行时读文件、
// 也不存在 standalone 构建漏拷产物的问题。document_hash 随响应下发，
// 注册接口落库时写入同一个值，使「用户同意的是哪份文本」可被独立验证。
func (d *Deps) CatalogLegal(c *gin.Context) {
	if d.Legal == nil {
		httpx.Fail(c, httpx.New(503, "legal_unavailable", "协议文本暂不可用，请稍后重试", nil))
		return
	}
	out := gin.H{}
	for _, key := range []string{legal.KeyTerms, legal.KeyPrivacy} {
		doc, ok := d.Legal.Document(key)
		if !ok {
			continue
		}
		out[key] = gin.H{
			"version":       doc.Version,
			"effective_at":  doc.EffectiveAt,
			"document_hash": doc.Hash,
			"markdown":      doc.Markdown,
		}
	}
	httpx.OK(c, out, "")
}

// CatalogAuthorAgreement 返回作者主合同当前发布版本，供 /author-agreement 公示页展示。
//
// 只读发布快照：后台草稿改了正文也不会出现在这里，只有显式发布才会替换。
// 未发布任何作者主合同时返回 404 信封，前端据此展示「暂未开放」。
func (d *Deps) CatalogAuthorAgreement(c *gin.Context) {
	svc := d.SigningService()
	if svc == nil {
		httpx.Fail(c, httpx.NotFound("签约功能未启用"))
		return
	}
	tpl, err := svc.LatestPublishedTemplate(c.Request.Context(), signing.TemplateKindAuthorMain)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"template_key": tpl.TemplateKey,
		"title":        tpl.Title,
		"revision_no":  tpl.RevisionNo,
		"body_md":      tpl.BodyMD,
		"content_hash": tpl.ContentHash,
		"published_at": tpl.PublishedAt,
		"effective_at": tpl.EffectiveAt,
	}, "")
}

// CatalogPages 返回已发布内容页列表（公告 / 单页）。
//
// 只读发布快照，草稿永远不出现——这是「草稿不影响线上」的结构性保证。
func (d *Deps) CatalogPages(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	page, pageSize := httpx.Paginate(c)
	items, total, err := d.Pages.ListPublished(c.Request.Context(), c.Query("kind"), page, pageSize)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, pageSize), "")
}

// CatalogPageDetail 返回单个内容页的当前发布快照全文。
//
// 草稿、从未发布、已软删一律 404：判断依据是「有没有发布快照」，
// 而不是 status 字段。
func (d *Deps) CatalogPageDetail(c *gin.Context) {
	if d.Pages == nil {
		httpx.Fail(c, httpx.NotFound("内容页未启用"))
		return
	}
	item, err := d.Pages.GetPublished(c.Request.Context(), c.Param("slug"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, item, "")
}
