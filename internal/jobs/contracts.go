package jobs

import "context"

// TaskContractExpiryCheck 每日巡检签约合同与作品授权的到期。
const TaskContractExpiryCheck = "contract:expiry_check"

// ContractExpiryCheck 先发到期提醒，再把已到期的合同与授权置为 expired。
//
// 顺序有意为之：先提醒（命中 30/7/1 天窗口，幂等）再失效，运维从任务日志里
// 能同时看到「提醒了几条」和「今天到期了几份」，便于核对运营通知是否漏发。
func ContractExpiryCheck(ctx context.Context, d Deps) (int, error) {
	if d.Signing == nil {
		return 0, nil
	}
	reminders, err := d.Signing.SendExpiryReminders(ctx)
	if err != nil {
		return reminders, err
	}
	res, err := d.Signing.ExpireDue(ctx)
	if err != nil {
		return reminders + res.Contracts + res.Grants, err
	}
	total := reminders + res.Contracts + res.Grants
	if total > 0 {
		d.Log.Info("签约到期巡检完成",
			"reminders", reminders, "expired_contracts", res.Contracts, "expired_grants", res.Grants)
	}
	return total, nil
}
