package ops

import (
	"context"
	"testing"
)

// 后台设置可能以字符串形式落库（早期写入或手工修改），阈值读取必须照常解析，
// 不能悄悄退回默认值——否则页面上的告警线会在无人察觉时变成 90/90/95。
func TestServiceReadsPerformanceSettings(t *testing.T) {
	s := New(Options{Settings: func(_ context.Context, domain, section, key string, fallback any) any {
		if domain != "ops" || section != "performance" {
			t.Fatalf("unexpected domain/section %s/%s", domain, section)
		}
		switch key {
		case "sampling_enabled":
			return false
		case "cpu_threshold":
			return float64(80)
		case "mem_threshold":
			return "92"
		case "disk_threshold":
			return 97
		}
		return fallback
	}})

	if s.SamplingEnabled(context.Background()) {
		t.Fatal("sampling_enabled=false 时应当关闭历史采样")
	}
	th := s.Thresholds(context.Background())
	if th.CPU != 80 || th.Mem != 92 || th.Disk != 97 {
		t.Fatalf("阈值读取错误：%+v", th)
	}

	// 关闭采样后 pushHistory 不写入任何点。
	s.pushHistory()
	if n := s.History.Len(); n != 0 {
		t.Fatalf("采样关闭时历史仍在增长：%d", n)
	}
}

func TestServiceDefaultPerformanceSettings(t *testing.T) {
	s := New(Options{})
	if !s.SamplingEnabled(context.Background()) {
		t.Fatal("未装配设置时应默认开启采样")
	}
	if th := s.Thresholds(context.Background()); th.CPU != 90 || th.Mem != 90 || th.Disk != 95 {
		t.Fatalf("默认阈值错误：%+v", th)
	}
}

func TestTruthy(t *testing.T) {
	cases := map[any]bool{
		true: true, false: false,
		"true": true, "TRUE": true, "1": true, "on": true, "yes": true,
		"false": false, "0": false, "": false, "maybe": false,
		float64(1): true, float64(0): false, nil: false,
	}
	for in, want := range cases {
		if got := Truthy(in); got != want {
			t.Fatalf("Truthy(%v) = %v，期望 %v", in, got, want)
		}
	}
}
