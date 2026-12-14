package mailer

import (
	"context"
	"testing"
)

func TestSettingsConfigured(t *testing.T) {
	cases := []struct {
		name string
		s    Settings
		want bool
	}{
		{"disabled", Settings{Enabled: false, Host: "smtp.x.com", From: "a@b.c"}, false},
		{"no-host", Settings{Enabled: true, Host: "", From: "a@b.c"}, false},
		{"no-from", Settings{Enabled: true, Host: "smtp.x.com", From: ""}, false},
		{"ok", Settings{Enabled: true, Host: "smtp.x.com", From: "a@b.c"}, true},
	}
	for _, c := range cases {
		if got := c.s.Configured(); got != c.want {
			t.Fatalf("%s: Configured() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSendSkipsWhenNotConfigured(t *testing.T) {
	svc := New(nil, func(context.Context) Settings { return Settings{} })
	if svc.Configured(context.Background()) {
		t.Fatal("should not be configured")
	}
	// 未配置时只记日志，不报错（开发环境友好）。
	if err := svc.Send(context.Background(), Message{To: []string{"a@b.c"}, Subject: "x"}); err != nil {
		t.Fatalf("unconfigured send should be nil, got %v", err)
	}
}

func TestSanitizeRecipients(t *testing.T) {
	got := sanitizeRecipients([]string{" a@b.c ", "a@b.c", "", "not-an-email", "x@y.z"})
	if len(got) != 2 || got[0] != "a@b.c" || got[1] != "x@y.z" {
		t.Fatalf("sanitizeRecipients = %v", got)
	}
}

func TestNilService(t *testing.T) {
	var svc *Service
	if svc.Configured(context.Background()) {
		t.Fatal("nil service should not be configured")
	}
	if err := svc.Send(context.Background(), Message{}); err != nil {
		t.Fatalf("nil service send should be nil, got %v", err)
	}
}
