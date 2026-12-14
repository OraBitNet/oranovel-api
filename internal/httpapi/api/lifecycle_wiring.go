package api

import (
	"context"
	"time"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/core/extension"
	"git.orabit.net/orabit/oranovel-api/internal/lifecycle"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/purchase"
	"git.orabit.net/orabit/oranovel-api/internal/vip"
)

// wireLifecycle 装配资产生命周期引擎与购买落库服务。
func (d *Deps) wireLifecycle(loc *time.Location) {
	if d.DB == nil || d.Ledger == nil {
		return
	}

	vipProv := &lifecycle.VIPProvisioner{DB: d.DB}
	d.Lifecycle = lifecycle.NewService(lifecycle.Options{
		DB:     d.DB,
		Ledger: d.Ledger,
		Log:    d.Log,
		Loc:    loc,
		Provisioners: func(_ context.Context, id string) (contract.Provisioner, bool) {
			// 内置 VIP 履约器：把实例状态映射到 user_memberships。
			if id == lifecycle.ProductVIPMembership {
				return vipProv, true
			}
			// Optional provisioners can be supplied by the process assembly layer.
			if d.ExtDrivers != nil {
				if v, ok := d.ExtDrivers.Get(extension.DriverProvision, id); ok {
					if p, ok := v.(contract.Provisioner); ok {
						return p, true
					}
				}
			}
			return nil, false
		},
	})

	// 购买服务复用同一个付费墙决策器；分成比例按作者 VIP 等级从收益设置里取。
	// 限免数据源（FlashStore）由装配层共享：L1 判定需要读 Redis 缓存，
	// 而缓存由 Asynq 任务 campaign:flash_free_refresh 周期重建。
	d.Flash = paywall.NewFlashStore(d.DB, d.Redis, d.Log)
	d.Resolver = paywall.NewResolver(d.Flash)
	d.Purchases = purchase.NewService(purchase.Options{
		DB:       d.DB,
		Ledger:   d.Ledger,
		Resolver: d.Resolver,
		Log:      d.Log,
		ShareRatio: func(ctx context.Context, authorID, bookID int64) int64 {
			// 分成优先级：作品授权单 > 作者主合同 > VIP 等级比例。
			// 前两级由签约领域派生（实时读合同与授权），都没有约定时才回退到
			// 「创作分成」设置里的等级比例。
			if d.Signing != nil {
				if bp, ok, err := d.Signing.ShareOverrideBP(ctx, bookID); err == nil && ok {
					return int64(bp)
				} else if err != nil {
					d.Log.Warn("读取签约分成比例失败，回退等级比例",
						"book_id", bookID, "err", err)
				}
			}
			enabled, ordinary, v1, v2 := d.novelShareRatios(ctx)
			if !enabled {
				return 0
			}
			switch vip.Level(ctx, d.DB, authorID) {
			case 0:
				return ordinary * 100
			case 1:
				return v1 * 100
			default:
				return v2 * 100
			}
		},
	})
}

// novelShareRatios 读取「创作分成」设置，供小说章节购买的分成计算使用。
//
// 设置域仍是 payment/revenue；文章收益链路下线后只剩小说稿费读它。
func (d *Deps) novelShareRatios(ctx context.Context) (enabled bool, ordinary, v1, v2 int64) {
	enabled, ordinary, v1, v2 = true, 50, 60, 70
	if d.Setting == nil {
		return
	}
	enabled, _ = d.Setting.Get(ctx, "payment", "revenue", "enabled", true).(bool)
	ordinary = int64(settingInt(d.Setting.Get(ctx, "payment", "revenue", "ordinary_ratio", int64(50)), 50))
	v1 = int64(settingInt(d.Setting.Get(ctx, "payment", "revenue", "vip1_ratio", int64(60)), 60))
	v2 = int64(settingInt(d.Setting.Get(ctx, "payment", "revenue", "vip2_ratio", int64(70)), 70))
	return
}
