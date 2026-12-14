package novel

import (
	"strings"
	"testing"
)

// 段评的服务端辅助逻辑：原句反查、可见性、图片地址白名单、para_hash 校验。

func TestParagraphTextByHash(t *testing.T) {
	paras, _ := PrepareParagraphs(strings.Join([]string{
		"第一段正文，带标点。",
		"第二段正文！",
		"",
		"第三段正文？",
	}, "\n"))
	if len(paras) != 3 {
		t.Fatalf("应切出 3 段，实际 %d", len(paras))
	}

	got, ok := ParagraphTextByHash(paras, paras[1].Hash)
	if !ok || got != "第二段正文！" {
		t.Fatalf("按 hash 反查失败：ok=%v text=%q", ok, got)
	}

	// 空 hash = 整章章评，合法但原句为空。
	if got, ok := ParagraphTextByHash(paras, ""); !ok || got != "" {
		t.Fatalf("空 hash 应合法且原句为空，实际 ok=%v text=%q", ok, got)
	}

	// 未知 hash 必须失败，而不是返回一个近似段落。
	if _, ok := ParagraphTextByHash(paras, "deadbeef"); ok {
		t.Fatal("未知 hash 不应命中任何段落")
	}
}

func TestParagraphTextSurvivesPunctuationEdits(t *testing.T) {
	before, _ := PrepareParagraphs("他抬头看见月亮。")
	// 作者只改标点与空格，正文语义不变。
	after, _ := PrepareParagraphs("他抬头  看见月亮！")
	if len(before) != 1 || len(after) != 1 {
		t.Fatal("测试数据应各只有一段")
	}
	if before[0].Hash != after[0].Hash {
		t.Fatalf("标点变化不应改变 para_hash：%s != %s", before[0].Hash, after[0].Hash)
	}
	// 但原句快照用的是新正文，段评悬浮时展示的应当是作者当前版本的句子。
	if got, _ := ParagraphTextByHash(after, before[0].Hash); got != "他抬头  看见月亮！" {
		t.Fatalf("反查应返回当前正文，实际 %q", got)
	}
}

func TestTruncateParaSnippet(t *testing.T) {
	long := strings.Repeat("字", 200)
	got := TruncateParaSnippet(long)
	if n := len([]rune(got)); n != maxParaSnippetRunes {
		t.Fatalf("应截断到 %d 个字符，实际 %d", maxParaSnippetRunes, n)
	}
	if strings.ContainsRune(got, '�') {
		t.Fatal("截断不应把多字节字符切成乱码")
	}
	// 短句保持原样，首尾空白被去掉。
	if got := TruncateParaSnippet("  很短的一句  "); got != "很短的一句" {
		t.Fatalf("短句应去空白后原样返回，实际 %q", got)
	}
}

func TestCommentVisibleTo(t *testing.T) {
	cases := []struct {
		name          string
		mode          string
		viewer, owner int64
		want          bool
	}{
		{"public 对访客可见", CommentPublic, 0, 100, true},
		{"public 对他人可见", CommentPublic, 200, 100, true},
		{"空模式按公开处理", "", 200, 100, true},
		{"影子评论仅本人可见", CommentShadowHidden, 100, 100, true},
		{"影子评论对他人隐藏", CommentShadowHidden, 200, 100, false},
		{"影子评论对访客隐藏", CommentShadowHidden, 0, 100, false},
		{"blocked 对本人也不可见", CommentBlocked, 100, 100, false},
		{"未知模式失败关闭", "weird", 100, 100, false},
	}
	for _, c := range cases {
		if got := CommentVisibleTo(c.mode, c.viewer, c.owner); got != c.want {
			t.Errorf("%s: CommentVisibleTo(%q,%d,%d)=%v，期望 %v",
				c.name, c.mode, c.viewer, c.owner, got, c.want)
		}
	}
}

func TestValidCommentImageURL(t *testing.T) {
	ok := []string{
		"",
		"https://cdn.example.com/emoji/haha.gif",
		"http://cdn.example.com/a.png",
		"HTTPS://CDN.EXAMPLE.COM/a.png",
	}
	for _, v := range ok {
		if !ValidCommentImageURL(v) {
			t.Errorf("应接受 %q", v)
		}
	}
	bad := []string{
		"javascript:alert(1)",
		"data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=",
		"file:///etc/passwd",
		"//cdn.example.com/a.png", // 缺协议
		"/relative/path.png",
		"https://",
	}
	for _, v := range bad {
		if ValidCommentImageURL(v) {
			t.Errorf("应拒绝 %q", v)
		}
	}
}

func TestNormalizeParaHash(t *testing.T) {
	if v, ok := NormalizeParaHash(""); !ok || v != "" {
		t.Fatalf("空值应合法（整章章评），实际 %q ok=%v", v, ok)
	}
	if v, ok := NormalizeParaHash("A8F9C201"); !ok || v != "a8f9c201" {
		t.Fatalf("应小写归一，实际 %q ok=%v", v, ok)
	}
	for _, bad := range []string{"short", "0123456789", "zzzzzzzz", "12 45678"} {
		if _, ok := NormalizeParaHash(bad); ok {
			t.Errorf("非法 hash %q 应被拒绝（不能静默降级成整章章评）", bad)
		}
	}
}

func TestNormalizeCommentContent(t *testing.T) {
	if got := normalizeCommentContent("  好看！  "); got != "好看！" {
		t.Fatalf("应去掉首尾空白，实际 %q", got)
	}
	long := strings.Repeat("字", 2000)
	if got := normalizeCommentContent(long); len([]rune(got)) != 1000 {
		t.Fatalf("应截断到 1000 字符，实际 %d", len([]rune(got)))
	}
}
