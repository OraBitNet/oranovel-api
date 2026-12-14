package leaderboard

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/testutil/testdb"
)

// 这些测试需要真实 PostgreSQL（testcontainers），但**不带** integration 构建标记：
// 原文要求的 `go test -race ./internal/leaderboard/...` 必须能真实执行它们。
// 没有 Docker 时 testdb.Start 会 t.Skip。

func startTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := testdb.Start(t)
	return db
}

func newServiceWithDB(t *testing.T, db *gorm.DB, rdb *redis.Client) *Service {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.UTC
	}
	return &Service{db: db, rdb: rdb, log: slog.New(slog.NewTextHandler(io.Discard, nil)), loc: loc}
}

func redisZ(score float64, member string) redis.Z {
	return redis.Z{Score: score, Member: member}
}

// seedRatingFixture 造一本书 + 3 条全订 4 星评价（达到 ratingMinCount 门槛）。
func seedRatingFixture(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	catID := ensureCategory(t, db, "novel")
	mustExec(t, db, `INSERT INTO users (id, username, email) VALUES
		(1,'u1','u1@example.com'),(2,'u2','u2@example.com'),(3,'u3','u3@example.com')
		ON CONFLICT (id) DO NOTHING`)
	_ = ctx
	mustExec(t, db, `INSERT INTO novel_books (id, author_id, category_id, title, created_at)
		VALUES (11, 1, ?, '口碑之书', NOW())`, catID)
	mustExec(t, db, `INSERT INTO novel_reviews (book_id, user_id, rating, content, is_full_subscriber, weight_score)
		VALUES (11,1,4,'好',TRUE,3.00),(11,2,4,'好',TRUE,3.00),(11,3,4,'好',TRUE,3.00)`)
}

// ensureCategory 复用已有分类或新建一条（content_categories 无唯一约束，
// 因此必须按 name 查一次，避免每次测试堆积垃圾行）。
func ensureCategory(t *testing.T, db *gorm.DB, content string) int64 {
	t.Helper()
	var id int64
	if err := db.Raw(`SELECT id FROM content_categories WHERE content_type = ? AND name = ? LIMIT 1`,
		content, "测试分类").Scan(&id).Error; err != nil {
		t.Fatalf("查分类失败: %v", err)
	}
	if id > 0 {
		return id
	}
	if err := db.Raw(`INSERT INTO content_categories (content_type, name, slug, path)
		VALUES (?, '测试分类', 'test-cat', '/test-cat') RETURNING id`, content).Scan(&id).Error; err != nil {
		t.Fatalf("建分类失败: %v", err)
	}
	return id
}

func mustExec(t *testing.T, db *gorm.DB, sql string, args ...any) {
	t.Helper()
	if err := db.Exec(sql, args...).Error; err != nil {
		t.Fatalf("执行 SQL 失败: %v\nSQL: %s", err, sql)
	}
}
