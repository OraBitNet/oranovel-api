package public

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestOAuthBindRequiresSession 保证「绑定第三方」入口必须有会话。
//
// 这个端点把会话里的 uid 写进 OAuth state，回调据此把第三方账号绑到那个
// 用户。匿名可达时，攻击者可以先用自己账号发起绑定、把链接甩给别人点，
// 把受害者的 GitHub 绑到自己账号上。所以它必须和 /start 区别对待：
// /start 是登录入口，匿名是对的；/bind 不是。
func TestOAuthBindRequiresSession(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user")
	registerOAuth(g, Deps{})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/user/auth/oauth/github/bind?next=/me", nil)
	r.ServeHTTP(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatal("/bind 匿名可达：会话 uid 会被当成 0，绑定目标不可信")
	}
	// 401/403 都算拦住了；这里只要求它不是 200，因为具体的未登录行为由
	// RequireSession 决定（JSON 401 或 302 回登录页），不属于本测试的契约。
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden &&
		rec.Code != http.StatusFound && rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("/bind 应被会话中间件拦下，实际状态码 %d", rec.Code)
	}
}

// TestOAuthBindIsDistinctRouteFromStart 守住两条路由必须同时存在且路径不同。
//
// /start 是登录，/bind 是绑定，共用同一个回调。如果把 /bind 误删，前端就只能
// 指向 /start，已登录用户点「绑定 GitHub」会被静默切换成那个 GitHub 对应的
// 账号——一个能把人登成别人的缺陷。路由表由 routes_check_test.go 断言，
// 这里补一条「两者确实是不同路径」的说明性断言。
func TestOAuthBindIsDistinctRouteFromStart(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user")
	registerOAuth(g, Deps{})

	paths := map[string]bool{}
	for _, route := range r.Routes() {
		paths[route.Method+" "+route.Path] = true
	}
	if !paths["GET /api/v1/user/auth/oauth/:provider/start"] {
		t.Fatal("缺少 /start：登录流程会断")
	}
	if !paths["GET /api/v1/user/auth/oauth/:provider/bind"] {
		t.Fatal("缺少 /bind：前端无法提供「绑定第三方」入口")
	}
	if !paths["GET /api/v1/user/auth/oauth/:provider/callback"] {
		t.Fatal("缺少 /callback：两条流程都无法收尾")
	}
}
