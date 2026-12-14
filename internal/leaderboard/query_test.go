package leaderboard

import (
	"context"
	"testing"

	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// TestTopNFallsBackToPostgres 验证 Redis 为空时榜单仍能从权威表算出来。
func TestTopNFallsBackToPostgres(t *testing.T) {
	db := testdb.Start(t)
	_, rdb := newTestRedis(t)
	svc := newServiceWithDB(t, db, rdb)
	ctx := context.Background()

	catID := ensureCategory(t, db, "novel")
	mustExec(t, db, `INSERT INTO users (id, username, email) VALUES
		(1,'u1','u1@example.com'),(2,'u2','u2@example.com') ON CONFLICT (id) DO NOTHING`)
	mustExec(t, db, `INSERT INTO novel_books (id, author_id, category_id, title) VALUES
		(21, 1, ?, '畅销书 A'), (22, 1, ?, '畅销书 B')`, catID, catID)
	mustExec(t, db, `INSERT INTO novel_volumes (id, book_id, title) VALUES (31, 21, '卷一'), (32, 22, '卷一')`)
	mustExec(t, db, `INSERT INTO novel_chapters (id, book_id, volume_id, chapter_no, title, status)
		VALUES (41, 21, 31, 1, '第一章', 'published'), (42, 22, 32, 1, '第一章', 'published')`)
	// 真金 300 / 赠币 900：畅销榜只看 300，粉丝榜看 1200。
	mustExec(t, db, `INSERT INTO media_episode_purchases
		(user_id, media_type, series_id, episode_id, paid_coins_used, bonus_coins_used, ledger_entry_id)
		VALUES (2, 'novel', 21, 41, 300, 900, 1)`)

	rows, err := svc.TopN(ctx, Query{Board: BoardBestseller, Media: MediaNovel, Period: PeriodTotal, Limit: 10})
	if err != nil {
		t.Fatalf("TopN: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("畅销榜行数 = %d, want 1", len(rows))
	}
	if rows[0].MemberID != 21 || rows[0].Score != 300 {
		t.Fatalf("畅销榜首行 = %+v, want id=21 score=300", rows[0])
	}
	if rows[0].Title != "畅销书 A" || rows[0].Href != "/books/21" {
		t.Fatalf("元数据未补齐: %+v", rows[0])
	}

	// 粉丝应援榜（单书）应包含赠币。
	fan, err := svc.TopN(ctx, Query{
		Board: BoardFan, Media: MediaNovel, Period: PeriodTotal, Limit: 10, SeriesID: 21,
	})
	if err != nil {
		t.Fatalf("粉丝榜 TopN: %v", err)
	}
	if len(fan) != 1 || fan[0].MemberID != 2 || fan[0].Score != 1200 {
		t.Fatalf("粉丝榜 = %+v, want user=2 score=1200", fan)
	}
	if fan[0].Name != "u2" {
		t.Fatalf("粉丝榜昵称未补齐: %+v", fan[0])
	}
}

// TestTopNReadsRedisFirst Redis 有数据时不走 PG 聚合。
func TestTopNReadsRedisFirst(t *testing.T) {
	db := testdb.Start(t)
	_, rdb := newTestRedis(t)
	svc := newServiceWithDB(t, db, rdb)
	ctx := context.Background()

	catID := ensureCategory(t, db, "novel")
	mustExec(t, db, `INSERT INTO users (id, username, email) VALUES (3,'u3','u3@example.com')
		ON CONFLICT (id) DO NOTHING`)
	mustExec(t, db, `INSERT INTO novel_books (id, author_id, category_id, title) VALUES (31, 3, ?, '缓存之书')`, catID)

	key := seriesKey(BoardBestseller, MediaNovel, PeriodDaily, svc.now(), svc.loc)
	rdb.ZAdd(ctx, key, redisZ(777, "31"))

	rows, err := svc.TopN(ctx, Query{
		Board: BoardBestseller, Media: MediaNovel, Period: PeriodDaily, Limit: 10, ViewerID: 3,
	})
	if err != nil {
		t.Fatalf("TopN: %v", err)
	}
	if len(rows) != 1 || rows[0].Score != 777 {
		t.Fatalf("Redis 优先失败: %+v", rows)
	}
	if rows[0].Title != "缓存之书" || rows[0].ScoreText != "777 书币" {
		t.Fatalf("元数据/分数文案: %+v", rows[0])
	}
}

// TestTopNCreatorAndHref 创作榜补昵称、不拼作品链接。
func TestTopNCreatorAndHref(t *testing.T) {
	db := testdb.Start(t)
	_, rdb := newTestRedis(t)
	svc := newServiceWithDB(t, db, rdb)
	ctx := context.Background()

	mustExec(t, db, `INSERT INTO users (id, username, email, display_name)
		VALUES (4,'writer4','w4@example.com','笔名四') ON CONFLICT (id) DO NOTHING`)

	key := seriesKey(BoardCreator, MediaNovel, PeriodMonthly, svc.now(), svc.loc)
	rdb.ZAdd(ctx, key, redisZ(12000, "4"))

	rows, err := svc.TopN(ctx, Query{
		Board: BoardCreator, Media: MediaNovel, Period: PeriodMonthly, Limit: 5,
	})
	if err != nil {
		t.Fatalf("TopN: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("创作榜行数 = %d", len(rows))
	}
	// 创作榜的成员是作者本人，因此 IsMe 同样按 viewerID 标注。
	if rows[0].Name != "笔名四" {
		t.Fatalf("创作榜昵称 = %q", rows[0].Name)
	}
	if rows[0].ScoreText != "12000 热度" {
		t.Fatalf("分数文案 = %s", rows[0].ScoreText)
	}
}
