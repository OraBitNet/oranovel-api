package ops

import (
	"reflect"
	"testing"
)

func TestRedactMap(t *testing.T) {
	in := map[string]any{
		"username":  "alice",
		"password":  "p@ss",
		"apiKey":    "k-123",
		"nested":    map[string]any{"private_key": "-----BEGIN", "note": "ok"},
		"list":      []any{map[string]any{"token": "t1"}, "plain"},
		"cookie":    "sid=abc",
		"dsn":       "postgres://u:p@h/db",
		"userAgent": "Mozilla",
	}
	out := RedactMap(in)

	for _, k := range []string{"password", "apiKey", "cookie", "dsn"} {
		if out[k] != mask {
			t.Fatalf("%s 未脱敏: %v", k, out[k])
		}
	}
	if out["username"] != "alice" || out["userAgent"] != "Mozilla" {
		t.Fatalf("非敏感字段被误改: %+v", out)
	}
	nested := out["nested"].(map[string]any)
	if nested["private_key"] != mask || nested["note"] != "ok" {
		t.Fatalf("嵌套脱敏失败: %+v", nested)
	}
	list := out["list"].([]any)
	if list[0].(map[string]any)["token"] != mask || list[1] != "plain" {
		t.Fatalf("切片内脱敏失败: %+v", list)
	}

	// 原对象必须保持不变。
	if in["password"] != "p@ss" {
		t.Fatal("RedactMap 修改了入参")
	}
}

func TestRedactDoesNotMutateSliceOfMaps(t *testing.T) {
	inner := []map[string]any{{"secret": "s1"}}
	out := Redact(inner).([]map[string]any)
	if out[0]["secret"] != mask {
		t.Fatalf("[]map 脱敏失败: %+v", out)
	}
	if inner[0]["secret"] != "s1" {
		t.Fatal("Redact 修改了入参切片")
	}
}

func TestRedactHandlesDepthLimit(t *testing.T) {
	// 构造超过深度上限的嵌套，确保不会栈溢出。
	var v any = "leaf"
	for i := 0; i < maxRedactDepth+5; i++ {
		v = map[string]any{"n": v}
	}
	_ = Redact(v)
}

func TestRedactPassesThroughScalars(t *testing.T) {
	cases := []any{nil, "s", int64(3), 3.5, true, []string{"a"}}
	for _, c := range cases {
		if got := Redact(c); !reflect.DeepEqual(got, c) {
			t.Fatalf("Redact(%v)=%v", c, got)
		}
	}
}
