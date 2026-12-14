package novel

import (
	"net/url"
	"strings"
)

// 段评的服务端辅助：原句反查、可见性判定、图片地址域名白名单。
//
// 这三件事都刻意做成纯函数：它们决定了「谁看到什么」与「页面上会出现什么
// 外部资源」，是最需要回归测试又最不该碰数据库的部分。

// maxParaSnippetRunes 与 novel_paragraph_comments.para_snippet 的语义一致。
// 列宽是 VARCHAR(128)（按字符计），这里再按 rune 截断一次，
// 防止多字节字符把数据库长度校验撑爆。
const maxParaSnippetRunes = 128

// ParagraphTextByHash 在章节段落里按 para_hash 反查原句。
//
// 快照永远由服务端从 paragraphs_json 生成，绝不采信客户端传来的 para_snippet：
// 客户端可以伪造任意文字冒充「原句」，而段评的核心价值恰恰是原句可信。
//
// paraHash 为空表示整章章评，返回空串且 ok=true。
func ParagraphTextByHash(paragraphs []Paragraph, paraHash string) (string, bool) {
	paraHash = strings.TrimSpace(paraHash)
	if paraHash == "" {
		return "", true
	}
	for _, p := range paragraphs {
		if p.Hash == paraHash {
			return p.Text, true
		}
	}
	return "", false
}

// TruncateParaSnippet 按 rune 截断原句快照。
func TruncateParaSnippet(text string) string {
	return truncateRunes(strings.TrimSpace(text), maxParaSnippetRunes)
}

// CommentVisibleTo 判断一条段评对某个访客是否可见。
//
//   - public：所有人可见；
//   - shadow_hidden：只有发评人自己可见（先发后审的影子隐藏，防刷屏）；
//   - blocked：所有人不可见（含作者本人），审核结论不可被绕过。
//
// 未登录访客（viewerID <= 0）只能看到 public。
func CommentVisibleTo(mode string, viewerID, ownerID int64) bool {
	switch mode {
	case CommentPublic, "":
		return true
	case CommentShadowHidden:
		return viewerID > 0 && viewerID == ownerID
	default: // blocked 与任何未知取值都按不可见处理（失败关闭）
		return false
	}
}

// ValidCommentImageURL 只允许 http/https 绝对地址。
//
// 拒绝 javascript:、data:、file: 等协议：这些地址一旦被 <img src> 或
// 拼接进模板就会形成 XSS / 本地文件读取入口。
func ValidCommentImageURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return true // 不配图是合法情况
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return true
	}
	return false
}

// normalizeCommentContent 收敛段评正文：去首尾空白，限制长度。
func normalizeCommentContent(s string) string {
	s = strings.TrimSpace(s)
	return truncateRunes(s, 1000)
}

// NormalizeParaHash 收敛 para_hash，返回 (值, 是否合法)。
//
// 空串表示整章章评，视为合法；非空必须是 8 位十六进制。
// 不做「猜一个近似 hash」的兜底：锚定错了段落比丢一条评论更糟。
// 注意不能把非法值静默降级成空串——那会把一条针对某段的评论变成整章评论。
func NormalizeParaHash(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "", true
	}
	if len(v) != 8 {
		return "", false
	}
	for _, r := range v {
		if !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'f') {
			return "", false
		}
	}
	return v, true
}
