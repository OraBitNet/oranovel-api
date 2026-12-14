package sms

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestSettingsConfigured(t *testing.T) {
	cases := []struct {
		name string
		in   Settings
		want bool
	}{
		{"关闭", Settings{Provider: "none"}, false},
		{"空", Settings{}, false},
		{
			"阿里云齐全",
			Settings{Provider: "aliyun", SignName: "签名", TemplateCode: "SMS_1",
				AccessKey: "ak", AccessSecret: "sk"},
			true,
		},
		{
			"阿里云缺模板",
			Settings{Provider: "aliyun", SignName: "签名", AccessKey: "ak", AccessSecret: "sk"},
			false,
		},
		{
			"腾讯云缺 AppID",
			Settings{Provider: "tencent", SignName: "签名", TemplateCode: "1",
				AccessKey: "ak", AccessSecret: "sk"},
			false,
		},
		{
			"腾讯云齐全",
			Settings{Provider: "tencent", SignName: "签名", TemplateCode: "1", AppID: "1400",
				AccessKey: "ak", AccessSecret: "sk"},
			true,
		},
		{"未知服务商", Settings{Provider: "huawei", SignName: "签名", TemplateCode: "1",
			AccessKey: "ak", AccessSecret: "sk"}, false},
	}
	for _, c := range cases {
		if got := c.in.Configured(); got != c.want {
			t.Errorf("%s: Configured() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestServiceConfiguredDev(t *testing.T) {
	settings := func(context.Context) Settings {
		return Settings{Provider: "aliyun"} // 凭据不全
	}
	dev := New(slog.Default(), true, settings)
	if !dev.Configured(context.Background()) {
		t.Fatal("开发环境选了服务商就应报告可用，便于本地联调")
	}
	prod := New(slog.Default(), false, settings)
	if prod.Configured(context.Background()) {
		t.Fatal("生产环境凭据不全时不应报告可用")
	}
}

// 开发环境下配置不全只写日志，绝不发起网络请求。
func TestSendCodeDevFallsBackToLog(t *testing.T) {
	svc := New(slog.Default(), true, func(context.Context) Settings {
		return Settings{Provider: "aliyun"}
	})
	if err := svc.SendCode(context.Background(), "13800138000", "123456"); err != nil {
		t.Fatalf("开发环境应静默降级，得到 %v", err)
	}
}

func TestPercentEncode(t *testing.T) {
	cases := map[string]string{
		"a b":    "a%20b",
		"a*b":    "a%2Ab",
		"a~b":    "a~b",
		"a/b":    "a%2Fb",
		"a+b":    "a%2Bb",
		"code=1": "code%3D1",
	}
	for in, want := range cases {
		if got := percentEncode(in); got != want {
			t.Errorf("percentEncode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAliyunSignatureStable(t *testing.T) {
	params := map[string]string{
		"Action":        "SendSms",
		"PhoneNumbers":  "13800138000",
		"SignName":      "示例签名",
		"TemplateParam": `{"code":"123456"}`,
		"Timestamp":     "2026-12-05T00:00:00Z",
	}
	a := aliyunSignature(params, "secret")
	b := aliyunSignature(params, "secret")
	if a != b {
		t.Fatal("同一组参数必须得到同一个签名")
	}
	// 已存在的 Signature 不应参与计算，否则重算会自我叠加。
	params["Signature"] = "old"
	if got := aliyunSignature(params, "secret"); got != a {
		t.Fatal("Signature 字段不应参与签名计算")
	}
	if aliyunSignature(params, "other") == a {
		t.Fatal("换密钥后签名必须变化")
	}
	if a == "" {
		t.Fatal("签名不应为空")
	}
}

func TestTencentAuthorization(t *testing.T) {
	payload := []byte(`{"PhoneNumberSet":["+8613800138000"]}`)
	ts := time.Unix(1551113065, 0).UTC()
	header := tencentAuthorization("AKIDtest", "secretkey", payload, ts)
	if !strings.HasPrefix(header, "TC3-HMAC-SHA256 Credential=AKIDtest/2019-02-25/sms/tc3_request") {
		t.Fatalf("授权头前缀不符: %s", header)
	}
	if !strings.Contains(header, "SignedHeaders=content-type;host") {
		t.Fatalf("授权头缺少 SignedHeaders: %s", header)
	}
	const marker = "Signature="
	idx := strings.LastIndex(header, marker)
	if idx < 0 {
		t.Fatalf("授权头缺少签名: %s", header)
	}
	sig := header[idx+len(marker):]
	if len(sig) != 64 {
		t.Fatalf("TC3 签名应为 64 位十六进制，得到 %q", sig)
	}
	if again := tencentAuthorization("AKIDtest", "secretkey", payload, ts); again != header {
		t.Fatal("同一输入必须得到同一个授权头")
	}
	if other := tencentAuthorization("AKIDtest", "secretkey", payload, ts.Add(time.Second)); other == header {
		t.Fatal("时间戳变化后签名必须变化")
	}
}
