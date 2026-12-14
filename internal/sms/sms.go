// Package sms 发送短信验证码。
//
// 配置来自后台「用户与互动 → 短信接口」（设置表 users/sms），与其他可插拔
// 驱动一样按请求现读：管理员改完服务商、签名或模板后立即生效，不需要重启。
//
// 与 mailer 的分工一致：本包只负责「把验证码发出去」，验证码的生成、冷却、
// 校验与限流都在 httpapi/public 里。未配置服务商时开发环境把验证码写日志，
// 生产环境回错误，由调用方决定是否降级（options 里不会出现入口）。
package sms

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// 已实现的服务商。与 settings 里的下拉选项一一对应。
const (
	ProviderAliyun  = "aliyun"
	ProviderTencent = "tencent"
)

// Settings 是一次发送所需的短信配置快照。
type Settings struct {
	Provider     string
	SignName     string
	TemplateCode string
	// AppID 是腾讯云的 SmsSdkAppId；阿里云不需要。
	AppID string
	// Region 是腾讯云地域；阿里云固定 cn-hangzhou。
	Region       string
	AccessKey    string
	AccessSecret string
}

func (s Settings) provider() string {
	return strings.ToLower(strings.TrimSpace(s.Provider))
}

// Configured 报告生产口径下是否足以发短信：服务商、签名、模板与凭据齐全。
func (s Settings) Configured() bool {
	switch s.provider() {
	case ProviderAliyun:
		return s.SignName != "" && s.TemplateCode != "" && s.AccessKey != "" && s.AccessSecret != ""
	case ProviderTencent:
		return s.SignName != "" && s.TemplateCode != "" && s.AppID != "" &&
			s.AccessKey != "" && s.AccessSecret != ""
	}
	return false
}

// Service 短信发送服务。配置为只读快照，每次发送时重新读取。
type Service struct {
	log      *slog.Logger
	dev      bool
	settings func(context.Context) Settings
	client   *http.Client
}

// New 构造短信服务。dev 为 true 时，未配置完整凭据也把验证码写日志，
// 让本地联调不必真的接入服务商。
func New(log *slog.Logger, dev bool, settings func(context.Context) Settings) *Service {
	if log == nil {
		log = slog.Default()
	}
	if settings == nil {
		settings = func(context.Context) Settings { return Settings{} }
	}
	return &Service{
		log: log, dev: dev, settings: settings,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

// Configured 报告当前是否可以发短信。
//
// 生产环境要求凭据齐全；开发环境只要选了服务商就算可用，实际发送时若配置
// 不全则退化为写日志，否则本地永远看不到验证码入口。
func (s *Service) Configured(ctx context.Context) bool {
	if s == nil || s.settings == nil {
		return false
	}
	st := s.settings(ctx)
	if s.dev {
		p := st.provider()
		return p != "" && p != "none"
	}
	return st.Configured()
}

// SendCode 发送一条验证码短信。
func (s *Service) SendCode(ctx context.Context, phone, code string) error {
	if s == nil {
		return errors.New("sms: 服务未装配")
	}
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return errors.New("sms: 手机号为空")
	}
	st := s.settings(ctx)
	if !st.Configured() {
		if s.dev {
			s.log.Info("开发模式：短信未配置完整，验证码只写日志", "phone", phone, "code", code)
			return nil
		}
		return errors.New("sms: 短信服务未配置")
	}
	switch st.provider() {
	case ProviderAliyun:
		return s.sendAliyun(ctx, st, phone, code)
	case ProviderTencent:
		return s.sendTencent(ctx, st, phone, code)
	default:
		return errors.New("sms: 未知的短信服务商")
	}
}
