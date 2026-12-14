package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/config"
)

func TestOriginCheck(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(OriginCheck([]string{"https://oranovel.example.com"}))
	r.POST("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	r.GET("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	cases := []struct {
		name   string
		method string
		origin string
		want   int
	}{
		{"白名单内 Origin", http.MethodPost, "https://oranovel.example.com", http.StatusOK},
		{"白名单内 Origin 大小写", http.MethodPost, "https://OraNoveL.example.com", http.StatusOK},
		{"其他 Origin", http.MethodPost, "https://evil.example.com", http.StatusForbidden},
		{"同源无 Origin（curl/网关）", http.MethodPost, "", http.StatusOK},
		{"GET 不检查", http.MethodGet, "https://evil.example.com", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(c.method, "/x", nil)
			if c.origin != "" {
				req.Header.Set("Origin", c.origin)
			}
			r.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d（body=%s）", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

func TestOriginCheckEmptyAllowlistRejectsBrowserOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(OriginCheck(nil))
	r.POST("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.Header.Set("Origin", "https://oranovel.example.com")
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("未配置白名单时应拒绝浏览器来源，got %d", rec.Code)
	}
}

// TestConfigSetCookieRespectsSameSite 回归测试：SetCookie 不能再被调用方
// 之前设置的 SameSite 覆盖（旧代码在写 Cookie 前先 SetSameSite(Lax)，
// 把跨注册域所需的 None 冲掉了）。
func TestConfigSetCookieRespectsSameSite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		cfg      string
		contains string
	}{
		{"lax", "SameSite=Lax"},
		{"none", "SameSite=None"},
		{"strict", "SameSite=Strict"},
	}
	for _, c := range cases {
		t.Run(c.cfg, func(t *testing.T) {
			cfg := &config.Config{Cookie: config.CookieConfig{SameSite: c.cfg, Secure: true}}
			r := gin.New()
			r.GET("/set", func(ctx *gin.Context) {
				cfg.SetCookie(ctx, "oranovel_session", "v", 60, "/", true)
				ctx.String(http.StatusOK, "ok")
			})
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/set", nil))
			got := rec.Header().Get("Set-Cookie")
			if got == "" {
				t.Fatal("没有写出 Set-Cookie")
			}
			if !strings.Contains(got, c.contains) {
				t.Fatalf("Set-Cookie = %q, want %s", got, c.contains)
			}
			if !strings.Contains(got, "HttpOnly") {
				t.Fatalf("缺少 HttpOnly: %q", got)
			}
		})
	}
}

func TestNoStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(NoStore())
	r.POST("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/x", nil))
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
}
