package ops

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

// 延迟直方图的桶边界（微秒，单调递增）。
//
// 采用近似对数刻度：低延迟区分辨率足够（1/2/5ms 量级），高延迟只关心量级。
// 百分位按「落在桶上界」返回，误差不超过一档，用于运维面板完全够用，
// 并且内存占用与请求量无关（固定 24 个桶）。
var latencyBucketsUS = []int64{
	500,        // 0.5ms
	1_000,      // 1ms
	2_000,      // 2ms
	5_000,      // 5ms
	10_000,     // 10ms
	20_000,     // 20ms
	50_000,     // 50ms
	100_000,    // 100ms
	200_000,    // 200ms
	500_000,    // 500ms
	1_000_000,  // 1s
	2_000_000,  // 2s
	5_000_000,  // 5s
	10_000_000, // 10s
	30_000_000, // 30s
	60_000_000, // 60s
}

// maxRouteKeys 限制路由标签数量，防止路由模板异常膨胀时内存失控。
const maxRouteKeys = 512

// routeStat 是单个路由模板的聚合计数。
type routeStat struct {
	mu      sync.Mutex
	counts  [6]int64 // 按状态码类：1xx..5xx（下标 0 不用）
	latency []int64  // 与 latencyBucketsUS 等长的累计计数
	total   int64
}

func newRouteStat() *routeStat {
	return &routeStat{latency: make([]int64, len(latencyBucketsUS)+1)}
}

func (s *routeStat) observe(status int, dur time.Duration) {
	s.mu.Lock()
	class := status / 100
	if class >= 0 && class < len(s.counts) {
		s.counts[class]++
	}
	s.total++

	us := dur.Microseconds()
	idx := len(latencyBucketsUS) // 最后一桶是 +Inf 溢出桶
	for i, upper := range latencyBucketsUS {
		if us <= upper {
			idx = i
			break
		}
	}
	s.latency[idx]++
	s.mu.Unlock()
}

// percentile 返回 p（0..1）分位的近似延迟上界。
func (s *routeStat) percentile(p float64) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total == 0 {
		return 0
	}
	target := int64(float64(s.total) * p)
	if target <= 0 {
		target = 1
	}
	var cum int64
	for i, n := range s.latency {
		cum += n
		if cum >= target {
			if i < len(latencyBucketsUS) {
				return float64(latencyBucketsUS[i]) / 1000.0 // ms
			}
			return float64(latencyBucketsUS[len(latencyBucketsUS)-1]) / 1000.0
		}
	}
	return float64(latencyBucketsUS[len(latencyBucketsUS)-1]) / 1000.0
}

// RouteSnapshot 是单个路由的对外快照。
type RouteSnapshot struct {
	Method    string  `json:"method"`
	Route     string  `json:"route"`
	Total     int64   `json:"total"`
	Status2xx int64   `json:"status_2xx"`
	Status3xx int64   `json:"status_3xx"`
	Status4xx int64   `json:"status_4xx"`
	Status5xx int64   `json:"status_5xx"`
	P50MS     float64 `json:"p50_ms"`
	P95MS     float64 `json:"p95_ms"`
	P99MS     float64 `json:"p99_ms"`
}

// HTTPMetrics 是进程内 HTTP 指标聚合器。
//
// 设计约束：
//   - 只用 c.FullPath()（路由模板）与状态码类作为标签，绝不含 URL 查询串或用户 ID；
//   - 每个请求只做几次原子/互斥计数，不写数据库、不写 Redis；
//   - 桶数量固定，内存占用与 QPS 无关。
type HTTPMetrics struct {
	mu       sync.RWMutex
	routes   map[string]*routeStat
	startAt  time.Time
	total    atomic.Int64
	inflight atomic.Int64

	// resetAt 之后重新计数；window 用于计算 QPS。
	resetMu sync.Mutex
	resetAt time.Time
	window  atomic.Int64 // 窗口内总请求数（用于 QPS）
}

// NewHTTPMetrics 构造聚合器。
func NewHTTPMetrics() *HTTPMetrics {
	now := time.Now()
	return &HTTPMetrics{
		routes:  map[string]*routeStat{},
		startAt: now,
		resetAt: now,
	}
}

// key 由方法与路由模板组成。
func routeKey(method, route string) string {
	return method + " " + route
}

// Middleware 返回 gin 中间件。
func (m *HTTPMetrics) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if m == nil {
			c.Next()
			return
		}
		m.inflight.Add(1)
		start := time.Now()
		c.Next()
		m.inflight.Add(-1)

		dur := time.Since(start)
		status := c.Writer.Status()
		if status == 0 {
			status = 200
		}
		route := c.FullPath()
		if route == "" {
			route = "unmatched" // 404 等未命中路由的场景
		}
		m.observe(c.Request.Method, route, status, dur)
	}
}

func (m *HTTPMetrics) observe(method, route string, status int, dur time.Duration) {
	key := routeKey(method, route)

	m.mu.RLock()
	stat, ok := m.routes[key]
	m.mu.RUnlock()
	if !ok {
		m.mu.Lock()
		stat, ok = m.routes[key]
		if !ok {
			if len(m.routes) >= maxRouteKeys {
				// 达到上限后归入统一的溢出标签，而不是继续增长。
				stat = m.routes["OTHER OTHER"]
				if stat == nil {
					stat = newRouteStat()
					m.routes["OTHER OTHER"] = stat
				}
			} else {
				stat = newRouteStat()
				m.routes[key] = stat
			}
		}
		m.mu.Unlock()
	}
	stat.observe(status, dur)
	m.total.Add(1)
	m.window.Add(1)
}

// Snapshot 返回全部路由快照（按请求量倒序）。
func (m *HTTPMetrics) Snapshot() []RouteSnapshot {
	if m == nil {
		return []RouteSnapshot{}
	}
	m.mu.RLock()
	keys := make([]string, 0, len(m.routes))
	stats := make([]*routeStat, 0, len(m.routes))
	for k, s := range m.routes {
		keys = append(keys, k)
		stats = append(stats, s)
	}
	m.mu.RUnlock()

	out := make([]RouteSnapshot, 0, len(stats))
	for i, s := range stats {
		s.mu.Lock()
		snap := RouteSnapshot{
			Route:     keys[i],
			Total:     s.total,
			Status2xx: s.counts[2],
			Status3xx: s.counts[3],
			Status4xx: s.counts[4],
			Status5xx: s.counts[5],
		}
		s.mu.Unlock()
		// route 字符串是 "METHOD /path"，拆开便于前端展示。
		if idx := indexByte(snap.Route, ' '); idx > 0 {
			snap.Method = snap.Route[:idx]
			snap.Route = snap.Route[idx+1:]
		}
		snap.P50MS = s.percentile(0.50)
		snap.P95MS = s.percentile(0.95)
		snap.P99MS = s.percentile(0.99)
		out = append(out, snap)
	}
	// 简单插入排序：路由数量上限 512，避免引入额外依赖。
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Total > out[j-1].Total; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// Global 返回全局汇总：总请求、错误数、状态分布、百分位与 QPS。
type GlobalSnapshot struct {
	Total     int64   `json:"total"`
	Errors    int64   `json:"errors"`
	Status2xx int64   `json:"status_2xx"`
	Status3xx int64   `json:"status_3xx"`
	Status4xx int64   `json:"status_4xx"`
	Status5xx int64   `json:"status_5xx"`
	P50MS     float64 `json:"p50_ms"`
	P95MS     float64 `json:"p95_ms"`
	P99MS     float64 `json:"p99_ms"`
	QPS       float64 `json:"qps"`
	InFlight  int64   `json:"in_flight"`
	UptimeSec int64   `json:"uptime_sec"`
}

// Global 汇总所有路由的计数与百分位。
func (m *HTTPMetrics) Global() GlobalSnapshot {
	if m == nil {
		return GlobalSnapshot{}
	}
	m.mu.RLock()
	stats := make([]*routeStat, 0, len(m.routes))
	for _, s := range m.routes {
		stats = append(stats, s)
	}
	m.mu.RUnlock()

	// 合并直方图后统一算百分位，避免「各路由百分位再平均」的统计错误。
	merged := newRouteStat()
	for _, s := range stats {
		s.mu.Lock()
		for i := range s.counts {
			merged.counts[i] += s.counts[i]
		}
		for i := range s.latency {
			merged.latency[i] += s.latency[i]
		}
		merged.total += s.total
		s.mu.Unlock()
	}

	elapsed := time.Since(m.resetAt).Seconds()
	qps := 0.0
	if elapsed > 0.1 {
		qps = float64(m.window.Load()) / elapsed
	}
	return GlobalSnapshot{
		Total:     merged.total,
		Errors:    merged.counts[4] + merged.counts[5],
		Status2xx: merged.counts[2],
		Status3xx: merged.counts[3],
		Status4xx: merged.counts[4],
		Status5xx: merged.counts[5],
		P50MS:     merged.percentile(0.50),
		P95MS:     merged.percentile(0.95),
		P99MS:     merged.percentile(0.99),
		QPS:       qps,
		InFlight:  m.inflight.Load(),
		UptimeSec: int64(time.Since(m.startAt).Seconds()),
	}
}

// Reset 清空全部计数并重置 QPS 窗口（运维操作）。
func (m *HTTPMetrics) Reset() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.routes = map[string]*routeStat{}
	m.mu.Unlock()
	m.total.Store(0)
	m.window.Store(0)
	m.resetMu.Lock()
	m.resetAt = time.Now()
	m.resetMu.Unlock()
}

// QPS 仅供历史采样使用：窗口内请求数 / 窗口秒数。
func (m *HTTPMetrics) QPS() float64 {
	if m == nil {
		return 0
	}
	m.resetMu.Lock()
	elapsed := time.Since(m.resetAt).Seconds()
	m.resetMu.Unlock()
	if elapsed <= 0.1 {
		return 0
	}
	return float64(m.window.Load()) / elapsed
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}
