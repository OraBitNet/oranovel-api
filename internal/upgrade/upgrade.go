// Package upgrade 实现版本升级：执行迁移，失败回滚。
//
// 一次升级包含：
//  1. 读取当前数据库版本与待执行迁移数量；
//  2. 逐条执行迁移；任何一条失败则 DownTo 回滚到升级前的版本；
//  3. 成功后把 installs.version 更新为新版本。
//
// Jio 不提供服务内备份：升级前的数据保护由部署侧负责（PostgreSQL 快照、
// Docker 数据卷快照等），升级流程本身不生成也不依赖站内归档。
//
// 回滚只保证“表结构回到旧版本”；数据层面的破坏性迁移（例如删列）无法自动还原，
// 因此要求所有破坏性迁移必须自己保留数据副本，或在此流程中标注为不可回滚。
package upgrade

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/migrations"
)

// Options 是升级参数。
type Options struct {
	DSN     string
	DB      *sql.DB
	Gorm    *gorm.DB
	Version string // 目标版本（当前二进制版本）
	Log     *slog.Logger
}

// Result 是升级结果。
type Result struct {
	FromVersion int64         `json:"from_version"`
	ToVersion   int64         `json:"to_version"`
	Applied     int           `json:"applied"`
	RolledBack  bool          `json:"rolled_back"`
	Duration    time.Duration `json:"duration_ms"`
}

// Check 返回当前版本与待执行迁移数量（不产生任何修改）。
func Check(ctx context.Context, db *sql.DB) (current int64, pending int, err error) {
	return migrations.Status(ctx, db)
}

// Run 执行升级。
func Run(ctx context.Context, opts Options) (*Result, error) {
	if opts.DB == nil {
		return nil, errors.New("数据库未连接")
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	start := time.Now()
	from, pending, err := migrations.Status(ctx, opts.DB)
	if err != nil {
		return nil, fmt.Errorf("读取迁移状态失败: %w", err)
	}
	res := &Result{FromVersion: from}
	if pending == 0 {
		log.Info("没有待执行的迁移，无需升级", "version", from)
		res.ToVersion = from
		res.Duration = time.Since(start)
		return res, nil
	}

	// 执行迁移；失败则回滚到 from
	applied, err := migrations.Up(ctx, opts.DB, log)
	res.Applied = applied
	if err != nil {
		log.Error("迁移失败，开始回滚", "err", err)
		if rbErr := rollback(ctx, opts.DB, from, log); rbErr != nil {
			return nil, fmt.Errorf("迁移失败且回滚失败（需人工介入）: 迁移=%v 回滚=%v", err, rbErr)
		}
		res.RolledBack = true
		res.Duration = time.Since(start)
		return res, fmt.Errorf("迁移失败，已回滚到版本 %d: %w", from, err)
	}

	to, _, err := migrations.Status(ctx, opts.DB)
	if err != nil {
		return nil, err
	}
	res.ToVersion = to
	res.Duration = time.Since(start)
	if opts.Gorm != nil && opts.Version != "" {
		if err := opts.Gorm.WithContext(ctx).Exec(
			`UPDATE installs SET version = ? WHERE id = (SELECT MAX(id) FROM installs)`,
			opts.Version).Error; err != nil {
			log.Warn("更新 installs.version 失败", "err", err)
		}
	}
	log.Info("升级完成", "from", from, "to", to, "applied", applied,
		"duration_ms", res.Duration.Milliseconds())
	return res, nil
}

func rollback(ctx context.Context, db *sql.DB, target int64, log *slog.Logger) error {
	n, err := migrations.DownTo(ctx, db, target, log)
	if err != nil {
		return err
	}
	log.Warn("已回滚迁移", "count", n, "to", target)
	return nil
}
