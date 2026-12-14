package notify

import (
	"context"
	"errors"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/mailer"
)

// fakeMailer 记录发送调用。
type fakeMailer struct {
	configured bool
	sent       []mailer.Message
	err        error
}

func (f *fakeMailer) Configured(context.Context) bool { return f.configured }
func (f *fakeMailer) Send(_ context.Context, m mailer.Message) error {
	f.sent = append(f.sent, m)
	return f.err
}

func TestSendEmailWhenEnabled(t *testing.T) {
	fm := &fakeMailer{configured: true}
	// 无数据库时 sendEmail 安全跳过（不 panic）。
	svc := &Service{
		mail: fm, siteName: "Jio", siteURL: "https://example.com",
		settingsFn: func(context.Context) Settings { return Settings{EmailEnabled: true} },
	}
	svc.sendEmail(context.Background(), SendInput{
		UserID: 1, Title: "测试", Body: "正文", TargetURL: "/forum",
	}, Settings{EmailEnabled: true})
	if len(fm.sent) != 0 {
		t.Fatal("无数据库时不应发送")
	}
}

func TestSendEmailSkipsWhenDisabled(t *testing.T) {
	fm := &fakeMailer{configured: true}
	svc := &Service{mail: fm, settingsFn: func(context.Context) Settings { return Settings{} }}
	svc.sendEmail(context.Background(), SendInput{UserID: 1, Title: "t"}, Settings{EmailEnabled: false})
	if len(fm.sent) != 0 {
		t.Fatal("email 关闭时不应发送")
	}
}

func TestSendTestEmail(t *testing.T) {
	fm := &fakeMailer{configured: true}
	svc := &Service{mail: fm, siteName: "Jio"}
	if err := svc.SendTestEmail(context.Background(), "a@b.c"); err != nil {
		t.Fatalf("测试邮件失败: %v", err)
	}
	if len(fm.sent) != 1 || fm.sent[0].To[0] != "a@b.c" {
		t.Fatalf("sent = %+v", fm.sent)
	}

	off := &fakeMailer{configured: false}
	if err := (&Service{mail: off}).SendTestEmail(context.Background(), "a@b.c"); err == nil {
		t.Fatal("未配置时应报错")
	}
	if err := (&Service{}).SendTestEmail(context.Background(), "a@b.c"); err == nil {
		t.Fatal("无邮件服务时应报错")
	}
}

func TestMailConfigured(t *testing.T) {
	if (&Service{}).MailConfigured(context.Background()) {
		t.Fatal("nil mailer should be false")
	}
	fm := &fakeMailer{configured: true}
	if !(&Service{mail: fm}).MailConfigured(context.Background()) {
		t.Fatal("configured mailer should be true")
	}
}

func TestSendTestEmailPropagatesError(t *testing.T) {
	fm := &fakeMailer{configured: true, err: errors.New("smtp boom")}
	if err := (&Service{mail: fm}).SendTestEmail(context.Background(), "a@b.c"); err == nil {
		t.Fatal("expected error")
	}
}
