package novel

import (
	"context"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/module"
	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// 注册表里的服务句柄键。
const (
	ServiceKey  = "novel"
	TaxonomyKey = "novel.taxonomy"
)

// Module 是小说模块的注册表描述。
type Module struct{}

// NewModule 构造模块描述。
func NewModule() Module { return Module{} }

// ID 实现 contract.Module。
func (Module) ID() string { return ServiceKey }

// Spec 实现 contract.Metadata。
//
// 注意：Spec.Nav / Spec.Jobs 只用于后台模块列表展示，不会自动出现在前台导航；
// 前台导航由前端的站点装配（/api/v1/user/site/bootstrap）决定。
func (Module) Spec() contract.Spec {
	return contract.Spec{
		Key:            ServiceKey,
		Name:           "小说",
		Version:        "6.0.0",
		MigrationFrom:  "00001",
		DefaultEnabled: true,
		Permissions: []contract.Permission{
			{Key: "novel.categories.manage", Name: "管理小说分类树", Group: "novel"},
			{Key: "novel.tags.manage", Name: "管理小说标签", Group: "novel"},
			{Key: "novel.books.manage", Name: "管理小说作品", Group: "novel"},
			{Key: "novel.chapters.manage", Name: "管理小说章节", Group: "novel"},
			{Key: "novel.paywall.manage", Name: "配置小说收费", Group: "novel"},
			{Key: "novel.comments.moderate", Name: "管理小说段评", Group: "novel"},
			{Key: "novel.reviews.moderate", Name: "管理小说书评", Group: "novel"},
			{Key: "novel.urge.manage", Name: "管理催更悬赏", Group: "novel"},
			{Key: "novel.delete.review", Name: "审核作品删除申请", Group: "novel"},
		},
		Nav: []contract.NavLink{
			{Label: "书库", Href: "/books"},
		},
		// Jobs 仅用于后台模块列表展示；真实调度在 internal/app/worker.go。
		Jobs: []contract.JobSpec{
			{Task: "novel:urge_settle", Cron: "@every 1m"},
			{Task: "novel:read_flush", Cron: "@every 30s"},
			{Task: "novel:tts_generate", Cron: "@every 1m"},
			{Task: "novel:delete_sweep", Cron: "@every 1h"},
		},
	}
}

// SettingsDomains 实现 contract.SettingsProvider：后台设置页自动出现「作品删除」一节。
func (Module) SettingsDomains() []*schema.Domain { return []*schema.Domain{SettingsDomain()} }

// Boot 实现 contract.Module：前台/后台路由统一由 internal/httpapi 层挂载。
func (Module) Boot(context.Context, gin.IRouter) error { return nil }

// Close 实现 contract.Module：无可释放资源。
func (Module) Close() error { return nil }

// Register 实现 contract.Module：构造目录服务、分类服务与创作/阅读服务并写入容器。
func (Module) Register(c *contract.Container) error {
	svc := NewService(Options{
		DB:       c.DB,
		Events:   module.Events(c),
		Loc:      c.Loc,
		Resolver: module.Paywall(c),
		// 阶段 6：三个可选依赖。账本缺失时催更不可用（返回 500），
		// Redis 缺失时榜单/心跳降级为 PG，TTS/存储缺失时听书模式 B 关闭。
		Ledger:  module.Ledger(c),
		Redis:   c.Redis,
		TTS:     ttsDriver(c),
		Storage: storageDriver(c),
		Log:     c.Logger(),
	})
	tax := NewTaxonomy(c.DB)
	c.Set(ServiceKey, svc)
	c.Set(TaxonomyKey, tax)

	// 勋章指标：小说的统计口径由本模块提供，level 核心包不认识小说表。
	// 容器里的 level 服务在建模块之前就已写入（cmd/jio 先 Set 再 RegisterAll）。
	if levels := module.Levels(c); levels != nil {
		levels.RegisterMetric("books_published", svc.countPublishedBooks)
		levels.RegisterMetric("words_written", svc.sumWrittenWords)
		levels.RegisterMetric("chapters_read", svc.countChaptersRead)
		levels.RegisterMetric("reading_streak_days", svc.currentReadingStreak)
		if led := module.Ledger(c); led != nil {
			levels.RegisterMetric("coins_spent", func(ctx context.Context, userID int64) (int64, error) {
				return spentCoins(ctx, led, userID)
			})
		}
	}
	return nil
}

// ttsDriver 从驱动注册中心取第一个可用的 TTS 驱动。
//
// 容器里存的是 any（contract 不 import extension），这里用最小接口断言，
// 而不是 import extension：模块与扩展中心的耦合只保留在「注册中心有哪些驱动」
// 这一层。没有可用驱动时返回 nil——听书模式 B 自动关闭。
func ttsDriver(c *contract.Container) contract.TTSDriver {
	for _, raw := range driverCandidates(c, "tts") {
		if t, ok := raw.(contract.TTSDriver); ok && t != nil {
			return t
		}
	}
	return nil
}

// storageDriver 取私有存储驱动（与下载模块共用同一个实例）。
func storageDriver(c *contract.Container) contract.StorageDriver {
	for _, raw := range driverCandidates(c, "storage") {
		if st, ok := raw.(contract.StorageDriver); ok && st != nil {
			return st
		}
	}
	return nil
}

// driverCandidates 列出某类别下注册的全部驱动实例。
func driverCandidates(c *contract.Container, kind string) []any {
	if c == nil {
		return nil
	}
	raw, ok := c.Get(contract.ServiceDrivers)
	if !ok || raw == nil {
		return nil
	}
	reg, ok := raw.(driverLister)
	if !ok {
		return nil
	}
	ids := reg.DriverIDs(kind)
	out := make([]any, 0, len(ids))
	for _, id := range ids {
		if drv, ok := reg.Driver(kind, id); ok && drv != nil {
			out = append(out, drv)
		}
	}
	return out
}

// driverLister 是 extension.DriverRegistry 的最小行为子集。
// 方法名刻意与真实类型不同，避免「碰巧满足」——只可能由显式适配器实现。
type driverLister interface {
	DriverIDs(kind string) []string
	Driver(kind, id string) (any, bool)
}
