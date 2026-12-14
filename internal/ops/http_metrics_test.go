package ops

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func newTestEngine(m *HTTPMetrics) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if m != nil {
		r.Use(m.Middleware())
	}
	r.GET("/api/v1/items/:id", func(c *gin.Context) {
		time.Sleep(time.Millisecond)
		c.String(http.StatusOK, "ok")
	})
	r.POST("/api/v1/items", func(c *gin.Context) {
		c.String(http.StatusCreated, "created")
	})
	r.GET("/api/v1/boom", func(c *gin.Context) {
		c.String(http.StatusInternalServerError, "err")
	})
	r.GET("/api/v1/deny", func(c *gin.Context) {
		c.String(http.StatusForbidden, "no")
	})
	return r
}

func TestHTTPMetricsRouteTemplate(t *testing.T) {
	m := NewHTTPMetrics()
	r := newTestEngine(m)

	// 不同 id 必须聚合到同一个路由模板，产生 1 个标签而非 N 个。
	for _, id := range []string{"1", "2", "3"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/items/"+id, nil)
		r.ServeHTTP(w, req)
	}

	snap := m.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("应聚合为 1 个路由标签，实际 %d: %+v", len(snap), snap)
	}
	if snap[0].Route != "/api/v1/items/:id" || snap[0].Method != "GET" {
		t.Fatalf("标签错误: %+v", snap[0])
	}
	if snap[0].Total != 3 || snap[0].Status2xx != 3 {
		t.Fatalf("计数错误: %+v", snap[0])
	}
}

func TestHTTPMetricsUnmatchedRoute(t *testing.T) {
	m := NewHTTPMetrics()
	r := newTestEngine(m)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/no/such/path", nil))

	snap := m.Snapshot()
	if len(snap) != 1 || snap[0].Route != "unmatched" {
		t.Fatalf("未命中路由应记为 unmatched: %+v", snap)
	}
	if snap[0].Status4xx != 1 {
		t.Fatalf("404 未计入 4xx: %+v", snap[0])
	}
}

func TestHTTPMetricsGlobalAndErrors(t *testing.T) {
	m := NewHTTPMetrics()
	r := newTestEngine(m)
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/boom", nil))
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/deny", nil))

	g := m.Global()
	if g.Total != 4 || g.Status5xx != 3 || g.Status4xx != 1 {
		t.Fatalf("全局计数错误: %+v", g)
	}
	if g.Errors != 4 {
		t.Fatalf("错误数应为 4xx+5xx=4，实际 %d", g.Errors)
	}
}

func TestHTTPMetricsPercentilesMonotonic(t *testing.T) {
	m := NewHTTPMetrics()
	m.mu.Lock()
	stat := newRouteStat()
	m.routes["GET /x"] = stat
	m.mu.Unlock()

	// 100 个 10ms 请求 + 5 个 1s 请求：P50 应落在 10ms 档，P99 应被慢请求抬高。
	for i := 0; i < 100; i++ {
		m.observe("GET", "/x", 200, 10*time.Millisecond)
	}
	for i := 0; i < 5; i++ {
		m.observe("GET", "/x", 200, time.Second)
	}
	snap := m.Snapshot()[0]
	if !(snap.P50MS <= snap.P95MS && snap.P95MS <= snap.P99MS) {
		t.Fatalf("百分位必须单调: p50=%v p95=%v p99=%v", snap.P50MS, snap.P95MS, snap.P99MS)
	}
	if snap.P50MS < 9 || snap.P50MS > 11 {
		t.Fatalf("P50 应约为 10ms，实际 %v", snap.P50MS)
	}
	if snap.P99MS < 200 {
		t.Fatalf("P99 应被 1s 慢请求抬高，实际 %v", snap.P99MS)
	}
}

func TestHTTPMetricsReset(t *testing.T) {
	m := NewHTTPMetrics()
	m.observe("GET", "/a", 200, time.Millisecond)
	if m.Global().Total != 1 {
		t.Fatal("前置计数失败")
	}
	m.Reset()
	g := m.Global()
	if g.Total != 0 || g.Errors != 0 || len(m.Snapshot()) != 0 {
		t.Fatalf("Reset 未清空: %+v", g)
	}
}

func TestHTTPMetricsIsolationOnNil(t *testing.T) {
	var m *HTTPMetrics
	if got := m.Snapshot(); len(got) != 0 {
		t.Fatalf("nil Snapshot 应返回空: %+v", got)
	}
	if got := m.Global(); got.Total != 0 {
		t.Fatalf("nil Global 应为零值: %+v", got)
	}
	m.Reset() // 不应 panic
}

func TestHTTPMetricsRouteCap(t *testing.T) {
	m := NewHTTPMetrics()
	for i := 0; i < maxRouteKeys+50; i++ {
		m.observe("GET", "/r"+itoa(i), 200, time.Millisecond)
	}
	m.mu.RLock()
	n := len(m.routes)
	m.mu.RUnlock()
	if n > maxRouteKeys+1 { // +1 是 OTHER 溢出标签
		t.Fatalf("路由标签未受上限约束: %d", n)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
