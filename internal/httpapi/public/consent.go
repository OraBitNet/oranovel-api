package public

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/api"
	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
	"git.orabit.net/orabit/oranovel-api/internal/legal"
	"git.orabit.net/orabit/oranovel-api/internal/user"
)

// 协议同意留痕与 OAuth 主动确认。
//
// 两个阶段必须分开：
//   - validate 只校验不消费，页面加载、刷新、用户勾选重试都可以反复调用；
//   - complete 是全链路唯一消费入口，且仅在 agreed == true 时执行。
//
// 若页面加载即消费，攻击者构造一个带凭证的 GET 让受害者浏览器访问，
// 就能烧掉受害者正在进行的授权流程（拒绝服务）。消费必须只发生在有副作用的 POST 上。

// consentTokenTTL 是同意凭证的有效期。与 OAuth state 同为 10 分钟：
// 用户看到协议摘要后通常几秒内就点了同意，超出这个时间说明流程已经中断。
const consentTokenTTL = 10 * time.Minute

const consentTokenPrefix = "oauth-consent:"

// oauthConsentPayload 是暂存在服务端的授权结果。
//
// 前端只拿到一个随机 token，身份字段全部由服务端持有：信任前端传来的
// provider_uid 等于把「登录成谁」的决定权交给了浏览器。
type oauthConsentPayload struct {
	Provider    string `json:"provider"`
	ProviderUID string `json:"provider_uid"`
	Nickname    string `json:"nickname"`
	AvatarURL   string `json:"avatar_url"`
	Email       string `json:"email"`
	Next        string `json:"next"`
	// Ref 是回调时读到的推广码。在回调阶段就定下来，避免用户在同意页
	// 停留期间 Cookie 被清掉导致归因静默丢失。
	Ref       string    `json:"ref"`
	CreatedAt time.Time `json:"created_at"`
}

func (p oauthConsentPayload) profile() *api.OAuthProfile {
	return &api.OAuthProfile{
		Provider: p.Provider, ProviderUID: p.ProviderUID,
		Nickname: p.Nickname, AvatarURL: p.AvatarURL, Email: p.Email,
	}
}

// newConsentToken 生成 256 bit 随机凭证。
func newConsentToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// stashConsentToken 保存授权结果并返回 token。
func stashConsentToken(c *gin.Context, d api.Deps, p oauthConsentPayload) (string, error) {
	if d.OAuthTokens == nil {
		return "", httpx.Internal("授权存储不可用")
	}
	token, err := newConsentToken()
	if err != nil {
		return "", httpx.Internal("生成授权凭证失败")
	}
	buf, err := json.Marshal(p)
	if err != nil {
		return "", httpx.Internal("保存授权结果失败")
	}
	if err := d.OAuthTokens.Set(c.Request.Context(), consentTokenPrefix+token, buf, consentTokenTTL); err != nil {
		return "", httpx.Internal("保存授权结果失败")
	}
	return token, nil
}

// peekConsentToken 只读不消费。
func peekConsentToken(c *gin.Context, d api.Deps, token string) (oauthConsentPayload, bool) {
	var p oauthConsentPayload
	if d.OAuthTokens == nil || token == "" || len(token) > 128 {
		return p, false
	}
	buf, ok := d.OAuthTokens.Peek(c.Request.Context(), consentTokenPrefix+token)
	if !ok {
		return p, false
	}
	if err := json.Unmarshal(buf, &p); err != nil {
		return p, false
	}
	return p, true
}

// takeConsentToken 原子取出并删除。
func takeConsentToken(c *gin.Context, d api.Deps, token string) (oauthConsentPayload, bool) {
	var p oauthConsentPayload
	if d.OAuthTokens == nil || token == "" || len(token) > 128 {
		return p, false
	}
	buf, ok := d.OAuthTokens.Take(c.Request.Context(), consentTokenPrefix+token)
	if !ok {
		return p, false
	}
	if err := json.Unmarshal(buf, &p); err != nil {
		return p, false
	}
	return p, true
}

// consentsFromLegal 按当前生效版本构造同意记录。
//
// 版本号与哈希一律取自内嵌清单，不接受前端传参：由客户端决定
// 「我同意的是哪一版」等于让被举证方自己填证据。
func consentsFromLegal(d api.Deps, source string, c *gin.Context) ([]user.ConsentInput, error) {
	if d.Legal == nil {
		return nil, httpx.New(503, "legal_unavailable", "协议文本暂不可用，请稍后重试", nil)
	}
	out := make([]user.ConsentInput, 0, 2)
	for _, key := range []string{legal.KeyTerms, legal.KeyPrivacy} {
		doc, ok := d.Legal.Document(key)
		if !ok {
			continue
		}
		out = append(out, user.ConsentInput{
			DocKey: key, DocVersion: doc.Version, DocumentHash: doc.Hash,
			Source: source, IP: c.ClientIP(), UA: c.Request.UserAgent(),
		})
	}
	if len(out) == 0 {
		return nil, httpx.New(503, "legal_unavailable", "协议文本暂不可用，请稍后重试", nil)
	}
	return out, nil
}

// legalSummary 返回协议摘要元信息，供同意页展示。
func legalSummary(d api.Deps) gin.H {
	out := gin.H{}
	if d.Legal == nil {
		return out
	}
	for _, key := range []string{legal.KeyTerms, legal.KeyPrivacy} {
		doc, ok := d.Legal.Document(key)
		if !ok {
			continue
		}
		out[key] = gin.H{
			"version":       doc.Version,
			"effective_at":  doc.EffectiveAt,
			"document_hash": doc.Hash,
		}
	}
	return out
}

type consentTokenReq struct {
	ConsentToken string `json:"consent_token"`
	// Provider 可选。传了就必须与凭证里的平台一致，防止把 A 平台的凭证
	// 用在 B 平台的同意页上。
	Provider string `json:"provider"`
}

// oauthConsentValidate 是非消费式预校验。
//
// 只读，绝不执行 Take / GETDEL：页面加载、刷新、勾选重试都要能反复调用。
func oauthConsentValidate(c *gin.Context, d api.Deps) {
	var in consentTokenReq
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	p, ok := peekConsentToken(c, d, strings.TrimSpace(in.ConsentToken))
	if !ok {
		httpx.Fail(c, httpx.New(422, "oauth_state_invalid", "授权已失效，请重新发起登录", nil))
		return
	}
	if want := strings.TrimSpace(in.Provider); want != "" && want != p.Provider {
		httpx.Fail(c, httpx.New(422, "oauth_state_invalid", "授权平台与当前页面不一致，请重新发起登录", nil))
		return
	}
	httpx.OK(c, gin.H{
		"provider": p.Provider,
		"nickname": p.Nickname,
		"email":    p.Email,
		"next":     p.Next,
		"legal":    legalSummary(d),
	}, "")
}

type oauthCompleteReq struct {
	ConsentToken string `json:"consent_token"`
	Agreed       bool   `json:"agreed"`
}

// oauthConsentComplete 是 OAuth 首次建号的唯一入口。
//
// 阶段一（Redis）：消费 consent_token，取得服务端保存的身份信息。
// 阶段二（PostgreSQL 单事务）：建号 + 写同意记录 + 建角色。
//
// 两套存储之间没有跨存储原子性：阶段二失败时 token 不恢复，用户需重新授权。
// 这是有意的取舍——宁可多一次授权往返，也不允许已消费的 token 被重放。
func oauthConsentComplete(c *gin.Context, d api.Deps) {
	var in oauthCompleteReq
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.BadRequest("invalid_payload", "参数错误"))
		return
	}
	if !in.Agreed {
		// 不消费 token：允许用户勾选后重试。
		httpx.Fail(c, httpx.Unprocessable("请先阅读并同意用户协议与隐私政策",
			map[string]any{"agreed": "必须同意后才能继续"}))
		return
	}
	if d.OAuth == nil {
		httpx.Fail(c, httpx.Forbidden("oauth_disabled", "第三方登录未启用"))
		return
	}
	consents, err := consentsFromLegal(d, "oauth", c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	p, ok := takeConsentToken(c, d, strings.TrimSpace(in.ConsentToken))
	if !ok {
		httpx.Fail(c, httpx.New(422, "oauth_state_invalid", "授权已失效，请重新发起登录", nil))
		return
	}
	ctx := c.Request.Context()
	prof := p.profile()
	u, err := createOAuthUser(c, d, prof, consents, p.Ref)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// 绑定失败时账号已存在但无绑定：用户重试登录会走「同邮箱已注册」分支
	// 自动绑定并登录，因此这里只报错、不回滚账号（回滚会把同意记录一起删掉）。
	if err := d.OAuth.Bind(ctx, d.DB, u.ID, prof); err != nil {
		httpx.Fail(c, httpx.Internal("账号已创建，但绑定第三方失败，请重新登录"))
		return
	}
	issueSession(c, d, u.ID)
	next := p.Next
	if next == "" {
		next = "/"
	}
	httpx.OK(c, gin.H{"user": publicUser(u), "redirect": next}, "注册成功")
}
