package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gorm.io/gorm"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// OAuthService 是第三方登录。
//
// 只做三件事：拼授权地址、用 code 换 token 并读用户资料、把外部账号绑定到
// 本站账号。会话的签发仍由 public 包负责，这里不碰 Cookie。
//
// state 与 PKCE 的 verifier 放 Redis（与 passkey 共用同一份存储抽象），
// 不塞进 Cookie：至少要跨一次第三方跳转，Cookie 有过期与路径的额外约束。
type OAuthService struct {
	store challengeStore
	cfgFn func(ctx context.Context) OAuthProviders
}

// OAuthProviders 是运行时配置（后台改完立即生效）。
type OAuthProviders struct {
	GitHub *OAuthProvider
	Gitee  *OAuthProvider
	Google *OAuthProvider
	QQ     *OAuthProvider
	// RedirectBase 是回调地址的前缀，例如 https://api.example.com。
	RedirectBase string
}

// OAuthProvider 是一个平台的客户端凭据。
type OAuthProvider struct {
	Enabled      bool
	ClientID     string
	ClientSecret string
}

// Configured 判断这个平台是否可用。
func (p *OAuthProvider) Configured() bool {
	return p != nil && p.Enabled && p.ClientID != "" && p.ClientSecret != ""
}

// OAuthProfile 是从第三方读回的账号资料。
type OAuthProfile struct {
	Provider    string
	ProviderUID string
	Nickname    string
	AvatarURL   string
	Email       string
	// BindUserID > 0 表示这次授权来自「已登录用户绑定第三方」，回调据此
	// 把资料绑到该用户，而不是按绑定记录签发会话。0 表示普通登录。
	BindUserID int64
}

// 支持的平台名，与设置表里的键一致。
const (
	OAuthGitHub = "github"
	OAuthGitee  = "gitee"
	OAuthGoogle = "google"
	OAuthQQ     = "qq"
)

// NewOAuthService 构造第三方登录服务。
func NewOAuthService(store challengeStore, cfg func(ctx context.Context) OAuthProviders) *OAuthService {
	return &OAuthService{store: store, cfgFn: cfg}
}

// Enabled 返回当前可用的平台列表，供 options 接口报告。
func (s *OAuthService) Enabled(ctx context.Context) []string {
	if s == nil || s.cfgFn == nil {
		return nil
	}
	cfg := s.cfgFn(ctx)
	out := make([]string, 0, 4)
	for name, p := range map[string]*OAuthProvider{
		OAuthGitHub: cfg.GitHub, OAuthGitee: cfg.Gitee,
		OAuthGoogle: cfg.Google, OAuthQQ: cfg.QQ,
	} {
		if p.Configured() {
			out = append(out, name)
		}
	}
	return out
}

// provider 取出某个平台的配置与端点。
func (s *OAuthService) provider(ctx context.Context, name string) (*OAuthProvider, *oauth2.Config, error) {
	if s == nil || s.cfgFn == nil {
		return nil, nil, httpx.Forbidden("oauth_disabled", "第三方登录未启用")
	}
	cfg := s.cfgFn(ctx)
	var p *OAuthProvider
	var endpoint oauth2.Endpoint
	var scopes []string
	switch name {
	case OAuthGitHub:
		p, endpoint, scopes = cfg.GitHub, github.Endpoint, []string{"read:user", "user:email"}
	case OAuthGitee:
		p = cfg.Gitee
		endpoint = oauth2.Endpoint{
			AuthURL:  "https://gitee.com/oauth/authorize",
			TokenURL: "https://gitee.com/oauth/token",
		}
		scopes = []string{"user_info"}
	case OAuthGoogle:
		p = cfg.Google
		endpoint = oauth2.Endpoint{
			AuthURL:  "https://accounts.google.com/o/oauth2/v2/auth",
			TokenURL: "https://oauth2.googleapis.com/token",
		}
		scopes = []string{"openid", "email", "profile"}
	case OAuthQQ:
		p = cfg.QQ
		endpoint = oauth2.Endpoint{
			AuthURL:  "https://graph.qq.com/oauth2.0/authorize",
			TokenURL: "https://graph.qq.com/oauth2.0/token",
		}
		scopes = []string{"get_user_info"}
	default:
		return nil, nil, httpx.BadRequest("unknown_provider", "不支持的登录方式")
	}
	if !p.Configured() {
		return nil, nil, httpx.Forbidden("oauth_disabled", "该登录方式未启用")
	}
	// 回调必须打在本 API 上：它要校验 state 并签发会话 Cookie。
	// RedirectBase 为空时不能回退到前端域——那会拼出一个必然 404 的地址，
	// 用户会在第三方授权页看到「redirect_uri 不匹配」。
	base := strings.TrimRight(cfg.RedirectBase, "/")
	redirect := ""
	if base != "" {
		redirect = base + "/api/v1/user/auth/oauth/" + name + "/callback"
	}
	cfg2 := &oauth2.Config{
		ClientID:     p.ClientID,
		ClientSecret: p.ClientSecret,
		Endpoint:     endpoint,
		Scopes:       scopes,
		RedirectURL:  redirect,
	}
	return p, cfg2, nil
}

// Begin 生成授权地址与 state。
//
// bindUserID > 0 表示这是「已登录用户绑定第三方」而不是「登录」：回调据此
// 把第三方账号绑到指定用户，而不是按 FindBinding 的结果签发会话。
// bindUserID <= 0 时行为与纯登录完全一致。
func (s *OAuthService) Begin(ctx context.Context, name, next string, bindUserID int64) (string, error) {
	if s == nil {
		return "", httpx.Forbidden("oauth_disabled", "第三方登录未启用")
	}
	_, conf, err := s.provider(ctx, name)
	if err != nil {
		return "", err
	}
	state := randomHex(16)
	verifier := oauth2.GenerateVerifier()
	payload, _ := json.Marshal(map[string]any{"next": safeNextPath(next), "verifier": verifier, "bind": bindUserID})
	if err := s.store.Set(ctx, "oauth:"+state, payload, 10*time.Minute); err != nil {
		return "", httpx.Internal("保存登录状态失败")
	}
	return conf.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier)), nil
}

// Complete 用回调里的 code 换取资料。返回规范化的 next 目标。
func (s *OAuthService) Complete(ctx context.Context, name, state, code string) (*OAuthProfile, string, error) {
	if s == nil {
		return nil, "", httpx.Forbidden("oauth_disabled", "第三方登录未启用")
	}
	if state == "" || code == "" {
		return nil, "", httpx.BadRequest("invalid_callback", "回调参数不完整")
	}
	buf, ok := s.store.Take(ctx, "oauth:"+state)
	if !ok {
		return nil, "", httpx.BadRequest("oauth_state", "登录状态已过期，请重试")
	}
	var saved struct {
		Next     string `json:"next"`
		Verifier string `json:"verifier"`
		Bind     int64  `json:"bind"`
	}
	_ = json.Unmarshal(buf, &saved)

	_, conf, err := s.provider(ctx, name)
	if err != nil {
		return nil, "", err
	}
	tok, err := conf.Exchange(ctx, code, oauth2.VerifierOption(saved.Verifier))
	if err != nil {
		return nil, "", httpx.BadRequest("oauth_exchange", "第三方授权失败，请重试")
	}
	prof, err := s.fetchProfile(ctx, name, conf, tok)
	if err != nil {
		return nil, "", err
	}
	prof.BindUserID = saved.Bind
	return prof, saved.Next, nil
}

// fetchProfile 按平台读取用户资料。
func (s *OAuthService) fetchProfile(ctx context.Context, name string, conf *oauth2.Config, tok *oauth2.Token) (*OAuthProfile, error) {
	client := conf.Client(ctx, tok)
	switch name {
	case OAuthGitHub:
		var u struct {
			ID        int64  `json:"id"`
			Login     string `json:"login"`
			Name      string `json:"name"`
			Email     string `json:"email"`
			AvatarURL string `json:"avatar_url"`
		}
		if err := getJSON(ctx, client, "https://api.github.com/user", &u); err != nil {
			return nil, err
		}
		if u.ID == 0 {
			return nil, httpx.BadRequest("oauth_profile", "无法读取 GitHub 账号")
		}
		email := u.Email
		if email == "" {
			// GitHub 的 /user 在用户开启「邮箱私密」时是空的，要单独问一次。
			var emails []struct {
				Email    string `json:"email"`
				Primary  bool   `json:"primary"`
				Verified bool   `json:"verified"`
			}
			if err := getJSON(ctx, client, "https://api.github.com/user/emails", &emails); err == nil {
				for _, e := range emails {
					if e.Primary && e.Verified {
						email = e.Email
						break
					}
				}
			}
		}
		nick := u.Name
		if nick == "" {
			nick = u.Login
		}
		return &OAuthProfile{
			Provider: name, ProviderUID: fmt.Sprint(u.ID),
			Nickname: nick, AvatarURL: u.AvatarURL, Email: strings.ToLower(email),
		}, nil

	case OAuthGitee:
		var u struct {
			ID        int64  `json:"id"`
			Name      string `json:"name"`
			Login     string `json:"login"`
			Email     string `json:"email"`
			AvatarURL string `json:"avatar_url"`
		}
		if err := getJSON(ctx, client, "https://gitee.com/api/v5/user", &u); err != nil {
			return nil, err
		}
		if u.ID == 0 {
			return nil, httpx.BadRequest("oauth_profile", "无法读取 Gitee 账号")
		}
		nick := u.Name
		if nick == "" {
			nick = u.Login
		}
		return &OAuthProfile{
			Provider: name, ProviderUID: fmt.Sprint(u.ID),
			Nickname: nick, AvatarURL: u.AvatarURL, Email: strings.ToLower(u.Email),
		}, nil

	case OAuthGoogle:
		var u struct {
			Sub     string `json:"sub"`
			Name    string `json:"name"`
			Email   string `json:"email"`
			Picture string `json:"picture"`
		}
		if err := getJSON(ctx, client, "https://openidconnect.googleapis.com/v1/userinfo", &u); err != nil {
			return nil, err
		}
		if u.Sub == "" {
			return nil, httpx.BadRequest("oauth_profile", "无法读取 Google 账号")
		}
		return &OAuthProfile{
			Provider: name, ProviderUID: u.Sub,
			Nickname: u.Name, AvatarURL: u.Picture, Email: strings.ToLower(u.Email),
		}, nil

	case OAuthQQ:
		// QQ 的 openid 需要单独一次调用；oauth2 库只能拿到 access_token。
		// client_id 从配置里取：它不受 oauth2.Config 影响，而 token 的 Extra
		// 里也没有它（QQ 不回传），用类型断言会 panic。
		endpoint := "https://graph.qq.com/oauth2.0/me?access_token=" + url.QueryEscape(tok.AccessToken)
		resp, err := client.Get(endpoint)
		if err != nil {
			return nil, httpx.BadRequest("oauth_profile", "无法读取 QQ 账号")
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var me struct {
			OpenID string `json:"openid"`
		}
		if err := unmarshalQQJSON(raw, &me); err != nil || me.OpenID == "" {
			return nil, httpx.BadRequest("oauth_profile", "无法读取 QQ 账号")
		}
		var u struct {
			Nickname  string `json:"nickname"`
			FigureURL string `json:"figureurl_qq_1"`
		}
		infoURL := "https://graph.qq.com/user/get_user_info?access_token=" + url.QueryEscape(tok.AccessToken) +
			"&oauth_consumer_key=" + url.QueryEscape(conf.ClientID) + "&openid=" + url.QueryEscape(me.OpenID)
		if err := getJSON(ctx, client, infoURL, &u); err != nil {
			return nil, err
		}
		return &OAuthProfile{
			Provider: name, ProviderUID: me.OpenID,
			Nickname: u.Nickname, AvatarURL: u.FigureURL,
		}, nil
	}
	return nil, httpx.BadRequest("unknown_provider", "不支持的登录方式")
}

/* ------------------------------------------------------------ 绑定 */

// OAuthBinding 是一条外部账号绑定记录。
type OAuthBinding struct {
	ID          int64
	UserID      int64
	Provider    string
	ProviderUID string
}

// FindBinding 按 (provider, uid) 查绑定；没有时返回 nil。
func (s *OAuthService) FindBinding(ctx context.Context, db *gorm.DB, provider, uid string) (*OAuthBinding, error) {
	var rows []OAuthBinding
	err := db.WithContext(ctx).Raw(`
		SELECT id, user_id, provider, provider_uid FROM user_oauth_accounts
		WHERE provider = ? AND provider_uid = ?`, provider, uid).Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

// Bind 把外部账号绑到本站账号。同一平台已有绑定则覆盖（换绑）。
func (s *OAuthService) Bind(ctx context.Context, db *gorm.DB, userID int64, p *OAuthProfile) error {
	raw, _ := json.Marshal(map[string]any{"nickname": p.Nickname, "avatar": p.AvatarURL})
	return db.WithContext(ctx).Exec(`
		INSERT INTO user_oauth_accounts (user_id, provider, provider_uid, nickname, avatar_url, email, raw, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?::jsonb, now())
		ON CONFLICT (user_id, provider) DO UPDATE SET
			provider_uid = EXCLUDED.provider_uid,
			nickname = EXCLUDED.nickname,
			avatar_url = EXCLUDED.avatar_url,
			email = EXCLUDED.email,
			raw = EXCLUDED.raw,
			updated_at = now()`,
		userID, p.Provider, p.ProviderUID, truncateLabel(p.Nickname), p.AvatarURL, p.Email, string(raw)).Error
}

// Bindings 列出某用户已绑定的平台。
func (s *OAuthService) Bindings(ctx context.Context, db *gorm.DB, userID int64) ([]string, error) {
	var out []string
	err := db.WithContext(ctx).Raw(
		`SELECT provider FROM user_oauth_accounts WHERE user_id = ? ORDER BY provider`, userID).Scan(&out).Error
	return out, err
}

// Unbind 解除绑定。
func (s *OAuthService) Unbind(ctx context.Context, db *gorm.DB, userID int64, provider string) error {
	res := db.WithContext(ctx).Exec(
		`DELETE FROM user_oauth_accounts WHERE user_id = ? AND provider = ?`, userID, provider)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return httpx.NotFound("没有绑定这个平台")
	}
	return nil
}

/* ------------------------------------------------------------ 辅助 */

func getJSON(ctx context.Context, client *http.Client, url string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return httpx.Internal("构造请求失败")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "oranovel")
	resp, err := client.Do(req)
	if err != nil {
		return httpx.BadRequest("oauth_profile", "读取第三方资料失败")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return httpx.BadRequest("oauth_profile", "读取第三方资料失败")
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(dst); err != nil {
		return httpx.BadRequest("oauth_profile", "第三方返回的数据无法解析")
	}
	return nil
}

// unmarshalQQJSON 处理 QQ 返回的 JSONP：callback( {...} );
func unmarshalQQJSON(raw []byte, dst any) error {
	s := string(raw)
	if i := strings.Index(s, "("); i >= 0 {
		if j := strings.LastIndex(s, ")"); j > i {
			s = s[i+1 : j]
		}
	}
	return json.Unmarshal([]byte(s), dst)
}

// safeNextPath 只放行站内相对路径，避免开放重定向。
func safeNextPath(v string) string {
	if v == "" || !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") {
		return "/"
	}
	return v
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
