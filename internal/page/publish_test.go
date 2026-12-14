package page

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

// TestHashCanonicalForm 锁定哈希的规范形。
//
// 这不是「跑通就行」的用例：哈希的字节序列一旦变化，历史快照的
// content_hash 就与新算出的值不一致，幂等判断会失效、回滚会重复建快照。
// 因此这里逐字比对规范化 JSON，而不是只比两次调用是否相等。
func TestHashCanonicalForm(t *testing.T) {
	s := snapshot{
		Slug: "s", Kind: KindAnnouncement, Title: "t", Excerpt: "", Body: "a<b>&c",
		Version: "1.0", IsPinned: false, SortOrder: 0,
	}
	got, err := hash(s)
	if err != nil {
		t.Fatalf("计算哈希失败: %v", err)
	}
	// 键按字典序；<>& 不转义；空 effective_at 为 null。
	const canonical = `{"body":"a<b>&c","effective_at":null,"excerpt":"","is_pinned":false,` +
		`"kind":"announcement","seo_description":"","seo_title":"","slug":"s","sort_order":0,` +
		`"title":"t","version":"1.0"}`
	sum := sha256.Sum256([]byte(canonical))
	if want := hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("规范化结果不符：\n期望 %s\n实际 %s\n期望的规范形为 %s", want, got, canonical)
	}
}

func TestHashIsStableAndSensitive(t *testing.T) {
	base := snapshot{Slug: "s", Kind: KindPage, Title: "t", Body: "正文", Version: "1.0"}
	a, err := hash(base)
	if err != nil {
		t.Fatal(err)
	}
	b, err := hash(base)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("同一内容的两次哈希必须相同")
	}
	changed := base
	changed.Body = "正文 "
	if c, _ := hash(changed); c == a {
		t.Fatal("正文变化必须改变哈希：否则幂等判断会把新内容当成已发布")
	}
}

func TestHashTimeIsUTC(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skipf("缺少时区数据: %v", err)
	}
	local := time.Date(2026, 12, 1, 8, 0, 0, 0, shanghai)
	utc := local.UTC()
	a, _ := hash(snapshot{Slug: "s", Kind: KindPage, Title: "t", Body: "b", Version: "1.0", EffectiveAt: &local})
	b, _ := hash(snapshot{Slug: "s", Kind: KindPage, Title: "t", Body: "b", Version: "1.0", EffectiveAt: &utc})
	if a != b {
		t.Fatal("同一时刻的不同时区表示必须算出同一哈希：否则跨时区发布的幂等会失效")
	}
}
