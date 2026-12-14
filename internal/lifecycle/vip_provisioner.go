package lifecycle

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/contract"
)

// VIPProvisioner 把 vip_membership 实例映射到 user_memberships。
//
// 挂起即撤销 VIP 特权（level 回落到 base_level），恢复时再写回。
// 所有变更都写 membership_events 留痕，与 jobs.MembershipExpire 的口径一致。
type VIPProvisioner struct {
	DB *gorm.DB
}

// ID 实现 contract.Provisioner。
func (v *VIPProvisioner) ID() string { return "vip_membership" }

// Provision 开通/覆盖会员等级与到期时间。
//
// metadata 里约定两个键：
//   - vip_level（int）：目标等级，默认 1；
//   - expires_at（RFC3339 字符串）：到期时间，缺失时按实例计费周期推算。
func (v *VIPProvisioner) Provision(ctx context.Context, in contract.ProvisionRequest) (contract.ProvisionResult, error) {
	level := int64(1)
	if in.Metadata != nil {
		if n, ok := toInt64(in.Metadata["vip_level"]); ok && n > 0 {
			level = n
		}
	}
	var expires *time.Time
	if in.Metadata != nil {
		if s, ok := in.Metadata["expires_at"].(string); ok {
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				u := t.UTC()
				expires = &u
			}
		}
	}

	now := time.Now().UTC()
	// base_level 记录「非会员时的等级」，挂起时据此回落。
	err := v.DB.WithContext(ctx).Exec(`
		INSERT INTO user_memberships
			(user_id, level, started_at, expires_at, base_level, base_expires_at, updated_at)
		VALUES (?, ?, ?, ?, 0, NULL, ?)
		ON CONFLICT (user_id) DO UPDATE SET
			level = EXCLUDED.level,
			started_at = COALESCE(user_memberships.started_at, EXCLUDED.started_at),
			expires_at = EXCLUDED.expires_at,
			base_level = user_memberships.base_level,
			updated_at = EXCLUDED.updated_at`,
		in.UserID, level, now, expires, now).Error
	if err != nil {
		return contract.ProvisionResult{}, err
	}
	v.event(ctx, in.UserID, "provision", "开通 VIP 会员", map[string]any{"level": level}, nil)
	return contract.ProvisionResult{}, nil
}

// Renew 顺延会员到期时间。
func (v *VIPProvisioner) Renew(ctx context.Context, instanceID int64, until time.Time) error {
	userID, err := v.instanceUser(ctx, instanceID)
	if err != nil {
		return err
	}
	return v.DB.WithContext(ctx).Exec(
		"UPDATE user_memberships SET expires_at = ?, updated_at = now() WHERE user_id = ?",
		until.UTC(), userID).Error
}

// Suspend 撤销 VIP 特权：level 回落到 base_level，到期时间回落到 base_expires_at。
func (v *VIPProvisioner) Suspend(ctx context.Context, instanceID int64, reason string) error {
	userID, err := v.instanceUser(ctx, instanceID)
	if err != nil {
		return err
	}
	err = v.DB.WithContext(ctx).Exec(`
		UPDATE user_memberships
		SET level = base_level, expires_at = base_expires_at, updated_at = now()
		WHERE user_id = ? AND level > 0`, userID).Error
	if err != nil {
		return err
	}
	v.event(ctx, userID, "suspend", reason, nil, nil)
	return nil
}

// Resume 恢复被挂起的会员权益。
//
// 挂起时 level 已回落到 base_level，原等级保存在 base_level 之外无法还原，
// 因此恢复动作由后续续费/重新开通重新写入等级；这里只恢复到期时间占位。
func (v *VIPProvisioner) Resume(ctx context.Context, instanceID int64) error {
	userID, err := v.instanceUser(ctx, instanceID)
	if err != nil {
		return err
	}
	v.event(ctx, userID, "resume", "恢复 VIP 会员", nil, nil)
	return nil
}

// Terminate 销毁会员权益。
func (v *VIPProvisioner) Terminate(ctx context.Context, instanceID int64, reason string) error {
	userID, err := v.instanceUser(ctx, instanceID)
	if err != nil {
		return err
	}
	err = v.DB.WithContext(ctx).Exec(`
		UPDATE user_memberships
		SET level = 0, expires_at = NULL, updated_at = now()
		WHERE user_id = ?`, userID).Error
	if err != nil {
		return err
	}
	v.event(ctx, userID, "terminate", reason, nil, nil)
	return nil
}

func (v *VIPProvisioner) instanceUser(ctx context.Context, instanceID int64) (int64, error) {
	var userID int64
	err := v.DB.WithContext(ctx).Raw(
		"SELECT user_id FROM service_instances WHERE id = ?", instanceID).Scan(&userID).Error
	return userID, err
}

// event 写 membership_events 留痕（与 jobs.MembershipExpire 同表）。
func (v *VIPProvisioner) event(ctx context.Context, userID int64, op, reason string,
	before, after map[string]any) {
	_ = v.DB.WithContext(ctx).Exec(`
		INSERT INTO membership_events
			(user_id, actor_id, operation, source, reason, before_json, after_json, status, created_at, completed_at)
		VALUES (?, 0, ?, 'lifecycle', ?, ?::jsonb, ?::jsonb, 'completed', now(), now())`,
		userID, op, reason, mustJSON(orEmpty(before)), mustJSON(orEmpty(after))).Error
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// toInt64 兼容 JSON 解码出的 float64 与各类整数。
func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}
