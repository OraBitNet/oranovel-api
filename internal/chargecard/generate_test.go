package chargecard

import (
	"strings"
	"testing"
	"time"
)

// TestValidateGenerate 覆盖批量生成的入参校验规则。
func TestValidateGenerate(t *testing.T) {
	cases := []struct {
		name    string
		in      GenerateInput
		wantErr bool
	}{
		{"合法 coins", GenerateInput{Type: TypeCoins, Count: 1, AmountMinor: 100}, false},
		{"合法 points", GenerateInput{Type: TypePoints, Count: 500, Points: 10}, false},
		{"合法 vip", GenerateInput{Type: TypeVIP, Count: 2, VIPLevel: 2, VIPDays: 365}, false},
		{"数量为 0", GenerateInput{Type: TypeCoins, Count: 0, AmountMinor: 100}, true},
		{"数量超上限", GenerateInput{Type: TypeCoins, Count: 501, AmountMinor: 100}, true},
		{"类型非法", GenerateInput{Type: "balance", Count: 1, AmountMinor: 100}, true},
		{"coins 面额非正", GenerateInput{Type: TypeCoins, Count: 1, AmountMinor: 0}, true},
		{"points 积分非正", GenerateInput{Type: TypePoints, Count: 1, Points: 0}, true},
		{"vip 档位非法", GenerateInput{Type: TypeVIP, Count: 1, VIPLevel: 3, VIPDays: 30}, true},
		{"vip 天数为 0", GenerateInput{Type: TypeVIP, Count: 1, VIPLevel: 1, VIPDays: 0}, true},
		{"vip 天数超上限", GenerateInput{Type: TypeVIP, Count: 1, VIPLevel: 1, VIPDays: 3651}, true},
		{"备注超长", GenerateInput{Type: TypeCoins, Count: 1, AmountMinor: 100, Note: strings.Repeat("字", 256)}, true},
		{"备注正好 255", GenerateInput{Type: TypeCoins, Count: 1, AmountMinor: 100, Note: strings.Repeat("字", 255)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateGenerate(&tc.in)
			if tc.wantErr && err == nil {
				t.Fatalf("期望校验失败，实际通过")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("期望校验通过，实际失败: %v", err)
			}
		})
	}
}

// TestGenerateCardFormats 校验卡号字符集、长度与密码长度。
func TestGenerateCardFormats(t *testing.T) {
	for i := 0; i < 50; i++ {
		no, err := generateCardNo(16)
		if err != nil {
			t.Fatalf("生成卡号失败: %v", err)
		}
		if len(no) != 16 {
			t.Fatalf("卡号长度 = %d, want 16", len(no))
		}
		for _, r := range no {
			if !strings.ContainsRune(cardAlphabet, r) {
				t.Fatalf("卡号含非法字符 %q（%s）", r, no)
			}
			if r == '0' || r == 'O' || r == '1' || r == 'I' {
				t.Fatalf("卡号含易混字符 %q（%s）", r, no)
			}
		}
	}
}

// TestGeneratePasswordFormat 校验卡密长度。
func TestGeneratePasswordFormat(t *testing.T) {
	for i := 0; i < 50; i++ {
		pwd, err := generatePassword(16)
		if err != nil {
			t.Fatalf("生成卡密失败: %v", err)
		}
		if len(pwd) != 16 {
			t.Fatalf("卡密长度 = %d, want 16", len(pwd))
		}
	}
}

// TestSHA256Hex 校验哈希为 64 位小写十六进制且稳定。
func TestSHA256Hex(t *testing.T) {
	h := sha256hex("hello")
	if len(h) != 64 {
		t.Fatalf("哈希长度 = %d, want 64", len(h))
	}
	if h != strings.ToLower(h) {
		t.Fatalf("哈希应为小写: %s", h)
	}
	if h != sha256hex("hello") {
		t.Fatalf("同一输入哈希应稳定")
	}
	if h == sha256hex("world") {
		t.Fatalf("不同输入哈希应不同")
	}
}

// TestNewBatchIDFormat 校验批次号形态：CC + 8 位日期 + 6 位随机大写。
func TestNewBatchIDFormat(t *testing.T) {
	id, err := newBatchID()
	if err != nil {
		t.Fatalf("生成批次号失败: %v", err)
	}
	if !strings.HasPrefix(id, "CC") {
		t.Fatalf("批次号应以 CC 开头: %s", id)
	}
	if len(id) != 2+8+6 {
		t.Fatalf("批次号长度 = %d, want %d", len(id), 2+8+6)
	}
	datePart := id[2:10]
	if _, err := time.Parse("20060102", datePart); err != nil {
		t.Fatalf("批次号日期段非法: %s (%v)", datePart, err)
	}
	for _, r := range id[10:] {
		if !strings.ContainsRune(cardAlphabet, r) {
			t.Fatalf("批次号随机段含非法字符 %q（%s）", r, id)
		}
	}
}
