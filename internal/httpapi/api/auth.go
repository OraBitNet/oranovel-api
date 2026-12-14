package api

import (
	"crypto/rand"
	"encoding/hex"

	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// refreshRow 对应 api_tokens 表。
type refreshRow struct {
	ID        int64      `gorm:"column:id;primaryKey"`
	UserID    int64      `gorm:"column:user_id"`
	Kind      string     `gorm:"column:kind"`
	TokenHash string     `gorm:"column:token_hash"`
	Family    string     `gorm:"column:family"`
	ExpiresAt time.Time  `gorm:"column:expires_at"`
	RevokedAt *time.Time `gorm:"column:revoked_at"`
	UA        string     `gorm:"column:ua"`
	IP        string     `gorm:"column:ip"`
	CreatedAt time.Time  `gorm:"column:created_at"`
}

func (refreshRow) TableName() string { return "api_tokens" }

const refreshCookie = "oranovel_admin_refresh"

// loginRequest 后台登录入参。
type loginRequest struct {
	Login    string `json:"login" binding:"required"`
	Password string `json:"password" binding:"required"`
}

// Login 验证账号并签发 access token；刷新令牌放 HttpOnly Cookie。
func (d *Deps) Login(c *gin.Context) {
	var req loginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "请输入用户名与密码"))
		return
	}
	u, err := d.Users.Authenticate(c.Request.Context(), req.Login, req.Password)
	if err != nil {
		// 登录失败是安全事件：记录账号（不记密码）与来源 IP，便于排查撞库。
		d.auditEvent(c, AuditEvent{
			Category: AuditCategorySecurity,
			Severity: SeverityWarn,
			Action:   "auth.login.failed",
			Result:   AuditResultFailure,
			Payload:  map[string]any{"login": truncateString(req.Login, 120)},
		})
		httpx.Fail(c, err)
		return
	}
	d.issueTokens(c, u.ID, u.Username)
}

// Refresh 用刷新 Cookie 换取新 access token，并轮换刷新令牌。
func (d *Deps) Refresh(c *gin.Context) {
	raw, err := c.Cookie(refreshCookie)
	if err != nil || raw == "" {
		httpx.Fail(c, httpx.Unauthorized("请重新登录"))
		return
	}
	ctx := c.Request.Context()
	var row refreshRow
	if err := d.DB.WithContext(ctx).Where("token_hash = ? AND kind = ?", auth.HashToken(raw), "refresh").Take(&row).Error; err != nil {
		httpx.Fail(c, httpx.Unauthorized("请重新登录"))
		return
	}
	if row.RevokedAt != nil || time.Now().After(row.ExpiresAt) {
		httpx.Fail(c, httpx.Unauthorized("登录已过期，请重新登录"))
		return
	}
	// 轮换：旧令牌立即失效；若同一 family 的旧令牌被再次使用，说明可能被盗用。
	now := time.Now().UTC()
	_ = d.DB.WithContext(ctx).Model(&refreshRow{}).Where("id = ?", row.ID).Update("revoked_at", now).Error

	u, err := d.Users.GetByID(ctx, row.UserID)
	if err != nil {
		httpx.Fail(c, httpx.Unauthorized("请重新登录"))
		return
	}
	d.issueTokensInFamily(c, u.ID, u.Username, row.Family)
}

// issueTokens 新建一个刷新令牌 family。
func (d *Deps) issueTokens(c *gin.Context, userID int64, username string) {
	d.issueTokensInFamily(c, userID, username, newFamily())
}

func (d *Deps) issueTokensInFamily(c *gin.Context, userID int64, username, family string) {
	ctx := c.Request.Context()
	roles, perms, err := d.Users.RolesAndPermissions(ctx, userID)
	if err != nil {
		httpx.Fail(c, httpx.Internal("读取权限失败"))
		return
	}
	access, exp, err := d.Tokens.IssueAccess(auth.Claims{UserID: userID, Username: username, Roles: roles, Permissions: perms})
	if err != nil {
		httpx.Fail(c, httpx.Internal("签发令牌失败"))
		return
	}
	raw, hash := auth.NewRefreshToken()
	row := refreshRow{
		UserID:    userID,
		Kind:      "refresh",
		TokenHash: hash,
		Family:    family,
		ExpiresAt: time.Now().UTC().Add(auth.RefreshTTL),
		UA:        truncate(c.Request.UserAgent(), 255),
		IP:        c.ClientIP(),
		CreatedAt: time.Now().UTC(),
	}
	if err := d.DB.WithContext(ctx).Table("api_tokens").Create(&row).Error; err != nil {
		httpx.Fail(c, httpx.Internal("保存会话失败"))
		return
	}
	d.Config.SetCookie(c, refreshCookie, raw, int(auth.RefreshTTL.Seconds()), "/api/v1/admin", true)
	httpx.OK(c, gin.H{
		"access_token": access,
		"token_type":   "Bearer",
		"expires_in":   int(time.Until(exp).Seconds()),
		"roles":        roles,
		"permissions":  perms,
	}, "")
}

// Logout 吊销当前 refresh family。
func (d *Deps) Logout(c *gin.Context) {
	if raw, err := c.Cookie(refreshCookie); err == nil && raw != "" {
		_ = d.DB.WithContext(c.Request.Context()).Model(&refreshRow{}).
			Where("token_hash = ?", auth.HashToken(raw)).Update("revoked_at", time.Now().UTC()).Error
	}
	d.Config.SetCookie(c, refreshCookie, "", -1, "/api/v1/admin", true)
	httpx.OK(c, gin.H{"logged_out": true}, "")
}

// Me 返回当前登录用户。
func (d *Deps) Me(c *gin.Context) {
	uid := middleware.UserID(c)
	u, err := d.Users.GetByID(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, httpx.Unauthorized("请重新登录"))
		return
	}
	roles, perms, _ := d.Users.RolesAndPermissions(c.Request.Context(), uid)
	httpx.OK(c, gin.H{"user": u, "roles": roles, "permissions": perms}, "")
}

// ChangePassword 修改当前用户密码。
func (d *Deps) ChangePassword(c *gin.Context) {
	var req struct {
		Old string `json:"old_password"`
		New string `json:"new_password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Users.ChangePassword(c.Request.Context(), middleware.UserID(c), req.Old, req.New); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, nil, "密码已更新")
}

func newFamily() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
