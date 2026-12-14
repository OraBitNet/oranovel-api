//go:build integration

package novel_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 集成测试覆盖单元测试碰不到的 SQL：物化路径的创建/移动/删除，
// 以及分类子树筛选、字数区间与四种排序。

func newFixture(t *testing.T) (*novel.Service, *novel.Taxonomy, *gorm.DB) {
	t.Helper()
	db := testdb.Start(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return novel.NewService(novel.Options{DB: db, Events: event.New(log), Loc: time.UTC}), novel.NewTaxonomy(db), db
}

func mustCategory(t *testing.T, tax *novel.Taxonomy, parent int64, name, slug string) *novel.ContentCategory {
	t.Helper()
	cat, err := tax.CreateCategory(context.Background(), novel.CategoryInput{
		ParentID: parent, ContentType: "novel", Channel: novel.ChannelMale, Name: name, Slug: slug,
	})
	if err != nil {
		t.Fatalf("CreateCategory(%s): %v", name, err)
	}
	return cat
}

func TestMaterializedPathLifecycle(t *testing.T) {
	_, tax, _ := newFixture(t)
	ctx := context.Background()

	male := mustCategory(t, tax, 0, "男频", "male")
	if want := "/" + itoa(male.ID) + "/"; male.Path != want {
		t.Fatalf("根分类路径应为 %q，实际 %q", want, male.Path)
	}
	xuanhuan := mustCategory(t, tax, male.ID, "玄幻", "xuanhuan")
	if want := male.Path + itoa(xuanhuan.ID) + "/"; xuanhuan.Path != want {
		t.Fatalf("二级分类路径应为 %q，实际 %q", want, xuanhuan.Path)
	}
	east := mustCategory(t, tax, xuanhuan.ID, "东方玄幻", "east-fantasy")
	if want := xuanhuan.Path + itoa(east.ID) + "/"; east.Path != want {
		t.Fatalf("三级分类路径应为 %q，实际 %q", want, east.Path)
	}

	// 整棵子树移动到男频下：东方玄幻的路径应变为 /male/east/。
	if err := tax.MoveCategory(ctx, east.ID, male.ID); err != nil {
		t.Fatalf("MoveCategory: %v", err)
	}
	after, err := tax.ListCategories(ctx, "novel", true)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]novel.ContentCategory{}
	for _, c := range after {
		byID[c.ID] = c
	}
	if want := male.Path + itoa(east.ID) + "/"; byID[east.ID].Path != want {
		t.Fatalf("移动后路径应为 %q，实际 %q", want, byID[east.ID].Path)
	}
	if byID[east.ID].ParentID != male.ID {
		t.Fatalf("移动后 parent_id 应为 %d，实际 %d", male.ID, byID[east.ID].ParentID)
	}

	// 把父节点挂到自己的子节点下必须被拒绝。
	if err := tax.MoveCategory(ctx, male.ID, east.ID); err == nil {
		t.Fatal("移动到自己的子分类下应返回错误")
	}

	// 有子分类时不能删除。
	if err := tax.DeleteCategory(ctx, male.ID); err == nil {
		t.Fatal("有子分类时删除应返回错误")
	}
	if err := tax.DeleteCategory(ctx, east.ID); err != nil {
		t.Fatalf("叶子分类应可删除: %v", err)
	}
}

func TestCatalogFilterByCategorySubtreeAndWordRange(t *testing.T) {
	svc, tax, db := newFixture(t)
	ctx := context.Background()
	male := mustCategory(t, tax, 0, "男频", "male")
	sub := mustCategory(t, tax, male.ID, "玄幻", "xuanhuan")

	create := func(title string, catID int64, words int64, status string) *novel.NovelBook {
		t.Helper()
		b, err := svc.CreateBook(ctx, novel.BookInput{
			AuthorID: 1, CategoryID: catID, Channel: novel.ChannelMale,
			Title: title, Status: status,
		})
		if err != nil {
			t.Fatalf("CreateBook(%s): %v", title, err)
		}
		// 字数由阶段 5 的章节发布流程维护，这里直接改列以便验证筛选。
		if err := db.WithContext(ctx).Exec(
			`UPDATE novel_books SET total_words = ?, latest_published_at = NOW() WHERE id = ?`,
			words, b.ID).Error; err != nil {
			t.Fatalf("set stats: %v", err)
		}
		return b
	}

	create("短篇", sub.ID, 100_000, novel.StatusSerializing)
	create("中篇", sub.ID, 500_000, novel.StatusCompleted)
	create("长篇", male.ID, 2_000_000, novel.StatusSerializing)

	// 选中父分类应包含子分类作品。
	items, total, err := svc.List(ctx, novel.BookFilter{CategoryID: male.ID, PageSize: 50})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 3 || len(items) != 3 {
		t.Fatalf("父分类应含 3 部作品，实际 total=%d len=%d", total, len(items))
	}

	// 只选子分类。
	_, total, err = svc.List(ctx, novel.BookFilter{CategoryID: sub.ID, PageSize: 50})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("子分类应含 2 部作品，实际 %d", total)
	}

	// 字数区间。
	cases := map[string]int64{
		novel.WordRangeUnder30W:  1,
		novel.WordRange30WTo100W: 1,
		novel.WordRangeOver100W:  1,
	}
	for rng, want := range cases {
		_, n, err := svc.List(ctx, novel.BookFilter{WordRange: rng, PageSize: 50})
		if err != nil {
			t.Fatalf("List(%s): %v", rng, err)
		}
		if n != want {
			t.Fatalf("字数区间 %s 应有 %d 部，实际 %d", rng, want, n)
		}
	}

	// 排序：总字数降序。
	items, _, err = svc.List(ctx, novel.BookFilter{Sort: novel.SortWords, PageSize: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Title != "长篇" || items[2].Title != "短篇" {
		t.Fatalf("按字数排序结果不符: %+v", titles(items))
	}

	// 状态筛选。
	_, total, err = svc.List(ctx, novel.BookFilter{Status: novel.StatusCompleted, PageSize: 50})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("已完结应有 1 部，实际 %d", total)
	}
}

func TestCatalogHidesUnapprovedFromPublic(t *testing.T) {
	svc, tax, _ := newFixture(t)
	ctx := context.Background()
	cat := mustCategory(t, tax, 0, "男频", "male")

	b, err := svc.CreateBook(ctx, novel.BookInput{
		AuthorID: 1, CategoryID: cat.ID, Channel: novel.ChannelMale,
		Title: "待审作品", AuditStatus: novel.AuditPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, total, err := svc.List(ctx, novel.BookFilter{PageSize: 50}); err != nil || total != 0 {
		t.Fatalf("前台不应看到待审作品: total=%d err=%v", total, err)
	}
	if _, total, err := svc.List(ctx, novel.BookFilter{IncludeUnapproved: true, PageSize: 50}); err != nil || total != 1 {
		t.Fatalf("后台应看到待审作品: total=%d err=%v", total, err)
	}

	// 软删除后后台也不可见，且分类计数回退。
	if err := svc.SoftDeleteBook(ctx, b.ID); err != nil {
		t.Fatalf("SoftDeleteBook: %v", err)
	}
	if _, total, _ := svc.List(ctx, novel.BookFilter{IncludeUnapproved: true, PageSize: 50}); total != 0 {
		t.Fatalf("软删除后不应再出现，实际 %d", total)
	}
	cats, _ := tax.ListCategories(ctx, "novel", true)
	for _, c := range cats {
		if c.ID == cat.ID && c.ItemCount != 0 {
			t.Fatalf("删除后分类 item_count 应归零，实际 %d", c.ItemCount)
		}
	}
}

func TestBookTagsSyncUsageCount(t *testing.T) {
	svc, tax, _ := newFixture(t)
	ctx := context.Background()
	cat := mustCategory(t, tax, 0, "男频", "male")

	b, err := svc.CreateBook(ctx, novel.BookInput{
		AuthorID: 1, CategoryID: cat.ID, Channel: novel.ChannelMale, Title: "标签测试",
	})
	if err != nil {
		t.Fatal(err)
	}
	t1, err := tax.CreateTag(ctx, novel.TagInput{Name: "热血", Slug: "hot-blood"})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := tax.CreateTag(ctx, novel.TagInput{Name: "升级流", Slug: "level-up"})
	if err != nil {
		t.Fatal(err)
	}

	if err := tax.SetBookTags(ctx, b.ID, []int64{t1.ID, t2.ID, t1.ID}); err != nil {
		t.Fatalf("SetBookTags: %v", err)
	}
	tags, _ := tax.ListTags(ctx, "novel")
	for _, tg := range tags {
		if tg.UsageCount != 1 {
			t.Fatalf("标签 %s 使用数应为 1（去重后），实际 %d", tg.Name, tg.UsageCount)
		}
	}

	// 替换为只剩 t2。
	if err := tax.SetBookTags(ctx, b.ID, []int64{t2.ID}); err != nil {
		t.Fatal(err)
	}
	tags, _ = tax.ListTags(ctx, "novel")
	for _, tg := range tags {
		want := 0
		if tg.ID == t2.ID {
			want = 1
		}
		if tg.UsageCount != want {
			t.Fatalf("标签 %s 使用数应为 %d，实际 %d", tg.Name, want, tg.UsageCount)
		}
	}

	// 按标签筛选。
	if _, total, err := svc.List(ctx, novel.BookFilter{TagID: t2.ID, PageSize: 10}); err != nil || total != 1 {
		t.Fatalf("标签筛选应有 1 部作品: total=%d err=%v", total, err)
	}
	if _, total, _ := svc.List(ctx, novel.BookFilter{TagID: t1.ID, PageSize: 10}); total != 0 {
		t.Fatalf("被移除的标签不应再命中，实际 %d", total)
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func titles(items []novel.Book) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Title)
	}
	return out
}
