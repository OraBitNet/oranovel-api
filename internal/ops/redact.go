package ops

import (
	"strings"
)

// secretKeyHints 是命中即脱敏的键名片段（小写比较）。
//
// 这里刻意采用「宁可多脱敏」的策略：后台详情/导出属于只读辅助能力，
// 漏看一个字段的排查价值远低于泄露一个凭据的风险。
var secretKeyHints = []string{
	"password", "passwd", "secret", "token", "api_key", "apikey", "apisecret",
	"private_key", "privatekey", "authorization", "cookie", "dsn", "credential",
	"accesskey", "secretkey", "signature", "sessionid", "session_id",
}

// mask 是脱敏后的占位值。与 setting 包的 secretMask 保持一致。
const mask = "***"

// Redact 深拷贝并脱敏任意嵌套结构（map / slice）。
//
// 返回新对象，不修改入参；无法识别的类型原样返回。键名大小写不敏感。
func Redact(v any) any {
	return redactValue(v, 0)
}

// RedactMap 是 Redact 针对 map[string]any 的便捷入口。
func RedactMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if isSecretKey(k) {
			out[k] = mask
			continue
		}
		out[k] = redactValue(v, 1)
	}
	return out
}

// maxRedactDepth 防止畸形结构导致无限递归。
const maxRedactDepth = 12

func redactValue(v any, depth int) any {
	if depth > maxRedactDepth {
		return v
	}
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, sub := range val {
			if isSecretKey(k) {
				out[k] = mask
				continue
			}
			out[k] = redactValue(sub, depth+1)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, sub := range val {
			out[i] = redactValue(sub, depth+1)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(val))
		for i, sub := range val {
			out[i] = redactValue(sub, depth+1).(map[string]any)
		}
		return out
	default:
		return v
	}
}

func isSecretKey(k string) bool {
	lk := strings.ToLower(k)
	for _, hint := range secretKeyHints {
		if strings.Contains(lk, hint) {
			return true
		}
	}
	return false
}
