package public

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/user"
)

/* ---------------------------------------------------------------- Passkey */

// registerPasskeyLogin 挂载通行密钥登录的两步。
//
// 只做登录：绑定与解绑在 api/passkey_routes.go，因为那需要会话且不签 Cookie。
func registerPasskeyLogin(g *gin.RouterGroup, d api.Deps) {
	limiter := middleware.RateLimit(d.Redis, "passkey", 120, time.Minute)
	g.POST("/auth/passkey/login", limiter, func(c *gin.Context) { passkeyLoginBegin(c, d) })
	g.POST("/auth/passkey/login/finish", limiter, func(c *gin.Context) { passkeyLoginFinish(c, d) })
}

// passkeyLoginBegin 生成断言挑战。
//
// 不带 email 时是「无用户名登录」：浏览器弹出本机已保存的钥匙，服务端
// 从 userHandle 反查账号。带 email 时按该账号的凭据出挑战。
func passkeyLoginBegin(c *gin.Context, d api.Deps) {
	if d.Passkey == nil {
		httpx.Fail(c, httpx.Forbidden("passkey_disabled", "站点未启用通行密钥"))
		return
	}
	var in struct {
		Email string `json:"email"`
	}
	_ = c.ShouldBindJSON(&in)
	uid := accountIDByEmail(c, d, in.Email)
	challengeID, options, err := d.Passkey.BeginLogin(c.Request, uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"challenge_id": challengeID, "options": options}, "")
}

// passkeyLoginFinish 校验断言并签发会话。
//
// credential 是前端回传的扁平凭据对象，直接以字节交给 go-webauthn 解析——
// 不经过 gin 的请求体绑定，避免 body 被读干后库拿不到内容。
func passkeyLoginFinish(c *gin.Context, d api.Deps) {
	// 先校验载荷再判断是否启用：调用方发了个残缺失的 body，
	// 该得到的是「参数错误」，而不是一句「站点未启用」。
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	var in struct {
		ChallengeID string          `json:"challenge_id"`
		Email       string          `json:"email"`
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
	if d.Passkey == nil {
		httpx.Fail(c, httpx.Forbidden("passkey_disabled", "站点未启用通行密钥"))
		return
	}
	uid := accountIDByEmail(c, d, in.Email)
	res, err := d.Passkey.FinishLogin(c.Request, uid, in.ChallengeID, in.Credential)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	u, err := d.Users.GetByID(c.Request.Context(), res.UserID)
	if err != nil {
		httpx.Fail(c, httpx.Unauthorized("账号不存在"))
		return
	}
	if u.Status != "active" {
		httpx.Fail(c, httpx.Forbidden("account_disabled", "账号已被禁用"))
		return
	}
	if !completeLogin(c, d, u.ID) {
		return
	}
	httpx.OK(c, gin.H{"user": publicUser(u)}, "登录成功")
}

// accountIDByEmail 把邮箱换成用户 id；查不到时返回 0（走无用户名流程）。
//
// 刻意不在这一步区分「邮箱不存在」与「没绑定钥匙」：两者都落到同一条
// 错误路径，避免成为账号探测器。
func accountIDByEmail(c *gin.Context, d api.Deps, email string) int64 {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return 0
	}
	u, err := d.Users.GetByLogin(c.Request.Context(), email)
	if err != nil || u == nil {
		return 0
	}
	return u.ID
}

/* ------------------------------------------------------------------ OAuth */

// registerOAuth 挂载第三方登录。
//
// 回调是浏览器整页跳转过来的 GET，成功后 302 回前端；前端再凭会话 Cookie
// 处于已登录状态。登录失败同样 302 回登录页并带上错误码，不把用户留在
// 一个裸的 JSON 页面上。
func registerOAuth(g *gin.RouterGroup, d api.Deps) {
	start := middleware.RateLimit(d.Redis, "oauth", 120, time.Minute)
	g.GET("/auth/oauth/:provider/start", start, func(c *gin.Context) { oauthStart(c, d) })
	// 绑定入口要求会话：它写进 state 的是当前用户 id，未登录时没有意义。
	g.GET("/auth/oauth/:provider/bind", middleware.RequireSession(), start, func(c *gin.Context) { oauthBindStart(c, d) })
	g.GET("/auth/oauth/:provider/callback", start, func(c *gin.Context) { oauthCallback(c, d) })
	// 协议同意两步：validate 只读不消费，complete 是唯一消费入口。
	// 这两条是静态段，与上面的 :provider 不冲突（gin 静态段优先）。
	consentLimit := middleware.RateLimit(d.Redis, "oauth-consent", 60, time.Minute)
	g.POST("/auth/oauth/consent/validate", consentLimit, func(c *gin.Context) { oauthConsentValidate(c, d) })
	g.POST("/auth/oauth/complete", consentLimit, func(c *gin.Context) { oauthConsentComplete(c, d) })
	g.GET("/me/oauth", middleware.RequireSession(), func(c *gin.Context) { oauthBindings(c, d) })
	g.DELETE("/me/oauth/:provider", middleware.RequireSession(), func(c *gin.Context) { oauthUnbind(c, d) })
}

func oauthStart(c *gin.Context, d api.Deps) {
	next := c.Query("next")
	if d.OAuth == nil {
		c.Redirect(http.StatusFound, loginRedirect(c, d, next, "oauth_disabled"))
		return
	}
	url, err := d.OAuth.Begin(c.Request.Context(), c.Param("provider"), next, 0)
	if err != nil {
		code := "oauth_failed"
		if e, ok := err.(*httpx.APIError); ok && e.Code != "" {
			code = e.Code
		}
		c.Redirect(http.StatusFound, loginRedirect(c, d, next, code))
		return
	}
	// 必须是 302：前端用 <a href> 指向这里，靠浏览器原生跟随。
	// 返回 JSON 会让用户停在一个显示 {"url": "https://…"} 的页面上。
	c.Redirect(http.StatusFound, url)
}

// oauthBindStart 是「已登录用户绑定第三方」的授权入口。
//
// 与 oauthStart 只差一件事：把会话里的 uid 写进 state，回调据此绑定而不是
// 登录。路由上要求会话，未登录时 middleware 直接拦掉。
func oauthBindStart(c *gin.Context, d api.Deps) {
	next := c.Query("next")
	if next == "" {
		next = "/me"
	}
	if d.OAuth == nil {
		c.Redirect(http.StatusFound, loginRedirect(c, d, next, "oauth_disabled"))
		return
	}
	url, err := d.OAuth.Begin(c.Request.Context(), c.Param("provider"), next, middleware.SessionUserID(c))
	if err != nil {
		code := "oauth_failed"
		if e, ok := err.(*httpx.APIError); ok && e.Code != "" {
			code = e.Code
		}
		c.Redirect(http.StatusFound, loginRedirect(c, d, next, code))
		return
	}
	c.Redirect(http.StatusFound, url)
}

func oauthCallback(c *gin.Context, d api.Deps) {
	next := "/"
	if d.OAuth == nil {
		c.Redirect(http.StatusFound, loginRedirect(c, d, "/", "oauth_disabled"))
		return
	}
	prof, savedNext, err := d.OAuth.Complete(c.Request.Context(), c.Param("provider"),
		c.Query("state"), c.Query("code"))
	if err != nil {
		code := "oauth_failed"
		if e, ok := err.(*httpx.APIError); ok && e.Code != "" {
			code = e.Code
		}
		c.Redirect(http.StatusFound, loginRedirect(c, d, "/", code))
		return
	}
	next = savedNext
	ctx := c.Request.Context()

	// 绑定模式：用户已经是登录态，这次授权只把这个第三方账号挂到当前账号上。
	//
	// 必须与登录流程分开：登录流程在 FindBinding 命中时会直接签发那个账号的
	// 会话，若把「绑定」也走同一条路，已登录用户会被静默切换成第三方账号
	// 对应的用户——那是一个能把人登成别人的后门。
	if prof.BindUserID > 0 {
		oauthBindCallback(c, d, prof, next)
		return
	}

	binding, err := d.OAuth.FindBinding(ctx, d.DB, prof.Provider, prof.ProviderUID)
	if err != nil {
		c.Redirect(http.StatusFound, loginRedirect(c, d, next, "oauth_failed"))
		return
	}
	var uid int64
	if binding != nil {
		uid = binding.UserID
	} else {
		// 本站已有同邮箱账号时直接绑定，否则自动注册。
		//
		// 自动注册只在平台声明邮箱已验证时可信。GitHub / Google 的邮箱
		// 是验证过的；其余平台不认，宁可让用户手动绑定也不冒「抢注邮箱」的风险。
		if prof.Email != "" {
			if u, err := d.Users.GetByLogin(ctx, prof.Email); err == nil && u != nil {
				uid = u.ID
			}
		}
		if uid == 0 {
			// 新用户不能在这里建号。第三方认证只证明用户完成了 GitHub / Gitee
			// 等平台的身份校验，**不构成对本站用户协议与隐私政策的同意**。
			// 在这里直接建号等于替他表达了一个他从未做出的意思表示，举证上站不住。
			//
			// 因此只把授权结果暂存到服务端，跳转到同意页由用户主动确认。
			ref := ""
			if raw, cookieErr := c.Cookie(referralCookie); cookieErr == nil {
				ref = normalizeReferralCode(raw)
			}
			token, terr := stashConsentToken(c, d, oauthConsentPayload{
				Provider: prof.Provider, ProviderUID: prof.ProviderUID,
				Nickname: prof.Nickname, AvatarURL: prof.AvatarURL, Email: prof.Email,
				Next: next, Ref: ref, CreatedAt: time.Now().UTC(),
			})
			if terr != nil {
				c.Redirect(http.StatusFound, loginRedirect(c, d, next, "oauth_failed"))
				return
			}
			c.Redirect(http.StatusFound, frontendURL(d)+"/oauth/consent?token="+
				url.QueryEscape(token)+"&next="+url.QueryEscape(next))
			return
		}
		if err := d.OAuth.Bind(ctx, d.DB, uid, prof); err != nil {
			c.Redirect(http.StatusFound, loginRedirect(c, d, next, "oauth_bind_failed"))
			return
		}
	}
	u, err := d.Users.GetByID(ctx, uid)
	if err != nil || u.Status != "active" {
		c.Redirect(http.StatusFound, loginRedirect(c, d, next, "account_disabled"))
		return
	}
	// 两步验证在 Redirect 流程里用查询串传票据：这里不能直接回 JSON，
	// 前端登录页接住 tfa 参数后显示验证码输入。
	if d.Users.TFAEnabled(ctx, uid) {
		c.Redirect(http.StatusFound, tfaChallengeRedirect(c, d, uid, next))
		return
	}
	issueSession(c, d, uid)
	c.Redirect(http.StatusFound, frontendURL(d)+next)
}

// oauthBindCallback 处理「已登录用户绑定第三方」的回调。
//
// 与登录回调的差别只有两点：绑定到会话里的 uid，以及成功后不重新签发会话
// （用户本来就是登录态，重签发只会把 Cookie 轮一次，没有必要）。
//
// 第三方账号已经绑到别的用户时拒绝：一个 GitHub 同时属于两个本站账号会
// 让下次登录绑到哪个变成随机，必须让用户先在那个账号上解绑。
func oauthBindCallback(c *gin.Context, d api.Deps, prof *api.OAuthProfile, next string) {
	ctx := c.Request.Context()
	uid := prof.BindUserID
	u, err := d.Users.GetByID(ctx, uid)
	if err != nil || u.Status != "active" {
		c.Redirect(http.StatusFound, loginRedirect(c, d, next, "account_disabled"))
		return
	}
	existing, err := d.OAuth.FindBinding(ctx, d.DB, prof.Provider, prof.ProviderUID)
	if err != nil {
		c.Redirect(http.StatusFound, loginRedirect(c, d, next, "oauth_failed"))
		return
	}
	if existing != nil && existing.UserID != uid {
		c.Redirect(http.StatusFound, loginRedirect(c, d, next, "oauth_already_bound"))
		return
	}
	if existing == nil {
		if err := d.OAuth.Bind(ctx, d.DB, uid, prof); err != nil {
			c.Redirect(http.StatusFound, loginRedirect(c, d, next, "oauth_bind_failed"))
			return
		}
	}
	c.Redirect(http.StatusFound, frontendURL(d)+next)
}

// createOAuthUser 用第三方资料建号。
//
// 用户名由昵称转写而来，冲突时追加随机后缀——不能因为「昵称撞了」就让
// 用户看到注册失败。
//
// consents 与建号在同一事务内落库（user.Service.Create 内部事务），
// 调用方必须是已完成主动确认的 complete 流程。
func createOAuthUser(c *gin.Context, d api.Deps, prof *api.OAuthProfile,
	consents []user.ConsentInput, ref string) (*user.User, error) {
	ctx := c.Request.Context()
	base := sanitizeUsername(prof.Nickname)
	if base == "" {
		base = prof.Provider + "user"
	}
	email := prof.Email
	if email == "" {
		// 没有邮箱时用不可投递的占位地址，保证 UNIQUE(email) 不冲突。
		email = base + "@" + prof.Provider + ".oauth.local"
	}
	for attempt := 0; attempt < 5; attempt++ {
		name := base
		if attempt > 0 {
			name = base + "-" + randomSuffix(3)
		}
		if d.Users.ExistsUsername(ctx, name) {
			continue
		}
		u, err := d.Users.Create(ctx, user.CreateInput{
			Username:    name,
			Email:       email,
			Password:    randomSuffix(24), // 随机密码：用户通过第三方登录，不需要知道它
			DisplayName: prof.Nickname,
			Verified:    prof.Email != "",
			RegisterIP:  c.ClientIP(),
			Consents:    consents,
		})
		if err == nil {
			// 第三方注册同样要归因：这条路径没有注册表单，只能读落地时落下的
			// 推广 Cookie。ref 在回调阶段就已取出并随凭证暂存，这里不再读 Cookie。
			if ref != "" {
				bindReferral(c, d, u.ID, ref)
			}
			return u, nil
		}
	}
	return nil, httpx.Internal("创建账号失败")
}

func oauthBindings(c *gin.Context, d api.Deps) {
	if d.OAuth == nil {
		httpx.OK(c, gin.H{"items": []string{}}, "")
		return
	}
	items, err := d.OAuth.Bindings(c.Request.Context(), d.DB, middleware.SessionUserID(c))
	if err != nil {
		httpx.Fail(c, httpx.Internal("读取绑定失败"))
		return
	}
	httpx.OK(c, gin.H{"items": items}, "")
}

func oauthUnbind(c *gin.Context, d api.Deps) {
	if d.OAuth == nil {
		httpx.Fail(c, httpx.Forbidden("oauth_disabled", "第三方登录未启用"))
		return
	}
	if err := d.OAuth.Unbind(c.Request.Context(), d.DB, middleware.SessionUserID(c), c.Param("provider")); err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"unbound": true}, "已解除绑定")
}

// loginRedirect 把错误码与 next 拼成前端登录页地址。
func loginRedirect(c *gin.Context, d api.Deps, next, code string) string {
	return frontendURL(d) + "/sign?next=" + url.QueryEscape(next) + "&error=" + url.QueryEscape(code)
}

func frontendURL(d api.Deps) string {
	if d.Config != nil {
		if v := firstNonEmpty(d.Config.FrontendURL, d.Config.SiteURL); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	return ""
}

// sanitizeUsername 把昵称转成合法用户名：只保留字母数字与 _-，长度 3–60。
func sanitizeUsername(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) < 3 {
		return ""
	}
	if len(out) > 60 {
		out = out[:60]
	}
	if strings.HasPrefix(out, "-") || strings.HasPrefix(out, "_") {
		out = "u" + out
	}
	return out
}

// randomSuffix 生成 n 字节的随机十六进制串，用于用户名后缀与占位密码。
func randomSuffix(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
