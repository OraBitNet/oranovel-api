package ops

import (
	"runtime"
	"sync"
	"time"
)

// RuntimeStats 是当前进程的 Go Runtime 快照。
type RuntimeStats struct {
	GoVersion      string  `json:"go_version"`
	Goroutines     int64   `json:"goroutines"`
	HeapAllocMB    float64 `json:"heap_alloc_mb"`
	HeapSysMB      float64 `json:"heap_sys_mb"`
	HeapInuseMB    float64 `json:"heap_inuse_mb"`
	HeapObjects    uint64  `json:"heap_objects"`
	StackInuseMB   float64 `json:"stack_inuse_mb"`
	SysMB          float64 `json:"sys_mb"`
	TotalAllocMB   float64 `json:"total_alloc_mb"`
	NumGC          uint32  `json:"num_gc"`
	GCCPUFraction  float64 `json:"gc_cpu_fraction"`
	GCPauseTotalMS float64 `json:"gc_pause_total_ms"`
	LastGCPauseMS  float64 `json:"last_gc_pause_ms"`
	// NextGC 是下次 GC 的目标堆大小。
	NextGC      float64   `json:"next_gc_mb"`
	UptimeS     int64     `json:"uptime_sec"`
	NumCPU      int       `json:"num_cpu"`
	CollectedAt time.Time `json:"collected_at"`
}

var (
	runtimeStartOnce sync.Once
	runtimeStartedAt time.Time
)

// CollectRuntime 读取 memory 与 GC 统计。
//
// 使用 runtime.ReadMemStats 而不是 runtime/metrics 的完整集合：
// 前者一次调用即可拿到 heap/GC 全部常用字段，开销约几十微秒，
// 在 5 秒级采样下可以忽略。runtime/metrics 仍用于补充「最近一次 GC 暂停」。
func CollectRuntime() RuntimeStats {
	runtimeStartOnce.Do(func() { runtimeStartedAt = time.Now() })

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	const mb = 1024.0 * 1024.0
	st := RuntimeStats{
		GoVersion:      runtime.Version(),
		Goroutines:     int64(runtime.NumGoroutine()),
		HeapAllocMB:    float64(ms.HeapAlloc) / mb,
		HeapSysMB:      float64(ms.HeapSys) / mb,
		HeapInuseMB:    float64(ms.HeapInuse) / mb,
		HeapObjects:    ms.HeapObjects,
		StackInuseMB:   float64(ms.StackInuse) / mb,
		SysMB:          float64(ms.Sys) / mb,
		TotalAllocMB:   float64(ms.TotalAlloc) / mb,
		NumGC:          ms.NumGC,
		GCCPUFraction:  ms.GCCPUFraction,
		GCPauseTotalMS: float64(ms.PauseTotalNs) / 1e6,
		NextGC:         float64(ms.NextGC) / mb,
		UptimeS:        int64(time.Since(runtimeStartedAt).Seconds()),
		NumCPU:         runtime.NumCPU(),
		CollectedAt:    time.Now().UTC(),
	}
	if ms.NumGC > 0 {
		st.LastGCPauseMS = float64(ms.PauseNs[(ms.NumGC+255)%256]) / 1e6
	}
	return st
}

// ForceGC 显式触发一次 GC，返回前后对比。
func ForceGC() map[string]any {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	runtime.GC()
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)

	const mb = 1024.0 * 1024.0
	return map[string]any{
		"duration_ms":    elapsed.Milliseconds(),
		"heap_before_mb": float64(before.HeapAlloc) / mb,
		"heap_after_mb":  float64(after.HeapAlloc) / mb,
		"freed_mb":       float64(before.HeapAlloc-after.HeapAlloc) / mb,
		"num_gc_before":  before.NumGC,
		"num_gc_after":   after.NumGC,
		"goroutines":     runtime.NumGoroutine(),
	}
}
