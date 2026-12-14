// 后台合同模板与签约审核接口。
//
// 只做 HTTP 层：权限由 admin.Register 的三层中间件保证，业务流转在 signing 包。
// 所有写操作都写 audit_logs；合同自身的流转轨迹另外落在 contract_events。
package api

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/signing"
)

// requireSigningAdmin 是后台签约链路的守卫：服务未装配（且无 DB）时返回 404。
func (d *Deps) requireSigningAdmin(c *gin.Context) (*signing.Service, bool) {
	svc := d.SigningService()
	if svc == nil {
		httpx.Fail(c, httpx.NotFound("签约功能未启用"))
		return nil, false
	}
	return svc, true
}

// adminApplicationView 在审核列表行上补一个中文状态标签。
type adminApplicationView struct {
	signing.ReviewRow
	StatusLabel string `json:"status_label"`
}

func applicationView(row *signing.ReviewRow) adminApplicationView {
	return adminApplicationView{ReviewRow: *row, StatusLabel: contractStatusLabel(row.Status)}
}

// AdminListContractTemplates 后台合同模板列表。
//
// GET /api/v1/admin/contracts/templates?kind=&status=&keyword=&page=&page_size=
func (d *Deps) AdminListContractTemplates(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	pg, size := httpx.Paginate(c)
	items, total, err := svc.ListTemplates(c.Request.Context(), signing.TemplateFilter{
		Kind:     c.Query("kind"),
		Status:   c.Query("status"),
		Keyword:  c.Query("keyword"),
		Page:     pg,
		PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, pg, size), "")
}

// AdminGetContractTemplate 模板编辑态与历史快照。
//
// GET /api/v1/admin/contracts/templates/:id
func (d *Deps) AdminGetContractTemplate(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "模板编号无效"))
		return
	}
	tpl, revisions, err := svc.GetTemplate(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"template": tpl, "revisions": revisions}, "")
}

// contractTemplateReq 是新建模板的请求体。
type contractTemplateReq struct {
	TemplateKey string `json:"template_key"`
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	BodyMD      string `json:"body_md"`
	EffectiveAt string `json:"effective_at"`
}

// toSigning 把请求体转成领域入参；effective_at 为空表示「发布时再定」。
func (in contractTemplateReq) toSigning() (signing.TemplateInput, error) {
	out := signing.TemplateInput{
		TemplateKey: in.TemplateKey, Kind: in.Kind, Title: in.Title, BodyMD: in.BodyMD,
	}
	if v := strings.TrimSpace(in.EffectiveAt); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return out, httpx.Unprocessable("effective_at 格式应为 RFC3339",
				map[string]any{"effective_at": "格式无效"})
		}
		out.EffectiveAt = &t
	}
	return out, nil
}

// AdminCreateContractTemplate 新建一条草稿模板。
//
// POST /api/v1/admin/contracts/templates
func (d *Deps) AdminCreateContractTemplate(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	var req contractTemplateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
		return
	}
	in, err := req.toSigning()
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	row, err := svc.CreateTemplate(c.Request.Context(), in, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "contract.template.create", TargetType: "contract_template",
		TargetID: intToString(row.ID),
		Payload:  map[string]any{"template_key": row.TemplateKey, "kind": row.Kind},
	})
	httpx.OK(c, gin.H{"template": row}, "已创建模板草稿")
}

// contractTemplateUpdateReq 只允许改可编辑字段：key 与 kind 落库即不可变。
type contractTemplateUpdateReq struct {
	Title       *string `json:"title"`
	BodyMD      *string `json:"body_md"`
	EffectiveAt *string `json:"effective_at"`
}

// AdminUpdateContractTemplate 更新模板编辑态（不影响已发布快照）。
//
// PATCH /api/v1/admin/contracts/templates/:id
func (d *Deps) AdminUpdateContractTemplate(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "模板编号无效"))
		return
	}
	var req contractTemplateUpdateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
		return
	}
	ctx := c.Request.Context()
	current, _, err := svc.GetTemplate(ctx, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 未提供的字段沿用当前值：PATCH 语义，表单只提交改动项也不会清空正文。
	in := signing.TemplateInput{
		TemplateKey: current.TemplateKey, Kind: current.Kind,
		Title: current.Title, BodyMD: current.BodyMD, EffectiveAt: current.EffectiveAt,
	}
	if req.Title != nil {
		in.Title = *req.Title
	}
	if req.BodyMD != nil {
		in.BodyMD = *req.BodyMD
	}
	if req.EffectiveAt != nil {
		in.EffectiveAt = nil
		if v := strings.TrimSpace(*req.EffectiveAt); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				httpx.Fail(c, httpx.Unprocessable("effective_at 格式应为 RFC3339",
					map[string]any{"effective_at": "格式无效"}))
				return
			}
			in.EffectiveAt = &t
		}
	}
	row, err := svc.UpdateTemplate(ctx, id, in, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "contract.template.update", TargetType: "contract_template",
		TargetID: intToString(id),
	})
	httpx.OK(c, gin.H{"template": row}, "已保存模板")
}

// AdminPublishContractTemplate 生成新发布快照并切换线上版本。
//
// POST /api/v1/admin/contracts/templates/:id/publish
func (d *Deps) AdminPublishContractTemplate(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "模板编号无效"))
		return
	}
	rev, err := svc.PublishTemplate(c.Request.Context(), id, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "contract.template.publish", TargetType: "contract_template",
		TargetID: intToString(id),
		Payload:  map[string]any{"revision_no": rev.RevisionNo, "content_hash": rev.ContentHash},
	})
	httpx.OK(c, gin.H{"revision": rev}, "已发布新版本")
}

// AdminArchiveContractTemplate 归档模板：停止用于新签约。
//
// POST /api/v1/admin/contracts/templates/:id/archive
func (d *Deps) AdminArchiveContractTemplate(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "模板编号无效"))
		return
	}
	row, err := svc.ArchiveTemplate(c.Request.Context(), id, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "contract.template.archive", TargetType: "contract_template",
		TargetID: intToString(id),
	})
	httpx.OK(c, gin.H{"template": row}, "已归档模板")
}

// AdminListContractApplications 签约审核列表。
//
// GET /api/v1/admin/contracts/applications?status=&cursor=&page=&page_size=
func (d *Deps) AdminListContractApplications(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	pg, size := httpx.Paginate(c)
	var cursor int64
	if v := strings.TrimSpace(c.Query("cursor")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			httpx.Fail(c, httpx.BadRequest("invalid_cursor", "游标无效"))
			return
		}
		cursor = n
	}
	rows, total, err := svc.ListForReview(c.Request.Context(), signing.ReviewFilter{
		Status: c.Query("status"), Cursor: cursor, Page: pg, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	items := make([]adminApplicationView, 0, len(rows))
	for i := range rows {
		items = append(items, applicationView(&rows[i]))
	}
	httpx.OK(c, httpx.NewPage(items, total, pg, size), "")
}

// AdminGetContractApplication 签约申请详情：合同 + 冻结正文 + 授权单 + 签署 + 事件。
//
// GET /api/v1/admin/contracts/applications/:id
func (d *Deps) AdminGetContractApplication(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	ctx := c.Request.Context()
	detail, err := svc.GetAdminDetail(ctx, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	row, err := svc.GetReviewRow(ctx, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	view := struct {
		adminApplicationView
		BodyHash   string          `json:"body_hash"`
		TermsJSON  json.RawMessage `json:"terms_json"`
		ReviewedBy *int64          `json:"reviewed_by"`
	}{
		adminApplicationView: applicationView(row),
		BodyHash:             detail.Contract.BodyHash,
		TermsJSON:            detail.Contract.TermsJSON,
		ReviewedBy:           detail.Contract.ReviewedBy,
	}
	httpx.OK(c, gin.H{
		"contract":   view,
		"body_md":    detail.BodyMD,
		"grants":     detail.Grants,
		"signatures": detail.Signatures,
		"events":     detail.Events,
	}, "")
}

// contractReviewReq 是审核请求体：驳回必须给出理由（由领域层校验）。
type contractReviewReq struct {
	Approve bool   `json:"approve"`
	Note    string `json:"note"`
}

// AdminReviewContractApplication 审核签约申请。
//
// POST /api/v1/admin/contracts/applications/:id/review
//
// body: {approve, note}
func (d *Deps) AdminReviewContractApplication(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	var req contractReviewReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
		return
	}
	ctx := c.Request.Context()
	if _, err := svc.Review(ctx, id, middleware.UserID(c), req.Approve, req.Note); err != nil {
		httpx.Fail(c, err)
		return
	}
	row, err := svc.GetReviewRow(ctx, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	action, message := "contract.application.reject", "已驳回签约申请"
	if req.Approve {
		action, message = "contract.application.approve", "已通过签约申请"
	}
	d.auditEvent(c, AuditEvent{
		Action: action, TargetType: "author_contract", TargetID: intToString(id),
	})
	httpx.OK(c, gin.H{"contract": applicationView(row)}, message)
}

// contractSignReq 是平台侧签署请求体；note 只进事件备注。
type contractSignReq struct {
	Note string `json:"note"`
}

// AdminSignContractApplication 平台侧签署，合同转 active。
//
// POST /api/v1/admin/contracts/applications/:id/sign
//
// 签署方式固定为 password：操作者已通过后台 JWT 认证，再要求验证码只是重复校验。
func (d *Deps) AdminSignContractApplication(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	var req contractSignReq
	// 允许空请求体：签署备注是可选的。
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
			return
		}
	}
	ctx := c.Request.Context()
	uid := middleware.UserID(c)
	if _, err := svc.SignAsPlatform(ctx, id, uid, signing.SignMethodPassword,
		req.Note, c.ClientIP(), c.Request.UserAgent()); err != nil {
		httpx.Fail(c, err)
		return
	}
	row, err := svc.GetReviewRow(ctx, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "contract.application.sign", TargetType: "author_contract",
		TargetID: intToString(id),
	})
	httpx.OK(c, gin.H{"contract": applicationView(row)}, "已完成平台签署")
}

// AdminReviewContractTermination 审核作者的解约申请。
//
// POST /api/v1/admin/contracts/applications/:id/terminate/review
//
// body: {approve, note}
//
// 通过即终止合同，并级联撤销该合同名下待审核/生效中的授权单；
// 驳回则合同回到生效中。两种情况都会给作者发通知。
func (d *Deps) AdminReviewContractTermination(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	var req contractReviewReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
		return
	}
	ctx := c.Request.Context()
	if _, err := svc.ReviewTerminate(ctx, id, middleware.UserID(c), req.Approve, req.Note); err != nil {
		httpx.Fail(c, err)
		return
	}
	row, err := svc.GetReviewRow(ctx, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	action, message := "contract.terminate.reject", "已驳回解约申请"
	if req.Approve {
		action, message = "contract.terminate.approve", "解约已生效，名下授权已同步撤销"
	}
	d.auditEvent(c, AuditEvent{
		Action: action, TargetType: "author_contract", TargetID: intToString(id),
	})
	httpx.OK(c, gin.H{"contract": applicationView(row)}, message)
}

// AdminListContractGrants 后台授权单列表。
//
// GET /api/v1/admin/contracts/grants?status=&keyword=&page=&page_size=
func (d *Deps) AdminListContractGrants(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	pg, size := httpx.Paginate(c)
	items, total, err := svc.ListGrants(c.Request.Context(), signing.GrantFilter{
		Status:   c.Query("status"),
		Keyword:  c.Query("keyword"),
		Page:     pg,
		PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, pg, size), "")
}

// AdminReviewContractGrant 审核授权单：通过即生效并同步作品签约角标。
//
// POST /api/v1/admin/contracts/grants/:id/review
//
// body: {approve, note}
func (d *Deps) AdminReviewContractGrant(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "授权单编号无效"))
		return
	}
	var req contractReviewReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
		return
	}
	grant, err := svc.ReviewGrant(c.Request.Context(), id, middleware.UserID(c), req.Approve, req.Note)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	action, message := "contract.grant.reject", "已驳回授权单"
	if req.Approve {
		action, message = "contract.grant.approve", "授权单已生效"
	}
	d.auditEvent(c, AuditEvent{
		Action: action, TargetType: "book_grant", TargetID: intToString(id),
	})
	httpx.OK(c, gin.H{"grant": grant}, message)
}

// AdminRevokeContractGrant 撤销已生效（或在途）的授权单。
//
// POST /api/v1/admin/contracts/grants/:id/revoke
//
// body: {note}
func (d *Deps) AdminRevokeContractGrant(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "授权单编号无效"))
		return
	}
	var req contractSignReq
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
			return
		}
	}
	if err := svc.RevokeGrant(c.Request.Context(), id, middleware.UserID(c), req.Note); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "contract.grant.revoke", TargetType: "book_grant", TargetID: intToString(id),
	})
	httpx.OK(c, gin.H{"revoked": true}, "已撤销授权单")
}
