package public

import (
	"context"
	"errors"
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

// 邮箱验证码的参数。三项都是产品口径而非可调参数：
// 60 秒冷却足够挡住误触与刷接口，10 分钟有效期覆盖「去邮箱翻一翻」的正常
// 时间，5 次尝试让六位数字的穷举代价高到没有意义。
const (
	codeCooldown  = 60 * time.Second
	codeTTL       = 10 * time.Minute
	codeMaxTries  = 5
	codePurposeLo = "login"
	codePurposeRg = "register"
)

// registerAuthCode 挂载验证码登录与登录页能力探测。
//
// 这两组接口在「站点未安装」时也必须可用吗？不：整个 /api/v1/user 都受
// 安装守卫保护，未安装时前端只显示安装向导，登录页不会被访问。
func registerAuthCode(g *gin.RouterGroup, d api.Deps) {
	g.GET("/auth/options", func(c *gin.Context) { authOptions(c, d) })
	// 发码与校验是两条最容易被脚本轰炸的路径：组级的 user 桶是 1200/分钟，
	// 对它们太宽松。单开一个 20 次/小时的桶，按 IP 计（这两条路径在登录
	// 之前，拿不到用户 ID）。
	codeMW := middleware.RateLimit(d.Redis, "auth_code", 20, time.Hour)
	g.POST("/auth/code", codeMW, func(c *gin.Context) { sendAuthCode(c, d) })
	g.POST("/auth/code/login", codeMW, func(c *gin.Context) { loginWithCode(c, d) })
}

/* ------------------------------------------------------------------ 配置 */

// authSettings 是一次请求内读取的认证相关设置。
type authSettings struct {
	RegistrationEnabled bool
	CloseSignin         bool
	Passwordless        bool
	// PhoneLogin 是「允许手机号登录」开关。它只决定登录页是否出现手机号
	// 入口，注册验证方式由 Verify 单独决定。
	PhoneLogin bool
	// Verify 是注册验证方式，已归一化为 none | email | phone。
	Verify            string
	PasswordMin       int
	PasswordMax       int
	OmitPasswordConf  bool
	AgreementRequired bool
	AgreementURL      string
	PrivacyURL        string
	// Referral 是推广注册设置：启用后注册页按 RegisterField 决定要不要出现推广码输入框。
	Referral      bool
	RegisterField string
}

// get 是 settings 的读取助手：setting.Facade 的键缺失时返回兜底值。
func get(d api.Deps, c *gin.Context, key string, fallback any) any {
	if d.Setting == nil {
		return fallback
	}
	return d.Setting.Get(c.Request.Context(), "users", "auth", key, fallback)
}

func getBool(d api.Deps, c *gin.Context, key string, fallback bool) bool {
	v, ok := get(d, c, key, fallback).(bool)
	if !ok {
		return fallback
	}
	return v
}

func getInt(d api.Deps, c *gin.Context, key string, fallback int) int {
	switch v := get(d, c, key, int64(fallback)).(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return fallback
	}
}

func getString(d api.Deps, c *gin.Context, key, fallback string) string {
	v, ok := get(d, c, key, fallback).(string)
	if !ok {
		return fallback
	}
	return v
}

// loadAuthSettings 读一次设置。每一项都按「配置错了也要能登录」的方向兜底。
func loadAuthSettings(d api.Deps, c *gin.Context) authSettings {
	verify := normalizeVerifyType(d, c, getString(d, c, "verify_type", "none"))
	min := getInt(d, c, "password_min", 6)
	if min < 6 {
		min = 6
	}
	max := getInt(d, c, "password_max", 128)
	if max < min {
		max = 128
	}
	return authSettings{
		RegistrationEnabled: getBool(d, c, "registration_enabled", true),
		CloseSignin:         getBool(d, c, "close_signin", false),
		Passwordless:        getBool(d, c, "passwordless", true),
		PhoneLogin:          getBool(d, c, "phone_login", false),
		Verify:              verify,
		PasswordMin:         min,
		PasswordMax:         max,
		OmitPasswordConf:    getBool(d, c, "omit_password_confirm", false),
		AgreementRequired:   getBool(d, c, "agreement_required", false),
		AgreementURL:        getString(d, c, "agreement_url", ""),
		PrivacyURL:          getString(d, c, "privacy_url", ""),
		Referral:            getBool(d, c, "referral_enabled", false),
		RegisterField:       normalizeRegisterField(getString(d, c, "register_field", "hidden")),
	}
}

// normalizeRegisterField 把「注册页推广码」归一化为 hidden | optional | required。
//
// 设置表里是自由字符串（下拉框存的是文本），脏值按最保守的 hidden 处理：
// 猜错成 required 会让所有人在注册页被一个看不见的必填项挡住。
func normalizeRegisterField(v string) string {
	switch v {
	case "optional", "required":
		return v
	}
	return "hidden"
}

// registerFieldView 对外报告推广码字段的实际呈现方式。
//
// 总开关关掉时无论 register_field 存的是什么都是 hidden：只把 register_field
// 拨到 required、忘了打开总开关，不该让注册页出现一个「必填但没人能填」的框。
func registerFieldView(st authSettings) string {
	if !st.Referral {
		return "hidden"
	}
	return st.RegisterField
}

// mailReady 判断验证码是否真的能送达。
//
// 只认 SMTP 已配置：站内信的 inbox/email 开关管的是通知，与登录无关。
func mailReady(d api.Deps, c *gin.Context) bool {
	return d.Mail != nil && d.Mail.Configured(c.Request.Context())
}

// smsReady 判断短信是否真的能发出去。未装配或服务商未配置时返回 false。
func smsReady(d api.Deps, c *gin.Context) bool {
	return d.SMS != nil && d.SMS.Configured(c.Request.Context())
}

// smsCodeTTL 读短信验证码有效期（分钟），缺省 5 分钟。
//
// 与邮箱验证码的 10 分钟不同：短信通常就在手边，有效期短一些能减少
// 「码躺在通知栏里被人看到」的窗口。这一项在 users/sms 段，
// 不能复用 get()——那个助手固定读 users/auth。
func smsCodeTTL(d api.Deps, c *gin.Context) int {
	m := 5
	if d.Setting != nil {
		switch v := d.Setting.Get(c.Request.Context(), "users", "sms", "code_ttl_minutes", int64(5)).(type) {
		case int:
			m = v
		case int64:
			m = int(v)
		case float64:
			m = int(v)
		}
	}
	if m < 1 {
		m = 1
	}
	if m > 60 {
		m = 60
	}
	return m
}

// normalizeVerifyType 把后台的注册验证方式归一化为 none | email | phone。
//
// 「手机验证」与「邮箱或手机」都按手机号走：手机号是更强、更低摩擦的方式。
// 但短信没配好时必须退化（邮箱可用走邮箱，否则不验证），否则管理员误选一次
// 就会把注册入口整个锁死。
func normalizeVerifyType(d api.Deps, c *gin.Context, v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "phone", "email_phone":
		if smsReady(d, c) {
			return "phone"
		}
		if mailReady(d, c) {
			return "email"
		}
		return "none"
	case "email":
		// 邮箱验证保持原行为：SMTP 没配时验证码只写日志（开发环境），
		// 这里不静默降级成「不验证」，避免削弱站点原有的注册门槛。
		return "email"
	}
	return "none"
}

/* ------------------------------------------------------------------ options */

// authOptions 返回登录 / 注册页需要的能力集合。
//
// 前端只按这份数据决定渲染哪些入口，不自己猜：SMTP 没配好时验证码入口
// 不出现，站点关闭密码登录时密码入口不出现，两个都关时页面会提示联系管理员。
func authOptions(c *gin.Context, d api.Deps) {
	st := loadAuthSettings(d, c)
	// 验证码登录只对「存在且邮箱已验证」的账号有意义；这个判断放在发码时做，
	// 这里只报告能力。
	codeReady := st.Passwordless && mailReady(d, c)

	// 通行密钥与第三方登录都按运行时配置报告，后台改完刷新即生效。
	// 通行密钥要同时满足「服务已装配」与「后台开关打开」：只查前者会让
	// 关掉开关后按钮仍然出现，点下去才报未启用。
	passkeyReady := d.Passkey != nil && d.Passkey.Enabled(c.Request.Context())
	var providers []string
	if d.OAuth != nil {
		providers = d.OAuth.Enabled(c.Request.Context())
	}
	if providers == nil {
		providers = []string{}
	}

	httpx.OK(c, gin.H{
		"email_code": gin.H{
			"enabled":     codeReady,
			"cooldown":    int(codeCooldown.Seconds()),
			"ttl_minutes": int(codeTTL.Minutes()),
		},
		// 手机号验证码登录：后台开关与短信服务商都就绪才出现入口。
		"phone_code": gin.H{
			"enabled":     st.PhoneLogin && smsReady(d, c),
			"cooldown":    int(codeCooldown.Seconds()),
			"ttl_minutes": smsCodeTTL(d, c),
		},
		// 短信服务本身的能力。账号设置页的绑定、换绑、解绑只认这一项：
		// 它和「允许手机号登录」是两个独立开关，不能互相代表。
		"sms": gin.H{
			"enabled":     smsReady(d, c),
			"cooldown":    int(codeCooldown.Seconds()),
			"ttl_minutes": smsCodeTTL(d, c),
		},
		"password": gin.H{"enabled": !st.CloseSignin},
		"register": gin.H{
			"enabled":               st.RegistrationEnabled,
			"verify":                st.Verify,
			"password_min":          st.PasswordMin,
			"password_max":          st.PasswordMax,
			"omit_password_confirm": st.OmitPasswordConf,
			"agreement_required":    st.AgreementRequired,
			"agreement_url":         st.AgreementURL,
			"privacy_url":           st.PrivacyURL,
			// 推广注册：前端据此决定注册页要不要出现推广码输入框，
			// 以及它是否必填。关闭时 field 恒为 hidden。
			"referral": gin.H{
				"enabled": st.Referral,
				"field":   registerFieldView(st),
			},
		},
		// 找回密码依赖 SMTP：发不出邮件时入口不该出现。
		"password_reset": gin.H{"enabled": mailReady(d, c)},
		"passkey":        gin.H{"enabled": passkeyReady},
		"providers":      providers,
	}, "")
}

/* ------------------------------------------------------------------ 发码 */

// sendAuthCode 发送一次性验证码。
//
// 无论邮箱是否存在都返回 200：验证码接口一旦区分「已注册 / 未注册」，
// 就成了批量探测账号的工具。注册时的邮箱占用由 /auth/register 的 409 给出，
// 那一步本来就需要这个信息来提示用户。
func sendAuthCode(c *gin.Context, d api.Deps) {
	var in struct {
		Email   string `json:"email"`
		Purpose string `json:"purpose"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	purpose := in.Purpose
	if purpose == "" {
		purpose = codePurposeLo
	}
	if purpose != codePurposeLo && purpose != codePurposeRg {
		httpx.Fail(c, httpx.BadRequest("invalid_purpose", "验证用途无效"))
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if err := user.ValidateEmail(email); err != nil {
		httpx.Fail(c, err)
		return
	}
	st := loadAuthSettings(d, c)
	if purpose == codePurposeRg && !st.RegistrationEnabled {
		httpx.Fail(c, httpx.Forbidden("registration_closed", "站点已关闭注册"))
		return
	}
	if purpose == codePurposeLo && !st.Passwordless {
		httpx.Fail(c, httpx.Forbidden("passwordless_disabled", "站点未开启验证码登录"))
		return
	}

	ctx := c.Request.Context()
	// 冷却按「邮箱 + 用途」判定：用户把用途切来切去不该绕过限制，
	// 但登录与注册各有一条独立的码也不该互相拖累。
	recent, err := lastCode(ctx, d, emailScope, email, purpose)
	if err != nil {
		httpx.Fail(c, httpx.Internal("读取验证码失败"))
		return
	}
	if recent != nil {
		if wait := int(codeCooldown.Seconds() - time.Since(recent.CreatedAt).Seconds()); wait > 0 {
			httpx.Fail(c, httpx.New(http.StatusTooManyRequests, "code_cooldown",
				fmt.Sprintf("请 %d 秒后再试", wait), map[string]any{"retry_after": wait}))
			return
		}
	}

	// 顺手清理过期行。走 idx_auth_email_codes_expiry，成本与过期量成正比，
	// 不清理的话这张表会随注册量无限增长。
	purgeExpiredCodes(ctx, d, emailScope)

	code, hash, err := auth.NewEmailCode()
	if err != nil {
		httpx.Fail(c, httpx.Internal("生成验证码失败"))
		return
	}
	expires := time.Now().UTC().Add(codeTTL)
	if err := d.DB.WithContext(ctx).Exec(`
		INSERT INTO auth_email_codes (purpose, email, code_hash, expires_at, ip)
		VALUES (?, ?, ?, ?, ?)`,
		purpose, email, hash, expires, truncate(c.ClientIP(), 64)).Error; err != nil {
		httpx.Fail(c, httpx.Internal("保存验证码失败"))
		return
	}

	deliverCode(c, d, email, purpose, code)
	httpx.OK(c, gin.H{"sent": true, "cooldown": int(codeCooldown.Seconds())}, "")
}

// deliverCode 把验证码交给 SMTP。投递失败不改接口结果：
// 对调用方永远说「已发送」，否则又是一条枚举通道；失败只记日志。
func deliverCode(c *gin.Context, d api.Deps, email, purpose, code string) {
	ctx := c.Request.Context()
	if !mailReady(d, c) {
		// 开发环境：没有 SMTP 时把验证码写进日志，本地联调才能继续。
		// 生产环境绝不写：日志往往比数据库更容易被随手贴到工单里。
		if d.Config != nil && d.Config.IsDev() {
			d.Log.Info("开发模式：未配置 SMTP，验证码只写日志", "email", email, "purpose", purpose, "code", code)
		}
		return
	}
	site := "本站"
	if d.Config != nil && d.Config.SiteName != "" {
		site = d.Config.SiteName
	}
	action := "登录"
	if purpose == codePurposeRg {
		action = "注册"
	}
	body := fmt.Sprintf("你的 %s %s验证码是 %s，%d 分钟内有效。\n\n若不是你本人操作，请忽略这封邮件。",
		site, action, code, int(codeTTL.Minutes()))
	if err := d.Mail.Send(ctx, mailer.Message{
		To:      []string{email},
		Subject: fmt.Sprintf("【%s】%s验证码 %s", site, action, code),
		Body:    body,
	}); err != nil {
		d.Log.Warn("验证码邮件发送失败", "email", email, "purpose", purpose, "err", err)
	}
}

/* ------------------------------------------------------------------ 校验 */

// emailCode 是一条验证码记录。
type emailCode struct {
	ID         int64
	CodeHash   string
	Attempts   int
	CreatedAt  time.Time
	ExpiresAt  time.Time
	ConsumedAt *time.Time
}

// codeScope 描述验证码表与主体列。
//
// 邮箱与手机号的两张码表结构一致，冷却、过期与尝试次数完全同一套逻辑；
// 表名与列名都是包内常量，用 fmt.Sprintf 拼 SQL 不引入注入面。
type codeScope struct {
	table string
	field string
}

var (
	emailScope = codeScope{table: "auth_email_codes", field: "email"}
	phoneScope = codeScope{table: "auth_phone_codes", field: "phone"}
)

// purgeExpiredCodes 清理过期行。成本与过期量成正比，
// 不清理的话码表会随注册量无限增长。
func purgeExpiredCodes(ctx context.Context, d api.Deps, scope codeScope) {
	_ = d.DB.WithContext(ctx).Exec(
		fmt.Sprintf(`DELETE FROM %s WHERE expires_at < now()`, scope.table)).Error
}

// lastCode 取某主体某用途的最新一条未消费记录；没有时返回 nil。
func lastCode(ctx context.Context, d api.Deps, scope codeScope, key, purpose string) (*emailCode, error) {
	var rows []emailCode
	err := d.DB.WithContext(ctx).Raw(fmt.Sprintf(`
		SELECT id, code_hash, attempts, created_at, expires_at, consumed_at
		FROM %s
		WHERE %s = ? AND purpose = ? AND consumed_at IS NULL
		ORDER BY created_at DESC
		LIMIT 1`, scope.table, scope.field), key, purpose).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// errCode 是验证码校验的失败原因，供上层翻译成不同的错误码。
type errCode string

const (
	errCodeNone    errCode = ""
	errCodeMissing errCode = "code_missing"
	errCodeExpired errCode = "code_expired"
	errCodeWrong   errCode = "invalid_code"
)

// consumeCode 校验并消费一条验证码。
//
// 无论成败都先给 attempts +1：失败计数必须在比较之前落库，否则并发请求
// 可以同时读到 attempts=4 然后各试一次。
func consumeCode(ctx context.Context, d api.Deps, scope codeScope, key, purpose, code string) errCode {
	code = strings.TrimSpace(code)
	if code == "" {
		return errCodeMissing
	}
	row, err := lastCode(ctx, d, scope, key, purpose)
	if err != nil || row == nil {
		return errCodeMissing
	}
	if time.Now().UTC().After(row.ExpiresAt) {
		_ = d.DB.WithContext(ctx).Exec(
			fmt.Sprintf(`UPDATE %s SET consumed_at = now() WHERE id = ?`, scope.table), row.ID).Error
		return errCodeExpired
	}
	if row.Attempts >= codeMaxTries {
		return errCodeWrong
	}
	// 先加计数再比对：这条记录在第 5 次之后作废。
	next := row.Attempts + 1
	if next >= codeMaxTries {
		_ = d.DB.WithContext(ctx).Exec(
			fmt.Sprintf(`UPDATE %s SET attempts = ?, consumed_at = now() WHERE id = ?`, scope.table),
			next, row.ID).Error
	} else {
		_ = d.DB.WithContext(ctx).Exec(
			fmt.Sprintf(`UPDATE %s SET attempts = ? WHERE id = ?`, scope.table), next, row.ID).Error
	}
	if !auth.CodeMatches(code, row.CodeHash) {
		return errCodeWrong
	}
	// 条件更新：并发下只有第一个成功消费，第二个拿到 0 行受影响。
	res := d.DB.WithContext(ctx).Exec(
		fmt.Sprintf(`UPDATE %s SET consumed_at = now() WHERE id = ? AND consumed_at IS NULL`, scope.table), row.ID)
	if res.Error != nil || res.RowsAffected == 0 {
		return errCodeWrong
	}
	return errCodeNone
}

// codeFailure 把校验失败翻译成信封错误。
func codeFailure(c *gin.Context, reason errCode) {
	switch reason {
	case errCodeMissing:
		httpx.Fail(c, httpx.BadRequest("code_missing", "请填写验证码"))
	case errCodeExpired:
		httpx.Fail(c, httpx.BadRequest("code_expired", "验证码已过期，请重新获取"))
	default:
		httpx.Fail(c, httpx.BadRequest("invalid_code", "验证码不正确"))
	}
}

/* ------------------------------------------------------------------ 登录 */

// loginWithCode 用邮箱验证码登录。
func loginWithCode(c *gin.Context, d api.Deps) {
	var in struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	st := loadAuthSettings(d, c)
	if !st.Passwordless {
		httpx.Fail(c, httpx.Forbidden("passwordless_disabled", "站点未开启验证码登录"))
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if err := user.ValidateEmail(email); err != nil {
		httpx.Fail(c, err)
		return
	}

	ctx := c.Request.Context()
	u, err := d.Users.GetByLogin(ctx, email)
	if err != nil && !errors.Is(err, user.ErrNotFound) {
		httpx.Fail(c, httpx.Internal("查询账号失败"))
		return
	}
	if u == nil {
		// 账号不存在也走一遍无意义的校验，让「有没有这个邮箱」在耗时上不可区分。
		auth.VerifyDummy(in.Code)
		httpx.Fail(c, httpx.BadRequest("invalid_code", "验证码不正确"))
		return
	}
	if reason := consumeCode(ctx, d, emailScope, email, codePurposeLo, in.Code); reason != errCodeNone {
		codeFailure(c, reason)
		return
	}
	if u.Status != "active" {
		httpx.Fail(c, httpx.Forbidden("account_disabled", "账号已被禁用"))
		return
	}
	now := time.Now().UTC()
	_ = d.DB.WithContext(ctx).Model(&user.User{}).Where("id = ?", u.ID).Update("last_login_at", now).Error
	if !completeLogin(c, d, u.ID) {
		return
	}
	httpx.OK(c, gin.H{"user": publicUser(u)}, "登录成功")
}
