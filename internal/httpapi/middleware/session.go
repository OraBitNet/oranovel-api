package middleware

import (
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// SessionCookie 是前台登录会话 Cookie 名。
const SessionCookie = "oranovel_session"

// SessionUserID 返回当前会话用户 id（0 表示访客）。
func SessionUserID(c *gin.Context) int64 {
	if v, ok := c.Get("session_user_id"); ok {
		if id, ok := v.(int64); ok {
			return id
		}
	}
	return 0
}

// SessionRoles 返回当前会话用户角色。
func SessionRoles(c *gin.Context) []string {
	if v, ok := c.Get("session_roles"); ok {
		if rs, ok := v.([]string); ok {
			return rs
		}
	}
	return nil
}

// SessionTokenHash 返回当前会话 token 的哈希。
//
// 「活跃会话」列表要靠它标记「当前设备」，退出其他设备也要靠它排除自己。
// 只暴露哈希，原始 token 仍然只存在于 HttpOnly Cookie 里。
func SessionTokenHash(c *gin.Context) string {
	if v, ok := c.Get("session_token_hash"); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// OptionalSession 解析会话 Cookie；无效或缺失时按访客放行，从不拦截。
func OptionalSession(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		if db == nil {
			c.Next()
			return
		}
		raw, err := c.Cookie(SessionCookie)
		if err == nil && raw != "" {
			var row struct {
				UserID    int64
				ExpiresAt time.Time
			}
			hash := auth.HashToken(raw)
			err := db.WithContext(c.Request.Context()).Raw(`
				SELECT user_id, expires_at FROM sessions WHERE token_hash = ?`, hash).
				Scan(&row).Error
			if err == nil && row.UserID > 0 && time.Now().Before(row.ExpiresAt) {
				c.Set("session_user_id", row.UserID)
				c.Set("session_token_hash", hash)
				var roles []string
				_ = db.WithContext(c.Request.Context()).Raw(`
					SELECT r.key FROM roles r JOIN user_roles ur ON ur.role_id = r.id WHERE ur.user_id = ?`, row.UserID).
					Scan(&roles).Error
				c.Set("session_roles", roles)
				var permissions []string
				_ = db.WithContext(c.Request.Context()).Raw(`
				SELECT DISTINCT p.key FROM permissions p
				JOIN role_permissions rp ON rp.permission_id = p.id
				JOIN user_roles ur ON ur.role_id = rp.role_id WHERE ur.user_id = ?`, row.UserID).
					Scan(&permissions).Error
				c.Set("permissions", permissions)
			}
		}
		c.Next()
	}
}

// RequireSession 要求已登录的前台会话。
//
// 401 走统一信封（httpx.Fail），与其余 API 错误一样带 error.code 与 request_id。
func RequireSession() gin.HandlerFunc {
	return func(c *gin.Context) {
		if SessionUserID(c) <= 0 {
			httpx.Fail(c, httpx.Unauthorized("请先登录"))
			return
		}
		c.Next()
	}
}
