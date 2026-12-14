package moderation

import (
	"strings"
	"testing"
)

// 归一化是 L1 的地基：违规词变体必须收敛到同一个词条，
// 否则任何自动机优化都只是给漏判加速。
//
// 注意：本文件里的不可见字符一律写成 Go 转义（\u200b 等），
// 源码中直接嵌入零宽字符会让编辑器和 grep 都失效。

func TestNormalizeStripsZeroWidth(t *testing.T) {
	// 「微信」中间插入零宽空格、零宽连接符、软连字符，再用 BOM 分隔。
	input := "微\u200b信\u200d与\u00ad微\ufeff信"
	got, _ := Normalize(input)
	if got != "微信与微信" {
		t.Fatalf("零宽字符未剔除: %q", got)
	}
}

func TestNormalizeFoldsFullWidth(t *testing.T) {
	got, _ := Normalize("Ｗｅｉｘｉｎ\u3000１２３")
	want := "Weixin 123"
	if got != want {
		t.Fatalf("全角折算 = %q, want %q", got, want)
	}
}

func TestNormalizeConvertsTraditional(t *testing.T) {
	cases := map[string]string{
		"賺錢": "赚钱",
		"廣告": "广告",
		"聯繫": "联系",
		"請加": "请加",
	}
	for in, want := range cases {
		got, _ := Normalize(in)
		if got != want {
			t.Fatalf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestOffsetsMapBackToOriginal 是编辑器波浪线的正确性前提：
// 归一化下标必须能精确映射回原文，否则标红会错位。
func TestOffsetsMapBackToOriginal(t *testing.T) {
	// 原文含零宽字符与全角字母，命中区间必须落在字母所在的原始字节上。
	text := "请加我\u200bＷｅｉ\u3000xin"
	norm, offsets := Normalize(text)
	if norm == "" {
		t.Fatal("归一化结果为空")
	}
	idx := strings.Index(norm, "Wei")
	if idx < 0 {
		t.Fatalf("归一化串里找不到 Wei: %q", norm)
	}
	start := mapOffset(offsets, idx, len(text))
	end := mapOffset(offsets, idx+3, len(text))
	if start < 0 || end > len(text) || start >= end {
		t.Fatalf("映射区间非法: [%d,%d) text=%q", start, end, text)
	}
	got := text[start:end]
	if !strings.Contains(got, "Ｗ") {
		t.Fatalf("映射回原文的片段未落在全角字母上: %q（区间 [%d,%d)）", got, start, end)
	}
}

func TestFoldForMatchRemovesSeparatorsAndCases(t *testing.T) {
	folded, _ := FoldForMatch("微 * 信 WeChat")
	if folded != "wxwechat" {
		t.Fatalf("折叠结果 = %q, want wxwechat", folded)
	}
}

func TestFoldForMatchPivotLeet(t *testing.T) {
	// 「威信」「薇信」「微芯」「微*信」「微 信」都应折叠成同一个串。
	variants := []string{"微信", "威信", "薇信", "微芯", "微*信", "微 信"}
	first, _ := FoldForMatch(variants[0])
	if first != "wx" {
		t.Fatalf("基准折叠 = %q, want wx", first)
	}
	for _, v := range variants[1:] {
		got, _ := FoldForMatch(v)
		if got != first {
			t.Fatalf("变体 %q 折叠为 %q，与基准 %q 不一致", v, got, first)
		}
	}
}

// TestNormalizeIsIdempotent 保证重复归一化不会再改变结果
// （L3 会把归一化文本再送一次提示词，若幂等不成立会二次污染）。
func TestNormalizeIsIdempotent(t *testing.T) {
	once, _ := Normalize("請加我微信：ＡＢＣ１２３")
	twice, _ := Normalize(once)
	if once != twice {
		t.Fatalf("归一化不幂等: %q → %q", once, twice)
	}
}

// TestFoldOffsetsStayAligned 验证折叠后的下标仍指回归一化串的真实位置
// （pivotLeet 的替换必须保持「一字换一字」）。
func TestFoldOffsetsStayAligned(t *testing.T) {
	norm, _ := Normalize("前威信后")
	folded, offsets := FoldForMatch(norm)
	if folded != "前wx后" {
		t.Fatalf("折叠 = %q, want 前wx后", folded)
	}
	for i := 0; i < len(folded); i++ {
		if offsets[i] < 0 || offsets[i] >= len(norm) {
			t.Fatalf("折叠下标 %d 映射越界: %d（归一化长 %d）", i, offsets[i], len(norm))
		}
	}
}
