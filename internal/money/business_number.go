package money

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// 编号规则（对应旧版 Finance\BusinessNumber）：
// 订单号、资金流水号、提现单号共用 {YmdHis}{8 位随机数}，定长 22 字符纯数字。
// 纯数字避免大小写/字形歧义，22 位拼上重试后缀（P999）仍在网关 32 字符限制内。
const (
	suffixDigits = 8
	suffixMax    = 99999999
	numberLayout = "20060102150405"
)

// AllocateNumber 在指定时区生成 22 位业务编号。rnd 超出范围会被夹取到 [0, 99999999]。
func AllocateNumber(now time.Time, loc *time.Location, rnd int64) string {
	if loc != nil {
		now = now.In(loc)
	}
	if rnd < 0 {
		rnd = 0
	}
	if rnd > suffixMax {
		rnd = suffixMax
	}
	return now.Format(numberLayout) + fmt.Sprintf("%0*d", suffixDigits, rnd)
}

// NewNumber 生成随机后缀的业务编号，供调用方在唯一冲突时重试。
func NewNumber(now time.Time, loc *time.Location) string {
	n, err := rand.Int(rand.Reader, big.NewInt(suffixMax+1))
	if err != nil {
		// crypto/rand 失败极罕见；退化到纳秒尾数仍保持定长纯数字。
		return AllocateNumber(now, loc, now.UnixNano()%int64(suffixMax+1))
	}
	return AllocateNumber(now, loc, n.Int64())
}

// AttemptSuffix 返回带重试后缀的外部单号（P1..P999），总长不超过 32。
// 旧版只有外部网关重试才加后缀，订单自身编号永远不带。
func AttemptSuffix(orderNumber string, attempt int) string {
	if attempt <= 0 {
		return orderNumber
	}
	return orderNumber + "P" + fmt.Sprintf("%d", attempt)
}

// NumberLength 返回当前规则下的编号长度，供测试与校验使用。
func NumberLength() int { return len("20060102150405") + suffixDigits }

// IsValidCallerOrderNumber 只接受分配器能产出的形态：20 位（旧规则）或 22 位纯数字。
// 调用方自带订单号不合规时由服务层丢弃并回落分配器，而不是写进库。
func IsValidCallerOrderNumber(s string) bool {
	if len(s) != 20 && len(s) != 22 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// IsDigits 报告字符串是否全为 ASCII 数字。
func IsDigits(s string) bool {
	if s == "" {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}
