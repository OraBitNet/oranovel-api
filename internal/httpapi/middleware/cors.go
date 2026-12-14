package middleware

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/config"
)

// CORS 允许前端域携带凭据跨域调用 JSON API。
//
// 为什么手写而不是用 gin-contrib/cors：那个库在 Origin 不在白名单时直接
// AbortWithStatus(403)，响应体是空的，而且发生在我们的中间件之前。按 Fetch
// 规范，服务端对未授权 Origin 的正确做法是「照常返回，只是不加
// Access-Control-Allow-Origin」——由浏览器去拦。这样：
//   - 前端能读到 4xx/5xx 的 JSON 错误信封（否则只会看到 CORS 报错）；
//   - curl / 网关回调等非浏览器客户端不受影响。
//
// 关键约束：
//   - AllowCredentials 为真时不能使用 "*"，必须回显具体 Origin。
//   - 必须注册在路由之前：Gin 在注册路由时拷贝当时的中间件链。
//   - 必须放在安装守卫之前：否则未安装时预检返回 503，浏览器只会报一个
//     无法解读的 CORS 错误。
func CORS(cfg config.CORSConfig) gin.HandlerFunc {
	allowed := make(map[string]struct{}, len(cfg.AllowedOrigins))
	for _, o := range cfg.AllowedOrigins {
		if o = strings.TrimSpace(o); o != "" {
			allowed[strings.ToLower(o)] = struct{}{}
		}
	}
	maxAge := cfg.MaxAge
	if maxAge <= 0 {
		maxAge = 10 * time.Minute
	}
	maxAgeSec := strconv.Itoa(int(maxAge.Seconds()))

	const (
		allowMethods = "GET, POST, PUT, PATCH, DELETE, OPTIONS, HEAD"
		allowHeaders = "Origin, Content-Type, Accept, Authorization, " +
			"Idempotency-Key, X-Request-Id, X-Requested-With, Range, If-Range"
		exposeHeaders = "X-Request-Id, Content-Length, Content-Range, Accept-Ranges"
	)

	return func(c *gin.Context) {
		origin := strings.TrimSpace(c.GetHeader("Origin"))
		if origin == "" {
			c.Next()
			return
		}

		// 同源请求：浏览器也会带 Origin（部分场景），不需要 CORS 头。
		if origin == "http://"+c.Request.Host || origin == "https://"+c.Request.Host {
			c.Next()
			return
		}

		// 无论是否命中白名单都要 Vary，否则中间缓存会把 A 域的结果发给 B 域。
		c.Header("Vary", "Origin")

		if _, ok := allowed[strings.ToLower(origin)]; ok {
			h := c.Writer.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			if cfg.AllowCredentials {
				h.Set("Access-Control-Allow-Credentials", "true")
			}
			h.Set("Access-Control-Expose-Headers", exposeHeaders)
			if c.Request.Method == http.MethodOptions {
				h.Set("Access-Control-Allow-Methods", allowMethods)
				if reqHeaders := c.GetHeader("Access-Control-Request-Headers"); reqHeaders != "" {
					h.Set("Access-Control-Allow-Headers", reqHeaders)
				} else {
					h.Set("Access-Control-Allow-Headers", allowHeaders)
				}
				h.Set("Access-Control-Max-Age", maxAgeSec)
				c.AbortWithStatus(http.StatusNoContent)
				return
			}
		}
		// 未授权 Origin：不加 CORS 头，请求照常进入业务链。
		// 写请求由 OriginCheck 给出 403 信封，读请求由浏览器自己拦。
		c.Next()
	}
}
