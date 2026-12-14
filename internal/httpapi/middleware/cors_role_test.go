package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/config"
)

func TestCORSExactOriginWithCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(CORS(config.CORSConfig{
		AllowedOrigins:   []string{"https://oranovel.example.com"},
		AllowCredentials: true,
	}))
	r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "pong") })

	// 允许的 Origin：回显 Origin，并带凭据与 Vary。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("Origin", "https://oranovel.example.com")
	r.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://oranovel.example.com" {
		t.Fatalf("Allow-Origin = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("Allow-Credentials = %q", got)
	}
	if got := rec.Header().Get("Vary"); got == "" {
		t.Fatal("缺少 Vary 头，缓存会串域")
	}

	// 未授权的 Origin：不回 Allow-Origin，但请求必须照常进入业务链（不能 403）。
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	r.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("未授权 Origin 不应回显，got %q", got)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("未授权 Origin 不应中断请求，got %d（body=%s）", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Vary"); got != "Origin" {
		t.Fatalf("缺少 Vary: Origin，共享缓存会串域，got %q", got)
	}
}

func TestCORSPreflightIsAnswered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(CORS(config.CORSConfig{
		AllowedOrigins:   []string{"http://localhost:3000"},
		AllowCredentials: true,
	}))
	// 故意只挂一个 POST 路由，预检必须由中间件直接答完，不进入处理链。
	r.POST("/api/v1/user/login", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/api/v1/user/login", nil)
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "Authorization,Idempotency-Key")
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("预检状态码 = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got == "" {
		t.Fatal("预检未返回 Allow-Headers")
	}
}

func TestRequireAdminRole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name  string
		roles []string
		want  int
	}{
		{"admin", []string{"admin"}, http.StatusOK},
		{"super_admin", []string{"admin", "super_admin"}, http.StatusOK},
		{"editor 默认被拒", []string{"editor"}, http.StatusForbidden},
		{"无角色", nil, http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := gin.New()
			r.GET("/x", func(ctx *gin.Context) {
				if c.roles != nil {
					ctx.Set(KeyRoles, c.roles)
				}
				ctx.Next()
			}, RequireAdminRole(), func(ctx *gin.Context) { ctx.String(http.StatusOK, "ok") })

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d（body=%s）", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

func TestRequireAdminRoleCustomSet(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/x", func(ctx *gin.Context) {
		ctx.Set(KeyRoles, []string{"editor"})
		ctx.Next()
	}, RequireAdminRole("admin", "editor"), func(ctx *gin.Context) { ctx.String(http.StatusOK, "ok") })

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("配置允许 editor 后仍被拒：%d", rec.Code)
	}
}
