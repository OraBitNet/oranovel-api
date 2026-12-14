package public

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestOAuthStartRedirectsToProvider 保证 /auth/oauth/:provider/start 直接 302。
//
// 前端用 <a href> 指向这个地址（other-sign-in.tsx），靠的是浏览器对
// 302 的原生跟随。如果它返回 JSON，用户点下去只会停在一个显示
// {"success":true,...,"data":{"url":"https://github.com/..."}} 的页面上，
// 永远进不了第三方授权页——这正是「按钮像个空按钮」的直接原因。
func TestOAuthStartRedirectsToProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user")

	// Deps{} 下 OAuth 为 nil，走的是「未启用」分支：它同样必须 302 回登录页
	// 并带上错误码，而不是回 JSON。
	registerOAuth(g, Deps{})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/user/auth/oauth/github/start?next=/me", nil)
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("期望 302 跳转，实际 %d：前端 <a href> 会停在原地只看到 JSON", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if loc == "" {
		t.Fatal("302 缺少 Location 头")
	}
	// 未启用时也要落回登录页，并把错误码带过去。
	if !contains(loc, "/sign") || !contains(loc, "error=") {
		t.Fatalf("回跳地址应指向登录页并带 error 参数，实际 %q", loc)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
