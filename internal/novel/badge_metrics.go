package novel

import (
	"context"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// 小说站专属的勋章统计口径。
//
// 这些方法满足 level.MetricFunc，在 internal/novel/module.go 的 Register 里
// 注册给 level 服务。SQL 只读本域表，消费口径通过 ledger 的显式方法，不让
// 核心层反向 import 小说的表结构。
//
// 「已发布」的定义与公开主页一致：soft-delete 为空、过审、可见性 public、
// 未提交删除申请。草稿、待审、隐藏与申请删除中的作品都不计入。

const publishedBookFilter = `
	deleted_at IS NULL AND audit_status = 'approved'
	AND visibility = 'public' AND delete_requested_at IS NULL`

// countPublishedBooks 是「发布作品」指标。
func (s *Service) countPublishedBooks(ctx context.Context, userID int64) (int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return 0, nil
	}
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM novel_books WHERE author_id = ? AND "+publishedBookFilter,
		userID).Scan(&n).Error
	return n, err
}

// sumWrittenWords 是「累计字数」指标，单位与 total_words 相同（字）。
func (s *Service) sumWrittenWords(ctx context.Context, userID int64) (int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return 0, nil
	}
	var total int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COALESCE(SUM(total_words), 0) FROM novel_books WHERE author_id = ? AND "+publishedBookFilter,
		userID).Scan(&total).Error
	return total, err
}

// countChaptersRead 是「已读章节」指标。
func (s *Service) countChaptersRead(ctx context.Context, userID int64) (int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return 0, nil
	}
	var n int64
	err := s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM novel_chapter_reads WHERE user_id = ?", userID).Scan(&n).Error
	return n, err
}

// currentReadingStreak 是「连续阅读天数」指标，复用阅读统计里已有的判定。
func (s *Service) currentReadingStreak(ctx context.Context, userID int64) (int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return 0, nil
	}
	now := time.Now()
	if s.loc != nil {
		now = now.In(s.loc)
	}
	stats, err := s.UserReadingStats(ctx, userID, now)
	if err != nil {
		return 0, err
	}
	return int64(stats.CurrentStreak), nil
}

// spentCoins 返回读者的书币消费（真金 + 赠币），换算成整书币。
//
// 阈值是整数，指标必须与阈值同单位；账本存的是最小单位，因此这里除以 100。
func spentCoins(ctx context.Context, led ledgerSpender, userID int64) (int64, error) {
	if led == nil || userID <= 0 {
		return 0, nil
	}
	minor, err := led.SpentByUser(ctx, userID, money.AssetCoinsPaid, money.AssetCoinsBonus)
	if err != nil {
		return 0, err
	}
	return minor / 100, nil
}

// ledgerSpender 是 *ledger.Service 的最小行为子集，避免在本包 import 账本实现。
type ledgerSpender interface {
	SpentByUser(ctx context.Context, userID int64, assets ...money.AssetType) (int64, error)
}
