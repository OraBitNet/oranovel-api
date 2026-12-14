package auth

import (
	"crypto/rand"
	"encoding/base64"
)

// 动作令牌的用途。
const (
	PurposePasswordReset = "password_reset"
	PurposeEmailVerify   = "email_verify"
)

// NewActionToken 生成一次性动作令牌的明文与哈希。
//
// 24 字节（192 位）随机、base64url 无填充，库里只存 sha256。明文只在邮件里
// 出现一次，不落库、不回传前端。
//
// 为什么不是 32 字节：邮件正文按 quoted-printable 每 76 列插入软换行，
// 太长的 URL 会被切断，部分客户端复制出来就少一截。32 字节编码后是 43 个
// 字符，加上域名与路径会稳稳超过 76；24 字节是 32 个字符，整条链接能放进
// 一行。192 位熵对「1 小时有效 + 一次性 + 限流」的场景绰绰有余。
func NewActionToken() (raw, hash string) {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	raw = base64.RawURLEncoding.EncodeToString(b)
	return raw, HashToken(raw)
}
