package auth

import (
	"testing"
	"time"
)

func TestHashAndVerifyPassword(t *testing.T) {
	p := Argon2Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	hash, err := HashPassword("correct horse battery staple", p)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("correct horse battery staple", hash) {
		t.Fatal("正确密码应通过")
	}
	if VerifyPassword("wrong", hash) {
		t.Fatal("错误密码不应通过")
	}
	if VerifyPassword("correct horse battery staple", "garbage") {
		t.Fatal("非法哈希串应返回 false 而不是 panic")
	}
}

func TestHashIsSalted(t *testing.T) {
	p := Argon2Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	a, _ := HashPassword("same", p)
	b, _ := HashPassword("same", p)
	if a == b {
		t.Fatal("相同密码两次哈希必须不同（随机盐）")
	}
}

func TestJWTIssueAndParse(t *testing.T) {
	m, err := NewTokenManager("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	tok, exp, err := m.IssueAccess(Claims{UserID: 7, Username: "admin", Roles: []string{"admin"}, Permissions: []string{"orders.view"}})
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(exp) <= 0 || time.Until(exp) > AccessTTL+time.Minute {
		t.Errorf("过期时间不合理: %v", exp)
	}
	claims, err := m.ParseAccess(tok)
	if err != nil {
		t.Fatal(err)
	}
	if claims.UserID != 7 || claims.Username != "admin" || len(claims.Permissions) != 1 {
		t.Errorf("claims 不符: %#v", claims)
	}
}

func TestJWTRejectsWrongSecret(t *testing.T) {
	a, _ := NewTokenManager("0123456789abcdef0123456789abcdef")
	b, _ := NewTokenManager("fedcba9876543210fedcba9876543210")
	tok, _, _ := a.IssueAccess(Claims{UserID: 1})
	if _, err := b.ParseAccess(tok); err == nil {
		t.Fatal("换密钥后校验必须失败")
	}
}

func TestRefreshTokenShape(t *testing.T) {
	raw, hash := NewRefreshToken()
	if len(raw) != 64 || len(hash) != 64 || raw == hash {
		t.Fatalf("刷新令牌形态错误 raw=%d hash=%d", len(raw), len(hash))
	}
	if HashToken(raw) != hash {
		t.Fatal("哈希不一致")
	}
}
