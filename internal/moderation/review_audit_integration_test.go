//go:build integration

package moderation_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 阶段 9 修正的端到端验证：novel_reviews 补上 status 列之后，
// 审核动作既能改写状态，也能把分数从 book.bayesian_rating 上正确地加减。

// TestReviewApprovalFlipsStatusAndRating 人工通过待审书评时：
// 状态变 approved，且 book.bayesian_rating 反映新增的这条评价。
func TestReviewApprovalFlipsStatusAndRating(t *testing.T) {
	db := testdb.Start(t)
	ctx := context.Background()
	catID := seedReviewFixture(t, db)

	var reviewID int64
	if err := db.Raw(`
		INSERT INTO novel_reviews
			(book_id, user_id, rating, attitude, tags, title, content,
			 read_chapters_snap, read_seconds_snap, is_full_subscriber, weight_score,
			 status, created_at, updated_at)
		VALUES (1, 1, 5, 'recommend', '[]'::jsonb, '待审', '内容',
		        10, 1800, TRUE, 3.00, 'pending', now(), now())
		RETURNING id`).Scan(&reviewID).Error; err != nil {
		t.Fatalf("插入待审书评失败: %v (cat=%d)", err, catID)
	}

	// 单条书评不足以改变先验分（800），先断言基线。
	assertRating(t, db, 1, 800, 0)

	svc := moderation.NewAuditService(moderation.AuditOptions{DB: db, Log: testLogger()})
	taskID := insertModerationTask(t, db, moderation.TargetNovelReview, reviewID, 1, "待审")

	if err := svc.Review(ctx, moderation.ReviewDecision{
		TaskID: taskID, Action: "approve", ReviewerID: 9,
	}); err != nil {
		t.Fatalf("审核通过失败: %v", err)
	}

	var status string
	if err := db.Raw(`SELECT status FROM novel_reviews WHERE id = ?`, reviewID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "approved" {
		t.Fatalf("status = %q, want approved（此前该语句会因缺列直接报错）", status)
	}

	// 一条全订 5 星：den=1300, num=4000+1500=5500 → 200*5500/1300 = 846.15 → 846
	assertRating(t, db, 1, 846, 1)
}

// TestReviewRejectionRemovesFromRating 驳回已通过的书评必须把分数减回去。
func TestReviewRejectionRemovesFromRating(t *testing.T) {
	db := testdb.Start(t)
	ctx := context.Background()
	seedReviewFixture(t, db)

	var reviewID int64
	if err := db.Raw(`
		INSERT INTO novel_reviews
			(book_id, user_id, rating, attitude, tags, title, content,
			 read_chapters_snap, read_seconds_snap, is_full_subscriber, weight_score,
			 status, created_at, updated_at)
		VALUES (1, 1, 5, 'recommend', '[]'::jsonb, '已过', '内容',
		        10, 1800, TRUE, 3.00, 'approved', now(), now())
		RETURNING id`).Scan(&reviewID).Error; err != nil {
		t.Fatal(err)
	}
	// 先按「已有一条全订 5 星」重算一次，让物化分数与数据一致。
	if err := db.Exec(`
		UPDATE novel_books SET bayesian_rating = 8.46, rating_count = 1 WHERE id = 1`).Error; err != nil {
		t.Fatal(err)
	}

	svc := moderation.NewAuditService(moderation.AuditOptions{DB: db, Log: testLogger()})
	taskID := insertModerationTask(t, db, moderation.TargetNovelReview, reviewID, 1, "已过")

	if err := svc.Review(ctx, moderation.ReviewDecision{
		TaskID: taskID, Action: "reject", ReviewerID: 9,
	}); err != nil {
		t.Fatalf("驳回失败: %v", err)
	}

	var status string
	db.Raw(`SELECT status FROM novel_reviews WHERE id = ?`, reviewID).Scan(&status)
	if status != "rejected" {
		t.Fatalf("status = %q, want rejected", status)
	}
	// 被驳回后没有任何有效评价 → 退回先验 8.00，人数归零。
	assertRating(t, db, 1, 800, 0)
}

// TestReviewApproveIsIdempotent 重复通过同一任务不重复重算、不报错。
func TestReviewApproveIsIdempotent(t *testing.T) {
	db := testdb.Start(t)
	ctx := context.Background()
	seedReviewFixture(t, db)

	var reviewID int64
	db.Raw(`
		INSERT INTO novel_reviews
			(book_id, user_id, rating, attitude, tags, title, content,
			 read_chapters_snap, read_seconds_snap, is_full_subscriber, weight_score,
			 status, created_at, updated_at)
		VALUES (1, 1, 4, 'recommend', '[]'::jsonb, '', '内容',
		        10, 1800, FALSE, 1.00, 'pending', now(), now())
		RETURNING id`).Scan(&reviewID)

	svc := moderation.NewAuditService(moderation.AuditOptions{DB: db, Log: testLogger()})
	taskID := insertModerationTask(t, db, moderation.TargetNovelReview, reviewID, 1, "待审")
	decision := moderation.ReviewDecision{TaskID: taskID, Action: "approve", ReviewerID: 9}

	if err := svc.Review(ctx, decision); err != nil {
		t.Fatalf("第一次通过失败: %v", err)
	}
	if err := svc.Review(ctx, decision); err != nil {
		t.Fatalf("第二次通过应幂等成功: %v", err)
	}
	// 1 条普通 4 星：den=1100, num=4000+400=4400 → 200*4400/1100 = 800
	assertRating(t, db, 1, 800, 1)
}

// TestBindTargetRewritesTaskTarget 两阶段绑定：先建任务（指向作品），
// 拿到真实书评 id 后回填，审核才作用到正确那一行。
func TestBindTargetRewritesTaskTarget(t *testing.T) {
	db := testdb.Start(t)
	ctx := context.Background()
	seedReviewFixture(t, db)

	var reviewID int64
	db.Raw(`
		INSERT INTO novel_reviews
			(book_id, user_id, rating, attitude, tags, title, content,
			 read_chapters_snap, read_seconds_snap, is_full_subscriber, weight_score,
			 status, created_at, updated_at)
		VALUES (1, 1, 5, 'recommend', '[]'::jsonb, '', '内容',
		        10, 1800, FALSE, 1.00, 'pending', now(), now())
		RETURNING id`).Scan(&reviewID)

	// 任务初始 target_id 是 book_id（Gate 阶段还不知道书评 id）。
	taskID := insertModerationTask(t, db, moderation.TargetNovelReview, 1, 1, "内容")

	svc := moderation.NewAuditService(moderation.AuditOptions{DB: db, Log: testLogger()})
	if err := svc.BindTarget(ctx, taskID, reviewID); err != nil {
		t.Fatalf("BindTarget: %v", err)
	}

	var targetID int64
	db.Raw(`SELECT target_id FROM moderation_tasks WHERE id = ?`, taskID).Scan(&targetID)
	if targetID != reviewID {
		t.Fatalf("target_id = %d, want %d（必须回填为书评 id）", targetID, reviewID)
	}

	// 通过后应命中书评行本身。
	if err := svc.Review(ctx, moderation.ReviewDecision{
		TaskID: taskID, Action: "approve", ReviewerID: 9,
	}); err != nil {
		t.Fatal(err)
	}
	var status string
	db.Raw(`SELECT status FROM novel_reviews WHERE id = ?`, reviewID).Scan(&status)
	if status != "approved" {
		t.Fatalf("书评状态 = %q, want approved", status)
	}
}

// ---- 测试夹具 ----

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// seedReviewFixture 建一个用户、一个分类、一本书。
func seedReviewFixture(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	if err := db.Exec(`INSERT INTO users (id, username, email)
		VALUES (1,'reviewer','reviewer@example.com') ON CONFLICT (id) DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}
	var catID int64
	if err := db.Raw(`INSERT INTO content_categories (content_type, name, slug, path)
		VALUES ('novel', '书评测试分类', 'review-cat', '/review-cat') RETURNING id`).
		Scan(&catID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO novel_books (id, author_id, category_id, title)
		VALUES (1, 2, ?, '待评之书')`, catID).Error; err != nil {
		t.Fatal(err)
	}
	return catID
}

// insertModerationTask 建一条待审任务并返回 id。
func insertModerationTask(t *testing.T, db *gorm.DB, targetType string, targetID, authorID int64, content string) int64 {
	t.Helper()
	var taskID int64
	if err := db.Raw(`
		INSERT INTO moderation_tasks
			(target_type, target_id, author_id, content_snapshot, risky_snippets, status)
		VALUES (?, ?, ?, ?, '[]'::jsonb, 'pending')
		RETURNING id`, targetType, targetID, authorID, content).Scan(&taskID).Error; err != nil {
		t.Fatalf("建审核任务失败: %v", err)
	}
	return taskID
}

// assertRating 断言作品的贝叶斯分（百分之一分）与评价数。
func assertRating(t *testing.T, db *gorm.DB, bookID int64, wantHundredths int64, wantCount int64) {
	t.Helper()
	var row struct {
		Rating string `gorm:"column:bayesian_rating"`
		Count  int64  `gorm:"column:rating_count"`
	}
	if err := db.Raw(`SELECT bayesian_rating::text AS bayesian_rating, rating_count
		FROM novel_books WHERE id = ?`, bookID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if got := parseHundredths(t, row.Rating); got != wantHundredths {
		t.Fatalf("bayesian_rating = %d, want %d（原始 %s）", got, wantHundredths, row.Rating)
	}
	if row.Count != wantCount {
		t.Fatalf("rating_count = %d, want %d", row.Count, wantCount)
	}
}

// parseHundredths 把 "8.46" 解析成 846（手写定点，不用浮点）。
func parseHundredths(t *testing.T, s string) int64 {
	t.Helper()
	var v int64
	frac := 0
	dot := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '.':
			dot = true
		case c >= '0' && c <= '9':
			if dot {
				if frac >= 2 {
					continue
				}
				frac++
			}
			v = v*10 + int64(c-'0')
		}
	}
	for frac < 2 {
		v *= 10
		frac++
	}
	return v
}
