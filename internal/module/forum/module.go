package forum

import (
	"context"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
	"git.orabit.net/orabit/oranovel-api/internal/module"
	"git.orabit.net/orabit/oranovel-api/internal/payment"
	"git.orabit.net/orabit/oranovel-api/internal/schema"
)

// ServiceKey 是注册表中论坛服务的句柄键。
const ServiceKey = "forum"

// Module 是论坛模块的注册表描述。
type Module struct{}

// NewModule 构造模块描述。
func NewModule() Module { return Module{} }

// ID 实现 contract.Module。
func (Module) ID() string { return ServiceKey }

// Spec 实现 contract.Metadata。
func (Module) Spec() contract.Spec {
	return contract.Spec{
		Key:            ServiceKey,
		Name:           "社区论坛",
		Version:        "3.0.0",
		MigrationFrom:  "00001",
		DefaultEnabled: true,
		Permissions: []contract.Permission{
			{Key: "forum.plates.manage", Name: "管理论坛版块", Group: "forum"},
			{Key: "forum.topics.moderate", Name: "管理论坛主题", Group: "forum"},
			{Key: "forum.replies.moderate", Name: "管理论坛回复", Group: "forum"},
			{Key: "forum.applications.manage", Name: "处理版主申请", Group: "forum"},
			{Key: "forum.settings.manage", Name: "管理论坛设置", Group: "forum"},
		},
		Nav: []contract.NavLink{
			{Label: "论坛", Href: "/forum"},
		},
		// 任务实现在 jobs 包（与 V2 一致：Spec.Jobs 仅用于后台展示）。
		Jobs: []contract.JobSpec{
			{Task: "forum:cleanup", Cron: "@every 6h"},
			{Task: "forum:counters", Cron: "@every 24h"},
		},
	}
}

// SettingsDomains 实现 contract.SettingsProvider。
func (Module) SettingsDomains() []*schema.Domain { return []*schema.Domain{SettingsDomain()} }

// Boot 实现 contract.Module：本模块不挂载独立路由。
func (Module) Boot(context.Context, gin.IRouter) error { return nil }

// Close 实现 contract.Module：当前无可释放资源。
func (Module) Close() error { return nil }

// Register 实现 contract.Module：构造服务、注册付费履约器与勋章指标。
func (Module) Register(c *contract.Container) error {
	svc := NewService(Options{
		DB: c.DB, Ledger: module.Ledger(c), Orders: module.Orders(c),
		Setting: module.Setting(c), Notify: module.Notify(c), Events: module.Events(c), Levels: module.Levels(c),
		Moderate: module.Reports(c), Search: module.Search(c), Log: c.Logger(), Loc: c.Loc,
	})
	c.Set(ServiceKey, svc)

	// 付费主题 / 付费版块关注。
	if orders := module.Orders(c); orders != nil {
		orders.RegisterProduct(payment.ProductForumTopic,
			func(ctx context.Context, tx *gorm.DB, o *payment.Order) error { return svc.FulfillTopicOrder(tx, o) },
			func(ctx context.Context, tx *gorm.DB, o *payment.Order) error { return svc.ReverseTopicOrder(tx, o) })
		orders.RegisterProduct(payment.ProductForumPlate,
			func(ctx context.Context, tx *gorm.DB, o *payment.Order) error { return svc.FulfillPlateOrder(tx, o) },
			func(ctx context.Context, tx *gorm.DB, o *payment.Order) error { return svc.ReversePlateOrder(tx, o) })
	}

	// 勋章指标：论坛统计口径由本模块提供，核心 level 包不认识 forum 表。
	if levels := module.Levels(c); levels != nil {
		levels.RegisterMetric("topics", svc.countTopics)
		levels.RegisterMetric("replies", svc.countReplies)
		levels.RegisterMetric("likes_received", svc.countLikesReceived)
		levels.RegisterMetric("adopted", svc.countAdopted)
		levels.RegisterMetric("favorites_received", svc.countFavoritesReceived)
	}
	return nil
}
