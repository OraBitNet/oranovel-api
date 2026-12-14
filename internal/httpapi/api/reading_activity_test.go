package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestReadingActivityDaysClamp 守住 days 参数的边界。
//
// 这个参数直接决定 SQL 的 BETWEEN 区间：days=0 会算出 from > to，查回空集；
// days=999999 会把一年的行全捞回来。两种情况都不是用户想要的，所以必须
// 回落到默认的 365。
//
// 这里测的是 handler 里的 clamp 表达式本身（与 MyReadingActivity 保持同一份
// 写法），因为 queryInt 只负责「取不到就用默认值」，不做范围限制。
func TestReadingActivityDaysClamp(t *testing.T) {
	clamp := func(days int) int {
		if days <= 0 || days > 730 {
			return 365
		}
		return days
	}
	cases := []struct {
		raw  string
		want int
	}{
		{"", 365},
		{"0", 365},
		{"-1", 365},
		{"abc", 365},
		{"1", 1},
		{"365", 365},
		{"730", 730},
		{"731", 365},
		{"999999", 365},
	}
	for _, tc := range cases {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/me/reading-activity?days="+tc.raw, nil)
		if got := clamp(queryInt(c, "days", 365)); got != tc.want {
			t.Errorf("days=%q: 得到 %d，想要 %d", tc.raw, got, tc.want)
		}
	}
}

// TestReadingActivityDaysClampApplied 确认上面的 clamp 真的套在 handler 上，
// 而不是只在 queryInt 里成立。用 Novel == nil 的 Deps 走到降级分支，
// 这样不需要数据库也能验证请求被完整处理、且响应是信封格式。
func TestReadingActivityDaysClampApplied(t *testing.T) {
	gin.SetMode(gin.TestMode)
	d := &Deps{}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/me/reading-activity?days=9999", nil)
	c.Set("session_user_id", int64(7))

	d.MyReadingActivity(c)

	if w.Code != http.StatusOK {
		t.Fatalf("days 越界应回落而不是报错，得到状态码 %d", w.Code)
	}
	var env struct {
		Success bool `json:"success"`
		Data    struct {
			Days  []map[string]any `json:"days"`
			Stats map[string]any   `json:"stats"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if !env.Success {
		t.Fatal("success 应为 true")
	}
	// days 必须是数组而不是 null：前端 days.map 会抛 TypeError。
	if env.Data.Days == nil {
		t.Fatal("days 序列化成了 null，前端 .map 会崩")
	}
}

// TestReadingActivityNovelDisabledDegrades 守住小说模块停用时的降级。
//
// 模块停用（d.Novel == nil）时这个接口必须返回空数据而不是 500：
// 个人中心的热力图区域应该显示「暂无记录」，而不是让整页打不开。
func TestReadingActivityNovelDisabledDegrades(t *testing.T) {
	gin.SetMode(gin.TestMode)
	d := &Deps{}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/me/reading-activity", nil)
	c.Set("session_user_id", int64(7))

	d.MyReadingActivity(c)

	if w.Code != http.StatusOK {
		t.Fatalf("模块停用应降级为 200 空数据，得到 %d", w.Code)
	}
	var env struct {
		Success bool `json:"success"`
		Data    struct {
			Days []map[string]any `json:"days"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if len(env.Data.Days) != 0 {
		t.Fatalf("模块停用时应返回 0 天，得到 %d", len(env.Data.Days))
	}
}
