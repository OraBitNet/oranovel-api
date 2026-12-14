package api

import (
	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
)

// 通知偏好：哪些站内信要收、要不要同时发邮件。
//
// 与阅读器偏好同一套约定：偏好是 JSON 快照，后端不解释字段含义，
// 缺失的键由前端按默认值补齐。这里只负责白名单校验 —— 允许关掉的类型
// 由 notify.MuteableTypes 决定，交易与内容处置类通知不在白名单里，
// 传上来也会被丢弃。

// MyNotificationPrefs 读取当前用户的通知偏好。
//
// GET /api/v1/user/me/notification-prefs
func (d *Deps) MyNotificationPrefs(c *gin.Context) {
	if d.Users == nil {
		httpx.OK(c, gin.H{"prefs": gin.H{}}, "")
		return
	}
	uid := middleware.SessionUserID(c)
	prefs, err := d.Users.GetNotificationPrefs(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"prefs": prefs}, "")
}

// UpdateMyNotificationPrefs 覆盖写入通知偏好。
//
// PUT /api/v1/user/me/notification-prefs  {prefs: {types: {...}, email: bool}}
//
// 用 PUT 而不是 PATCH：前端提交完整快照，「全部恢复默认」意味着
// 清掉自定义键，PATCH 的合并语义表达不了这件事。
func (d *Deps) UpdateMyNotificationPrefs(c *gin.Context) {
	if d.Users == nil {
		httpx.Fail(c, httpx.NotFound("用户服务未启用"))
		return
	}
	var body struct {
		Prefs struct {
			Types map[string]bool `json:"types"`
			Email *bool           `json:"email"`
		} `json:"prefs"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}

	// 按白名单重建快照：不认识的键直接丢弃，缺失的键保持默认（开启）。
	types := make(map[string]any, len(notify.MuteableTypes))
	for _, typ := range notify.MuteableTypes {
		value, ok := body.Prefs.Types[typ]
		if !ok {
			continue
		}
		types[typ] = value
	}
	email := true
	if body.Prefs.Email != nil {
		email = *body.Prefs.Email
	}

	uid := middleware.SessionUserID(c)
	if err := d.Users.SaveNotificationPrefs(c.Request.Context(), uid, map[string]any{
		"types": types,
		"email": email,
	}); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"saved": true}, "已保存")
}
