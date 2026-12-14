// Package htmlx 提供富文本安全处理与纯文本摘要。
//
// 论坛主题、回复与富文本样式共用同一套剥离规则，集中在这里避免各模块
// 各写一份。
package htmlx

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf8"
)

var tagPattern = regexp.MustCompile(`<[^>]*>`)
var eventAttrPattern = regexp.MustCompile(`(?i)\son[a-z]+\s*=\s*("[^"]*"|'[^']*'|[^\s>]+)`)
var jsURLPattern = regexp.MustCompile(`(?i)javascript:`)

// SanitizeHTML 剥离危险元素（script/style/iframe/object/embed）、事件属性与
// javascript: 协议。富文本由编辑端控制，服务端只做危险内容剥离。
func SanitizeHTML(v string) string {
	if v == "" {
		return ""
	}
	for _, tag := range []string{"script", "style", "iframe", "object", "embed"} {
		v = stripElement(v, tag)
	}
	v = eventAttrPattern.ReplaceAllString(v, "")
	v = jsURLPattern.ReplaceAllString(v, "")
	return truncateRunes(v, 100000)
}

// StripTags 去掉 HTML 标签并解实体，用于生成纯文本摘要。
func StripTags(v string) string {
	v = tagPattern.ReplaceAllString(v, "")
	v = html.UnescapeString(v)
	return strings.TrimSpace(v)
}

// stripElement 移除 <tag ...>...</tag> 区间。Go 正则不支持反向引用，
// 因此按标签名做大小写不敏感的区间剥离。
func stripElement(s, tag string) string {
	open := "<" + tag
	closeTag := "</" + tag
	for {
		lower := strings.ToLower(s)
		start := strings.Index(lower, open)
		if start < 0 {
			return s
		}
		after := start + len(open)
		// 防止误伤 <scripture> 这类前缀相同的标签名。
		if after < len(lower) && !isTagBoundary(lower[after]) {
			s = s[:start] + "<" + s[start+len(open):]
			continue
		}
		end := strings.Index(lower[after:], closeTag)
		if end < 0 {
			return s[:start]
		}
		endAbs := after + end
		closeEnd := strings.Index(lower[endAbs:], ">")
		if closeEnd < 0 {
			return s[:start]
		}
		s = s[:start] + s[endAbs+closeEnd+1:]
	}
}

// isTagBoundary 判断标签名后的字符是否是合法的属性/闭合边界。
func isTagBoundary(ch byte) bool {
	switch ch {
	case '>', ' ', '\t', '\n', '\r', '/':
		return true
	}
	return false
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
