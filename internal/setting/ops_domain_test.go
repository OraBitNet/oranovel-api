package setting

import (
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// ops/performance 是性能监控设置页背后的 schema 节；默认值与阈值范围一改，
// 页面上的用量条告警线就跟着变，所以这里把契约钉住。
func TestOpsPerformanceSection(t *testing.T) {
	sec, ok := schema.NewRegistry().Section("ops", "performance")
	if !ok {
		t.Fatal("ops/performance 分区缺失")
	}
	def := sec.Defaults()
	if def["sampling_enabled"] != true {
		t.Fatalf("sampling_enabled 默认值 = %v，期望 true", def["sampling_enabled"])
	}
	for key, want := range map[string]int64{
		"cpu_threshold": 90, "mem_threshold": 90, "disk_threshold": 95,
		// 队列积压阈值从代码常量挪进设置后，默认值必须仍是 100，否则已在跑的
		// 部署升级后会突然大面积标红或集体沉默。
		"backlog_threshold": 100,
		// 归档任务在 Asynq 里永久保留，默认值必须是 7 天：
		// 一旦变成 0 或负数，每日清理会直接跳过，内存只增不减。
		"archived_retain_days": 7,
	} {
		got, ok := def[key]
		if !ok {
			t.Fatalf("%s 缺少默认值", key)
		}
		if n, _ := got.(int64); n != want {
			t.Fatalf("%s 默认值 = %v，期望 %d", key, got, want)
		}
	}

	fields := map[string]schema.Field{}
	for _, f := range sec.Fields() {
		fields[f.Key] = f
	}
	cpu := fields["cpu_threshold"]
	for _, ok := range []float64{50, 80, 100} {
		if _, err := ValidateField(cpu, ok); err != nil {
			t.Fatalf("cpu_threshold=%v 应被接受：%v", ok, err)
		}
	}
	for _, bad := range []float64{10, 101} {
		if _, err := ValidateField(cpu, bad); err == nil {
			t.Fatalf("cpu_threshold=%v 应被拒绝", bad)
		}
	}
	if _, err := ValidateField(fields["sampling_enabled"], true); err != nil {
		t.Fatalf("sampling_enabled 校验失败：%v", err)
	}
}
