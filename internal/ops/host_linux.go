//go:build linux

package ops

import (
	"runtime"
	"syscall"
	"time"
)

// CollectHost 优先使用 cgroup v2 限额计算「容器视角」的内存与磁盘占用。
//
// 这是容器部署的关键差异：/proc/meminfo 反映宿主机总量，
// cgroup 的 memory.max / memory.current 才代表容器可用与已用。
// CPU 使用率仍来自 /proc/stat 的两次采样差值。
func CollectHost() HostStats {
	st := HostStats{Scope: "host", CollectedAt: time.Now().UTC()}

	// ---- CPU ----
	idle1, total1, ok1 := readProcStat()
	time.Sleep(150 * time.Millisecond)
	idle2, total2, ok2 := readProcStat()
	if ok1 && ok2 && total2 > total1 {
		dt := float64(total2 - total1)
		di := float64(idle2 - idle1)
		st.CPUPercent = percent(dt-di, dt)
	}

	// ---- CPU 配额（cgroup v2: cpu.max = "quota period"）----
	if quota, period, ok := readCPUQuota(); ok && period > 0 {
		cores := int(quota / period)
		if cores < 1 {
			cores = 1
		}
		st.NumCPU = cores
		st.Scope = "cgroup"
	} else {
		st.NumCPU = runtime.NumCPU()
	}

	// ---- 内存：cgroup 优先 ----
	if memMax, memCur, ok := readCgroupMemory(); ok && memMax > 0 {
		st.MemTotalMB = bytesToMB(memMax)
		st.MemUsedMB = bytesToMB(memCur)
		st.Scope = "cgroup"
	} else if totalKB, availKB, ok := readMemInfo(); ok && totalKB > 0 {
		st.MemTotalMB = bytesToMB(totalKB * 1024)
		st.MemUsedMB = bytesToMB((totalKB - availKB) * 1024)
	}
	if st.MemTotalMB > 0 {
		st.MemUsedPct = percent(st.MemUsedMB, st.MemTotalMB)
	}

	// ---- 磁盘 ----
	if total, avail, ok := statFS("/"); ok {
		st.DiskTotalGB = bytesToGB(total)
		st.DiskUsedGB = bytesToGB(total - avail)
		st.DiskUsedPct = percent(st.DiskUsedGB, st.DiskTotalGB)
	}

	// ---- 负载与运行时长 ----
	if l1, l5, l15, ok := readLoadAvg(); ok {
		st.Load1, st.Load5, st.Load15 = l1, l5, l15
	}
	if up, ok := readUptimeSeconds(); ok {
		st.UptimeSec = up
	}

	st.Available = st.CPUPercent > 0 || st.MemTotalMB > 0
	if !st.Available {
		st.Reason = "无法读取 /proc 或 cgroup 信息"
	}
	return st
}

func statFS(path string) (total, avail uint64, ok bool) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, 0, false
	}
	bs := uint64(fs.Bsize)
	return fs.Blocks * bs, fs.Bavail * bs, true
}

func bytesToMB(b uint64) float64 { return round2(float64(b) / (1 << 20)) }
func bytesToGB(b uint64) float64 { return round2(float64(b) / (1 << 30)) }
func percent(part, total float64) float64 {
	if total <= 0 {
		return 0
	}
	return round2(part / total * 100)
}
