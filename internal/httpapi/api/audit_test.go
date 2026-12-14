package api

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateString(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"under limit", "abc", 10, "abc"},
		{"exact limit", "abcdef", 6, "abcdef"},
		{"over ascii", "abcdefgh", 5, "abcde"},
		{"zero max", "abc", 0, ""},
		{"negative max", "abc", -1, ""},
		// 中文 3 字节：截断点落在 rune 中间时必须回退到完整字符边界。
		{"cjk boundary", "中文日志", 4, "中"},
		{"cjk exact", "中文", 6, "中文"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateString(tc.in, tc.max)
			if got != tc.want {
				t.Fatalf("truncateString(%q,%d)=%q want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("截断结果不是合法 UTF-8: %q", got)
			}
		})
	}
}

func TestTruncateStringKeepsValidUTF8ForAllPrefixes(t *testing.T) {
	in := "系统运维中心日志与审计"
	for max := 0; max <= len(in); max++ {
		got := truncateString(in, max)
		if !utf8.ValidString(got) {
			t.Fatalf("max=%d 产生非法 UTF-8: %q", max, got)
		}
		if len(got) > max {
			t.Fatalf("max=%d 结果超长: %q", max, got)
		}
		if !strings.HasPrefix(in, got) {
			t.Fatalf("max=%d 结果不是原串前缀: %q", max, got)
		}
	}
}
