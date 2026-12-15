// Package api 汇总后台与前台共用依赖。
package api

import (
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/affiliate"
	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/campaign"
	"git.orabit.net/orabit/oranovel-api/internal/chargecard"
	"git.orabit.net/orabit/oranovel-api/internal/config"
	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/core/extension"
	"git.orabit.net/orabit/oranovel-api/internal/coupon"
	"git.orabit.net/orabit/oranovel-api/internal/engagement"
	"git.orabit.net/orabit/oranovel-api/internal/event"
	"git.orabit.net/orabit/oranovel-api/internal/identity"
	"git.orabit.net/orabit/oranovel-api/internal/leaderboard"
	"git.orabit.net/orabit/oranovel-api/internal/ledger"
	"git.orabit.net/orabit/oranovel-api/internal/legal"
	"git.orabit.net/orabit/oranovel-api/internal/level"
	"git.orabit.net/orabit/oranovel-api/internal/lifecycle"
	"git.orabit.net/orabit/oranovel-api/internal/membership"
	"git.orabit.net/orabit/oranovel-api/internal/moderation"
	"git.orabit.net/orabit/oranovel-api/internal/module"
	"git.orabit.net/orabit/oranovel-api/internal/module/forum"
	"git.orabit.net/orabit/oranovel-api/internal/notify"
	"git.orabit.net/orabit/oranovel-api/internal/novel"
	"git.orabit.net/orabit/oranovel-api/internal/ops"
	"git.orabit.net/orabit/oranovel-api/internal/page"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/paywall"
	"git.orabit.net/orabit/oranovel-api/internal/purchase"
	"git.orabit.net/orabit/oranovel-api/internal/recharge"
	"git.orabit.net/orabit/oranovel-api/internal/recommend"
	"git.orabit.net/orabit/oranovel-api/internal/schema"
	"git.orabit.net/orabit/oranovel-api/internal/search"
	"git.orabit.net/orabit/oranovel-api/internal/setting"
	"git.orabit.net/orabit/oranovel-api/internal/signing"
	"git.orabit.net/orabit/oranovel-api/internal/sms"
	"git.orabit.net/orabit/oranovel-api/internal/storage"
	"git.orabit.net/orabit/oranovel-api/internal/ticket"
	"git.orabit.net/orabit/oranovel-api/internal/tts"
	"git.orabit.net/orabit/oranovel-api/internal/update"
	"git.orabit.net/orabit/oranovel-api/internal/user"
	"git.orabit.net/orabit/oranovel-api/internal/wallet"
	"git.orabit.net/orabit/oranovel-api/internal/withdraw"
)

// Deps 是 API 层依赖集合。可选依赖为 nil 时相关能力降级（例如未安装的库）。
type Deps struct {
	Config   *config.Config
	Log      *slog.Logger
	DB       *gorm.DB
	Redis    *redis.Client
	Ledger   *ledger.Service
	Wallet   *wallet.Service
	Loc      *time.Location
	Schema   *schema.Registry
	Setting  *setting.Facade
	Users    *user.Service
	Tokens   *auth.TokenManager
	Orders   *payment.Service
	Gateways *payment.Registry
	// Coupons 是优惠券服务，同时作为订单服务的优惠券挂载点。
	Coupons *coupon.Service
	// ChargeCards 是兑换码（充值卡 / 卡密）服务。
	ChargeCards *chargecard.Service
	Forum       *forum.Service
	// Novel / NovelTaxonomy 是小说模块的目录查询与分类标签服务（模块停用时为 nil）。
	Novel         *novel.Service
	NovelTaxonomy *novel.Taxonomy
	// Engagement 是全品类历史足迹 / 收藏追更 / 公开书单服务（核心服务，恒可用）。
	Engagement *engagement.Service
	Membership *membership.Service
	Modules    *module.Registry
	// ModuleCtx 是模块装配后的依赖容器（服务句柄按 contract.Service* 键存放）。
	ModuleCtx *contract.Container
	// ExtDrivers 是四大可插拔驱动的注册中心。
	ExtDrivers *extension.DriverRegistry
	// 核心能力：事件总线、站内信、等级勋章（V3）。
	Events        *event.Bus
	Notifications *notify.Service
	// Mail 是发信能力。前台登录验证码直接用它发信（不经站内信），
	// 因此必须能在「只配了 SMTP、站内信开关全关」的站点上工作。
	Mail notify.Mailer
	// SMS 是短信验证码发送能力。未配置服务商时为 nil，
	// /user/auth/options 据此报告 phone_code.enabled=false。
	SMS         *sms.Service
	Levels      *level.Service
	Search      *search.Service
	Affiliate   *affiliate.Service
	Commissions *affiliate.Recorder
	Withdrawals *withdraw.Service
	Tickets     *ticket.Service
	Reports     *moderation.Service
	Identity    *identity.Service
	Update      *update.Checker
	// Lifecycle 是魔方财务式资产生命周期状态机（service_instances）。
	Lifecycle *lifecycle.Service
	// Purchases 是全品类内容的双轨货币购买落库服务。
	Purchases *purchase.Service
	// Resolver 是四级付费墙判定器（与 Purchases 共用同一实例）。
	Resolver *paywall.Resolver
	// Flash 是 L1 限时免费的 Redis 缓存数据源，由 Asynq 任务周期刷新。
	Flash *paywall.FlashStore
	// Recommend 是四级赛马推荐引擎（阶段 8）。
	Recommend *recommend.Service
	// ModerationAudit 是三级审核漏斗（阶段 8）。
	ModerationAudit *moderation.AuditService
	// Campaign 是活动增长引擎（阶段 9）：阅读宝箱、征文全勤、预算熔断。
	Campaign *campaign.Service
	// Leaderboard 是六大榜单的实时/离线混合引擎（阶段 9）。
	Leaderboard *leaderboard.Service
	// Ops 是系统运维中心（日志查询、性能监控、系统信息）；未装配时为 nil，
	// 对应 handler 返回 503 而不是 panic。
	Ops *ops.Service
	// Storage 是装配后的私有存储驱动（local 或 s3），供组件状态做真实探测；
	// 未装配时为 nil，组件状态据此报告存储不可用。
	Storage storage.Driver
	// StorageResolver 持有当前存储驱动，后台保存「对象存储」设置后重建。
	// 各处按请求取当前实例，因此改配置不需要重启进程。
	StorageResolver *storage.Resolver
	// TTSResolver 持有当前听书驱动，后台保存「听书合成」设置后重建。
	// 未启用时 Current 返回 nil，听书接口据此回 503。
	TTSResolver *tts.Resolver
	// Passkey 是 WebAuthn 通行密钥服务；未配置 RPID 时为 nil，接口返回
	// 「未启用」而不是 panic。
	Passkey *PasskeyService
	// OAuth 是第三方登录服务；未启用任何平台时 Enabled 返回空列表。
	OAuth *OAuthService
	// Pages 是站点内容页（协议公告）服务；未装配时相关接口返回 404。
	Pages *page.Service
	// Signing 是作者签约与作品授权领域服务；未注入时按 DB 惰性构造，
	// DB 也没有时签约接口返回「未启用」。
	Signing *signing.Service
	// Legal 是内嵌的协议文本集合。加载失败时为 nil，/user/legal 返回 503
	// 而不是 panic——协议不可用不该拖垮整个站点。
	Legal *legal.Bundle
	// OAuthTokens 是一次性凭证存储（认证挑战与 OAuth 同意凭证共用）。
	// 未装配时同意流程返回 503，而不是 panic。
	OAuthTokens TokenStore
	// LogQuerier / LogCleaner / Exporter / CacheCleaner 由 Ops 派生，
	// 单独持有是为了让 handler 不依赖 ops.Service 的内部结构。
	LogQuerier   *ops.LogQuerier
	LogCleaner   *ops.Cleaner
	Exporter     *ops.Exporter
	CacheCleaner *ops.CacheCleaner
}

// Wire 在依赖齐备后装配支付、会员、推广等跨领域服务。
// Wire 按依赖顺序装配服务。
//
// 顺序是硬要求：订单服务最先建，会员、佣金、工单、举报、实名都挂在它上面；
// 它们各自以 d.Orders != nil 为前提，顺序错了就会静默跳过。
func (d *Deps) Wire(loc *time.Location) {
	d.wirePayment(loc)
	d.wireMembership(loc)
	d.wireRecharge()
	d.wireCoupons()
	d.wireChargeCards()
	d.wireMonetization(loc)
	d.wireLifecycle(loc)
}

// wireMembership 构造会员服务并注册 VIP 履约器。
func (d *Deps) wireMembership(loc *time.Location) {
	if d.DB == nil || d.Orders == nil || d.Ledger == nil {
		return
	}
	d.Membership = membership.NewService(d.DB, d.Ledger, d.Orders, loc)
	membership.Register(d.Orders)
}

// wireRecharge 注册充值履约器：现实货币 → coins_paid（+ 赠送的 coins_bonus 批次）。
func (d *Deps) wireRecharge() {
	if d.Orders == nil || d.Ledger == nil {
		return
	}
	recharge.Register(d.Orders, d.Ledger)
}
