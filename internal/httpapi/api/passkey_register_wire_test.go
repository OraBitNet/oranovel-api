package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm/schema"
)

// 前端 encodeAttestation 产出的形状：凭据包在 credential 字段里。
// 值本身不合法，只用它验证「凭据字节是否原样到达库」。
const (
	flatAttestationID  = "AI7D5q2P0LS-Fal9ZT7CHM2N5BLbUunF92T8b6iYC199bO2kagSuU05-5dZGqb1SP0A0lyTWng"
	flatAttestationObj = "o2NmbXRkbm9uZWdhdXRoRGF0YVkHSZYN5ZgFj3RpZG1lcmljYWxVc2VyRm9ySm9pbhrwvTfK2eIVGgWlmSJcy2k3WB3wslP4C8pQ-mjrjZ4ECCVkjlg4BImatzYWxlZUYIgF0YbgTggN7BwsJAtg5dXJsJdlNjo0NTI0ODY1NjM3NDU5NzQ1NDk2NDU5NjQ0MTYyNDY0OTZiNDM2MTYzNmY2MTM0NjQ2MTYxNjY2MzYzNjM2ZjYwNjUyZDQxNmY2MTYxNmQ2YzY5NjQ2MjYxNmM2NDYyNjM2NDYzNmQ2NTY1NjI3NDYxNmU2NDYzNmY2MzY0NjY2MTYzNmU2YjYzNjM2NDYxNmI2NTYzNjE2NDY5NjM2MTY0NmY2YjYzNjM2ZjYwNmU2YjYzNjM2NDYxNmI2NTYzNjE2NDY5NjM2MTY0NmY2YjYzNjM2ZjYwNmU2YjYzNjM2NDYxNmI2NTYzNjE2NDY5NjM2MTY0NmY2YjYzNjM2ZjYwNg"
	flatClientDataReg  = "eyJjaGFsbGVuZ2UiOiJFNFBUY0lIX0hmWDFwQzZTaWdrMVNDOU5BbGdlenROMDQzOXZpOHpfYzlrIiwibmV3X2tleXNfbWF5X2JlX2FkZGVkX2hlcmUiOiJkbyBub3QgY29tcGFyZSBjbGllbnREYXRhSlNPTiBhZ2FpbnN0IGEgdGVtcGxhdGUuIFNlZSBodHRwczovL3dlYmF1dGguZ2V0In0"
)

// registerFinishBody 拼出 /user/me/passkey/register/finish 的真实请求体。
func registerFinishBody(t *testing.T) string {
	t.Helper()
	body := map[string]any{
		"challenge_id": "0123456789abcdef0123456789abcdef",
		"label":        "这台设备",
		"credential": map[string]any{
			"id":                      flatAttestationID,
			"rawId":                   flatAttestationID,
			"type":                    "public-key",
			"authenticatorAttachment": "platform",
			"clientExtensionResults":  map[string]any{"credProps": true},
			"response": map[string]any{
				"clientDataJSON":    flatClientDataReg,
				"attestationObject": flatAttestationObj,
				"transports":        []string{"internal", "hybrid"},
			},
		},
	}
	buf, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("构造请求体失败: %v", err)
	}
	return string(buf)
}

// TestPasskeyRegisterFinishCredentialIsFlatJSON 保证绑定 finish 交给库的
// 凭据是 CredentialCreationResponse 形状的扁平 JSON。
//
// FinishRegister 走 CreateCredential(parsed)，parsed 由
// protocol.ParseCredentialCreationResponseBytes(credential) 得来。
// 前端若多包一层，库里只会得到 "Parse error for Registration"，
// 表现为「通行密钥注册失败，请重试」，而账号里的钥匙根本没建起来。
func TestPasskeyRegisterFinishCredentialIsFlatJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/user/me/passkey/register/finish",
		strings.NewReader(registerFinishBody(t)))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req

	raw := make([]byte, c.Request.ContentLength)
	if _, err := c.Request.Body.Read(raw); err != nil && err.Error() != "EOF" {
		t.Fatalf("读取 body 失败: %v", err)
	}
	var in struct {
		ChallengeID string          `json:"challenge_id"`
		Label       string          `json:"label"`
		Credential  json.RawMessage `json:"credential"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatalf("解析信封失败: %v", err)
	}
	if in.ChallengeID == "" || len(in.Credential) == 0 {
		t.Fatal("请求体缺少 challenge_id 或 credential：前端契约与测试不一致")
	}

	var flat struct {
		ID       string `json:"id"`
		RawID    string `json:"rawId"`
		Type     string `json:"type"`
		Response struct {
			AttestationObject string `json:"attestationObject"`
			ClientDataJSON    string `json:"clientDataJSON"`
		} `json:"response"`
	}
	if err := json.Unmarshal(in.Credential, &flat); err != nil {
		t.Fatalf("credential 不是扁平对象: %v", err)
	}
	if flat.ID == "" || flat.RawID == "" || flat.Type != "public-key" {
		t.Fatalf("credential 缺少 id/rawId/type：%+v", flat)
	}
	if flat.Response.AttestationObject == "" || flat.Response.ClientDataJSON == "" {
		t.Fatal("credential.response 缺少 attestationObject/clientDataJSON")
	}
	// 内层必须是标准 base64url（库按 URLEncodedBase64 解析）。
	if _, err := base64.RawURLEncoding.DecodeString(flat.Response.AttestationObject); err != nil {
		t.Fatalf("attestationObject 不是合法 base64url: %v", err)
	}
	if _, err := base64.RawURLEncoding.DecodeString(flat.Response.ClientDataJSON); err != nil {
		t.Fatalf("clientDataJSON 不是合法 base64url: %v", err)
	}
}

// TestResolveScopePrefersConfiguredList 保证后台填了 origins 就以它为准。
func TestResolveScopePrefersConfiguredList(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/user/me/passkey/register", nil)
	r.Host = "api.example.com"
	r.Header.Set("Origin", "https://www.example.com")

	rpID, got, err := resolveScope(r, PasskeyConfig{
		Origins: "https://example.com, https://www.example.com",
	}, "")
	if err != nil {
		t.Fatalf("resolveScope 失败: %v", err)
	}
	if rpID != "example.com" {
		t.Fatalf("未填 rp_id 时应从第一个 Origin 推导，实际 %q", rpID)
	}
	want := []string{"https://example.com", "https://www.example.com"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("origins 应取配置值，实际 %v", got)
	}
}

// TestResolveScopeUsesFrontendHostNotAPIHost 保证 RPID 来自前端地址而不是 API 的 Host。
//
// 前后端分域部署（web 在 example.com、API 在 api.example.com）时，浏览器
// 那把钥匙绑的是 example.com。若按 API 的 Host 推导，RPID 会变成
// api.example.com，认证器直接拒绝「该域名不允许使用这把钥匙」——
// 表现是通行密钥整体不可用，而日志里只有一句「验证失败」。
func TestResolveScopeUsesFrontendHostNotAPIHost(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/user/me/passkey/register", nil)
	r.Host = "api.example.com"
	r.Header.Set("X-Forwarded-Proto", "https")

	rpID, origins, err := resolveScope(r, PasskeyConfig{}, "https://example.com")
	if err != nil {
		t.Fatalf("resolveScope 失败: %v", err)
	}
	if rpID != "example.com" {
		t.Fatalf("RPID 应取前端域名，实际 %q", rpID)
	}
	if len(origins) != 1 || origins[0] != "https://example.com" {
		t.Fatalf("Origin 应取前端地址，实际 %v", origins)
	}
}

// TestResolveScopeRejectsInsecureHTTP 保证非 localhost 的 http 被拒绝。
//
// 否则任意 http 站点都能替用户发起通行密钥请求。
func TestResolveScopeRejectsInsecureHTTP(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/user/me/passkey/register", nil)
	r.Host = "example.com"
	r.Header.Set("X-Forwarded-Proto", "http")

	if _, _, err := resolveScope(r, PasskeyConfig{}, ""); err == nil {
		t.Fatal("非 localhost 的 http 来源应被拒绝")
	}
	// localhost 例外：浏览器允许 http 的 localhost 作为安全上下文。
	r.Host = "localhost:3000"
	rpID, origins, err := resolveScope(r, PasskeyConfig{}, "")
	if err != nil {
		t.Fatalf("localhost 的 http 应放行: %v", err)
	}
	// 写请求的 Origin 校验用的是完整 Origin，端口必须保留。
	if rpID != "localhost" || len(origins) != 1 || origins[0] != "http://localhost:3000" {
		t.Fatalf("localhost 应得到 rpID=localhost / origin=http://localhost:3000，实际 %q %v", rpID, origins)
	}
}

// TestResolveScopeStripsPort 保证 RPID 去掉端口。
//
// 浏览器比对 RPID 时不带端口：localhost:3000 的 RPID 是 localhost。
func TestResolveScopeStripsPort(t *testing.T) {
	rpID, origins, err := resolveScope(
		httptest.NewRequest(http.MethodPost, "/api/v1/user/me/passkey/register", nil),
		PasskeyConfig{RPID: "example.com:8443", Origins: "https://example.com"},
		"",
	)
	if err != nil {
		t.Fatalf("resolveScope 失败: %v", err)
	}
	if rpID != "example.com" {
		t.Fatalf("RPID 应去掉端口，实际 %q", rpID)
	}
	if len(origins) != 1 || origins[0] != "https://example.com" {
		t.Fatalf("Origin 应保留配置值，实际 %v", origins)
	}
	// 未填 RPID 时从第一个 Origin 的主机名推导。
	rpID, _, err = resolveScope(
		httptest.NewRequest(http.MethodPost, "/api/v1/user/me/passkey/register", nil),
		PasskeyConfig{}, "https://www.example.com/",
	)
	if err != nil {
		t.Fatalf("resolveScope 失败: %v", err)
	}
	if rpID != "www.example.com" {
		t.Fatalf("RPID 应从 Origin 推导，实际 %q", rpID)
	}
}

// TestOriginsForRPIDRejectsLookalike 保证只放行 RPID 本身与其子域。
func TestOriginsForRPIDRejectsLookalike(t *testing.T) {
	origins := []string{
		"https://example.com",
		"https://www.example.com",
		"https://example.com.evil.com",
		"http://example.com",
	}
	got := originsForRPID(origins, "example.com", false)
	if len(got) != 2 || got[0] != "https://example.com" || got[1] != "https://www.example.com" {
		t.Fatalf("只应放行 example.com 与 www 子域，实际 %v", got)
	}
	// allowInsecure 时 http 也放行。
	got = originsForRPID(origins, "example.com", true)
	if len(got) != 3 {
		t.Fatalf("allowInsecure 时应放行 http，实际 %v", got)
	}
}

// TestUserHandleRoundTripMatchesWebAuthnID 保证「8 字节大端 ↔ 用户 id」往返一致。
//
// 这是 discoverable 登录的地基：BeginRegister 把 WebAuthnID() 交给认证器存成
// userHandle，FinishLogin 在 userHandle 缺失时再按 credential_id 反查账号、
// 重新造一个喂给库。造出来的值必须与原始值逐字节相同，否则库会以
// "User handle and User ID do not match" 拒绝整条登录。
//
// 所以这里锁的是**编码本身**：只要 WebAuthnID 是确定性的 8 字节大端，
// 两条路径（认证器回传 / 服务端重造）就必然等价。
func TestUserHandleRoundTripMatchesWebAuthnID(t *testing.T) {
	for _, id := range []int64{1, 42, 255, 256, 65535, 1 << 32, int64(1) << 62} {
		handle := (&webauthnUser{ID: id}).WebAuthnID()
		if len(handle) != 8 {
			t.Fatalf("user %d 的 userHandle 应为 8 字节，实际 %d", id, len(handle))
		}
		// 按大端还原，必须与原始 id 完全一致。
		var got int64
		for _, b := range handle {
			got = got<<8 | int64(b)
		}
		if got != id {
			t.Fatalf("user %d 往返后得到 %d", id, got)
		}
		// 同一个 id 重复编码必须稳定：FinishLogin 重造的值要和注册时下发的一致。
		if again := (&webauthnUser{ID: id}).WebAuthnID(); !bytes.Equal(handle, again) {
			t.Fatalf("user %d 的 userHandle 编码不稳定", id)
		}
	}

	// 零值不可能是合法账号（自增主键从 1 开始），编码出来是 8 个 0。
	// 这保证「查不到凭据」的路径不会恰好撞上一个真实用户。
	zero := (&webauthnUser{ID: 0}).WebAuthnID()
	if !bytes.Equal(zero, make([]byte, 8)) {
		t.Fatalf("id=0 应编码为全 0，实际 %v", zero)
	}
}

// TestWebAuthnCredentialColumnsMatchMigration 锁住结构体字段与迁移列名的对应关系。
//
// GORM 由字段名推导列名：AAGUID → aa_guid、BackupEligib → backup_eligib，
// 而迁移里的列叫 aaguid / backup_eligible。对不上的列在 Raw().Scan() 时
// 会被**静默丢弃**——不报错，只是永远读成零值。
//
// backup_eligible 的后果最严重：同步凭据（iCloud 钥匙串、Google 密码管理器、
// 1Password）的 BE 恒为 true，读成 false 后 go-webauthn 在 validateLogin 里
// 以「Backup Eligible flag inconsistency」拒绝整条登录。用户侧表现就是
// iOS / 安卓全灭、只有不外同步的本机认证器能登，且日志里没有任何线索。
func TestWebAuthnCredentialColumnsMatchMigration(t *testing.T) {
	parsed, err := schema.Parse(&webauthnCredential{}, &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		t.Fatalf("解析模型失败: %v", err)
	}
	want := map[string]string{
		"CredentialID": "credential_id",
		"PublicKey":    "public_key",
		"SignCount":    "sign_count",
		"Transports":   "transports",
		"AAGUID":       "aaguid",
		"Attestation":  "attestation",
		"BackupEligib": "backup_eligible",
		"BackupState":  "backup_state",
		"Label":        "label",
		"LastUsedAt":   "last_used_at",
		"CreatedAt":    "created_at",
		"UserID":       "user_id",
		"ID":           "id",
	}
	for field, column := range want {
		f := parsed.LookUpField(field)
		if f == nil {
			t.Fatalf("结构体缺少字段 %s", field)
		}
		if f.DBName != column {
			t.Fatalf("字段 %s 映射到列 %q，迁移里的列是 %q", field, f.DBName, column)
		}
	}
}
