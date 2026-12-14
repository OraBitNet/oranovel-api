// Package legal 内嵌站点协议文本与版本清单。
//
// 协议文本放在后端而不是前端，原因有三：前端不得读本地文件（CLAUDE.md 约束 3）；
// 版本号、生效时间与正文同处一个目录才不会漂移；//go:embed 零运行时 IO，
// 文本随二进制发布，不存在 standalone 构建产物缺失的问题。
//
// 清单（manifest.json）是版本号的唯一权威。每次加载都会重算每个文件的
// SHA-256 并与清单比对，不一致直接报错——「改了正文忘了改版本号」这件事
// 在编译期就该失败，而不是等用户在页面上看到新旧混杂的文本。
package legal

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

//go:embed manifest.json *.md
var files embed.FS

// 协议文档键。与 user_consents.doc_key 的 CHECK 约束一一对应，
// 新增键必须同时改迁移里的约束。
const (
	KeyTerms   = "terms"
	KeyPrivacy = "privacy"
)

// Document 是一份协议文本当前生效的版本。
type Document struct {
	Key         string
	Version     string
	EffectiveAt time.Time
	// Hash 是正文原文的 SHA-256（小写十六进制），随 /user/legal 下发。
	// 前端不消费它；它的用途是让同意留痕写入与用户看到的文本可被独立验证。
	Hash     string
	Markdown string
}

type manifestEntry struct {
	Version     string `json:"version"`
	EffectiveAt string `json:"effective_at"`
	File        string `json:"file"`
	SHA256      string `json:"sha256"`
}

type manifest struct {
	Terms   []manifestEntry `json:"terms"`
	Privacy []manifestEntry `json:"privacy"`
}

// Bundle 是加载完成的协议集合。按 key 取当前生效版本。
type Bundle struct {
	docs map[string]Document
}

// Load 解析清单、校验全部历史版本的哈希，并返回当前生效版本。
//
// 校验覆盖清单里的每一项而不只是当前版本：历史版本是争议处理时的举证依据，
// 它同样不能与清单记录脱节。
func Load() (*Bundle, error) {
	raw, err := files.ReadFile("manifest.json")
	if err != nil {
		return nil, fmt.Errorf("读取协议清单失败: %w", err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("解析协议清单失败: %w", err)
	}
	b := &Bundle{docs: make(map[string]Document, 2)}
	for key, entries := range map[string][]manifestEntry{
		KeyTerms:   m.Terms,
		KeyPrivacy: m.Privacy,
	} {
		doc, err := pickCurrent(key, entries)
		if err != nil {
			return nil, err
		}
		b.docs[key] = doc
	}
	return b, nil
}

// Verify 只做校验，供测试与 CI 子命令使用。
func Verify() error {
	_, err := Load()
	return err
}

// Document 返回指定协议当前生效的版本。
func (b *Bundle) Document(key string) (Document, bool) {
	if b == nil {
		return Document{}, false
	}
	doc, ok := b.docs[key]
	return doc, ok
}

// Keys 返回已加载的协议键（排序后，便于稳定输出）。
func (b *Bundle) Keys() []string {
	if b == nil {
		return nil
	}
	out := make([]string, 0, len(b.docs))
	for k := range b.docs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// pickCurrent 校验一组版本并选出 effective_at 最大的一项。
func pickCurrent(key string, entries []manifestEntry) (Document, error) {
	if len(entries) == 0 {
		return Document{}, fmt.Errorf("协议清单缺少 %s 的版本项", key)
	}
	seen := make(map[string]struct{}, len(entries))
	var current Document
	var found bool
	for _, e := range entries {
		if strings.TrimSpace(e.Version) == "" || strings.TrimSpace(e.File) == "" {
			return Document{}, fmt.Errorf("协议清单中 %s 存在缺少 version 或 file 的项", key)
		}
		if _, dup := seen[e.Version]; dup {
			return Document{}, fmt.Errorf("协议清单中 %s 的版本 %s 重复", key, e.Version)
		}
		seen[e.Version] = struct{}{}

		body, err := files.ReadFile(e.File)
		if err != nil {
			return Document{}, fmt.Errorf("读取协议正文 %s 失败: %w", e.File, err)
		}
		sum := sha256.Sum256(body)
		actual := hex.EncodeToString(sum[:])
		if !strings.EqualFold(actual, strings.TrimSpace(e.SHA256)) {
			return Document{}, fmt.Errorf(
				"协议正文 %s 的 SHA-256 与清单不一致：清单 %s，实际 %s（改了正文就要同步更新清单）",
				e.File, e.SHA256, actual)
		}
		effectiveAt, err := time.Parse(time.RFC3339, strings.TrimSpace(e.EffectiveAt))
		if err != nil {
			return Document{}, fmt.Errorf("协议 %s 版本 %s 的 effective_at 不是合法 RFC3339: %w", key, e.Version, err)
		}
		if !found || effectiveAt.After(current.EffectiveAt) {
			current = Document{
				Key:         key,
				Version:     e.Version,
				EffectiveAt: effectiveAt,
				Hash:        actual,
				Markdown:    string(body),
			}
			found = true
		}
	}
	return current, nil
}
