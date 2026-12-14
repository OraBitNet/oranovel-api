// Package installer 实现首次安装向导。
//
// 设计要点：
//   - 是否已安装只看 installs 表是否有记录；
//   - 每一步都是幂等的，重复提交不会创建第二个管理员；
//   - 建库（迁移）与建管理员分开两步，便于出错后重试；
//   - 安装完成后写入 installs，之后中间件会把请求放行到正常站点。
package installer

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/user"
	"git.orabit.net/orabit/oranovel-api/migrations"
)

// Status 描述安装进度。
type Status struct {
	Installed         bool `json:"installed"`
	HasAdmin          bool `json:"has_admin"`
	Migrated          bool `json:"migrated"`
	SiteConfigured    bool `json:"site_configured"`
	PendingMigrations int  `json:"pending_migrations"`
}

// Service 安装器。
type Service struct {
	db  *gorm.DB
	log *slog.Logger
	mu  sync.Mutex
	// onInstalled 在 Finish 成功后回调一次；路由层的安装守卫用它把缓存置为已安装。
	onInstalled func()
}

// New 构造安装器。
func New(db *gorm.DB, log *slog.Logger) *Service {
	return &Service{db: db, log: log}
}

// OnInstalled 注册安装完成回调（只保留最后一个）。
//
// 守卫在每个请求上读取一个原子布尔值；安装向导写库成功后回调把它翻成 true，
// 因此不需要每请求查库，也不需要重启进程。
func (s *Service) OnInstalled(fn func()) {
	s.mu.Lock()
	s.onInstalled = fn
	s.mu.Unlock()
}

// Installed 报告是否已安装。库不可用视为未安装。
func (s *Service) Installed(ctx context.Context) bool {
	if s.db == nil {
		return false
	}
	var n int64
	if err := s.db.WithContext(ctx).Raw("SELECT COUNT(*) FROM installs").Scan(&n).Error; err != nil {
		return false
	}
	return n > 0
}

// Status 返回安装状态明细。
func (s *Service) Status(ctx context.Context) Status {
	st := Status{}
	if s.db == nil {
		return st
	}
	st.Installed = s.Installed(ctx)
	var admins int64
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM users u JOIN user_roles ur ON ur.user_id = u.id
		JOIN roles r ON r.id = ur.role_id WHERE r.key = 'admin'`).Scan(&admins).Error; err == nil {
		st.HasAdmin = admins > 0
	}
	sqlDB, err := s.db.DB()
	if err == nil {
		if version, pending, err := migrations.Status(ctx, sqlDB); err == nil {
			st.Migrated = version > 0
			st.PendingMigrations = pending
		}
	}
	if st.Migrated {
		var name string
		if err := s.db.WithContext(ctx).Raw(`
			SELECT COALESCE(value->'common'->>'site_name','') FROM settings WHERE domain = 'global'`).
			Scan(&name).Error; err == nil {
			st.SiteConfigured = strings.TrimSpace(name) != ""
		}
	}
	return st
}

// Migrate 执行数据库迁移（幂等）。
func (s *Service) Migrate(ctx context.Context) error {
	if s.db == nil {
		return errors.New("数据库未连接")
	}
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	n, err := migrations.Up(ctx, sqlDB, s.log)
	if err != nil {
		return err
	}
	s.log.Info("安装器执行迁移", "applied", n)
	return nil
}

// SiteInput 站点信息。
type SiteInput struct {
	SiteName string
	SiteURL  string
	Timezone string
}

// ValidationError 是带字段名的输入校验错误。
//
// 安装接口是 JSON 的，前端要能把错误落到具体输入框；同时 Error() 返回
// 原文提示，旧的整页渲染路径也能直接展示。
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

// SiteSettings 读回已保存的站点信息（settings 域 global 节 common）。
// 读取失败时返回零值，调用方自行回落到配置。
func (s *Service) SiteSettings(ctx context.Context) SiteInput {
	in := SiteInput{}
	if s.db == nil {
		return in
	}
	var row struct {
		SiteName string `gorm:"column:site_name"`
		SiteURL  string `gorm:"column:site_url"`
		Timezone string `gorm:"column:timezone"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COALESCE(value->'common'->>'site_name','')     AS site_name,
		       COALESCE(value->'common'->>'site_url','')      AS site_url,
		       COALESCE(value->'common'->>'site_timezone','') AS timezone
		FROM settings WHERE domain = 'global'`).Scan(&row).Error; err != nil {
		return in
	}
	in.SiteName = row.SiteName
	in.SiteURL = row.SiteURL
	in.Timezone = row.Timezone
	return in
}

// SaveSite 把站点信息写入设置表。
func (s *Service) SaveSite(ctx context.Context, in SiteInput) error {
	if s.db == nil {
		return errors.New("数据库未连接")
	}
	if strings.TrimSpace(in.SiteName) == "" {
		return &ValidationError{Field: "site_name", Message: "站点名称不能为空"}
	}
	url := strings.TrimRight(strings.TrimSpace(in.SiteURL), "/")
	if url != "" && !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return &ValidationError{Field: "site_url", Message: "站点地址必须以 http:// 或 https:// 开头"}
	}
	if in.Timezone != "" {
		if _, err := time.LoadLocation(in.Timezone); err != nil {
			return &ValidationError{Field: "timezone", Message: "时区无效: " + in.Timezone}
		}
	}
	values := map[string]any{
		"site_name":     strings.TrimSpace(in.SiteName),
		"site_url":      url,
		"site_timezone": in.Timezone,
	}
	payload := map[string]any{"common": values}
	b, err := jsonMarshal(payload)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO settings (domain, value, updated_by, updated_at)
		VALUES ('global', ?, 0, now())
		ON CONFLICT (domain) DO UPDATE
		SET value = settings.value || EXCLUDED.value, updated_at = now()`, b).Error
}

// AdminInput 管理员账号。
type AdminInput struct {
	Username string
	Email    string
	Password string
	IP       string
}

// CreateAdmin 创建首个管理员。已有管理员时直接成功（幂等）。
func (s *Service) CreateAdmin(ctx context.Context, in AdminInput) (*user.User, error) {
	if s.db == nil {
		return nil, errors.New("数据库未连接")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var admins int64
	if err := s.db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM users u JOIN user_roles ur ON ur.user_id = u.id
		JOIN roles r ON r.id = ur.role_id WHERE r.key = 'admin'`).Scan(&admins).Error; err != nil {
		return nil, err
	}
	if admins > 0 {
		return nil, errAdminExists
	}
	svc := user.NewService(s.db, nil)
	u, err := svc.Create(ctx, user.CreateInput{
		Username: in.Username, Email: in.Email, Password: in.Password,
		RoleKey: "admin", Verified: true, RegisterIP: in.IP,
	})
	if err != nil {
		return nil, err
	}
	s.log.Info("已创建管理员", "user_id", u.ID, "username", u.Username)
	return u, nil
}

var errAdminExists = errors.New("管理员已存在")

// ErrAdminExists 暴露给 handler 判断。
func ErrAdminExists() error { return errAdminExists }

// Finish 写入安装记录。重复调用无副作用。
func (s *Service) Finish(ctx context.Context, siteURL, version string) error {
	if s.db == nil {
		return errors.New("数据库未连接")
	}
	var n int64
	if err := s.db.WithContext(ctx).Raw("SELECT COUNT(*) FROM installs").Scan(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		s.fireInstalled()
		return nil
	}
	if err := s.db.WithContext(ctx).Exec(`
		INSERT INTO installs (domain, version, installed_at)
		VALUES (?, ?, now())`, siteURL, version).Error; err != nil {
		return err
	}
	s.fireInstalled()
	return nil
}

func (s *Service) fireInstalled() {
	s.mu.Lock()
	fn := s.onInstalled
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// CurrentVersion 返回已安装版本。
func (s *Service) CurrentVersion(ctx context.Context) string {
	if s.db == nil {
		return ""
	}
	var v string
	if err := s.db.WithContext(ctx).Raw("SELECT version FROM installs ORDER BY id DESC LIMIT 1").Scan(&v).Error; err != nil {
		return ""
	}
	return v
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }
