package novel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode"
)

// 段落切分与 para_hash 预处理。
//
// 段评（stage 6）依赖 para_hash 把「评论」锚定到「那一段话」。作者改文时
// 标点、空行、空格的变化不应让段评错位，因此哈希只对「归一化后」的正文取，
// 归一化 = 去掉全部标点与空白。反过来，正文实质内容变化必须产生新哈希，
// 否则新段落会继承旧段落的评论。

// Paragraph 是 paragraphs_json 的元素：hash 是 8 位短哈希，text 是原文。
type Paragraph struct {
	Hash string `json:"hash"`
	Text string `json:"text"`
}

// PrepareParagraphs 按换行切段并计算 para_hash，返回段落与有效字数。
//
// 规则：
//   - 兼容 \r\n 与 \n；
//   - 剔除纯空白行与「归一化后为空」的纯标点行（如单独一个「※」）；
//   - 每段正文保留原始文本（含标点），只有 hash 基于归一化文本。
func PrepareParagraphs(text string) ([]Paragraph, int) {
	raw := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]Paragraph, 0, len(raw))
	for _, line := range raw {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		norm := normalizeParagraph(line)
		if norm == "" {
			continue
		}
		out = append(out, Paragraph{Hash: paragraphHash(norm), Text: line})
	}
	return out, CountWords(text)
}

// CountWords 统计有效字数：汉字/假名等按 rune 计，连续的 ASCII 字母数字串按 1 个
// 词计（与中文站常见的「中英混排字数」口径一致），标点与空白不计。
func CountWords(text string) int {
	words := 0
	inASCIIWord := false
	for _, r := range text {
		switch {
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			if !inASCIIWord {
				words++
				inASCIIWord = true
			}
		case unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r):
			inASCIIWord = false
		default:
			// 汉字等非 ASCII 的字母/数字：每个字符都算一个字。
			words++
			inASCIIWord = false
		}
	}
	return words
}

// normalizeParagraph 去掉全部标点、符号与空白，用于稳定哈希。
func normalizeParagraph(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// paragraphHash 取归一化文本 sha256 的前 8 位十六进制。
func paragraphHash(normalized string) string {
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])[:8]
}

// MarshalParagraphs 序列化为 paragraphs_json 列值。
func MarshalParagraphs(ps []Paragraph) ([]byte, error) {
	if ps == nil {
		ps = []Paragraph{}
	}
	return json.Marshal(ps)
}

// UnmarshalParagraphs 解析 paragraphs_json；空值或非法 JSON 返回空切片。
func UnmarshalParagraphs(raw []byte) []Paragraph {
	if len(raw) == 0 {
		return nil
	}
	var out []Paragraph
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// PreviewParagraphs 取前 n 段作为付费墙试读。正文全文不会随响应下发，
// 因此「只隐藏前端」不成立——截断必须发生在服务端。
func PreviewParagraphs(ps []Paragraph, n int) []Paragraph {
	if n <= 0 {
		return nil
	}
	if len(ps) <= n {
		return ps
	}
	return ps[:n]
}
