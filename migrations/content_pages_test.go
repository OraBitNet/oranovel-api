package migrations_test

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"strings"
	"testing"

	"git.orabit.net/orabit/oranovel-api/migrations"
)

// SQLSTATE 常量：PostgreSQL 错误码。断言具体错误码而不是「报错了」，
// 因为约束写错时语句往往仍会失败，只是失败原因换了另一个。
const (
	sqlStateForeignKey = "23503"
	sqlStateCheck      = "23514"
	sqlStateUnique     = "23505"
)

// TestContentPagesConstraints 验证 00018 的约束真的在数据库层生效。
//
// 为什么不能只靠 TestMigrationsApplyOnFreshDatabase：那个用例只证明
// 「Up 能被接受、Down 能被接受」。如果复合外键写成普通外键、CHECK 表达式
// 写错方向，Up/Down 一样会通过——而服务层正是依赖这些约束兜底的。
// 这里逐条制造非法数据，要求数据库明确拒绝。
func TestContentPagesConstraints(t *testing.T) {
	ctx := context.Background()
	db := startPostgres(t)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := migrations.Up(ctx, db, log); err != nil {
		t.Fatalf("执行迁移失败: %v", err)
	}

	pageA := insertPage(t, db, "constraint-page-a")
	pageB := insertPage(t, db, "constraint-page-b")
	revA := insertRevision(t, db, pageA, 1)

	t.Run("A 页指针不能指向 B 页的快照", func(t *testing.T) {
		// 复合外键 (published_revision_id, id) → (id, page_id) 的核心价值。
		// 普通外键只能保证「快照存在」，无法阻止跨页指向。
		_, err := db.ExecContext(ctx,
			`UPDATE content_pages SET status = 'published', published_revision_id = $1 WHERE id = $2`,
			revA, pageB)
		wantSQLState(t, err, sqlStateForeignKey)
	})

	t.Run("已发布但没有快照指针", func(t *testing.T) {
		_, err := db.ExecContext(ctx,
			`UPDATE content_pages SET status = 'published' WHERE id = $1`, pageA)
		wantSQLState(t, err, sqlStateCheck)
	})

	t.Run("草稿态却带着快照指针", func(t *testing.T) {
		_, err := db.ExecContext(ctx,
			`UPDATE content_pages SET published_revision_id = $1 WHERE id = $2`, revA, pageA)
		wantSQLState(t, err, sqlStateCheck)
	})

	// 合法的发布必须成功，否则上面几条「被拒」可能只是因为整条语句写错了。
	mustExec(t, db,
		`UPDATE content_pages SET status = 'published', published_revision_id = $1 WHERE id = $2`,
		revA, pageA)

	t.Run("已发布页面不能直接软删", func(t *testing.T) {
		// 必须先下架再删，否则线上链接会凭空 404。
		// 服务层拒绝是一层，数据库这层保证绕过服务层也删不掉。
		_, err := db.ExecContext(ctx,
			`UPDATE content_pages SET deleted_at = now() WHERE id = $1`, pageA)
		wantSQLState(t, err, sqlStateCheck)
	})

	t.Run("有快照的页面不能被删除", func(t *testing.T) {
		_, err := db.ExecContext(ctx, `DELETE FROM content_pages WHERE id = $1`, pageA)
		wantSQLState(t, err, sqlStateForeignKey)
	})

	t.Run("slug 唯一且不因软删而释放", func(t *testing.T) {
		slug := "archived-announcement"
		gone := insertPage(t, db, slug)
		mustExec(t, db, `UPDATE content_pages SET deleted_at = now() WHERE id = $1`, gone)

		_, err := db.ExecContext(ctx,
			`INSERT INTO content_pages (slug, kind, title) VALUES ($1, 'page', '重复')`, slug)
		wantSQLState(t, err, sqlStateUnique)
	})

	t.Run("权限点按「编辑可改、上架归管理员」授权", func(t *testing.T) {
		assertCount(t, db, `SELECT COUNT(*) FROM permissions WHERE key LIKE 'pages.%'`, 3,
			"应种子化三个 pages.* 权限点")
		assertCount(t, db, `
			SELECT COUNT(*) FROM role_permissions rp
			JOIN roles r ON r.id = rp.role_id
			JOIN permissions p ON p.id = rp.permission_id
			WHERE r.key = 'admin' AND p.key LIKE 'pages.%'`, 3,
			"admin 应拥有全部三个权限")
		assertCount(t, db, `
			SELECT COUNT(*) FROM role_permissions rp
			JOIN roles r ON r.id = rp.role_id
			JOIN permissions p ON p.id = rp.permission_id
			WHERE r.key = 'editor' AND p.key IN ('pages.view', 'pages.edit')`, 2,
			"editor 应拥有查看与编辑")
		assertCount(t, db, `
			SELECT COUNT(*) FROM role_permissions rp
			JOIN roles r ON r.id = rp.role_id
			JOIN permissions p ON p.id = rp.permission_id
			WHERE r.key = 'editor' AND p.key = 'pages.publish'`, 0,
			"editor 不应拥有发布权限")
	})
}

// TestUserConsentsConstraints 验证同意留痕的幂等与枚举约束。
//
// 留痕是举证材料：重复提交不能产生重复记录（否则统计同意率会虚高），
// 文档标识与来源也不能写进任意字符串（否则留痕无法按文档版本归集）。
func TestUserConsentsConstraints(t *testing.T) {
	ctx := context.Background()
	db := startPostgres(t)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := migrations.Up(ctx, db, log); err != nil {
		t.Fatalf("执行迁移失败: %v", err)
	}

	var uid int64
	if err := db.QueryRowContext(ctx,
		`INSERT INTO users (username, email) VALUES ('consent-tester', 'consent@example.com') RETURNING id`,
	).Scan(&uid); err != nil {
		t.Fatalf("插入用户失败: %v", err)
	}

	hash := strings.Repeat("b", 64)
	const insert = `INSERT INTO user_consents (user_id, doc_key, doc_version, document_hash, source)
		VALUES ($1, $2, $3, $4, $5)`

	mustExec(t, db, insert, uid, "terms", "1.2", hash, "signup")

	t.Run("同一用户同一文档同一版本只留一条", func(t *testing.T) {
		_, err := db.ExecContext(ctx, insert, uid, "terms", "1.2", hash, "signup")
		wantSQLState(t, err, sqlStateUnique)
	})

	t.Run("新版本可以另起一条", func(t *testing.T) {
		// 版本升级后重新同意必须能落库，唯一键不能把合法留痕也挡掉。
		mustExec(t, db, insert, uid, "terms", "1.3", hash, "reconsent")
	})

	t.Run("文档标识白名单", func(t *testing.T) {
		_, err := db.ExecContext(ctx, insert, uid, "cookies", "1.0", hash, "signup")
		wantSQLState(t, err, sqlStateCheck)
	})

	t.Run("来源白名单", func(t *testing.T) {
		_, err := db.ExecContext(ctx, insert, uid, "privacy", "1.1", hash, "imported")
		wantSQLState(t, err, sqlStateCheck)
	})
}

func insertPage(t *testing.T, db *sql.DB, slug string) int64 {
	t.Helper()

	var id int64
	if err := db.QueryRow(
		`INSERT INTO content_pages (slug, kind, title, body) VALUES ($1, 'page', $2, '正文') RETURNING id`,
		slug, "标题 "+slug,
	).Scan(&id); err != nil {
		t.Fatalf("插入内容页失败: %v", err)
	}
	return id
}

func insertRevision(t *testing.T, db *sql.DB, pageID int64, no int) int64 {
	t.Helper()

	var id int64
	if err := db.QueryRow(
		`INSERT INTO content_page_revisions
			(page_id, revision_no, version, slug, kind, title, body, content_hash)
		 VALUES ($1, $2, '1.0', $3, 'page', '标题', '正文', $4) RETURNING id`,
		pageID, no, "rev-slug", strings.Repeat("a", 64),
	).Scan(&id); err != nil {
		t.Fatalf("插入快照失败: %v", err)
	}
	return id
}

func assertCount(t *testing.T, db *sql.DB, query string, want int, msg string) {
	t.Helper()

	var got int
	if err := db.QueryRow(query).Scan(&got); err != nil {
		t.Fatalf("查询失败: %v\nSQL: %s", err, query)
	}
	if got != want {
		t.Fatalf("%s：期望 %d，实际 %d", msg, want, got)
	}
}
