package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
)

// SelfCheck 在进程内用 httptest 走一遍关键路由，供无浏览器环境做冒烟验证。
// 输出：每个路径的状态码；任一关键路径失败返回 error。
func SelfCheck(ctx context.Context, d *Deps) error {
	engine, err := New(d)
	if err != nil {
		return err
	}
	type check struct {
		method, path, body string
		want               int
		// alsoOK 是额外可接受的状态码（例如 /install 安装完成后 302 到后台）。
		alsoOK []int
	}
	checks := []check{
		{"GET", "/healthz", "", 200, nil},
		{"GET", "/api/v1/install/status", "", 200, nil},
		{"GET", "/api/v1/user/ping", "", 200, []int{503}},
		{"GET", "/api/v1/user/vip/plans", "", 200, []int{503}},
		{"GET", "/api/v1/user/novels", "", 200, []int{503}},
		{"GET", "/api/v1/user/categories", "", 200, []int{503}},
		{"GET", "/api/v1/user/home", "", 200, []int{503}},
		{"GET", "/api/v1/user/search?q=test", "", 200, []int{503}},
		{"GET", "/api/v1/user/forum", "", 200, []int{503}},
		{"GET", "/api/v1/admin/dashboard", "", 401, nil},
		// 预检必须由 CORS 中间件在路由匹配前答完；未安装时也不能被守卫拦成 503。
		{"GET", "/api/v1/nonexistent", "", 404, nil},
	}
	failed := 0
	var token string
	if d.API != nil && d.API.Users != nil && d.DB != nil {
		var username, password string
		_ = d.DB.WithContext(ctx).Raw("SELECT username FROM users ORDER BY id LIMIT 1").Scan(&username).Error
		password = lookupEnv("ORANOVEL_SELFCHECK_PASSWORD")
		if username != "" && password != "" {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/api/v1/admin/auth/login",
				strings.NewReader(fmt.Sprintf(`{"login":%q,"password":%q}`, username, password)))
			req.Header.Set("Content-Type", "application/json")
			engine.ServeHTTP(rec, req)
			var env struct {
				Data struct {
					AccessToken string `json:"access_token"`
				} `json:"data"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &env)
			token = env.Data.AccessToken
			fmt.Printf("  login  %d token=%v\n", rec.Code, token != "")
		}
	}
	for _, c := range checks {
		rec := httptest.NewRecorder()
		var r *http.Request
		if c.body != "" {
			r = httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(c.method, c.path, nil)
		}
		engine.ServeHTTP(rec, r)
		status := "ok"
		if !acceptable(rec.Code, c.want, c.alsoOK) {
			status = "FAIL"
			failed++
		}
		fmt.Printf("  %-4s %-32s %d (want %d) %s\n", c.method, c.path, rec.Code, c.want, status)
	}
	if token != "" {
		for _, p := range []string{
			"/api/v1/admin/auth/me",
			"/api/v1/admin/settings/schema/global",
			"/api/v1/admin/settings/schema/global/common",
			"/api/v1/admin/permissions/capabilities",
			"/api/v1/admin/users",
			"/api/v1/admin/dashboard",
			"/api/v1/admin/system/update",
			"/api/v1/admin/system/upgrade",
			"/api/v1/admin/audit-logs",
		} {
			rec := httptest.NewRecorder()
			r := httptest.NewRequest("GET", p, nil)
			r.Header.Set("Authorization", "Bearer "+token)
			engine.ServeHTTP(rec, r)
			status := "ok"
			if rec.Code != 200 {
				status = "FAIL"
				failed++
			}
			body, _ := io.ReadAll(rec.Body)
			fmt.Printf("  GET  %-32s %d %s %s\n", p, rec.Code, status, firstN(string(body), 60))
		}
	}
	if failed > 0 {
		return fmt.Errorf("自检失败 %d 项", failed)
	}
	fmt.Println("自检完成：全部通过")
	return nil
}

// acceptable 判断状态码是否可接受（主期望值或任一备选值）。
func acceptable(got, want int, also []int) bool {
	if got == want {
		return true
	}
	for _, v := range also {
		if got == v {
			return true
		}
	}
	return false
}

func lookupEnv(k string) string {
	return envOrEmpty(k)
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
