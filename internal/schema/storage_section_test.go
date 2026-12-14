package schema

import "testing"

// 后台「对象存储」节必须存在，否则站长没有任何界面入口配置 S3。
func TestGlobalStorageSection(t *testing.T) {
	reg := NewRegistry()
	sec, ok := reg.Section("global", "storage")
	if !ok {
		t.Fatal("global/storage 节未注册")
	}
	if !sec.Secret {
		t.Fatal("存储节含 Access Key / Secret Key，必须标记 Secret")
	}
	keys := map[string]bool{}
	for _, f := range sec.Fields() {
		keys[f.Key] = true
		if (f.Key == "access_key" || f.Key == "secret_key") && !f.Secret {
			t.Fatalf("%s 必须标记为 Secret，否则明文回传给前端", f.Key)
		}
	}
	for _, want := range []string{"driver", "endpoint", "bucket", "public_bucket", "access_key", "secret_key", "public_base_url"} {
		if !keys[want] {
			t.Fatalf("存储节缺少字段 %q", want)
		}
	}
}

// 驱动选择非 s3 时，S3 字段应隐藏。
func TestStorageS3FieldsDependOnDriver(t *testing.T) {
	reg := NewRegistry()
	sec, _ := reg.Section("global", "storage")
	defaults := sec.Defaults()
	if defaults["driver"] != "local" {
		t.Fatalf("默认驱动 = %v，期望 local", defaults["driver"])
	}
	for _, f := range sec.Fields() {
		switch f.Key {
		case "endpoint", "bucket", "public_bucket", "access_key", "secret_key":
			if f.DependsOn == nil || f.DependsOn.Key != "driver" || f.DependsOn.Value != "s3" {
				t.Fatalf("%s 应仅在 driver=s3 时显示", f.Key)
			}
		}
	}
}
