package payment

import (
	"fmt"
	"strconv"
	"strings"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

func formatMinor(v int64) string { return money.FormatDecimal(v) }

// canTransition 返回订单状态机允许的迁移。
func canTransition(from, to string) bool {
	switch from {
	case StatusPending:
		return to == StatusPaid || to == StatusClosed
	case StatusPaid:
		return to == StatusRefunded
	}
	return false
}

// 支付方式与网关映射。
func gatewayForMethod(method string) string {
	switch method {
	case MethodAlipay:
		return "alipay"
	case MethodWechat:
		return "wechat"
	case MethodMock:
		return "mock"
	}
	return "" // balance / points 是同步扣款，无外部网关
}

// isSyncMethod 表示不经过外部网关、在服务端同步完成的支付方式。
func isSyncMethod(method string) bool {
	return method == MethodBalance || method == MethodPoints
}

// attemptNumber 生成外部单号：首次用订单号，重试追加 P{n}（总长 ≤32）。
func attemptNumber(orderNumber string, attempt int) string {
	n := money.AttemptSuffix(orderNumber, attempt)
	if len(n) > 32 {
		n = n[:32]
	}
	return n
}

// normalizeTxnID 去掉空白，方便比较。
func normalizeTxnID(v string) string { return strings.TrimSpace(v) }

// sameMinor 比较金额字符串解析后的最小单位是否一致。
func sameMinor(a string, b int64) bool {
	parsed, err := money.ParseBalance(strings.TrimSpace(a))
	if err != nil {
		return false
	}
	return parsed == b
}

// errMsg 统一错误文案。
func errMsg(format string, args ...any) string { return fmt.Sprintf(format, args...) }

// itoa 是该包内使用的整数格式化，避免引入 strconv 多次。
func itoa(n int) string { return strconv.Itoa(n) }

var _ = itoa
