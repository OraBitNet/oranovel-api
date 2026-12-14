package setting

import (
	"fmt"
	"strconv"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// ValidateField 按字段类型清洗并校验一个输入值。
func ValidateField(f schema.Field, raw any) (any, error) {
	switch f.Type {
	case "switch":
		return toBool(raw), nil
	case "number", "spinner":
		n, err := toInt(raw)
		if err != nil {
			return nil, fieldErr(f.Key, "必须是整数")
		}
		if f.Min != nil && n < *f.Min {
			return nil, fieldErr(f.Key, fmt.Sprintf("不能小于 %d", *f.Min))
		}
		if f.Max != nil && n > *f.Max {
			return nil, fieldErr(f.Key, fmt.Sprintf("不能大于 %d", *f.Max))
		}
		return n, nil
	case "money":
		s, ok := toStr(raw)
		if !ok {
			return nil, fieldErr(f.Key, "金额格式无效")
		}
		minor, err := money.ParseBalance(strings.TrimSpace(s))
		if err != nil {
			return nil, fieldErr(f.Key, "金额格式无效（最多两位小数）")
		}
		if f.Min != nil && minor < *f.Min {
			return nil, fieldErr(f.Key, "金额过小")
		}
		if f.Max != nil && minor > *f.Max {
			return nil, fieldErr(f.Key, "金额过大")
		}
		return money.FormatDecimal(minor), nil
	case "select", "radio":
		s, ok := toStr(raw)
		if !ok {
			return nil, fieldErr(f.Key, "选项无效")
		}
		if len(f.Options) > 0 {
			for _, opt := range f.Options {
				if fmt.Sprint(opt.Value) == s {
					return s, nil
				}
			}
			return nil, fieldErr(f.Key, "不在可选范围内")
		}
		return s, nil
	case "textarea", "input", "code", "html", "content", "email", "url", "password":
		s, ok := toStr(raw)
		if !ok {
			return nil, fieldErr(f.Key, "必须是字符串")
		}
		return strings.TrimSpace(s), nil
	case "alert", "display":
		return nil, nil
	case "list":
		entries, ok := raw.([]any)
		if !ok {
			if raw == nil {
				return []any{}, nil
			}
			return nil, fieldErr(f.Key, "必须是列表")
		}
		out := make([]any, 0, len(entries))
		for index, entry := range entries {
			item, ok := entry.(map[string]any)
			if !ok {
				return nil, fieldErr(f.Key, fmt.Sprintf("第 %d 项格式无效", index+1))
			}
			cleaned := make(map[string]any, len(f.Fields))
			for _, sub := range f.Fields {
				val, err := ValidateField(sub, item[sub.Key])
				if err != nil {
					return nil, fieldErr(f.Key, fmt.Sprintf("第 %d 项：%s", index+1, err.Error()))
				}
				cleaned[sub.Key] = val
			}
			out = append(out, cleaned)
		}
		return out, nil
	default:
		// 未知类型：原样保存字符串（兼容前端 future 字段）。
		if s, ok := toStr(raw); ok {
			return s, nil
		}
		return raw, nil
	}
}

func fieldErr(key, msg string) *httpx.APIError {
	return httpx.Unprocessable("设置项 "+key+" "+msg, map[string]any{"field": key})
}

func toBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "1" || strings.EqualFold(x, "true") || x == "on"
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	}
	return false
}

func toInt(v any) (int64, error) {
	switch x := v.(type) {
	case int:
		return int64(x), nil
	case int64:
		return x, nil
	case float64:
		return int64(x), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(x), 10, 64)
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("not an int")
}

func toStr(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case int:
		return strconv.Itoa(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case bool:
		if x {
			return "1", true
		}
		return "", true
	case nil:
		return "", true
	}
	return "", false
}
