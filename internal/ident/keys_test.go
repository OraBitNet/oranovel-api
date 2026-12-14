package ident

import (
	"strings"
	"testing"
)

// 用例翻译自 tests/asset-ledger/OperationKeyTest.php。
func TestClientKeyRequiresUUID(t *testing.T) {
	if _, err := ClientKey("transfer", 9, ""); err != ErrInvalidIdempotencyKey {
		t.Fatalf("空请求头应报错，实际 %v", err)
	}
	if _, err := ClientKey("transfer", 9, "not-a-uuid"); err != ErrInvalidIdempotencyKey {
		t.Fatalf("非 UUID 应报错")
	}
}

func TestClientKeyScopedToActorAndOperation(t *testing.T) {
	got, err := ClientKey("transfer", 9, "550E8400-E29B-41D4-A716-446655440000")
	if err != nil {
		t.Fatal(err)
	}
	want := "client-transfer:9:550e8400-e29b-41d4-a716-446655440000"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestDeterministicStableAndBounded(t *testing.T) {
	long := strings.Repeat("A", 300)
	a := Deterministic("Revenue Settle", "42", long)
	b := Deterministic("Revenue Settle", "42", long)
	if a != b {
		t.Fatal("确定性键必须稳定")
	}
	if len(a) > MaxOperationKeyLength {
		t.Fatalf("长度超限: %d", len(a))
	}
	for _, r := range a {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune(":._-", r)) {
			t.Fatalf("非法字符 %q 出现在 %q", r, a)
		}
	}
}

func TestToken(t *testing.T) {
	cases := map[string]string{
		"":               "none",
		"Hello World":    "hello-world",
		"--a__b--":       "a__b",
		"Revenue Settle": "revenue-settle",
	}
	for in, want := range cases {
		if got := Token(in); got != want {
			t.Errorf("Token(%q) = %q want %q", in, got, want)
		}
	}
}

func TestValidOperationKey(t *testing.T) {
	if ValidOperationKey("bad key") {
		t.Error("含空格应无效")
	}
	if !ValidOperationKey("client-transfer:9:550e8400-e29b-41d4-a716-446655440000") {
		t.Error("合法键被拒")
	}
	if !ValidOperationKey(strings.Repeat("a", 191)) {
		t.Error("191 长度应合法")
	}
	if ValidOperationKey(strings.Repeat("a", 192)) {
		t.Error("192 长度应无效")
	}
}
