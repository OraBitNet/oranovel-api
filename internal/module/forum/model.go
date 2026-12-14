// Package forum 实现 V3 社区论坛模块：分区、版块、主题、楼层回复、版主体系、
// 积分/等级接入与付费可见。
//
// 模块边界（计划书 §1.2）：
//   - 只依赖核心层（订单、账本、会员等级、通知、事件、存储）；
//   - 不 import 外界订阅模块。订阅可见由装配层注入的判定函数裁决
//     （Options.Subscription），未注入时该策略恒不放行。
package forum

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

// JSONMap 把 map[string]any 映射到 jsonb。
type JSONMap map[string]any

// Value 实现 driver.Valuer。
func (m JSONMap) Value() (driver.Value, error) {
	if m == nil {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

// Scan 实现 sql.Scanner。
func (m *JSONMap) Scan(src any) error {
	raw, err := scanBytes(src)
	if err != nil || raw == nil {
		if err == nil {
			*m = nil
		}
		return err
	}
	return json.Unmarshal(raw, m)
}

// JSONList 把 []any 映射到 jsonb。
type JSONList []any

// Value 实现 driver.Valuer。
func (l JSONList) Value() (driver.Value, error) {
	if l == nil {
		return "[]", nil
	}
	b, err := json.Marshal(l)
	return string(b), err
}

// Scan 实现 sql.Scanner。
func (l *JSONList) Scan(src any) error {
	raw, err := scanBytes(src)
	if err != nil || raw == nil {
		if err == nil {
			*l = nil
		}
		return err
	}
	return json.Unmarshal(raw, l)
}

// StringList 把 []string 映射到 jsonb（投票选项、标签名）。
type StringList []string

// Value 实现 driver.Valuer。
func (l StringList) Value() (driver.Value, error) {
	if l == nil {
		return "[]", nil
	}
	b, err := json.Marshal(l)
	return string(b), err
}

// Scan 实现 sql.Scanner。
func (l *StringList) Scan(src any) error {
	raw, err := scanBytes(src)
	if err != nil || raw == nil {
		if err == nil {
			*l = nil
		}
		return err
	}
	return json.Unmarshal(raw, l)
}

func scanBytes(src any) ([]byte, error) {
	if src == nil {
		return nil, nil
	}
	switch v := src.(type) {
	case []byte:
		if len(v) == 0 {
			return nil, nil
		}
		return v, nil
	case string:
		if v == "" {
			return nil, nil
		}
		return []byte(v), nil
	}
	return nil, fmt.Errorf("forum: 不支持的 jsonb 类型 %T", src)
}

// ---------- 状态与策略枚举 ----------

// 版块/主题/回复状态。
const (
	StatusDraft     = "draft"
	StatusPending   = "pending"
	StatusPublished = "published"
	StatusHidden    = "hidden"
	StatusArchived  = "archived"
	StatusDeleted   = "deleted"
)

// 主题类型。
const (
	TypeNormal   = "normal"
	TypeQuestion = "question"
	TypeVote     = "vote"
)

// 查看/发帖策略（主题 inherit 表示沿用版块策略）。
const (
	PolicyInherit      = "inherit"
	PolicyAll          = "all"
	PolicyLogin        = "login"
	PolicyVIP          = "vip"
	PolicyLevels       = "levels"
	PolicySubscription = "subscription"
	PolicyFollow       = "follow"
	PolicyPay          = "pay"
)

// 关注模式。
const (
	FollowFree   = "free"
	FollowPoints = "points"
	FollowPay    = "pay"
)

// 投票模式。
const (
	VoteSingle   = "single"
	VoteMultiple = "multiple"
	VotePK       = "pk"
)

// 隐藏块可见范围。
const (
	HiddenLogin = "login"
	HiddenReply = "reply"
	HiddenVIP   = "vip"
	HiddenPaid  = "paid"
)

// 版主申请状态。
const (
	ApplicationPending  = "pending"
	ApplicationApproved = "approved"
	ApplicationRejected = "rejected"
)

// Category 是版块分区。
type Category struct {
	ID          int64     `gorm:"column:id;primaryKey" json:"id"`
	Name        string    `gorm:"column:name" json:"name"`
	Slug        string    `gorm:"column:slug" json:"slug"`
	Description string    `gorm:"column:description" json:"description"`
	Sort        int       `gorm:"column:sort" json:"sort"`
	Status      string    `gorm:"column:status" json:"status"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
	UpdatedAt   time.Time `gorm:"column:updated_at" json:"updated_at"`
	// PlateCount 仅用于列表展示，不落库。
	PlateCount int64 `gorm:"-" json:"plate_count,omitempty"`
}

// TableName 固定表名。
func (Category) TableName() string { return "forum_categories" }

// Plate 是版块。
type Plate struct {
	ID               int64      `gorm:"column:id;primaryKey" json:"id"`
	CategoryID       int64      `gorm:"column:category_id" json:"category_id"`
	OwnerID          int64      `gorm:"column:owner_id" json:"owner_id"`
	Name             string     `gorm:"column:name" json:"name"`
	Slug             string     `gorm:"column:slug" json:"slug"`
	Description      string     `gorm:"column:description" json:"description"`
	CoverAttachment  int64      `gorm:"column:cover_attachment" json:"cover_attachment"`
	Sort             int        `gorm:"column:sort" json:"sort"`
	Status           string     `gorm:"column:status" json:"status"`
	ViewPolicy       string     `gorm:"column:view_policy" json:"view_policy"`
	ViewMinVIP       int16      `gorm:"column:view_min_vip" json:"view_min_vip"`
	ViewMinLevel     int16      `gorm:"column:view_min_level" json:"view_min_level"`
	ViewPlanID       int64      `gorm:"column:view_plan_id" json:"view_plan_id"`
	ViewPriceMinor   int64      `gorm:"column:view_price_minor" json:"view_price_minor"`
	PostPolicy       string     `gorm:"column:post_policy" json:"post_policy"`
	PostMinVIP       int16      `gorm:"column:post_min_vip" json:"post_min_vip"`
	PostMinLevel     int16      `gorm:"column:post_min_level" json:"post_min_level"`
	PostPlanID       int64      `gorm:"column:post_plan_id" json:"post_plan_id"`
	FollowMode       string     `gorm:"column:follow_mode" json:"follow_mode"`
	FollowPriceMinor int64      `gorm:"column:follow_price_minor" json:"follow_price_minor"`
	FollowPoints     int64      `gorm:"column:follow_points" json:"follow_points"`
	AllowGuestRead   bool       `gorm:"column:allow_guest_read" json:"allow_guest_read"`
	IsFeatured       bool       `gorm:"column:is_featured" json:"is_featured"`
	TopicCount       int        `gorm:"column:topic_count" json:"topic_count"`
	FollowerCount    int        `gorm:"column:follower_count" json:"follower_count"`
	LastTopicID      int64      `gorm:"column:last_topic_id" json:"last_topic_id"`
	LastTopicAt      *time.Time `gorm:"column:last_topic_at" json:"last_topic_at,omitempty"`
	CreatedAt        time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt        time.Time  `gorm:"column:updated_at" json:"updated_at"`
	// CategoryName 仅用于展示。
	CategoryName string `gorm:"-" json:"category_name,omitempty"`
	// IsFollowing / IsModerator 由 service 按当前用户填充。
	IsFollowing bool `gorm:"-" json:"is_following,omitempty"`
	IsModerator bool `gorm:"-" json:"is_moderator,omitempty"`
}

// TableName 固定表名。
func (Plate) TableName() string { return "forum_plates" }

// PlateModerator 版块版主。
type PlateModerator struct {
	PlateID   int64     `gorm:"column:plate_id;primaryKey" json:"plate_id"`
	UserID    int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	GrantedBy int64     `gorm:"column:granted_by" json:"granted_by"`
	CreatedAt time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (PlateModerator) TableName() string { return "forum_plate_moderators" }

// PlateFollow 关注关系。
type PlateFollow struct {
	PlateID     int64     `gorm:"column:plate_id;primaryKey" json:"plate_id"`
	UserID      int64     `gorm:"column:user_id;primaryKey" json:"user_id"`
	Source      string    `gorm:"column:source" json:"source"`
	OrderNumber string    `gorm:"column:order_number" json:"order_number"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (PlateFollow) TableName() string { return "forum_plate_follows" }

// PlateEntitlement 付费关注/加入权益（退款时撤销）。
type PlateEntitlement struct {
	PlateID     int64      `gorm:"column:plate_id;primaryKey" json:"plate_id"`
	UserID      int64      `gorm:"column:user_id;primaryKey" json:"user_id"`
	OrderNumber string     `gorm:"column:order_number" json:"order_number"`
	GrantedAt   time.Time  `gorm:"column:granted_at" json:"granted_at"`
	RevokedAt   *time.Time `gorm:"column:revoked_at" json:"revoked_at,omitempty"`
}

// TableName 固定表名。
func (PlateEntitlement) TableName() string { return "forum_plate_entitlements" }

// ModeratorApplication 版主申请。
type ModeratorApplication struct {
	ID          int64      `gorm:"column:id;primaryKey" json:"id"`
	PlateID     int64      `gorm:"column:plate_id" json:"plate_id"`
	UserID      int64      `gorm:"column:user_id" json:"user_id"`
	Reason      string     `gorm:"column:reason" json:"reason"`
	Status      string     `gorm:"column:status" json:"status"`
	ProcessedBy int64      `gorm:"column:processed_by" json:"processed_by"`
	ProcessedAt *time.Time `gorm:"column:processed_at" json:"processed_at,omitempty"`
	CreatedAt   time.Time  `gorm:"column:created_at" json:"created_at"`
	// 展示用。
	PlateName string `gorm:"-" json:"plate_name,omitempty"`
	Username  string `gorm:"-" json:"username,omitempty"`
}

// TableName 固定表名。
func (ModeratorApplication) TableName() string { return "forum_moderator_applications" }
