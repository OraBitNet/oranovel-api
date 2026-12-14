package config

import "testing"

// Cookie 的 Domain 必须覆盖前端站点所在域，否则浏览器会静默丢弃
// Set-Cookie，表现为「登录成功但刷新就掉线」。
func TestCookieDomainMustMatchFrontend(t *testing.T) {
	cases := []struct {
		name     string
		domain   string
		frontURL string
		wantErr  bool
	}{
		{"父域覆盖子域", ".example.com", "https://example.com", false},
		{"父域覆盖 api 子域", ".example.com", "https://www.example.com", false},
		{"完全相同", "example.com", "https://example.com", false},
		{"不相关域", ".other.com", "https://example.com", true},
		{"本地开发不设 Domain", "", "http://localhost:3000", false},
		{"设了 Domain 却没配站点地址", ".example.com", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{
				Env:         "dev",
				FrontendURL: c.frontURL,
				Cookie:      CookieConfig{Domain: c.domain, SameSite: "lax"},
			}
			err := validateCookieDomain(cfg)
			if (err != nil) != c.wantErr {
				t.Fatalf("validateCookieDomain() err = %v, wantErr %v", err, c.wantErr)
			}
		})
	}
}
