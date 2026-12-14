package ops

import (
	"sync"
	"time"
)

// HistoryPoint 是一个采样时刻的指标值。缺省字段表示该序列在此刻未采集。
type HistoryPoint struct {
	TS           int64   `json:"ts"` // Unix 秒
	CPU          float64 `json:"cpu"`
	MemPct       float64 `json:"mem_pct"`
	Goroutines   int64   `json:"goroutines"`
	QPS          float64 `json:"qps"`
	P95MS        float64 `json:"p95_ms"`
	DBInUse      int     `json:"db_inuse"`
	QueuePending int     `json:"queue_pending"`
}

// History 是按分钟聚合的滚动历史。
//
// 每 SampleInterval 采一个点，但在同一分钟内只保留最新一个点，
// 因此容量固定为 HistoryMinutes，内存占用可预测（默认 1440 点）。
// 之所以在内存里做而不是写数据库：趋势图只需要最近 24 小时，
// 重启丢失可接受，且不引入任何写入压力。
type History struct {
	mu       sync.RWMutex
	points   []HistoryPoint
	size     int
	next     int
	full     bool
	interval time.Duration
	lastSlot int64
}

// NewHistory 构造历史缓冲。size 为保留的分钟数。
func NewHistory(size int) *History {
	if size <= 0 {
		size = 1440
	}
	if size > 43_200 {
		size = 43_200
	}
	return &History{points: make([]HistoryPoint, size), size: size, interval: time.Minute}
}

// Add 写入一个采样点。同一分钟内多次调用只保留最后一次。
func (h *History) Add(p HistoryPoint) {
	if h == nil {
		return
	}
	slot := p.TS / 60
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.full || h.next > 0 {
		lastIdx := h.next - 1
		if lastIdx < 0 {
			lastIdx = h.size - 1
		}
		if h.points[lastIdx].TS/60 == slot {
			h.points[lastIdx] = p
			return
		}
	}
	h.points[h.next] = p
	h.next++
	if h.next >= h.size {
		h.next = 0
		h.full = true
	}
}

// Range 返回最近 minutes 分钟内的点（时间正序）。
func (h *History) Range(minutes int) []HistoryPoint {
	if h == nil {
		return []HistoryPoint{}
	}
	if minutes <= 0 || minutes > h.size {
		minutes = h.size
	}
	cutoff := time.Now().Add(-time.Duration(minutes) * time.Minute).Unix()

	h.mu.RLock()
	n := h.countLocked()
	start := 0
	if h.full {
		start = h.next
	}
	out := make([]HistoryPoint, 0, n)
	for i := 0; i < n; i++ {
		p := h.points[(start+i)%h.size]
		if p.TS >= cutoff {
			out = append(out, p)
		}
	}
	h.mu.RUnlock()
	return out
}

// Len 返回已保存点数。
func (h *History) Len() int {
	if h == nil {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.countLocked()
}

// Clear 清空历史（运维操作）。
func (h *History) Clear() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.points = make([]HistoryPoint, h.size)
	h.next = 0
	h.full = false
	h.mu.Unlock()
}

func (h *History) countLocked() int {
	if h.full {
		return h.size
	}
	return h.next
}
