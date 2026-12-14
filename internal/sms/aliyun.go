package sms

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// 阿里云短信（Dysmsapi 2017-05-25，RPC 风格）。
const (
	aliyunEndpoint = "https://dysmsapi.aliyuncs.com/"
	aliyunVersion  = "2017-05-25"
	aliyunRegion   = "cn-hangzhou"
)

// sendAliyun 发送一条模板短信。
//
// 账号验证码统一交给模板变量 code，后台「验证码模板」只需写成
// 「您的验证码是 ${code}」这类形式。
func (s *Service) sendAliyun(ctx context.Context, st Settings, phone, code string) error {
	params := map[string]string{
		"AccessKeyId":      st.AccessKey,
		"Action":           "SendSms",
		"Format":           "JSON",
		"PhoneNumbers":     phone,
		"RegionId":         aliyunRegion,
		"SignName":         st.SignName,
		"SignatureMethod":  "HMAC-SHA1",
		"SignatureNonce":   newNonce(),
		"SignatureVersion": "1.0",
		"TemplateCode":     st.TemplateCode,
		"TemplateParam":    fmt.Sprintf(`{"code":%q}`, code),
		"Timestamp":        time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		"Version":          aliyunVersion,
	}
	params["Signature"] = aliyunSignature(params, st.AccessSecret)

	form := url.Values{}
	for k, v := range params {
		form.Set(k, v)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, aliyunEndpoint,
		strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("sms: 构造阿里云请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("sms: 请求阿里云失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var out struct {
		Code      string `json:"Code"`
		Message   string `json:"Message"`
		RequestID string `json:"RequestId"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return fmt.Errorf("sms: 解析阿里云响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK || out.Code != "OK" {
		return fmt.Errorf("sms: 阿里云返回 %s %s (request_id=%s)", out.Code, out.Message, out.RequestID)
	}
	s.log.Info("短信已发送", "provider", ProviderAliyun, "phone", phone, "request_id", out.RequestID)
	return nil
}

// aliyunSignature 计算 RPC 签名。
//
// 抽成纯函数是为了单测：签名一旦算错，线上表现只是「短信发不出去」，
// 而错误信息来自服务商，很难定位到是编码还是排序的问题。
func aliyunSignature(params map[string]string, secret string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		if k == "Signature" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var canonical strings.Builder
	for i, k := range keys {
		if i > 0 {
			canonical.WriteByte('&')
		}
		canonical.WriteString(percentEncode(k))
		canonical.WriteByte('=')
		canonical.WriteString(percentEncode(params[k]))
	}

	// 阿里云要求：HTTPMethod & percentEncode("/") & percentEncode(canonicalQuery)
	stringToSign := "POST&" + percentEncode("/") + "&" + percentEncode(canonical.String())
	mac := hmac.New(sha1.New, []byte(secret+"&"))
	mac.Write([]byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// percentEncode 按阿里云 RFC 3986 口径编码。
//
// url.QueryEscape 把空格编成 +、把 ~ 编成 %7E，这两处与服务商不一致，
// 会让签名永远对不上。
func percentEncode(s string) string {
	e := url.QueryEscape(s)
	e = strings.ReplaceAll(e, "+", "%20")
	e = strings.ReplaceAll(e, "*", "%2A")
	e = strings.ReplaceAll(e, "%7E", "~")
	return e
}

// newNonce 生成签名随机串。
func newNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
