package novel

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// 章节列表分页的纯逻辑：筛选归一化与分页边界。
//
// 这里断言的是 ListChaptersPage 在拼 SQL 之前对输入做的收敛——
// 它决定了哪些非法的 status/audit_status 会退化为「不过滤」，
// 以及 page_size 的上限。SQL 本身由集成测试覆盖。

func TestChapterQueryNormalizeWhitelist(t *testing.T) {
	cases := []struct {
		name string
		in   ChapterQuery
		want ChapterQuery
	}{
		{
			name: "全空按默认",
			in:   ChapterQuery{BookID: 1},
			want: ChapterQuery{BookID: 1, Page: 1, PageSize: chapterListDefaultSize},
		},
		{
			name: "合法筛选保留",
			in:   ChapterQuery{BookID: 1, Status: ChapterPublished, AuditStatus: AuditPending, Keyword: "请假"},
			want: ChapterQuery{BookID: 1, Status: ChapterPublished, AuditStatus: AuditPending,
				Keyword: "请假", Page: 1, PageSize: chapterListDefaultSize},
		},
		{
			name: "非法 status 退化为不限",
			in:   ChapterQuery{BookID: 1, Status: "deleted"},
			want: ChapterQuery{BookID: 1, Page: 1, PageSize: chapterListDefaultSize},
		},
		{
			name: "非法 audit_status 退化为不限",
			in:   ChapterQuery{BookID: 1, AuditStatus: "approved'; DROP TABLE novel_chapters;--"},
			want: ChapterQuery{BookID: 1, Page: 1, PageSize: chapterListDefaultSize},
		},
		{
			name: "page_size 上限夹取",
			in:   ChapterQuery{BookID: 1, PageSize: 100000},
			want: ChapterQuery{BookID: 1, Page: 1, PageSize: chapterListMaxSize},
		},
		{
			name: "负数页码归 1",
			in:   ChapterQuery{BookID: 1, Page: -3},
			want: ChapterQuery{BookID: 1, Page: 1, PageSize: chapterListDefaultSize},
		},
		{
			name: "关键词 trim 且按字符截断",
			in:   ChapterQuery{BookID: 1, Keyword: "  " + strings.Repeat("长", 100) + "  "},
			want: ChapterQuery{BookID: 1, Page: 1, PageSize: chapterListDefaultSize,
				Keyword: strings.Repeat("长", chapterKeywordMaxRunes)},
		},
	}
	for _, c := range cases {
		got := c.in
		got.normalize()
		if got.Status != c.want.Status || got.AuditStatus != c.want.AuditStatus ||
			got.Page != c.want.Page || got.PageSize != c.want.PageSize {
			t.Errorf("%s: normalize() = %+v，期望 %+v", c.name, got, c.want)
		}
		// 关键词按字符截断；同时必须是合法 UTF-8（按字节切会把汉字劈开）。
		if len([]rune(got.Keyword)) > chapterKeywordMaxRunes {
			t.Errorf("%s: 关键词字符数 %d 超过上限", c.name, len([]rune(got.Keyword)))
		}
		if !utf8.ValidString(got.Keyword) {
			t.Errorf("%s: 关键词不是合法 UTF-8: %q", c.name, got.Keyword)
		}
		if got.Keyword != strings.TrimSpace(got.Keyword) {
			t.Errorf("%s: 关键词未 trim: %q", c.name, got.Keyword)
		}
		if c.want.Keyword != "" {
			if got.Keyword != c.want.Keyword {
				t.Errorf("%s: 关键词 = %q，期望 %q", c.name, got.Keyword, c.want.Keyword)
			}
		}
	}
}

func TestChapterListColumnsExcludeBodyText(t *testing.T) {
	// 列表投影绝不能「直接选取」大文本列，也不能通过大文本列做表达式——
	// has_pending 一度写成 pending_content_text <> ''，会触碰 TOAST（实测
	// buffer 读取从 4 涨到 89）。现在改用 audit_status，这里把它钉住。
	raw := strings.NewReplacer("\n", " ", "\t", " ").Replace(chapterListColumns)
	fields := strings.Split(raw, ",")
	for _, f := range fields {
		name := strings.TrimSpace(f)
		if i := strings.Index(strings.ToUpper(name), " AS "); i >= 0 {
			name = strings.TrimSpace(name[:i])
		}
		switch name {
		case "content_text", "paragraphs_json", "pending_content_text", "*":
			t.Fatalf("列表投影不应直接选取 %q：%s", name, chapterListColumns)
		}
		// 字段表达式里也不能出现任何大文本列（含 <> '' 这类判空）。
		for _, banned := range []string{"content_text", "paragraphs_json", "pending_content_text"} {
			if strings.Contains(name, banned) {
				t.Fatalf("列表投影的表达式不应引用 %q：%s", banned, name)
			}
		}
	}
	// 必须带上一行的识别列与标签列，否则表格渲染不了。
	for _, want := range []string{"id", "chapter_no", "title", "word_count", "status", "audit_status", "has_pending"} {
		if !strings.Contains(chapterListColumns, want) {
			t.Fatalf("列表投影缺少 %q：%s", want, chapterListColumns)
		}
	}
}

func TestListChaptersPageRejectsInvalidBook(t *testing.T) {
	// 未装配 DB 也不应 panic：非法 book 在触库之前就被拒绝。
	s := &Service{}
	if _, _, err := s.ListChaptersPage(nil, ChapterQuery{BookID: 0}); err == nil {
		t.Fatal("book_id=0 应被拒绝")
	}
}
