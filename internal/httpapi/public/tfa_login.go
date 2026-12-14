package public

import (
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// 登录时的两步验证关卡。
//
// 密码（或验证码）通过后先不签发会话，而是发一张一次性票据放到 Redis：
// 票据里只有 user id，原始会话 token 仍然要等动态码正确才生成。这样
// 「知道密码但拿不到验证器」的人，始终拿不到任何可持续的凭据。

const (
	tfaTicketPrefix = "tfa_login:"
	tfaTicketTTL    = 5 * time.Minute
	// tfaMaxAttempts 之后票据作废，必须重新走一遍账号密码。
	tfaMaxAttempts = 5
)

// startTFAChallenge 生成票据并写入 Redis；Redis 不可用时返回空串。
func startTFAChallenge(c *gin.Context, d api.Deps, userID int64) string {
	if d.Redis == nil || userID <= 0 {
		return ""
	}
	raw, _ := auth.NewRefreshToken()
	if err := d.Redis.Set(c.Request.Context(), tfaTicketPrefix+raw, userID, tfaTicketTTL).Err(); err != nil {
		return ""
	}
	return raw
}

// completeLogin 在凭据校验通过后决定下一步。
//
// 返回 false 表示已经写好响应（要求两步验证或出错），调用方必须立即 return。
func completeLogin(c *gin.Context, d api.Deps, userID int64) bool {
	if d.Users != nil && d.Users.TFAEnabled(c.Request.Context(), userID) {
		ticket := startTFAChallenge(c, d, userID)
		if ticket == "" {
			httpx.Fail(c, httpx.Internal("两步验证暂不可用，请稍后重试"))
			return false
		}
		httpx.OK(c, gin.H{"tfa_required": true, "ticket": ticket}, "请输入两步验证码")
		return false
	}
	issueSession(c, d, userID)
	return true
}

// tfaChallengeRedirect 给 OAuth / 第三方回调用的跳转地址。
//
// 这些路径最终是 302 而不是 JSON，所以票据放在查询串里带回去，由登录页
// 接住并显示验证码输入。
func tfaChallengeRedirect(c *gin.Context, d api.Deps, userID int64, next string) string {
	ticket := startTFAChallenge(c, d, userID)
	if ticket == "" {
		return loginRedirect(c, d, next, "tfa_unavailable")
	}
	return frontendURL(d) + "/sign?tfa=" + url.QueryEscape(ticket) + "&next=" + url.QueryEscape(next)
}

// publicTFAVerify 校验票据与动态码，通过后签发会话。
//
// POST /api/v1/user/auth/tfa  {ticket, code}
func publicTFAVerify(c *gin.Context, d api.Deps) {
	var in struct {
		Ticket string `json:"ticket"`
		Code   string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if d.Redis == nil || d.Users == nil {
		httpx.Fail(c, httpx.Internal("两步验证暂不可用，请稍后重试"))
		return
	}
	ctx := c.Request.Context()
	key := tfaTicketPrefix + strings.TrimSpace(in.Ticket)
	uid, err := d.Redis.Get(ctx, key).Int64()
	if err != nil || uid <= 0 {
		httpx.Fail(c, httpx.Unauthorized("验证已过期，请重新登录"))
		return
	}

	ok, err := d.Users.CheckTFACode(ctx, uid, in.Code)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if !ok {
		tries, _ := d.Redis.Incr(ctx, key+":try").Result()
		if tries == 1 {
			d.Redis.Expire(ctx, key+":try", tfaTicketTTL)
		}
		if tries >= tfaMaxAttempts {
			d.Redis.Del(ctx, key, key+":try")
			httpx.Fail(c, httpx.TooMany("尝试次数过多，请重新登录"))
			return
		}
		httpx.Fail(c, httpx.BadRequest("tfa_code_invalid", "验证码不正确"))
		return
	}

	d.Redis.Del(ctx, key, key+":try")
	u, err := d.Users.GetByID(ctx, uid)
	if err != nil {
		httpx.Fail(c, httpx.Unauthorized("账号不存在"))
		return
	}
	if u.Status != "active" {
		httpx.Fail(c, httpx.Forbidden("account_disabled", "账号已被禁用"))
		return
	}
	issueSession(c, d, uid)
	httpx.OK(c, gin.H{"user": publicUser(u)}, "登录成功")
}
