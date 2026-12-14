package api

import "git.orabit.net/orabit/oranovel-api/internal/money"

// settingInt 把设置值统一转成 int（兼容 int64 / int / float64）。
func settingInt(v any, fallback int) int {
	switch x := v.(type) {
	case int64:
		return int(x)
	case int:
		return x
	case float64:
		return int(x)
	case string:
		n := 0
		ok := len(x) > 0
		for _, r := range x {
			if r < '0' || r > '9' {
				ok = false
				break
			}
			n = n*10 + int(r-'0')
		}
		if ok {
			return n
		}
	}
	return fallback
}

func parseMoney(v string) (int64, error) { return money.ParseBalance(v) }
