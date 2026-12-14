package installhttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/config"
)

func testConfig() *config.Config {
	return &config.Config{
		SiteName: "OraBit",
		SiteURL:  "https://example.com",
		Timezone: "Asia/Shanghai",
		Version:  "test",
	}
}

// TestRegisterInstallAPINoConflict 保证安装 JSON 组能无冲突装配。
func TestRegisterInstallAPINoConflict(t *testing.T) {
	gin.SetMode(gin.TestMode)
	defer func() {
		if e := recover(); e != nil {
			t.Fatalf("注册安装路由时 panic：%v", e)
		}
	}()
	r := gin.New()
	h := New(testConfig(), nil, nil)
	h.RegisterAPI(r.Group("/api/v1/install"))

	for _, route := range []string{
		"GET /api/v1/install/status",
		"POST /api/v1/install/migrate",
		"POST /api/v1/install/site",
		"POST /api/v1/install/admin",
		"POST /api/v1/install/finish",
	} {
		found := false
		for _, info := range r.Routes() {
			if info.Method+" "+info.Path == route {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("缺少路由 %s", route)
		}
	}
}

// TestAPIWithoutDatabase 确认数据库不可用时状态可读、写接口是 503 而不是 panic。
func TestAPIWithoutDatabase(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	New(testConfig(), nil, nil).RegisterAPI(r.Group("/api/v1/install"))

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/install/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var status struct {
		Success bool `json:"success"`
		Data    struct {
			DBConnected bool `json:"db_connected"`
			Installed   bool `json:"installed"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !status.Success || status.Data.DBConnected || status.Data.Installed {
		t.Fatalf("unexpected status payload: %s", rec.Body.String())
	}

	for _, path := range []string{"migrate", "site", "admin", "finish"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/install/"+path, nil)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status = %d, want 503", path, rec.Code)
			continue
		}
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
			t.Errorf("%s: 解析响应失败: %v", path, err)
			continue
		}
		if envelope.Error.Code != "db_unavailable" {
			t.Errorf("%s: error code = %q, want db_unavailable", path, envelope.Error.Code)
		}
	}
}
