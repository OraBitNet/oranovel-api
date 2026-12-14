package api

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
)

// 阶段 8：赛马流量池与 AI 审核台的后台接口。

// AdminListRecommendPools 分页列出流量池成员。
//
// GET /admin/recommend/pools?level=1&page=1&page_size=20
func (d *Deps) AdminListRecommendPools(c *gin.Context) {
	if d.Recommend == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "推荐引擎不可用", nil))
		return
	}
	page, size := httpx.Paginate(c)
	level := int16(0)
	if raw := c.Query("level"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 && v <= 4 {
			level = int16(v)
		}
	}
	items, total, err := d.Recommend.ListPools(c.Request.Context(), level, page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// AdminBoostPool 设置人工保底加权（万分位：150 = 1.50）。
//
// POST /admin/recommend/pools/:type/:id/boost  body: {"boost_bp":150}
func (d *Deps) AdminBoostPool(c *gin.Context) {
	if d.Recommend == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "推荐引擎不可用", nil))
		return
	}
	targetID, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "作品无效"))
		return
	}
	var body struct {
		BoostBP int64 `json:"boost_bp"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	contentType := c.Param("type")
	if err := d.Recommend.SetBoostBP(c.Request.Context(), contentType, targetID, body.BoostBP); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "recommend.pool.boost", "content_recommend_pool", strconv.FormatInt(targetID, 10),
		map[string]any{"content_type": contentType, "boost_bp": body.BoostBP})
	httpx.OK(c, gin.H{"boost_bp": body.BoostBP, "boost_text": formatBP(body.BoostBP)}, "加权已保存")
}

// AdminSetPoolLevel 人工强制调整池等级。
//
// POST /admin/recommend/pools/:type/:id/level  body: {"level":2}
func (d *Deps) AdminSetPoolLevel(c *gin.Context) {
	if d.Recommend == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "推荐引擎不可用", nil))
		return
	}
	targetID, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "作品无效"))
		return
	}
	var body struct {
		Level int16 `json:"level"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	contentType := c.Param("type")
	if err := d.Recommend.SetLevel(c.Request.Context(), contentType, targetID, body.Level); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "recommend.pool.level", "content_recommend_pool", strconv.FormatInt(targetID, 10),
		map[string]any{"content_type": contentType, "level": body.Level})
	httpx.OK(c, gin.H{"level": body.Level}, "等级已调整")
}

// AdminListModerationTasks 审核台任务列表。
func (d *Deps) AdminListModerationTasks(c *gin.Context) {
	if d.ModerationAudit == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "审核服务不可用", nil))
		return
	}
	page, size := httpx.Paginate(c)
	items, total, err := d.ModerationAudit.ListTasks(c.Request.Context(), moderation.TaskFilter{
		Status:     c.Query("status"),
		RiskLevel:  c.Query("risk_level"),
		TargetType: c.Query("target_type"),
	}, page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 直接输出模型会让 []byte 变成 base64；这里转成字符串列表。
	out := make([]gin.H, 0, len(items))
	for _, t := range items {
		out = append(out, moderationTaskJSON(t))
	}
	httpx.OK(c, httpx.NewPage(out, total, page, size), "")
}

// AdminGetModerationTask 查看单个任务（含原文、命中词与风险片段）。
func (d *Deps) AdminGetModerationTask(c *gin.Context) {
	if d.ModerationAudit == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "审核服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "任务无效"))
		return
	}
	task, err := d.ModerationAudit.GetTask(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, moderationError(err))
		return
	}
	httpx.OK(c, moderationTaskJSON(*task), "")
}

// AdminReviewModerationTask 人工复审：approve / reject / ban。
func (d *Deps) AdminReviewModerationTask(c *gin.Context) {
	if d.ModerationAudit == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "审核服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "任务无效"))
		return
	}
	var body struct {
		Action string `json:"action"`
		Note   string `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	err := d.ModerationAudit.Review(c.Request.Context(), moderation.ReviewDecision{
		TaskID: id, Action: body.Action, Note: body.Note, ReviewerID: d.currentAdminID(c),
	})
	if err != nil {
		httpx.Fail(c, moderationError(err))
		return
	}
	d.audit(c, "moderation.review."+body.Action, "moderation_task", strconv.FormatInt(id, 10), map[string]any{"note": body.Note})
	httpx.OK(c, gin.H{"id": id, "action": body.Action}, "已处理")
}

// AdminListModerationWords 敏感词库列表。
func (d *Deps) AdminListModerationWords(c *gin.Context) {
	if d.ModerationAudit == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "审核服务不可用", nil))
		return
	}
	page, size := httpx.Paginate(c)
	items, total, err := d.ModerationAudit.ListWords(c.Request.Context(), c.Query("keyword"), page, size)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPage(items, total, page, size), "")
}

// AdminSaveModerationWord 新增或更新敏感词（写后立即热加载自动机）。
func (d *Deps) AdminSaveModerationWord(c *gin.Context) {
	if d.ModerationAudit == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "审核服务不可用", nil))
		return
	}
	var body struct {
		ID          int64  `json:"id"`
		Word        string `json:"word"`
		Category    string `json:"category"`
		ActionLevel string `json:"action_level"`
		IsEnabled   *bool  `json:"is_enabled"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	enabled := true
	if body.IsEnabled != nil {
		enabled = *body.IsEnabled
	}
	word, err := d.ModerationAudit.SaveWord(c.Request.Context(), moderation.WordInput{
		ID: body.ID, Word: body.Word, Category: body.Category,
		ActionLevel: body.ActionLevel, IsEnabled: enabled,
	}, d.ModerationAudit.WordLoader(d.DB))
	if err != nil {
		httpx.Fail(c, moderationError(err))
		return
	}
	d.audit(c, "moderation.word.save", "moderation_word", strconv.FormatInt(word.ID, 10),
		map[string]any{"word": word.Word, "action_level": word.ActionLevel})
	httpx.OK(c, word, "已保存")
}

// AdminDeleteModerationWord 删除敏感词。
func (d *Deps) AdminDeleteModerationWord(c *gin.Context) {
	if d.ModerationAudit == nil {
		httpx.Fail(c, httpx.New(http.StatusServiceUnavailable, "service_unavailable", "审核服务不可用", nil))
		return
	}
	id, ok := parseID(c.Param("id"))
	if !ok {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "词条无效"))
		return
	}
	if err := d.ModerationAudit.DeleteWord(c.Request.Context(), id, d.ModerationAudit.WordLoader(d.DB)); err != nil {
		httpx.Fail(c, moderationError(err))
		return
	}
	d.audit(c, "moderation.word.delete", "moderation_word", strconv.FormatInt(id, 10), nil)
	httpx.OK(c, gin.H{"id": id}, "已删除")
}

// ---- 辅助 ----

// moderationTaskJSON 把任务转成前端友好的结构（[]byte → []string）。
func moderationTaskJSON(t moderation.ModerationTask) gin.H {
	return gin.H{
		"id":               t.ID,
		"target_type":      t.TargetType,
		"target_id":        t.TargetID,
		"author_id":        t.AuthorID,
		"title_snapshot":   t.TitleSnapshot,
		"content_snapshot": t.ContentSnapshot,
		"diff_snapshot":    t.DiffSnapshot,
		"l1_hit_words":     t.HitWordList(),
		"ai_risk_level":    t.AIRiskLevel,
		"ai_reason":        t.AIReason,
		"risky_snippets":   t.RiskySnippetList(),
		"visibility_mode":  t.VisibilityMode,
		"status":           t.Status,
		"reviewer_id":      t.ReviewerID,
		"reviewed_at":      t.ReviewedAt,
		"created_at":       t.CreatedAt,
	}
}

// moderationError 把审核服务的错误映射到 HTTP 状态。
func moderationError(err error) error {
	if e, ok := moderation.IsAuditError(err); ok {
		switch e.HTTPStatus() {
		case 404:
			return httpx.NotFound(e.Error())
		default:
			return httpx.BadRequest("invalid_request", e.Error())
		}
	}
	return err
}

// formatBP 把万分位整数格式化为两位小数文本（150 → "1.50"）。
func formatBP(bp int64) string {
	neg := bp < 0
	if neg {
		bp = -bp
	}
	whole := bp / 100
	frac := bp % 100
	out := strconv.FormatInt(whole, 10) + "."
	if frac < 10 {
		out += "0"
	}
	out += strconv.FormatInt(frac, 10)
	if neg {
		return "-" + out
	}
	return out
}

// currentAdminID 读取当前后台用户 id（RequireJWT 已写入上下文）。
func (d *Deps) currentAdminID(c *gin.Context) int64 {
	return middleware.UserID(c)
}
