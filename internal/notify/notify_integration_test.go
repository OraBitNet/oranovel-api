//go:build integration

package notify_test

import (
	"context"
	"sync"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/mailer"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

type recorder struct {
	mu   sync.Mutex
	sent []mailer.Message
}

func (*recorder) Configured(context.Context) bool { return true }
func (r *recorder) Send(_ context.Context, m mailer.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, m)
	return nil
}
func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sent)
}

// TestNotifyWritesInboxAndEmail 验证站内信与邮件同时投递，且邮件带站点前缀与绝对链接。
func TestNotifyWritesInboxAndEmail(t *testing.T) {
	db := testdb.Start(t)
	var uid int64
	if err := db.Raw(`INSERT INTO users (username, email, display_name, password_hash, status, created_at, updated_at)
		VALUES ('mailuser','mailuser@example.com','Mail User','x','active',now(),now()) RETURNING id`).
		Scan(&uid).Error; err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}
	rec := &recorder{}
	svc := notify.New(notify.Options{
		DB: db, Mail: rec, SiteName: "Jio", SiteURL: "https://example.com/",
		SettingsFn: func(context.Context) notify.Settings {
			return notify.Settings{InboxEnabled: true, EmailEnabled: true}
		},
	})
	if err := svc.Send(context.Background(), notify.SendInput{
		UserID: uid, Type: notify.TypeForumReply,
		Title: "主题有新回复", Body: "你的主题有回复", TargetURL: "/forum/t/1",
	}); err != nil {
		t.Fatalf("发送失败: %v", err)
	}

	var n int64
	_ = db.Raw("SELECT COUNT(*) FROM notifications WHERE user_id = ?", uid).Scan(&n).Error
	if n != 1 {
		t.Fatalf("站内信条数 = %d, want 1", n)
	}
	if rec.count() != 1 {
		t.Fatalf("邮件条数 = %d, want 1", rec.count())
	}
	msg := rec.sent[0]
	if msg.To[0] != "mailuser@example.com" {
		t.Fatalf("收件人 = %v", msg.To)
	}
	if msg.Subject != "【Jio】主题有新回复" {
		t.Fatalf("主题 = %q", msg.Subject)
	}
	if want := "https://example.com/forum/t/1"; !contains(msg.Body, want) {
		t.Fatalf("正文缺少绝对链接 %s: %q", want, msg.Body)
	}
}

// TestNotifyEmailDisabled 关闭邮件时只写站内信。
func TestNotifyEmailDisabled(t *testing.T) {
	db := testdb.Start(t)
	var uid int64
	_ = db.Raw(`INSERT INTO users (username, email, display_name, password_hash, status, created_at, updated_at)
		VALUES ('nomail','nomail@example.com','No Mail','x','active',now(),now()) RETURNING id`).Scan(&uid).Error
	rec := &recorder{}
	svc := notify.New(notify.Options{
		DB: db, Mail: rec,
		SettingsFn: func(context.Context) notify.Settings {
			return notify.Settings{InboxEnabled: true, EmailEnabled: false}
		},
	})
	if err := svc.Send(context.Background(), notify.SendInput{UserID: uid, Title: "t"}); err != nil {
		t.Fatalf("发送失败: %v", err)
	}
	if rec.count() != 0 {
		t.Fatal("邮件关闭时不应发送")
	}
	var n int64
	_ = db.Raw("SELECT COUNT(*) FROM notifications WHERE user_id = ?", uid).Scan(&n).Error
	if n != 1 {
		t.Fatalf("站内信条数 = %d, want 1", n)
	}
}

// TestNotifyInboxDisabled 关闭站内信时只发邮件。
func TestNotifyInboxDisabled(t *testing.T) {
	db := testdb.Start(t)
	var uid int64
	_ = db.Raw(`INSERT INTO users (username, email, display_name, password_hash, status, created_at, updated_at)
		VALUES ('onlymail','onlymail@example.com','Only Mail','x','active',now(),now()) RETURNING id`).Scan(&uid).Error
	rec := &recorder{}
	svc := notify.New(notify.Options{
		DB: db, Mail: rec,
		SettingsFn: func(context.Context) notify.Settings {
			return notify.Settings{InboxEnabled: false, EmailEnabled: true}
		},
	})
	if err := svc.Send(context.Background(), notify.SendInput{UserID: uid, Title: "t"}); err != nil {
		t.Fatalf("发送失败: %v", err)
	}
	if rec.count() != 1 {
		t.Fatal("应发送邮件")
	}
	var n int64
	_ = db.Raw("SELECT COUNT(*) FROM notifications WHERE user_id = ?", uid).Scan(&n).Error
	if n != 0 {
		t.Fatalf("站内信不应写入，got %d", n)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
