package auth

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestNewActionTokenShape(t *testing.T) {
	raw, hash := NewActionToken()
	if len(raw) != 32 {
		t.Fatalf("令牌长度应为 32（24 字节 base64url），得到 %d", len(raw))
	}
	// 24 字节编码后不含填充，且必须是 URL 安全字符：链接会直接拼进邮件正文。
	if strings.ContainsAny(raw, "+/=") {
		t.Fatalf("令牌含非 URL 安全字符: %q", raw)
	}
	if len(hash) != 64 {
		t.Fatalf("哈希应为 64 位十六进制，得到 %d", len(hash))
	}
	if HashToken(raw) != hash {
		t.Fatal("哈希必须可由明文复算")
	}
	if _, err := base64.RawURLEncoding.DecodeString(raw); err != nil {
		t.Fatalf("令牌必须是合法的 base64url: %v", err)
	}
}

func TestNewActionTokenUnique(t *testing.T) {
	seen := make(map[string]bool, 100)
	for i := 0; i < 100; i++ {
		raw, _ := NewActionToken()
		if seen[raw] {
			t.Fatalf("生成了重复令牌: %q", raw)
		}
		seen[raw] = true
	}
}
