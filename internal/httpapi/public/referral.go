package public

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/affiliate"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 推广归因 Cookie。
//
// 为什么需要它：用户点开推广链接后往往不当场注册，而是先逛两页书库再回头
// 点注册。URL 上的 ?ref= 那时已经不在地址栏里了，没有 Cookie 就等于把这笔
// 归因白送给了「自然流量」。
//
// Path 用 /api 而不是 /：这个值只由服务端读取（/auth/register 和 OAuth 回调），
// 前端不需要看见它。Path 收窄到 /api 之后，页面请求与 CDN 边缘都不会带上它。
const referralCookie = "oranovel_ref"

// 推广码长度上限与数据库 referral_codes.code 的 8 位留出余量：
// 只做防御性截断，真实长度校验在 ResolvePromoter 里。
const referralCodeMax = 64

// registerReferral 挂载推广归因探针。
//
// 这是一个「用户看不见的写接口」：落地页带着 ?ref= 打开时，前端调它把码落到
// Cookie 里。不做重定向、不返回页面（API 侧不出 HTML），只回一句 204。
func registerReferral(g *gin.RouterGroup, d api.Deps) {
	g.POST("/auth/referral", func(c *gin.Context) { captureReferral(c, d) })
}

// captureReferral 记录一次推广点击。
//
// 归因口径是首次点击（与 payment/affiliate/attribution 的默认值一致）：
// 已经有 Cookie 时不覆盖。后到的码想改归属会让人凭一个链接就抢走别人的
// 长期佣金，这比「少记一次」贵得多。
func captureReferral(c *gin.Context, d api.Deps) {
	var in struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	code := normalizeReferralCode(in.Code)
	if code == "" {
		// 空码按「无事发生」处理：前端可能在每个落地页都调一次，
		// 没有 ref 的那些不该在日志里刷 400。
		c.Status(http.StatusNoContent)
		return
	}
	// 无效码不落 Cookie：存一个解析不出推广人的码，注册时仍然会被忽略，
	// 反而让人以为归因成功了。
	if d.Affiliate == nil {
		c.Status(http.StatusNoContent)
		return
	}
	if _, err := d.Affiliate.ResolvePromoter(c.Request.Context(), code); err != nil {
		if err != affiliate.ErrInvalidCode {
			d.Log.Warn("推广码校验失败", "code", code, "err", err)
		}
		c.Status(http.StatusNoContent)
		return
	}
	if existing, err := c.Cookie(referralCookie); err == nil && normalizeReferralCode(existing) != "" {
		// 已有归属，保持首触不变。
		c.Status(http.StatusNoContent)
		return
	}
	d.Config.SetCookie(c, referralCookie, code, int(referralCookieTTL(d, c).Seconds()), "/api", true)
	c.Status(http.StatusNoContent)
}

// normalizeReferralCode 统一推广码口径：小写、去空白、按上限截断。
//
// 推广码字母表本来就是小写（affiliate.codeAlphabet），这里做小写归一化
// 让手工转发的 "ABC12345" 也能命中。
func normalizeReferralCode(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if len(v) > referralCodeMax {
		v = v[:referralCodeMax]
	}
	return v
}

// referralCookieTTL 读「推广 Cookie 有效期（天）」，缺省 30 天。
//
// 这一项在支付设置里早就存在但一直没有读取点；让 Cookie 与它对上，
// 后台改完有效期之后新点击立刻按新口径记录。
func referralCookieTTL(d api.Deps, c *gin.Context) time.Duration {
	days := 30
	if d.Setting != nil {
		if v := d.Setting.Get(c.Request.Context(), "payment", "affiliate", "cookie_days", int64(30)); v != nil {
			switch n := v.(type) {
			case int64:
				days = int(n)
			case int:
				days = n
			}
		}
	}
	if days <= 0 {
		days = 30
	}
	return time.Duration(days) * 24 * time.Hour
}

// referralFromRequest 按固定优先级取推广码：请求体 > Cookie。
//
// URL 上的 ?ref= 由前端先落 Cookie 再提交，所以服务端只认这两个来源。
// 管理端把「注册页推广码」设成 hidden 时，请求体里的值一律忽略——隐藏了
// 输入框却仍然接受手填的值，等于给刷单留了一个看不见的入口。
func referralFromRequest(c *gin.Context, st authSettings, bodyRef string) string {
	if !st.Referral {
		return ""
	}
	if st.RegisterField != "hidden" {
		if code := normalizeReferralCode(bodyRef); code != "" {
			return code
		}
	}
	if raw, err := c.Cookie(referralCookie); err == nil {
		return normalizeReferralCode(raw)
	}
	return ""
}

// validateReferral 在建号之前校验推广码，避免「账号已建、归因才发现无效」。
//
// required 模式下无效码直接拒绝注册：管理员把推广码设成必填就是要拦人，
// 这时静默放行会让「必填」变成一句谎话。
func validateReferral(c *gin.Context, d api.Deps, st authSettings, code string) error {
	if !st.Referral || st.RegisterField != "required" {
		return nil
	}
	if code == "" {
		return httpx.BadRequest("referral_required", "请填写推广码")
	}
	if d.Affiliate == nil {
		return nil
	}
	if _, err := d.Affiliate.ResolvePromoter(c.Request.Context(), code); err != nil {
		if err == affiliate.ErrInvalidCode {
			return httpx.BadRequest("invalid_referral", "推广码无效或已停用")
		}
		// 查库失败不能当成「码无效」：把基础设施故障翻译成用户错误，
		// 会让所有人以为自己的推广码坏了。原样上抛，由 httpx 记 5xx。
		return err
	}
	return nil
}

// bindReferral 注册成功后绑定归因关系（失败不阻塞注册）。
func bindReferral(c *gin.Context, d api.Deps, userID int64, code string) {
	if code == "" || d.Affiliate == nil {
		return
	}
	if err := d.Affiliate.BindOnRegister(c.Request.Context(), userID, code, c.ClientIP()); err != nil && err != affiliate.ErrInvalidCode {
		d.Log.Warn("推广绑定失败", "user", userID, "ref", code, "err", err)
	}
}
