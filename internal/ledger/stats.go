package ledger

import (
	"context"

	"git.orabit.net/orabit/oranovel-api/internal/money"
)

// SpentByUser 汇总某用户在指定科目上的累计支出（最小单位，非负）。
//
// 只统计负向分录：`SUM(-delta_minor) WHERE delta_minor < 0`。未指定科目时
// 统计全部资产。给勋章指标这类只读需求用，不参与余额计算，也不做事务。
func (s *Service) SpentByUser(ctx context.Context, userID int64, assets ...money.AssetType) (int64, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return 0, nil
	}
	q := s.db.WithContext(ctx).Table("ledger_entries").
		Where("user_id = ? AND delta_minor < 0", userID)
	if len(assets) > 0 {
		q = q.Where("asset IN ?", assets)
	}
	var total int64
	err := q.Select("COALESCE(SUM(-delta_minor), 0)").Scan(&total).Error
	return total, err
}
