//go:build integration

package novel

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// TestWithChapterNoRetryAgainstRealConflict 用真实 PostgreSQL 验证重试链路。
//
// 为什么不从 SaveChapter 打进去：它读 MAX(chapter_no) 之前先对作品行取
// FOR UPDATE，而插入章节会因 book_id 外键在该行上取 KEY SHARE 锁 —— 两者
// 互斥，同一本书的建章被串行化，序号冲突在整条链上是构造不出来的。
// 也就是说 SaveChapter 的序号冲突分支是「锁失效时」的兜底，只能绕过它来验。
//
// 这里直接调用重试包装器，attempt 做真实的 INSERT：第一次撞上占位事务持有的
// 唯一索引（23505），退避后第二次换成空号成功。它同时守住两个容易退化的点：
//   - gorm 返回的错误仍能被 errors.As 认成 *pgconn.PgError（否则生产里的
//     重试永远不会触发，409 会直接怼到作者脸上）；
//   - 重试不会留下重复行。
func TestWithChapterNoRetryAgainstRealConflict(t *testing.T) {
	db := testdb.Start(t)

	_, bookID, volID := seedRetryBook(t, db)

	// 占位事务：占住第 1 章但不提交，600ms 后才提交。
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatalf("开启占位事务失败: %v", tx.Error)
	}
	if err := tx.Exec(`INSERT INTO novel_chapters
		(book_id, volume_id, chapter_no, title, status, audit_status)
		VALUES (?, ?, 1, '抢跑的一章', 'draft', 'approved')`, bookID, volID).Error; err != nil {
		_ = tx.Rollback()
		t.Fatalf("占位插入失败: %v", err)
	}
	committed := make(chan struct{})
	go func() {
		time.Sleep(600 * time.Millisecond)
		_ = tx.Commit().Error
		close(committed)
	}()

	attempts := 0
	firstErr := make(chan error, 1)
	err := withChapterNoRetry(context.Background(), chapterNoSaveAttempts, func() error {
		attempts++
		err := db.Exec(`INSERT INTO novel_chapters
			(book_id, volume_id, chapter_no, title, status, audit_status)
			VALUES (?, ?, ?, ?, 'draft', 'approved')`,
			bookID, volID, attempts, DefaultChapterTitle(attempts)).Error
		if attempts == 1 {
			firstErr <- err
		}
		return err
	})
	<-committed

	if err != nil {
		t.Fatalf("冲突后应当重试成功，实际返回 %v", err)
	}
	if attempts != 2 {
		t.Fatalf("应当只重试一次就拿到空号，实际尝试 %d 次", attempts)
	}
	if got := <-firstErr; got == nil || !isChapterNoConflict(got) {
		t.Fatalf("第一次尝试必须是 23505 且能被识别，实际 %v", got)
	}

	var rows, distinct int64
	if err := db.Raw(`SELECT COUNT(*), COUNT(DISTINCT chapter_no) FROM novel_chapters WHERE book_id = ?`,
		bookID).Row().Scan(&rows, &distinct); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || distinct != 2 {
		t.Fatalf("重试不应留下重复行：%d 行 / %d 个序号", rows, distinct)
	}
}

// seedRetryBook 建作者 + 分类 + 作品 + 一卷，返回 (authorID, bookID, volumeID)。
//
// 与 novel_test 包里的 seedBook 同义，但那个在外部测试包里不可见。
func seedRetryBook(t *testing.T, db *gorm.DB) (int64, int64, int64) {
	t.Helper()
	const authorID int64 = 9811
	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (?, ?, ?, 'x') ON CONFLICT DO NOTHING`,
		authorID, "retry-author", "retry-author@x.test").Error; err != nil {
		t.Fatalf("建作者失败: %v", err)
	}

	var catID int64
	if err := db.Raw(`INSERT INTO content_categories
		(content_type, channel, name, slug, path) VALUES ('novel','male','重试','retry-cat','/')
		RETURNING id`).Scan(&catID).Error; err != nil {
		t.Fatalf("建分类失败: %v", err)
	}
	var bookID int64
	if err := db.Raw(`INSERT INTO novel_books
		(author_id, category_id, channel, title, is_vip_contract, paywall_mode,
		 free_chapter_count, price_per_thousand, vip_discount_bp, buyout_price_coins)
		VALUES (?, ?, 'male', '重试测试书', TRUE, 'free', 0, 5, 8000, 3000) RETURNING id`,
		authorID, catID).Scan(&bookID).Error; err != nil {
		t.Fatalf("建作品失败: %v", err)
	}
	var volID int64
	if err := db.Raw(`INSERT INTO novel_volumes (book_id, title, sort_order)
		VALUES (?, '正文', 0) RETURNING id`, bookID).Scan(&volID).Error; err != nil {
		t.Fatalf("建卷失败: %v", err)
	}
	return authorID, bookID, volID
}
