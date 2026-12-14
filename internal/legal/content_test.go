package legal

import (
	"strings"
	"testing"
)

// TestLoad 是本包最重要的用例：它同时充当 CI 的「协议清单与正文一致」校验。
// 改了 .md 却没更新 manifest.json 里的 sha256 时，这里会失败。
func TestLoad(t *testing.T) {
	b, err := Load()
	if err != nil {
		t.Fatalf("加载协议失败: %v", err)
	}
	for _, key := range []string{KeyTerms, KeyPrivacy} {
		doc, ok := b.Document(key)
		if !ok {
			t.Fatalf("缺少协议 %s", key)
		}
		if doc.Version == "" {
			t.Fatalf("协议 %s 的版本号为空", key)
		}
		if len(doc.Hash) != 64 {
			t.Fatalf("协议 %s 的哈希长度应为 64，得到 %d", key, len(doc.Hash))
		}
		if strings.TrimSpace(doc.Markdown) == "" {
			t.Fatalf("协议 %s 的正文为空", key)
		}
		if doc.EffectiveAt.IsZero() {
			t.Fatalf("协议 %s 的生效时间为零值", key)
		}
	}
	terms, _ := b.Document(KeyTerms)
	if terms.Version != "1.2" {
		t.Fatalf("用户协议当前版本应为 1.2，得到 %s", terms.Version)
	}
	privacy, _ := b.Document(KeyPrivacy)
	if privacy.Version != "1.1" {
		t.Fatalf("隐私政策当前版本应为 1.1，得到 %s", privacy.Version)
	}
}

func TestPickCurrentRejectsHashMismatch(t *testing.T) {
	_, err := pickCurrent(KeyTerms, []manifestEntry{{
		Version:     "9.9",
		EffectiveAt: "2026-12-01T00:00:00+08:00",
		File:        "terms-1.2.md",
		SHA256:      strings.Repeat("0", 64),
	}})
	if err == nil {
		t.Fatal("哈希不一致时必须报错，否则正文与版本号可以静默脱节")
	}
	if !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("错误信息应指出哈希不一致，得到: %v", err)
	}
}

func TestPickCurrentPicksLatest(t *testing.T) {
	doc, err := pickCurrent(KeyTerms, []manifestEntry{
		{Version: "1.0", EffectiveAt: "2026-06-01T00:00:00+08:00", File: "terms-1.2.md",
			SHA256: "faa3b5c809f184ddb5c9612b157dff4f666b5cbce7976b94c6e8664c1487d613"},
		{Version: "1.2", EffectiveAt: "2026-12-01T00:00:00+08:00", File: "terms-1.2.md",
			SHA256: "faa3b5c809f184ddb5c9612b157dff4f666b5cbce7976b94c6e8664c1487d613"},
	})
	if err != nil {
		t.Fatalf("选取当前版本失败: %v", err)
	}
	if doc.Version != "1.2" {
		t.Fatalf("应选取生效时间最晚的版本，得到 %s", doc.Version)
	}
}

func TestPickCurrentRejectsDuplicateVersion(t *testing.T) {
	_, err := pickCurrent(KeyTerms, []manifestEntry{
		{Version: "1.2", EffectiveAt: "2026-12-01T00:00:00+08:00", File: "terms-1.2.md",
			SHA256: "faa3b5c809f184ddb5c9612b157dff4f666b5cbce7976b94c6e8664c1487d613"},
		{Version: "1.2", EffectiveAt: "2027-01-01T00:00:00+08:00", File: "terms-1.2.md",
			SHA256: "faa3b5c809f184ddb5c9612b157dff4f666b5cbce7976b94c6e8664c1487d613"},
	})
	if err == nil {
		t.Fatal("同一版本出现两次时必须报错：两条记录会让「当前版本」变得不确定")
	}
}

func TestPickCurrentRejectsMissingFile(t *testing.T) {
	_, err := pickCurrent(KeyTerms, []manifestEntry{{
		Version:     "1.2",
		EffectiveAt: "2026-12-01T00:00:00+08:00",
		File:        "terms-9.9.md",
		SHA256:      strings.Repeat("0", 64),
	}})
	if err == nil {
		t.Fatal("清单指向不存在的文件时必须报错")
	}
}
