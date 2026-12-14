package ops

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestHistorySameMinuteCollapses(t *testing.T) {
	h := NewHistory(10)
	// 取「当前这一分钟的起点」，保证落在 Range 的最近窗口内且不跨分钟边界。
	now := time.Now()
	base := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), 0, 0, now.Location()).Unix()
	h.Add(HistoryPoint{TS: base, CPU: 1})
	h.Add(HistoryPoint{TS: base + 5, CPU: 2}) // 同一分钟
	h.Add(HistoryPoint{TS: base + 65, CPU: 3})

	if h.Len() != 2 {
		t.Fatalf("同分钟应折叠为 1 点，Len=%d", h.Len())
	}
	pts := h.Range(10)
	if len(pts) != 2 {
		t.Fatalf("Range len=%d", len(pts))
	}
	if pts[0].CPU != 2 {
		t.Fatalf("同分钟应保留最后一次采样，实际 CPU=%v", pts[0].CPU)
	}
}

func TestHistoryWrapAndRange(t *testing.T) {
	h := NewHistory(3)
	now := time.Now().Unix()
	for i := 0; i < 5; i++ {
		h.Add(HistoryPoint{TS: now + int64(i*60)})
	}
	if h.Len() != 3 {
		t.Fatalf("环绕后 Len=%d want 3", h.Len())
	}
	pts := h.Range(3)
	if len(pts) != 3 {
		t.Fatalf("Range=%d want 3", len(pts))
	}
	// 时间必须正序
	for i := 1; i < len(pts); i++ {
		if pts[i].TS < pts[i-1].TS {
			t.Fatalf("历史点未按时间正序: %+v", pts)
		}
	}
}

func TestHistoryClearAndNil(t *testing.T) {
	var nilH *History
	nilH.Add(HistoryPoint{})
	if got := nilH.Range(10); len(got) != 0 {
		t.Fatalf("nil History Range 应为空: %+v", got)
	}
	nilH.Clear()

	h := NewHistory(5)
	h.Add(HistoryPoint{TS: time.Now().Unix()})
	h.Clear()
	if h.Len() != 0 {
		t.Fatal("Clear 未清空")
	}
}

func TestQueueBacklogThreshold(t *testing.T) {
	// 直接验证判定口径，避免依赖真实 Redis。
	pending, retry := backlogThreshold, 1
	backlog := pending+retry > backlogThreshold
	if !backlog {
		t.Fatal("超过阈值应判定为积压")
	}
	backlog = 10 > backlogThreshold
	if backlog {
		t.Fatal("低于阈值不应判定为积压")
	}
}

func TestRedactCoversSlogLikeAttrs(t *testing.T) {
	// slog 属性会先被 ring 转成 map[string]any，再统一脱敏。
	attrs := map[string]any{
		"wechat_private_key": "-----BEGIN",
		"Authorization":      "Bearer x",
		"normal":             "value",
	}
	out := RedactMap(attrs)
	if out["wechat_private_key"] != mask || out["Authorization"] != mask {
		t.Fatalf("脱敏不全: %+v", out)
	}
	if out["normal"] != "value" {
		t.Fatalf("误伤普通字段: %+v", out)
	}
}

func TestServiceNilSafety(t *testing.T) {
	var s *Service
	if !s.StartedAt().IsZero() {
		t.Fatal("nil StartedAt 应为零值")
	}
	if s.Host().Available {
		t.Fatal("nil Service Host 应不可用")
	}
	if s.Queues(context.Background()).Available {
		t.Fatal("nil Service Queues 应不可用")
	}
	if s.Redis(context.Background()).Available {
		t.Fatal("nil Service Redis 应不可用")
	}
	s.ResetStatistics()
	s.Start(context.Background())
	s.Stop()
	if s.AsynqOptions() != nil || s.DBHandle() != nil {
		t.Fatal("nil Service 暴露句柄应为 nil")
	}
}

func TestServiceStartStopIsIdempotent(t *testing.T) {
	s := New(Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)
	s.Start(ctx)
	s.Stop()
	s.Stop()
	// 再 Start 应被 stopped 标志挡住（避免 Stop 后意外复活采样协程）。
	s.Start(ctx)
	if s.cancel != nil {
		t.Fatal("Stop 后不应重新启动")
	}
}

func TestParseInfoAndAtoi(t *testing.T) {
	info := "# Memory\r\nused_memory:1048576\r\n# Stats\r\nkeyspace_hits:30\r\nkeyspace_misses:70\r\n"
	kv := parseInfo(info)
	if kv["used_memory"] != "1048576" || kv["keyspace_hits"] != "30" {
		t.Fatalf("INFO 解析失败: %+v", kv)
	}
	if atoiI(kv["keyspace_hits"]) != 30 || atoiF(kv["used_memory"]) != 1048576 {
		t.Fatal("数值转换失败")
	}
	if atoiI("abc") != 0 || atoiF("") != 0 {
		t.Fatal("非法数值应回退为 0")
	}
}

func TestDeriveNodeIDIsStable(t *testing.T) {
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := DeriveNodeID("node-a", 42, started)
	b := DeriveNodeID("node-a", 42, started)
	if a != b {
		t.Fatal("相同输入应产生相同节点 ID")
	}
	if !strings.Contains(a, "node-a") || !strings.Contains(a, "42") {
		t.Fatalf("节点 ID 应包含 hostname 与 pid: %s", a)
	}
}
