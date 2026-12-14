// Package user 实现用户实体、资料与角色。
package user

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// User 对应 users 表。
type User struct {
	ID               int64      `gorm:"column:id;primaryKey" json:"id"`
	Username         string     `gorm:"column:username" json:"username"`
	Email            string     `gorm:"column:email" json:"email"`
	Phone            string     `gorm:"column:phone" json:"phone"`
	PasswordHash     string     `gorm:"column:password_hash" json:"-"`
	DisplayName      string     `gorm:"column:display_name" json:"display_name"`
	AvatarAttachment int64      `gorm:"column:avatar_attachment" json:"avatar_attachment"`
	Bio              string     `gorm:"column:bio" json:"bio"`
	Website          string     `gorm:"column:website" json:"website"`
	Status           string     `gorm:"column:status" json:"status"`
	EmailVerifiedAt  *time.Time `gorm:"column:email_verified_at" json:"email_verified_at,omitempty"`
	PhoneVerifiedAt  *time.Time `gorm:"column:phone_verified_at" json:"phone_verified_at,omitempty"`
	LastLoginAt      *time.Time `gorm:"column:last_login_at" json:"last_login_at,omitempty"`
	RegisterIP       *string    `gorm:"column:register_ip" json:"register_ip,omitempty"`
	CreatedAt        time.Time  `gorm:"column:created_at" json:"created_at"`
	UpdatedAt        time.Time  `gorm:"column:updated_at" json:"updated_at"`
	DeletedAt        *time.Time `gorm:"column:deleted_at" json:"-"`
}

// TableName 固定表名。
func (User) TableName() string { return "users" }

// Profile 对应用户扩展资料。
type Profile struct {
	UserID          int64          `gorm:"column:user_id;primaryKey" json:"user_id"`
	Gender          string         `gorm:"column:gender" json:"gender"`
	Birthday        *time.Time     `gorm:"column:birthday" json:"birthday,omitempty"`
	Location        string         `gorm:"column:location" json:"location"`
	Signature       string         `gorm:"column:signature" json:"signature"`
	CoverAttachment int64          `gorm:"column:cover_attachment" json:"cover_attachment"`
	Prefs           map[string]any `gorm:"column:prefs;type:jsonb;serializer:json" json:"prefs"`
	UpdatedAt       time.Time      `gorm:"column:updated_at" json:"updated_at"`
}

// TableName 固定表名。
func (Profile) TableName() string { return "user_profiles" }

// ConsentRecord 对应 user_consents 表：协议同意留痕。
//
// 这张表是举证材料，因此只增不改：同一用户对同一文档的同一版本只有一行
// （uq_user_consents），升版会新增一行而不是覆盖历史。
type ConsentRecord struct {
	ID           int64     `gorm:"column:id;primaryKey" json:"id"`
	UserID       int64     `gorm:"column:user_id" json:"user_id"`
	DocKey       string    `gorm:"column:doc_key" json:"doc_key"`
	DocVersion   string    `gorm:"column:doc_version" json:"doc_version"`
	DocumentHash string    `gorm:"column:document_hash" json:"document_hash"`
	Source       string    `gorm:"column:source" json:"source"`
	IP           *string   `gorm:"column:ip" json:"-"`
	UA           string    `gorm:"column:ua" json:"-"`
	AgreedAt     time.Time `gorm:"column:agreed_at" json:"agreed_at"`
}

// TableName 固定表名。
func (ConsentRecord) TableName() string { return "user_consents" }

// ConsentInput 描述一条待写入的同意记录。
type ConsentInput struct {
	DocKey       string
	DocVersion   string
	DocumentHash string
	// Source 取值 signup / oauth / reconsent，与迁移里的 CHECK 约束一致。
	Source string
	IP     string
	UA     string
}

// Service 用户业务。
type Service struct {
	db     *gorm.DB
	hasher auth.Argon2Params
}

// NewService 构造用户服务。hasher 为 nil 时使用生产参数。
func NewService(db *gorm.DB, hasher *auth.Argon2Params) *Service {
	p := auth.DefaultArgon2
	if hasher != nil {
		p = *hasher
	}
	return &Service{db: db, hasher: p}
}

// ErrNotFound 表示用户不存在。
var ErrNotFound = errors.New("user_not_found")

// GetByID 按 id 读取未删除用户。
func (s *Service) GetByID(ctx context.Context, id int64) (*User, error) {
	var u User
	err := s.db.WithContext(ctx).Where("id = ? AND deleted_at IS NULL", id).Take(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// GetByUsername 按用户名读取未删除用户（大小写不敏感，citext 保证）。
//
// 与 GetByLogin 的区别：这里只匹配 username，绝不匹配 email。公开个人主页的
// 地址由它解析——若复用 GetByLogin，/u/<某个邮箱> 就能确认邮箱是否存在。
func (s *Service) GetByUsername(ctx context.Context, username string) (*User, error) {
	var u User
	err := s.db.WithContext(ctx).
		Where("username = ? AND deleted_at IS NULL", username).
		Take(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// UsernamesByIDs 批量取 id → 用户名，供书评、段评等列表把昵称渲染成主页链接。
// 查不到或已删除的 id 不出现在结果里。
func (s *Service) UsernamesByIDs(ctx context.Context, ids []int64) (map[int64]string, error) {
	out := make(map[int64]string, len(ids))
	if s == nil || s.db == nil || len(ids) == 0 {
		return out, nil
	}
	// 去重，避免调用方传入重复 id 时把 IN 列表撑大。
	uniq := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		uniq = append(uniq, id)
	}
	if len(uniq) == 0 {
		return out, nil
	}
	var rows []struct {
		ID       int64  `gorm:"column:id"`
		Username string `gorm:"column:username"`
	}
	if err := s.db.WithContext(ctx).Raw(
		"SELECT id, username FROM users WHERE id IN ? AND deleted_at IS NULL", uniq,
	).Scan(&rows).Error; err != nil {
		return out, err
	}
	for _, row := range rows {
		out[row.ID] = row.Username
	}
	return out, nil
}

// GetByLogin 按用户名、邮箱或手机号读取。
//
// 空登录名直接视为不存在：手机号注册的账号邮箱是空串，若放行空串查询，
// (username = ” OR email = ” OR phone = ”) 会随缘命中这类账号。
func (s *Service) GetByLogin(ctx context.Context, login string) (*User, error) {
	login = strings.TrimSpace(login)
	if login == "" {
		return nil, ErrNotFound
	}
	var u User
	err := s.db.WithContext(ctx).
		Where("(username = ? OR email = ? OR phone = ?) AND deleted_at IS NULL", login, login, login).
		Take(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// GetByPhone 按手机号读取未删除用户。
func (s *Service) GetByPhone(ctx context.Context, phone string) (*User, error) {
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return nil, ErrNotFound
	}
	var u User
	err := s.db.WithContext(ctx).
		Where("phone = ? AND deleted_at IS NULL", phone).
		Take(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// SetPhone 绑定或换绑手机号。手机号已被其它账号占用时返回 409。
func (s *Service) SetPhone(ctx context.Context, userID int64, phone string) error {
	phone = strings.TrimSpace(phone)
	if !IsPhoneNumber(phone) {
		return httpx.BadRequest("invalid_phone", "手机号格式无效")
	}
	var n int64
	if err := s.db.WithContext(ctx).Model(&User{}).
		Where("phone = ? AND id <> ? AND deleted_at IS NULL", phone, userID).
		Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return httpx.Conflict("phone_taken", "该手机号已被其他账号使用")
	}
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Model(&User{}).Where("id = ?", userID).Updates(map[string]any{
		"phone":             phone,
		"phone_verified_at": now,
		"updated_at":        now,
	}).Error
}

// ClearPhone 解绑手机号。
func (s *Service) ClearPhone(ctx context.Context, userID int64) error {
	return s.db.WithContext(ctx).Model(&User{}).Where("id = ?", userID).Updates(map[string]any{
		"phone":             "",
		"phone_verified_at": nil,
		"updated_at":        time.Now().UTC(),
	}).Error
}

// ExistsUsername 与 ExistsEmail 供注册校验。
func (s *Service) ExistsUsername(ctx context.Context, username string) bool {
	var n int64
	_ = s.db.WithContext(ctx).Model(&User{}).Where("username = ?", username).Count(&n).Error
	return n > 0
}

func (s *Service) ExistsEmail(ctx context.Context, email string) bool {
	// 空串是「手机号注册、没有邮箱」的占位值，不参与唯一性判断。
	if strings.TrimSpace(email) == "" {
		return false
	}
	var n int64
	_ = s.db.WithContext(ctx).Model(&User{}).Where("email = ?", email).Count(&n).Error
	return n > 0
}

// ExistsPhone 判断手机号是否已被未删除账号占用。
func (s *Service) ExistsPhone(ctx context.Context, phone string) bool {
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return false
	}
	var n int64
	_ = s.db.WithContext(ctx).Model(&User{}).
		Where("phone = ? AND deleted_at IS NULL", phone).Count(&n).Error
	return n > 0
}

// CreateInput 是注册/建用户入参。
type CreateInput struct {
	Username    string
	Email       string
	Phone       string
	Password    string
	DisplayName string
	RoleKey     string
	Verified    bool
	// PhoneVerified 表示手机号已通过短信验证码校验，建号时直接写已验证时间。
	PhoneVerified bool
	RegisterIP    string
	// Consents 是建号时一并落库的协议同意记录。
	//
	// 必须与建号在同一个事务内完成：Create 内部已经开了事务，
	// 外层再套一层会因为 GORM 的假嵌套变成两段独立事务，
	// 从而出现「有账号但无同意记录」——这比注册失败危险得多。
	Consents []ConsentInput
}

// Create 创建用户并绑定角色。用户名/邮箱/手机号冲突返回 409。
func (s *Service) Create(ctx context.Context, in CreateInput) (*User, error) {
	if err := ValidateUsername(in.Username); err != nil {
		return nil, err
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	// 邮箱可为空：手机号注册的账号没有邮箱。填了就必须合法。
	if email != "" {
		if err := ValidateEmail(email); err != nil {
			return nil, err
		}
	}
	phone := strings.TrimSpace(in.Phone)
	if phone != "" && !IsPhoneNumber(phone) {
		return nil, httpx.BadRequest("invalid_phone", "手机号格式无效")
	}
	if err := ValidatePassword(in.Password); err != nil {
		return nil, err
	}
	hash, err := auth.HashPassword(in.Password, s.hasher)
	if err != nil {
		return nil, err
	}
	display := strings.TrimSpace(in.DisplayName)
	if display == "" {
		display = in.Username
	}
	roleKey := in.RoleKey
	if roleKey == "" {
		roleKey = "user"
	}
	now := time.Now().UTC()
	u := &User{
		Username:     strings.TrimSpace(in.Username),
		Email:        email,
		Phone:        phone,
		PasswordHash: hash,
		DisplayName:  display,
		Status:       "active",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if ip := strings.TrimSpace(in.RegisterIP); ip != "" {
		u.RegisterIP = &ip
	}
	if in.Verified {
		u.EmailVerifiedAt = &now
	}
	if in.PhoneVerified && phone != "" {
		u.PhoneVerifiedAt = &now
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(u).Error; err != nil {
			if isUniqueViolation(err) {
				return httpx.Conflict("user_exists", "用户名、邮箱或手机号已被占用")
			}
			return err
		}
		var role struct{ ID int64 }
		if err := tx.Table("roles").Select("id").Where("key = ?", roleKey).Take(&role).Error; err != nil {
			return err
		}
		if err := tx.Table("user_roles").Create(map[string]any{"user_id": u.ID, "role_id": role.ID}).Error; err != nil {
			return err
		}
		return insertConsents(tx, u.ID, in.Consents)
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}

// Authenticate 校验登录凭据，失败时统一返回 401 文案，避免枚举。
func (s *Service) Authenticate(ctx context.Context, login, password string) (*User, error) {
	u, err := s.GetByLogin(ctx, strings.TrimSpace(login))
	if err != nil {
		auth.VerifyDummy(password)
		return nil, httpx.Unauthorized("用户名或密码错误")
	}
	if !auth.VerifyPassword(password, u.PasswordHash) {
		return nil, httpx.Unauthorized("用户名或密码错误")
	}
	if u.Status != "active" {
		return nil, httpx.Forbidden("account_disabled", "账号已被禁用")
	}
	now := time.Now().UTC()
	_ = s.db.WithContext(ctx).Model(&User{}).Where("id = ?", u.ID).Update("last_login_at", now).Error
	u.LastLoginAt = &now
	return u, nil
}

// RolesAndPermissions 读取用户的角色与权限点。
func (s *Service) RolesAndPermissions(ctx context.Context, userID int64) ([]string, []string, error) {
	var roles []string
	if err := s.db.WithContext(ctx).Raw(`
		SELECT r.key FROM roles r JOIN user_roles ur ON ur.role_id = r.id WHERE ur.user_id = ?`, userID).
		Scan(&roles).Error; err != nil {
		return nil, nil, err
	}
	var perms []string
	if err := s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT p.key FROM permissions p
		JOIN role_permissions rp ON rp.permission_id = p.id
		JOIN user_roles ur ON ur.role_id = rp.role_id
		WHERE ur.user_id = ?`, userID).Scan(&perms).Error; err != nil {
		return nil, nil, err
	}
	return roles, perms, nil
}

// GetProfile 读取用户扩展资料；缺失时返回零值而不是错误。
func (s *Service) GetProfile(ctx context.Context, userID int64) (Profile, error) {
	var p Profile
	if s == nil || s.db == nil || userID <= 0 {
		return p, nil
	}
	if err := s.db.WithContext(ctx).Where("user_id = ?", userID).Take(&p).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Profile{UserID: userID}, nil
		}
		return p, err
	}
	return p, nil
}

// UpdateProfile 更新可编辑资料。
type ProfileInput struct {
	DisplayName *string
	Bio         *string
	Website     *string
	Gender      *string
	Signature   *string
	Location    *string
}

// UpdateProfile 更新用户与扩展资料。
func (s *Service) UpdateProfile(ctx context.Context, userID int64, in ProfileInput) (*User, error) {
	updates := map[string]any{}
	if in.DisplayName != nil {
		d := strings.TrimSpace(*in.DisplayName)
		if d == "" {
			return nil, httpx.BadRequest("invalid_display_name", "昵称不能为空")
		}
		if len([]rune(d)) > 60 {
			return nil, httpx.BadRequest("invalid_display_name", "昵称过长")
		}
		updates["display_name"] = d
	}
	if in.Bio != nil {
		updates["bio"] = strings.TrimSpace(*in.Bio)
	}
	if in.Website != nil {
		updates["website"] = strings.TrimSpace(*in.Website)
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(updates) > 0 {
			if err := tx.Model(&User{}).Where("id = ?", userID).Updates(updates).Error; err != nil {
				return err
			}
		}
		profileUpdates := map[string]any{}
		if in.Gender != nil {
			profileUpdates["gender"] = *in.Gender
		}
		if in.Signature != nil {
			profileUpdates["signature"] = strings.TrimSpace(*in.Signature)
		}
		if in.Location != nil {
			profileUpdates["location"] = strings.TrimSpace(*in.Location)
		}
		if len(profileUpdates) > 0 {
			profileUpdates["user_id"] = userID
			profileUpdates["updated_at"] = time.Now().UTC()
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "user_id"}},
				DoUpdates: clause.AssignmentColumns(keys(profileUpdates)),
			}).Table("user_profiles").Create(profileUpdates).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetByID(ctx, userID)
}

// ChangePassword 校验旧密码后更新。
func (s *Service) ChangePassword(ctx context.Context, userID int64, oldPwd, newPwd string) error {
	u, err := s.GetByID(ctx, userID)
	if err != nil {
		return err
	}
	if !auth.VerifyPassword(oldPwd, u.PasswordHash) {
		return httpx.BadRequest("invalid_password", "原密码不正确")
	}
	if err := ValidatePassword(newPwd); err != nil {
		return err
	}
	hash, err := auth.HashPassword(newPwd, s.hasher)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Model(&User{}).Where("id = ?", userID).Update("password_hash", hash).Error
}

// SetPassword 直接写入新密码，不校验原密码。
//
// 仅供已通过其它方式证明身份的路径使用（找回密码的令牌、管理员重置）。
// 用户主动改密码走 ChangePassword，那条要校验原密码。
func (s *Service) SetPassword(ctx context.Context, userID int64, newPwd string) error {
	if err := ValidatePassword(newPwd); err != nil {
		return err
	}
	hash, err := auth.HashPassword(newPwd, s.hasher)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Model(&User{}).Where("id = ?", userID).Update("password_hash", hash).Error
}

// SetAvatar 设置头像附件 id。
func (s *Service) SetAvatar(ctx context.Context, userID, attachmentID int64) error {
	return s.db.WithContext(ctx).Model(&User{}).Where("id = ?", userID).Update("avatar_attachment", attachmentID).Error
}

// SetCover 设置个人主页封面附件 id；用户还没有扩展资料行时插入一条。
func (s *Service) SetCover(ctx context.Context, userID, attachmentID int64) error {
	row := map[string]any{
		"user_id":          userID,
		"cover_attachment": attachmentID,
		"updated_at":       time.Now().UTC(),
	}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns(keys(row)),
	}).Table("user_profiles").Create(row).Error
}

// List 分页列出用户。status 非空时只返回该状态的账号。
func (s *Service) List(ctx context.Context, keyword, status string, page, pageSize int) ([]User, int64, error) {
	q := s.db.WithContext(ctx).Model(&User{}).Where("deleted_at IS NULL")
	if keyword = strings.TrimSpace(keyword); keyword != "" {
		like := "%" + keyword + "%"
		q = q.Where("username ILIKE ? OR email ILIKE ? OR phone ILIKE ? OR display_name ILIKE ?",
			like, like, like, like)
	}
	if status = strings.TrimSpace(status); status != "" {
		q = q.Where("status = ?", status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var users []User
	err := q.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&users).Error
	return users, total, err
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if k == "user_id" {
			continue
		}
		out = append(out, k)
	}
	return out
}

// ReaderPrefKey 是 user_profiles.prefs 里阅读器偏好所在的键。
//
// 偏好整体放在 prefs 的一个子对象里，而不是给每个字段建列：
// prefs 是 jsonb，阅读器还会继续长出新的开关（字体、翻页方向、朗读语速），
// 每加一个都改表结构不划算。auth 子对象（第三方绑定）已经用过同一手法。
const ReaderPrefKey = "reader"

// NotifyPrefKey 是 user_profiles.prefs 里通知偏好所在的键。
const NotifyPrefKey = "notify"

// GetReaderPrefs 读取阅读器偏好，缺失时返回空 map。
func (s *Service) GetReaderPrefs(ctx context.Context, userID int64) (map[string]any, error) {
	return s.getPrefSection(ctx, userID, ReaderPrefKey)
}

// SaveReaderPrefs 覆盖写入阅读器偏好。
//
// 整体覆盖而不是逐字段合并：前端把完整的设置快照发上来，键的增删由前端
// 自己负责。逐字段合并会让「恢复默认」这种操作无法表达 —— 删掉的键会
// 因为缺失而被保留成旧值。
func (s *Service) SaveReaderPrefs(ctx context.Context, userID int64, prefs map[string]any) error {
	return s.savePrefSection(ctx, userID, ReaderPrefKey, prefs)
}

// GetNotificationPrefs 读取通知偏好，缺失时返回空 map（表示全部按默认投递）。
func (s *Service) GetNotificationPrefs(ctx context.Context, userID int64) (map[string]any, error) {
	return s.getPrefSection(ctx, userID, NotifyPrefKey)
}

// SaveNotificationPrefs 覆盖写入通知偏好。语义与 SaveReaderPrefs 一致。
func (s *Service) SaveNotificationPrefs(ctx context.Context, userID int64, prefs map[string]any) error {
	return s.savePrefSection(ctx, userID, NotifyPrefKey, prefs)
}

// getPrefSection 读取 prefs 下的一个子对象；行不存在或键缺失时返回空 map。
func (s *Service) getPrefSection(ctx context.Context, userID int64, key string) (map[string]any, error) {
	p, err := s.GetProfile(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if p.Prefs == nil {
		return out, nil
	}
	if raw, ok := p.Prefs[key].(map[string]any); ok {
		for k, v := range raw {
			out[k] = v
		}
	}
	return out, nil
}

// savePrefSection 覆盖写入 prefs 下的一个子对象。
//
// prefs 是整列 jsonb 的合并，不是覆盖：同一列里还存着 auth 等其它子对象。
// jsonb_set 只在最外层替换 key，其余键原样保留。
func (s *Service) savePrefSection(ctx context.Context, userID int64, key string, prefs map[string]any) error {
	if userID <= 0 {
		return httpx.Unauthorized("请先登录")
	}
	if prefs == nil {
		prefs = map[string]any{}
	}
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO user_profiles (user_id, prefs, updated_at)
		VALUES (?, jsonb_build_object(?, ?::jsonb), now())
		ON CONFLICT (user_id) DO UPDATE SET
			prefs = jsonb_set(COALESCE(user_profiles.prefs, '{}'::jsonb), ARRAY[?], ?::jsonb, true),
			updated_at = now()`,
		userID, key, mustJSON(prefs), key, mustJSON(prefs)).Error
}

// mustJSON 序列化偏好快照。入参来自 JSON 解码，不会失败；失败时退化成空对象，
// 宁可丢掉一次偏好保存也不该让请求 500。
func mustJSON(v map[string]any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// insertConsents 在既有事务内写入同意记录。
//
// 缺字段直接报错而不是跳过：同意留痕不完整时宁可注册失败。
// 唯一键冲突（同一用户对同一版本重复同意）静默忽略，不因此让注册失败。
func insertConsents(tx *gorm.DB, userID int64, consents []ConsentInput) error {
	if len(consents) == 0 {
		return nil
	}
	now := time.Now().UTC()
	for _, c := range consents {
		if strings.TrimSpace(c.DocKey) == "" || strings.TrimSpace(c.DocVersion) == "" ||
			strings.TrimSpace(c.DocumentHash) == "" {
			return httpx.Internal("同意记录缺少必要字段")
		}
		source := strings.TrimSpace(c.Source)
		if source == "" {
			source = "signup"
		}
		var ip *string
		if v := strings.TrimSpace(c.IP); v != "" {
			ip = &v
		}
		rec := &ConsentRecord{
			UserID: userID, DocKey: c.DocKey, DocVersion: c.DocVersion,
			DocumentHash: c.DocumentHash, Source: source, IP: ip,
			UA: truncateRunes(c.UA, 255), AgreedAt: now,
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(rec).Error; err != nil {
			return err
		}
	}
	return nil
}

// truncateRunes 按字符截断，避免多字节字符被切出非法 UTF-8。
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
