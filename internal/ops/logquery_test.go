package ops

import (
	"strings"
	"testing"
	"time"
)

func TestNormalizeLogFilterDefaults(t *testing.T) {
	f := normalizeLogFilter(LogFilter{})
	if f.Page != 1 || f.PageSize != 20 {
		t.Fatalf("默认分页错误: %+v", f)
	}
	f = normalizeLogFilter(LogFilter{Page: -5, PageSize: 9999})
	if f.Page != 1 || f.PageSize != 100 {
		t.Fatalf("分页夹取错误: %+v", f)
	}
	f = normalizeLogFilter(LogFilter{Severity: "trace"})
	if f.Severity != "" {
		t.Fatalf("非法级别应被清空: %q", f.Severity)
	}
}

func TestNormalizeLogFilterRangeCap(t *testing.T) {
	to := time.Now()
	from := to.Add(-90 * 24 * time.Hour)
	f := normalizeLogFilter(LogFilter{From: from, To: to})
	if to.Sub(f.From) > maxLogRange+time.Second {
		t.Fatalf("时间跨度未受限: %v", to.Sub(f.From))
	}
}

func TestValidCategory(t *testing.T) {
	for _, c := range []string{"operation", "security", "system", "task", "financial"} {
		if !ValidCategory(c) {
			t.Fatalf("%s 应是合法分类", c)
		}
	}
	for _, c := range []string{"", "unknown", "OPERATION"} {
		if ValidCategory(c) {
			t.Fatalf("%q 不应是合法分类", c)
		}
	}
}

func TestCleanupRejectsForbiddenCategory(t *testing.T) {
	c := NewCleaner(nil)
	for _, cat := range []string{CategoryFinancial, CategorySystem, CategoryTask} {
		_, err := c.Clean(nil, cat, time.Now().Add(-time.Hour), true)
		if err != ErrCleanupForbidden {
			t.Fatalf("%s 应被拒绝清理，实际 err=%v", cat, err)
		}
	}
}

func TestCleanupRequiresBefore(t *testing.T) {
	c := NewCleaner(nil)
	if _, err := c.Clean(nil, CleanupOperation, time.Time{}, true); err != ErrCleanupNeedsBefore {
		t.Fatalf("缺少 cutoff 应报错，实际 %v", err)
	}
}

func TestCleanupRejectsFutureCutoff(t *testing.T) {
	c := NewCleaner(nil)
	_, err := c.Clean(nil, CleanupOperation, time.Now().Add(time.Hour), true)
	if err != ErrCleanupFutureCutoff {
		t.Fatalf("未来 cutoff 应返回 ErrCleanupFutureCutoff，实际 %v", err)
	}
}

func TestCleanupWithNilDBIsNoop(t *testing.T) {
	c := NewCleaner(nil)
	res, err := c.Clean(nil, CleanupOperation, time.Now().Add(-time.Hour), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 0 || res.Batches != 0 {
		t.Fatalf("nil DB 应零副作用: %+v", res)
	}
	if res.Before == "" {
		t.Fatal("Before 应被填充")
	}
}

func TestLogQuerierNilSafety(t *testing.T) {
	var q *LogQuerier
	page, err := q.Query(nil, LogFilter{})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("nil querier 应返回空页: %v %v", page, err)
	}
	if _, _, err := q.Get(nil, "", "1"); err != ErrCategoryRequired {
		t.Fatalf("缺少分类应报错: %v", err)
	}
	if _, err := q.Statistics(nil, time.Now()); err != nil {
		t.Fatalf("nil querier Statistics 不应报错: %v", err)
	}
}

func TestLogQuerierSystemFromRing(t *testing.T) {
	r := NewRing(50)
	q := NewLogQuerier(nil, r, nil)
	logRing := r
	for _, lvl := range []string{"info", "warn", "error"} {
		_ = logRing.Handle(nil, newRecord(lvl, "msg-"+lvl))
	}
	page, err := q.Query(nil, LogFilter{Category: CategorySystem, Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 3 || len(page.Items) != 3 {
		t.Fatalf("内存环查询失败: total=%d items=%d", page.Total, len(page.Items))
	}
	if page.Items[0].Category != CategorySystem || page.Items[0].Source != "process_ring" {
		t.Fatalf("返回项字段错误: %+v", page.Items[0])
	}

	// 级别过滤
	page, _ = q.Query(nil, LogFilter{Category: CategorySystem, Severity: "error"})
	if page.Total != 1 {
		t.Fatalf("级别过滤失败: %d", page.Total)
	}

	// 详情
	item, ok, err := q.Get(nil, CategorySystem, page.Items[0].ID)
	if err != nil || !ok || item.Category != CategorySystem {
		t.Fatalf("详情读取失败: %+v %v %v", item, ok, err)
	}
}

func TestLogQuerierFinancialSummary(t *testing.T) {
	if got := financialSummary("purchase", "20260101000001", "12345"); !strings.Contains(got, "purchase") ||
		!strings.Contains(got, "20260101000001") || !strings.Contains(got, "12345") {
		t.Fatalf("资金摘要缺少关键信息: %s", got)
	}
	if got := auditSummary("novel.book.update", "novel_book", "7"); got != "novel.book.update → novel_book#7" {
		t.Fatalf("审计摘要格式错误: %s", got)
	}
}
