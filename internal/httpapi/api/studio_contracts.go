// 作者侧签约申请链路的 JSON 接口。
//
// 只覆盖「申请」这一段：模板、我的申请列表、申请详情、提交、重新提交、撤回。
// 签署、授权单申请与后台审核不在这里。
//
// 鉴权模型：整组挂在 /studio 之下并带 RequireSession（见 public.RegisterStudio），
// 本文件只再做一次登录兜底。归属校验在这里做而不是交给领域层：领域层对「别人的
// 合同」统一返回 404（不暴露编号是否存在），作者侧页面需要一个明确的 403 才能
// 把「不是你的合同」与「合同不存在」区分开。
//
// 与购物车重的组合键不同，这里的幂等由数据库兜底：author_contracts 上的部分唯一
// 索引 uq_author_contracts_blocking 保证一个作者同时只有一份在途/生效合同，
// 重复提交只会得到 409 而不会堆出两份申请。
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/signing"
)

// SigningService 返回签约服务实例。
//
// Deps.Signing 由装配层注入；未注入时按 DB 惰性构造（与其它包「服务缺失即降级」
// 的写法一致），DB 也没有时返回 nil，由调用方给出「未启用」。
func (d *Deps) SigningService() *signing.Service {
	if d.Signing != nil {
		return d.Signing
	}
	if d.DB == nil {
		return nil
	}
	svc := signing.NewService(d.DB)
	if d.Notifications != nil {
		svc = svc.WithNotifier(d.Notifications)
	}
	return svc
}

// requireContractStudio 是签约链路的守卫：服务可用 + 已登录。
func (d *Deps) requireContractStudio(c *gin.Context) (*signing.Service, int64, bool) {
	svc := d.SigningService()
	if svc == nil {
		httpx.Fail(c, httpx.NotFound("签约功能未启用"))
		return nil, 0, false
	}
	uid := middleware.SessionUserID(c)
	if uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return nil, 0, false
	}
	return svc, uid, true
}

// ownContract 读取合同并校验归属：非本人一律 403 信封。
func (d *Deps) ownContract(c *gin.Context, svc *signing.Service, contractID, uid int64) (*signing.AuthorContract, bool) {
	contract, err := svc.GetByID(c.Request.Context(), contractID)
	if err != nil {
		httpx.Fail(c, err)
		return nil, false
	}
	if contract.AuthorID != uid {
		httpx.Fail(c, httpx.Forbidden("contract_forbidden", "无权操作该合同"))
		return nil, false
	}
	return contract, true
}

// createdOK 以 201 返回成功信封（httpx.OK 固定 200，建资源语义需要 201）。
func createdOK(c *gin.Context, data any, message string) {
	c.JSON(http.StatusCreated, httpx.Envelope{
		Success: true, Code: "success", Data: data, Message: message,
		RequestID: c.GetString(httpx.RequestIDKey),
	})
}

// contractStatusLabel 把主合同状态翻成中文，供列表与详情直接展示。
//
// 与 signing.stateLabel 保持同一套措辞，但那个函数未导出，作者侧需要
// status_label 字段，故在此重复一份。
func contractStatusLabel(status string) string {
	switch status {
	case signing.ContractDraft:
		return "草稿"
	case signing.ContractPendingReview:
		return "待审核"
	case signing.ContractRejected:
		return "已驳回"
	case signing.ContractPendingSign:
		return "待作者签署"
	case signing.ContractPendingPlatformSign:
		return "待平台签署"
	case signing.ContractActive:
		return "生效中"
	case signing.ContractTerminating:
		return "解约中"
	case signing.ContractTerminated:
		return "已解约"
	case signing.ContractExpired:
		return "已到期"
	}
	return status
}

// contractView 是作者侧合同的展示视图。
//
// 只挑作者需要看的字段：reviewed_by / reviewed_at / terminated_at 等内部审核
// 痕迹不出现，body_hash 与 terms_json 也不出现（条款正文单独取快照）。
func contractView(c *signing.AuthorContract, templateTitle string) gin.H {
	return gin.H{
		"id":                  c.ID,
		"contract_uuid":       c.ContractUUID,
		"status":              c.Status,
		"status_label":        contractStatusLabel(c.Status),
		"template_title":      templateTitle,
		"template_version":    c.TemplateVersion,
		"exclusive":           c.Exclusive,
		"revenue_share_bp":    c.RevenueShareBP,
		"settlement_cycle":    c.SettlementCycle,
		"applied_at":          c.AppliedAt,
		"sign_deadline":       c.SignDeadline,
		"effective_at":        c.EffectiveAt,
		"expires_at":          c.ExpiresAt,
		"terminated_at":       c.TerminatedAt,
		"terminate_reason":    c.TerminateReason,
		"review_note":         c.ReviewNote,
		"min_guarantee_minor": c.MinGuaranteeMinor,
		"created_at":          c.CreatedAt,
	}
}

// studioContractTemplateRow 是 GET /contracts/templates 的一行。
type studioContractTemplateRow struct {
	ID          int64      `gorm:"column:id" json:"id"`
	TemplateKey string     `gorm:"column:template_key" json:"template_key"`
	Title       string     `gorm:"column:title" json:"title"`
	RevisionID  int64      `gorm:"column:revision_id" json:"revision_id"`
	RevisionNo  int        `gorm:"column:revision_no" json:"revision_no"`
	BodyMD      string     `gorm:"column:body_md" json:"body_md"`
	ContentHash string     `gorm:"column:content_hash" json:"content_hash"`
	EffectiveAt *time.Time `gorm:"column:effective_at" json:"effective_at"`
}

// StudioContractTemplates 已生效的账号主合同模板列表。
//
// GET /api/v1/user/studio/contracts/templates
//
// 只给「已发布且已生效」的模板：草稿与未到生效时刻的模板不能用于签约，
// 提前露出来只会让作者点进一个必然失败的申请页。正文取发布快照而不是编辑态，
// 因为作者即将冻结的就是快照正文。
func (d *Deps) StudioContractTemplates(c *gin.Context) {
	if _, _, ok := d.requireContractStudio(c); !ok {
		return
	}
	rows := make([]studioContractTemplateRow, 0, 4)
	err := d.DB.WithContext(c.Request.Context()).Raw(`
		SELECT t.id, t.template_key, t.title, r.id AS revision_id,
		       r.revision_no, r.body_md, r.content_hash, t.effective_at
		FROM contract_templates t
		JOIN contract_template_revisions r ON r.id = t.published_revision_id
		WHERE t.kind = ? AND t.status = ?
		  AND t.effective_at IS NOT NULL AND t.effective_at <= now()
		ORDER BY t.effective_at DESC, t.id DESC`,
		signing.TemplateKindAuthorMain, signing.TemplateStatusPublished).Scan(&rows).Error
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": rows}, "")
}

// StudioContractList 当前作者的签约申请列表。
//
// GET /api/v1/user/studio/contracts?page=&page_size=
//
// 领域层的 ListByAuthor 返回全量（作者一生的合同通常个位数），分页在内存里做，
// 避免为一次翻页再加一条只服务前台的查询。
func (d *Deps) StudioContractList(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	all, err := svc.ListByAuthor(ctx, uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 状态筛选同样在内存里做：作者合同本就是小集合，且筛选要参与 total 统计，
	// 放进 SQL 反而要为两种查询各写一遍。
	if status := strings.TrimSpace(c.Query("status")); status != "" {
		if !signing.ValidContractStatus(status) {
			httpx.Fail(c, httpx.BadRequest("invalid_status", "状态筛选值无效"))
			return
		}
		filtered := make([]signing.AuthorContract, 0, len(all))
		for _, item := range all {
			if item.Status == status {
				filtered = append(filtered, item)
			}
		}
		all = filtered
	}
	// 按申请时间倒序：刚提交的那份必须排在最上面，作者才能立刻确认提交成功。
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].ID > all[j].ID
		}
		return all[i].CreatedAt.After(all[j].CreatedAt)
	})
	titles, err := d.contractTemplateTitles(ctx, revisionIDsOf(all))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	page, size := httpx.Paginate(c)
	start := (page - 1) * size
	items := make([]gin.H, 0, size)
	for i := start; i < len(all) && len(items) < size; i++ {
		items = append(items, contractView(&all[i], titles[all[i].TemplateRevisionID]))
	}
	httpx.OK(c, httpx.NewPage(items, int64(len(all)), page, size), "")
}

// StudioContractDetail 申请详情：合同 + 冻结条款正文 + 授权单。
//
// GET /api/v1/user/studio/contracts/:id
func (d *Deps) StudioContractDetail(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	contractID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	ctx := c.Request.Context()
	contract, ok := d.ownContract(c, svc, contractID, uid)
	if !ok {
		return
	}
	title, body, err := d.contractTemplateSnapshot(ctx, contract.TemplateRevisionID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	grants, err := svc.ListGrantsByContract(ctx, contractID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"contract": contractView(contract, title),
		"body_md":  body,
		"grants":   grants,
	}, "")
}

// StudioContractApply 提交签约申请。
//
// POST /api/v1/user/studio/contracts
//
// body: {template_id, exclusive, revenue_share_bp, settlement_cycle,
//
//	min_guarantee_minor, terms, book_ids}
//
// Idempotency-Key 按创作台写接口的既有约定处理：可缺省，缺省时行为不变；
// 带了就必须是合法键。真正的重复提交由领域层的在途合同唯一索引拦住。
func (d *Deps) StudioContractApply(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	var body studioContractApplyInput
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if body.TemplateID <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_template_id", "请选择合同模板"))
		return
	}
	if _, ok := studioCreateKey(c); !ok {
		return
	}
	contract, err := svc.CreateApplication(c.Request.Context(), uid, body.toSigning())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	title, _, err := d.contractTemplateSnapshot(c.Request.Context(), contract.TemplateRevisionID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.contract.apply", "author_contract", intToString(contract.ID),
		map[string]any{"template_id": body.TemplateID, "book_count": len(body.BookIDs)})
	createdOK(c, gin.H{"contract": contractView(contract, title)}, "签约申请已提交")
}

// StudioContractResubmit 重新提交被驳回的申请。
//
// PUT /api/v1/user/studio/contracts/:id
//
// body 与 POST 相同。只有被驳回（rejected）的申请可以重提，其余状态由领域层
// 返回 409；重提会按最新模板快照重算条款并清空上一轮审核结论。
func (d *Deps) StudioContractResubmit(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	contractID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	if _, ok := d.ownContract(c, svc, contractID, uid); !ok {
		return
	}
	var body studioContractApplyInput
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if body.TemplateID <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_template_id", "请选择合同模板"))
		return
	}
	contract, err := svc.Resubmit(c.Request.Context(), contractID, uid, body.toSigning())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	title, _, err := d.contractTemplateSnapshot(c.Request.Context(), contract.TemplateRevisionID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.contract.resubmit", "author_contract", intToString(contractID),
		map[string]any{"template_id": body.TemplateID})
	httpx.OK(c, gin.H{"contract": contractView(contract, title)}, "已重新提交签约申请")
}

// StudioContractWithdraw 撤回签约申请。
//
// DELETE /api/v1/user/studio/contracts/:id
//
// 可撤回的状态是待审核与草稿：待审核走领域层的撤回（回到草稿并留事件）；
// 草稿说明上一次已经撤回过，按幂等成功处理，不重复写事件。
func (d *Deps) StudioContractWithdraw(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	contractID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	current, ok := d.ownContract(c, svc, contractID, uid)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	contract := current
	if current.Status != signing.ContractDraft {
		withdrawn, err := svc.Withdraw(ctx, contractID, uid)
		if err != nil {
			httpx.Fail(c, err)
			return
		}
		contract = withdrawn
	}
	title, _, err := d.contractTemplateSnapshot(ctx, contract.TemplateRevisionID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.contract.withdraw", "author_contract", intToString(contractID), nil)
	httpx.OK(c, gin.H{"contract": contractView(contract, title), "withdrawn": true}, "已撤回签约申请")
}

// StudioContractTerminate 作者申请解约。
//
// POST /api/v1/user/studio/contracts/:id/terminate
//
// body: {reason}
//
// 只有生效中的主合同可以申请解约（author → active, terminating）；是否通过由
// 后台审核决定。申请提交后合同仍然有效，作者侧只展示「解约中」。
func (d *Deps) StudioContractTerminate(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	contractID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	if _, ok := d.ownContract(c, svc, contractID, uid); !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请填写解约原因"))
		return
	}
	contract, err := svc.RequestTerminate(c.Request.Context(), contractID, uid, body.Reason)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	title, _, err := d.contractTemplateSnapshot(c.Request.Context(), contract.TemplateRevisionID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.contract.terminate.request", "author_contract", intToString(contractID),
		map[string]any{"reason": body.Reason})
	httpx.OK(c, gin.H{"contract": contractView(contract, title)}, "解约申请已提交")
}

// studioContractApplyInput 是提交 / 重提签约申请的请求体。
type studioContractApplyInput struct {
	TemplateID        int64           `json:"template_id"`
	Exclusive         bool            `json:"exclusive"`
	RevenueShareBP    int             `json:"revenue_share_bp"`
	SettlementCycle   string          `json:"settlement_cycle"`
	MinGuaranteeMinor int64           `json:"min_guarantee_minor"`
	Terms             json.RawMessage `json:"terms"`
	BookIDs           []int64         `json:"book_ids"`
}

func (in studioContractApplyInput) toSigning() signing.ApplyInput {
	return signing.ApplyInput{
		TemplateID:        in.TemplateID,
		Exclusive:         in.Exclusive,
		RevenueShareBP:    in.RevenueShareBP,
		SettlementCycle:   strings.TrimSpace(in.SettlementCycle),
		MinGuaranteeMinor: in.MinGuaranteeMinor,
		TermsJSON:         []byte(in.Terms),
		BookIDs:           in.BookIDs,
	}
}

// revisionIDsOf 收集合同引用的快照编号（去重），供批量取模板标题。
func revisionIDsOf(items []signing.AuthorContract) []int64 {
	seen := make(map[int64]bool, len(items))
	out := make([]int64, 0, len(items))
	for _, c := range items {
		if c.TemplateRevisionID <= 0 || seen[c.TemplateRevisionID] {
			continue
		}
		seen[c.TemplateRevisionID] = true
		out = append(out, c.TemplateRevisionID)
	}
	return out
}

// contractTemplateTitles 批量取快照所属模板的标题（快照表本身不存标题）。
func (d *Deps) contractTemplateTitles(ctx context.Context, revisionIDs []int64) (map[int64]string, error) {
	titles := make(map[int64]string, len(revisionIDs))
	if len(revisionIDs) == 0 {
		return titles, nil
	}
	var rows []struct {
		RevisionID int64  `gorm:"column:revision_id"`
		Title      string `gorm:"column:title"`
	}
	if err := d.DB.WithContext(ctx).Raw(`
		SELECT r.id AS revision_id, t.title
		FROM contract_template_revisions r
		JOIN contract_templates t ON t.id = r.template_id
		WHERE r.id IN ?`, revisionIDs).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		titles[r.RevisionID] = r.Title
	}
	return titles, nil
}

// contractTemplateSnapshot 取一次快照的模板标题与冻结条款正文。
func (d *Deps) contractTemplateSnapshot(ctx context.Context, revisionID int64) (title, body string, err error) {
	var row struct {
		Title  string `gorm:"column:title"`
		BodyMD string `gorm:"column:body_md"`
	}
	if err := d.DB.WithContext(ctx).Raw(`
		SELECT t.title, r.body_md
		FROM contract_template_revisions r
		JOIN contract_templates t ON t.id = r.template_id
		WHERE r.id = ?`, revisionID).Scan(&row).Error; err != nil {
		return "", "", err
	}
	return row.Title, row.BodyMD, nil
}

// studioGrantApplyInput 是作者申请作品授权单的请求体。
//
// revenue_share_bp 省略时为空指针：表示该作品执行主合同的分成比例，
// 显式传 0 则会在领域层被当作「无分成」之外的比例错误挡掉（0 不是合法比例）。
type studioGrantApplyInput struct {
	BookID         int64           `json:"book_id"`
	Scope          string          `json:"scope"`
	Channels       json.RawMessage `json:"channels"`
	RevenueShareBP *int            `json:"revenue_share_bp"`
	BuyoutMinor    int64           `json:"buyout_minor"`
}

// StudioContractGrantApply 为单本作品申请授权单。
//
// POST /api/v1/user/studio/contracts/:id/grants
//
// body: {book_id, scope, channels?, revenue_share_bp?, buyout_minor?}
//
// 前置：主合同必须已生效（授权单依附于生效中的主合同）；作品必须属于作者本人。
// 条件由领域层在事务里校验，这里先做归属，保证「不是你的合同」得到 403 而非 404。
func (d *Deps) StudioContractGrantApply(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	contractID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	if _, ok := d.ownContract(c, svc, contractID, uid); !ok {
		return
	}
	var body studioGrantApplyInput
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if body.BookID <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_book_id", "请选择要授权的作品"))
		return
	}
	grant, err := svc.ApplyGrant(c.Request.Context(), uid, signing.GrantInput{
		ContractID:     contractID,
		BookID:         body.BookID,
		Scope:          strings.TrimSpace(body.Scope),
		Channels:       []byte(body.Channels),
		RevenueShareBP: body.RevenueShareBP,
		BuyoutMinor:    body.BuyoutMinor,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.contract.grant.apply", "book_grant", intToString(grant.ID),
		map[string]any{"contract_id": contractID, "book_id": body.BookID, "scope": body.Scope})
	createdOK(c, gin.H{"grant": grant}, "作品授权申请已提交")
}

// StudioContractStatements 作者查看合同下已确认的稿酬对账单。
//
// GET /api/v1/user/studio/contracts/:id/statements
//
// 只返回 confirmed 的单据：draft 是运营尚未核对的金额，作者看到的必须是
// 已经确认的口径。归属校验先做，非本人合同得到 403 而不是空列表。
func (d *Deps) StudioContractStatements(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	contractID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	if _, ok := d.ownContract(c, svc, contractID, uid); !ok {
		return
	}
	items, err := svc.AuthorStatements(c.Request.Context(), uid, contractID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// StudioContractGrantWithdraw 作者撤回待审核的作品授权单。
//
// POST /api/v1/user/studio/contracts/:id/grants/:grant_id/withdraw
//
// body: {note?}
//
// 只能撤回 pending：已生效的授权单撤销会改变分成与签约角标，需走后台。
func (d *Deps) StudioContractGrantWithdraw(c *gin.Context) {
	svc, uid, ok := d.requireContractStudio(c)
	if !ok {
		return
	}
	contractID, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return
	}
	grantID, ok := pathID(c, "grant_id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_grant_id", "授权单编号无效"))
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
			return
		}
	}
	grant, err := svc.WithdrawGrant(c.Request.Context(), contractID, grantID, uid, body.Note)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "studio.contract.grant.withdraw", "book_grant", intToString(grantID),
		map[string]any{"contract_id": contractID})
	httpx.OK(c, gin.H{"grant": grant, "withdrawn": true}, "已撤回授权申请")
}
