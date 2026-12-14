package ops

import (
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRingCapacityAndOrder(t *testing.T) {
	r := NewRing(3)
	log := slog.New(r)
	for i := 1; i <= 5; i++ {
		log.Info("msg", "i", i)
	}
	if r.Len() != 3 {
		t.Fatalf("Len=%d want 3", r.Len())
	}
	items, total := r.Query(RingQuery{Limit: 10})
	if total != 3 || len(items) != 3 {
		t.Fatalf("total=%d len=%d want 3/3", total, len(items))
	}
	// 最新在前：i=5,4,3
	for idx, want := range []int{5, 4, 3} {
		if got := items[idx].Attrs["i"]; got != int64(want) {
			t.Fatalf("items[%d].i=%v want %d", idx, got, want)
		}
	}
}

func TestRingLevelFilter(t *testing.T) {
	r := NewRing(10)
	r.SetLevel(slog.LevelDebug) // 默认 Info 会丢弃 debug，这里放开以验证各级别都能入环
	log := slog.New(r)
	log.Debug("d")
	log.Info("i")
	log.Warn("w")
	log.Error("e")

	items, total := r.Query(RingQuery{Level: "warn"})
	if total != 2 {
		t.Fatalf("warn 及以上应有 2 条，实际 %d", total)
	}
	for _, it := range items {
		if parseLevel(it.Level) < slog.LevelWarn {
			t.Fatalf("过滤泄漏低级别记录: %s", it.Level)
		}
	}

	counts := r.LevelCounts()
	if counts["debug"] != 1 || counts["info"] != 1 || counts["warn"] != 1 || counts["error"] != 1 {
		t.Fatalf("LevelCounts=%v", counts)
	}
}

func TestRingRequestIDAndKeyword(t *testing.T) {
	r := NewRing(10)
	log := slog.New(r)
	log.Info("数据库已连接", "request_id", "req-abc", "server", "PostgreSQL 16")
	log.Info("其他", "request_id", "req-xyz")

	items, total := r.Query(RingQuery{RequestID: "req-abc"})
	if total != 1 || items[0].RequestID != "req-abc" {
		t.Fatalf("request_id 过滤失败: %+v", items)
	}

	items, total = r.Query(RingQuery{Keyword: "postgresql"})
	if total != 1 || !strings.Contains(items[0].Message, "数据库") {
		t.Fatalf("关键词（大小写不敏感、命中属性值）失败: %+v", items)
	}
}

func TestRingTimeRangeAndPaging(t *testing.T) {
	r := NewRing(20)
	l := slog.New(r)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		l.LogAttrs(nil, slog.LevelInfo, "entry", slog.Int("n", i))
	}
	page1, total := r.Query(RingQuery{Limit: 4, Offset: 0})
	page2, _ := r.Query(RingQuery{Limit: 4, Offset: 4})
	if total != 10 || len(page1) != 4 || len(page2) != 4 {
		t.Fatalf("分页失败 total=%d p1=%d p2=%d", total, len(page1), len(page2))
	}
	if page1[0].Attrs["n"] == page2[0].Attrs["n"] {
		t.Fatal("两页返回了相同记录")
	}

	// 时间范围：手工写入带时间戳的记录。
	r2 := NewRing(10)
	for i := 0; i < 5; i++ {
		_ = r2.Handle(nil, slog.NewRecord(base.Add(time.Duration(i)*time.Minute),
			slog.LevelInfo, "t", 0))
	}
	got, n := r2.Query(RingQuery{From: base.Add(2 * time.Minute), To: base.Add(3 * time.Minute)})
	if n != 2 {
		t.Fatalf("时间范围应有 2 条，实际 %d", n)
	}
	for _, e := range got {
		if e.Time.Before(base.Add(2*time.Minute)) || e.Time.After(base.Add(3*time.Minute)) {
			t.Fatalf("时间范围泄漏: %v", e.Time)
		}
	}
}

func TestRingGetBySeq(t *testing.T) {
	r := NewRing(5)
	l := slog.New(r)
	l.Info("one")
	l.Info("two")
	items, _ := r.Query(RingQuery{Limit: 10})
	if len(items) < 2 {
		t.Fatal("expected 2 entries")
	}
	got, ok := r.Get(items[0].Seq)
	if !ok || got.Seq != items[0].Seq {
		t.Fatalf("Get(%d) ok=%v got=%+v", items[0].Seq, ok, got)
	}
	if _, ok := r.Get(-1); ok {
		t.Fatal("不存在的 seq 应返回 false")
	}
}

func TestRingConcurrentWriteAndRead(t *testing.T) {
	r := NewRing(1000)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			l := slog.New(r)
			for i := 0; i < 200; i++ {
				l.Info("concurrent", "w", id, "i", i)
			}
		}(w)
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			default:
				_, _ = r.Query(RingQuery{Limit: 50})
				_ = r.LevelCounts()
			}
		}
	}()
	wg.Wait()
	close(done)
	if r.Len() != 1000 {
		t.Fatalf("并发后 Len=%d want 1000", r.Len())
	}
}

func TestRingWithAttrsAndGroup(t *testing.T) {
	r := NewRing(10)
	l := slog.New(r).With("component", "worker")
	l.Info("job done", "count", 3)
	items, _ := r.Query(RingQuery{})
	if len(items) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(items))
	}
	if items[0].Attrs["component"] != "worker" {
		t.Fatalf("WithAttrs 属性丢失: %+v", items[0].Attrs)
	}
	if items[0].Attrs["count"] != int64(3) {
		t.Fatalf("记录属性丢失: %+v", items[0].Attrs)
	}
}

func TestMultiHandlerFanout(t *testing.T) {
	a := NewRing(10)
	b := NewRing(10)
	l := slog.New(NewMultiHandler(a, b))
	l.Warn("fanout")
	if a.Len() != 1 || b.Len() != 1 {
		t.Fatalf("multi handler 未同时写入: a=%d b=%d", a.Len(), b.Len())
	}
}

func TestRingLevelThreshold(t *testing.T) {
	r := NewRing(10)
	r.SetLevel(slog.LevelWarn)
	l := slog.New(r)
	l.Info("dropped")
	l.Error("kept")
	items, total := r.Query(RingQuery{})
	if total != 1 || items[0].Level != "error" {
		t.Fatalf("级别阈值未生效: total=%d items=%+v", total, items)
	}
}

func TestRingCapacityClamp(t *testing.T) {
	if got := NewRing(MaxRingCapacity + 1000).Capacity(); got != MaxRingCapacity {
		t.Fatalf("容量未夹取: %d", got)
	}
	if got := NewRing(0).Capacity(); got != 5000 {
		t.Fatalf("默认容量错误: %d", got)
	}
}
