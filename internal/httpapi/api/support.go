package api

import (
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/identity"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/ticket"
)

// ---- 工单（用户端） ----

// MyTickets 当前用户的工单列表。
func (d *Deps) MyTickets(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	page, size := httpx.Paginate(c)
	items, total, err := d.Tickets.List(c.Request.Context(), ticket.ListFilter{
		UserID: uid, Status: c.Query("status"), Page: page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// CreateTicket 提交工单。
func (d *Deps) CreateTicket(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	var body struct {
		Title       string `json:"title"`
		TypeID      int64  `json:"type_id"`
		Content     string `json:"content"`
		OrderNumber string `json:"order_number"`
		Attachment  []any  `json:"attachment"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	t, err := d.Tickets.Create(c.Request.Context(), ticket.CreateInput{
		UserID: uid, Title: body.Title, TypeID: body.TypeID, Content: body.Content,
		OrderNumber: body.OrderNumber, Attachment: body.Attachment,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"ticket": t}, "工单已提交")
}

// MyTicket 工单详情（含回复）。
func (d *Deps) MyTicket(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	t, replies, err := d.Tickets.Get(c.Request.Context(), id, uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"ticket": t, "replies": replies}, "")
}

// ReplyTicket 用户回复工单。
func (d *Deps) ReplyTicket(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if _, _, err := d.Tickets.Get(c.Request.Context(), id, uid); err != nil {
		httpx.Fail(c, err)
		return
	}
	var body struct {
		Content string `json:"content"`
		QuoteID int64  `json:"quote_reply_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	r, err := d.Tickets.AddReply(c.Request.Context(), id, uid, "user", body.Content, body.QuoteID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"reply": r}, "已回复")
}

// UrgeTicket 催单。
func (d *Deps) UrgeTicket(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	if err := d.Tickets.Urge(c.Request.Context(), id, uid, time.Hour); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, nil, "已催单")
}

// TicketTypes 工单类型（公开，供提交表单）。
func (d *Deps) TicketTypes(c *gin.Context) {
	items, err := d.Tickets.ListTypes(c.Request.Context())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// ---- 工单（管理端） ----

// AdminListTickets 工单列表。
func (d *Deps) AdminListTickets(c *gin.Context) {
	page, size := httpx.Paginate(c)
	items, total, err := d.Tickets.List(c.Request.Context(), ticket.ListFilter{
		Status: c.Query("status"), Page: page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// AdminGetTicket 工单详情（含内部备注）。
func (d *Deps) AdminGetTicket(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	t, replies, err := d.Tickets.Get(c.Request.Context(), id, 0)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	notes, _ := d.Tickets.ListNotes(c.Request.Context(), id)
	httpx.OK(c, gin.H{"ticket": t, "replies": replies, "notes": notes}, "")
}

// AdminReplyTicket 管理员回复。
func (d *Deps) AdminReplyTicket(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var body struct {
		Content string `json:"content"`
		QuoteID int64  `json:"quote_reply_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	r, err := d.Tickets.AddReply(c.Request.Context(), id, middleware.UserID(c), "admin", body.Content, body.QuoteID)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"reply": r}, "已回复")
}

// AdminSetTicketStatus 流转状态。
func (d *Deps) AdminSetTicketStatus(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var body struct {
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Tickets.ChangeStatus(c.Request.Context(), id, middleware.UserID(c), body.Status, body.Note); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, nil, "已更新")
}

// AdminAddTicketNote 内部备注。
func (d *Deps) AdminAddTicketNote(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var body struct {
		Content string `json:"content"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Tickets.AddNote(c.Request.Context(), id, middleware.UserID(c), body.Content); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, nil, "已添加")
}

// AdminTicketStatuses 状态字典。
func (d *Deps) AdminTicketStatuses(c *gin.Context) {
	items, err := d.Tickets.ListStatuses(c.Request.Context())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// ---- 举报 ----

// SubmitReport 用户提交举报。
func (d *Deps) SubmitReport(c *gin.Context) {
	var body struct {
		TargetType string `json:"target_type"`
		TargetID   int64  `json:"target_id"`
		Category   string `json:"category"`
		Reason     string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	r, err := d.Reports.Create(c.Request.Context(), moderation.CreateInput{
		ReporterID: middleware.SessionUserID(c), TargetType: body.TargetType,
		TargetID: body.TargetID, Category: body.Category, Reason: body.Reason,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"report": r}, "举报已提交")
}

// AdminListReports 举报列表。
func (d *Deps) AdminListReports(c *gin.Context) {
	page, size := httpx.Paginate(c)
	items, total, err := d.Reports.List(c.Request.Context(), moderation.ListFilter{
		Status: c.Query("status"), TargetType: c.Query("target_type"), Page: page, PageSize: size,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// AdminProcessReport 处理举报。
func (d *Deps) AdminProcessReport(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var body struct {
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	r, err := d.Reports.Process(c.Request.Context(), id, body.Status, body.Note, middleware.UserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"report": r}, "已处理")
}

// ---- 实名认证 ----

// SubmitIdentity 提交实名申请。
func (d *Deps) SubmitIdentity(c *gin.Context) {
	var body struct {
		PublicName  string `json:"public_name"`
		Reason      string `json:"reason"`
		EvidenceIDs []any  `json:"evidence_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	app, err := d.Identity.Submit(c.Request.Context(), identity.SubmitInput{
		UserID: middleware.SessionUserID(c), PublicName: body.PublicName,
		Reason: body.Reason, EvidenceIDs: body.EvidenceIDs,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"application": app}, "已提交")
}

// MyIdentity 我的认证状态。
func (d *Deps) MyIdentity(c *gin.Context) {
	app, err := d.Identity.MyLatest(c.Request.Context(), middleware.SessionUserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"application": app}, "")
}

// AdminListIdentity 认证申请列表。
func (d *Deps) AdminListIdentity(c *gin.Context) {
	page, size := httpx.Paginate(c)
	items, total, err := d.Identity.List(c.Request.Context(), c.Query("status"), page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// AdminReviewIdentity 审核。
func (d *Deps) AdminReviewIdentity(c *gin.Context) {
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "id 无效"))
		return
	}
	var body struct {
		Approve bool   `json:"approve"`
		Note    string `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	app, err := d.Identity.Review(c.Request.Context(), id, middleware.UserID(c), body.Approve, body.Note)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"application": app}, "已审核")
}
