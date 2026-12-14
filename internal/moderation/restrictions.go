package moderation

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 限制类型与作用域。
const (
	RestrictWarn    = "warn"
	RestrictMute    = "mute"
	RestrictSuspend = "suspend"
	RestrictBan     = "ban"

	ScopeGlobal = "global"
	ScopeForum  = "forum"
)

// Restriction 对应 user_restrictions 表（V1 建表，V3 起有服务层）。
type Restriction struct {
	ID        int64      `gorm:"column:id;primaryKey" json:"id"`
	UserID    int64      `gorm:"column:user_id" json:"user_id"`
	Type      string     `gorm:"column:type" json:"type"`
	Reason    string     `gorm:"column:reason" json:"reason"`
	Scope     string     `gorm:"column:scope" json:"scope"`
	CreatedBy int64      `gorm:"column:created_by" json:"created_by"`
	ExpiresAt *time.Time `gorm:"column:expires_at" json:"expires_at,omitempty"`
	CreatedAt time.Time  `gorm:"column:created_at" json:"created_at"`
}

// TableName 固定表名。
func (Restriction) TableName() string { return "user_restrictions" }

// RestrictInput 新增限制。
type RestrictInput struct {
	UserID    int64
	Type      string
	Reason    string
	Scope     string
	CreatedBy int64
	// Days > 0 表示 N 天后自动解除；0 表示永久。
	Days int
}

// Restrict 新增一条限制。
func (s *Service) Restrict(ctx context.Context, in RestrictInput) (*Restriction, error) {
	if s == nil || s.db == nil || in.UserID <= 0 {
		return nil, httpx.BadRequest("invalid_user", "用户无效")
	}
	switch in.Type {
	case RestrictWarn, RestrictMute, RestrictSuspend, RestrictBan:
	default:
		return nil, httpx.BadRequest("invalid_type", "限制类型无效")
	}
	scope := in.Scope
	if scope == "" {
		scope = ScopeGlobal
	}
	r := &Restriction{UserID: in.UserID, Type: in.Type, Reason: strings.TrimSpace(in.Reason),
		Scope: scope, CreatedBy: in.CreatedBy, CreatedAt: time.Now().UTC()}
	if in.Days > 0 {
		exp := time.Now().UTC().AddDate(0, 0, in.Days)
		r.ExpiresAt = &exp
	}
	if err := s.db.WithContext(ctx).Create(r).Error; err != nil {
		return nil, err
	}
	return r, nil
}

// Lift 解除限制。
func (s *Service) Lift(ctx context.Context, id int64) error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.WithContext(ctx).Delete(&Restriction{}, id).Error
}

// Restrictions 列出某用户的限制。
func (s *Service) Restrictions(ctx context.Context, userID int64) ([]Restriction, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return nil, nil
	}
	var out []Restriction
	err := s.db.WithContext(ctx).Where("user_id = ?", userID).Order("id DESC").Find(&out).Error
	return out, err
}

// ActiveRestriction 返回用户在指定作用域内生效的限制（mute/suspend/ban 优先级最高）。
//
// scope 传 "forum" 时同时匹配 global 与 forum；传 "global" 只匹配 global。
func (s *Service) ActiveRestriction(ctx context.Context, userID int64, scope string) (*Restriction, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return nil, nil
	}
	scopes := []string{ScopeGlobal}
	if scope != "" && scope != ScopeGlobal {
		scopes = append(scopes, scope)
	}
	var r Restriction
	err := s.db.WithContext(ctx).
		Where("user_id = ? AND type IN ? AND scope IN ?", userID,
			[]string{RestrictMute, RestrictSuspend, RestrictBan}, scopes).
		Where("expires_at IS NULL OR expires_at > now()").
		Order("id DESC").Take(&r).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// IsMuted 判断用户在作用域内是否被禁言/封禁。
func (s *Service) IsMuted(ctx context.Context, userID int64, scope string) bool {
	r, err := s.ActiveRestriction(ctx, userID, scope)
	return err == nil && r != nil
}
