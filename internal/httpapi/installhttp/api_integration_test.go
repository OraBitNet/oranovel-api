//go:build integration

package installhttp

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/installer"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// envelope 只保留断言需要的字段。
type envelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

type statusData struct {
	DBConnected    bool   `json:"db_connected"`
	Installed      bool   `json:"installed"`
	Migrated       bool   `json:"migrated"`
	SiteConfigured bool   `json:"site_configured"`
	HasAdmin       bool   `json:"has_admin"`
	SiteName       string `json:"site_name"`
	SiteURL        string `json:"site_url"`
	Timezone       string `json:"timezone"`
}

func setupEngine(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := testdb.Start(t)
	// testdb 会清空 roles 且不再重播种子，创建管理员前必须补回 admin 角色。
	if err := db.Exec(`INSERT INTO roles (key, name) VALUES ('admin', '管理员') ON CONFLICT (key) DO NOTHING`).Error; err != nil {
		t.Fatalf("补建 admin 角色失败: %v", err)
	}
	inst := installer.New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := gin.New()
	New(testConfig(), inst, nil).RegisterAPI(r.Group("/api/v1/install"))
	return r
}

func call(t *testing.T, r *gin.Engine, method, path, body string) (*httptest.ResponseRecorder, envelope) {
	t.Helper()
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var env envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("%s %s: 解析响应失败: %v (body: %s)", method, path, err, rec.Body.String())
	}
	return rec, env
}

func readStatus(t *testing.T, r *gin.Engine) statusData {
	t.Helper()
	rec, env := call(t, r, http.MethodGet, "/api/v1/install/status", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status: code = %d, body = %s", rec.Code, rec.Body.String())
	}
	var data statusData
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("解析 status 失败: %v", err)
	}
	return data
}

// TestInstallFlow 走一遍完整安装，并锁定安装后的写接口必须被拒绝。
func TestInstallFlow(t *testing.T) {
	r := setupEngine(t)

	// 1) 迁移已由 testdb 执行，站点尚未配置。
	st := readStatus(t, r)
	if !st.DBConnected || !st.Migrated {
		t.Fatalf("初始状态异常: %+v", st)
	}
	if st.SiteConfigured || st.HasAdmin || st.Installed {
		t.Fatalf("初始状态不应已完成站点/管理员: %+v", st)
	}
	// 断言回落到配置里的站点名，而不是某个字面量：品牌改过一次名
	// （Jio → OraBit），硬编码的结果就是这条用例在改名后一直失败。
	if want := testConfig().SiteName; st.SiteName != want {
		t.Fatalf("未配置时应回落到配置站点名 %q，实际 %q", want, st.SiteName)
	}

	// 2) 站点校验：字段级错误必须带 field，前端才能落到输入框。
	cases := []struct{ body, field string }{
		{`{"site_name":"","site_url":"","timezone":""}`, "site_name"},
		{`{"site_name":"站点","site_url":"example.com","timezone":""}`, "site_url"},
		{`{"site_name":"站点","site_url":"","timezone":"Mars/Olympus"}`, "timezone"},
	}
	for _, tc := range cases {
		rec, env := call(t, r, http.MethodPost, "/api/v1/install/site", tc.body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: code = %d, want 422 (body: %s)", tc.body, rec.Code, rec.Body.String())
			continue
		}
		if got, _ := env.Error.Details["field"].(string); got != tc.field {
			t.Errorf("%s: field = %q, want %q", tc.body, got, tc.field)
		}
	}

	// 3) 保存站点后状态回读应带回保存值。
	rec, _ := call(t, r, http.MethodPost, "/api/v1/install/site",
		`{"site_name":"我的站","site_url":"https://novel.example.com","timezone":"Asia/Shanghai"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("保存站点: code = %d, body = %s", rec.Code, rec.Body.String())
	}
	st = readStatus(t, r)
	if !st.SiteConfigured || st.SiteName != "我的站" || st.SiteURL != "https://novel.example.com" {
		t.Fatalf("站点回读异常: %+v", st)
	}

	// 4) 创建管理员，重复调用保持幂等成功。
	adminBody := `{"username":"admin","email":"admin@example.com","password":"supersecret"}`
	rec, _ = call(t, r, http.MethodPost, "/api/v1/install/admin", adminBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建管理员: code = %d, body = %s", rec.Code, rec.Body.String())
	}
	rec, _ = call(t, r, http.MethodPost, "/api/v1/install/admin", adminBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("重复创建管理员应幂等成功: code = %d, body = %s", rec.Code, rec.Body.String())
	}
	if st = readStatus(t, r); !st.HasAdmin {
		t.Fatalf("管理员创建后 has_admin 应为 true: %+v", st)
	}

	// 5) 完成安装。
	rec, _ = call(t, r, http.MethodPost, "/api/v1/install/finish", "{}")
	if rec.Code != http.StatusOK {
		t.Fatalf("完成安装: code = %d, body = %s", rec.Code, rec.Body.String())
	}
	st = readStatus(t, r)
	if !st.Installed {
		t.Fatalf("完成安装后 installed 应为 true: %+v", st)
	}
	// 已安装后状态只回最小集合，不再暴露站点配置。
	if st.SiteName != "" || st.SiteURL != "" {
		t.Fatalf("已安装状态不应暴露站点配置: %+v", st)
	}

	// 6) 安装完成后的写接口必须被拒绝，否则匿名请求仍能改写设置。
	for _, path := range []string{"migrate", "site", "admin", "finish"} {
		rec, env := call(t, r, http.MethodPost, "/api/v1/install/"+path, `{}`)
		if rec.Code != http.StatusConflict {
			t.Errorf("%s: code = %d, want 409 (body: %s)", path, rec.Code, rec.Body.String())
			continue
		}
		if env.Error.Code != "already_installed" {
			t.Errorf("%s: error code = %q, want already_installed", path, env.Error.Code)
		}
	}
}
