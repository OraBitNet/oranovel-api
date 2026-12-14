//go:build integration

package novel_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"git.orabit.net/orabit/oranovel-api/internal/novel"
)

// 建章幂等（Idempotency-Key 落库）的集成测试。
//
// 要证明的不是「键能存进去」，而是三件在真实库上才会暴露的事：
//   - 同一个键重复提交只留一行，且拿到的是第一次建的那一行；
//   - 并发重复提交同样只留一行（靠 (book_id, create_key) 唯一索引兜底，
//     不靠时序运气）；
//   - 不带键的调用行为不变 —— 老客户端每次都是新建。

// TestSaveChapterCreateKeyIsIdempotent 重放同一笔建章：不新建、不改写。
func TestSaveChapterCreateKeyIsIdempotent(t *testing.T) {
	svc, db := stage5Fixture(t)
	const author int64 = 9811
	bookID := seedBook(t, db, author, "free", 0)
	ctx := context.Background()

	first, err := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{
		Title:       "第一章",
		ContentText: "第一次提交的正文。",
		CreateKey:   "idem-chapter-aaa",
	})
	if err != nil {
		t.Fatalf("首次建章失败: %v", err)
	}
	if first.Replayed {
		t.Fatal("首次建章不应标记为重放")
	}

	// 模拟「响应丢了，客户端又发了一遍」：内容可能已经变了（作者继续写了
	// 几段），但幂等键不变。
	second, err := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{
		Title:       "第一章（改过）",
		ContentText: "第二次提交的正文，应该被忽略。",
		CreateKey:   "idem-chapter-aaa",
	})
	if err != nil {
		t.Fatalf("重放建章失败: %v", err)
	}
	if !second.Replayed {
		t.Fatal("同键重放应标记 Replayed")
	}
	if second.ID != first.ID {
		t.Fatalf("重放应返回同一章：首次 id=%d，重放 id=%d", first.ID, second.ID)
	}
	if second.ChapterNo != first.ChapterNo {
		t.Fatalf("重放不应改动章节号：首次 %d，重放 %d", first.ChapterNo, second.ChapterNo)
	}

	rows, distinct := countChapterNos(t, db, bookID)
	if rows != 1 || distinct != 1 {
		t.Fatalf("同键重复提交只应留一行：%d 行 / %d 个序号", rows, distinct)
	}

	// 重放不能顺手把正文覆盖掉：那一章的线上内容仍应是第一次写进去的，
	// 后续更新走 UpdateChapter/autosave，而不是偷偷在建章接口里改。
	var title, body string
	if err := db.Raw(`SELECT title, content_text FROM novel_chapters WHERE id = ?`,
		first.ID).Row().Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	if title != "第一章" || body != "第一次提交的正文。" {
		t.Fatalf("重放不应改写既有章节，实际 title=%q body=%q", title, body)
	}
}

// TestSaveChapterCreateKeyConcurrent 并发重放同一键：只留一行，id 全部相同。
func TestSaveChapterCreateKeyConcurrent(t *testing.T) {
	svc, db := stage5Fixture(t)
	const author int64 = 9812
	bookID := seedBook(t, db, author, "free", 0)

	const workers = 6
	ids := make([]int64, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ch, err := svc.SaveChapter(context.Background(), bookID, author, novel.ChapterInput{
				ContentText: "并发的同一笔建章。",
				CreateKey:   "idem-chapter-race",
			})
			errs[i] = err
			if ch != nil {
				ids[i] = ch.ID
			}
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("第 %d 路并发重放失败: %v", i, err)
		}
	}
	for i := 1; i < workers; i++ {
		if ids[i] != ids[0] {
			t.Fatalf("同键并发应返回同一章：第 0 路 id=%d，第 %d 路 id=%d", ids[0], i, ids[i])
		}
	}
	rows, distinct := countChapterNos(t, db, bookID)
	if rows != 1 || distinct != 1 {
		t.Fatalf("同键并发只应留一行：%d 行 / %d 个序号", rows, distinct)
	}
}

// TestSaveChapterWithoutCreateKeyStillCreates 不带键时行为不变。
func TestSaveChapterWithoutCreateKeyStillCreates(t *testing.T) {
	svc, db := stage5Fixture(t)
	const author int64 = 9813
	bookID := seedBook(t, db, author, "free", 0)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if _, err := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{
			ContentText: "没有幂等键的一笔。",
		}); err != nil {
			t.Fatalf("第 %d 次建章失败: %v", i+1, err)
		}
	}
	rows, distinct := countChapterNos(t, db, bookID)
	if rows != 2 || distinct != 2 {
		t.Fatalf("不带键应每次新建：%d 行 / %d 个序号", rows, distinct)
	}
}

// TestSaveChapterCreateKeyScopedPerBook 同一个键在两本书上互不影响。
//
// 唯一索引是 (book_id, create_key)：客户端把键在多个作品间复用（例如同一个
// 页面模板生成的固定键）也不该串书。
func TestSaveChapterCreateKeyScopedPerBook(t *testing.T) {
	svc, db := stage5Fixture(t)
	const author int64 = 9814
	bookA := seedBook(t, db, author, "free", 0)
	bookB := seedBook(t, db, author, "free", 0)
	ctx := context.Background()

	a, err := svc.SaveChapter(ctx, bookA, author, novel.ChapterInput{
		ContentText: "A 书的第一章。", CreateKey: "idem-shared",
	})
	if err != nil {
		t.Fatalf("A 书建章失败: %v", err)
	}
	b, err := svc.SaveChapter(ctx, bookB, author, novel.ChapterInput{
		ContentText: "B 书的第一章。", CreateKey: "idem-shared",
	})
	if err != nil {
		t.Fatalf("B 书建章失败: %v", err)
	}
	if a.ID == b.ID {
		t.Fatal("不同作品的同名幂等键不应命中同一章")
	}
	if a.Replayed || b.Replayed {
		t.Fatal("两本书各自首次建章都不应标记为重放")
	}
}

// TestChapterCreateKeyUniqueIndex 直接验证迁移建出来的索引本身。
//
// 上面几个用例走的是作品行锁串行化那条路（同一本书的建章被 FOR UPDATE
// 串起来），唯一索引是锁失效时的兜底，正常时序下走不到。这里绕过 service
// 直接写 SQL，确认 (book_id, create_key) 确实唯一，且空键不受限制 ——
// 后者一旦写错，所有历史章节会互相冲突。
func TestChapterCreateKeyUniqueIndex(t *testing.T) {
	svc, db := stage5Fixture(t)
	const author int64 = 9815
	bookID := seedBook(t, db, author, "free", 0)
	ctx := context.Background()

	base, err := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{ContentText: "占位。"})
	if err != nil {
		t.Fatalf("准备章节失败: %v", err)
	}

	insert := func(no int, key string) error {
		return db.Exec(`INSERT INTO novel_chapters
			(book_id, volume_id, chapter_no, title, status, audit_status, create_key)
			VALUES (?, ?, ?, 'x', 'draft', 'approved', ?)`, bookID, base.VolumeID, no, key).Error
	}

	if err := insert(9001, "idem-sql-conflict"); err != nil {
		t.Fatalf("首次插入失败: %v", err)
	}
	if err := insert(9002, "idem-sql-conflict"); err == nil {
		t.Fatal("同书同 create_key 应被唯一索引拒绝")
	} else if !isUniqueOnIndex(err, chapterCreateKeyIndexName) {
		t.Fatalf("冲突应来自 create_key 索引，实际: %v", err)
	}

	// 空键（历史数据、老客户端）必须可以重复：局部索引排除了空串。
	for _, no := range []int{9003, 9004} {
		if err := insert(no, ""); err != nil {
			t.Fatalf("空 create_key 不应冲突（第 %d 章）: %v", no, err)
		}
	}
}

// chapterCreateKeyIndexName 与 migration 00017 中的索引名保持一致。
const chapterCreateKeyIndexName = "novel_chapters_book_create_key_uniq"

// isUniqueOnIndex 判断错误是否为指定索引的唯一冲突。
func isUniqueOnIndex(err error, index string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == index
}
