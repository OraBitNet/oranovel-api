package app

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/config"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
)

// testDeps 构造一个只有配置、没有数据库的最小依赖：这正是「未安装」状态，
// 用来验证守卫与 CORS 在不依赖 DB 的情况下行为正确。
func testDeps() *Deps {
	cfg := &config.Config{
		Env:        "dev",
		Version:    "test",
		ListenAddr: ":0",
		CORS: config.CORSConfig{
			AllowedOrigins:   []string{"http://localhost:3000"},
			AllowCredentials: true,
		},
		Cookie:     config.CookieConfig{SameSite: "lax"},
		AdminRoles: []string{"admin", "super_admin"},
	}
	// API 非 nil 才会挂 /api/v1/user 与 /api/v1/admin；零值 Deps 足以注册路由，
	// 各 handler 在测试里不会被真正调用。
	return &Deps{
		Config: cfg,
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		API:    &api.Deps{Config: cfg},
	}
}

func TestEngineAssembly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine, err := New(testDeps())
	if err != nil {
		t.Fatalf("装配失败: %v", err)
	}

	// 路由完整性：关键前缀必须存在，页面类路由必须消失。
	want := map[string]bool{
		"GET /healthz":                              false,
		"GET /readyz":                               false,
		"GET /uploads/*key":                         false,
		"GET /api/v1/install/status":                false,
		"GET /api/v1/user/ping":                     false,
		"POST /api/v1/user/auth/login":              false,
		"POST /api/v1/user/payment/:gateway/notify": false,
		"POST /api/v1/admin/auth/login":             false,
	}
	for _, info := range engine.Routes() {
		key := info.Method + " " + info.Path
		if _, ok := want[key]; ok {
			want[key] = true
		}
		switch {
		case strings.HasPrefix(info.Path, "/static"),
			strings.HasPrefix(info.Path, "/admin"),
			info.Path == "/",
			info.Path == "/install":
			t.Errorf("API 仓库不应再注册页面/静态路由：%s", key)
		}
	}
	for key, found := range want {
		if !found {
			t.Errorf("缺少路由 %s", key)
		}
	}
}

func TestInstallGuardReturnsJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine, err := New(testDeps())
	if err != nil {
		t.Fatalf("装配失败: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/user/ping", nil)
	req.Header.Set("Origin", "http://localhost:3000")
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未安装时 status = %d, want 503", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("未安装响应必须是 JSON，got Content-Type %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "not_installed") {
		t.Fatalf("缺少 not_installed 错误码：%s", rec.Body.String())
	}
	// 未安装时也要带上 CORS 头：否则前端只能看到一个无法解读的跨域失败。
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
		t.Fatalf("未安装响应缺少 CORS 头，got %q", got)
	}

	// 安装接口本身必须放行。
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/install/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("安装状态接口被守卫拦截：%d", rec.Code)
	}
}

func TestAdminRequiresJWT(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine, err := New(testDeps())
	if err != nil {
		t.Fatalf("装配失败: %v", err)
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/admin/dashboard", nil))
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("无 token 访问后台：status = %d, want 401（未安装时 503）", rec.Code)
	}
}
