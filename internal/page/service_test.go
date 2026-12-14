package page

import (
	"strings"
	"testing"
	"time"
)

func TestValidateContent(t *testing.T) {
	cases := []struct {
		name  string
		slug  string
		kind  string
		title string
		body  string
		ok    bool
	}{
		{"正常", "2026-autumn-contest", KindAnnouncement, "秋季征文", "正文", true},
		{"slug 含大写", "Autumn", KindPage, "标题", "正文", false},
		{"slug 含下划线", "autumn_contest", KindPage, "标题", "正文", false},
		{"slug 空", "", KindPage, "标题", "正文", false},
		{"kind 非法", "a", "article", "标题", "正文", false},
		{"标题空", "a", KindPage, "", "正文", false},
		{"正文超限", "a", KindPage, "标题", strings.Repeat("x", MaxBodyBytes+1), false},
	}
	for _, c := range cases {
		err := validateContent(c.slug, c.kind, c.title, c.body)
		if c.ok && err != nil {
			t.Fatalf("%s：期望通过，实际 %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Fatalf("%s：期望拒绝，实际通过", c.name)
		}
	}
}

func TestSameContent(t *testing.T) {
	now := time.Now().UTC()
	p := &ContentPage{Title: "t", Body: "b", Version: "1.0", EffectiveAt: &now}
	r := &ContentPageRevision{Title: "t", Body: "b", Version: "1.0", EffectiveAt: &now}
	if !sameContent(p, r) {
		t.Fatal("字段完全一致时应视为无改动")
	}
	r.Body = "b2"
	if sameContent(p, r) {
		t.Fatal("正文不同时必须判定为有未发布改动")
	}
	// effective_at 的 nil 与零值不能混为一谈。
	r.Body = "b"
	r.EffectiveAt = nil
	if sameContent(p, r) {
		t.Fatal("effective_at 一边为空时必须判定为有改动")
	}
}
