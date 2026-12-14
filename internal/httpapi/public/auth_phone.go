package public

import (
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
	"git.orabit.net/orabit/oranovel-api/internal/user"
)

// 手机号验证码的用途。四者在库里各自一条码，互不拖累。
const (
	smsPurposeLogin    = "login"
	smsPurposeRegister = "register"
	smsPurposeBind     = "bind"
	// smsPurposeChange 只发给「当前已绑定的号码」，用于换绑时的旧号确认与解绑确认。
	// 它不能由客户端在通用发码口指定，只能走 /me/phone/code/current。
	smsPurposeChange = "change"
)

// registerPhoneAuth 挂载手机号验证码登录、绑定、换绑与解绑。
//
// 发码按 IP 限流 10 次/小时：短信有真实成本，比邮箱更怕被脚本刷。
// 绑定接口另开一个桶，避免「登录发码」把「绑定发码」的额度吃光。
func registerPhoneAuth(g *gin.RouterGroup, d api.Deps) {
	sendMW := middleware.RateLimit(d.Redis, "auth_sms", 10, time.Hour)
	bindMW := middleware.RateLimit(d.Redis, "auth_sms_bind", 10, time.Hour)
	g.POST("/auth/sms/code", sendMW, func(c *gin.Context) { sendPhoneCode(c, d, "") })
	g.POST("/auth/sms/code/login", sendMW, func(c *gin.Context) { loginWithPhoneCode(c, d) })
	g.POST("/me/phone/code", middleware.RequireSession(), bindMW, func(c *gin.Context) {
		sendPhoneCode(c, d, smsPurposeBind)
	})
	// 给当前号码发码：换绑的旧号确认与解绑共用。号码由服务端读库，
	// 客户端无法指定，因此这条码永远只会发到账号自己绑定的号码上。
	g.POST("/me/phone/code/current", middleware.RequireSession(), bindMW, func(c *gin.Context) {
		sendCurrentPhoneCode(c, d)
	})
	g.POST("/me/phone", middleware.RequireSession(), func(c *gin.Context) { bindPhone(c, d) })
	// 解绑要验证当前号码。用 POST 而不是 DELETE：DELETE 带 JSON body
	// 在代理与客户端上并不可靠，而这里必须把验证码传上来。
	g.POST("/me/phone/unbind", middleware.RequireSession(), func(c *gin.Context) { unbindPhone(c, d) })
}

// sendPhoneCode 发送一次性短信验证码。
//
// 与邮箱一样：无论手机号是否存在、是否投递成功，都返回 sent:true，
// 否则这个接口就成了「哪些手机号注册过」的批量探测器。
func sendPhoneCode(c *gin.Context, d api.Deps, fixedPurpose string) {
	var in struct {
		Phone   string `json:"phone"`
		Purpose string `json:"purpose"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	purpose := strings.TrimSpace(in.Purpose)
	if fixedPurpose != "" {
		purpose = fixedPurpose
	}
	if purpose == "" {
		purpose = smsPurposeLogin
	}
	switch purpose {
	case smsPurposeLogin, smsPurposeRegister:
	case smsPurposeBind:
		// 「绑定」必须有会话：只有 /me/phone/code 会带着 fixedPurpose 走到这里。
		// 匿名请求在公开发码口指定 bind 一律拒绝，否则等于给任意号码发码。
		if fixedPurpose != smsPurposeBind {
			httpx.Fail(c, httpx.BadRequest("invalid_purpose", "验证用途无效"))
			return
		}
	default:
		httpx.Fail(c, httpx.BadRequest("invalid_purpose", "验证用途无效"))
		return
	}

	if !smsReady(d, c) {
		httpx.Fail(c, httpx.Forbidden("sms_disabled", "站点未开启短信服务"))
		return
	}
	st := loadAuthSettings(d, c)
	switch purpose {
	case smsPurposeLogin:
		// 手机号登录必须同时满足「免密登录」与「允许手机号登录」两个开关。
		if !st.Passwordless || !st.PhoneLogin {
			httpx.Fail(c, httpx.Forbidden("passwordless_disabled", "站点未开启手机号登录"))
			return
		}
	case smsPurposeRegister:
		if !st.RegistrationEnabled {
			httpx.Fail(c, httpx.Forbidden("registration_closed", "站点已关闭注册"))
			return
		}
		if st.Verify != "phone" {
			httpx.Fail(c, httpx.Forbidden("registration_verify_not_phone", "站点注册未启用手机验证"))
			return
		}
	}

	phone := strings.TrimSpace(in.Phone)
	if !user.IsPhoneNumber(phone) {
		httpx.Fail(c, httpx.BadRequest("invalid_phone", "手机号格式无效"))
		return
	}
	// 绑定前先查占用：给别人的手机号发一条永远用不上的短信没有意义。
	if purpose == smsPurposeBind {
		uid := middleware.SessionUserID(c)
		cur, err := d.Users.GetByID(c.Request.Context(), uid)
		if err != nil || cur == nil {
			httpx.Fail(c, httpx.Internal("读取账号失败"))
			return
		}
		// 新号与当前号相同时直接拒绝：换绑必须是另一个号码。
		if cur.Phone != "" && cur.Phone == phone {
			httpx.Fail(c, httpx.BadRequest("phone_unchanged", "新手机号与当前手机号相同"))
			return
		}
		if u, err := d.Users.GetByPhone(c.Request.Context(), phone); err == nil && u != nil && u.ID != uid {
			httpx.Fail(c, httpx.Conflict("phone_taken", "该手机号已被其他账号使用"))
			return
		}
	}

	issuePhoneCode(c, d, phone, purpose)
}

// sendCurrentPhoneCode 给当前已绑定的号码发确认码。
//
// 换绑的旧号验证与解绑共用这一个入口：号码取自会话对应的账号，
// 客户端不传号码，也就不可能把码发到别人手机上。
func sendCurrentPhoneCode(c *gin.Context, d api.Deps) {
	if !smsReady(d, c) {
		httpx.Fail(c, httpx.Forbidden("sms_disabled", "站点未开启短信服务"))
		return
	}
	uid := middleware.SessionUserID(c)
	cur, err := d.Users.GetByID(c.Request.Context(), uid)
	if err != nil || cur == nil {
		httpx.Fail(c, httpx.Internal("读取账号失败"))
		return
	}
	if cur.Phone == "" {
		httpx.Fail(c, httpx.BadRequest("phone_missing", "当前未绑定手机号"))
		return
	}
	issuePhoneCode(c, d, cur.Phone, smsPurposeChange)
}

// issuePhoneCode 生成并投递一条验证码。
//
// 冷却、过期清理、入库与投递对登录、注册、绑定、换绑完全一致，因此收在一处：
// 三个入口共用同一套「60 秒冷却 + 5 次尝试」的口径。
func issuePhoneCode(c *gin.Context, d api.Deps, phone, purpose string) {
	ctx := c.Request.Context()
	// 冷却按「手机号 + 用途」判定：不同用途各有一条独立的码，不该互相拖累。
	recent, err := lastCode(ctx, d, phoneScope, phone, purpose)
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

	purgeExpiredCodes(ctx, d, phoneScope)

	code, hash, err := auth.NewEmailCode()
	if err != nil {
		httpx.Fail(c, httpx.Internal("生成验证码失败"))
		return
	}
	ttl := time.Duration(smsCodeTTL(d, c)) * time.Minute
	expires := time.Now().UTC().Add(ttl)
	if err := d.DB.WithContext(ctx).Exec(`
		INSERT INTO auth_phone_codes (purpose, phone, code_hash, expires_at, ip)
		VALUES (?, ?, ?, ?, ?)`,
		purpose, phone, hash, expires, truncate(c.ClientIP(), 64)).Error; err != nil {
		httpx.Fail(c, httpx.Internal("保存验证码失败"))
		return
	}

	// 投递失败不改接口结果：对调用方永远说「已发送」，失败只记日志。
	if err := d.SMS.SendCode(ctx, phone, code); err != nil {
		d.Log.Warn("短信验证码发送失败", "phone", phone, "purpose", purpose, "err", err)
	}
	httpx.OK(c, gin.H{"sent": true, "cooldown": int(codeCooldown.Seconds())}, "")
}

// loginWithPhoneCode 用手机号验证码登录。
func loginWithPhoneCode(c *gin.Context, d api.Deps) {
	var in struct {
		Phone string `json:"phone"`
		Code  string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	st := loadAuthSettings(d, c)
	if !st.Passwordless || !st.PhoneLogin {
		httpx.Fail(c, httpx.Forbidden("passwordless_disabled", "站点未开启手机号登录"))
		return
	}
	phone := strings.TrimSpace(in.Phone)
	if !user.IsPhoneNumber(phone) {
		httpx.Fail(c, httpx.BadRequest("invalid_phone", "手机号格式无效"))
		return
	}

	ctx := c.Request.Context()
	u, err := d.Users.GetByPhone(ctx, phone)
	if err != nil && !errors.Is(err, user.ErrNotFound) {
		httpx.Fail(c, httpx.Internal("查询账号失败"))
		return
	}
	if u == nil {
		// 账号不存在也走一遍无意义的校验，让「有没有这个手机号」在耗时上不可区分。
		auth.VerifyDummy(in.Code)
		httpx.Fail(c, httpx.BadRequest("invalid_code", "验证码不正确"))
		return
	}
	if reason := consumeCode(ctx, d, phoneScope, phone, smsPurposeLogin, in.Code); reason != errCodeNone {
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

// bindPhone 绑定或换绑手机号。
//
// 首次绑定只验证新号码：会话已经证明身份，新号还没绑过，没有旧号可验。
// 换绑则必须同时提交旧号验证码（/me/phone/code/current 发出）与新号验证码，
// 否则一个被盗的会话就能把手机号静默换成攻击者的号码，并在之后用它登录。
func bindPhone(c *gin.Context, d api.Deps) {
	var in struct {
		Phone   string `json:"phone"`
		Code    string `json:"code"`
		OldCode string `json:"old_code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if !smsReady(d, c) {
		httpx.Fail(c, httpx.Forbidden("sms_disabled", "站点未开启短信服务"))
		return
	}
	phone := strings.TrimSpace(in.Phone)
	if !user.IsPhoneNumber(phone) {
		httpx.Fail(c, httpx.BadRequest("invalid_phone", "手机号格式无效"))
		return
	}
	uid := middleware.SessionUserID(c)
	ctx := c.Request.Context()
	cur, err := d.Users.GetByID(ctx, uid)
	if err != nil || cur == nil {
		httpx.Fail(c, httpx.Internal("读取账号失败"))
		return
	}
	if cur.Phone != "" && cur.Phone == phone {
		httpx.Fail(c, httpx.BadRequest("phone_unchanged", "新手机号与当前手机号相同"))
		return
	}
	changing := cur.Phone != ""
	if changing && strings.TrimSpace(in.OldCode) == "" {
		httpx.Fail(c, httpx.BadRequest("old_code_required", "请先验证当前手机号"))
		return
	}
	if u, err := d.Users.GetByPhone(ctx, phone); err == nil && u != nil && u.ID != uid {
		httpx.Fail(c, httpx.Conflict("phone_taken", "该手机号已被其他账号使用"))
		return
	}
	// 先消费新号码，再消费旧号码：这样旧号码输错时只作废刚发的新号码，
	// 用户退回第一步重发旧号码即可，不会把两步都拖垮。
	if reason := consumeCode(ctx, d, phoneScope, phone, smsPurposeBind, in.Code); reason != errCodeNone {
		codeFailure(c, reason)
		return
	}
	if changing {
		if reason := consumeCode(ctx, d, phoneScope, cur.Phone, smsPurposeChange, strings.TrimSpace(in.OldCode)); reason != errCodeNone {
			oldCodeFailure(c, reason)
			return
		}
	}
	if err := d.Users.SetPhone(ctx, uid, phone); err != nil {
		httpx.Fail(c, err)
		return
	}
	u, err := d.Users.GetByID(ctx, uid)
	if err != nil || u == nil {
		httpx.Fail(c, httpx.Internal("读取账号失败"))
		return
	}
	message := "手机号已绑定"
	if changing {
		message = "手机号已更换"
	}
	httpx.OK(c, gin.H{"user": publicUser(u)}, message)
}

// unbindPhone 解绑手机号。
//
// 手机号是登录凭据之一，解绑前必须证明自己仍然持有这个号码：
// 只凭会话的话，被盗的会话可以把手机号摘掉，原主人也就失去了这条找回路径。
func unbindPhone(c *gin.Context, d api.Deps) {
	var in struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if !smsReady(d, c) {
		httpx.Fail(c, httpx.Forbidden("sms_disabled", "站点未开启短信服务"))
		return
	}
	uid := middleware.SessionUserID(c)
	ctx := c.Request.Context()
	cur, err := d.Users.GetByID(ctx, uid)
	if err != nil || cur == nil {
		httpx.Fail(c, httpx.Internal("读取账号失败"))
		return
	}
	if cur.Phone == "" {
		httpx.Fail(c, httpx.BadRequest("phone_missing", "当前未绑定手机号"))
		return
	}
	if reason := consumeCode(ctx, d, phoneScope, cur.Phone, smsPurposeChange, in.Code); reason != errCodeNone {
		codeFailure(c, reason)
		return
	}
	if err := d.Users.ClearPhone(ctx, uid); err != nil {
		httpx.Fail(c, httpx.Internal("解绑手机号失败"))
		return
	}
	httpx.OK(c, gin.H{"unbound": true}, "手机号已解绑")
}

// oldCodeFailure 把「当前号码验证码」的失败翻译成独立错误码。
//
// 与 codeFailure 分开是给前端用的：它据此判断「是旧号那一关没过」，
// 退回换绑的第一步，而不是停在新号码那一步。
func oldCodeFailure(c *gin.Context, reason errCode) {
	switch reason {
	case errCodeMissing:
		httpx.Fail(c, httpx.BadRequest("old_code_missing", "请填写当前手机号的验证码"))
	case errCodeExpired:
		httpx.Fail(c, httpx.BadRequest("old_code_expired", "当前手机号的验证码已过期，请重新获取"))
	default:
		httpx.Fail(c, httpx.BadRequest("old_code_invalid", "当前手机号的验证码不正确"))
	}
}
