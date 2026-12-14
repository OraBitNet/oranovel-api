// Package notify 统一站内信写入与 @提及解析。
//
// V1/V2 中通知是各处直接 INSERT INTO notifications 的裸 SQL（见 knowledge/service.go）。
// V3 起集中到本包：一是避免 SQL 漂移，二是让 @提及解析、去重、订阅者提醒共用同一实现。
//
// 本包不依赖具体业务模块，只认识 notifications 表与 users 表的用户名。
package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"

	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/mailer"
)

// 通知类型常量。类型是自由字符串，这里集中约定，便于前台按类型渲染图标。
const (
	TypeSystem       = "system"
	TypeForumReply   = "forum_reply"
	TypeForumMention = "forum_mention"
	TypeModeration   = "forum_moderation"
	TypeLevelUp      = "level_up"
	// V5 作者签约：合同审核、签署、到期都是账号状态类提醒，不在可静音列表里。
	TypeContract = "contract"
	// V4 服务交易。
	TypeServiceOrder      = "service_order"
	TypeServiceDispute    = "service_dispute"
	TypeServiceSettlement = "service_settlement"
)

// MuteableTypes 是读者可以在设置里关掉的站内信类型。
//
// 交易与内容处置类通知不在其中：订单结算、违规处理是账号状态的必要信息，
// 关掉它们不会让事情不发生，只会让用户错过。列表之外的类型一律按投递处理。
var MuteableTypes = []string{TypeSystem, TypeForumReply, TypeForumMention, TypeLevelUp}

// userPrefs 是单个用户的投递偏好。
//
// 缺失或读取失败时全部按默认（投递）处理：偏好是体验优化，
// 不能因为一次查询失败让通知静默丢失。
type userPrefs struct {
	muted map[string]bool
	email bool
}

func (p userPrefs) allows(typ string) bool { return !p.muted[typ] }

// loadUserPrefs 读取 user_profiles.prefs.notify。
//
// 只认 MuteableTypes 里的键：白名单之外的脏数据（旧版本、手工改库）
// 不参与判定，避免一条错误的 false 把系统通知永久关死。
func (s *Service) loadUserPrefs(ctx context.Context, userID int64) userPrefs {
	out := userPrefs{email: true}
	if s == nil || s.db == nil || userID <= 0 {
		return out
	}
	var raw sql.NullString
	if err := s.db.WithContext(ctx).Raw(
		`SELECT prefs->'notify' FROM user_profiles WHERE user_id = ?`, userID).Scan(&raw).Error; err != nil || !raw.Valid {
		return out
	}
	var body struct {
		Types map[string]bool `json:"types"`
		Email *bool           `json:"email"`
	}
	if err := json.Unmarshal([]byte(raw.String), &body); err != nil {
		return out
	}
	for _, typ := range MuteableTypes {
		if off, ok := body.Types[typ]; ok && !off {
			if out.muted == nil {
				out.muted = map[string]bool{}
			}
			out.muted[typ] = true
		}
	}
	if body.Email != nil {
		out.email = *body.Email
	}
	return out
}

// SendInput 一条站内信。
type SendInput struct {
	UserID    int64
	Type      string
	Title     string
	Body      string
	TargetURL string
}

// Mailer 是发信能力的最小接口（*mailer.Service 满足）。
type Mailer interface {
	Configured(ctx context.Context) bool
	Send(ctx context.Context, msg mailer.Message) error
}

// Settings 控制通知的投递方式（由装配层从 settings 读取后注入）。
type Settings struct {
	InboxEnabled bool
	EmailEnabled bool
}

// Service 站内信服务。
type Service struct {
	db         *gorm.DB
	mail       Mailer
	settingsFn func(ctx context.Context) Settings
	// siteName/siteURL 用于邮件标题与链接（装配层注入，避免读配置包形成环）。
	siteName string
	siteURL  string
}

// Options 构造参数。
type Options struct {
	DB         *gorm.DB
	Mail       Mailer
	SettingsFn func(ctx context.Context) Settings
	SiteName   string
	SiteURL    string
}

// NewService 构造站内信服务。
func NewService(db *gorm.DB) *Service { return &Service{db: db} }

// New 构造带邮件能力的站内信服务。
func New(o Options) *Service {
	s := &Service{db: o.DB, mail: o.Mail, settingsFn: o.SettingsFn, siteName: o.SiteName, siteURL: strings.TrimRight(o.SiteURL, "/")}
	if s.settingsFn == nil {
		s.settingsFn = func(context.Context) Settings { return Settings{InboxEnabled: true} }
	}
	return s
}

// Send 写入一条站内信，并按设置同步发送邮件。user_id <= 0 时静默忽略。
//
// 邮件发送失败不影响站内信写入，也不向调用方返回错误（业务写入必须成功）。
func (s *Service) Send(ctx context.Context, in SendInput) error {
	if s == nil || s.db == nil || in.UserID <= 0 {
		return nil
	}
	typ := in.Type
	if typ == "" {
		typ = TypeSystem
	}
	prefs := s.loadUserPrefs(ctx, in.UserID)
	if !prefs.allows(typ) {
		return nil
	}
	st := s.currentSettings(ctx)
	if st.InboxEnabled {
		if err := s.db.WithContext(ctx).Exec(`
			INSERT INTO notifications (user_id, type, title, body, target_url, created_at)
			VALUES (?, ?, ?, ?, ?, now())`,
			in.UserID, truncate(typ, 64), truncate(in.Title, 191), in.Body, in.TargetURL).Error; err != nil {
			return err
		}
	}
	if prefs.email {
		s.sendEmail(ctx, in, st)
	}
	return nil
}

// currentSettings 读取通知设置；未注入时默认只写站内信。
func (s *Service) currentSettings(ctx context.Context) Settings {
	if s.settingsFn == nil {
		return Settings{InboxEnabled: true}
	}
	return s.settingsFn(ctx)
}

// sendEmail 按设置把通知发到用户邮箱；失败只记日志。
func (s *Service) sendEmail(ctx context.Context, in SendInput, st Settings) {
	if s.mail == nil || s.db == nil || !st.EmailEnabled || !s.mail.Configured(ctx) {
		return
	}
	var email string
	if err := s.db.WithContext(ctx).Raw(
		"SELECT email FROM users WHERE id = ? AND deleted_at IS NULL", in.UserID).Scan(&email).Error; err != nil || email == "" {
		return
	}
	body := in.Body
	if in.TargetURL != "" {
		link := in.TargetURL
		if strings.HasPrefix(link, "/") && s.siteURL != "" {
			link = s.siteURL + link
		}
		body += "\n\n" + link
	}
	subject := in.Title
	if s.siteName != "" {
		subject = "【" + s.siteName + "】" + in.Title
	}
	_ = s.mail.Send(ctx, mailer.Message{
		To: []string{email}, Subject: subject, Body: body + "\n\n—— 此邮件由系统自动发送，请勿直接回复。",
	})
}

// SendMany 批量写入同一内容（用于主题订阅者提醒）。
//
// 单条失败不影响其余写入；返回成功条数。调用方应先自行去重 user_id。
func (s *Service) SendMany(ctx context.Context, userIDs []int64, in SendInput) int {
	if s == nil || s.db == nil || len(userIDs) == 0 {
		return 0
	}
	ok := 0
	for _, uid := range userIDs {
		if uid <= 0 || uid == in.UserID {
			continue
		}
		row := in
		row.UserID = uid
		if err := s.Send(ctx, row); err == nil {
			ok++
		}
	}
	return ok
}

// mentionPattern 匹配 @用户名。
//
// 用户名规则与 user.ValidateUsername 一致：ASCII 字母数字、下划线、连字符，3–60 位。
// 前面不能紧贴另一个用户名字符，避免把邮箱 user@example.com 里的 @ 识别为提及。
var mentionPattern = regexp.MustCompile(`(^|[^\w-])@([A-Za-z0-9_-]{3,60})`)

// ParseMentions 从文本中提取 @用户名（保持出现顺序、去重、小写归一）。
func ParseMentions(text string) []string {
	if text == "" {
		return nil
	}
	matches := mentionPattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		name := strings.ToLower(strings.TrimSpace(m[2]))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ResolveMentions 把用户名解析为用户 id。返回「小写用户名 → id」，忽略不存在的用户。
//
// 用户名在库中可能保留大小写，因此用 lower(username) 比较。
func (s *Service) ResolveMentions(ctx context.Context, names []string) map[string]int64 {
	out := map[string]int64{}
	if s == nil || s.db == nil || len(names) == 0 {
		return out
	}
	lowered := make([]string, 0, len(names))
	for _, n := range names {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			lowered = append(lowered, n)
		}
	}
	if len(lowered) == 0 {
		return out
	}
	var rows []struct {
		ID       int64
		Username string
	}
	if err := s.db.WithContext(ctx).Raw(
		"SELECT id, username FROM users WHERE lower(username) IN (?) AND deleted_at IS NULL",
		lowered).Scan(&rows).Error; err != nil {
		return out
	}
	for _, r := range rows {
		out[strings.ToLower(r.Username)] = r.ID
	}
	return out
}

// NotifyMentions 解析并通知被提及的用户。exclude 用于排除作者本人等。
//
// 返回实际通知的用户数。
func (s *Service) NotifyMentions(ctx context.Context, text string, exclude map[int64]bool, in SendInput) int {
	names := ParseMentions(text)
	if len(names) == 0 {
		return 0
	}
	resolved := s.ResolveMentions(ctx, names)
	sent := 0
	for _, uid := range resolved {
		if uid <= 0 || exclude[uid] {
			continue
		}
		row := in
		row.UserID = uid
		if row.Type == "" {
			row.Type = TypeForumMention
		}
		if err := s.Send(ctx, row); err == nil {
			sent++
		}
	}
	return sent
}

// SendTestEmail 向指定地址发送一封测试邮件，用于后台验证 SMTP 配置。
func (s *Service) SendTestEmail(ctx context.Context, to string) error {
	if s == nil || s.mail == nil {
		return errors.New("notify: 邮件服务未初始化")
	}
	if !s.mail.Configured(ctx) {
		return errors.New("SMTP 未启用或配置不完整（需填写主机、发信地址并启用）")
	}
	subject := "SMTP 测试邮件"
	if s.siteName != "" {
		subject = "【" + s.siteName + "】SMTP 测试邮件"
	}
	return s.mail.Send(ctx, mailer.Message{
		To: []string{to}, Subject: subject,
		Body: "这是一封测试邮件，收到即表示 SMTP 配置正确。",
	})
}

// Configured 报告邮件能力是否可用（后台展示用）。
func (s *Service) MailConfigured(ctx context.Context) bool {
	return s != nil && s.mail != nil && s.mail.Configured(ctx)
}

// UnreadCount 返回未读站内信数量（前台头部徽标）。
func (s *Service) UnreadCount(ctx context.Context, userID int64) int {
	if s == nil || s.db == nil || userID <= 0 {
		return 0
	}
	var n int
	_ = s.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM notifications WHERE user_id = ? AND is_read = false", userID).Scan(&n).Error
	return n
}

func truncate(v string, max int) string {
	if max <= 0 {
		return v
	}
	r := []rune(v)
	if len(r) <= max {
		return v
	}
	return string(r[:max])
}
