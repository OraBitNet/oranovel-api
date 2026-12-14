package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// OriginCheck 为「用 Cookie 鉴权的写请求」提供 CSRF 防线。
//
// 背景：CORS 只阻止读取响应，不阻止请求发生。攻击者页面仍然可以发起
// 带 Cookie 的跨站表单 POST（SameSite=Lax 已挡住大部分，但 Lax 对顶层
// 导航的 GET 放行，且跨站表单 POST 在部分旧浏览器/同站不同源场景下仍可能生效）。
// 因此在服务端再校验一次 Origin。
//
// 规则：
//   - 只检查非安全方法（GET/HEAD/OPTIONS 放行），避免影响正常页面浏览。
//   - 请求不带 Origin 时放行：支付网关回调、curl、服务端渲染的内部请求都属于
//     这种情况，它们不可能是用户的浏览器被诱骗发起的。
//   - 带 Origin 但不在白名单内 -> 403。
//
// 白名单与 CORS 共用同一份配置，避免两处不一致。
func OriginCheck(allowedOrigins []string) gin.HandlerFunc {
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for _, o := range allowedOrigins {
		if o = strings.TrimSpace(o); o != "" {
			allowed[strings.ToLower(o)] = struct{}{}
		}
	}
	return func(c *gin.Context) {
		switch c.Request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			c.Next()
			return
		}
		origin := strings.TrimSpace(c.GetHeader("Origin"))
		if origin == "" {
			// 没有 Origin 的写请求来自非浏览器客户端（网关回调、CI、curl）。
			c.Next()
			return
		}
		if _, ok := allowed[strings.ToLower(origin)]; ok {
			c.Next()
			return
		}
		httpx.Fail(c, httpx.Forbidden("origin_not_allowed", "请求来源不被允许"))
	}
}

// NoStore 禁止缓存响应。用于所有会下发或消费 Cookie 的认证端点：
// 登录响应里带 access_token，被中间层缓存就等于把令牌发给下一个访客。
func NoStore() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.Next()
	}
}
