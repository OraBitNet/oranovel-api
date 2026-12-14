// 稿酬对账单后台接口。
//
// 覆盖月度对账的查询、汇总、明细与确认结算；业务聚合与状态流转在 signing 包。
// 权限由 admin.Register 的三层中间件保证：查看走 royalty.statements.view，
// 结算额外要求 royalty.statements.settle（仅管理员）。
package api

import (
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/signing"
)

// statementFilterInput 是后台对账单筛选的请求侧结构，转换成领域层筛选条件。
type statementFilterInput struct {
	Status      string
	Keyword     string
	AuthorID    int64
	ContractID  int64
	PeriodStart *time.Time
	PeriodEnd   *time.Time
	Page        int
	PageSize    int
}

func (f statementFilterInput) toSigning() signing.StatementFilter {
	return signing.StatementFilter{
		Status:      f.Status,
		Keyword:     f.Keyword,
		AuthorID:    f.AuthorID,
		ContractID:  f.ContractID,
		PeriodStart: f.PeriodStart,
		PeriodEnd:   f.PeriodEnd,
		Page:        f.Page,
		PageSize:    f.PageSize,
	}
}

// royaltyStatusLabel 把对账单状态翻成中文。
func royaltyStatusLabel(status string) string {
	switch status {
	case "draft":
		return "待确认"
	case "confirmed":
		return "已确认"
	case "void":
		return "已作废"
	}
	return status
}

// parseDateQuery 解析 ?period_start=YYYY-MM-DD / ?period_end=YYYY-MM-DD。
//
// 空值返回 nil（不参与筛选）；格式错误直接 400，不静默忽略——否则运营
// 会看到「筛选了但结果没变」而误以为数据不对。
func parseDateQuery(c *gin.Context, key string) (*time.Time, bool) {
	raw := strings.TrimSpace(c.Query(key))
	if raw == "" {
		return nil, true
	}
	d, err := time.Parse("2006-01-02", raw)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_"+key, "日期格式应为 YYYY-MM-DD"))
		return nil, false
	}
	return &d, true
}

// royaltyStatementFilter 从查询参数解析通用筛选条件。
func royaltyStatementFilter(c *gin.Context) (f statementFilterInput, ok bool) {
	pg, size := httpx.Paginate(c)
	f.Page, f.PageSize = pg, size
	f.Status = strings.TrimSpace(c.Query("status"))
	if f.Status != "" {
		switch f.Status {
		case "draft", "confirmed", "void":
		default:
			httpx.Fail(c, httpx.BadRequest("invalid_status", "状态筛选值无效"))
			return f, false
		}
	}
	f.Keyword = strings.TrimSpace(c.Query("keyword"))
	start, ok := parseDateQuery(c, "period_start")
	if !ok {
		return f, false
	}
	end, ok := parseDateQuery(c, "period_end")
	if !ok {
		return f, false
	}
	f.PeriodStart, f.PeriodEnd = start, end
	f.AuthorID, f.ContractID = queryInt64(c, "author_id"), queryInt64(c, "contract_id")
	return f, true
}

// AdminListRoyaltyStatements 后台稿酬对账单列表。
//
// GET /api/v1/admin/finance/royalty/statements?status=&keyword=&period_start=&period_end=&author_id=&contract_id=&page=&page_size=
func (d *Deps) AdminListRoyaltyStatements(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	f, ok := royaltyStatementFilter(c)
	if !ok {
		return
	}
	items, total, err := svc.ListStatements(c.Request.Context(), f.toSigning())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	rows := make([]gin.H, 0, len(items))
	for i := range items {
		rows = append(rows, gin.H{
			"statement":    items[i],
			"status_label": royaltyStatusLabel(items[i].Status),
		})
	}
	httpx.OK(c, httpx.NewPage(rows, total, f.Page, f.PageSize), "")
}

// AdminRoyaltyStatementSummary 汇总指标（与列表同筛选条件）。
//
// GET /api/v1/admin/finance/royalty/summary?status=&period_start=&period_end=...
func (d *Deps) AdminRoyaltyStatementSummary(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	f, ok := royaltyStatementFilter(c)
	if !ok {
		return
	}
	sum, err := svc.StatementsSummary(c.Request.Context(), f.toSigning())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, sum, "")
}

// AdminGetRoyaltyStatement 对账单详情（单据 + 明细）。
//
// GET /api/v1/admin/finance/royalty/statements/:id
func (d *Deps) AdminGetRoyaltyStatement(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "对账单编号无效"))
		return
	}
	detail, err := svc.StatementDetail(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{
		"statement":    detail.Statement,
		"status_label": royaltyStatusLabel(detail.Statement.Status),
		"items":        detail.Items,
	}, "")
}

// AdminSettleRoyaltyStatement 确认对账单（draft → confirmed），作者侧自此可见。
//
// POST /api/v1/admin/finance/royalty/statements/:id/settle
//
// body: {note?}
func (d *Deps) AdminSettleRoyaltyStatement(c *gin.Context) {
	svc, ok := d.requireSigningAdmin(c)
	if !ok {
		return
	}
	id, ok := pathID(c, "id")
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "对账单编号无效"))
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			httpx.Fail(c, httpx.BadRequest("invalid_payload", "请求体格式不正确"))
			return
		}
	}
	st, err := svc.SettleStatement(c.Request.Context(), id, middleware.UserID(c), body.Note)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	d.auditEvent(c, AuditEvent{
		Action: "royalty.statement.settle", TargetType: "royalty_statement", TargetID: intToString(id),
	})
	httpx.OK(c, gin.H{"statement": st, "status_label": royaltyStatusLabel(st.Status)}, "对账单已确认")
}
