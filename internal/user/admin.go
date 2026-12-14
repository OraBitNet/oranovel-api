package user

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 后台用户管理：编辑资料、切换状态、软删除、吊销会话。
//
// 这里的每个方法都假定调用方已经通过 users.edit / users.restrict 权限校验，
// 不再重复做角色判断；「不能操作自己」「不能锁死最后一个管理员」属于 handler
// 层的业务保护，因为那需要读取当前操作者身份。

// AllowedStatus 是后台可手动设置的账号状态。
//
// deleted 只由软删除产生，不在这里：它是 deleted_at 的展示口径，允许手工设置
// 会让「列表里看不见但数据还在」的状态与真正的注销混在一起。
var AllowedStatus = map[string]bool{
	"active":    true,
	"banned":    true,
	"suspended": true,
	"pending":   true,
}

// AdminUpdateInput 是后台编辑用户资料的入参。nil 表示不改该字段。
type AdminUpdateInput struct {
	Username      *string
	Email         *string
	Phone         *string
	DisplayName   *string
	EmailVerified *bool
}

// AdminUpdate 后台编辑用户名、邮箱、昵称与邮箱验证状态。
//
// 与 UpdateProfile 的区别：这里可以改登录标识（username/email），因此必须
// 走用户名与邮箱的完整校验，并把唯一冲突映射成 409 而不是 500。
func (s *Service) AdminUpdate(ctx context.Context, id int64, in AdminUpdateInput) (*User, error) {
	if _, err := s.GetByID(ctx, id); err != nil {
		return nil, err
	}
	updates := map[string]any{}
	if in.Username != nil {
		name := strings.TrimSpace(*in.Username)
		if err := ValidateUsername(name); err != nil {
			return nil, err
		}
		updates["username"] = name
	}
	if in.Email != nil {
		email := strings.ToLower(strings.TrimSpace(*in.Email))
		// 手机号注册的账号没有邮箱，空值合法；填了才校验格式。
		if email != "" {
			if err := ValidateEmail(email); err != nil {
				return nil, err
			}
		}
		updates["email"] = email
	}
	if in.Phone != nil {
		phone := strings.TrimSpace(*in.Phone)
		if phone == "" {
			// 空值表示解绑：手机号与验证时间一起清掉。
			updates["phone"] = ""
			updates["phone_verified_at"] = nil
		} else {
			if !IsPhoneNumber(phone) {
				return nil, httpx.BadRequest("invalid_phone", "手机号格式无效")
			}
			// 后台直接写入视为已验证：这里没有短信验证码环节，
			// 但管理员改号本身已经是一次人工核验。
			updates["phone"] = phone
			updates["phone_verified_at"] = time.Now().UTC()
		}
	}
	if in.DisplayName != nil {
		display := strings.TrimSpace(*in.DisplayName)
		if display == "" {
			return nil, httpx.BadRequest("invalid_display_name", "昵称不能为空")
		}
		if len([]rune(display)) > 60 {
			return nil, httpx.BadRequest("invalid_display_name", "昵称过长")
		}
		updates["display_name"] = display
	}
	if in.EmailVerified != nil {
		if *in.EmailVerified {
			updates["email_verified_at"] = time.Now().UTC()
		} else {
			updates["email_verified_at"] = nil
		}
	}
	if len(updates) == 0 {
		return s.GetByID(ctx, id)
	}
	// Update 用 map 时 gorm 不会跳过零值，取消验证写 NULL 才能生效。
	if err := s.db.WithContext(ctx).Model(&User{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		if isUniqueViolation(err) {
			return nil, httpx.Conflict("user_exists", "用户名、邮箱或手机号已被占用")
		}
		return nil, err
	}
	return s.GetByID(ctx, id)
}

// SetStatus 切换账号状态。
func (s *Service) SetStatus(ctx context.Context, id int64, status string) (*User, error) {
	status = strings.TrimSpace(status)
	if !AllowedStatus[status] {
		return nil, httpx.BadRequest("invalid_status", "账号状态无效")
	}
	if _, err := s.GetByID(ctx, id); err != nil {
		return nil, err
	}
	if err := s.db.WithContext(ctx).Model(&User{}).Where("id = ?", id).
		Update("status", status).Error; err != nil {
		return nil, err
	}
	return s.GetByID(ctx, id)
}

// SoftDelete 软删除用户（写 deleted_at）。
//
// 不物理删除：订单、账本分录、书评都指向 users.id，硬删会连带清空资金事实。
func (s *Service) SoftDelete(ctx context.Context, id int64) error {
	res := s.db.WithContext(ctx).Model(&User{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Update("deleted_at", time.Now().UTC())
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// RevokeSessions 清除该用户的前台会话并吊销后台刷新令牌。
//
// 会话中间件只校验 sessions 表与过期时间，不读 users.status；封禁、改密、
// 注销之后不删行，被处理的账号仍能带着旧 Cookie 继续访问。
// 后台 access token 是 15 分钟自过期的 JWT，吊销 api_tokens 即可阻断续期。
func (s *Service) RevokeSessions(ctx context.Context, id int64) error {
	if err := s.db.WithContext(ctx).Exec(
		`DELETE FROM sessions WHERE user_id = ?`, id).Error; err != nil {
		return err
	}
	return s.db.WithContext(ctx).Exec(
		`UPDATE api_tokens SET revoked_at = now() WHERE user_id = ? AND revoked_at IS NULL`, id).Error
}

// HasRole 判断用户是否拥有某个角色。
func (s *Service) HasRole(ctx context.Context, id int64, key string) (bool, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM user_roles ur
		JOIN roles r ON r.id = ur.role_id
		WHERE ur.user_id = ? AND r.key = ?`, id, key).Scan(&n).Error
	return n > 0, err
}

// CountActiveAdmins 统计除 excludeID 之外的可用管理员数量。
//
// 用于「不能封禁/删除最后一个管理员」：否则后台会把自己锁在门外，
// 而恢复它必须直接改数据库。
func (s *Service) CountActiveAdmins(ctx context.Context, excludeID int64) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(DISTINCT u.id) FROM users u
		JOIN user_roles ur ON ur.user_id = u.id
		JOIN roles r ON r.id = ur.role_id
		WHERE r.key = 'admin' AND u.deleted_at IS NULL AND u.status = 'active' AND u.id <> ?`,
		excludeID).Scan(&n).Error
	return n, err
}

// ListRoles 返回全部角色，供后台新建用户时选择。
func (s *Service) ListRoles(ctx context.Context) ([]Role, error) {
	var rows []Role
	err := s.db.WithContext(ctx).Table("roles").Order("id").Find(&rows).Error
	return rows, err
}

// SetRoles 用给定角色集合替换用户的角色，整个过程在一个事务里完成。
//
// 角色 key 必须已经由调用方校验；这里用 INSERT ... SELECT 按 key 查 id，
// 未知 key 会插入 0 行而不是报错，因此校验不能省。
func (s *Service) SetRoles(ctx context.Context, userID int64, keys []string) error {
	tx := s.db.WithContext(ctx).Begin()
	if tx.Error != nil {
		return tx.Error
	}
	if err := tx.Exec(`DELETE FROM user_roles WHERE user_id = ?`, userID).Error; err != nil {
		tx.Rollback()
		return err
	}
	for _, key := range keys {
		if err := tx.Exec(`
			INSERT INTO user_roles (user_id, role_id)
			SELECT ?, id FROM roles WHERE key = ?`, userID, key).Error; err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit().Error
}

// Role 是角色表的一行。
type Role struct {
	Key  string `gorm:"column:key" json:"key"`
	Name string `gorm:"column:name" json:"name"`
}

// OAuthBinding 是后台可见的第三方绑定详情。
type OAuthBinding struct {
	Provider    string    `gorm:"column:provider" json:"provider"`
	ProviderUID string    `gorm:"column:provider_uid" json:"provider_uid"`
	Nickname    string    `gorm:"column:nickname" json:"nickname"`
	Email       string    `gorm:"column:email" json:"email"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"created_at"`
}

// OAuthBindings 列出用户已绑定的第三方账号（含昵称与邮箱，便于后台核对）。
func OAuthBindings(ctx context.Context, db *gorm.DB, userID int64) ([]OAuthBinding, error) {
	var rows []OAuthBinding
	err := db.WithContext(ctx).Raw(`
		SELECT provider, provider_uid, nickname, email, created_at
		FROM user_oauth_accounts WHERE user_id = ? ORDER BY provider`, userID).
		Scan(&rows).Error
	return rows, err
}

// UnbindOAuth 解除某个平台的绑定；没有绑定时返回 ErrNotFound。
func UnbindOAuth(ctx context.Context, db *gorm.DB, userID int64, provider string) error {
	res := db.WithContext(ctx).Exec(
		`DELETE FROM user_oauth_accounts WHERE user_id = ? AND provider = ?`, userID, provider)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}
