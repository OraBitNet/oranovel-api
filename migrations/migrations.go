// Package migrations 内嵌唯一的 Goose SQL 迁移流并按版本执行。
//
// 新版使用单一 goose_db_version 表。业务模块不再拥有独立迁移流，
// 迁移文件只表达目标安装基线，不依赖运行时插件或模块启停状态。
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strings"

	"github.com/pressly/goose/v3"

	"git.orabit.net/orabit/oranovel-api/internal/database"
)

//go:embed sql/*.sql
var coreFS embed.FS

// Core 返回核心迁移文件系统（路径已去掉 sql/ 前缀，供 goose 直接使用）。
func Core() (fs.FS, error) {
	sub, err := fs.Sub(coreFS, "sql")
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// Up 执行全部待执行迁移，返回执行数量。
//
// 多节点安全：整个 Up 过程持有 PostgreSQL advisory lock，多台机器同时启动时
// 只有一个真正执行，其余在锁上等待、拿到锁后发现已是最新版本直接返回。
// 这不是可选优化——没有它，多副本部署时后到的 goose 实例会阻塞在
// goose_db_version 的行锁上，表现为启动超时与反复重启。
//
// 注意：不要调用 provider.Close()——goose 的 Close 会关闭调用方传入的 *sql.DB。
func Up(ctx context.Context, db *sql.DB, logger *slog.Logger) (int, error) {
	lock, err := database.AcquireLock(ctx, db, database.LockMigration, "migration")
	if err != nil {
		return 0, fmt.Errorf("获取迁移锁失败: %w", err)
	}
	defer func() {
		if relErr := lock.Release(); relErr != nil {
			logger.Warn("释放迁移锁失败", "err", relErr)
		}
	}()

	files, err := Core()
	if err != nil {
		return 0, err
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files)
	if err != nil {
		return 0, fmt.Errorf("初始化迁移器失败: %w", err)
	}
	// 只执行尚未应用的版本：goose 默认会重跑 fail-on-missing 检查但不会重放已应用迁移，
	// 这里显式用 UpTo 当前最高版本，避免在已安装库上反复扫描。
	results, err := provider.Up(ctx)
	if err != nil {
		return len(results), fmt.Errorf("执行迁移失败: %w", err)
	}
	for _, r := range results {
		logger.Info("迁移已执行", "version", r.Source.Version, "name", r.Source.Path, "duration_ms", r.Duration.Milliseconds())
	}

	return len(results), nil
}

// Status 返回当前版本与待执行数量，安装器与健康检查使用。
func Status(ctx context.Context, db *sql.DB) (version int64, pending int, err error) {
	files, err := Core()
	if err != nil {
		return 0, 0, err
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files)
	if err != nil {
		return 0, 0, err
	}
	version, err = provider.GetDBVersion(ctx)
	if err != nil {
		return 0, 0, err
	}
	statuses, err := provider.Status(ctx)
	if err != nil {
		return version, 0, err
	}
	for _, st := range statuses {
		if st.State == goose.StatePending {
			pending++
		}
	}
	return version, pending, nil
}

// DownTo 回滚到指定版本（不含），返回回滚数量。
//
// 只用于升级失败时回退到升级前的版本：goose 的 Down 会执行每个迁移文件里的
// -- +goose Down 段，因此每个迁移都必须写可用的 Down（本项目全部具备）。
func DownTo(ctx context.Context, db *sql.DB, target int64, logger *slog.Logger) (int, error) {
	files, err := Core()
	if err != nil {
		return 0, err
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files)
	if err != nil {
		return 0, fmt.Errorf("初始化迁移器失败: %w", err)
	}
	current, err := provider.GetDBVersion(ctx)
	if err != nil {
		return 0, err
	}
	if current <= target {
		return 0, nil
	}
	results, err := provider.DownTo(ctx, target)
	if err != nil {
		return len(results), fmt.Errorf("回滚迁移失败: %w", err)
	}
	for _, r := range results {
		logger.Warn("迁移已回滚", "version", r.Source.Version, "name", r.Source.Path)
	}
	return len(results), nil
}

// Current 返回当前数据库版本（无迁移时返回 0）。
func Current(ctx context.Context, db *sql.DB) (int64, error) {
	files, err := Core()
	if err != nil {
		return 0, err
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, files)
	if err != nil {
		return 0, fmt.Errorf("初始化迁移器失败: %w", err)
	}
	return provider.GetDBVersion(ctx)
}

// List 返回内置的迁移文件名（按版本排序），契约测试用它确认命名连续。
func List() ([]string, error) {
	files, err := Core()
	if err != nil {
		return nil, err
	}
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}
