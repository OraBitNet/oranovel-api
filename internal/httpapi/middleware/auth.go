package middleware

import (
	"strings"
	"sync/atomic"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// Context 键。
const (
	KeyUserID      = "user_id"
	KeyUsername    = "user"
	KeyRoles       = "roles"
	KeyPermissions = "permissions"
)

// RequireJWT 校验 Authorization: Bearer <access token>。
func RequireJWT(tm *auth.TokenManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			httpx.Fail(c, httpx.Unauthorized("请先登录"))
			return
		}
		raw := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
		claims, err := tm.ParseAccess(raw)
		if err != nil {
			httpx.Fail(c, httpx.Unauthorized("登录已过期，请重新登录"))
			return
		}
		c.Set(KeyUserID, claims.UserID)
		c.Set(KeyUsername, claims.Username)
		c.Set(KeyRoles, claims.Roles)
		c.Set(KeyPermissions, claims.Permissions)
		c.Next()
	}
}

// DeniedHook 在权限校验失败时被调用。
//
// middleware 包不持有数据库与日志依赖（避免反向依赖 api/app），因此由装配层
// 在启动时通过 SetDeniedHook 注入一个上报函数：写入 security 审计、计数或限流。
// hook 必须是轻量且不阻塞的，并且自行处理错误。
type DeniedHook func(c *gin.Context, required []string)

var deniedHook atomic.Value // DeniedHook

// SetDeniedHook 注入权限拒绝回调。传 nil 表示不记录。
func SetDeniedHook(h DeniedHook) {
	if h == nil {
		deniedHook.Store(DeniedHook(nil))
		return
	}
	deniedHook.Store(h)
}

func reportDenied(c *gin.Context, required []string) {
	h, _ := deniedHook.Load().(DeniedHook)
	if h == nil {
		return
	}
	defer func() { _ = recover() }() // 上报失败绝不能影响 403 响应本身
	h(c, required)
}

// RequirePermission 要求任一权限；管理员（admin / super_admin 角色）放行。
func RequirePermission(perms ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if HasPermission(c, perms...) {
			c.Next()
			return
		}
		reportDenied(c, perms)
		httpx.Fail(c, httpx.Forbidden("permission_denied", "没有执行该操作的权限"))
	}
}

// HasPermission 判断当前会话是否拥有任一权限，admin / super_admin 整体放行。
//
// 与 RequirePermission 共用同一套判定，供 handler 内部做「按权限裁剪返回字段」
// 之类的细粒度处理（例如仪表盘只把有权限的指标算出来）。
func HasPermission(c *gin.Context, perms ...string) bool {
	roles, _ := c.Get(KeyRoles)
	if rs, ok := roles.([]string); ok {
		for _, r := range rs {
			if r == "admin" || r == "super_admin" {
				return true
			}
		}
	}
	have, _ := c.Get(KeyPermissions)
	hs, _ := have.([]string)
	set := make(map[string]struct{}, len(hs))
	for _, h := range hs {
		set[h] = struct{}{}
	}
	for _, p := range perms {
		if _, ok := set[p]; ok {
			return true
		}
	}
	return false
}

// UserID 从 context 取当前用户 id。
func UserID(c *gin.Context) int64 {
	v, _ := c.Get(KeyUserID)
	if id, ok := v.(int64); ok {
		return id
	}
	return 0
}

// Roles 取当前角色。
func Roles(c *gin.Context) []string {
	v, _ := c.Get(KeyRoles)
	rs, _ := v.([]string)
	return rs
}
