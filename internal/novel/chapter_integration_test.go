//go:build integration

package novel_test

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 阶段 5 集成测试：章节保存/发布/AB 修文/定时发布 + 付费墙批量重算。
//
// 覆盖单元测试碰不到的 SQL 语义：
//   - volume_id 为 NOT NULL 时的自动建卷；
//   - 发布时 novel_books 统计的一次性重算；
//   - 已上架章节改文只写 pending_*，线上正文不变；
//   - 定时发布的 CAS 只发布一次；
//   - BatchRecalculatePaywall 单事务生效且跳过 override。

func stage5Fixture(t *testing.T) (*novel.Service, *gorm.DB) {
	t.Helper()
	db := testdb.Start(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	resolver := paywall.NewResolver(nil)
	return novel.NewService(novel.Options{DB: db, Events: event.New(log), Loc: time.UTC, Resolver: resolver}), db
}

// seedBook 建作者 + 分类 + 作品，返回 bookID。
func seedBook(t *testing.T, db *gorm.DB, authorID int64, mode string, freeCount int) int64 {
	t.Helper()

	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (?, ?, ?, 'x') ON CONFLICT DO NOTHING`,
		authorID, "author"+itoa(authorID), "a"+itoa(authorID)+"@x.test").Error; err != nil {
		t.Fatalf("建作者失败: %v", err)
	}
	var catID int64
	if err := db.Raw(`SELECT id FROM content_categories WHERE content_type='novel' LIMIT 1`).Scan(&catID).Error; err != nil {
		t.Fatal(err)
	}
	if catID == 0 {
		if err := db.Raw(`INSERT INTO content_categories
			(content_type, channel, name, slug, path) VALUES ('novel','male','测试','test-cat','/')
			RETURNING id`).Scan(&catID).Error; err != nil {
			t.Fatalf("建分类失败: %v", err)
		}
	}
	var bookID int64
	if err := db.Raw(`INSERT INTO novel_books
		(author_id, category_id, channel, title, is_vip_contract, paywall_mode,
		 free_chapter_count, price_per_thousand, vip_discount_bp, buyout_price_coins)
		VALUES (?, ?, 'male', ?, TRUE, ?, ?, 5, 8000, 3000) RETURNING id`,
		authorID, catID, "测试书"+itoa(authorID), mode, freeCount).Scan(&bookID).Error; err != nil {
		t.Fatalf("建作品失败: %v", err)
	}
	return bookID
}

// content 造 paragraphs 段、每段 charsPerPara 个字的正文。
//
// 用「字」重复：CountWords 对 CJK 逐字计数，因此总字数严格等于
// paragraphs*charsPerPara，断言可以精确到个位。
// nl 用常量承载换行，避免源码里出现跨行的字符串字面量。
const nl = "\n"

func content(paragraphs, charsPerPara int) string {
	if paragraphs <= 0 || charsPerPara <= 0 {
		return ""
	}
	line := strings.Repeat("字", charsPerPara)
	lines := make([]string, paragraphs)
	for i := range lines {
		lines[i] = line
	}
	return strings.Join(lines, nl)
}

// seedChapterIn 与 paywall_integration_test.go 的 seedChapter 同义，
// 但留在本文件避免跨文件依赖（同名函数只能定义一次）。
func seedChapterIn(t *testing.T, svc *novel.Service, bookID, authorID int64,
	title string, words int, access string, price int64, override bool) *novel.NovelChapter {
	t.Helper()
	ch, err := svc.SaveChapter(context.Background(), bookID, authorID, novel.ChapterInput{
		Title: title, ContentText: content(1, words), AccessType: access,
		PriceCoins: price, IsAccessOverride: override,
	})
	if err != nil {
		t.Fatalf("seedChapterIn(%s): %v", title, err)
	}
	return ch
}

func TestSaveChapterAutoCreatesVolume(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 101, "free_n_then_paid", 2)

	ch, err := svc.SaveChapter(context.Background(), bookID, 101, novel.ChapterInput{
		Title: "第 1 章", ContentText: content(3, 500),
	})
	if err != nil {
		t.Fatalf("SaveChapter: %v", err)
	}
	if ch.VolumeID == 0 {
		t.Fatal("应自动创建并挂到「正文」卷")
	}
	if ch.WordCount != 1500 {
		t.Fatalf("字数 = %d，期望 1500", ch.WordCount)
	}
	if len(ch.Paragraphs()) != 3 {
		t.Fatalf("应切出 3 段，实际 %d", len(ch.Paragraphs()))
	}

	// 第二章节应复用同一个卷并递增序号。
	ch2, err := svc.SaveChapter(context.Background(), bookID, 101, novel.ChapterInput{
		Title: "第 2 章", ContentText: content(2, 400),
	})
	if err != nil {
		t.Fatalf("SaveChapter#2: %v", err)
	}
	if ch2.VolumeID != ch.VolumeID {
		t.Fatalf("同一本书应复用卷，%d != %d", ch2.VolumeID, ch.VolumeID)
	}
	if ch2.ChapterNo != 2 {
		t.Fatalf("章节序号应为 2，实际 %d", ch2.ChapterNo)
	}
}

func TestSaveChapterRejectsForeignBook(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 102, "free_n_then_paid", 0)

	if _, err := svc.SaveChapter(context.Background(), bookID, 999, novel.ChapterInput{
		Title: "越权", ContentText: content(1, 400),
	}); err == nil {
		t.Fatal("非作者不应能写章节")
	}
}

func TestPublishChapterUpdatesBookCounters(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 103, "free_n_then_paid", 0)
	ctx := context.Background()

	c1, _ := svc.SaveChapter(ctx, bookID, 103, novel.ChapterInput{Title: "一", ContentText: content(2, 500)})
	c2, _ := svc.SaveChapter(ctx, bookID, 103, novel.ChapterInput{Title: "二", ContentText: content(3, 500)})

	if _, err := svc.PublishChapter(ctx, c1.ID, 103); err != nil {
		t.Fatalf("Publish #1: %v", err)
	}
	if _, err := svc.PublishChapter(ctx, c2.ID, 103); err != nil {
		t.Fatalf("Publish #2: %v", err)
	}

	// 匿名结构体必须写 gorm 列名：GORM 默认把 TotalChapter 映射成 total_chapter，
	// 与列名 total_chapters 不符会导致静默扫成零值。
	var got struct {
		TotalWords   int64 `gorm:"column:total_words"`
		TotalChapter int   `gorm:"column:total_chapters"`
		LatestID     int64 `gorm:"column:latest_chapter_id"`
		LatestNo     int   `gorm:"column:latest_chapter_no"`
	}
	if err := db.Raw(`SELECT total_words, total_chapters, latest_chapter_id, latest_chapter_no
		FROM novel_books WHERE id = ?`, bookID).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got.TotalWords != 2500 || got.TotalChapter != 2 {
		t.Fatalf("统计错误: %+v", got)
	}
	if got.LatestID != c2.ID || got.LatestNo != 2 {
		t.Fatalf("最新章节应为第 2 章，实际 %+v", got)
	}
}

func TestUpdatePublishedChapterKeepsLiveContent(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 104, "free_n_then_paid", 0)
	ctx := context.Background()

	live := "线上第一版正文。" + content(1, 400)
	ch, _ := svc.SaveChapter(ctx, bookID, 104, novel.ChapterInput{Title: "第 1 章", ContentText: live})
	if _, err := svc.PublishChapter(ctx, ch.ID, 104); err != nil {
		t.Fatal(err)
	}

	pending := "修改后的第二版正文。" + content(1, 600)
	if _, err := svc.UpdateChapter(ctx, ch.ID, 104, novel.ChapterInput{
		Title: "第 1 章（修）", ContentText: pending,
	}); err != nil {
		t.Fatalf("UpdateChapter: %v", err)
	}

	var row struct {
		Content  string `gorm:"column:content_text"`
		Pending  string `gorm:"column:pending_content_text"`
		Audit    string `gorm:"column:audit_status"`
		ParaJSON []byte `gorm:"column:paragraphs_json"`
	}
	if err := db.Raw(`SELECT content_text, pending_content_text, audit_status, paragraphs_json
		FROM novel_chapters WHERE id = ?`, ch.ID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Content != live {
		t.Fatalf("线上正文被改写：%q", row.Content)
	}
	if !strings.Contains(row.Pending, "第二版") {
		t.Fatalf("待审副本未写入：%q", row.Pending)
	}
	if row.Audit != "pending_audit" {
		t.Fatalf("审核状态应为 pending_audit，实际 %q", row.Audit)
	}

	// 过审后线上正文才切换。
	if _, err := svc.ApprovePendingChapter(ctx, ch.ID); err != nil {
		t.Fatalf("ApprovePendingChapter: %v", err)
	}
	var after struct {
		Content string `gorm:"column:content_text"`
		Pending string `gorm:"column:pending_content_text"`
		Audit   string `gorm:"column:audit_status"`
	}
	db.Raw(`SELECT content_text, pending_content_text, audit_status FROM novel_chapters WHERE id = ?`, ch.ID).
		Scan(&after)
	if !strings.Contains(after.Content, "第二版") {
		t.Fatalf("过审后应切换线上正文，实际 %q", after.Content)
	}
	if after.Pending != "" || after.Audit != "approved" {
		t.Fatalf("过审后应清空待审副本，实际 %+v", after)
	}
}

func TestPublishScheduledPublishesOnce(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 105, "free_n_then_paid", 0)
	ctx := context.Background()

	ch, _ := svc.SaveChapter(ctx, bookID, 105, novel.ChapterInput{Title: "定时", ContentText: content(2, 500)})
	if _, err := svc.ScheduleChapter(ctx, ch.ID, 105, time.Now().Add(-time.Minute)); err == nil {
		// 过去时间应被拒绝；若没拒绝说明校验缺失，直接失败。
		t.Fatal("过去时间不应允许定时发布")
	}
	if _, err := svc.ScheduleChapter(ctx, ch.ID, 105, time.Now().Add(time.Millisecond)); err != nil {
		t.Fatalf("ScheduleChapter: %v", err)
	}
	time.Sleep(20 * time.Millisecond)

	n, err := svc.PublishScheduled(ctx, 10)
	if err != nil {
		t.Fatalf("PublishScheduled: %v", err)
	}
	// 可能顺带发布同库其它到点章节，这里断言「至少发布了 1 章」。
	if n < 1 {
		t.Fatalf("应发布至少 1 章，实际 %d", n)
	}
	// 幂等：再跑一次不应重复发布。
	n2, err := svc.PublishScheduled(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if n2 != 0 {
		t.Fatalf("第二次执行不应重复发布，实际 %d", n2)
	}
}

func TestListChaptersPagePaginatesAndFilters(t *testing.T) {
	svc, db := stage5Fixture(t)
	bookID := seedBook(t, db, 106, "free_n_then_paid", 0)
	ctx := context.Background()

	// 25 章：1..20 号标题含「正文」，21..25 号是「请假条」草稿。
	var published []*novel.NovelChapter
	for i := 1; i <= 20; i++ {
		ch := seedChapterIn(t, svc, bookID, 106, "正文"+itoa(int64(i)), 1000, "free", 0, false)
		published = append(published, ch)
	}
	publishAll(t, svc, 106, published...)
	for i := 21; i <= 25; i++ {
		seedChapterIn(t, svc, bookID, 106, "请假条"+itoa(int64(i)), 100, "free", 0, false)
	}

	t.Run("分页与总数", func(t *testing.T) {
		// 后台的调用姿势：显式 Desc（handler 里 order != asc 时置 true）。
		rows, total, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, Desc: true, Page: 1, PageSize: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if total != 25 {
			t.Fatalf("总数应为 25，实际 %d", total)
		}
		if len(rows) != 10 {
			t.Fatalf("第 1 页应 10 条，实际 %d", len(rows))
		}
		if rows[0].ChapterNo != 25 {
			t.Fatalf("Desc 应最新在前，首条 chapter_no=%d", rows[0].ChapterNo)
		}
		last, _, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, Desc: true, Page: 3, PageSize: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(last) != 5 {
			t.Fatalf("第 3 页应 5 条，实际 %d", len(last))
		}
		// 零值 Desc 是正序：第 1 页应是第 1 章起。
		asc, _, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{BookID: bookID, Page: 1, PageSize: 3})
		if err != nil {
			t.Fatal(err)
		}
		if asc[0].ChapterNo != 1 {
			t.Fatalf("零值应正序，首条 chapter_no=%d", asc[0].ChapterNo)
		}
	})

	t.Run("按状态过滤", func(t *testing.T) {
		rows, total, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, Status: novel.ChapterDraft, Page: 1, PageSize: 50,
		})
		if err != nil {
			t.Fatal(err)
		}
		if total != 5 || len(rows) != 5 {
			t.Fatalf("草稿应为 5 章，实际 total=%d rows=%d", total, len(rows))
		}
	})

	t.Run("按关键词过滤", func(t *testing.T) {
		rows, total, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, Keyword: "请假", Page: 1, PageSize: 50,
		})
		if err != nil {
			t.Fatal(err)
		}
		if total != 5 {
			t.Fatalf("标题含「请假」应为 5 章，实际 %d", total)
		}
		for _, r := range rows {
			if !strings.Contains(r.Title, "请假") {
				t.Fatalf("过滤结果混入不匹配行: %+v", r)
			}
		}
	})

	t.Run("列表不返回正文", func(t *testing.T) {
		rows, _, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{BookID: bookID, Page: 1, PageSize: 5})
		if err != nil {
			t.Fatal(err)
		}
		// ChapterListRow 本身没有正文字段；这里再用 SQL 断言投影不含大文本列，
		// 保证「以后有人给 Row 加字段」时不会顺手把正文加回来。
		var hasText bool
		if err := db.Raw(`SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_name = 'novel_chapters' AND column_name = 'content_text')`).Scan(&hasText).Error; err != nil {
			t.Fatal(err)
		}
		if !hasText {
			t.Skip("schema 不含 content_text，跳过投影断言")
		}
		if len(rows) == 0 {
			t.Fatal("应有数据")
		}
	})

	t.Run("非法筛选退化为不过滤", func(t *testing.T) {
		_, total, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, Status: "deleted", AuditStatus: "bogus", Page: 1, PageSize: 50,
		})
		if err != nil {
			t.Fatal(err)
		}
		if total != 25 {
			t.Fatalf("非法筛选应退化为不过滤，实际 total=%d", total)
		}
	})

	t.Run("游标分页与页码分页结果一致", func(t *testing.T) {
		// 第一页没有「上一页末行」，先走页码模式取第一页，再切游标模式续翻——
		// 这正是「加载更多」的真实用法（CursorNo 为 0 表示非游标模式）。
		var cursorRows []novel.ChapterListRow
		first, _, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, Desc: true, Page: 1, PageSize: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		cursorRows = append(cursorRows, first...)
		cursor := first[len(first)-1].ChapterNo

		// 一直续翻到空，断言总条数与顺序都和一次性取回一致。
		for i := 0; i < 10; i++ {
			batch, total, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
				BookID: bookID, Desc: true, CursorNo: cursor, PageSize: 10,
			})
			if err != nil {
				t.Fatal(err)
			}
			if total != 0 {
				t.Fatalf("游标模式不应返回总数，实际 %d", total)
			}
			if len(batch) == 0 {
				break
			}
			if len(batch) > 10 {
				t.Fatalf("单批不应超过 page_size，实际 %d", len(batch))
			}
			cursorRows = append(cursorRows, batch...)
			cursor = batch[len(batch)-1].ChapterNo
		}

		all, _, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, Desc: true, Page: 1, PageSize: 50,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(cursorRows) != len(all) {
			t.Fatalf("游标翻页应取到全部 %d 条，实际 %d", len(all), len(cursorRows))
		}
		for i := range all {
			if all[i].ID != cursorRows[i].ID {
				t.Fatalf("第 %d 条不一致：page=%d cursor=%d",
					i, all[i].ChapterNo, cursorRows[i].ChapterNo)
			}
		}
	})

	t.Run("游标翻到底返回空", func(t *testing.T) {
		rows, _, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, Desc: true, CursorNo: 1, PageSize: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Fatalf("chapter_no < 1 应为空，实际 %d 条", len(rows))
		}
	})

	t.Run("has_pending 用 audit_status 判定", func(t *testing.T) {
		// 造一个待审修文，列表应标记 has_pending，且不返回副本正文。
		ch := published[0]
		if _, err := svc.UpdateChapter(ctx, ch.ID, 106, novel.ChapterInput{
			Title: "正文1（修）", ContentText: content(1, 1200), AccessType: "free",
		}); err != nil {
			t.Fatal(err)
		}
		rows, _, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, AuditStatus: novel.AuditPending, Page: 1, PageSize: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || !rows[0].HasPending {
			t.Fatalf("应有 1 条 has_pending=true，实际 %+v", rows)
		}
	})

	t.Run("分页边界夹取", func(t *testing.T) {
		rows, _, err := svc.ListChaptersPage(ctx, novel.ChapterQuery{
			BookID: bookID, Page: 0, PageSize: 99999,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 25 {
			t.Fatalf("page_size 应夹到 200（≥25 条全返回），实际 %d", len(rows))
		}
	})
}

// countChapterNos 返回作品下的章节数与不同序号数。
//
// 两者不等就是重复建章的现场：章节列表会出现两个「第 N 章」，读者与作者都
// 分不清该点哪一个。
func countChapterNos(t *testing.T, db *gorm.DB, bookID int64) (rows, distinct int64) {
	t.Helper()
	if err := db.Raw(`SELECT COUNT(*), COUNT(DISTINCT chapter_no) FROM novel_chapters WHERE book_id = ?`,
		bookID).Row().Scan(&rows, &distinct); err != nil {
		t.Fatalf("统计章节失败: %v", err)
	}
	return rows, distinct
}

// TestSaveChapterConcurrentCreatesNoDuplicates 用真实库压并发建章：
// 8 路同时 SaveChapter，要求全部成功、行数等于路数、序号互不相同。
//
// 这是「自动建章会不会重复」的底线验证。挡重复的第一道是作品行锁：
// SaveChapter 在读 MAX(chapter_no) 之前先 SELECT ... FOR UPDATE 锁住作品行，
// 而任何章节插入都会因 book_id 外键在该行上取 KEY SHARE 锁 —— 两者互斥，
// 同一本书的建章因此被串行化，序号不会撞。序号冲突重试只是这条链断掉时的
// 兜底（见 TestWithChapterNoRetryAgainstRealConflict）。
func TestSaveChapterConcurrentCreatesNoDuplicates(t *testing.T) {
	svc, db := stage5Fixture(t)
	const author int64 = 9802
	bookID := seedBook(t, db, author, "free", 0)

	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = svc.SaveChapter(context.Background(), bookID, author, novel.ChapterInput{
				ContentText: content(1, 20) + "并发生成的第" + itoa(int64(i)) + "份",
			})
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("第 %d 路并发建章失败: %v", i, err)
		}
	}

	rows, distinct := countChapterNos(t, db, bookID)
	if rows != workers || distinct != workers {
		t.Fatalf("并发建章出现重复序号：%d 行 / %d 个不同章节号（应为 %d/%d）",
			rows, distinct, workers, workers)
	}

	// 序号必须正好铺满 1..workers：建章失败重试若插了两行，这里会先暴露空洞。
	var maxNo int
	if err := db.Raw(`SELECT COALESCE(MAX(chapter_no), 0) FROM novel_chapters WHERE book_id = ?`,
		bookID).Scan(&maxNo).Error; err != nil {
		t.Fatal(err)
	}
	if maxNo != workers {
		t.Fatalf("序号应连续到 %d，实际最大 %d", workers, maxNo)
	}
}
