package money

import (
	"strings"
	"testing"
	"time"
)

// 用例翻译自 tests/asset-ledger/BusinessNumberTest.php。
func shanghai(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skipf("缺少时区数据: %v", err)
	}
	return loc
}

func TestAllocateUsesSiteTimeAndEightDigitSuffix(t *testing.T) {
	loc := shanghai(t)
	now := time.Date(2026, 8, 25, 13, 14, 15, 0, loc)
	if got := AllocateNumber(now, loc, 7); got != "2026082513141500000007" {
		t.Errorf("got %q", got)
	}
	if got := AllocateNumber(now, loc, 99999999); got != "2026082513141599999999" {
		t.Errorf("got %q", got)
	}
	if got := AllocateNumber(now, loc, 0); got != "2026082513141500000000" {
		t.Errorf("got %q", got)
	}
}

func TestAllocateIsDigitsAndWithinGatewayLimit(t *testing.T) {
	loc := shanghai(t)
	now := time.Date(2026, 8, 25, 13, 14, 15, 0, loc)
	num := AllocateNumber(now, loc, 0)
	if len(num) != 22 {
		t.Errorf("长度 = %d 期望 22", len(num))
	}
	if !IsDigits(num) {
		t.Errorf("编号必须全为数字: %q", num)
	}
	if len(AttemptSuffix(num, 999)) > 32 {
		t.Errorf("加 P999 后超过 32 字符")
	}
	if NumberLength() != 22 {
		t.Errorf("NumberLength = %d", NumberLength())
	}
}

func TestAllocateClampsSuffix(t *testing.T) {
	loc := shanghai(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, loc)
	if got := AllocateNumber(now, loc, 100000000); got != "2026010100000099999999" {
		t.Errorf("got %q", got)
	}
	if got := AllocateNumber(now, loc, -5); got != "2026010100000000000000" {
		t.Errorf("got %q", got)
	}
}

func TestNewNumberIsStableShape(t *testing.T) {
	loc := shanghai(t)
	for i := 0; i < 20; i++ {
		n := NewNumber(time.Now(), loc)
		if len(n) != 22 || !IsDigits(n) {
			t.Fatalf("非法编号 %q", n)
		}
	}
}

func TestCallerOrderNumberValidation(t *testing.T) {
	valid := []string{strings.Repeat("1", 20), strings.Repeat("2", 22)}
	for _, v := range valid {
		if !IsValidCallerOrderNumber(v) {
			t.Errorf("%q 应被接受", v)
		}
	}
	invalid := []string{"", "abc", strings.Repeat("1", 21), "2026082513141500000a"}
	for _, v := range invalid {
		if IsValidCallerOrderNumber(v) {
			t.Errorf("%q 应被拒绝", v)
		}
	}
}
