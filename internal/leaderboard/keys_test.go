package leaderboard

import (
	"testing"
	"time"
)

func shanghai(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("加载时区失败: %v", err)
	}
	return loc
}

func TestBucketDailyUsesSiteTimezone(t *testing.T) {
	loc := shanghai(t)
	// UTC 2026-11-14 16:30 == Asia/Shanghai 2026-11-15 00:30。
	now := time.Date(2026, 11, 14, 16, 30, 0, 0, time.UTC)
	if got := bucket(PeriodDaily, now, loc); got != "20261115" {
		t.Fatalf("日榜分桶 = %s, want 20261115（必须按站点时区切日）", got)
	}
	// 往前 31 分钟：15:59 UTC == 23:59 Asia/Shanghai，仍是 14 日。
	prev := now.Add(-31 * time.Minute)
	if got := bucket(PeriodDaily, prev, loc); got != "20261114" {
		t.Fatalf("日榜分桶 = %s, want 20261114", got)
	}
}

func TestBucketISOWeekAcrossYear(t *testing.T) {
	loc := time.UTC
	cases := []struct {
		name string
		now  time.Time
		want string
	}{
		// 2026-12-31 是周四，ISO 周属于 2026 年第 53 周。
		{"year end thursday", time.Date(2026, 12, 31, 12, 0, 0, 0, loc), "2026W53"},
		// 2027-01-01 是周五，ISO 规则归入 2026 年第 53 周。
		{"new year friday", time.Date(2027, 1, 1, 12, 0, 0, 0, loc), "2026W53"},
		// 2027-01-04 是周一，开启 2027 年第 1 周。
		{"first monday", time.Date(2027, 1, 4, 12, 0, 0, 0, loc), "2027W01"},
		// 2025-12-29 是周一，属于 2026 年第 1 周（ISO 跨年）。
		{"early start", time.Date(2025, 12, 29, 12, 0, 0, 0, loc), "2026W01"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := bucket(PeriodWeekly, c.now, loc); got != c.want {
				t.Fatalf("周分桶 = %s, want %s", got, c.want)
			}
		})
	}
}

func TestBucketMonthlyAndTotal(t *testing.T) {
	loc := shanghai(t)
	now := time.Date(2026, 11, 14, 3, 0, 0, 0, loc)
	if got := bucket(PeriodMonthly, now, loc); got != "202611" {
		t.Fatalf("月分桶 = %s, want 202611", got)
	}
	if got := bucket(PeriodTotal, now, loc); got != "all" {
		t.Fatalf("总榜分桶 = %s, want all", got)
	}
}

func TestKeyShapes(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 11, 14, 3, 0, 0, 0, loc)

	if got := seriesKey(BoardBestseller, MediaNovel, PeriodDaily, now, loc); got != "lb:bestseller:novel:daily:20261114" {
		t.Fatalf("书榜键 = %s", got)
	}
	if got := fanSeriesKey(MediaNovel, 77, PeriodWeekly, now, loc); got != "lb:fan:series:novel:77:weekly:2026W46" {
		t.Fatalf("单书粉丝榜键 = %s", got)
	}
	if got := readersKey(MediaNovel, 8, 99, PeriodMonthly, now, loc); got != "lb:rt:readers:monthly:novel:8:99:202611" {
		t.Fatalf("追读读者键 = %s", got)
	}
	if got := tmpKey("lb:rising:novel:daily:20261114", "r1"); got != "lb:rising:novel:daily:20261114:tmp:r1" {
		t.Fatalf("临时键 = %s", got)
	}

	// allSeriesKeys 必须覆盖四个周期且互不相同。
	keys := allSeriesKeys(BoardFan, MediaAll, now, loc)
	if len(keys) != 4 {
		t.Fatalf("四周期键数量 = %d", len(keys))
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			t.Fatalf("键重复: %s", k)
		}
		seen[k] = true
	}
}

func TestTTLBoundaries(t *testing.T) {
	if TTLFor(PeriodDaily) >= TTLFor(PeriodWeekly) ||
		TTLFor(PeriodWeekly) >= TTLFor(PeriodMonthly) ||
		TTLFor(PeriodMonthly) >= TTLFor(PeriodTotal) {
		t.Fatal("TTL 必须随周期递增")
	}
	// 日榜的 TTL 必须长于一天，否则跨时区边界会提前丢数据。
	if TTLFor(PeriodDaily) < 48*time.Hour {
		t.Fatalf("日榜 TTL = %v，至少 48h", TTLFor(PeriodDaily))
	}
}

func TestQueryNormalize(t *testing.T) {
	cases := []struct {
		name string
		in   Query
		want Query
	}{
		{
			name: "非法值回落默认",
			in:   Query{Board: "nope", Media: "nope", Period: "nope", Limit: -3},
			want: Query{Board: BoardBestseller, Media: MediaNovel, Period: PeriodDaily, Limit: DefaultLimit},
		},
		{
			name: "上限夹紧",
			in:   Query{Board: BoardBestseller, Media: MediaNovel, Period: PeriodDaily, Limit: 9999},
			want: Query{Board: BoardBestseller, Media: MediaNovel, Period: PeriodDaily, Limit: maxLimit},
		},
		{
			name: "全站粉丝榜把品类归一为 all",
			in:   Query{Board: BoardFan, Media: MediaNovel, Period: PeriodTotal, Limit: 10},
			want: Query{Board: BoardFan, Media: MediaAll, Period: PeriodTotal, Limit: 10},
		},
		{
			name: "单书粉丝榜保留品类",
			in:   Query{Board: BoardFan, Media: MediaNovel, Period: PeriodDaily, Limit: 10, SeriesID: 7},
			want: Query{Board: BoardFan, Media: MediaNovel, Period: PeriodDaily, Limit: 10, SeriesID: 7},
		},
		{
			name: "非粉丝榜不接受 all",
			in:   Query{Board: BoardRising, Media: MediaAll, Period: PeriodDaily, Limit: 10},
			want: Query{Board: BoardRising, Media: MediaNovel, Period: PeriodDaily, Limit: 10},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.in.Normalize(); got != c.want {
				t.Fatalf("Normalize() = %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestBoardMetadata(t *testing.T) {
	seen := map[Board]bool{}
	for _, b := range Boards {
		if b == "" || BoardLabel(b) == string(b) || BoardHint(b) == "" {
			t.Fatalf("榜单 %q 缺少中文名或口径说明", b)
		}
		if seen[b] {
			t.Fatalf("榜单重复: %s", b)
		}
		seen[b] = true
	}
	if len(Boards) != 6 {
		t.Fatalf("核心榜单应为 6 个，实际 %d", len(Boards))
	}
	for _, p := range Periods {
		if PeriodLabel(p) == string(p) {
			t.Fatalf("周期 %q 缺少中文名", p)
		}
	}
	for _, m := range Medias {
		if MediaLabel(m) == string(m) {
			t.Fatalf("品类 %q 缺少中文名", m)
		}
	}
}
