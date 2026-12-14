// Package engagement 提供小说阅读统一互动能力：
//
//   - 多态历史足迹（novel），Redis 写缓冲 + 批量落库；
//   - 通用收藏夹与智能追更红点（监听 content.episode_published 事件）；
//   - 用户自建公开书单广场。
//
// 边界：本包是核心包，**禁止 import 任何 internal/module/**（模块物理隔离铁律）。
// 展示所需的标题、封面等快照由上报方写入 user_histories.metadata，
// 或由 internal/httpapi 层调用具体模块补全。
package engagement

import "time"

// TargetType 是互动目标的类型标识。
type TargetType string

const (
	TargetNovel TargetType = "novel"
)

// ValidTargetType 判断目标类型是否受支持。
func ValidTargetType(v string) bool {
	return TargetType(v) == TargetNovel
}

// UserHistory 对应 user_histories 表（UNIQUE user_id,target_type,target_id）。
type UserHistory struct {
	ID              int64     `gorm:"column:id;primaryKey" json:"id"`
	UserID          int64     `gorm:"column:user_id" json:"user_id"`
	TargetType      string    `gorm:"column:target_type" json:"target_type"`
	TargetID        int64     `gorm:"column:target_id" json:"target_id"`
	SubTargetID     int64     `gorm:"column:sub_target_id" json:"sub_target_id"`
	ProgressLabel   string    `gorm:"column:progress_label" json:"progress_label"`
	ProgressPercent int16     `gorm:"column:progress_percent" json:"progress_percent"`
	Metadata        []byte    `gorm:"column:metadata;type:jsonb" json:"metadata"`
	LastViewedAt    time.Time `gorm:"column:last_viewed_at" json:"last_viewed_at"`
}

func (UserHistory) TableName() string { return "user_histories" }

// UserBookmark 对应 user_bookmarks 表（UNIQUE user_id,target_type,target_id）。
type UserBookmark struct {
	ID            int64     `gorm:"column:id;primaryKey" json:"id"`
	UserID        int64     `gorm:"column:user_id" json:"user_id"`
	TargetType    string    `gorm:"column:target_type" json:"target_type"`
	TargetID      int64     `gorm:"column:target_id" json:"target_id"`
	FolderName    string    `gorm:"column:folder_name" json:"folder_name"`
	HasUpdate     bool      `gorm:"column:has_update" json:"has_update"`
	LastReadSubID int64     `gorm:"column:last_read_sub_id" json:"last_read_sub_id"`
	CreatedAt     time.Time `gorm:"column:created_at" json:"created_at"`
}

func (UserBookmark) TableName() string { return "user_bookmarks" }

// UserCuratedList 对应 user_curated_lists 表。
type UserCuratedList struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	CreatorID   int64     `gorm:"column:creator_id" json:"creator_id"`
	ContentType string    `gorm:"column:content_type" json:"content_type"`
	Title       string    `gorm:"column:title" json:"title"`
	Description string    `gorm:"column:description" json:"description"`
	CoverURL    string    `gorm:"column:cover_url" json:"cover_url"`
	IsPublic    bool      `gorm:"column:is_public" json:"is_public"`
	LikesCount  int       `gorm:"column:likes_count" json:"likes_count"`
	ItemsCount  int       `gorm:"column:items_count" json:"items_count"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

func (UserCuratedList) TableName() string { return "user_curated_lists" }

// CuratedListItem 对应 curated_list_items 表（主键 list_id,target_type,target_id）。
type CuratedListItem struct {
	ListID           int64  `gorm:"column:list_id;primaryKey" json:"list_id"`
	TargetType       string `gorm:"column:target_type;primaryKey" json:"target_type"`
	TargetID         int64  `gorm:"column:target_id;primaryKey" json:"target_id"`
	RecommendComment string `gorm:"column:recommend_comment" json:"recommend_comment"`
	SortOrder        int    `gorm:"column:sort_order" json:"sort_order"`
}

func (CuratedListItem) TableName() string { return "curated_list_items" }

// CuratedListLike 对应 00202 迁移新建的 curated_list_likes 表。
type CuratedListLike struct {
	ListID    int64     `gorm:"column:list_id;primaryKey" json:"list_id"`
	UserID    int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

func (CuratedListLike) TableName() string { return "curated_list_likes" }

// HistoryMetadata 是 user_histories.metadata 的展示快照结构。
//
// 为什么冗余存标题：engagement 不能 import 各内容模块，落库时把展示所需
// 字段一起带上，列表渲染就不需要跨模块回查（也避免历史记录因作品下架而空白）。
type HistoryMetadata struct {
	Title      string `json:"title"`
	CoverURL   string `json:"cover_url"`
	AuthorName string `json:"author_name"`
	Href       string `json:"href"`
	Subtitle   string `json:"subtitle"`
}
