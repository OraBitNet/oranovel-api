package user

import (
	"fmt"
	"net/mail"
	"regexp"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

var (
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{3,60}$`)
	phonePattern    = regexp.MustCompile(`^1[3-9]\d{9}$`)
)

// ValidateUsername 约束：3–60 位字母数字下划线连字符。
func ValidateUsername(v string) error {
	v = strings.TrimSpace(v)
	if !usernamePattern.MatchString(v) {
		return httpx.BadRequest("invalid_username", "用户名需为 3-60 位字母、数字、下划线或连字符")
	}
	if strings.HasPrefix(v, "-") || strings.HasPrefix(v, "_") {
		return httpx.BadRequest("invalid_username", "用户名不能以下划线或连字符开头")
	}
	return nil
}

// ValidateEmail 使用 net/mail 解析并限制长度。
func ValidateEmail(v string) error {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 191 {
		return httpx.BadRequest("invalid_email", "邮箱格式无效")
	}
	addr, err := mail.ParseAddress(v)
	if err != nil || !strings.EqualFold(addr.Address, v) || !strings.Contains(v, ".") {
		return httpx.BadRequest("invalid_email", "邮箱格式无效")
	}
	return nil
}

// ValidatePassword 长度约束与旧版一致：6–128。
func ValidatePassword(pwd string) error {
	return ValidatePasswordRange(pwd, 6, 128)
}

// ValidatePasswordRange 按站点设置的长度区间校验密码。
//
// 设置页允许管理员把区间调成 8–64 之类；min/max 非法（<=0 或 max < min）时
// 回落到 6–128，宁可宽松也不要把注册彻底锁死。
func ValidatePasswordRange(pwd string, min, max int) error {
	if min <= 0 {
		min = 6
	}
	if max <= 0 || max < min {
		max = 128
	}
	n := len([]rune(pwd))
	if n < min {
		return httpx.BadRequest("weak_password", fmt.Sprintf("密码长度至少 %d 位", min))
	}
	if n > max {
		return httpx.BadRequest("weak_password", fmt.Sprintf("密码长度不能超过 %d 位", max))
	}
	return nil
}

// IsPhoneNumber 判断是否为中国大陆手机号。
func IsPhoneNumber(v string) bool { return phonePattern.MatchString(strings.TrimSpace(v)) }
