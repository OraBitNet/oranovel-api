package contract

import (
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/config"
)

// 服务定位器的键。用常量而不是字段，是为了让 contract 不 import 任何业务包，
// 同时保留编译器对拼写错误的捕获能力。
const (
	ServiceLedger        = "ledger"
	ServiceOrders        = "orders"
	ServiceGateways      = "gateways"
	ServiceUsers         = "users"
	ServiceContent       = "content"
	ServiceAccess        = "access"
	ServiceSetting       = "setting"
	ServiceEvents        = "events"
	ServiceNotify        = "notify"
	ServiceLevels        = "levels"
	ServiceReports       = "reports"
	ServiceSearch        = "search"
	ServiceIdentity      = "identity"
	ServicePrivateStore  = "storage.private"
	ServiceDrivers       = "extension.drivers"
	ServiceDownloadStore = "download"
	ServiceSandbox       = "sandbox"
	ServiceTheme         = "theme"
	ServiceBlocks        = "blocks"
	ServiceNovel         = "novel"
	ServiceNovelTaxonomy = "novel.taxonomy"
	ServiceEngagement    = "engagement"
	// 阶段 7：条漫、短剧两个内容模块及其分类句柄。
	ServiceComic         = "comic"
	ServiceComicTaxonomy = "comic.taxonomy"
	ServiceDrama         = "drama"
	ServiceDramaTaxonomy = "drama.taxonomy"
	// ServicePurchase / ServicePaywall 是阶段 5 引入的核心能力：购买落库与
	// 四级付费墙判定器。业务模块（novel/comic/drama）通过它们拿到与 HTTP 层
	// 完全相同的实例，避免各自 new 一个导致 L1 限免行为不一致。
	ServicePurchase = "purchase"
	ServicePaywall  = "paywall"
	// 阶段 8：赛马推荐引擎与三级审核漏斗。两者都是核心服务（允许被模块使用，
	// 自己绝不 import 任何 internal/module/*）。
	ServiceRecommend       = "recommend"
	ServiceModerationAudit = "moderation.audit"
	// 阶段 9：活动增长引擎与多维排行榜（同为核服务）。
	ServiceCampaign    = "campaign"
	ServiceLeaderboard = "leaderboard"
)

// Container 是模块装配期与运行期共享的依赖集合。
//
// 基础依赖（配置、日志、DB、Redis、时区）以字段暴露；
// 业务服务一律走 Services 定位器，由装配层模块化注入。
type Container struct {
	Config *config.Config
	Log    *slog.Logger
	DB     *gorm.DB
	Redis  *redis.Client
	Loc    *time.Location

	Services map[string]any
}

// Get 读取服务句柄。
func (c *Container) Get(key string) (any, bool) {
	if c == nil || c.Services == nil {
		return nil, false
	}
	v, ok := c.Services[key]
	return v, ok
}

// Set 写入服务句柄。
func (c *Container) Set(key string, v any) {
	if c.Services == nil {
		c.Services = map[string]any{}
	}
	c.Services[key] = v
}

// Logger 返回可用日志器；装配早期 Log 可能为 nil。
func (c *Container) Logger() *slog.Logger {
	if c == nil || c.Log == nil {
		return slog.Default()
	}
	return c.Log
}
