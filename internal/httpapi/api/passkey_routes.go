package api

import (
	"encoding/json"
	"io"
	"strings"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
)

// RegisterPasskey 挂载通行密钥（WebAuthn）的读取与设备管理。
//
// 登录两步不在这里：它们要签发会话 Cookie，而归属于 public 包
// （httpapi/public 的 auth_oauth.go）。这里只放「需要已登录」的部分。
func (d *Deps) RegisterPasskey(g *gin.RouterGroup) {
	guard := func(handler gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) {
			if d.Passkey == nil {
				httpx.Fail(c, httpx.Forbidden("passkey_disabled", "站点未启用通行密钥"))
				return
			}
			handler(c)
		}
	}
	g.POST("/passkey/register", middleware.RequireSession(), guard(d.PasskeyRegisterBegin))
	g.POST("/passkey/register/finish", middleware.RequireSession(), guard(d.PasskeyRegisterFinish))
	g.GET("/passkey", middleware.RequireSession(), guard(d.PasskeyList))
	g.DELETE("/passkey/:id", middleware.RequireSession(), guard(d.PasskeyDelete))
}

// PasskeyRegisterBegin 生成绑定挑战。
//
// POST /api/v1/user/me/passkey/register  {label}
func (d *Deps) PasskeyRegisterBegin(c *gin.Context) {
	var in struct {
		Label string `json:"label"`
	}
	_ = c.ShouldBindJSON(&in)
	challengeID, options, err := d.Passkey.BeginRegister(c.Request,
		middleware.SessionUserID(c), strings.TrimSpace(in.Label))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"challenge_id": challengeID, "options": options}, "")
}

// PasskeyRegisterFinish 校验认证器响应并落库。
//
// POST /api/v1/user/me/passkey/register/finish
func (d *Deps) PasskeyRegisterFinish(c *gin.Context) {
	// 先把 body 读进内存：凭据要原样交给 go-webauthn 解析，
	// 而 ShouldBindJSON 会读干 body。
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	var in struct {
		ChallengeID string          `json:"challenge_id"`
		Label       string          `json:"label"`
		Credential  json.RawMessage `json:"credential"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if in.ChallengeID == "" || len(in.Credential) == 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if err := d.Passkey.FinishRegister(c.Request, middleware.SessionUserID(c),
		in.ChallengeID, in.Label, in.Credential); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"registered": true}, "通行密钥已绑定")
}

// PasskeyList 列出当前用户已绑定的通行密钥。
//
// GET /api/v1/user/me/passkey
func (d *Deps) PasskeyList(c *gin.Context) {
	items, err := d.Passkey.List(c.Request.Context(), middleware.SessionUserID(c))
	if err != nil {
		httpx.Fail(c, httpx.Internal("读取通行密钥失败"))
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

// PasskeyDelete 解绑一把通行密钥。
//
// DELETE /api/v1/user/me/passkey/:id
func (d *Deps) PasskeyDelete(c *gin.Context) {
	id, ok := pathID(c, "id")
	if !ok {
		return
	}
	if err := d.Passkey.Delete(c.Request.Context(), middleware.SessionUserID(c), id); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"deleted": true}, "已解绑")
}
