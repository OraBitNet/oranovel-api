package novel

import "testing"

func TestBookFilterNormalize(t *testing.T) {
	cases := []struct {
		name string
		in   BookFilter
		want BookFilter
	}{
		{
			name: "全空按默认",
			in:   BookFilter{},
			want: BookFilter{Sort: SortHorse, Page: 1, PageSize: defaultPageSize},
		},
		{
			name: "非法排序回落赛马分",
			in:   BookFilter{Sort: "id; DROP TABLE novel_books"},
			want: BookFilter{Sort: SortHorse, Page: 1, PageSize: defaultPageSize},
		},
		{
			name: "PageSize 上限夹取",
			in:   BookFilter{Sort: SortLatest, PageSize: 10000},
			want: BookFilter{Sort: SortLatest, Page: 1, PageSize: maxPageSize},
		},
		{
			name: "页数至少为 1",
			in:   BookFilter{Sort: SortWords, Page: -5},
			want: BookFilter{Sort: SortWords, Page: 1, PageSize: defaultPageSize},
		},
		{
			name: "非法频道与状态被清空",
			in:   BookFilter{Channel: "unknown", Status: "broken", WordRange: "huge"},
			want: BookFilter{Sort: SortHorse, Page: 1, PageSize: defaultPageSize},
		},
		{
			name: "负数 id 归零",
			in:   BookFilter{CategoryID: -1, TagID: -3},
			want: BookFilter{Sort: SortHorse, Page: 1, PageSize: defaultPageSize},
		},
		{
			name: "作者 id 为负时归零",
			in:   BookFilter{AuthorID: -9, Sort: SortLatest},
			want: BookFilter{Sort: SortLatest, Page: 1, PageSize: defaultPageSize},
		},
		{
			name: "作者 id 为正时保留",
			in:   BookFilter{AuthorID: 42, Sort: SortLatest},
			want: BookFilter{AuthorID: 42, Sort: SortLatest, Page: 1, PageSize: defaultPageSize},
		},
	}
	for _, c := range cases {
		got := c.in
		got.normalize()
		if got != c.want {
			t.Errorf("%s: normalize() = %+v, 期望 %+v", c.name, got, c.want)
		}
	}
}

func TestOrderClauseAlwaysHasTiebreaker(t *testing.T) {
	for _, sort := range []string{SortHorse, SortLatest, SortWords, SortRating, "bogus"} {
		got := orderClause(sort)
		if len(got) < len("novel_books.id DESC") ||
			got[len(got)-len("novel_books.id DESC"):] != "novel_books.id DESC" {
			t.Errorf("排序 %q 缺少 id DESC 兜底: %q", sort, got)
		}
	}
}

func TestOrderClauseCoalescesNullablePool(t *testing.T) {
	got := orderClause(SortHorse)
	// LEFT JOIN 未命中时 pool_level 为 NULL，Postgres 的 DESC 会把 NULL 排在最前，
	// 必须用 COALESCE 兜底，否则未入池作品会霸屏首页。
	if want := "COALESCE(p.pool_level, 0) DESC"; len(got) < len(want) || got[:len(want)] != want {
		t.Fatalf("赛马分排序应以 %q 开头，实际 %q", want, got)
	}
}

func TestValidChannelAndStatus(t *testing.T) {
	for _, v := range []string{"", ChannelMale, ChannelFemale, ChannelPublish} {
		if !ValidChannel(v) {
			t.Errorf("频道 %q 应合法", v)
		}
	}
	for _, v := range []string{"male ", "MALE", "general", "1"} {
		if ValidChannel(v) {
			t.Errorf("频道 %q 应被拒绝", v)
		}
	}
	for _, v := range []string{"", StatusSerializing, StatusCompleted, StatusPaused} {
		if !ValidStatus(v) {
			t.Errorf("状态 %q 应合法", v)
		}
	}
	for _, v := range []string{"done", "publishing"} {
		if ValidStatus(v) {
			t.Errorf("状态 %q 应被拒绝", v)
		}
	}
}

func TestWordRangeLabel(t *testing.T) {
	if got := WordRangeLabel(WordRangeUnder30W); got != "30万字以下" {
		t.Errorf("got %q", got)
	}
	if got := WordRangeLabel(""); got != "全部字数" {
		t.Errorf("空区间应回落到全部字数，实际 %q", got)
	}
}
