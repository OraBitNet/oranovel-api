package api

import (
	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
)

// AdminSearchStatus 返回搜索/邮件集成状态。
//
// meilisearch 拆分 configured 与 reachable：前者是后台是否配了引擎，
// 后者是本次真实的 /health 探测。只配置了但连不上时 available 为 false，
// 页面据此把「启用但不可用」和「未启用」区分开。
//
// GET /admin/system/integrations
func (d *Deps) AdminSearchStatus(c *gin.Context) {
	ctx := c.Request.Context()
	meili := gin.H{
		"available":  false,
		"configured": false,
		"indexes":    []string{"forum_topics", "services"},
	}
	if d.Search != nil {
		host, prefix := d.Search.Endpoint(ctx)
		configured, latency, err := d.Search.Status(ctx)
		meili["configured"] = configured
		meili["available"] = configured && err == nil
		meili["host"] = host
		meili["index_prefix"] = prefix
		meili["latency_ms"] = latency.Milliseconds()
		if err != nil {
			meili["detail"] = err.Error()
		}
	}
	out := gin.H{
		"meilisearch": meili,
		"email": gin.H{
			"available": d.Notifications != nil && d.Notifications.MailConfigured(ctx),
		},
	}
	if d.Search != nil && meili["available"] == true {
		_ = d.Search.EnsureIndexes(ctx)
	}
	httpx.OK(c, out, "")
}

// AdminRebuildSearchIndex 全量重建搜索索引。
//
// POST /admin/system/search/rebuild
func (d *Deps) AdminRebuildSearchIndex(c *gin.Context) {
	if d.Search == nil {
		httpx.Fail(c, httpx.BadRequest("search_unavailable", "未启用 MeiliSearch，当前使用 PostgreSQL 全文检索"))
		return
	}
	if configured, _, err := d.Search.Status(c.Request.Context()); !configured || err != nil {
		httpx.Fail(c, httpx.BadRequest("search_unavailable", "MeiliSearch 不可达，当前使用 PostgreSQL 全文检索"))
		return
	}
	var body struct {
		Target string `json:"target"` // forum | all
	}
	_ = c.ShouldBindJSON(&body)
	target := body.Target
	if target == "" {
		target = "all"
	}
	ctx := c.Request.Context()
	result := gin.H{}
	if target == "forum" || target == "all" {
		if d.Forum == nil {
			result["forum"] = 0
		} else {
			n, err := d.Forum.RebuildIndex(ctx)
			if err != nil {
				httpx.Fail(c, err)
				return
			}
			result["forum"] = n
		}
	}
	d.audit(c, "search.rebuild", "search", target, result)
	httpx.OK(c, result, "索引已重建")
}

// AdminSendTestEmail 发送测试邮件，验证 SMTP 配置。
//
// POST /admin/system/email/test {to}
func (d *Deps) AdminSendTestEmail(c *gin.Context) {
	if d.Notifications == nil {
		httpx.Fail(c, httpx.BadRequest("email_unavailable", "通知服务不可用"))
		return
	}
	var body struct {
		To string `json:"to"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.To == "" {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请填写收件邮箱"))
		return
	}
	// 通过 notify 发送给指定地址：临时构造一条系统通知，复用邮件渲染。
	if err := d.Notifications.SendTestEmail(c.Request.Context(), body.To); err != nil {
		httpx.Fail(c, httpx.BadRequest("email_failed", err.Error()))
		return
	}
	d.audit(c, "email.test", "email", "", map[string]any{"to": body.To})
	httpx.OK(c, gin.H{"to": body.To}, "测试邮件已发送")
}

// AdminSendBroadcast 给用户或全员发送站内信（后台）。
//
// POST /admin/notifications/broadcast {user_id|all, title, body}
func (d *Deps) AdminSendBroadcast(c *gin.Context) {
	if d.Notifications == nil {
		httpx.Fail(c, httpx.BadRequest("notify_unavailable", "通知服务不可用"))
		return
	}
	var body struct {
		UserID int64  `json:"user_id"`
		All    bool   `json:"all"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		URL    string `json:"target_url"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Title == "" {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "标题必填"))
		return
	}
	ctx := c.Request.Context()
	if body.All {
		var ids []int64
		if err := d.DB.WithContext(ctx).Raw("SELECT id FROM users WHERE deleted_at IS NULL AND status = 'active'").
			Scan(&ids).Error; err != nil {
			httpx.Fail(c, err)
			return
		}
		n := d.Notifications.SendMany(ctx, ids, notify.SendInput{
			Type: notify.TypeSystem, Title: body.Title, Body: body.Body, TargetURL: body.URL,
		})
		d.audit(c, "notifications.broadcast", "user", "all", map[string]any{"count": n})
		httpx.OK(c, gin.H{"count": n}, "已发送")
		return
	}
	if body.UserID <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请选择用户"))
		return
	}
	if err := d.Notifications.Send(ctx, notify.SendInput{
		UserID: body.UserID, Type: notify.TypeSystem,
		Title: body.Title, Body: body.Body, TargetURL: body.URL,
	}); err != nil {
		httpx.Fail(c, err)
		return
	}
	d.audit(c, "notifications.send", "user", itoa64(body.UserID), nil)
	httpx.OK(c, nil, "已发送")
}
