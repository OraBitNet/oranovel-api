package module

import (
	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/engagement"
	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/identity"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/level"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/purchase"
	"git.orabit.net/orabit/oranovel-api/internal/recommend"
	"git.orabit.net/orabit/oranovel-api/internal/search"
	"git.orabit.net/orabit/oranovel-api/internal/setting"
	"git.orabit.net/orabit/oranovel-api/internal/storage"
	"git.orabit.net/orabit/oranovel-api/internal/user"
)

// 本文件是 contract.Container 的类型化取值器集合。
//
// contract 包不 import 任何业务包（零业务依赖红线），因此业务服务只能以
// `any` 形式存放。把断言集中在这里，模块代码就能写 module.Ledger(c) 而不是
// c.Get(...).(*ledger.Service)，既保留可读性，也让拼写错误只在一处修正。

// Ledger 返回账本服务（未装配时为 nil）。
func Ledger(c *contract.Container) *ledger.Service {
	return get[*ledger.Service](c, contract.ServiceLedger)
}

// Orders 返回订单服务。
func Orders(c *contract.Container) *payment.Service {
	return get[*payment.Service](c, contract.ServiceOrders)
}

// Gateways 返回支付网关注册表。
func Gateways(c *contract.Container) *payment.Registry {
	return get[*payment.Registry](c, contract.ServiceGateways)
}

// Users 返回用户服务。
func Users(c *contract.Container) *user.Service { return get[*user.Service](c, contract.ServiceUsers) }

// Setting 返回设置门面。
func Setting(c *contract.Container) *setting.Facade {
	return get[*setting.Facade](c, contract.ServiceSetting)
}

// Events 返回事件总线。
func Events(c *contract.Container) *event.Bus { return get[*event.Bus](c, contract.ServiceEvents) }

// Notify 返回站内信/通知服务。
func Notify(c *contract.Container) *notify.Service {
	return get[*notify.Service](c, contract.ServiceNotify)
}

// Levels 返回等级勋章服务。
func Levels(c *contract.Container) *level.Service {
	return get[*level.Service](c, contract.ServiceLevels)
}

// Reports 返回举报与用户限制服务。
func Reports(c *contract.Container) *moderation.Service {
	return get[*moderation.Service](c, contract.ServiceReports)
}

// Search 返回检索服务。
func Search(c *contract.Container) *search.Service {
	return get[*search.Service](c, contract.ServiceSearch)
}

// Identity 返回实名认证服务。
func Identity(c *contract.Container) *identity.Service {
	return get[*identity.Service](c, contract.ServiceIdentity)
}

// Private 返回私有存储驱动。
func Private(c *contract.Container) storage.Driver {
	return get[storage.Driver](c, contract.ServicePrivateStore)
}

// Engagement 返回全品类互动服务（历史足迹 / 收藏追更 / 公开书单）。
//
// 仅核心服务可在此登记：novel/comic/drama 等模块会 import 本包取取值器，
// 若这里反向 import 具体模块（如 module/novel）会形成导入环。
// 模块服务由 cmd/jio/main.go 用 mctx.Get(<模块>.ServiceKey) 显式断言取回。
func Engagement(c *contract.Container) *engagement.Service {
	return get[*engagement.Service](c, contract.ServiceEngagement)
}

// Purchases 返回全品类购买落库服务（阶段 5）。
func Purchases(c *contract.Container) *purchase.Service {
	return get[*purchase.Service](c, contract.ServicePurchase)
}

// Paywall 返回四级付费墙判定器（阶段 5）。模块用它保证与 HTTP 层判定一致。
func Paywall(c *contract.Container) *paywall.Resolver {
	return get[*paywall.Resolver](c, contract.ServicePaywall)
}

// Recommend 返回赛马推荐引擎（阶段 8）。模块可用它上报兴趣信号。
func Recommend(c *contract.Container) *recommend.Service {
	return get[*recommend.Service](c, contract.ServiceRecommend)
}

// ModerationAudit 返回三级审核漏斗（阶段 8）。模块在提交内容前调用 Gate。
func ModerationAudit(c *contract.Container) *moderation.AuditService {
	return get[*moderation.AuditService](c, contract.ServiceModerationAudit)
}

func get[T any](c *contract.Container, key string) T {
	var zero T
	if c == nil {
		return zero
	}
	v, ok := c.Get(key)
	if !ok || v == nil {
		return zero
	}
	typed, ok := v.(T)
	if !ok {
		return zero
	}
	return typed
}
