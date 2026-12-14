package ops

import "time"

// HostStats 是宿主机 / 容器的资源快照。
//
// 非 Linux 平台（本地 Windows/macOS 开发）不读取 /proc 与 cgroup，
// 只返回进程可见的核数与明确的不可用原因，避免页面出现假数据。
type HostStats struct {
	Available   bool      `json:"available"`
	Reason      string    `json:"reason,omitempty"`
	Scope       string    `json:"scope"`
	CPUPercent  float64   `json:"cpu_percent"`
	NumCPU      int       `json:"num_cpu"`
	MemTotalMB  float64   `json:"mem_total_mb"`
	MemUsedMB   float64   `json:"mem_used_mb"`
	MemUsedPct  float64   `json:"mem_used_pct"`
	SwapUsedMB  float64   `json:"swap_used_mb"`
	DiskTotalGB float64   `json:"disk_total_gb"`
	DiskUsedGB  float64   `json:"disk_used_gb"`
	DiskUsedPct float64   `json:"disk_used_pct"`
	Load1       float64   `json:"load1"`
	Load5       float64   `json:"load5"`
	Load15      float64   `json:"load15"`
	UptimeSec   int64     `json:"uptime_sec"`
	CollectedAt time.Time `json:"collected_at"`
}
