package public

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/mailer"
	"git.orabit.net/orabit/oranovel-api/internal/sms"
)

// stubMailer 只实现「能否发信」，避免测试依赖真实 SMTP。
type stubMailer struct{ ready bool }

func (m stubMailer) Configured(context.Context) bool            { return m.ready }
func (m stubMailer) Send(context.Context, mailer.Message) error { return nil }

func testGinContext(t *testing.T) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/user/auth/options", nil)
	return c
}

// devSMS 模拟「开发环境已选服务商」：Configured 为 true，但发送只写日志。
func devSMS() *sms.Service {
	return sms.New(slog.Default(), true, func(context.Context) sms.Settings {
		return sms.Settings{Provider: sms.ProviderAliyun}
	})
}

func TestNormalizeVerifyType(t *testing.T) {
	c := testGinContext(t)
	cases := []struct {
		name string
		in   string
		deps Deps
		want string
	}{
		{"关闭", "none", Deps{}, "none"},
		{"空值", "", Deps{}, "none"},
		{"邮箱", "email", Deps{}, "email"},
		{"手机但短信未配", "phone", Deps{}, "none"},
		{"手机且短信可用", "phone", Deps{SMS: devSMS()}, "phone"},
		{"邮箱或手机按手机走", "email_phone", Deps{SMS: devSMS()}, "phone"},
		{"手机未配但邮件可用时退化", "phone", Deps{Mail: stubMailer{ready: true}}, "email"},
	}
	for _, tc := range cases {
		if got := normalizeVerifyType(tc.deps, c, tc.in); got != tc.want {
			t.Errorf("%s: normalizeVerifyType(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestSMSCodeTTLDefault(t *testing.T) {
	c := testGinContext(t)
	if got := smsCodeTTL(Deps{}, c); got != 5 {
		t.Fatalf("缺省有效期应为 5 分钟，得到 %d", got)
	}
}

// TestPhoneCodeRouteRequiresSMS 确认路由已挂载，且在短信未配置时给出信封错误。
func TestPhoneCodeRouteRequiresSMS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user")
	registerPhoneAuth(g, Deps{})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/user/auth/sms/code",
		strings.NewReader(`{"phone":"13800138000","purpose":"login"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("短信未配置时应返回 403，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var env httpx.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if env.Error == nil || env.Error.Code != "sms_disabled" {
		t.Fatalf("错误码应为 sms_disabled，实际 %s", rec.Body.String())
	}
}

// TestPhoneCodeRejectsUnknownPurpose 非法用途在读取设置之前就被拦掉。
//
// bind 与 change 都不属于公开发码口：bind 必须带会话走 /me/phone/code，
// change 只能由服务端向当前号码发出。
func TestPhoneCodeRejectsUnknownPurpose(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user")
	registerPhoneAuth(g, Deps{SMS: devSMS()})

	for _, purpose := range []string{"hack", "change", "bind"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/user/auth/sms/code",
			strings.NewReader(`{"phone":"13800138000","purpose":"`+purpose+`"}`))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("用途 %s 应返回 400，实际 %d: %s", purpose, rec.Code, rec.Body.String())
		}
		var env httpx.Envelope
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		if env.Error == nil || env.Error.Code != "invalid_purpose" {
			t.Fatalf("用途 %s 的错误码应为 invalid_purpose，实际 %s", purpose, rec.Body.String())
		}
	}
}

// TestPhoneRoutesAreRegistered 守住手机号链路的全部入口。
//
// 换绑依赖「新号发码 + 当前号发码 + 带旧码提交」，解绑依赖独立端点；
// 少一条就是整条流程断掉，且前端的失败现象只会是 404。
// DELETE /me/phone 已移除：解绑必须带验证码，不能留下无验证的旁路。
func TestPhoneRoutesAreRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerPhoneAuth(r.Group("/api/v1/user"), Deps{})

	registered := make(map[string]bool, len(r.Routes()))
	for _, route := range r.Routes() {
		registered[route.Method+" "+route.Path] = true
	}

	want := []string{
		"POST /api/v1/user/auth/sms/code",
		"POST /api/v1/user/auth/sms/code/login",
		"POST /api/v1/user/me/phone/code",
		"POST /api/v1/user/me/phone/code/current",
		"POST /api/v1/user/me/phone",
		"POST /api/v1/user/me/phone/unbind",
	}
	for _, route := range want {
		if !registered[route] {
			t.Errorf("缺少路由 %s", route)
		}
	}
	if registered["DELETE /api/v1/user/me/phone"] {
		t.Error("DELETE /api/v1/user/me/phone 应已移除：解绑必须验证当前号码")
	}
}

// TestAuthOptionsReportsSMSSeparately 锁住「短信能力」与「手机号登录入口」的解耦。
//
// 设置页在短信可用但手机号登录关闭时，仍然要能绑定/换绑/解绑；
// 反过来，手机号登录开着但短信没配好时，登录入口不能出现。
func TestAuthOptionsReportsSMSSeparately(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/user/auth/options", nil)

	authOptions(c, Deps{SMS: devSMS()})

	var env struct {
		Success bool `json:"success"`
		Data    struct {
			SMS struct {
				Enabled bool `json:"enabled"`
			} `json:"sms"`
			PhoneCode struct {
				Enabled bool `json:"enabled"`
			} `json:"phone_code"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if !env.Success {
		t.Fatalf("authOptions 应返回成功信封: %s", rec.Body.String())
	}
	if !env.Data.SMS.Enabled {
		t.Errorf("短信已配置时 sms.enabled 应为 true: %s", rec.Body.String())
	}
	if env.Data.PhoneCode.Enabled {
		t.Errorf("默认未开启手机号登录时 phone_code.enabled 应为 false: %s", rec.Body.String())
	}
}
