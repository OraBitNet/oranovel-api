// Package mailer 实现 SMTP 发信。
//
// 配置来自设置表 global/email（与后台「全局&功能 → Email邮件」一一对应）。
// 未启用 SMTP 时邮件只写日志不发送（开发环境友好，也让站内信流程无需依赖外部服务）。
//
// 与 notify 的关系：notify 负责「写站内信」，mailer 负责「把同一封通知发到邮箱」。
// 二者由 notify.Service 组合，业务模块只调用 notify.Send。
package mailer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/wneessen/go-mail"
)

// Settings 是 SMTP 配置。
type Settings struct {
	Enabled    bool
	Host       string
	Port       int
	Username   string
	Password   string
	From       string
	FromName   string
	Encryption string // ssl | starttls | none
}

// Configured 判断配置是否足以发信。
func (s Settings) Configured() bool {
	return s.Enabled && strings.TrimSpace(s.Host) != "" && strings.TrimSpace(s.From) != ""
}

// Message 一封邮件。
type Message struct {
	To      []string
	Subject string
	Body    string
	HTML    bool
}

// Service 发信服务。配置为只读快照，由装配层从 settings 读取后注入。
type Service struct {
	log      *slog.Logger
	settings func(ctx context.Context) Settings
}

// New 构造发信服务。settings 在每次发送时调用，保证后台改配置后立即生效。
func New(log *slog.Logger, settings func(ctx context.Context) Settings) *Service {
	if log == nil {
		log = slog.Default()
	}
	if settings == nil {
		settings = func(context.Context) Settings { return Settings{} }
	}
	return &Service{log: log, settings: settings}
}

// Configured 报告当前是否可发信。
func (s *Service) Configured(ctx context.Context) bool {
	return s != nil && s.settings != nil && s.settings(ctx).Configured()
}

// Send 发送一封邮件。未启用或未配置时只记日志，返回 nil（不阻断业务）。
func (s *Service) Send(ctx context.Context, msg Message) error {
	if s == nil {
		return nil
	}
	st := s.settings(ctx)
	if !st.Configured() {
		s.log.Info("邮件未启用，跳过发送", "to", strings.Join(msg.To, ","), "subject", msg.Subject)
		return nil
	}
	recipients := sanitizeRecipients(msg.To)
	if len(recipients) == 0 {
		return errors.New("mailer: 没有有效的收件人")
	}

	opts := []mail.Option{
		mail.WithPort(st.Port),
		mail.WithTimeout(15 * time.Second),
	}
	if st.Username != "" {
		opts = append(opts, mail.WithSMTPAuth(mail.SMTPAuthPlain),
			mail.WithUsername(st.Username), mail.WithPassword(st.Password))
	}
	switch strings.ToLower(st.Encryption) {
	case "", "ssl", "tls":
		opts = append(opts, mail.WithSSLPort(false))
	case "starttls":
		opts = append(opts, mail.WithTLSPolicy(mail.TLSMandatory))
	case "none":
		opts = append(opts, mail.WithTLSPolicy(mail.NoTLS))
	}

	client, err := mail.NewClient(st.Host, opts...)
	if err != nil {
		return fmt.Errorf("mailer: 创建客户端失败: %w", err)
	}

	m := mail.NewMsg()
	if err := m.FromFormat(st.FromName, st.From); err != nil {
		return fmt.Errorf("mailer: 发信地址无效: %w", err)
	}
	if err := m.To(recipients...); err != nil {
		return fmt.Errorf("mailer: 收件地址无效: %w", err)
	}
	m.Subject(msg.Subject)
	if msg.HTML {
		m.SetBodyString(mail.TypeTextHTML, msg.Body)
	} else {
		m.SetBodyString(mail.TypeTextPlain, msg.Body)
	}

	if err := client.DialAndSendWithContext(ctx, m); err != nil {
		s.log.Warn("邮件发送失败", "to", strings.Join(recipients, ","), "subject", msg.Subject, "err", err)
		return fmt.Errorf("mailer: 发送失败: %w", err)
	}
	s.log.Info("邮件已发送", "to", strings.Join(recipients, ","), "subject", msg.Subject)
	return nil
}

func sanitizeRecipients(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, addr := range in {
		addr = strings.TrimSpace(addr)
		if addr == "" || !strings.Contains(addr, "@") || seen[addr] {
			continue
		}
		seen[addr] = true
		out = append(out, addr)
	}
	return out
}
