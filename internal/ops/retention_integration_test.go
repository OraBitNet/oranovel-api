package ops_test

import (
	"context"
	"io"
	"log/slog"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/jobs"
)

// auditRetentionDeps 把 jobs.AuditRetention 包成便于断言的闭包。
//
// 放在 ops 的测试里是因为它验证的是「按分类保留」的行为，而该行为的
// 数据前提来自本包的迁移与分类约定。
type retentionRunner struct{ db *gorm.DB }

func auditRetentionDeps(db *gorm.DB) retentionRunner { return retentionRunner{db: db} }

func (r retentionRunner) Run(ctx context.Context, days int) (int, error) {
	return jobs.AuditRetention(ctx, jobs.Deps{
		DB:  r.db,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, days)
}
