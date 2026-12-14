// 作者侧电子签署：验证码 + IP/UA + 条款哈希留痕。
//
// 验证码复用站点已有的邮箱 / 短信验证码基础设施（冷却 60s、5 次尝试、一次性消费），
// 只是用途单独记为 contract_sign：登录码不会被拿来签合同，签合同的码也不占用登录额度。
package public

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/auth"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/middleware"
	"git.orabit.net/orabit/oranovel-api/internal/mailer"
	"git.orabit.net/orabit/oranovel-api/internal/signing"
)

// contractSignPurpose 是签约验证码的用途。
const contractSignPurpose = "contract_sign"

// signChannel 描述一次签署验证码走哪条通道、验哪张表。
type signChannel struct {
	scope  codeScope
	key    string
	method string
	kind   string
	target string
}

// resolveSignChannel 选择投递通道：优先短信（号码是更强的持有证明），
// 短信不可用时退回邮箱；两者都不可用则明确告知走人工签署，而不是静默失败。
func resolveSignChannel(c *gin.Context, d api.Deps, uid int64) (*signChannel, error) {
	ctx := c.Request.Context()
	u, err := d.Users.GetByID(ctx, uid)
	if err != nil || u == nil {
		return nil, httpx.Internal("读取账号失败")
	}
	if u.Phone != "" && smsReady(d, c) {
		return &signChannel{
			scope: phoneScope, key: u.Phone, method: signing.SignMethodSmsOTP,
			kind: "sms", target: maskPhone(u.Phone),
		}, nil
	}
	if u.Email != "" && mailReady(d, c) {
		email := strings.ToLower(u.Email)
		return &signChannel{
			scope: emailScope, key: email, method: signing.SignMethodEmailOTP,
			kind: "email", target: maskEmail(email),
		}, nil
	}
	return nil, httpx.New(http.StatusForbidden, "sign_code_unavailable",
		"账号未绑定手机号且站点未配置邮件服务，请联系客服人工签署", nil)
}

// maskPhone 只露出前三位与后四位：发送目标要可辨认，但完整号码不回到前端。
func maskPhone(p string) string {
	if len(p) < 7 {
		return p
	}
	return p[:3] + "****" + p[len(p)-4:]
}

// maskEmail 保留邮箱首字符与域名。
func maskEmail(e string) string {
	at := strings.Index(e, "@")
	if at <= 0 {
		return e
	}
	return e[:1] + "***" + e[at:]
}

// signContractTarget 读取合同并校验「属于当前作者 + 处于可签署状态」。
func signContractTarget(c *gin.Context, d api.Deps) (*signing.Service, int64, int64, bool) {
	svc := d.SigningService()
	if svc == nil {
		httpx.Fail(c, httpx.NotFound("签约功能未启用"))
		return nil, 0, 0, false
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.Fail(c, httpx.BadRequest("invalid_id", "合同编号无效"))
		return nil, 0, 0, false
	}
	uid := middleware.SessionUserID(c)
	contract, err := svc.GetByID(c.Request.Context(), id)
	if err != nil {
		httpx.Fail(c, err)
		return nil, 0, 0, false
	}
	// 不是自己的合同一律按「不存在」处理：泄露合同编号不该能探测别人的签约。
	if contract.AuthorID != uid {
		httpx.Fail(c, httpx.NotFound("合同不存在"))
		return nil, 0, 0, false
	}
	if contract.Status != signing.ContractPendingSign {
		httpx.Fail(c, httpx.Conflict("contract_not_signable", "当前状态不能签署"))
		return nil, 0, 0, false
	}
	return svc, id, uid, true
}

// sendContractSignCode 给当前账号的持有通道发签署验证码。
//
// POST /api/v1/user/studio/contracts/:id/sign/code
func sendContractSignCode(c *gin.Context, d api.Deps) {
	_, id, uid, ok := signContractTarget(c, d)
	if !ok {
		return
	}
	ch, err := resolveSignChannel(c, d, uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ctx := c.Request.Context()
	recent, err := lastCode(ctx, d, ch.scope, ch.key, contractSignPurpose)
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
	purgeExpiredCodes(ctx, d, ch.scope)

	code, hash, err := auth.NewEmailCode()
	if err != nil {
		httpx.Fail(c, httpx.Internal("生成验证码失败"))
		return
	}
	ip := truncate(c.ClientIP(), 64)
	if ch.kind == "sms" {
		ttl := time.Duration(smsCodeTTL(d, c)) * time.Minute
		if err := d.DB.WithContext(ctx).Exec(`
			INSERT INTO auth_phone_codes (purpose, phone, code_hash, expires_at, ip)
			VALUES (?, ?, ?, ?, ?)`,
			contractSignPurpose, ch.key, hash, time.Now().UTC().Add(ttl), ip).Error; err != nil {
			httpx.Fail(c, httpx.Internal("保存验证码失败"))
			return
		}
		// 投递失败不改接口结果：失败只记日志，避免成为「号码是否可用」的探针。
		if err := d.SMS.SendCode(ctx, ch.key, code); err != nil {
			d.Log.Warn("签约验证码短信发送失败", "phone", ch.target, "err", err)
		}
	} else {
		if err := d.DB.WithContext(ctx).Exec(`
			INSERT INTO auth_email_codes (purpose, email, code_hash, expires_at, ip)
			VALUES (?, ?, ?, ?, ?)`,
			contractSignPurpose, ch.key, hash, time.Now().UTC().Add(codeTTL), ip).Error; err != nil {
			httpx.Fail(c, httpx.Internal("保存验证码失败"))
			return
		}
		deliverSignCode(c, d, ch.key, code)
	}
	httpx.OK(c, gin.H{
		"sent": true, "cooldown": int(codeCooldown.Seconds()),
		"channel": ch.kind, "target": ch.target, "contract_id": id,
	}, "")
}

// deliverSignCode 发送签约验证码邮件。SMTP 未配置时开发环境写日志，生产只记警告。
func deliverSignCode(c *gin.Context, d api.Deps, email, code string) {
	ctx := c.Request.Context()
	if !mailReady(d, c) {
		if d.Config != nil && d.Config.IsDev() {
			d.Log.Info("开发模式：未配置 SMTP，签约验证码只写日志", "email", email, "code", code)
		}
		return
	}
	site := "本站"
	if d.Config != nil && d.Config.SiteName != "" {
		site = d.Config.SiteName
	}
	body := fmt.Sprintf("你正在签署《%s》的作者合同，验证码是 %s，%d 分钟内有效。\n\n"+
		"签署将留下你的账号、IP 与设备信息作为凭证。若非本人操作，请立即修改密码并联系客服。",
		site, code, int(codeTTL.Minutes()))
	if err := d.Mail.Send(ctx, mailer.Message{
		To:      []string{email},
		Subject: fmt.Sprintf("【%s】合同签署验证码 %s", site, code),
		Body:    body,
	}); err != nil {
		d.Log.Warn("签约验证码邮件发送失败", "email", email, "err", err)
	}
}

// signContractAsAuthor 校验验证码并完成作者签署。
//
// POST /api/v1/user/studio/contracts/:id/sign
//
// body: {code}
func signContractAsAuthor(c *gin.Context, d api.Deps) {
	var in struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	svc, id, uid, ok := signContractTarget(c, d)
	if !ok {
		return
	}
	ch, err := resolveSignChannel(c, d, uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ctx := c.Request.Context()
	if reason := consumeCode(ctx, d, ch.scope, ch.key, contractSignPurpose, in.Code); reason != errCodeNone {
		codeFailure(c, reason)
		return
	}
	// 证据：验证码通道 + 校验时间 + 合同引用的模板快照。正文哈希由服务层从
	// 合同行上取，不接受这里传入，避免「证据说 A、库里签的是 B」。
	contract, err := svc.GetByID(ctx, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	evidence, err := json.Marshal(map[string]any{
		"purpose":              contractSignPurpose,
		"channel":              ch.kind,
		"target":               ch.target,
		"code_verified_at":     time.Now().UTC().Format(time.RFC3339),
		"template_revision_id": contract.TemplateRevisionID,
		"template_version":     contract.TemplateVersion,
		"body_hash":            contract.BodyHash,
	})
	if err != nil {
		httpx.Fail(c, httpx.Internal("生成签署证据失败"))
		return
	}
	signed, err := svc.SignAsAuthor(ctx, id, uid, ch.method, evidence, c.ClientIP(), c.Request.UserAgent())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"contract": signed}, "签署完成，等待平台盖章")
}
