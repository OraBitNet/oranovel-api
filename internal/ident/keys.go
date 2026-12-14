// Package ident 提供身份与编号相关的纯函数：操作键规则、UUID 校验。
package ident

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
)

// ErrInvalidIdempotencyKey 表示请求头缺失或不是合法 UUID。
var ErrInvalidIdempotencyKey = errors.New("idempotency_key_invalid")

var (
	operationKeyPattern = regexp.MustCompile(`^[A-Za-z0-9:._-]+$`)
	nonTokenChars       = regexp.MustCompile(`[^a-z0-9._-]+`)
	uuidPattern         = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	dashRuns            = regexp.MustCompile(`-{2,}`)
)

// MaxOperationKeyLength 与旧版 VARCHAR(191) 对齐。
const MaxOperationKeyLength = 191

// Token 归一化单个片段：小写、非法字符折叠为 '-'、去首尾 '-'，空值变 "none"。
func Token(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	v = nonTokenChars.ReplaceAllString(v, "-")
	v = strings.Trim(v, "-")
	v = dashRuns.ReplaceAllString(v, "-")
	if v == "" {
		return "none"
	}
	return v
}

// Deterministic 生成稳定操作键：scope:part1:part2...
// 超过 191 字符时退化为 scope:sha256(完整键)，保证长度有界。
func Deterministic(scope string, parts ...string) string {
	tokens := make([]string, 0, len(parts)+1)
	tokens = append(tokens, Token(scope))
	for _, p := range parts {
		tokens = append(tokens, Token(p))
	}
	key := strings.Join(tokens, ":")
	if len(key) > MaxOperationKeyLength {
		sum := sha256.Sum256([]byte(key))
		key = Token(scope) + ":" + hex.EncodeToString(sum[:])
	}
	return key
}

// ClientKey 生成客户端幂等键：client-<scope>:<actor>:<小写 uuid>。
func ClientKey(scope string, actorID int64, requestID string) (string, error) {
	requestID = strings.TrimSpace(requestID)
	if !IsUUID(requestID) {
		return "", ErrInvalidIdempotencyKey
	}
	return Deterministic("client-"+scope, itoa(actorID), strings.ToLower(requestID)), nil
}

// IsUUID 基础 UUID 形态校验（与旧版 wp_is_uuid 同宽），不校验版本号。
func IsUUID(v string) bool { return uuidPattern.MatchString(strings.TrimSpace(v)) }

// ValidOperationKey 校验操作键形态：非空、≤191、仅 [A-Za-z0-9:._-]。
func ValidOperationKey(v string) bool {
	return v != "" && len(v) <= MaxOperationKeyLength && operationKeyPattern.MatchString(v)
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
