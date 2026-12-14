package money

import (
	"errors"
	"math"
	"strconv"
	"testing"
)

// 用例逐条翻译自 tests/asset-ledger/AssetAmountTest.php。
func TestParseBalanceValid(t *testing.T) {
	cases := []struct {
		in      string
		minor   int64
		decimal string
	}{
		{"0", 0, "0.00"},
		{"12.3", 1230, "12.30"},
		{"12.34", 1234, "12.34"},
		{"999", 99900, "999.00"},
		{"0.01", 1, "0.01"},
	}
	for _, c := range cases {
		minor, err := ParseBalance(c.in)
		if err != nil {
			t.Fatalf("ParseBalance(%q) 意外失败: %v", c.in, err)
		}
		if minor != c.minor {
			t.Errorf("ParseBalance(%q) = %d, 期望 %d", c.in, minor, c.minor)
		}
		if got := FormatDecimal(minor); got != c.decimal {
			t.Errorf("FormatDecimal(%d) = %q, 期望 %q", minor, got, c.decimal)
		}
	}
}

func TestParseBalanceRejectsNonCanonical(t *testing.T) {
	invalid := []string{
		"-1.00", "1.001", "1e2", "01.00", ".50", "1.", "+1.00", "1,00", "",
	}
	for _, in := range invalid {
		if _, err := ParseBalance(in); err == nil {
			t.Errorf("ParseBalance(%q) 应被拒绝", in)
		}
	}
}

func TestParseBalanceRejectsOverflow(t *testing.T) {
	overflow := strconv.FormatInt(math.MaxInt64, 10) + ".99"
	if _, err := ParseBalance(overflow); !errors.Is(err, ErrDecimalOverflow) {
		t.Fatalf("期望 ErrDecimalOverflow，实际 %v", err)
	}
}

func TestPointsAreIntegerMinorUnits(t *testing.T) {
	p, err := ParsePoints("37")
	if err != nil || p != 37 {
		t.Fatalf("ParsePoints(37) = %d, %v", p, err)
	}
	if got, _ := FormatAsset(AssetPoints, 37); got != "37" {
		t.Errorf("FormatAsset(points, 37) = %q, 期望 37", got)
	}
	if _, err := ParsePoints("-1"); !errors.Is(err, ErrPointsNegative) {
		t.Errorf("负数积分应返回 ErrPointsNegative，实际 %v", err)
	}
}

func TestBalanceMinorHelpersDoNotUseFloats(t *testing.T) {
	minor, _ := ParseBalance("12.34")
	if minor != 1234 {
		t.Errorf("minor = %d, 期望 1234", minor)
	}
	if FormatDecimal(1234) != "12.34" {
		t.Errorf("FormatDecimal(1234) 错误")
	}
}

// 333 的 80% = 266.4 → 半入为 266；1 的 50% = 0.5 → 1；1 的 49% = 0.49 → 0。
func TestPercentHalfUp(t *testing.T) {
	cases := []struct {
		minor, percent, want int64
	}{
		{333, 80, 266},
		{1, 50, 1},
		{1, 49, 0},
		{100, 100, 100},
		{0, 80, 0},
	}
	for _, c := range cases {
		got, err := PercentHalfUp(c.minor, int(c.percent))
		if err != nil || got != c.want {
			t.Errorf("PercentHalfUp(%d,%d) = %d,%v 期望 %d", c.minor, c.percent, got, err, c.want)
		}
	}
	if _, err := PercentHalfUp(100, 101); !errors.Is(err, ErrPercentInvalid) {
		t.Errorf("percent>100 应报错，实际 %v", err)
	}
	// floor 与 half-up 的分歧点：199 的 50% → floor 99，half-up 100。
	if got, _ := PercentFloor(199, 50); got != 99 {
		t.Errorf("PercentFloor(199,50) = %d 期望 99", got)
	}
	if got, _ := PercentHalfUp(199, 50); got != 100 {
		t.Errorf("PercentHalfUp(199,50) = %d 期望 100", got)
	}
}

func TestFormatThousands(t *testing.T) {
	cases := map[int64]string{
		0:         "0.00",
		1234:      "12.34",
		56400000:  "564,000.00",
		123456789: "1,234,567.89",
	}
	for minor, want := range cases {
		if got := FormatThousands(minor); got != want {
			t.Errorf("FormatThousands(%d) = %q 期望 %q", minor, got, want)
		}
	}
}

func TestAddChecked(t *testing.T) {
	if _, err := AddChecked(math.MaxInt64, 1); !errors.Is(err, ErrDecimalOverflow) {
		t.Errorf("正向溢出应报错")
	}
	total, err := AddChecked(100, -100)
	if err != nil || total != 0 {
		t.Errorf("AddChecked(100,-100) = %d,%v", total, err)
	}
}
