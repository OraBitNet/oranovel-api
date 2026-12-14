package novel

import "testing"

func TestPrepareParagraphsSplitsOnNewlines(t *testing.T) {
	ps, words := PrepareParagraphs("第一段。\r\n\r\n第二段！\n  \n第三段？")
	if len(ps) != 3 {
		t.Fatalf("应切出 3 段（空行被丢弃），实际 %d: %+v", len(ps), ps)
	}
	if ps[0].Text != "第一段。" || ps[2].Text != "第三段？" {
		t.Fatalf("段落原文被改写: %+v", ps)
	}
	if words != 9 { // 3+3+3 汉字，3 个句末标点不计
		t.Fatalf("字数 = %d，期望 9（标点不计）", words)
	}
}

func TestPrepareParagraphsDropsPunctuationOnlyLines(t *testing.T) {
	ps, _ := PrepareParagraphs("正文\n※※※\n——\n\n续")
	if len(ps) != 2 {
		t.Fatalf("纯标点段落应被丢弃，实际 %+v", ps)
	}
}

func TestParagraphHashStableAcrossPunctuationEdits(t *testing.T) {
	a, _ := PrepareParagraphs("他说：“走吧。”")
	b, _ := PrepareParagraphs("他说: 走吧")
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("各应一段: %+v / %+v", a, b)
	}
	if a[0].Hash != b[0].Hash {
		t.Fatalf("改标点不应改变 para_hash：%s != %s", a[0].Hash, b[0].Hash)
	}
}

func TestParagraphHashChangesOnTextEdit(t *testing.T) {
	a, _ := PrepareParagraphs("他说：走吧。")
	b, _ := PrepareParagraphs("他说：留下。")
	if a[0].Hash == b[0].Hash {
		t.Fatal("正文变化必须产生新 para_hash，否则段评会错位")
	}
}

func TestParagraphHashFormat(t *testing.T) {
	ps, _ := PrepareParagraphs("一二三四五")
	if len(ps[0].Hash) != 8 {
		t.Fatalf("para_hash 应为 8 位，实际 %q", ps[0].Hash)
	}
	for _, r := range ps[0].Hash {
		if !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'f') {
			t.Fatalf("para_hash 应为小写十六进制，实际 %q", ps[0].Hash)
		}
	}
}

func TestParagraphHashDistinctForDistinctText(t *testing.T) {
	a, _ := PrepareParagraphs("甲")
	b, _ := PrepareParagraphs("乙")
	if a[0].Hash == b[0].Hash {
		t.Fatal("不同正文不应撞哈希")
	}
}

func TestCountWordsMixedScript(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"   \n\t", 0},
		{"你好世界", 4},
		{"hello world", 2},
		{"第 1 章 hello", 4}, // 第 + 1 + 章 + hello = 4 个词
		{"，。！？", 0},
		{"abc123", 1},
	}
	for _, c := range cases {
		if got := CountWords(c.in); got != c.want {
			t.Errorf("CountWords(%q) = %d，期望 %d", c.in, got, c.want)
		}
	}
}

func TestMarshalRoundTrip(t *testing.T) {
	ps, _ := PrepareParagraphs("一\n二")
	raw, err := MarshalParagraphs(ps)
	if err != nil {
		t.Fatal(err)
	}
	back := UnmarshalParagraphs(raw)
	if len(back) != 2 || back[1].Text != "二" || back[0].Hash != ps[0].Hash {
		t.Fatalf("序列化往返不一致: %+v", back)
	}
	if got := UnmarshalParagraphs([]byte("not json")); got != nil {
		t.Fatalf("非法 JSON 应返回 nil，实际 %+v", got)
	}
	if raw, err := MarshalParagraphs(nil); err != nil || string(raw) != "[]" {
		t.Fatalf("nil 应序列化为空数组，实际 %s err=%v", raw, err)
	}
}

func TestPreviewParagraphs(t *testing.T) {
	ps, _ := PrepareParagraphs("一\n二\n三\n四")
	if got := PreviewParagraphs(ps, 3); len(got) != 3 {
		t.Fatalf("应截断到 3 段，实际 %d", len(got))
	}
	if got := PreviewParagraphs(ps, 10); len(got) != 4 {
		t.Fatalf("不足 n 时应全给，实际 %d", len(got))
	}
	if got := PreviewParagraphs(ps, 0); got != nil {
		t.Fatal("n<=0 应返回 nil")
	}
}

func TestAvgSubscriptionMinor(t *testing.T) {
	if got := avgSubscriptionMinor(0, 0); got != 0 {
		t.Fatalf("零字数应返回 0，实际 %d", got)
	}
	if got := avgSubscriptionMinor(1234, 1000); got != 1234 {
		t.Fatalf("应整除，实际 %d", got)
	}
	// 2000 字收到 100 分 → 千字均订 50。
	if got := avgSubscriptionMinor(100, 2000); got != 50 {
		t.Fatalf("千字均订应为 50，实际 %d", got)
	}
}
