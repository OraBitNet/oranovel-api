package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/config"
	"git.orabit.net/orabit/oranovel-api/internal/seed"
)

// runSeed 执行 jio seed。
func runSeed(ctx context.Context, cfg *config.Config, gdb *gorm.DB, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("seed", flag.ContinueOnError)
	force := fs.Bool("force", false, "在生产环境也写入演示数据")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sum, err := seed.Demo(ctx, gdb, cfg.Env, seed.Options{Force: *force, Log: log})
	if err != nil {
		return err
	}
	fmt.Printf("演示数据已写入：会员套餐 %d、公告 %d、论坛版块 %d、论坛主题 %d\n",
		sum.Plans, sum.Notices, sum.ForumPlates, sum.ForumTopics)
	return nil
}
