package jobs

import (
	"context"

	"git.orabit.net/orabit/oranovel-api/internal/ledger"
)

// 账本与生命周期相关的定时任务名。
const (
	TaskExpireBonusCoinLots = "bonus:expire"
	TaskLifecycleSweep      = "lifecycle:sweep"
)

// ExpireBonusCoinLots 把已过期赠币批次置为 expired 并写冲正分录。
//
// 幂等：每个批次的 operation_key 只由批次 id 派生，重复执行不会重复冲正。
func ExpireBonusCoinLots(ctx context.Context, d Deps) (int, error) {
	if d.Wallet == nil && d.Ledger == nil {
		return 0, nil
	}
	var stats ledger.ExpireStats
	var err error
	if d.Wallet != nil {
		stats, err = d.Wallet.ExpireBonusCoinLots(ctx, 500)
	} else {
		stats, err = d.Ledger.ExpireBonusCoinLots(ctx, 500)
	}
	if err != nil {
		return stats.Processed, err
	}
	if stats.Processed > 0 {
		d.Log.Info("赠币过期冲正完成", "processed", stats.Processed, "skipped", stats.Skipped)
	}
	return stats.Processed, nil
}

// LifecycleSweep 每日巡检资产生命周期：自动续费 → 到期挂起 → 挂起超期销毁。
func LifecycleSweep(ctx context.Context, d Deps) (int, error) {
	if d.Lifecycle == nil {
		return 0, nil
	}
	stats, err := d.Lifecycle.Sweep(ctx, 500)
	if err != nil {
		return stats.Renewed + stats.Suspended + stats.Terminated, err
	}
	if stats.Renewed+stats.Suspended+stats.Terminated > 0 {
		d.Log.Info("资产生命周期巡检完成",
			"renewed", stats.Renewed, "renew_failed", stats.RenewFailed,
			"suspended", stats.Suspended, "terminated", stats.Terminated)
	}
	return stats.Renewed + stats.Suspended + stats.Terminated, nil
}
