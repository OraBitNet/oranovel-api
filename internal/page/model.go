// Package page 是站点内容页（协议 / 公告）领域：编辑态、发布快照与状态机。
//
// 模块边界：本包不 import 其他业务包。协议正文不在这里——它由 internal/legal
// 以 //go:embed 内嵌，本包只负责「管理员写的公告」这类需要运营自助发布的内容。
//
// 编辑态与线上态分离是本包的核心结构约束：
//   - content_pages 只存编辑态，管理员改的永远是草稿；
//   - content_page_revisions 存完整发布快照，是前台唯一数据源；
//   - content_pages.published_revision_id 指向当前线上快照，NULL 表示未发布。
//
// 因此「发布」是一个真实动作，而不是一个状态位。
package page

import "time"

// Kind 取值，与 content_pages.kind 的 CHECK 约束一致。
const (
	KindPage         = "page"
	KindAnnouncement = "announcement"
)

// Status 取值，与 content_pages.status 的 CHECK 约束一致。
// 删除状态由 deleted_at 单独表达，不在这里重复。
const (
	StatusDraft     = "draft"
	StatusPublished = "published"
	StatusArchived  = "archived"
)

// ContentPage 是编辑态页面，对应 content_pages 表。
//
// DeletedAt 用 *time.Time 而不是 gorm.DeletedAt：本表需要「含已软删」的查询
// （后台 include_deleted、slug 唯一性含已删记录），自动过滤反而要反复 Unscoped。
type ContentPage struct {
	ID                  int64      `gorm:"column:id;primaryKey" json:"id"`
	Slug                string     `gorm:"column:slug" json:"slug"`
	Kind                string     `gorm:"column:kind" json:"kind"`
	Title               string     `gorm:"column:title" json:"title"`
	Excerpt             string     `gorm:"column:excerpt" json:"excerpt"`
	Body                string     `gorm:"column:body" json:"body"`
	Status              string     `gorm:"column:status" json:"status"`
	IsPinned            bool       `gorm:"column:is_pinned" json:"is_pinned"`
	SortOrder           int        `gorm:"column:sort_order" json:"sort_order"`
	Version             string     `gorm:"column:version" json:"version"`
	EffectiveAt         *time.Time `gorm:"column:effective_at" json:"effective_at"`
	SeoTitle            string     `gorm:"column:seo_title" json:"seo_title"`
	SeoDescription      string     `gorm:"column:seo_description" json:"seo_description"`
	PublishedRevisionID *int64     `gorm:"column:published_revision_id" json:"published_revision_id"`
	CreatedBy           int64      `gorm:"column:created_by" json:"created_by"`
	UpdatedBy           int64      `gorm:"column:updated_by" json:"updated_by"`
	CreatedAt           time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt           time.Time  `gorm:"column:updated_at" json:"updated_at"`
	DeletedAt           *time.Time `gorm:"column:deleted_at" json:"deleted_at"`
}

func (ContentPage) TableName() string { return "content_pages" }

// ContentPageRevision 是不可变的发布快照，对应 content_page_revisions 表。
//
// 快照复制了全部展示字段而非只存正文：前台列表要按 is_pinned / sort_order 排序，
// 若排序取编辑态就会「后台改了置顶但没发布，前台顺序变了内容没变」。
type ContentPageRevision struct {
	ID             int64      `gorm:"column:id;primaryKey" json:"id"`
	PageID         int64      `gorm:"column:page_id" json:"page_id"`
	RevisionNo     int        `gorm:"column:revision_no" json:"revision_no"`
	Version        string     `gorm:"column:version" json:"version"`
	Slug           string     `gorm:"column:slug" json:"slug"`
	Kind           string     `gorm:"column:kind" json:"kind"`
	Title          string     `gorm:"column:title" json:"title"`
	Excerpt        string     `gorm:"column:excerpt" json:"excerpt"`
	Body           string     `gorm:"column:body" json:"body"`
	IsPinned       bool       `gorm:"column:is_pinned" json:"is_pinned"`
	SortOrder      int        `gorm:"column:sort_order" json:"sort_order"`
	EffectiveAt    *time.Time `gorm:"column:effective_at" json:"effective_at"`
	SeoTitle       string     `gorm:"column:seo_title" json:"seo_title"`
	SeoDescription string     `gorm:"column:seo_description" json:"seo_description"`
	ContentHash    string     `gorm:"column:content_hash" json:"content_hash"`
	HashSchema     int16      `gorm:"column:hash_schema" json:"hash_schema"`
	CreatedBy      int64      `gorm:"column:created_by" json:"created_by"`
	PublishedAt    time.Time  `gorm:"column:published_at" json:"published_at"`
}

func (ContentPageRevision) TableName() string { return "content_page_revisions" }
