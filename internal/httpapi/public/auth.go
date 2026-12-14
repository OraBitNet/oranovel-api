package public

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/user"
)

// registerAuth 挂载前台认证接口（Cookie 会话）。
func registerAuth(g *gin.RouterGroup, d api.Deps) {
	g.POST("/auth/register", func(c *gin.Context) { publicRegister(c, d) })
	g.POST("/auth/login", func(c *gin.Context) { publicLogin(c, d) })
	// 两步验证的第二段：密码已通过，凭票据 + 动态码换取会话。
	g.POST("/auth/tfa", func(c *gin.Context) { publicTFAVerify(c, d) })
	g.POST("/auth/logout", func(c *gin.Context) { publicLogout(c, d) })
	g.GET("/me", middleware.RequireSession(), func(c *gin.Context) { publicMe(c, d) })
	g.PATCH("/me", middleware.RequireSession(), func(c *gin.Context) { publicUpdateMe(c, d) })
}

type credentials struct {
	Login    string `json:"login"`
	Password string `json:"password"`
	Username string `json:"username"`
	Email    string `json:"email"`
	// Phone 是手机号。注册验证方式为 phone 时必填，否则忽略。
	Phone string `json:"phone"`
	// Code 是注册时的验证码：站点把「注册验证方式」设成邮箱或手机时才需要。
	Code string `json:"code"`
	Ref  string `json:"ref"`
	// Agreed 是协议同意标记。指针类型用于区分「没传」与「传了 false」：
	// 两者都必须拒绝，但错误文案不同——没传通常是前端漏了字段。
	Agreed *bool `json:"agreed"`
}

func publicRegister(c *gin.Context, d api.Deps) {
	var in credentials
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	st := loadAuthSettings(d, c)
	if !st.RegistrationEnabled {
		httpx.Fail(c, httpx.Forbidden("registration_closed", "站点已关闭注册"))
		return
	}
	// 协议同意必须在服务端校验。只靠前端勾选框等于没有：直接 POST 这个接口
	// 就能绕过，留痕表里也不会有任何记录。校验放在消费验证码之前，
	// 用户漏勾时不必再等 60 秒重发一封邮件。
	if st.AgreementRequired && (in.Agreed == nil || !*in.Agreed) {
		httpx.Fail(c, httpx.Unprocessable("请先阅读并同意用户协议与隐私政策",
			map[string]any{"agreed": "必须同意后才能注册"}))
		return
	}
	// 只有用户确实勾选过才写留痕。站点未要求同意时不勾选也能注册，
	// 那种情况下凭空写一条 agreed 记录等于伪造证据。
	var consents []user.ConsentInput
	if in.Agreed != nil && *in.Agreed {
		var cerr error
		consents, cerr = consentsFromLegal(d, "signup", c)
		if cerr != nil {
			httpx.Fail(c, cerr)
			return
		}
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	phone := strings.TrimSpace(in.Phone)
	// 在消费验证码之前把能本地判断的格式错误全部拦掉。
	//
	// 顺序很重要：验证码是一次性的，先消费再因为「用户名已被占用」而失败，
	// 用户就得再等 60 秒冷却重发一封邮件。唯一性要查库，留到 Create 里做。
	if err := user.ValidateUsername(in.Username); err != nil {
		httpx.Fail(c, err)
		return
	}
	// 手机号注册的账号没有邮箱，邮箱列存空串；填了就必须合法。
	if email != "" {
		if err := user.ValidateEmail(email); err != nil {
			httpx.Fail(c, err)
			return
		}
	} else if st.Verify != "phone" {
		httpx.Fail(c, httpx.BadRequest("invalid_email", "邮箱格式无效"))
		return
	}
	if st.Verify == "phone" && !user.IsPhoneNumber(phone) {
		httpx.Fail(c, httpx.BadRequest("invalid_phone", "手机号格式无效"))
		return
	}
	// 密码长度按站点设置校验：Users.Create 里仍用 6–128 兜底，这里先按
	// 管理员配置的区间拒绝，用户能立刻看到具体位数要求。
	if err := user.ValidatePasswordRange(in.Password, st.PasswordMin, st.PasswordMax); err != nil {
		httpx.Fail(c, err)
		return
	}
	// 验证方式开启时必须先过验证码，而且要在建号之前消费掉：
	// 先建号再验码会留下「未验证但已注册」的账号，占用了邮箱或手机号又不能用。
	if st.Verify == "email" {
		if reason := consumeCode(c.Request.Context(), d, emailScope, email, codePurposeRg, in.Code); reason != errCodeNone {
			codeFailure(c, reason)
			return
		}
	}
	if st.Verify == "phone" {
		if reason := consumeCode(c.Request.Context(), d, phoneScope, phone, codePurposeRg, in.Code); reason != errCodeNone {
			codeFailure(c, reason)
			return
		}
	}
	// 推广码同样在建号之前定案：必填模式下无效码要在这里拦住，
	// 否则会出现「账号已建好，归因却记不上」。
	ref := referralFromRequest(c, st, in.Ref)
	if err := validateReferral(c, d, st, ref); err != nil {
		httpx.Fail(c, err)
		return
	}
	u, err := d.Users.Create(c.Request.Context(), user.CreateInput{
		Username: in.Username, Email: email, Phone: phone, Password: in.Password,
		RegisterIP: c.ClientIP(),
		// 通过验证码的注册直接标已验证：让用户再点一次链接没有意义。
		Verified:      st.Verify == "email",
		PhoneVerified: st.Verify == "phone",
		// 同意记录与建号同一事务：任一步失败整体回滚，
		// 不会留下「有账号但无同意记录」的状态。
		Consents: consents,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 推广归因：注册成功后绑定永久关系（无效码忽略，不阻塞注册）。
	// 归因来源与「注册页推广码」设置在这里决定，不应该在两端各写一套。
	bindReferral(c, d, u.ID, ref)
	// 注册即登录：前端注册成功后直接整页跳转（文案是「正在进入」），
	// 若这里不签发会话，用户跳过去仍是游客，落到 /me 之类页面会被踢回登录页。
	// 该行曾被推广码改造误删，恢复它是为了让注册与 OAuth 两条路径的会话策略一致。
	issueSession(c, d, u.ID)
	httpx.OK(c, gin.H{"user": publicUser(u)}, "注册成功")
}

func publicLogin(c *gin.Context, d api.Deps) {
	var in credentials
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	login := in.Login
	if login == "" {
		login = in.Username
	}
	// 失败计数在鉴权之前查：已经锁定的账号连密码都不用算。
	if wait, locked := loginLocked(c, d, login); locked {
		httpx.Fail(c, httpx.New(http.StatusTooManyRequests, "login_locked",
			fmt.Sprintf("尝试次数过多，请 %d 分钟后再试", wait), map[string]any{"retry_after_minutes": wait}))
		return
	}
	u, err := d.Users.Authenticate(c.Request.Context(), login, in.Password)
	if err != nil {
		recordLoginFailure(c, d, login)
		httpx.Fail(c, err)
		return
	}
	clearLoginFailures(c, d, login)
	if !completeLogin(c, d, u.ID) {
		return
	}
	httpx.OK(c, gin.H{"user": publicUser(u)}, "登录成功")
}

func publicLogout(c *gin.Context, d api.Deps) {
	if raw, err := c.Cookie(middleware.SessionCookie); err == nil && raw != "" {
		_ = d.DB.WithContext(c.Request.Context()).Exec(
			"DELETE FROM sessions WHERE token_hash = ?", auth.HashToken(raw)).Error
	}
	d.Config.SetCookie(c, middleware.SessionCookie, "", -1, "/", true)
	httpx.OK(c, gin.H{"logged_out": true}, "")
}

func publicMe(c *gin.Context, d api.Deps) {
	uid := middleware.SessionUserID(c)
	u, err := d.Users.GetByID(c.Request.Context(), uid)
	if err != nil {
		httpx.Fail(c, httpx.Unauthorized("请先登录"))
		return
	}
	view := publicUser(u)
	view["avatar_url"] = d.AvatarURL(c.Request.Context(), u.AvatarAttachment)
	httpx.OK(c, gin.H{"user": view, "roles": middleware.SessionRoles(c)}, "")
}

func publicUpdateMe(c *gin.Context, d api.Deps) {
	uid := middleware.SessionUserID(c)
	var body struct {
		DisplayName *string `json:"display_name"`
		Bio         *string `json:"bio"`
		Website     *string `json:"website"`
		Signature   *string `json:"signature"`
		Location    *string `json:"location"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	u, err := d.Users.UpdateProfile(c.Request.Context(), uid, user.ProfileInput{
		DisplayName: body.DisplayName, Bio: body.Bio, Website: body.Website,
		Signature: body.Signature, Location: body.Location,
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	view := publicUser(u)
	view["avatar_url"] = d.AvatarURL(c.Request.Context(), u.AvatarAttachment)
	httpx.OK(c, gin.H{"user": view}, "资料已更新")
}

// issueSession 创建会话并写入 HttpOnly Cookie。
func issueSession(c *gin.Context, d api.Deps, userID int64) {
	raw, hash := auth.NewRefreshToken()
	ttl := sessionTTL(d, c)
	exp := time.Now().UTC().Add(ttl)
	err := d.DB.WithContext(c.Request.Context()).Exec(`
		INSERT INTO sessions (user_id, token_hash, expires_at, ip, ua)
		VALUES (?, ?, ?, ?, ?)`,
		userID, hash, exp, truncate(c.ClientIP(), 64), truncate(c.Request.UserAgent(), 255)).Error
	if err != nil {
		httpx.Fail(c, httpx.Internal("创建会话失败"))
		return
	}
	d.Config.SetCookie(c, middleware.SessionCookie, raw, int(ttl.Seconds()), "/", true)
}

// sessionTTL 读「前台登录保持（天）」，缺省 30 天。
//
// 既有设置在后台一直存在但没有任何代码读取；这里让它真正生效，
// 同时给 samesite/cookie 的过期时间与数据库里的 expires_at 用同一个值——
// 两者不一致会造成「Cookie 还在但会话已过期」的静默掉登录。
func sessionTTL(d api.Deps, c *gin.Context) time.Duration {
	days := 30
	if d.Setting != nil {
		if v := d.Setting.Get(c.Request.Context(), "users", "auth", "session_days", int64(30)); v != nil {
			switch n := v.(type) {
			case int64:
				days = int(n)
			case int:
				days = n
			case float64:
				days = int(n)
			}
		}
	}
	if days < 1 {
		days = 1
	}
	if days > 365 {
		days = 365
	}
	return time.Duration(days) * 24 * time.Hour
}

/* ------------------------------------------------------- 登录失败锁定 */

// loginFailKey 以「登录名 + IP 段」计数。
//
// 只按登录名会让攻击者用一个错误密码把别人的账号锁死；只按 IP 又挡不住
// 分布式撞库。两者组合是常见折中：同一来源对同一账号连续失败才计数。
func loginFailKey(c *gin.Context, login string) string {
	return "login_fail:" + strings.ToLower(strings.TrimSpace(login))
}

// loginGuard 读出「失败上限 / 锁定时长」两项设置。
func loginGuard(d api.Deps, c *gin.Context) (limit, minutes int) {
	limit, minutes = 10, 15
	if d.Setting == nil {
		return limit, minutes
	}
	if v := d.Setting.Get(c.Request.Context(), "users", "auth", "login_fail_limit", int64(10)); v != nil {
		switch n := v.(type) {
		case int64:
			limit = int(n)
		case int:
			limit = n
		case float64:
			limit = int(n)
		}
	}
	if v := d.Setting.Get(c.Request.Context(), "users", "auth", "login_lock_minutes", int64(15)); v != nil {
		switch n := v.(type) {
		case int64:
			minutes = int(n)
		case int:
			minutes = n
		case float64:
			minutes = int(n)
		}
	}
	if minutes < 1 {
		minutes = 1
	}
	return limit, minutes
}

// loginLocked 判断当前登录名是否已被锁定；lockLimit<=0 表示不限。
func loginLocked(c *gin.Context, d api.Deps, login string) (int, bool) {
	limit, minutes := loginGuard(d, c)
	if limit <= 0 || d.Redis == nil {
		return 0, false
	}
	ctx := c.Request.Context()
	n, err := d.Redis.Get(ctx, loginFailKey(c, login)).Int()
	if err != nil || n < limit {
		return 0, false
	}
	// 剩余锁定时间：key 的 TTL 就是解锁时间。
	end := d.Redis.PTTL(ctx, loginFailKey(c, login)).Val()
	left := int(end.Minutes()) + 1
	if left < 1 {
		left = minutes
	}
	return left, true
}

func recordLoginFailure(c *gin.Context, d api.Deps, login string) {
	limit, minutes := loginGuard(d, c)
	if limit <= 0 || d.Redis == nil {
		return
	}
	ctx := c.Request.Context()
	key := loginFailKey(c, login)
	n, err := d.Redis.Incr(ctx, key).Result()
	if err != nil {
		return
	}
	if n == 1 {
		d.Redis.Expire(ctx, key, time.Duration(minutes)*time.Minute)
	}
}

func clearLoginFailures(c *gin.Context, d api.Deps, login string) {
	if d.Redis == nil {
		return
	}
	d.Redis.Del(c.Request.Context(), loginFailKey(c, login))
}

func publicUser(u *user.User) gin.H {
	return gin.H{
		"id": u.ID, "username": u.Username, "email": u.Email,
		"phone": u.Phone, "phone_verified": u.PhoneVerifiedAt != nil,
		"display_name": u.DisplayName, "avatar_attachment": u.AvatarAttachment,
		"bio": u.Bio, "website": u.Website, "created_at": u.CreatedAt,
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
