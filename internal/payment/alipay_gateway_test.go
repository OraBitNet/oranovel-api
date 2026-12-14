package payment

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestAlipayGatewayUnconfigured 参数不全时 Configured()=false，操作被拒绝。
func TestAlipayGatewayUnconfigured(t *testing.T) {
	g := NewAlipayGateway(AlipayConfig{})
	if g.Configured() {
		t.Fatal("空配置不应视为已配置")
	}
	if g.ID() != "alipay" {
		t.Fatalf("ID = %s", g.ID())
	}
	if _, err := g.Create(context.Background(), CreateRequest{Order: &Order{AmountMinor: 100}}); err == nil {
		t.Fatal("未配置时下单应失败")
	}
	if _, err := g.VerifyCallback(context.Background(), nil, nil); err == nil {
		t.Fatal("未配置时回调应失败")
	}
	if err := g.Refund(context.Background(), "x", "", 100, ""); err == nil {
		t.Fatal("未配置时退款应失败")
	}
	if err := g.CloseOrder(context.Background(), "x"); err == nil {
		t.Fatal("未配置时关单应失败")
	}
}

// TestAlipayGatewayInvalidPrivateKey 私钥格式错误时给出明确原因。
func TestAlipayGatewayInvalidPrivateKey(t *testing.T) {
	g := NewAlipayGateway(AlipayConfig{AppID: "2021000000000000", PrivateKey: "not-a-key"})
	if g.Configured() {
		t.Fatal("私钥无效时不应视为已配置")
	}
	if !strings.Contains(g.InitError(), "支付宝") {
		t.Fatalf("错误信息应说明初始化失败，实际: %s", g.InitError())
	}
}

// TestAlipayGatewayInitializes 合法密钥可完成构造（不发起网络请求）。
func TestAlipayGatewayInitializes(t *testing.T) {
	priv, pub := alipayTestKeyPair(t)
	g := NewAlipayGateway(AlipayConfig{
		AppID: "2021000000000000", PrivateKey: priv, PublicKey: pub,
		NotifyURL: "https://example.com/api/v1/user/payment/alipay/notify",
	})
	if !g.Configured() {
		t.Fatalf("合法密钥应可配置，错误: %s", g.InitError())
	}
	if g.InitError() != "" {
		t.Fatalf("已配置却报错: %s", g.InitError())
	}
}

// TestAlipayCreateRejectsInvalidInput 金额为 0 或缺回调地址时下单失败。
func TestAlipayCreateRejectsInvalidInput(t *testing.T) {
	priv, pub := alipayTestKeyPair(t)
	g := NewAlipayGateway(AlipayConfig{
		AppID: "2021000000000000", PrivateKey: priv, PublicKey: pub,
		NotifyURL: "https://example.com/notify",
	})
	if !g.Configured() {
		t.Skipf("网关未初始化: %s", g.InitError())
	}
	if _, err := g.Create(context.Background(), CreateRequest{Order: &Order{AmountMinor: 0}}); err == nil {
		t.Fatal("零金额下单应失败")
	}
	// 缺回调地址。
	g2 := NewAlipayGateway(AlipayConfig{
		AppID: "2021000000000000", PrivateKey: priv, PublicKey: pub,
	})
	if g2.Configured() {
		if _, err := g2.Create(context.Background(), CreateRequest{Order: &Order{AmountMinor: 100}}); err == nil {
			t.Fatal("缺回调地址下单应失败")
		}
	}
}

// TestAlipayCreateProducesGatewayURL 合法参数下生成指向支付宝网关的跳转地址。
func TestAlipayCreateProducesGatewayURL(t *testing.T) {
	priv, pub := alipayTestKeyPair(t)
	g := NewAlipayGateway(AlipayConfig{
		AppID: "2021000000000000", PrivateKey: priv, PublicKey: pub,
		NotifyURL: "https://example.com/notify",
	})
	if !g.Configured() {
		t.Skipf("网关未初始化: %s", g.InitError())
	}
	res, err := g.Create(context.Background(), CreateRequest{
		Order:      &Order{AmountMinor: 12345, OrderNumber: "TEST20260101000001"},
		OutTradeNo: "TEST20260101000001",
		Subject:    "测试订单",
	})
	if err != nil {
		t.Fatalf("下单失败: %v", err)
	}
	if res.Mode != "redirect" || res.PaymentURL == "" {
		t.Fatalf("返回结果异常: %+v", res)
	}
	if !strings.Contains(res.PaymentURL, "openapi.alipay.com") {
		t.Fatalf("跳转地址不是支付宝网关: %s", res.PaymentURL)
	}
	// 金额应以元为单位（12345 分 → 123.45）。
	u, err := url.Parse(res.PaymentURL)
	if err != nil {
		t.Fatalf("解析地址失败: %v", err)
	}
	if got := u.Query().Get("biz_content"); !strings.Contains(got, `"total_amount":"123.45"`) {
		t.Fatalf("金额格式错误，biz_content=%s", got)
	}
}

// TestAlipayCallbackRequiresPublicKey 未配置公钥时无法验签回调。
func TestAlipayCallbackRequiresPublicKey(t *testing.T) {
	priv, _ := alipayTestKeyPair(t)
	g := NewAlipayGateway(AlipayConfig{
		AppID: "2021000000000000", PrivateKey: priv,
		NotifyURL: "https://example.com/notify",
	})
	if !g.Configured() {
		t.Skipf("网关未初始化: %s", g.InitError())
	}
	req := httptest.NewRequest("POST", "/notify", strings.NewReader("out_trade_no=x&trade_status=TRADE_SUCCESS"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if _, err := g.VerifyCallback(context.Background(), req, nil); err == nil {
		t.Fatal("缺公钥时应拒绝验签")
	}
}

// TestAlipayCallbackRejectsBadSignature 有公钥但签名伪造时应拒绝。
func TestAlipayCallbackRejectsBadSignature(t *testing.T) {
	priv, pub := alipayTestKeyPair(t)
	g := NewAlipayGateway(AlipayConfig{
		AppID: "2021000000000000", PrivateKey: priv, PublicKey: pub,
		NotifyURL: "https://example.com/notify",
	})
	if !g.Configured() {
		t.Skipf("网关未初始化: %s", g.InitError())
	}
	form := "app_id=2021000000000000&out_trade_no=x&total_amount=1.00&trade_status=TRADE_SUCCESS&sign=forged&sign_type=RSA2"
	req := httptest.NewRequest("POST", "/notify", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if _, err := g.VerifyCallback(context.Background(), req, nil); err == nil {
		t.Fatal("伪造签名不应通过验签")
	}
}

// TestAlipayAckResponses 支付宝要求纯文本 success / 非 success。
func TestAlipayAckResponses(t *testing.T) {
	g := NewAlipayGateway(AlipayConfig{})
	rec := httptest.NewRecorder()
	g.AckSuccess(rec)
	if strings.TrimSpace(rec.Body.String()) != "success" {
		t.Fatalf("成功应答 = %q，支付宝要求 success", rec.Body.String())
	}
	rec2 := httptest.NewRecorder()
	g.AckFail(rec2, "bad\nreason")
	if strings.TrimSpace(rec2.Body.String()) == "success" {
		t.Fatal("失败应答不能是 success")
	}
	if strings.ContainsAny(rec2.Body.String(), "\r\n") {
		t.Fatalf("失败应答含换行: %q", rec2.Body.String())
	}
}

// TestNormalizePEM 还原字面 \n 并去空白。
func TestNormalizePEM(t *testing.T) {
	got := normalizePEM("  a\\nb  ")
	if got != "a\nb" {
		t.Fatalf("normalizePEM = %q", got)
	}
}

// alipayTestKeyPair 生成测试用 PKCS#8 私钥与 PKIX 公钥。
func alipayTestKeyPair(t *testing.T) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成 RSA 私钥失败: %v", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("编码私钥失败: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("编码公钥失败: %v", err)
	}
	priv := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	pub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	return priv, pub
}
