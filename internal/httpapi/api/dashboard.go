package api

import (
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// todoItem 是仪表盘上一项待办：count 为待处理数量；hasEntry 为 false 时
// 后台还没有对应的处理页面（只有设置页），前端只展示数字、不给链接。
type todoItem struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Count    int64  `json:"count"`
	Route    string `json:"route"`
	Query    gin.H  `json:"query"`
	HasEntry bool   `json:"has_entry"`
}

type trendDay struct {
	// Date 在按天粒度下是 YYYY-MM-DD，在按小时粒度下是当小时起点的
	// RFC3339 局部时间（YYYY-MM-DDTHH:MM，站点时区）。
	Date     string `json:"date"`
	Orders   int64  `json:"orders"`
	GmvMinor int64  `json:"gmv_minor"`
}

// 仪表盘支持的快捷区间（天）；days=1 表示“当天”，按小时分桶。
var dashboardDays = map[int64]bool{1: true, 7: true, 14: true, 30: true, 90: true}

// 仪表盘时间窗：起点（含）、终点（不含）与分桶粒度。
type dashboardWindow struct {
	start       time.Time
	end         time.Time
	granularity string // "day" 或 "hour"
	days        int64  // days 模式的回显；其他模式为 0
}

// dashboardWindowOf 解析仪表盘的时间窗参数（站点时区）：
//
//	from、to   自定义日期区间（YYYY-MM-DD，含首尾，按天分桶，最长 92 天）；
//	hours      最近 N 小时滚动窗口（1..72，按小时分桶）；
//	days       快捷区间：1 当天（按小时），7/14/30/90 按天；
//	都缺省时回落 days=7。
func dashboardWindowOf(c *gin.Context, loc *time.Location, now time.Time, todayStart time.Time) dashboardWindow {
	const maxSpanDays = 92
	day := func(s string) (time.Time, bool) {
		t, err := time.ParseInLocation("2006-01-02", s, loc)
		return t, err == nil
	}

	if from, ok1 := day(c.Query("from")); ok1 {
		if to, ok2 := day(c.Query("to")); ok2 {
			if to.Before(from) {
				from, to = to, from
			}
			if to.After(todayStart) {
				to = todayStart
			}
			start := from
			end := to.AddDate(0, 0, 1)
			if end.Sub(start) > time.Duration(maxSpanDays)*24*time.Hour {
				start = end.AddDate(0, 0, -maxSpanDays)
			}
			return dashboardWindow{start: start, end: end, granularity: "day"}
		}
	}

	if v, err := strconv.ParseInt(c.Query("hours"), 10, 64); err == nil && v >= 1 && v <= 72 {
		start := now.Add(-time.Duration(v) * time.Hour)
		return dashboardWindow{start: start, end: now, granularity: "hour"}
	}

	days := int64(7)
	if v, err := strconv.ParseInt(c.Query("days"), 10, 64); err == nil && dashboardDays[v] {
		days = v
	}
	if days == 1 {
		return dashboardWindow{start: todayStart, end: now, granularity: "hour", days: days}
	}
	start := todayStart.AddDate(0, 0, -int(days-1))
	return dashboardWindow{start: start, end: now, granularity: "day", days: days}
}

// dashboardTrend 按窗口粒度生成空桶序列；hour 桶的键是小时起点。
func dashboardTrend(w dashboardWindow, loc *time.Location) ([]trendDay, map[string]*trendDay) {
	var keys []string
	if w.granularity == "hour" {
		for b := w.start.Truncate(time.Hour); b.Before(w.end); b = b.Add(time.Hour) {
			keys = append(keys, b.In(loc).Format("2006-01-02T15:04"))
		}
	} else {
		for b := w.start; b.Before(w.end); b = b.AddDate(0, 0, 1) {
			keys = append(keys, b.In(loc).Format("2006-01-02"))
		}
	}
	trend := make([]trendDay, 0, len(keys))
	byKey := make(map[string]*trendDay, len(keys))
	for _, key := range keys {
		trend = append(trend, trendDay{Date: key})
		byKey[key] = &trend[len(trend)-1]
	}
	return trend, byKey
}

// dashboardTrendKeyOf 把一条已支付订单落到对应的趋势桶。
func dashboardTrendKeyOf(paidAt time.Time, loc *time.Location, granularity string) string {
	t := paidAt.In(loc)
	if granularity == "hour" {
		return t.Truncate(time.Hour).Format("2006-01-02T15:04")
	}
	return t.Format("2006-01-02")
}

// DashboardStats 汇总后台首页关键指标：区间新增/成交/GMV、累计数、资金指标、
// 待办与逐小时或逐日趋势。时间窗见 dashboardWindowOf；“今日”指标始终按站点
// 时区（Deps.Loc，默认 Asia/Shanghai）的当天统计，与所选区间无关。GMV 只计
// 已支付订单，以 paid_at 为准。金额一律 minor 整数，区间与今日 GMV 另给
// 十进制字符串。
func (d *Deps) DashboardStats(c *gin.Context) {
	loc := d.Loc
	if loc == nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	tomorrow := todayStart.AddDate(0, 0, 1)
	window := dashboardWindowOf(c, loc, now, todayStart)

	trend, byKey := dashboardTrend(window, loc)
	// 待办与指标都按权限裁剪：仪表盘的入口是 dashboard.view，但它不包含
	// 财务、用户或审核数据。没有对应权限点的人既不该看到数字，也不该拿到
	// 一个点进去就 403 的链接。
	can := func(perms ...string) bool { return middleware.HasPermission(c, perms...) }
	todos := make([]todoItem, 0, 3)
	if can("withdrawals.view") {
		todos = append(todos, todoItem{Key: "withdrawals", Label: "提现待审核", Route: "/payment/withdrawals", Query: gin.H{"status": "pending"}, HasEntry: true})
	}
	if can("reports.manage") {
		todos = append(todos, todoItem{Key: "reports", Label: "举报待处理", Route: "/users/reports", Query: gin.H{"status": "pending"}, HasEntry: true})
	}
	if can("users.identity") {
		todos = append(todos, todoItem{Key: "identity", Label: "实名待审核", Route: "/users/identity", Query: gin.H{"status": "todo"}, HasEntry: true})
	}
	resp := gin.H{
		"days":                      window.days,
		"granularity":               window.granularity,
		"orders_pending":            int64(0),
		"ledger_flow":               int64(0),
		"users_total":               int64(0),
		"users_today":               int64(0),
		"users_new":                 int64(0),
		"orders_today":              int64(0),
		"orders_paid":               int64(0),
		"gmv_today":                 "0.00",
		"gmv_today_minor":           int64(0),
		"gmv_range":                 "0.00",
		"gmv_range_minor":           int64(0),
		"withdrawal_pending":        "0.00",
		"withdrawal_pending_minor":  int64(0),
		"commission_credited":       "0.00",
		"commission_credited_minor": int64(0),
		"trend":                     trend,
		"todos":                     todos,
	}
	if d.DB == nil {
		httpx.OK(c, resp, "")
		return
	}

	ctx := c.Request.Context()
	db := d.DB.WithContext(ctx)

	// 用户规模属于 users.view 的可见范围；财务与订单分别归 orders.view、
	// ledger.view、withdrawals.view、commissions.view。无权限时保留零值，
	// 前端按 has() 隐藏对应卡片，数字不会因为“顺手查一下”而泄漏。
	if can("users.view") {
		var users int64
		_ = db.Table("users").Where("deleted_at IS NULL").Count(&users).Error
		resp["users_total"] = users

		// 今日与区间新增用户；今日口径固定，不随区间变化。
		var usersToday, usersNew int64
		_ = db.Table("users").Where("deleted_at IS NULL AND created_at >= ?", todayStart).Count(&usersToday).Error
		_ = db.Table("users").Where("deleted_at IS NULL AND created_at >= ? AND created_at < ?", window.start, window.end).Count(&usersNew).Error
		resp["users_today"] = usersToday
		resp["users_new"] = usersNew
	}

	if can("orders.view") {
		var pending int64
		_ = db.Table("orders").Where("status = ?", "pending").Count(&pending).Error
		resp["orders_pending"] = pending
	}

	if can("ledger.view") {
		var flows int64
		_ = db.Table("ledger_transactions").Count(&flows).Error
		resp["ledger_flow"] = flows
	}

	// 区间内已支付订单：一次查出，在 Go 里按站点时区分桶，既得到区间合计，
	// 也得到趋势（避免在 SQL 里拼时区）。
	if can("orders.view") {
		type paidOrder struct {
			PaidAt      time.Time
			AmountMinor int64
		}
		var paid []paidOrder
		_ = db.Table("orders").Select("paid_at, amount_minor").
			Where("status = ? AND paid_at >= ? AND paid_at < ?", "paid", window.start, window.end).
			Order("paid_at").Find(&paid).Error
		var ordersPaid, gmvRange int64
		for _, o := range paid {
			bucket, ok := byKey[dashboardTrendKeyOf(o.PaidAt, loc, window.granularity)]
			if !ok {
				continue
			}
			bucket.Orders++
			bucket.GmvMinor += o.AmountMinor
			ordersPaid++
			gmvRange += o.AmountMinor
		}
		resp["orders_paid"] = ordersPaid
		resp["gmv_range_minor"] = gmvRange
		resp["gmv_range"] = money.FormatDecimal(gmvRange)
		resp["trend"] = trend

		// 今日成交：独立聚合，保证自定义区间落在过去时口径仍然正确。
		var ordersToday, gmvToday int64
		_ = db.Table("orders").Where("status = ? AND paid_at >= ? AND paid_at < ?", "paid", todayStart, tomorrow).Count(&ordersToday).Error
		_ = db.Table("orders").Where("status = ? AND paid_at >= ? AND paid_at < ?", "paid", todayStart, tomorrow).Select("COALESCE(SUM(amount_minor),0)").Scan(&gmvToday).Error
		resp["orders_today"] = ordersToday
		resp["gmv_today_minor"] = gmvToday
		resp["gmv_today"] = money.FormatDecimal(gmvToday)
	}

	// 资金指标：待提现金额（withdrawals pending 的到账净额）、佣金已入账
	//（commissions credited 的原始金额加调整合计）。金额一律 minor 整数，
	//另给十进制字符串；空表时 SUM 为 NULL，用 COALESCE 兜底为 0。
	if can("withdrawals.view") {
		var withdrawalPending int64
		_ = db.Table("withdrawals").Where("status = ?", "pending").Select("COALESCE(SUM(net_minor),0)").Scan(&withdrawalPending).Error
		resp["withdrawal_pending_minor"] = withdrawalPending
		resp["withdrawal_pending"] = money.FormatDecimal(withdrawalPending)
	}
	if can("commissions.view") {
		var commissionCredited int64
		_ = db.Table("commissions").Where("status = ?", "credited").Select("COALESCE(SUM(original_amount_minor + adjustment_total_minor),0)").Scan(&commissionCredited).Error
		resp["commission_credited_minor"] = commissionCredited
		resp["commission_credited"] = money.FormatDecimal(commissionCredited)
	}

	// 待办计数：每项都是 (status, created_at) 索引上的单点计数。
	// 工单取“待接单 + 待回复”两个需管理员先动作的状态；实名沿用
	// identity 服务自己的口径，'created' 与 'manual_pending' 都算待审核。
	counts := []struct {
		key   string
		table string
		where string
		args  []any
	}{
		{"withdrawals", "withdrawals", "status = ?", []any{"pending"}},
		{"reports", "reports", "status = ?", []any{"pending"}},
		{"identity", "identity_applications", "status IN ?", []any{[]string{"created", "manual_pending"}}},
	}
	byTodo := map[string]int{}
	for i := range todos {
		byTodo[todos[i].Key] = i
	}
	for _, tc := range counts {
		idx, ok := byTodo[tc.key]
		if !ok {
			// 该待办因权限被裁掉，连计数查询都不必发。
			continue
		}
		var n int64
		if err := db.Table(tc.table).Where(tc.where, tc.args...).Count(&n).Error; err != nil {
			continue
		}
		todos[idx].Count = n
	}
	resp["todos"] = todos

	httpx.OK(c, resp, "")
}
