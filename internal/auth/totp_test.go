package auth

import (
	"strings"
	"testing"
	"time"
)

// RFC 6238 的 SHA1 测试向量：密钥 "12345678901234567890"，
// T=59 时 8 位码为 94287082，取后六位即本实现的结果。
func TestCheckTOTPKnownVector(t *testing.T) {
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	at := time.Unix(59, 0).UTC()
	if !CheckTOTP(secret, "287082", at) {
		t.Fatal("已知向量应通过")
	}
	if CheckTOTP(secret, "000000", at) {
		t.Fatal("错误动态码不应通过")
	}
	// 时间窗口容差：T=59 的码在前后各一个窗口（±30 秒）内仍应通过，
	// 再远就必须拒绝，否则重放窗口会变成两分钟以上。
	if !CheckTOTP(secret, "287082", time.Unix(89, 0).UTC()) {
		t.Fatal("前一个窗口的动态码应通过")
	}
	if !CheckTOTP(secret, "287082", time.Unix(29, 0).UTC()) {
		t.Fatal("后一个窗口的动态码应通过")
	}
	if CheckTOTP(secret, "287082", time.Unix(119, 0).UTC()) {
		t.Fatal("超出容差窗口的动态码不应通过")
	}
}

func TestCheckTOTPRejectsMalformed(t *testing.T) {
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	now := time.Unix(59, 0).UTC()
	for _, code := range []string{"", "28708", "2870821", "abcdef", "12 34 5"} {
		if CheckTOTP(secret, code, now) {
			t.Fatalf("非法输入 %q 不应通过", code)
		}
	}
	if CheckTOTP("not-base32!", "287082", now) {
		t.Fatal("非法密钥不应通过")
	}
}

func TestNewTOTPSecretShape(t *testing.T) {
	secret, err := NewTOTPSecret()
	if err != nil {
		t.Fatalf("生成密钥失败：%v", err)
	}
	if len(secret) < 20 {
		t.Fatalf("密钥过短：%q", secret)
	}
	if strings.Contains(secret, "=") {
		t.Fatalf("密钥不应带填充：%q", secret)
	}
}

func TestBackupCodesAreHashedAndUnique(t *testing.T) {
	codes, hashes, err := NewBackupCodes(8)
	if err != nil {
		t.Fatalf("生成备用码失败：%v", err)
	}
	if len(codes) != 8 || len(hashes) != 8 {
		t.Fatalf("数量不对：codes=%d hashes=%d", len(codes), len(hashes))
	}
	seen := map[string]bool{}
	for i, code := range codes {
		if seen[code] {
			t.Fatalf("备用码重复：%q", code)
		}
		seen[code] = true
		if strings.Contains(code, "-") == false {
			t.Fatalf("备用码应有分组符：%q", code)
		}
		if hashes[i] != HashBackupCode(code) {
			t.Fatalf("哈希不一致：%q", code)
		}
	}
	// 归一化：忽略大小写与分隔符。
	if HashBackupCode("abcde-fghij") != HashBackupCode("ABCDE FGHIJ") {
		t.Fatal("大小写与分隔符不应影响哈希")
	}
}

func TestTOTPURIEscapesAndCarriesParameters(t *testing.T) {
	uri := TOTPURI("OraBit", "reader@example.com", "JBSWY3DPEHPK3PXP")
	for _, want := range []string{"otpauth://totp/", "secret=JBSWY3DPEHPK3PXP", "issuer=OraBit", "digits=6", "period=30"} {
		if !strings.Contains(uri, want) {
			t.Fatalf("URI 缺少 %q：%s", want, uri)
		}
	}
}
