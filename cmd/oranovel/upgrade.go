package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/config"
	"git.orabit.net/orabit/oranovel-api/internal/database"
	"git.orabit.net/orabit/oranovel-api/internal/upgrade"
)

// runUpgrade 执行 jio upgrade [--check]。
//
// 升级只做迁移与回滚，不生成站内备份：升级前的数据保护由部署侧负责
// （PostgreSQL 快照、Docker 数据卷快照等）。
func runUpgrade(ctx context.Context, cfg *config.Config, gdb *gorm.DB, dbm *database.DB,
	log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	check := fs.Bool("check", false, "只检查，不执行")
	if err := fs.Parse(args); err != nil {
		return err
	}
	current, pending, err := upgrade.Check(ctx, dbm.SQL)
	if err != nil {
		return err
	}
	fmt.Printf("当前数据库版本：%d，待执行迁移：%d\n", current, pending)
	if *check {
		return nil
	}
	res, err := upgrade.Run(ctx, upgrade.Options{
		DSN:     cfg.DB.DSN,
		DB:      dbm.SQL,
		Gorm:    gdb,
		Version: cfg.Version,
		Log:     log,
	})
	if err != nil {
		return err
	}
	fmt.Printf("升级完成：%d → %d，执行 %d 条迁移，耗时 %s\n",
		res.FromVersion, res.ToVersion, res.Applied, res.Duration)
	return nil
}
