package search

import (
	"context"
	"testing"
)

func TestSettingsConfigured(t *testing.T) {
	if (Settings{Enabled: true, Host: ""}).Configured() {
		t.Fatal("empty host should not be configured")
	}
	if (Settings{Enabled: false, Host: "http://x:7700"}).Configured() {
		t.Fatal("disabled should not be configured")
	}
	if !(Settings{Enabled: true, Host: "http://x:7700"}).Configured() {
		t.Fatal("valid settings should be configured")
	}
}

func TestUnconfiguredServiceDegrades(t *testing.T) {
	svc := New(nil, func(context.Context) Settings { return Settings{} })
	ctx := context.Background()
	if svc.Available(ctx) {
		t.Fatal("unconfigured service should not be available")
	}
	if err := svc.EnsureIndexes(ctx); err != nil {
		t.Fatalf("EnsureIndexes should be no-op, got %v", err)
	}
	if err := svc.Upsert(ctx, IndexForumTopics, Document{"id": "1"}); err != nil {
		t.Fatalf("Upsert should be no-op, got %v", err)
	}
	if err := svc.Delete(ctx, IndexForumTopics, "1"); err != nil {
		t.Fatalf("Delete should be no-op, got %v", err)
	}
	res, err := svc.Query(ctx, IndexForumTopics, "kw", "", nil, 0, 10)
	if err != nil || res.Available {
		t.Fatalf("Query should return Available=false, got %+v err=%v", res, err)
	}
}

func TestPlainText(t *testing.T) {
	cases := map[string]string{
		"<p>hello <b>world</b></p>": "hello world",
		"a<br/>b":                   "a b",
		"  spaces   collapse  ":     "spaces collapse",
		"<div></div>":               "",
		"中文 <em>加粗</em> 文本":         "中文 加粗 文本",
	}
	for in, want := range cases {
		if got := PlainText(in); got != want {
			t.Fatalf("PlainText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestToInt64(t *testing.T) {
	cases := []struct {
		in   any
		want int64
		ok   bool
	}{
		{int64(5), 5, true},
		{float64(7), 7, true},
		{"9", 9, true},
		{"abc", 0, false},
	}
	for _, c := range cases {
		got, ok := toInt64(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Fatalf("toInt64(%v) = (%d,%v), want (%d,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}
