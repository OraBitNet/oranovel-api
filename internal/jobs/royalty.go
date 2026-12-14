package jobs

import (
	"context"
	"time"
)

// TaskRoyaltyStatementBuild 生成上一个自然月的稿酬对账单。
const TaskRoyaltyStatementBuild = "royalty:statement_build"

// RoyaltyStatementBuild 按月聚合 royalty_cash 入账，生成稿酬对账单。
//
// 期间取「站点时区下的上一个自然月」：cron 在每月 1 日触发，此时上月已完整
// 结束。聚合本身幂等（合同 + 期间唯一、明细按入账唯一），补跑或重复触发都
// 不会产生重复单据；期间无入账的合同不生成空单据。
func RoyaltyStatementBuild(ctx context.Context, d Deps) (int, error) {
	if d.Signing == nil {
		return 0, nil
	}
	loc := d.Loc
	if loc == nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	// 本月 1 日往前推一个月 = 上个自然月 1 日。
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc).AddDate(0, -1, 0)
	end := start.AddDate(0, 1, 0)
	res, err := d.Signing.BuildStatements(ctx, start, end)
	if err != nil {
		return 0, err
	}
	if res.Statements > 0 {
		d.Log.Info("稿酬对账单生成完成",
			"period", start.Format("2006-01"),
			"statements", res.Statements, "items", res.Items)
	}
	return res.Statements, nil
}
