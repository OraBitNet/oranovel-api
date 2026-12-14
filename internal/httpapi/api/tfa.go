package api

import (
	"encoding/base64"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	qrcode "github.com/skip2/go-qrcode"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// 两步验证（TOTP）的设置接口。
//
// 四步对应设置页的四个请求：setup 生成待验证密钥与备用码，verify 确认
// 验证器里的码正确，enable 正式开启，delete 关闭。密钥只在 setup 的响应里
// 出现，之后既不回读也不再展示。

// MyTFA 返回当前账号的两步验证状态。
//
// GET /api/v1/user/me/tfa
func (d *Deps) MyTFA(c *gin.Context) {
	state, err := d.Users.GetTFA(c.Request.Context(), middleware.SessionUserID(c))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"enabled": state.Enabled, "added_at": state.AddedAt,
		"backup_codes_left": state.BackupCodesLeft}, "")
}

// SetupMyTFA 生成新的 TOTP 密钥、二维码与备用码。
//
// POST /api/v1/user/me/tfa/setup
//
// 每次都重新生成：刷新页面拿到的是新密钥，旧的未验证草稿直接作废。
// 已开启时必须先关闭，否则会把正在使用的验证器悄悄换成一把新的。
func (d *Deps) SetupMyTFA(c *gin.Context) {
	ctx := c.Request.Context()
	uid := middleware.SessionUserID(c)
	u, err := d.Users.GetByID(ctx, uid)
	if err != nil {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	secret, err := auth.NewTOTPSecret()
	if err != nil {
		httpx.Fail(c, httpx.Internal("生成密钥失败"))
		return
	}
	codes, hashes, err := auth.NewBackupCodes(8)
	if err != nil {
		httpx.Fail(c, httpx.Internal("生成备用码失败"))
		return
	}
	if err := d.Users.StartTFASetup(ctx, uid, secret, hashes); err != nil {
		httpx.Fail(c, err)
		return
	}

	issuer := "OraBit"
	if d.Config != nil && strings.TrimSpace(d.Config.SiteName) != "" {
		issuer = strings.TrimSpace(d.Config.SiteName)
	}
	account := u.Email
	if account == "" {
		account = u.Username
	}
	uri := auth.TOTPURI(issuer, account, secret)
	png, err := qrcode.Encode(uri, qrcode.Medium, 320)
	if err != nil {
		httpx.Fail(c, httpx.Internal("生成二维码失败"))
		return
	}

	httpx.OK(c, gin.H{
		"secret":       secret,
		"otpauth_url":  uri,
		"qr_data_url":  "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
		"backup_codes": codes,
		"issuer":       issuer,
		"account":      account,
	}, "")
}

// VerifyMyTFA 校验待验证密钥上的六位动态码。
//
// POST /api/v1/user/me/tfa/verify  {code}
//
// 用 200 + valid 而不是 400：这是「输入对不对」的常规分支，前端要把
// false 渲染成输入框下方的错误，而不是一条请求失败。
func (d *Deps) VerifyMyTFA(c *gin.Context) {
	var body struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	valid, err := d.Users.VerifyTFASetup(
		c.Request.Context(), middleware.SessionUserID(c), body.Code, time.Now())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"valid": valid}, "")
}

// EnableMyTFA 正式开启两步验证。
//
// POST /api/v1/user/me/tfa/enable
//
// 不带动态码：开启的前置条件是最近一次 verify 成功（十分钟内），
// 这样「验证过但没点开启」的草稿不会在很久以后被误启用。
func (d *Deps) EnableMyTFA(c *gin.Context) {
	ctx := c.Request.Context()
	uid := middleware.SessionUserID(c)
	if err := d.Users.EnableTFA(ctx, uid); err != nil {
		httpx.Fail(c, err)
		return
	}
	state, _ := d.Users.GetTFA(ctx, uid)
	httpx.OK(c, gin.H{"enabled": state.Enabled, "added_at": state.AddedAt,
		"backup_codes_left": state.BackupCodesLeft}, "两步验证已开启")
}

// DisableMyTFA 关闭两步验证。
//
// DELETE /api/v1/user/me/tfa  {code}
//
// 必须带一个当前有效的动态码或备用码：只要拿到会话就能关掉的话，
// 这一步验证就形同虚设。
func (d *Deps) DisableMyTFA(c *gin.Context) {
	ctx := c.Request.Context()
	uid := middleware.SessionUserID(c)
	var body struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	ok, err := d.Users.CheckTFACode(ctx, uid, body.Code)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if !ok {
		httpx.Fail(c, httpx.BadRequest("tfa_code_invalid", "验证码不正确"))
		return
	}
	if err := d.Users.DisableTFA(ctx, uid); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"enabled": false}, "两步验证已关闭")
}
