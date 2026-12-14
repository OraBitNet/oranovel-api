package moderation

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// 分级可见性与用户信誉。
//
// 规则：
//   - VIP 或等级达标 → 可信用户，先发后审；
//   - 其余用户 + 命中 review 级 → shadow_hidden（仅作者自己可见），入队等 L3；
//   - block 级任何用户都直接拒绝（在 Gate 里处理，不进入这里）。
//
// 信誉只依赖两张很轻的表（user_memberships / user_levels），
// 一次查询就能拿到，不需要注入 level.Service（避免跨包耦合）。

// TrustedMinLevel 是「可信用户」的最低等级。
const TrustedMinLevel = 5

// Reputation 是判定用户信誉的数据源。DB 为 nil 时一律按低信誉处理（保守）。
type Reputation struct {
	DB *gorm.DB
	// TrustedLevel 可覆盖默认阈值（0 表示用 TrustedMinLevel）。
	TrustedLevel int
}

// NewReputation 构造信誉判定器。
func NewReputation(db *gorm.DB) *Reputation { return &Reputation{DB: db} }

// IsTrusted 判断用户是否走「先发后审」。
//
// 查询失败一律返回 false：宁可多一道影子隐藏，也不能把未审内容直接公开。
func (r *Reputation) IsTrusted(ctx context.Context, userID int64) bool {
	if r == nil || r.DB == nil || userID <= 0 {
		return false
	}
	minLevel := r.TrustedLevel
	if minLevel <= 0 {
		minLevel = TrustedMinLevel
	}
	var row struct {
		VIP   bool `gorm:"column:is_vip"`
		Level int  `gorm:"column:level"`
	}
	err := r.DB.WithContext(ctx).Raw(`
		SELECT
			EXISTS(SELECT 1 FROM user_memberships m
			       WHERE m.user_id = ? AND m.level > 0
			         AND (m.expires_at IS NULL OR m.expires_at > now())) AS is_vip,
			COALESCE((SELECT level FROM user_levels WHERE user_id = ?), 1) AS level`,
		userID, userID).Scan(&row).Error
	if err != nil {
		return false
	}
	return row.VIP || row.Level >= minLevel
}

// AccountAgeHours 返回账号注册至今的小时数；查不到时返回 0（按新账号处理）。
func (r *Reputation) AccountAgeHours(ctx context.Context, userID int64) int64 {
	if r == nil || r.DB == nil || userID <= 0 {
		return 0
	}
	var created *time.Time
	if err := r.DB.WithContext(ctx).Raw(
		`SELECT created_at FROM users WHERE id = ?`, userID).Scan(&created).Error; err != nil {
		return 0
	}
	if created == nil {
		return 0
	}
	hours := int64(time.Since(*created).Hours())
	if hours < 0 {
		return 0
	}
	return hours
}

// IsVerified 判断用户是否已实名认证。表或列缺失时按未认证处理。
func (r *Reputation) IsVerified(ctx context.Context, userID int64) bool {
	if r == nil || r.DB == nil || userID <= 0 {
		return false
	}
	var ok bool
	err := r.DB.WithContext(ctx).Raw(`
		SELECT EXISTS(SELECT 1 FROM identity_applications
		              WHERE user_id = ? AND status = 'verified')`, userID).Scan(&ok).Error
	return err == nil && ok
}

// WordSource 是词库的 GORM 数据源，实现 AutomatonStore.Reload 依赖的加载器。
//
// MAX(updated_at) 作为版本号：词条增删改都会刷新它，
// 热加载任务据此跳过「无变化」的轮次（避免每 5 分钟重建一万词条的自动机）。
type WordSource struct{ DB *gorm.DB }

// LoadWords 实现 wordLister。
func (w *WordSource) LoadWords(ctx context.Context) (int64, []Word, error) {
	if w == nil || w.DB == nil {
		return 0, nil, nil
	}
	var rows []ModerationWord
	if err := w.DB.WithContext(ctx).
		Where("is_enabled = TRUE").
		Order("id ASC").Find(&rows).Error; err != nil {
		return 0, nil, err
	}
	var version int64
	if len(rows) > 0 {
		var maxUpdated *time.Time
		for i := range rows {
			if maxUpdated == nil || rows[i].UpdatedAt.After(*maxUpdated) {
				t := rows[i].UpdatedAt
				maxUpdated = &t
			}
		}
		if maxUpdated != nil {
			version = maxUpdated.Unix()
		}
	}
	if version == 0 {
		version = int64(len(rows))
	}
	words := make([]Word, 0, len(rows))
	for _, r := range rows {
		words = append(words, Word{
			Text: r.Word, Category: r.Category, ActionLevel: r.ActionLevel,
		})
	}
	return version, words, nil
}
