package api

import (
	"strconv"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// 登录设备（活跃会话）。
//
// 列表与认证中间件读同一张 sessions 表：这里删掉的行，就是下一次请求
// 判定为未登录的那一行，不存在「列表里退出了但实际还在」的偏差。

// MySessions 列出当前账号仍在有效期内的登录设备。
//
// GET /api/v1/user/me/sessions
func (d *Deps) MySessions(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	items, err := d.Users.ListSessions(c.Request.Context(), uid, middleware.SessionTokenHash(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// RevokeMySession 让指定设备下线。
//
// DELETE /api/v1/user/me/sessions/:id
//
// 允许退出当前设备（浏览器直接调接口时唯一合理的处理）：删掉当前会话后
// 一并清 Cookie，响应仍然按信封返回，前端据此跳登录页。
func (d *Deps) RevokeMySession(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "会话编号无效"))
		return
	}
	uid := middleware.SessionUserID(c)
	revoked, wasCurrent, err := d.Users.RevokeSession(
		c.Request.Context(), uid, id, middleware.SessionTokenHash(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if !revoked {
		httpx.Fail(c, httpx.NotFound("会话不存在或已经退出"))
		return
	}
	if wasCurrent {
		d.Config.SetCookie(c, middleware.SessionCookie, "", -1, "/", true)
		httpx.OK(c, gin.H{"revoked": true, "current": true}, "当前设备已退出")
		return
	}
	httpx.OK(c, gin.H{"revoked": true, "current": false}, "该设备已退出")
}

// RevokeOtherSessions 退出除当前设备外的全部会话。
//
// POST /api/v1/user/me/sessions/revoke-others
func (d *Deps) RevokeOtherSessions(c *gin.Context) {
	uid := middleware.SessionUserID(c)
	n, err := d.Users.RevokeOtherSessions(c.Request.Context(), uid, middleware.SessionTokenHash(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if n == 0 {
		httpx.OK(c, gin.H{"revoked": 0}, "没有其他登录设备")
		return
	}
	httpx.OK(c, gin.H{"revoked": n}, "已退出其他设备")
}
