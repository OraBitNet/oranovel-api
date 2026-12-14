//go:build !linux

package ops

import (
	"runtime"
	"time"
)

// CollectHost 在非 Linux 平台返回 unavailable，前端据此显示「当前平台不支持」。
func CollectHost() HostStats {
	return HostStats{
		Available:   false,
		Reason:      "当前平台不提供 /proc 与 cgroup，主机资源指标仅在 Linux 部署中采集",
		Scope:       "host",
		NumCPU:      runtime.NumCPU(),
		CollectedAt: time.Now().UTC(),
	}
}
