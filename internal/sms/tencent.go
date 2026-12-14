package sms

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 腾讯云短信（sms.tencentcloudapi.com，API 2021-01-11，TC3 签名）。
const (
	tencentEndpoint = "https://sms.tencentcloudapi.com/"
	tencentHost     = "sms.tencentcloudapi.com"
	tencentService  = "sms"
	tencentAction   = "SendSms"
	tencentVersion  = "2021-01-11"
	tencentRegion   = "ap-guangzhou"
)

// sendTencent 发送一条模板短信。模板参数只有一个验证码，与阿里云口径一致。
func (s *Service) sendTencent(ctx context.Context, st Settings, phone, code string) error {
	region := strings.TrimSpace(st.Region)
	if region == "" {
		region = tencentRegion
	}
	payload := map[string]any{
		"PhoneNumberSet":   []string{"+86" + phone},
		"SmsSdkAppId":      st.AppID,
		"SignName":         st.SignName,
		"TemplateId":       st.TemplateCode,
		"TemplateParamSet": []string{code},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("sms: 构造腾讯云请求体失败: %w", err)
	}

	now := time.Now().UTC()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tencentEndpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("sms: 构造腾讯云请求失败: %w", err)
	}
	req.Header.Set("Authorization", tencentAuthorization(st.AccessKey, st.AccessSecret, body, now))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Host", tencentHost)
	req.Header.Set("X-TC-Action", tencentAction)
	req.Header.Set("X-TC-Timestamp", strconv.FormatInt(now.Unix(), 10))
	req.Header.Set("X-TC-Version", tencentVersion)
	req.Header.Set("X-TC-Region", region)

	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("sms: 请求腾讯云失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var out struct {
		Response struct {
			Error *struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error"`
			RequestID     string `json:"RequestId"`
			SendStatusSet []struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"SendStatusSet"`
		} `json:"Response"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("sms: 解析腾讯云响应失败: %w", err)
	}
	if out.Response.Error != nil {
		return fmt.Errorf("sms: 腾讯云返回 %s %s (request_id=%s)",
			out.Response.Error.Code, out.Response.Error.Message, out.Response.RequestID)
	}
	// 单个号码的发送结果在 SendStatusSet 里，HTTP 200 也可能带失败状态。
	for _, item := range out.Response.SendStatusSet {
		if item.Code != "" && item.Code != "Ok" {
			return fmt.Errorf("sms: 腾讯云发送失败 %s %s (request_id=%s)",
				item.Code, item.Message, out.Response.RequestID)
		}
	}
	s.log.Info("短信已发送", "provider", ProviderTencent, "phone", phone, "request_id", out.Response.RequestID)
	return nil
}

// tencentAuthorization 计算 TC3-HMAC-SHA256 授权头。
//
// 抽成纯函数是为了单测：签名与时间戳必须严格对应，错一个字节服务商只会
// 回一句 AuthFailure，看不出是哪一步算错了。
func tencentAuthorization(key, secret string, payload []byte, ts time.Time) string {
	date := ts.Format("2006-01-02")
	payloadHash := sha256Hex(payload)

	// 参与签名的头只有 content-type 与 host，且必须按字典序排列。
	canonicalHeaders := "content-type:application/json; charset=utf-8\nhost:" + tencentHost + "\n"
	canonicalRequest := strings.Join([]string{
		http.MethodPost,
		"/",
		"",
		canonicalHeaders,
		"content-type;host",
		payloadHash,
	}, "\n")

	scope := date + "/" + tencentService + "/tc3_request"
	stringToSign := strings.Join([]string{
		"TC3-HMAC-SHA256",
		strconv.FormatInt(ts.Unix(), 10),
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	secretDate := hmacSHA256([]byte("TC3"+secret), date)
	secretService := hmacSHA256(secretDate, tencentService)
	secretSigning := hmacSHA256(secretService, "tc3_request")
	signature := hex.EncodeToString(hmacSHA256(secretSigning, stringToSign))

	return "TC3-HMAC-SHA256 Credential=" + key + "/" + scope +
		", SignedHeaders=content-type;host, Signature=" + signature
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, msg string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(msg))
	return mac.Sum(nil)
}
