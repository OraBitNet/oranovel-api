package contract

import (
	"context"
	"time"
)

// Spec 是模块元数据。字段名与 /api/v1/admin/system/modules 的 JSON key 保持一致。
type Spec struct {
	Key           string
	Name          string
	Version       string
	MigrationFrom string // 该模块迁移起始编号，如 "00001"
	Permissions   []Permission
	Nav           []NavLink
	AdminMenu     []MenuEntry
	Jobs          []JobSpec
	// DefaultEnabled 决定首次写入 modules 表时的启用状态。
	DefaultEnabled bool
}

// Permission 是模块声明的后台权限点。
// 注册表只做汇总，真正的落库由模块迁移写入 permissions 表。
type Permission struct {
	Key   string
	Name  string
	Group string
}

// NavLink 是前台导航项（原 NavEntry）。
type NavLink struct {
	Label string
	Href  string
}

// MenuEntry 是后台菜单项（前端亦可静态声明，这里供运行时列表使用）。
type MenuEntry struct {
	Section    string
	Label      string
	Route      string
	Permission string
}

// JobSpec 是模块定时任务。Run 由模块在 Register 中闭包捕获自身依赖。
type JobSpec struct {
	Task string
	Cron string
	Run  func(ctx context.Context) (int, error)
}

// EpisodePublished 是「作品发布新章节/新话/新集」的跨模块事件载荷。
//
// 放在 contract 而不是 event 包里：event 只承载主题字符串与 any 载荷，
// 发布方（novel/comic/drama 模块）与订阅方（engagement 核心服务）都依赖
// contract，这样双方不必互相 import（CLAUDE.md 模块物理隔离铁律）。
type EpisodePublished struct {
	ContentType string // "novel" | "comic" | "drama"
	SeriesID    int64
	EpisodeID   int64
	EpisodeNo   int
	PublishedAt time.Time
}
