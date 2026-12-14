package migrations_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"git.orabit.net/orabit/oranovel-api/migrations"
)

// TestMigrationsApplyOnFreshDatabase 在全空库上执行当前安装基线并完整回滚，
// 确保基线 Up/Down 都能被 PostgreSQL 接受（文件形状测试看不到 SQL 语义）。
func TestMigrationsApplyOnFreshDatabase(t *testing.T) {
	ctx := context.Background()
	db := startPostgres(t)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := migrations.Up(ctx, db, log); err != nil {
		t.Fatalf("执行迁移失败: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM platform_leaderboards`).Scan(&n); err != nil {
		t.Fatalf("读取榜单种子失败: %v", err)
	}
	if n != 6 {
		t.Fatalf("小说榜单种子应为 6 条，实际 %d", n)
	}
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM campaigns WHERE code = 'daily_read_chest'`).Scan(&n); err != nil {
		t.Fatalf("读取宝箱活动失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("默认阅读宝箱活动应存在，实际 %d", n)
	}

	// Down 也必须能被 PostgreSQL 接受：回滚唯一的安装基线，再重新升级。
	if _, err := migrations.DownTo(ctx, db, 0, log); err != nil {
		t.Fatalf("回滚安装基线失败: %v", err)
	}
	var gone int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'platform_leaderboards'`).Scan(&gone); err != nil {
		t.Fatal(err)
	}
	if gone != 0 {
		t.Fatal("Down 未删除安装基线表")
	}
	if _, err := migrations.Up(ctx, db, log); err != nil {
		t.Fatalf("回滚后重新升级失败: %v", err)
	}

	// 单一迁移流必须只维护 goose_db_version，不再创建核心/插件版本表。
	var versionTables int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name IN ('goose_core_version', 'goose_plugin_version')`).Scan(&versionTables); err != nil {
		t.Fatalf("检查旧迁移版本表失败: %v", err)
	}
	if versionTables != 0 {
		t.Fatalf("不应创建旧的核心或插件版本表，实际 %d 张", versionTables)
	}
	// 再跑一次必须不报错。
	if _, err := migrations.Up(ctx, db, log); err != nil {
		t.Fatalf("重复执行迁移失败: %v", err)
	}
	// 单一路径产品不再保留扩展注册表；重新升级后它必须保持缺失。
	var extensionTables int64
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public' AND table_name = 'extensions'`).Scan(&extensionTables); err != nil {
		t.Fatal(err)
	}
	if extensionTables != 0 {
		t.Fatal("单一渲染路径不应重建 extensions 表")
	}
}
