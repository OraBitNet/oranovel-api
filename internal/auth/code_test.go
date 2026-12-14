package auth

import (
	"regexp"
	"testing"
)

func TestNewEmailCodeShape(t *testing.T) {
	digits := regexp.MustCompile(`^\d{6}$`)
	seen := make(map[string]bool, 200)
	for i := 0; i < 200; i++ {
		code, hash, err := NewEmailCode()
		if err != nil {
			t.Fatalf("生成验证码失败: %v", err)
		}
		if !digits.MatchString(code) {
			t.Fatalf("验证码不是六位数字: %q", code)
		}
		if len(hash) != 64 {
			t.Fatalf("哈希长度应为 64，得到 %d", len(hash))
		}
		// 前导零必须保留：格式化成 int 丢掉前导零会让某些码永远无法出现。
		if code[0] == ' ' {
			t.Fatalf("验证码带空格: %q", code)
		}
		seen[code] = true
	}
	// 200 次抽样里出现大量重复说明熵源有问题。
	if len(seen) < 150 {
		t.Fatalf("随机性不足：200 次只得到 %d 个不同验证码", len(seen))
	}
}

func TestCodeMatches(t *testing.T) {
	code, hash, err := NewEmailCode()
	if err != nil {
		t.Fatalf("生成验证码失败: %v", err)
	}
	if !CodeMatches(code, hash) {
		t.Fatal("正确验证码应匹配")
	}
	if CodeMatches(code+"0", hash) {
		t.Fatal("错误验证码不应匹配")
	}
	if CodeMatches("", hash) {
		t.Fatal("空验证码不应匹配")
	}
	// 哈希本身不是验证码：拿哈希当输入必须失败。
	if CodeMatches(hash, hash) {
		t.Fatal("哈希值不应被当作验证码接受")
	}
}

func TestEmailCodeHashStable(t *testing.T) {
	code, hash, err := NewEmailCode()
	if err != nil {
		t.Fatalf("生成验证码失败: %v", err)
	}
	// 同一验证码两次生成的哈希必须一致，否则库里存的哈希没法比对。
	if HashToken(code) != hash {
		t.Fatal("HashToken 对同一输入应稳定")
	}
}
