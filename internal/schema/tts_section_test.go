package schema

import "testing"

// 后台「听书合成」节必须存在，否则站长没有任何界面入口打开听书。
func TestGlobalTTSSection(t *testing.T) {
	reg := NewRegistry()
	sec, ok := reg.Section("global", "tts")
	if !ok {
		t.Fatal("global/tts 节未注册")
	}
	if !sec.Secret {
		t.Fatal("听书节含 API Key，必须标记 Secret")
	}
	keys := map[string]bool{}
	secrets := map[string]bool{}
	for _, f := range sec.Fields() {
		keys[f.Key] = true
		if f.Secret {
			secrets[f.Key] = true
		}
	}
	for _, want := range []string{
		"enabled", "provider", "speed", "chunk_chars",
		"base_url", "api_key", "model", "voice", "format",
		"azure_region", "azure_key", "azure_voice",
		"elevenlabs_key", "elevenlabs_model", "elevenlabs_voice",
		"minimax_base_url", "minimax_group_id", "minimax_key", "minimax_model", "minimax_voice",
		"volcano_app_id", "volcano_token", "volcano_cluster", "volcano_voice",
		"mimo_base_url", "mimo_key", "mimo_model", "mimo_voice",
	} {
		if !keys[want] {
			t.Fatalf("听书节缺少字段 %q", want)
		}
	}
	// 每家一个密钥字段，漏标 Secret 就会明文回传给前端。
	for _, want := range []string{"api_key", "azure_key", "elevenlabs_key", "minimax_key", "volcano_token", "mimo_key"} {
		if !secrets[want] {
			t.Fatalf("%s 必须标记为 Secret", want)
		}
	}
}

// 未启用时其余字段应隐藏，避免站长在开关关闭时被一堆必填项困住。
func TestTTSSectionDependsOnEnabled(t *testing.T) {
	reg := NewRegistry()
	sec, _ := reg.Section("global", "tts")
	defaults := sec.Defaults()
	if defaults["enabled"] != false {
		t.Fatalf("enabled 默认 = %v，期望 false", defaults["enabled"])
	}
	if defaults["provider"] != "openai_compatible" {
		t.Fatalf("provider 默认 = %v，期望 openai_compatible", defaults["provider"])
	}
	for _, f := range sec.Fields() {
		switch f.Key {
		case "enabled":
			continue
		case "provider", "speed", "chunk_chars":
			if f.DependsOn == nil || f.DependsOn.Key != "enabled" || f.DependsOn.Value != true {
				t.Fatalf("%s 应仅在 enabled=true 时显示", f.Key)
			}
		default:
			if f.DependsOn == nil || len(f.DependsOn.All) == 0 {
				t.Fatalf("%s 应带 enabled + provider 组合条件", f.Key)
			}
			if f.DependsOn.All[0].Key != "enabled" || f.DependsOn.All[0].Value != true {
				t.Fatalf("%s 的组合条件缺少 enabled=true", f.Key)
			}
		}
	}
}

// 服务商字段必须只在自己的 provider 下显示，否则五行必填会同时出现。
func TestTTSSectionProviderFieldsAreScoped(t *testing.T) {
	reg := NewRegistry()
	sec, _ := reg.Section("global", "tts")
	want := map[string]string{
		"base_url": "openai_compatible", "azure_region": "azure", "elevenlabs_key": "elevenlabs",
		"minimax_group_id": "minimax", "volcano_app_id": "volcano", "mimo_key": "mimo",
	}
	for _, f := range sec.Fields() {
		provider, ok := want[f.Key]
		if !ok {
			continue
		}
		if f.DependsOn == nil || len(f.DependsOn.All) < 2 {
			t.Fatalf("%s 缺少 provider 条件", f.Key)
		}
		cond := f.DependsOn.All[1]
		if cond.Key != "provider" || cond.Operator != "values" {
			t.Fatalf("%s 的第二个条件应为 provider in ...，实际 %+v", f.Key, cond)
		}
		values, _ := cond.Value.([]any)
		if len(values) != 1 || values[0] != provider {
			t.Fatalf("%s 的 provider 取值 = %v，期望 [%s]", f.Key, cond.Value, provider)
		}
	}
}
