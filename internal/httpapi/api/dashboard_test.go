package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// dashboardStatsFor 以站点时区上海发起一次无 DB 的仪表盘请求。
func dashboardStatsFor(t *testing.T, query string) (int64, string, []string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/admin/dashboard"+query, nil)
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load loc: %v", err)
	}
	d := Deps{Loc: loc}
	d.DashboardStats(c)

	if w.Code != 200 {
		t.Fatalf("query %q: status %d", query, w.Code)
	}
	var env struct {
		Success bool `json:"success"`
		Data    struct {
			Days        int64  `json:"days"`
			Granularity string `json:"granularity"`
			Trend       []struct {
				Date string `json:"date"`
			} `json:"trend"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("query %q: decode: %v", query, err)
	}
	if !env.Success {
		t.Fatalf("query %q: success=false", query)
	}
	dates := make([]string, 0, len(env.Data.Trend))
	for _, day := range env.Data.Trend {
		dates = append(dates, day.Date)
	}
	return env.Data.Days, env.Data.Granularity, dates
}

func TestDashboardStatsWindowsWithoutDB(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Now().In(loc)
	today := now.Format("2006-01-02")

	t.Run("days 默认与快捷区间", func(t *testing.T) {
		for _, tc := range []struct {
			query  string
			want   int64
			bucket int
		}{
			{query: "", want: 7, bucket: 7},
			{query: "?days=7", want: 7, bucket: 7},
			{query: "?days=14", want: 14, bucket: 14},
			{query: "?days=30", want: 30, bucket: 30},
			{query: "?days=90", want: 90, bucket: 90},
			{query: "?days=14x", want: 7, bucket: 7},
		} {
			days, granularity, dates := dashboardStatsFor(t, tc.query)
			if days != tc.want || granularity != "day" || len(dates) != tc.bucket {
				t.Fatalf("query %q: days=%d granularity=%s buckets=%d", tc.query, days, granularity, len(dates))
			}
			if last := dates[len(dates)-1]; last != today {
				t.Fatalf("query %q: last day %s, want today %s", tc.query, last, today)
			}
		}
	})

	t.Run("days=1 当天按小时分桶", func(t *testing.T) {
		days, granularity, dates := dashboardStatsFor(t, "?days=1")
		if days != 1 || granularity != "hour" {
			t.Fatalf("days=%d granularity=%s", days, granularity)
		}
		if len(dates) == 0 {
			t.Fatal("no hourly buckets")
		}
		for _, key := range dates {
			if !strings.HasPrefix(key, today+"T") {
				t.Fatalf("bucket %q not in today", key)
			}
		}
	})

	t.Run("hours 滚动窗口按小时分桶", func(t *testing.T) {
		_, granularity, dates := dashboardStatsFor(t, "?hours=24")
		if granularity != "hour" {
			t.Fatalf("granularity=%s", granularity)
		}
		// 起点整点截断后桶数在 24 到 25 之间。
		if len(dates) < 24 || len(dates) > 25 {
			t.Fatalf("hourly buckets = %d", len(dates))
		}
	})

	t.Run("hours 越界回落 7 天按天", func(t *testing.T) {
		days, granularity, dates := dashboardStatsFor(t, "?hours=999")
		if days != 7 || granularity != "day" || len(dates) != 7 {
			t.Fatalf("days=%d granularity=%s buckets=%d", days, granularity, len(dates))
		}
	})

	t.Run("from/to 自定义区间按天分桶", func(t *testing.T) {
		from := now.AddDate(0, 0, -6).Format("2006-01-02")
		to := now.AddDate(0, 0, -2).Format("2006-01-02")
		days, granularity, dates := dashboardStatsFor(t, "?from="+from+"&to="+to)
		if days != 0 || granularity != "day" || len(dates) != 5 {
			t.Fatalf("days=%d granularity=%s buckets=%d", days, granularity, len(dates))
		}
		if dates[0] != from || dates[len(dates)-1] != to {
			t.Fatalf("range = %s..%s, want %s..%s", dates[0], dates[len(dates)-1], from, to)
		}
	})

	t.Run("from/to 反转与截断", func(t *testing.T) {
		from := now.AddDate(0, 0, -2).Format("2006-01-02")
		to := now.AddDate(0, 0, -4).Format("2006-01-02")
		_, _, dates := dashboardStatsFor(t, "?from="+from+"&to="+to)
		if len(dates) != 3 || dates[0] != to || dates[len(dates)-1] != from {
			t.Fatalf("swapped range = %v", dates)
		}
		// 终点在未来时截到今天。
		_, _, dates = dashboardStatsFor(t, "?from="+from+"&to=2099-01-01")
		if len(dates) != 3 || dates[len(dates)-1] != today {
			t.Fatalf("clamped range = %v, want end %s", dates, today)
		}
	})

	t.Run("from 缺 to 落回 days=7", func(t *testing.T) {
		days, granularity, dates := dashboardStatsFor(t, "?to="+today)
		if days != 7 || granularity != "day" || len(dates) != 7 {
			t.Fatalf("days=%d granularity=%s buckets=%d", days, granularity, len(dates))
		}
	})
}
