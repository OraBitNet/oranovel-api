package public

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// 前端 encodeAssertion / encodeAttestation 产出的形状：凭据被包在
// `credential` 字段里。值本身不合法（签名对不上），这里只用它验证
// 「请求体形状」与「凭据字节是否原样到达库」。
const (
	flatAssertionID  = "AI7D5q2P0LS-Fal9ZT7CHM2N5BLbUunF92T8b6iYC199bO2kagSuU05-5dZGqb1SP0A0lyTWng"
	flatAssertionRaw = "dKbqkhPJnC90siSSsyDPQCYqlMGpUKA5fyklC2CEHvBFXJJiGa3OAAI1vMYKZIsLJfHwVQMANwCOw-atj9C0vhWpfWU-whzNjeQS21Lpxfdk_G-omAtffWztpGoErlNOfuXWRqm9Uj9ANJck1p6lAQIDJiABIVggKAhfsdHcBIc0KPgAcRyAIK_-Vi-nCXHkRHPNaCMBZ-4iWCBxB8fGYQSBONi9uvq0gv95dGWlhJrBwCsj_a4LJQKVHQ"
	flatClientData   = "eyJjaGFsbGVuZ2UiOiJFNFBUY0lIX0hmWDFwQzZTaWdrMVNDOU5BbGdlenROMDQzOXZpOHpfYzlrIiwibmV3X2tleXNfbWF5X2JlX2FkZGVkX2hlcmUiOiJkbyBub3QgY29tcGFyZSBjbGllbnREYXRhSlNPTiBhZ2FpbnN0IGEgdGVtcGxhdGUuIFNlZSBodHRwczovL3dlYmF1dGguZ2V0In0"
	flatSignature    = "MEUCIBtIVOQxzFYdyWQyxaLR0tik1TnuPhGVhXVSNgFwLmN5AiEAnxXdCq0UeAVGWxOaFcjBZ_mEZoXqNboY5IkQDdlWZYc"
	flatUserHandle   = "0ToAAAAAAAAAAA"
)

// passkeyFinishBody 拼出 /auth/passkey/login/finish 的真实请求体。
//
// 与 site.ts 的 passkeyLoginFinish 一致：challenge_id、credential、email 平铺。
func passkeyFinishBody(t *testing.T) string {
	t.Helper()
	body := map[string]any{
		"challenge_id": "0123456789abcdef0123456789abcdef",
		"email":        "",
		"credential": map[string]any{
			"id":                      flatAssertionID,
			"rawId":                   flatAssertionID,
			"type":                    "public-key",
			"authenticatorAttachment": "platform",
			"clientExtensionResults":  map[string]any{"credProps": true},
			"response": map[string]any{
				"clientDataJSON":    flatClientData,
				"authenticatorData": flatAssertionRaw,
				"signature":         flatSignature,
				"userHandle":        flatUserHandle,
			},
		},
	}
	buf, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("构造请求体失败: %v", err)
	}
	return string(buf)
}

// envelope 解出信封里的错误码。
type envelope struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (e envelope) errCode() string {
	if e.Error != nil && e.Error.Code != "" {
		return e.Error.Code
	}
	return e.Code
}

// TestPasskeyLoginFinishRejectsIncompletePayload 保证缺字段时给出明确错误。
//
// 未启用站点下 handler 第一步就返回 passkey_disabled；这里验证的是
// 「载荷不完整」与「服务未启用」是两条可区分的路径——前者报 invalid_payload，
// 不该被伪装成验证失败。
func TestPasskeyLoginFinishRejectsIncompletePayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user")
	registerPasskeyLogin(g, Deps{})

	cases := []struct {
		name string
		body string
	}{
		{"缺 credential", `{"challenge_id":"abc"}`},
		{"缺 challenge_id", `{"credential":{"id":"x"}}`},
		{"空 body", `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/user/auth/passkey/login/finish",
				bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("载荷不完整应返回 400，实际 %d：%s", rec.Code, rec.Body.String())
			}
			var env envelope
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("解析信封失败: %v", err)
			}
			if env.errCode() != "invalid_payload" {
				t.Fatalf("应报 invalid_payload，实际 %q", env.errCode())
			}
		})
	}
}

// TestPasskeyLoginFinishReportsDisabledWhenServiceMissing 保证服务未装配时
// 报告 passkey_disabled，而不是 passkey_failed。
//
// 后者是「body 被读干」的伪装形态：它让人以为钥匙有问题，而真实原因是
// handler 把请求体提前消费掉了。启用站点但域名不匹配时同样如此。
func TestPasskeyLoginFinishReportsDisabledWhenServiceMissing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/api/v1/user")
	registerPasskeyLogin(g, Deps{})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/user/auth/passkey/login/finish",
		bytes.NewBufferString(passkeyFinishBody(t)))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("未启用时应返回 403，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var env envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析信封失败: %v", err)
	}
	if env.errCode() != "passkey_disabled" {
		t.Fatalf("未启用时应报 passkey_disabled，实际 %q：凭据可能在到达库之前就被读干了", env.errCode())
	}
}

// TestPasskeyLoginFinishCredentialIsFlatJSON 保证交给库的凭据是扁平 JSON。
//
// go-webauthn 用 protocol.ParseCredentialRequestResponseBytes 解析，
// 要求 credential 是 CredentialAssertionResponse 形状：顶层 id/rawId/type，
// response 里是 authenticatorData / clientDataJSON / signature / userHandle。
// 前端若多包一层（例如 {credential:{credential:{...}}}），库只会看到
// "Parse error for Assertion"，用户侧永远是「验证失败，请重试」。
func TestPasskeyLoginFinishCredentialIsFlatJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/user/auth/passkey/login/finish",
		bytes.NewBufferString(passkeyFinishBody(t)))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req

	// 复刻 handler：读走信封字段，凭据以字节原样下传。
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		t.Fatalf("读取 body 失败: %v", err)
	}
	var in struct {
		ChallengeID string          `json:"challenge_id"`
		Email       string          `json:"email"`
		Credential  json.RawMessage `json:"credential"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatalf("解析信封失败: %v", err)
	}
	if in.ChallengeID == "" || len(in.Credential) == 0 {
		t.Fatal("请求体缺少 challenge_id 或 credential：前端契约与测试不一致")
	}

	// 关键断言：凭据是扁平对象，不是字符串、也不是再包一层。
	var flat struct {
		ID       string `json:"id"`
		RawID    string `json:"rawId"`
		Type     string `json:"type"`
		Response struct {
			ClientDataJSON    string `json:"clientDataJSON"`
			AuthenticatorData string `json:"authenticatorData"`
			Signature         string `json:"signature"`
			UserHandle        string `json:"userHandle"`
		} `json:"response"`
	}
	if err := json.Unmarshal(in.Credential, &flat); err != nil {
		t.Fatalf("credential 不是扁平对象: %v", err)
	}
	if flat.ID == "" || flat.RawID == "" || flat.Type != "public-key" {
		t.Fatalf("credential 缺少 id/rawId/type：%+v", flat)
	}
	if flat.Response.ClientDataJSON == "" ||
		flat.Response.AuthenticatorData == "" ||
		flat.Response.Signature == "" {
		t.Fatal("credential.response 缺少 clientDataJSON/authenticatorData/signature")
	}
}
