package novel

import "testing"

// 统计口径的核心是整数基点与 0 分母；这些函数被多个查询复用，
// 单测直接钉住边界行为，避免日后「顺手」改成浮点。

func TestRatioBP(t *testing.T) {
	cases := []struct {
		name     string
		num, den int64
		want     int64
	}{
		{"零分母", 5, 0, 0},
		{"负分母", 5, -1, 0},
		{"零分子", 0, 10, 0},
		{"半数", 5, 10, 5000},
		{"全量", 10, 10, 10000},
		{"分子大于分母时截断", 12, 10, 10000},
		{"三分之一", 1, 3, 3333},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ratioBP(c.num, c.den); got != c.want {
				t.Fatalf("ratioBP(%d,%d)=%d，期望 %d", c.num, c.den, got, c.want)
			}
		})
	}
}

func TestDaysWindow(t *testing.T) {
	cases := map[int]int{0: 30, -5: 30, 7: 7, 14: 14, 30: 30, 366: 366, 999: 30}
	for in, want := range cases {
		if got := daysWindow(in); got != want {
			t.Fatalf("daysWindow(%d)=%d，期望 %d", in, got, want)
		}
	}
}

func TestParseTrafficField(t *testing.T) {
	book, ch, kind, ok := parseTrafficField("42:home:imp")
	if !ok || book != 42 || ch != TrafficHome || kind != "imp" {
		t.Fatalf("解析失败: %d %q %q %v", book, ch, kind, ok)
	}
	if _, _, _, ok := parseTrafficField("42:unknown:xyz"); ok {
		t.Fatal("未知类型不应解析成功")
	}
	if _, _, _, ok := parseTrafficField("bad:home:imp"); ok {
		t.Fatal("非法 id 不应解析成功")
	}
	// 未知渠道按 direct 归一，而不是整条丢弃：宁可少一个来源，也不丢曝光。
	if _, ch, _, ok := parseTrafficField("42:weird:clk"); !ok || ch != TrafficDirect {
		t.Fatalf("未知渠道应归为 direct，实际 %q/%v", ch, ok)
	}
}

func TestSplitLast(t *testing.T) {
	// 从右往左切：最后一段永远是最右边那段，其余内容留在第一段里。
	got := splitLast("a:b:c", ':', 2)
	if len(got) != 2 || got[0] != "a:b" || got[1] != "c" {
		t.Fatalf("splitLast 结果错误: %#v", got)
	}
	got = splitLast("abc", ':', 3)
	if len(got) != 1 || got[0] != "abc" {
		t.Fatalf("无分隔符时应原样返回: %#v", got)
	}
}

func TestTrafficChannelOf(t *testing.T) {
	site := "https://example.com"
	cases := []struct {
		name, src, referer, want string
	}{
		{"显式 src 优先", "search", "https://example.com/forum/t/1", TrafficSearch},
		{"无来源", "", "", TrafficDirect},
		{"首页", "", site + "/", TrafficHome},
		{"书库", "", site + "/books?page=2", TrafficLibrary},
		{"搜索", "", site + "/search?q=x", TrafficSearch},
		{"榜单", "", site + "/leaderboards", TrafficLeaderboard},
		{"站外", "", "https://other.example/x", TrafficExternal},
		{"相对地址", "", "/books/1", TrafficLibrary},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := TrafficChannelOf(c.src, c.referer, site); got != c.want {
				t.Fatalf("TrafficChannelOf=%q，期望 %q", got, c.want)
			}
		})
	}
}

func TestNormalizeTrafficChannel(t *testing.T) {
	for _, ch := range []string{TrafficHome, TrafficLibrary, TrafficSearch, TrafficLeaderboard,
		TrafficShelf, TrafficCircle, TrafficExternal} {
		if got := NormalizeTrafficChannel(ch); got != ch {
			t.Fatalf("%q 应保持不变，实际 %q", ch, got)
		}
	}
	if got := NormalizeTrafficChannel("nope"); got != TrafficDirect {
		t.Fatalf("未知渠道应归为 direct，实际 %q", got)
	}
}

func TestClampProgressBP(t *testing.T) {
	cases := map[int]int{-20: 0, 0: 0, 5000: 5000, 10000: 10000, 12000: 10000}
	for in, want := range cases {
		if got := clampProgressBP(in); got != want {
			t.Fatalf("clampProgressBP(%d)=%d，期望 %d", in, got, want)
		}
	}
}

func TestStudioChapterPageCount(t *testing.T) {
	cases := []struct {
		total int64
		size  int
		want  int
	}{
		{0, 20, 1},
		{1, 20, 1},
		{20, 20, 1},
		{21, 20, 2},
		{100, 0, 5},
	}
	for _, c := range cases {
		if got := StudioChapterPageCount(c.total, c.size); got != c.want {
			t.Fatalf("StudioChapterPageCount(%d,%d)=%d，期望 %d", c.total, c.size, got, c.want)
		}
	}
}
