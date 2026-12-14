package notify

import (
	"reflect"
	"testing"
)

func TestParseMentions(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"hello @alice and @bob", []string{"alice", "bob"}},
		{"@alice @alice", []string{"alice"}},
		{"email user@example.com should not match", nil},
		{"@a too short", nil},
		{"hi @Alice", []string{"alice"}},
		{"@user_1 @user-2", []string{"user-2", "user_1"}},
		{"", nil},
	}
	for _, c := range cases {
		got := ParseMentions(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("ParseMentions(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("hello", 3); got != "hel" {
		t.Fatalf("truncate = %q", got)
	}
	if got := truncate("hi", 10); got != "hi" {
		t.Fatalf("truncate keep = %q", got)
	}
	if got := truncate("中文标题", 2); got != "中文" {
		t.Fatalf("truncate runes = %q", got)
	}
}
