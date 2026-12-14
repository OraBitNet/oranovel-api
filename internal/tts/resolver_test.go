package tts

import (
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// modelOf 取出驱动当前使用的模型名，用于确认重建是否生效。
func modelOf(drv contract.TTSDriver) string {
	chunked, ok := drv.(*chunkedDriver)
	if !ok {
		return ""
	}
	inner, ok := chunked.inner.(*driver)
	if !ok {
		return ""
	}
	return inner.cfg.Model
}

// 后台改配置后，另一个进程（worker）不重启也必须能跟上。
func TestResolverAutoReload(t *testing.T) {
	cfg := Config{Enabled: true, APIKey: "k", BaseURL: "https://api.openai.com/v1", Model: "tts-1"}
	r := NewResolver(func() Config { return cfg })
	if err := r.Reload(); err != nil {
		t.Fatalf("首次重建失败: %v", err)
	}
	if got := modelOf(r.Current()); got != "tts-1" {
		t.Fatalf("初始模型 = %q", got)
	}

	cfg.Model = "tts-2"
	if got := modelOf(r.Current()); got != "tts-1" {
		t.Fatalf("TTL 未到不应重建，得到 %q", got)
	}

	// 模拟「另一个进程已改配置、本进程检查间隔也已过」。
	r.policy.Invalidate()
	if got := modelOf(r.Current()); got != "tts-2" {
		t.Fatalf("检查间隔到期应重建，得到 %q", got)
	}
}

// 配置写错时保留上一份可用驱动，且不能变成每次调用都重试。
func TestResolverKeepsDriverOnBadConfig(t *testing.T) {
	good := Config{Enabled: true, APIKey: "k", BaseURL: "https://api.openai.com/v1", Model: "tts-1"}
	cfg := good
	calls := 0
	r := NewResolver(func() Config { calls++; return cfg })
	if err := r.Reload(); err != nil {
		t.Fatalf("首次重建失败: %v", err)
	}

	cfg = Config{Enabled: true, APIKey: ""} // 缺少密钥，构造必然失败
	r.policy.Invalidate()
	for i := 0; i < 3; i++ {
		if drv := r.Current(); drv == nil {
			t.Fatal("重建失败时应沿用上一份驱动")
		}
	}
	if calls != 2 {
		t.Fatalf("配置错误时不应每次调用都重试，读取次数 = %d", calls)
	}
	if got := modelOf(r.Current()); got != "tts-1" {
		t.Fatalf("应保留旧驱动，模型 = %q", got)
	}
}

// 未启用时 Current 为 nil，模块据此整体关闭听书。
func TestResolverDisabledReturnsNil(t *testing.T) {
	r := NewResolver(func() Config { return Config{} })
	if err := r.Reload(); err != nil {
		t.Fatalf("未启用不应报错: %v", err)
	}
	if drv := r.Current(); drv != nil {
		t.Fatalf("未启用时驱动应为 nil，得到 %v", drv)
	}
}
