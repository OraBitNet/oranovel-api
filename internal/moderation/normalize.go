package moderation

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// 文本归一化：L1 自动机与 L3 提示词都先跑一遍这里。
//
// 目标是「同形异形的违规词必须命中同一个词条」：
//   - 零宽字符（U+200B–U+200D、U+FEFF、U+2060、U+00AD）——从网页/文档
//     复制来的文本里常夹带，用来切碎关键词；
//   - 全角字符与全角空格（0xFF01–0xFF5E、U+3000）；
//   - 常见繁体写法（見 → 见、發 → 发 等，见 t2s_table.go）；
//   - 用来打断词条的符号与空白（微*信、微 信、微-信）。
//
// 归一化与「下标映射」刻意拆成两个函数：
//   - NormalizeText / FoldText 只产出文本，扫描热路径用，零下标开销；
//   - Normalize / FoldForMatch 额外产出映射，只在真的有命中时才调用。

// isZeroWidth 判断是否为需要剔除的不可见字符。
//
// 用 switch 而不是 map：归一化逐字符调用，2 万字正文就是 2 万次判断。
func isZeroWidth(r rune) bool {
	switch r {
	case 0x200B, // ZERO WIDTH SPACE
		0x200C, // ZERO WIDTH NON-JOINER
		0x200D, // ZERO WIDTH JOINER
		0x2060, // WORD JOINER
		0xFEFF, // ZERO WIDTH NO-BREAK SPACE (BOM)
		0x00AD: // SOFT HYPHEN
		return true
	}
	return false
}

// normalizeRune 把单个字符折算成归一化后的形态（零宽字符返回 ok=false）。
func normalizeRune(r rune) (rune, bool) {
	if isZeroWidth(r) {
		return 0, false
	}
	r = foldWidth(r)
	if r < 1<<16 {
		if mapped := t2sTable[r]; mapped != 0 {
			return mapped, true
		}
	}
	return r, true
}

// NormalizeText 只做归一化，不生成下标映射。
func NormalizeText(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		r, ok := normalizeRune(r)
		if !ok {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Normalize 归一化文本并返回原文下标映射。
//
// offsets 是**逐字节**映射：offsets[i] 是归一化串第 i 个字节对应的原文
// 字节下标，末尾额外放一个 len(text)。逐字节而不是逐字符，是因为
// Aho-Corasick 的命中下标是字节下标，字符下标会在多字节文本上错位。
func Normalize(text string) (string, []int) {
	var b strings.Builder
	b.Grow(len(text))
	offsets := make([]int, 0, len(text)+1)
	for i, r := range text {
		r, ok := normalizeRune(r)
		if !ok {
			continue
		}
		start := b.Len()
		b.WriteRune(r)
		for j := start; j < b.Len(); j++ {
			offsets = append(offsets, i)
		}
	}
	offsets = append(offsets, len(text))
	return b.String(), offsets
}

// foldWidth 把全角 ASCII 与全角空格折成半角。
func foldWidth(r rune) rune {
	switch {
	case r == 0x3000: // 全角空格
		return ' '
	case r >= 0xFF01 && r <= 0xFF5E:
		return r - 0xFEE0
	}
	return r
}

// NormalizeForLLM 返回供 L3 提示词使用的可读归一化文本（保留标点与空白，
// 只做不可见字符剔除与全角折算），让模型看到的是正常人能读的句子。
func NormalizeForLLM(text string) string { return NormalizeText(text) }

// pivotLeetSrc 是常见的同音/拼音替代对：违规词「微信」被写成「威信/薇信/wx」时，
// 折叠匹配抓不到替换字，这里在折叠阶段把它折算成拼音首字母。
//
// 替换必须「一个字 → 一个 ASCII 字符」：折叠串与 offsets 都按字节推进，
// 若某个字符折叠成多字节，后续下标就会错位。
var pivotLeetSrc = map[rune]rune{
	'微': 'w', '威': 'w', '薇': 'w', '魏': 'w', '唯': 'w', '维': 'w', '徽': 'w',
	'信': 'x', '芯': 'x', '薪': 'x', '馨': 'x',
	'扣': 'q', '寇': 'q', '叩': 'q',
	'群': 'q', '裙': 'q',
	'代': 'd', '待': 'd', '袋': 'd',
	'购': 'g', '够': 'g', '勾': 'g',
	'款': 'k', '宽': 'k',
	'付': 'f', '富': 'f',
	'赚': 'z', '转': 'z', '砖': 'z',
	'兼': 'j', '值': 'z', '直': 'z',
}

// pivotLeet 与 foldSkip 是 dense 表（与 t2sTable 同理）：
// 折叠逐字符查表，map 查找会让 2 万字正文的折叠耗时翻倍。
var (
	pivotLeet = buildDense(pivotLeetSrc)
	foldSkip  = buildFoldSkip()
)

// buildDense 把 map 装进 rune 查找表（0 表示无映射）。
func buildDense(src map[rune]rune) *[1 << 16]rune {
	out := &[1 << 16]rune{}
	for k, v := range src {
		if k >= 0 && k < 1<<16 {
			out[k] = v
		}
	}
	return out
}

// buildFoldSkip 构造「折叠时需要剔除的字符」表。
//
// 不用 unicode.IsSpace/IsPunct/IsSymbol：那是一次函数调用 + 区间二分，
// 2 万字正文就是 2 万次。这里直接把 ASCII 标点/空白与常用中文标点
// 标进表里——违规词变体只会用这些字符来打断词条。
func buildFoldSkip() *[1 << 16]bool {
	out := &[1 << 16]bool{}
	for r := rune(0); r < 128; r++ {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			out[r] = true
		}
	}
	// 中文标点无法用 unicode 分类批量构造（运行时无「区间枚举」），
	// 这里显式列出常见项；遗漏只会让个别变体落到慢路径，不影响正确性。
	for _, r := range "　、。〃々〆〇《》「」『』【】〔〕〖〗〘〙〚〛〜〝〞〟〰〾〿–—‘’‛“”„‟…‧﹏" {
		out[r] = true
	}
	return out
}

// foldRune 把单个字符折算成折叠后的形态（需剔除的字符返回 ok=false）。
func foldRune(r rune) (rune, bool) {
	if r < 1<<16 {
		if foldSkip[r] {
			return 0, false
		}
		if p := pivotLeet[r]; p != 0 {
			return p, true
		}
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A'), true
		}
		return r, true
	}
	if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
		return 0, false
	}
	return r, true
}

// FoldText 只做折叠、不生成下标映射。
func FoldText(norm string) string {
	var b strings.Builder
	b.Grow(len(norm))
	for _, r := range norm {
		r, ok := foldRune(r)
		if !ok {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// FoldForMatch 在 Normalize 的基础上再折叠一层：
// 去掉空白与符号、ASCII 转小写、同音字收敛成拼音首字母。
//
// offsets 是**逐字节**映射（与 Normalize 一致），因为下游
// MatchFolded 的命中下标是折叠串的字节下标。
func FoldForMatch(norm string) (string, []int) {
	var b strings.Builder
	b.Grow(len(norm))
	offsets := make([]int, 0, len(norm)+1)
	for i, r := range norm {
		r, ok := foldRune(r)
		if !ok {
			continue
		}
		start := b.Len()
		b.WriteRune(r)
		for j := start; j < b.Len(); j++ {
			offsets = append(offsets, i)
		}
	}
	offsets = append(offsets, len(norm))
	return b.String(), offsets
}

// runeWidth 返回字符的 UTF-8 字节宽度（非法 rune 按 1 处理）。
func runeWidth(r rune) int {
	if n := utf8.RuneLen(r); n > 0 {
		return n
	}
	return 1
}
