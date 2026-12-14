package payment

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWechatGatewayUnconfigured 参数不全时 Configured()=false，且 Create/VerifyCallback 拒绝。
func TestWechatGatewayUnconfigured(t *testing.T) {
	g := NewWechatGateway(WechatConfig{})
	if g.Configured() {
		t.Fatal("空配置不应视为已配置")
	}
	if g.ID() != "wechat" {
		t.Fatalf("ID = %s", g.ID())
	}
	if _, err := g.Create(context.Background(), CreateRequest{Order: &Order{AmountMinor: 100}}); err == nil {
		t.Fatal("未配置时下单应失败")
	}
	if _, err := g.VerifyCallback(context.Background(), nil, nil); err == nil {
		t.Fatal("未配置时回调应失败")
	}
	if err := g.CloseOrder(context.Background(), "x"); err == nil {
		t.Fatal("未配置时关单应失败")
	}
}

// TestWechatGatewayInvalidAPIv3Key APIv3 密钥长度错误时给出明确错误。
func TestWechatGatewayInvalidAPIv3Key(t *testing.T) {
	g := NewWechatGateway(WechatConfig{
		MchID: "1900000001", AppID: "wx123", SerialNo: "ABCDEF",
		APIv3Key: "short", PrivateKey: "-----BEGIN PRIVATE KEY-----\n-----END PRIVATE KEY-----",
	})
	if g.Configured() {
		t.Fatal("密钥长度错误时不应视为已配置")
	}
	if !strings.Contains(g.InitError(), "32") {
		t.Fatalf("错误信息应提示 32 位，实际: %s", g.InitError())
	}
}

// TestWechatGatewayInvalidPrivateKey 私钥无法解析时给出错误。
func TestWechatGatewayInvalidPrivateKey(t *testing.T) {
	g := NewWechatGateway(WechatConfig{
		MchID: "1900000001", AppID: "wx123", SerialNo: "ABCDEF",
		APIv3Key: strings.Repeat("k", 32), PrivateKey: "not a pem",
	})
	if g.Configured() {
		t.Fatal("私钥无效时不应视为已配置")
	}
	if !strings.Contains(g.InitError(), "私钥") {
		t.Fatalf("错误信息应提示私钥，实际: %s", g.InitError())
	}
}

// TestWechatAckResponses 成功/失败应答必须是微信可识别的 JSON。
func TestWechatAckResponses(t *testing.T) {
	g := NewWechatGateway(WechatConfig{})
	rec := httptest.NewRecorder()
	g.AckSuccess(rec)
	if rec.Code != 200 {
		t.Fatalf("success status = %d", rec.Code)
	}
	var ok struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ok); err != nil || ok.Code != "SUCCESS" {
		t.Fatalf("success body = %s", rec.Body.String())
	}

	rec2 := httptest.NewRecorder()
	g.AckFail(rec2, `bad "reason"\nwith newline`)
	if rec2.Code < 400 {
		t.Fatalf("fail status = %d，微信要求非 2xx", rec2.Code)
	}
	var fail struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &fail); err != nil {
		t.Fatalf("失败应答不是合法 JSON（引号/换行未转义）: %v, body=%s", err, rec2.Body.String())
	}
	if fail.Code != "FAIL" {
		t.Fatalf("fail code = %s", fail.Code)
	}
	if strings.ContainsAny(fail.Message, "\"\\\n\r") {
		t.Fatalf("message 未清洗: %q", fail.Message)
	}
}

// TestSanitizeJSONMsg 清洗会破坏 JSON 的字符。
func TestSanitizeJSONMsg(t *testing.T) {
	got := sanitizeJSONMsg("a\"b\\c\nd\re")
	if strings.ContainsAny(got, "\"\\\n\r") {
		t.Fatalf("未清洗干净: %q", got)
	}
	long := sanitizeJSONMsg(strings.Repeat("x", 500))
	if len(long) > 200 {
		t.Fatalf("长度未截断: %d", len(long))
	}
}

// TestWechatCallbackSemantics 回调字段解析语义（成功/失败、金额单位）。
func TestWechatCallbackSemantics(t *testing.T) {
	// 金额 12345 分应格式化为 123.45 元，供 CompleteFromCallback 的 sameMinor 比对。
	if got := formatMinor(12345); got != "123.45" {
		t.Fatalf("formatMinor(12345) = %s", got)
	}
	if got := formatMinor(100); got != "1.00" {
		t.Fatalf("formatMinor(100) = %s", got)
	}
	// 校验 sameMinor 能接受回调金额字符串。
	if !sameMinor("123.45", 12345) {
		t.Fatal("sameMinor 应接受 123.45 == 12345")
	}
	if sameMinor("123.46", 12345) {
		t.Fatal("sameMinor 不应接受不同金额")
	}
}

// TestWechatGatewayInitializesWithValidKey 用自签 RSA 私钥构造网关，
// 验证密钥解析与客户端初始化路径不 panic（证书下载会失败，但不应崩）。
func TestWechatGatewayInitializesWithValidKey(t *testing.T) {
	keyPEM := generateTestPrivateKeyPEM(t)
	g := NewWechatGateway(WechatConfig{
		MchID: "1900000001", AppID: "wx123", SerialNo: "ABCDEF0123456789",
		APIv3Key: strings.Repeat("k", 32), PrivateKey: keyPEM,
		NotifyURL: "https://example.com/api/v1/user/payment/wechat/notify",
	})
	// 初始化要么成功（证书后台下载失败不影响构造），要么给出明确错误；不能 panic。
	if g.Configured() && g.InitError() != "" {
		t.Fatalf("已配置却有初始化错误: %s", g.InitError())
	}
	if !g.Configured() && g.InitError() == "" {
		t.Fatal("未配置时应给出初始化错误")
	}
}

// TestWechatVerifyCallbackRejectsGarbage 回调体非法时应报错而不是静默通过。
func TestWechatVerifyCallbackRejectsGarbage(t *testing.T) {
	keyPEM := generateTestPrivateKeyPEM(t)
	g := NewWechatGateway(WechatConfig{
		MchID: "1900000001", AppID: "wx123", SerialNo: "ABCDEF0123456789",
		APIv3Key: strings.Repeat("k", 32), PrivateKey: keyPEM,
		NotifyURL: "https://example.com/notify",
	})
	if !g.Configured() {
		t.Skipf("网关未初始化: %s", g.InitError())
	}
	req := httptest.NewRequest("POST", "/notify", strings.NewReader(`{"id":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	if _, err := g.VerifyCallback(context.Background(), req, nil); err == nil {
		t.Fatal("无效回调不应通过验签")
	}
}

// TestWechatCreateRejectsZeroAmount 金额为 0 时下单应失败。
func TestWechatCreateRejectsZeroAmount(t *testing.T) {
	keyPEM := generateTestPrivateKeyPEM(t)
	g := NewWechatGateway(WechatConfig{
		MchID: "1900000001", AppID: "wx123", SerialNo: "ABCDEF0123456789",
		APIv3Key: strings.Repeat("k", 32), PrivateKey: keyPEM,
		NotifyURL: "https://example.com/notify",
	})
	if !g.Configured() {
		t.Skipf("网关未初始化: %s", g.InitError())
	}
	if _, err := g.Create(context.Background(), CreateRequest{Order: &Order{AmountMinor: 0}}); err == nil {
		t.Fatal("零金额下单应失败")
	}
}

// generateTestPrivateKeyPEM 生成测试用 RSA 私钥 PEM。
func generateTestPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成 RSA 私钥失败: %v", err)
	}
	// 微信下发的 apiclient_key.pem 是 PKCS#8 格式（PRIVATE KEY）。
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("编码 PKCS#8 私钥失败: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// TestWechatRefundRejectsInvalidInput 退款参数校验。
func TestWechatRefundRejectsInvalidInput(t *testing.T) {
	keyPEM := generateTestPrivateKeyPEM(t)
	g := NewWechatGateway(WechatConfig{
		MchID: "1900000001", AppID: "wx123", SerialNo: "ABCDEF0123456789",
		APIv3Key: strings.Repeat("k", 32), PrivateKey: keyPEM,
		NotifyURL: "https://example.com/notify",
	})
	if !g.Configured() {
		t.Skipf("网关未初始化: %s", g.InitError())
	}
	ctx := context.Background()
	if _, err := g.Refund(ctx, "O1", "R1", 0, 100, ""); err == nil {
		t.Fatal("零金额退款应失败")
	}
	if _, err := g.Refund(ctx, "O1", "R1", 200, 100, ""); err == nil {
		t.Fatal("退款金额超过订单金额应失败")
	}
	if _, err := g.Refund(ctx, "O1", "", 50, 100, ""); err == nil {
		t.Fatal("缺商户退款单号应失败")
	}
}

// TestWechatRefundNotifyRejectsGarbage 退款回调验签失败必须拒绝。
func TestWechatRefundNotifyRejectsGarbage(t *testing.T) {
	keyPEM := generateTestPrivateKeyPEM(t)
	g := NewWechatGateway(WechatConfig{
		MchID: "1900000001", AppID: "wx123", SerialNo: "ABCDEF0123456789",
		APIv3Key: strings.Repeat("k", 32), PrivateKey: keyPEM,
		NotifyURL: "https://example.com/notify",
	})
	if !g.Configured() {
		t.Skipf("网关未初始化: %s", g.InitError())
	}
	req := httptest.NewRequest("POST", "/refund-notify", strings.NewReader(`{"id":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	if _, _, err := g.VerifyRefundCallback(context.Background(), req); err == nil {
		t.Fatal("无效退款回调不应通过验签")
	}
}

// TestWechatRefundUnconfigured 未配置时退款相关方法应失败。
func TestWechatRefundUnconfigured(t *testing.T) {
	g := NewWechatGateway(WechatConfig{})
	ctx := context.Background()
	if _, err := g.Refund(ctx, "O1", "R1", 50, 100, ""); err == nil {
		t.Fatal("未配置时退款应失败")
	}
	if _, err := g.QueryRefund(ctx, "R1"); err == nil {
		t.Fatal("未配置时查询应失败")
	}
	if _, _, err := g.VerifyRefundCallback(ctx, httptest.NewRequest("POST", "/", nil)); err == nil {
		t.Fatal("未配置时退款回调应失败")
	}
}
