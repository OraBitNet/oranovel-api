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
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/money"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 阶段 6 集成测试：段评统计、催更结算（真实账本）、阅读心跳落库、书评门槛与贝叶斯评分。
//
// 这些用例依赖 PostgreSQL（testcontainers 或 TEST_DATABASE_URL），
// 因为它们验证的是 SQL 语义与账本不变量，纯函数测试覆盖不到。

// stage6Fixture 构造带账本的小说服务。
func stage6Fixture(t *testing.T) (*novel.Service, *ledger.Service, *gorm.DB) {
	t.Helper()
	db := testdb.Start(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	led := ledger.NewService(db, time.UTC, log)
	svc := novel.NewService(novel.Options{
		DB: db, Events: event.New(log), Loc: time.UTC,
		Resolver: paywall.NewResolver(nil), Ledger: led, Log: log,
	})
	return svc, led, db
}

// seedUser 建一个可参与资金流的普通用户。
func seedUser(t *testing.T, db *gorm.DB, id int64) {
	t.Helper()
	if err := db.Exec(`INSERT INTO users (id, username, email, password_hash)
		VALUES (?, ?, ?, 'x') ON CONFLICT DO NOTHING`,
		id, "u"+itoa(id), "u"+itoa(id)+"@x.test").Error; err != nil {
		t.Fatalf("建用户 %d 失败: %v", id, err)
	}
}

// seedCoins 给用户真金书币余额（不经任何业务路径）。
func seedCoins(t *testing.T, led *ledger.Service, userID, amount int64) {
	t.Helper()
	if _, err := led.Post(context.Background(), &ledger.Command{
		OperationKey: "seed-coins-" + itoa(userID) + "-" + itoa(amount),
		Reason:       "test_credit",
		Entries: []ledger.Entry{{
			UserID: userID, Asset: string(money.AssetCoinsPaid), DeltaMinor: amount,
			EntryType: "test_credit",
		}},
	}, ledger.Options{}); err != nil {
		t.Fatalf("充值 %d 失败: %v", userID, err)
	}
}

func escrowBalance(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var bal int64
	if err := db.Raw(`
		SELECT COALESCE(a.balance_minor, 0) FROM users u
		LEFT JOIN ledger_accounts a ON a.user_id = u.id AND a.asset = ?
		WHERE u.username = ?`, string(money.AssetStakeEscrow), novel.PlatformUsername).Scan(&bal).Error; err != nil {
		t.Fatal(err)
	}
	return bal
}

// TestParagraphStatRecalc 验证段评计数与 public 评论数一致，且影子评论不计入。
func TestParagraphStatRecalc(t *testing.T) {
	svc, _, db := stage6Fixture(t)
	ctx := context.Background()
	bookID := seedBook(t, db, 301, "free_n_then_paid", 0)
	seedUser(t, db, 3010)

	ch, err := svc.SaveChapter(ctx, bookID, 301, novel.ChapterInput{
		Title: "第 1 章", ContentText: content(3, 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PublishChapter(ctx, ch.ID, 301); err != nil {
		t.Fatal(err)
	}
	paras := ch.Paragraphs()
	if len(paras) != 3 {
		t.Fatalf("应切出 3 段，实际 %d", len(paras))
	}

	for i := 0; i < 2; i++ {
		if _, err := svc.PostParagraphComment(ctx, novel.CommentInput{
			BookID: bookID, ChapterID: ch.ID, ParaHash: paras[0].Hash,
			UserID: 3010, Content: "好看",
		}); err != nil {
			t.Fatalf("发表段评失败: %v", err)
		}
	}
	stats := svc.ChapterParaStats(ctx, ch.ID)
	if stats[paras[0].Hash] != 2 {
		t.Fatalf("段落计数应为 2，实际 %d", stats[paras[0].Hash])
	}

	// 影子评论：SQL 里直接把 visibility_mode 改成 shadow_hidden，模拟审核流转。
	if err := db.Exec(`UPDATE novel_paragraph_comments SET visibility_mode = ?
		WHERE chapter_id = ? AND id = (SELECT MIN(id) FROM novel_paragraph_comments WHERE chapter_id = ?)`,
		novel.CommentShadowHidden, ch.ID, ch.ID).Error; err != nil {
		t.Fatal(err)
	}
	// 重新计算（发表一条新的会触发重算）。
	if _, err := svc.PostParagraphComment(ctx, novel.CommentInput{
		BookID: bookID, ChapterID: ch.ID, ParaHash: paras[0].Hash,
		UserID: 3010, Content: "补一条",
	}); err != nil {
		t.Fatal(err)
	}
	stats = svc.ChapterParaStats(ctx, ch.ID)
	if stats[paras[0].Hash] != 2 {
		t.Fatalf("影子评论不应计入公开计数，实际 %d（期望 2 = 3 条里 1 条影子）", stats[paras[0].Hash])
	}

	// 影子评论只有本人能看到。
	mine, err := svc.ListParagraphComments(ctx, novel.CommentQuery{
		ChapterID: ch.ID, ParaHash: paras[0].Hash, ViewerID: 3010,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mine) != 3 {
		t.Fatalf("本人应看到 3 条，实际 %d", len(mine))
	}
	others, _ := svc.ListParagraphComments(ctx, novel.CommentQuery{
		ChapterID: ch.ID, ParaHash: paras[0].Hash, ViewerID: 3011,
	})
	if len(others) != 2 {
		t.Fatalf("他人应只看到 2 条公开评论，实际 %d", len(others))
	}
}

// TestCommentLikeIdempotent 验证重复点赞不会把计数刷高。
func TestCommentLikeIdempotent(t *testing.T) {
	svc, _, db := stage6Fixture(t)
	ctx := context.Background()
	bookID := seedBook(t, db, 302, "free_n_then_paid", 0)
	seedUser(t, db, 3020)
	seedUser(t, db, 3021)

	ch, _ := svc.SaveChapter(ctx, bookID, 302, novel.ChapterInput{Title: "一", ContentText: content(2, 30)})
	_, _ = svc.PublishChapter(ctx, ch.ID, 302)
	paras := ch.Paragraphs()

	view, err := svc.PostParagraphComment(ctx, novel.CommentInput{
		BookID: bookID, ChapterID: ch.ID, ParaHash: paras[0].Hash, UserID: 3020, Content: "沙发",
	})
	if err != nil {
		t.Fatal(err)
	}

	count, liked, err := svc.ToggleCommentLike(ctx, 3021, view.ID)
	if err != nil || !liked || count != 1 {
		t.Fatalf("首次点赞应 count=1 liked=true，实际 count=%d liked=%v err=%v", count, liked, err)
	}
	count, liked, err = svc.ToggleCommentLike(ctx, 3021, view.ID)
	if err != nil || liked || count != 0 {
		t.Fatalf("再次点赞应取消，实际 count=%d liked=%v err=%v", count, liked, err)
	}
	count, _, _ = svc.ToggleCommentLike(ctx, 3021, view.ID)
	if count != 1 {
		t.Fatalf("第三次应回到 1，实际 %d", count)
	}
}

// TestUrgeSettlementFulfilled 验证达标后奖池进作者稿费、托管归零。
func TestUrgeSettlementFulfilled(t *testing.T) {
	svc, led, db := stage6Fixture(t)
	ctx := context.Background()
	const author, reader1, reader2 = int64(303), int64(3031), int64(3032)
	bookID := seedBook(t, db, author, "free_n_then_paid", 0)
	seedUser(t, db, reader1)
	seedUser(t, db, reader2)
	seedCoins(t, led, reader1, 1000)
	seedCoins(t, led, reader2, 1000)

	stake, err := svc.CreateUrgeStake(ctx, novel.UrgeStakeInput{
		BookID: bookID, UserID: reader1, TargetWords: 1000, DeadlineDays: 1,
		Coins: 100, OperationKey: "urge-a",
	})
	if err != nil {
		t.Fatalf("CreateUrgeStake: %v", err)
	}
	if _, err := svc.ContributeUrge(ctx, novel.UrgeContributeInput{
		StakeID: stake.ID, UserID: reader2, Coins: 300, OperationKey: "urge-b",
	}); err != nil {
		t.Fatalf("ContributeUrge: %v", err)
	}
	if got := escrowBalance(t, db); got != 400 {
		t.Fatalf("托管余额应为 400，实际 %d", got)
	}

	// 达标：基线 0，发布 1200 字。
	ch, _ := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{Title: "加更", ContentText: content(2, 600)})
	if _, err := svc.PublishChapter(ctx, ch.ID, author); err != nil {
		t.Fatal(err)
	}
	// 把截止时间推到过去。
	if err := db.Exec(`UPDATE novel_urge_stakes SET deadline_at = now() - interval '1 minute' WHERE id = ?`,
		stake.ID).Error; err != nil {
		t.Fatal(err)
	}

	res, err := svc.SettleUrgeStakes(ctx, 10)
	if err != nil {
		t.Fatalf("SettleUrgeStakes: %v", err)
	}
	if res.Fulfilled != 1 {
		t.Fatalf("应有 1 条达标结算，实际 %+v", res)
	}
	if got := escrowBalance(t, db); got != 0 {
		t.Fatalf("结算后托管应归零，实际 %d", got)
	}
	var authorCash int64
	if err := db.Raw(`SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = ? AND asset = ?`,
		author, string(money.AssetRoyaltyCash)).Scan(&authorCash).Error; err != nil {
		t.Fatal(err)
	}
	if authorCash != 400 {
		t.Fatalf("作者稿费应为 400，实际 %d", authorCash)
	}

	// 重入：再跑一次不应重复付款。
	if _, err := svc.SettleUrgeStakes(ctx, 10); err != nil {
		t.Fatal(err)
	}
	var after int64
	db.Raw(`SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = ? AND asset = ?`,
		author, string(money.AssetRoyaltyCash)).Scan(&after)
	if after != 400 {
		t.Fatalf("重复结算不应再加钱，实际 %d", after)
	}
}

// TestUrgeSettlementRefunded 验证未达标时逐笔原路退回。
func TestUrgeSettlementRefunded(t *testing.T) {
	svc, led, db := stage6Fixture(t)
	ctx := context.Background()
	const author, reader1, reader2 = int64(304), int64(3041), int64(3042)
	bookID := seedBook(t, db, author, "free_n_then_paid", 0)
	seedUser(t, db, reader1)
	seedUser(t, db, reader2)
	seedCoins(t, led, reader1, 1000)
	seedCoins(t, led, reader2, 1000)

	stake, err := svc.CreateUrgeStake(ctx, novel.UrgeStakeInput{
		BookID: bookID, UserID: reader1, TargetWords: 1000, DeadlineDays: 1,
		Coins: 100, OperationKey: "urge-c",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ContributeUrge(ctx, novel.UrgeContributeInput{
		StakeID: stake.ID, UserID: reader2, Coins: 250, OperationKey: "urge-d",
	}); err != nil {
		t.Fatal(err)
	}
	// 未达标：一个字也不发。
	if err := db.Exec(`UPDATE novel_urge_stakes SET deadline_at = now() - interval '1 minute' WHERE id = ?`,
		stake.ID).Error; err != nil {
		t.Fatal(err)
	}

	res, err := svc.SettleUrgeStakes(ctx, 10)
	if err != nil {
		t.Fatalf("SettleUrgeStakes: %v", err)
	}
	if res.Refunded != 1 {
		t.Fatalf("应有 1 条退款结算，实际 %+v", res)
	}
	if got := escrowBalance(t, db); got != 0 {
		t.Fatalf("退款后托管应归零，实际 %d", got)
	}
	for _, uid := range []int64{reader1, reader2} {
		var bal int64
		db.Raw(`SELECT COALESCE(balance_minor,0) FROM ledger_accounts WHERE user_id = ? AND asset = ?`,
			uid, string(money.AssetCoinsPaid)).Scan(&bal)
		if bal != 1000 {
			t.Fatalf("读者 %d 应全额退回（1000），实际 %d", uid, bal)
		}
	}

	// 状态与贡献行都应落为 refunded。
	var status string
	db.Raw(`SELECT status FROM novel_urge_stakes WHERE id = ?`, stake.ID).Scan(&status)
	if status != novel.StakeRefunded {
		t.Fatalf("合约状态应为 refunded，实际 %s", status)
	}
	var held int64
	db.Raw(`SELECT COUNT(*) FROM novel_urge_contributions WHERE stake_id = ? AND status = ?`,
		stake.ID, novel.ContributionHeld).Scan(&held)
	if held != 0 {
		t.Fatalf("不应残留 held 贡献，实际 %d", held)
	}
}

// TestReviewGateAndBayesUpdate 验证阅读门槛与评分更新。
func TestReviewGateAndBayesUpdate(t *testing.T) {
	svc, _, db := stage6Fixture(t)
	ctx := context.Background()
	const author, reader = int64(305), int64(3051)
	bookID := seedBook(t, db, author, "free_n_then_paid", 0)
	seedUser(t, db, reader)

	// 门槛前：0 章 0 秒，应被拒。
	_, err := svc.UpsertReview(ctx, novel.ReviewInput{
		BookID: bookID, UserID: reader, Rating: 5, Content: "好书",
	})
	if err == nil {
		t.Fatal("未达阅读门槛不应能评价")
	}

	// 造 10 章阅读记录。
	ch, _ := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{Title: "一", ContentText: content(2, 30)})
	_, _ = svc.PublishChapter(ctx, ch.ID, author)
	// chapter_id 有外键且同一章只能有一行，因此走「累计 1800 秒」这一条「或」分支。
	if err := db.Exec(`INSERT INTO novel_chapter_reads (user_id, book_id, chapter_id, read_seconds)
		VALUES (?, ?, ?, 1800)`, reader, bookID, ch.ID).Error; err != nil {
		t.Fatal(err)
	}

	review, err := svc.UpsertReview(ctx, novel.ReviewInput{
		BookID: bookID, UserID: reader, Rating: 5, Content: "好书",
	})
	if err != nil {
		t.Fatalf("达到门槛后应能评价: %v", err)
	}
	if review.Rating != 5 {
		t.Fatalf("评分应为 5，实际 %d", review.Rating)
	}

	var row struct {
		Rating string `gorm:"column:bayesian_rating"`
		Count  int    `gorm:"column:rating_count"`
	}
	if err := db.Raw(`SELECT bayesian_rating::text AS bayesian_rating, rating_count
		FROM novel_books WHERE id = ?`, bookID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	// 1 条普通 5 星：200*4500/1100 = 818 → "8.18"
	if row.Rating != "8.18" {
		t.Fatalf("贝叶斯评分应为 8.18，实际 %q", row.Rating)
	}
	if row.Count != 1 {
		t.Fatalf("评价数应为 1，实际 %d", row.Count)
	}
}

// TestReadFlushAndStats 验证心跳落库与统计（无 Redis 时走直写降级路径）。
func TestReadFlushAndStats(t *testing.T) {
	svc, _, db := stage6Fixture(t)
	ctx := context.Background()
	const author, reader = int64(306), int64(3061)
	bookID := seedBook(t, db, author, "free_n_then_paid", 0)
	seedUser(t, db, reader)
	ch, _ := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{Title: "一", ContentText: content(2, 30)})
	_, _ = svc.PublishChapter(ctx, ch.ID, author)

	// Redis 为 nil → 直接落库。
	for i := 0; i < 3; i++ {
		if err := svc.RecordReadHeartbeat(ctx, reader, bookID, ch.ID, 20, 0); err != nil {
			t.Fatalf("RecordReadHeartbeat: %v", err)
		}
	}
	chapters, seconds, err := svc.ReadStats(ctx, reader, bookID)
	if err != nil {
		t.Fatal(err)
	}
	if chapters != 1 || seconds != 60 {
		t.Fatalf("应为 1 章 60 秒，实际 %d 章 %d 秒", chapters, seconds)
	}

	var shelfSeconds int
	db.Raw(`SELECT COALESCE(total_read_seconds,0) FROM novel_bookshelves WHERE user_id = ? AND book_id = ?`,
		reader, bookID).Scan(&shelfSeconds)
	if shelfSeconds != 60 {
		t.Fatalf("书架累计阅读时长应为 60，实际 %d", shelfSeconds)
	}
}

// TestReadUserDaily verifies the private per-user activity source and the
// summary used by /me. This data must remain distinct from the public aggregate.
func TestReadUserDaily(t *testing.T) {
	svc, _, db := stage6Fixture(t)
	ctx := context.Background()
	const author, reader = int64(315), int64(3151)
	bookID := seedBook(t, db, author, "free_n_then_paid", 0)
	seedUser(t, db, reader)
	ch, _ := svc.SaveChapter(ctx, bookID, author, novel.ChapterInput{Title: "一", ContentText: content(2, 30)})
	_, _ = svc.PublishChapter(ctx, ch.ID, author)

	if err := svc.RecordReadHeartbeat(ctx, reader, bookID, ch.ID, 90, 0); err != nil {
		t.Fatalf("RecordReadHeartbeat: %v", err)
	}

	now := time.Now().In(time.UTC)
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	older := now.AddDate(0, 0, -5).Format("2006-01-02")
	for day, seconds := range map[string]int64{yesterday: 30, older: 120} {
		if err := db.Exec(`INSERT INTO novel_read_user_daily (user_id, day, chapter_id, seconds)
			VALUES (?, ?, ?, ?)`, reader, day, ch.ID, seconds).Error; err != nil {
			t.Fatal(err)
		}
	}

	days, err := svc.UserReadDaily(ctx, reader, now.AddDate(0, 0, -6), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(days) != 3 {
		t.Fatalf("active days = %d, want 3; got %+v", len(days), days)
	}
	if days[len(days)-1].Date != today || days[len(days)-1].Minutes != 1 {
		t.Fatalf("today should have 1 rounded minute, got %+v", days[len(days)-1])
	}

	stats, err := svc.UserReadingStats(ctx, reader, now)
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalSeconds != 60 || stats.TotalChapters != 1 || stats.TotalBooks != 1 {
		t.Fatalf("wrong totals: %+v", stats)
	}
	if stats.Last30Seconds != 210 || stats.ActiveDays != 3 {
		t.Fatalf("wrong daily totals: %+v", stats)
	}
	if stats.CurrentStreak != 2 {
		t.Fatalf("current streak = %d, want 2", stats.CurrentStreak)
	}
}

// TestBookCreationCreatesCircle 验证建书时自动初始化书友圈。
func TestBookCreationCreatesCircle(t *testing.T) {
	_, _, db := stage6Fixture(t)
	bookID := seedBook(t, db, 307, "free_n_then_paid", 0)
	var n int64
	if err := db.Raw(`SELECT COUNT(*) FROM novel_circles WHERE book_id = ?`, bookID).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	// seedBook 直接 INSERT（不经 CreateBook），因此这里只能断言「没有圈时补建」的语义：
	// 真实建书路径见下方的 CreateBook 断言。
	if n != 0 {
		t.Fatalf("直插的测试书不应有圈，实际 %d", n)
	}
	var catID int64
	db.Raw(`SELECT id FROM content_categories WHERE content_type = 'novel' LIMIT 1`).Scan(&catID)
	seedUser(t, db, 307)
	book, err := novel.NewService(novel.Options{DB: db, Loc: time.UTC}).CreateBook(context.Background(), novel.BookInput{
		AuthorID: 307, CategoryID: catID, Title: "带圈的书", Channel: "male",
	})
	if err != nil {
		t.Fatalf("CreateBook: %v", err)
	}
	if err := db.Raw(`SELECT COUNT(*) FROM novel_circles WHERE book_id = ?`, book.ID).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("CreateBook 应自动建圈，实际 %d 条", n)
	}
}
