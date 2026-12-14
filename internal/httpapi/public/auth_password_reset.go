package public

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/mailer"
	"git.orabit.net/orabit/oranovel-api/internal/user"
)

// 找回密码的节奏参数。
//
// 1 小时有效期比验证码长得多：用户点开邮件、读说明、切到别的设备再回来，
// 十来分钟很容易不够。令牌是一次性的，长了不会放大风险。
const (
	resetTTL      = time.Hour
	resetCooldown = 60 * time.Second
)

// registerPasswordReset 挂载找回密码的三条接口。
//
// 流程：请求 →（邮件里的链接）→ 前端带着 token 打开重置页 → 提交新密码。
// 令牌一次性，校验通过即作废；重置成功同时吊销该用户的全部会话——
// 密码被重置通常意味着「账号可能已经被别人登录」，旧会话必须一起下线。
func registerPasswordReset(g *gin.RouterGroup, d api.Deps) {
	// 单开一个桶：与验证码共用会让「看了看登录页、试了两次重置」的正常用户
	// 把发码的额度一起耗光。两条路径的攻击面也不同——重置多了令牌校验的
	// 环节，限得可以松一些。
	quiet := middleware.RateLimit(d.Redis, "password_reset", 30, time.Hour)
	g.POST("/auth/password/forgot", quiet, func(c *gin.Context) { forgotPassword(c, d) })
	g.GET("/auth/password/reset", quiet, func(c *gin.Context) { checkResetToken(c, d) })
	g.POST("/auth/password/reset", quiet, func(c *gin.Context) { resetPassword(c, d) })
}

// forgotPassword 发送找回密码邮件。
//
// 与发码一样，无论邮箱是否存在都返回 200：这个接口如果能区分「有没有这个
// 账号」，就成了账号探测器。
func forgotPassword(c *gin.Context, d api.Deps) {
	var in struct {
		Email string `json:"email"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if err := user.ValidateEmail(email); err != nil {
		httpx.Fail(c, err)
		return
	}
	ctx := c.Request.Context()

	u, err := d.Users.GetByLogin(ctx, email)
	if err != nil || u == nil || u.Status != "active" {
		// 不存在或已禁用：走一遍同样的路径，但什么都不发。
		httpx.OK(c, gin.H{"sent": true}, "")
		return
	}
	// 冷却：同一账号 60 秒内只发一封。
	if recent, err := lastActionToken(ctx, d, u.ID, auth.PurposePasswordReset); err == nil && recent != nil {
		if wait := int(resetCooldown.Seconds() - time.Since(recent.CreatedAt).Seconds()); wait > 0 {
			httpx.Fail(c, httpx.New(http.StatusTooManyRequests, "code_cooldown",
				fmt.Sprintf("请 %d 秒后再试", wait), map[string]any{"retry_after": wait}))
			return
		}
	}

	raw, hash := auth.NewActionToken()
	expires := time.Now().UTC().Add(resetTTL)
	_ = d.DB.WithContext(ctx).Exec(
		`DELETE FROM auth_action_tokens WHERE expires_at < now()`).Error
	if err := d.DB.WithContext(ctx).Exec(`
		INSERT INTO auth_action_tokens (purpose, user_id, email, token_hash, expires_at, ip)
		VALUES (?, ?, ?, ?, ?, ?)`,
		auth.PurposePasswordReset, u.ID, email, hash, expires, truncate(c.ClientIP(), 64)).Error; err != nil {
		httpx.Fail(c, httpx.Internal("保存令牌失败"))
		return
	}

	link := resetLink(c, d, raw)
	// 开发环境把链接写进日志：没有 SMTP 时也能走完流程，且不必从邮件正文里
	// 反解 quoted-printable。生产环境绝不写日志——重置链接等同于临时密码。
	if d.Config != nil && d.Config.IsDev() {
		d.Log.Info("开发模式：密码重置链接", "email", email, "link", link)
	}
	deliverMail(c, d, email, "重置登录密码", fmt.Sprintf(
		"我们收到了重置 %s 登录密码的请求。\n\n请在 1 小时内打开下面的链接设置新密码：\n%s\n\n若不是你本人操作，请忽略这封邮件，密码不会改变。",
		siteName(d), link), link)
	httpx.OK(c, gin.H{"sent": true}, "")
}

// checkResetToken 在校验阶段先探一次令牌是否有效，让重置页能直接显示
// 「链接已过期」而不是等用户填完再报错。
func checkResetToken(c *gin.Context, d api.Deps) {
	row, err := actionTokenByRaw(c.Request.Context(), d, c.Query("token"), auth.PurposePasswordReset)
	if err != nil || row == nil || row.ConsumedAt != nil || time.Now().UTC().After(row.ExpiresAt) {
		httpx.Fail(c, httpx.BadRequest("invalid_token", "链接已失效，请重新申请"))
		return
	}
	httpx.OK(c, gin.H{"valid": true, "email": row.Email}, "")
}

// resetPassword 用令牌设置新密码。
func resetPassword(c *gin.Context, d api.Deps) {
	var in struct {
		Token       string `json:"token"`
		NewPassword string `json:"password"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	ctx := c.Request.Context()
	st := loadAuthSettings(d, c)
	if err := user.ValidatePasswordRange(in.NewPassword, st.PasswordMin, st.PasswordMax); err != nil {
		httpx.Fail(c, err)
		return
	}
	row, err := actionTokenByRaw(ctx, d, in.Token, auth.PurposePasswordReset)
	if err != nil || row == nil || row.ConsumedAt != nil || time.Now().UTC().After(row.ExpiresAt) {
		httpx.Fail(c, httpx.BadRequest("invalid_token", "链接已失效，请重新申请"))
		return
	}
	// 条件更新：并发提交同一个令牌时只有第一个能改密码。
	res := d.DB.WithContext(ctx).Exec(
		`UPDATE auth_action_tokens SET consumed_at = now() WHERE id = ? AND consumed_at IS NULL`, row.ID)
	if res.Error != nil || res.RowsAffected == 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_token", "链接已失效，请重新申请"))
		return
	}
	if err := d.Users.SetPassword(ctx, row.UserID, in.NewPassword); err != nil {
		httpx.Fail(c, err)
		return
	}
	// 旧会话全部下线：重置密码后还留着别人已经登录的会话，等于没重置。
	_ = d.DB.WithContext(ctx).Exec(`DELETE FROM sessions WHERE user_id = ?`, row.UserID).Error
	httpx.OK(c, gin.H{"reset": true}, "密码已重置，请用新密码登录")
}

/* ------------------------------------------------------------------ 共用 */

// actionToken 是一条动作令牌记录。
type actionToken struct {
	ID         int64
	UserID     int64
	Email      string
	ExpiresAt  time.Time
	ConsumedAt *time.Time
	CreatedAt  time.Time
}

func lastActionToken(ctx context.Context, d api.Deps, userID int64, purpose string) (*actionToken, error) {
	var rows []actionToken
	err := d.DB.WithContext(ctx).Raw(`
		SELECT id, user_id, email, expires_at, consumed_at, created_at
		FROM auth_action_tokens
		WHERE user_id = ? AND purpose = ? AND consumed_at IS NULL
		ORDER BY created_at DESC LIMIT 1`, userID, purpose).Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// actionTokenByRaw 按明文令牌查记录。空令牌直接返回 nil，避免全表扫。
func actionTokenByRaw(ctx context.Context, d api.Deps, raw, purpose string) (*actionToken, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var rows []actionToken
	err := d.DB.WithContext(ctx).Raw(`
		SELECT id, user_id, email, expires_at, consumed_at, created_at
		FROM auth_action_tokens WHERE token_hash = ? AND purpose = ?`,
		auth.HashToken(raw), purpose).Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// resetLink 拼出前端重置页地址。
//
// 用 FrontendURL（站点地址）而不是 API 地址：链接是给用户点的，
// 要落到能渲染表单的那一侧。
func resetLink(c *gin.Context, d api.Deps, raw string) string {
	base := ""
	if d.Config != nil {
		base = firstNonEmpty(d.Config.FrontendURL, d.Config.SiteURL)
	}
	if base == "" {
		base = "http://" + c.Request.Host
	}
	return strings.TrimRight(base, "/") + "/reset-password?token=" + raw
}

func siteName(d api.Deps) string {
	if d.Config != nil && d.Config.SiteName != "" {
		return d.Config.SiteName
	}
	return "本站"
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// deliverMail 统一发信并处理「未配置 SMTP」的开发态。
func deliverMail(c *gin.Context, d api.Deps, email, subject, body, link string) {
	ctx := c.Request.Context()
	if !mailReady(d, c) {
		if d.Config != nil && d.Config.IsDev() {
			d.Log.Info("开发模式：未配置 SMTP，邮件只写日志", "email", email, "subject", subject, "link", link)
		}
		return
	}
	if err := d.Mail.Send(ctx, mailer.Message{
		To:      []string{email},
		Subject: fmt.Sprintf("【%s】%s", siteName(d), subject),
		Body:    body,
	}); err != nil {
		d.Log.Warn("邮件发送失败", "email", email, "subject", subject, "err", err)
	}
}
