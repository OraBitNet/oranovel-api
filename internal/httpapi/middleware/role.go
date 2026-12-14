package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// RequireAdminRole 在 JWT 解析之后校验「是不是运营账号」。
//
// 与 RequirePermission 的分工：本中间件只回答角色层面的准入问题，
// 细粒度权限点仍由各路由上的 RequirePermission 二次校验。
//
// 允许的角色集合来自 ORANOVEL_ADMIN_ROLES（默认 admin,super_admin）。
// 注意：现网若存在 editor 之类按权限点工作的自定义角色，必须显式加入配置，
// 否则它们登录后会被 403 挡在 /api/v1/admin 之外。
func RequireAdminRole(allowed ...string) gin.HandlerFunc {
	if len(allowed) == 0 {
		allowed = []string{"admin", "super_admin"}
	}
	set := make(map[string]struct{}, len(allowed))
	for _, r := range allowed {
		if r = strings.TrimSpace(r); r != "" {
			set[r] = struct{}{}
		}
	}
	return func(c *gin.Context) {
		roles := Roles(c)
		for _, r := range roles {
			if _, ok := set[r]; ok {
				c.Next()
				return
			}
		}
		// 角色不符时不写安全审计：这不是「权限点不足」，而是身份本身不是运营账号，
		// 逐请求上报会淹没真正的越权尝试。
		httpx.Fail(c, httpx.Forbidden("admin_role_required", "需要管理员角色"))
	}
}
