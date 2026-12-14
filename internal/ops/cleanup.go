package ops

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

// 可清理的日志分类。资金审计（financial）与运行日志（system/task）不在其中。
const (
	CleanupOperation = CategoryOperation
	CleanupSecurity  = CategorySecurity
)

// ErrCleanupForbidden 表示试图清理不允许清理的分类。
var ErrCleanupForbidden = errors.New("该分类不允许清理（资金审计与运行日志不在清理范围内）")

// ErrCleanupNeedsBefore 表示未给出 cutoff。
var ErrCleanupNeedsBefore = errors.New("必须指定清理截止时间")

// ErrCleanupFutureCutoff 表示截止时间晚于当前时间（通常是调用方传错）。
var ErrCleanupFutureCutoff = errors.New("清理截止时间不能晚于当前时间")

// CleanupResult 是清理结果。
type CleanupResult struct {
	Category string `json:"category"`
	Before   string `json:"before"`
	DryRun   bool   `json:"dry_run"`
	Deleted  int64  `json:"deleted"`
	Batches  int    `json:"batches"`
}

// cleanupBatchSize 是每批删除行数。分批 + 短事务避免长时间锁表。
const cleanupBatchSize = 1000

// maxCleanupBatches 防止单次调用无限跑；超过说明参数异常。
const maxCleanupBatches = 10_000

// Cleaner 负责按分类与时间分批清理审计日志。
type Cleaner struct {
	db *gorm.DB
}

// NewCleaner 构造清理器。
func NewCleaner(db *gorm.DB) *Cleaner { return &Cleaner{db: db} }

// Clean 执行（或预览）清理。
//
// 只允许 operation / security 两类。若 cutoff 晚于现在，视为配置错误而拒绝。
func (c *Cleaner) Clean(ctx context.Context, category string, before time.Time, dryRun bool) (CleanupResult, error) {
	if category == "" {
		category = CleanupOperation
	}
	result := CleanupResult{Category: category, DryRun: dryRun}
	if category != CleanupOperation && category != CleanupSecurity {
		return result, ErrCleanupForbidden
	}
	if before.IsZero() {
		return result, ErrCleanupNeedsBefore
	}
	if before.After(time.Now().UTC()) {
		return result, ErrCleanupFutureCutoff
	}
	result.Before = before.UTC().Format(time.RFC3339)

	if c == nil || c.db == nil {
		return result, nil
	}

	if dryRun {
		var n int64
		err := c.db.WithContext(ctx).Table("audit_logs").
			Where("category = ? AND created_at < ?", category, before).Count(&n).Error
		result.Deleted = n
		return result, err
	}

	for batch := 0; batch < maxCleanupBatches; batch++ {
		// 主键游标删除：每批 1000 行、独立语句，避免一次性长事务。
		res := c.db.WithContext(ctx).Exec(`
			DELETE FROM audit_logs
			WHERE id IN (
				SELECT id FROM audit_logs
				WHERE category = ? AND created_at < ?
				ORDER BY id
				LIMIT ?
			)`, category, before, cleanupBatchSize)
		if res.Error != nil {
			return result, res.Error
		}
		if res.RowsAffected == 0 {
			return result, nil
		}
		result.Deleted += res.RowsAffected
		result.Batches++
		if res.RowsAffected < cleanupBatchSize {
			return result, nil
		}
	}
	return result, errors.New("清理批次超过上限，请缩小时间范围后重试")
}
