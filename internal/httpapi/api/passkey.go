package api

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"gorm.io/gorm"

	"git.orabit.net/orabit/oranovel-api/internal/httpapi/httpx"
)

// PasskeyService 是 WebAuthn（passkey）的依赖与存储。
//
// 它刻意不依赖 gin 上下文：挑战与完成两步在 handler 里各自出现，需要
// 在两者之间传递 *webauthn.SessionData。这里把它序列化进 Redis，
// 用一次性随机 id 关联，而不是塞进 Cookie——Cookie 有 4KB 上限，
// 且 Challenge 不该出现在浏览器可读的任何地方。
//
// WebAuthn 实例不在这里构造：RPID 与 Origin 由后台设置决定，改完要立即
// 生效，因此每次请求按当前设置现建（webauthn.New 只是校验参数，成本可忽略）。
type PasskeyService struct {
	db       *gorm.DB
	cache    challengeStore
	cfgFn    func(ctx context.Context) PasskeyConfig
	frontend func(ctx context.Context) string
	siteName func(ctx context.Context) string
}

// PasskeyConfig 是后台可调的通行密钥参数。
type PasskeyConfig struct {
	Enabled              bool
	RPDisplayName        string
	RPID                 string
	Origins              string
	AllowInsecureOrigin  bool
	UserVerification     string
	AttachmentPreference string
}

// TokenStore 是一次性凭证存储：认证挑战与 OAuth 同意凭证共用。
// Redis 不可用时退化成进程内存，单机部署仍然能登录（多副本时退化为「可能要求重试」）。
type TokenStore interface {
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Take(ctx context.Context, key string) ([]byte, bool)
	// Peek 只读不消费，用于「页面加载时校验凭证是否仍然有效」。
	//
	// 这一步绝不能消费：若页面加载即消费，用户刷新页面就会失效，
	// 攻击者也能构造一个带凭证的 GET 烧掉他人正在进行的授权流程。
	Peek(ctx context.Context, key string) ([]byte, bool)
}

// challengeStore 是包内沿用的旧名。
type challengeStore = TokenStore

// NewPasskeyService 构造通行密钥服务。
//
// cfgFn 每次调用都取当前设置；frontend 与 siteName 提供站点名称与前端地址，
// 作为 RPID/Origin 未显式配置时的推导兜底。
func NewPasskeyService(db *gorm.DB, store challengeStore,
	cfgFn func(ctx context.Context) PasskeyConfig,
	frontend func(ctx context.Context) string,
	siteName func(ctx context.Context) string) *PasskeyService {
	return &PasskeyService{db: db, cache: store, cfgFn: cfgFn, frontend: frontend, siteName: siteName}
}

// webAuthn 按当前设置与请求上下文构造 WebAuthn 实例。
//
// 优先级与 new-api 的 BuildWebAuthnForRPID 一致：
//  1. 后台填了 rp_id / origins 就用填的；
//  2. 否则按浏览器真实来源推导——这里是「用户所在的页面」，不是「API 的
//     地址」。本项目前后端分域部署（web 在根域、API 在 api 子域），按 API
//     的 Host 推导会得到 api.example.com，而浏览器在 example.com 上根本
//     不允许使用那把钥匙，表现为通行密钥整体不可用。
func (s *PasskeyService) webAuthn(r *http.Request) (*webauthn.WebAuthn, string, error) {
	cfg := s.currentConfig(r.Context())
	displayName := strings.TrimSpace(cfg.RPDisplayName)
	if displayName == "" && s.siteName != nil {
		displayName = strings.TrimSpace(s.siteName(r.Context()))
	}
	if displayName == "" {
		displayName = "OraBit"
	}

	rpID, origins, err := resolveScope(r, cfg, s.frontendURL(r.Context()))
	if err != nil {
		return nil, "", err
	}
	// 浏览器会带 Origin；不在白名单里说明域名配错了，直接拒绝而不是
	// 让认证器响应回来后再失败——那时的报错只说「不支持」，无从排查。
	if origin := normalizeOrigin(r.Header.Get("Origin")); origin != "" && !containsOrigin(origins, origin) {
		return nil, "", errRPIDUnavailable
	}

	selection := protocol.AuthenticatorSelection{
		// 必须建 resident key：这是「无用户名登录」的前提。不建的话认证器
		// 不保存 userHandle，下次登录弹不出本机钥匙，只能退回输邮箱。
		//
		// ResidentKey 是 WebAuthn L2 字段，RequireResidentKey 是 L1。iOS 的
		// Safari 14/15 只认后者，两个都必须给，否则它会先按普通凭据尝试、
		// 失败再回退，用户侧就是「创建转半天」，建出来的还不是 resident key。
		ResidentKey:        protocol.ResidentKeyRequirementRequired,
		RequireResidentKey: protocol.ResidentKeyRequired(),
		UserVerification:   protocol.UserVerificationRequirement(cfg.UserVerification),
	}
	if selection.UserVerification == "" {
		selection.UserVerification = protocol.VerificationPreferred
	}
	if attachment := strings.TrimSpace(cfg.AttachmentPreference); attachment != "" {
		selection.AuthenticatorAttachment = protocol.AuthenticatorAttachment(attachment)
	}

	w, err := webauthn.New(&webauthn.Config{
		RPDisplayName:          displayName,
		RPID:                   rpID,
		RPOrigins:              origins,
		AuthenticatorSelection: selection,
	})
	if err != nil {
		return nil, "", err
	}
	return w, rpID, nil
}

// errRPIDUnavailable 表示当前域名不在通行密钥可用范围内。
var errRPIDUnavailable = errors.New("这个域名没有启用通行密钥")

// errUnknownCredential 表示凭据 id 与 userHandle 都指不到任何账号。
var errUnknownCredential = errors.New("unknown credential")

// currentConfig 读当前设置；cfgFn 未装配时全部取零值（等价于未启用）。
func (s *PasskeyService) currentConfig(ctx context.Context) PasskeyConfig {
	if s.cfgFn == nil {
		return PasskeyConfig{}
	}
	return s.cfgFn(ctx)
}

// Enabled 报告后台是否开启了通行密钥。
//
// options 接口据此决定登录页是否显示入口。与 webAuthn 的「域名是否可用」
// 是两件事：开关管要不要这个功能，域名管当前站点能不能用它。
func (s *PasskeyService) Enabled(ctx context.Context) bool {
	if s == nil || s.cfgFn == nil {
		return false
	}
	return s.currentConfig(ctx).Enabled
}

func (s *PasskeyService) frontendURL(ctx context.Context) string {
	if s.frontend == nil {
		return ""
	}
	return strings.TrimSpace(s.frontend(ctx))
}

/* ------------------------------------------------------------ 配置推导 */

// resolveScope 决定 RPID 与允许的 Origin。
//
// 三者（配置的 rp_id、配置的 origins、前端地址）之间有优先级也有约束，
// 拆成两个独立函数会漏掉「RPID 必须覆盖 Origin」这条硬规则，所以放在一起解。
//
// 关键点：兜底来源是**前端地址**，不是请求的 Host。通行密钥绑定的是用户
// 浏览器所在的域，而这个 API 常常在另一个子域（api.example.com）上——
// 拿 API 的 Host 当 RPID，浏览器会以「该域名不允许使用这把钥匙」直接拒绝。
func resolveScope(r *http.Request, cfg PasskeyConfig, frontend string) (string, []string, error) {
	candidates := configuredOrigins(cfg)
	if len(candidates) == 0 {
		origin, err := frontendOrigin(frontend, r, cfg.AllowInsecureOrigin)
		if err != nil {
			return "", nil, err
		}
		candidates = []string{origin}
	}

	rpID := strings.TrimSpace(cfg.RPID)
	if rpID == "" {
		parsed, err := url.Parse(candidates[0])
		if err != nil || parsed.Hostname() == "" {
			return "", nil, errRPIDUnavailable
		}
		rpID = parsed.Hostname()
	}
	rpID = strings.ToLower(hostWithoutPort(rpID))
	if rpID == "" {
		return "", nil, errRPIDUnavailable
	}

	origins := originsForRPID(candidates, rpID, cfg.AllowInsecureOrigin)
	if len(origins) == 0 {
		return "", nil, errRPIDUnavailable
	}
	return rpID, origins, nil
}

// configuredOrigins 解析后台填的 origins（逗号分隔）。
//
// http 来源默认拒绝：任意 http 站点都能替用户发起通行密钥请求，
// 只有显式打开「允许 http 来源」或地址本身是 localhost 才放行。
func configuredOrigins(cfg PasskeyConfig) []string {
	var out []string
	for _, item := range strings.Split(cfg.Origins, ",") {
		item = normalizeOrigin(item)
		if item == "" {
			continue
		}
		if !cfg.AllowInsecureOrigin && !isInsecureAllowed(item) {
			continue
		}
		out = append(out, item)
	}
	return out
}

// frontendOrigin 从前端地址推导唯一允许的 Origin。
//
// 前端地址是站点自己在部署时声明的，与用户浏览器实际所在的域一致；
// 它缺失（或无法解析）时才退到请求的 X-Forwarded / Host，保证本地开发
// 和「只在 API 域名上开的单域部署」仍然可用。
func frontendOrigin(frontend string, r *http.Request, allowInsecure bool) (string, error) {
	if origin := normalizeOrigin(frontend); origin != "" && (allowInsecure || isInsecureAllowed(origin)) {
		return origin, nil
	}

	// 兜底必须带上端口：Origin 里端口是有效组成部分，浏览器发的是
	// http://localhost:3000，去掉端口就变成 http://localhost——库按字符串
	// 精确比对，本地开发会一律「来源不匹配」。RPID 那边才需要去端口。
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return "", errRPIDUnavailable
	}
	origin := detectScheme(r) + "://" + host
	if normalizeOrigin(origin) == "" {
		return "", errRPIDUnavailable
	}
	origin = normalizeOrigin(origin)
	if !allowInsecure && !isInsecureAllowed(origin) {
		return "", errInsecureOrigin
	}
	return origin, nil
}

var errInsecureOrigin = errors.New("通行密钥不支持 http 来源：请在设置里允许，或为站点启用 HTTPS")

// normalizeOrigin 把一串地址规整成 scheme://host[:port]，去掉路径与尾斜杠。
//
// 后台很容易把 https://example.com/ 或 https://example.com/admin 填进来，
// 这两种写法在 WebAuthn 里都是错的：Origin 只到端口为止。直接比对会让
// 正确配置变成「域名没有启用通行密钥」，所以先规整再存。
func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return ""
	}
	return scheme + "://" + strings.ToLower(parsed.Host)
}

// isInsecureAllowed 判断一个 Origin 是否可以在「不允许 http」的前提下使用。
// 浏览器把 http://localhost 也当作安全上下文，本地开发因此零配置可用。
func isInsecureAllowed(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if strings.EqualFold(parsed.Scheme, "https") {
		return true
	}
	if !strings.EqualFold(parsed.Scheme, "http") {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// originsForRPID 只保留与 RPID 匹配的 Origin。
//
// 浏览器要求 Origin 的域名等于 RPID 或是其子域。例如 RPID 是
// example.com 时，https://example.com 与 https://www.example.com 都合法，
// 而 https://example.com.evil.com 不合法。
func originsForRPID(origins []string, rpID string, allowInsecure bool) []string {
	domain := strings.ToLower(rpID)
	var out []string
	for _, origin := range origins {
		parsed, err := url.Parse(origin)
		if err != nil {
			continue
		}
		if !allowInsecure && !isInsecureAllowed(origin) {
			continue
		}
		host := strings.ToLower(parsed.Hostname())
		if host == domain || strings.HasSuffix(host, "."+domain) {
			out = append(out, origin)
		}
	}
	return out
}

// containsOrigin 判断浏览器给的 Origin 是否在白名单里。
//
// 两边都先规整：浏览器发的是规范 Origin，而后台填的常带路径或大写。
func containsOrigin(haystack []string, needle string) bool {
	for _, origin := range haystack {
		if strings.EqualFold(origin, needle) {
			return true
		}
	}
	return false
}

// detectScheme 判断请求的实际协议。TLS 终止在反代时看 X-Forwarded-Proto。
func detectScheme(r *http.Request) string {
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		return strings.ToLower(strings.TrimSpace(strings.Split(proto, ",")[0]))
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func hostWithoutPort(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

/* ------------------------------------------------------------ 存储模型 */

// webauthnUser 实现 webauthn.User 接口。
type webauthnUser struct {
	ID          int64
	Username    string
	DisplayName string
	Creds       []webauthnCredential
}

// WebAuthnID 用用户 id 的 8 字节大端表示。
//
// 规范建议用 64 字节随机串，但那要求额外一列来存；用户 id 本身就是
// 不可枚举的自增主键，且只在认证器内部使用、从不展示给用户，够用。
func (u *webauthnUser) WebAuthnID() []byte {
	id := u.ID
	b := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		b[i] = byte(id & 0xff)
		id >>= 8
	}
	return b
}

func (u *webauthnUser) WebAuthnName() string        { return u.Username }
func (u *webauthnUser) WebAuthnDisplayName() string { return u.DisplayName }
func (u *webauthnUser) WebAuthnCredentials() []webauthn.Credential {
	out := make([]webauthn.Credential, 0, len(u.Creds))
	for _, c := range u.Creds {
		out = append(out, c.toWebAuthn())
	}
	return out
}

// webauthnCredential 是库里的一行凭据。
//
// 三处显式 column tag 不是风格问题：GORM 的默认列名推导会把 AAGUID 变成
// aa_guid、把 BackupEligib 变成 backup_eligib，与迁移里的 aaguid /
// backup_eligible 对不上。对不上的列在 Raw().Scan() 时会被静默丢弃——
// 不报错，只是永远是零值。
//
// 其中 backup_eligible 被丢弃的后果最严重：同步凭据（iCloud 钥匙串、
// Google 密码管理器、1Password）的 BE 恒为 1，库里读出来却是 false，
// go-webauthn 在 validateLogin 里按「Backup Eligible flag inconsistency」
// 拒绝整条登录。表现就是 iOS / 安卓全灭、只有不外同步的本机认证器能用。
type webauthnCredential struct {
	ID           int64
	UserID       int64
	CredentialID string `gorm:"column:credential_id"` // base64url（无填充）
	PublicKey    []byte `gorm:"column:public_key"`
	SignCount    int64  `gorm:"column:sign_count"`
	Transports   string `gorm:"column:transports"`
	AAGUID       string `gorm:"column:aaguid"`
	Attestation  string `gorm:"column:attestation"`
	BackupEligib bool   `gorm:"column:backup_eligible"`
	BackupState  bool   `gorm:"column:backup_state"`
	Label        string `gorm:"column:label"`
	LastUsedAt   *time.Time
	CreatedAt    time.Time
}

// rawID 把库里的 base64url 文本还原成二进制，用于 excludeCredentials 等场景。
func (c webauthnCredential) rawID() []byte {
	raw, _ := base64.RawURLEncoding.DecodeString(c.CredentialID)
	return raw
}

func (c webauthnCredential) toWebAuthn() webauthn.Credential {
	rawID, _ := base64.RawURLEncoding.DecodeString(c.CredentialID)
	var transports []protocol.AuthenticatorTransport
	for _, t := range strings.Split(c.Transports, ",") {
		if t = strings.TrimSpace(t); t != "" {
			transports = append(transports, protocol.AuthenticatorTransport(t))
		}
	}
	var aaguid []byte
	if c.AAGUID != "" {
		if b, err := decodeHexOrBase64(c.AAGUID); err == nil {
			aaguid = b
		}
	}
	return webauthn.Credential{
		ID:              rawID,
		PublicKey:       c.PublicKey,
		AttestationType: c.Attestation,
		Transport:       transports,
		Flags: webauthn.CredentialFlags{
			UserPresent:    true,
			UserVerified:   true,
			BackupEligible: c.BackupEligib,
			BackupState:    c.BackupState,
		},
		Authenticator: webauthn.Authenticator{
			AAGUID:    aaguid,
			SignCount: uint32(c.SignCount),
		},
	}
}

// decodeHexOrBase64 兼容两种 AAGUID 表示；解析失败就不带它，
// AAGUID 只用于后台展示与元数据查询，缺失不影响验证。
func decodeHexOrBase64(s string) ([]byte, error) {
	s = strings.ReplaceAll(s, "-", "")
	if len(s) == 32 {
		b := make([]byte, 16)
		if _, err := hexDecode(b, s); err == nil {
			return b, nil
		}
	}
	return base64.RawURLEncoding.DecodeString(s)
}

func hexDecode(dst []byte, s string) ([]byte, error) {
	if len(s)%2 != 0 {
		return nil, errors.New("odd hex")
	}
	for i := 0; i < len(s); i += 2 {
		hi, err := hexVal(s[i])
		if err != nil {
			return nil, err
		}
		lo, err := hexVal(s[i+1])
		if err != nil {
			return nil, err
		}
		dst[i/2] = hi<<4 | lo
	}
	return dst, nil
}

func hexVal(c byte) (byte, error) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', nil
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, nil
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, nil
	}
	return 0, errors.New("bad hex")
}

/* ------------------------------------------------------------ 查询 */

// loadUser 读出用户与全部凭据。
func (s *PasskeyService) loadUser(ctx context.Context, userID int64) (*webauthnUser, error) {
	var row struct {
		ID          int64
		Username    string
		DisplayName string
	}
	if err := s.db.WithContext(ctx).Raw(
		`SELECT id, username, display_name FROM users WHERE id = ? AND deleted_at IS NULL`, userID).
		Scan(&row).Error; err != nil {
		return nil, err
	}
	if row.ID == 0 {
		return nil, httpx.NotFound("用户不存在")
	}
	creds, err := s.credentials(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &webauthnUser{ID: row.ID, Username: row.Username, DisplayName: row.DisplayName, Creds: creds}, nil
}

func (s *PasskeyService) credentials(ctx context.Context, userID int64) ([]webauthnCredential, error) {
	var rows []webauthnCredential
	err := s.db.WithContext(ctx).Raw(`
		SELECT id, user_id, credential_id, public_key, sign_count, transports, aaguid,
		       attestation, backup_eligible, backup_state, label, last_used_at, created_at
		FROM user_webauthn_credentials WHERE user_id = ? ORDER BY created_at`, userID).Scan(&rows).Error
	return rows, err
}

// Count 返回用户已注册的 passkey 数量，供 options 与设置页使用。
func (s *PasskeyService) Count(ctx context.Context, userID int64) int {
	if s == nil || s.db == nil || userID <= 0 {
		return 0
	}
	var n int64
	_ = s.db.WithContext(ctx).Raw(
		`SELECT COUNT(*) FROM user_webauthn_credentials WHERE user_id = ?`, userID).Scan(&n).Error
	return int(n)
}

/* ------------------------------------------------------------ 注册 */

// BeginRegister 生成注册挑战并缓存会话数据。
func (s *PasskeyService) BeginRegister(r *http.Request, userID int64, label string) (string, any, error) {
	w, _, err := s.webAuthn(r)
	if err != nil {
		return "", nil, httpx.Forbidden("passkey_disabled", err.Error())
	}
	u, err := s.loadUser(r.Context(), userID)
	if err != nil {
		return "", nil, err
	}
	if len(u.Creds) >= 10 {
		return "", nil, httpx.BadRequest("too_many_passkeys", "最多只能绑定 10 个通行密钥")
	}
	// 已绑定的钥匙要排掉：同一台设备重复注册会弹「已有凭据」而不是静默成功。
	exclusions := make([]protocol.CredentialDescriptor, 0, len(u.Creds))
	for _, c := range u.Creds {
		exclusions = append(exclusions, protocol.CredentialDescriptor{
			Type:         protocol.PublicKeyCredentialType,
			CredentialID: c.rawID(),
		})
	}
	// 不要在这里再传 WithAuthenticatorSelection 覆盖一份：那会把 webAuthn()
	// 里已经配好的 RequireResidentKey（L1）与 attachment 一起丢掉，只剩下
	// ResidentKey=preferred。iOS 拿到「preferred」会当作可建可不建，于是
	// 常常建出一把非 resident key 的钥匙，登录时自然弹不出来。
	creation, session, err := w.BeginRegistration(u,
		webauthn.WithExclusions(exclusions),
	)
	if err != nil {
		return "", nil, httpx.Internal("生成注册挑战失败")
	}
	// 与 BeginLogin 一样用固定 scope：challenge id 是 128 位随机串，
	// 不需要再把用户名编进 key，省一次查库也避免改用户名后对不上。
	id, err := s.stash(r.Context(), "reg", session)
	if err != nil {
		return "", nil, err
	}
	return id, creation, nil
}

// FinishRegister 校验认证器响应并落库。
//
// credential 是前端回传的扁平凭据对象（protocol.CredentialCreationResponse 形状），
// 已经是 JSON 字节，直接用 ParseCredentialCreationResponseBytes 解析——
// 不经过 gin 的请求体绑定，避免 body 被读干后库拿不到内容。
func (s *PasskeyService) FinishRegister(r *http.Request, userID int64, challengeID, label string, credential []byte) error {
	w, _, err := s.webAuthn(r)
	if err != nil {
		return httpx.Forbidden("passkey_disabled", err.Error())
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(credential)
	if err != nil {
		return httpx.BadRequest("passkey_failed", "通行密钥注册失败，请重试")
	}
	u, err := s.loadUser(r.Context(), userID)
	if err != nil {
		return err
	}
	session, ok := s.pop(r.Context(), "reg", challengeID)
	if !ok {
		return httpx.BadRequest("challenge_expired", "验证已过期，请重试")
	}
	cred, err := w.CreateCredential(u, session, parsed)
	if err != nil {
		return httpx.BadRequest("passkey_failed", "通行密钥注册失败，请重试")
	}
	transports := make([]string, 0, len(cred.Transport))
	for _, t := range cred.Transport {
		transports = append(transports, string(t))
	}
	if label == "" {
		label = "通行密钥"
	}
	return s.db.WithContext(r.Context()).Exec(`
		INSERT INTO user_webauthn_credentials
			(user_id, credential_id, public_key, sign_count, transports, aaguid, attestation,
			 backup_eligible, backup_state, label)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (credential_id) DO NOTHING`,
		userID,
		base64.RawURLEncoding.EncodeToString(cred.ID),
		cred.PublicKey,
		cred.Authenticator.SignCount,
		strings.Join(transports, ","),
		formatAAGUID(cred.Authenticator.AAGUID),
		cred.AttestationType,
		cred.Flags.BackupEligible,
		cred.Flags.BackupState,
		truncateLabel(label),
	).Error
}

/* ------------------------------------------------------------ 登录 */

// BeginLogin 生成断言挑战。userID=0 是不带邮箱的「无用户名登录」。
//
// 两条路径都走 discoverable 流程，区别只在带不带 allowCredentials：
//
//	userID=0 → 不出 allowCredentials，浏览器弹本机所有钥匙；
//	userID>0 → 出该账号的 allowCredentials，浏览器只弹这个账号的钥匙。
//
// 带邮箱时也**不能**用 w.BeginLogin(u)：那条路会把 UserID 写进 SessionData，
// 而 FinishLogin 用的是 ValidatePasskeyLogin，它在第一行就要求
// len(session.UserID)==0，否则报 "Session was not initiated as a
// client-side discoverable login"。症状就是「填了邮箱的通行密钥登录永远失败」。
func (s *PasskeyService) BeginLogin(r *http.Request, userID int64) (string, any, error) {
	w, _, err := s.webAuthn(r)
	if err != nil {
		return "", nil, httpx.Forbidden("passkey_disabled", err.Error())
	}
	ctx := r.Context()

	var opts []webauthn.LoginOption
	if userID > 0 {
		u, err := s.loadUser(ctx, userID)
		if err != nil {
			return "", nil, err
		}
		if len(u.Creds) == 0 {
			return "", nil, httpx.BadRequest("no_passkey", "这个账号还没有绑定通行密钥")
		}
		allowed := make([]protocol.CredentialDescriptor, 0, len(u.Creds))
		for _, c := range u.Creds {
			allowed = append(allowed, protocol.CredentialDescriptor{
				Type:         protocol.PublicKeyCredentialType,
				CredentialID: c.rawID(),
			})
		}
		opts = append(opts, webauthn.WithAllowedCredentials(allowed))
	}

	assertion, session, err := w.BeginDiscoverableLogin(opts...)
	if err != nil {
		return "", nil, httpx.Internal("生成登录挑战失败")
	}
	// 挑战 id 本身是 128 位随机串，两条路径共用同一前缀即可；不再把用户名
	// 编进 key，省掉一次查库，也不会因为中途改用户名而对不上。
	id, err := s.stash(ctx, "login", session)
	if err != nil {
		return "", nil, err
	}
	return id, assertion, nil
}

// FinishLoginResult 是一次成功登录的结果。
type FinishLoginResult struct {
	UserID int64
	// CredentialID 用来更新 sign_count 与 last_used_at。
	CredentialID string
	SignCount    uint32
}

// FinishLogin 校验断言。
//
// credential 是前端回传的扁平凭据对象（protocol.CredentialAssertionResponse 形状），
// 已经是 JSON 字节，直接用 ParseCredentialRequestResponseBytes 解析——
// 不经过 gin 的请求体绑定，避免 body 被读干后库拿不到内容。
func (s *PasskeyService) FinishLogin(r *http.Request, userID int64, challengeID string, credential []byte) (*FinishLoginResult, error) {
	w, _, err := s.webAuthn(r)
	if err != nil {
		return nil, httpx.Forbidden("passkey_disabled", err.Error())
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(credential)
	if err != nil {
		return nil, httpx.BadRequest("passkey_failed", "通行密钥验证失败，请重试")
	}
	ctx := r.Context()
	session, ok := s.pop(ctx, "login", challengeID)
	if !ok {
		return nil, httpx.BadRequest("challenge_expired", "验证已过期，请重试")
	}

	// 账号一律按 credential_id 反查，不用 userHandle 反查。
	//
	// 原因不是「多一种兜底」，而是 userHandle 根本不保证存在：iOS 的 WebKit
	// 在 discoverable 登录时经常回一个空 ArrayBuffer（不是 null），而
	// go-webauthn 在调用 DiscoverableUserHandler **之前**就检查
	// len(UserHandle)==0 并整条拒绝，错误信息看下游只是「验证失败」。
	// 凭据 id 全局唯一，它本身就是权威标识；userHandle 退化成「顺手校验的
	// 附加信息」，有就必须与账号一致，没有也不影响登录。
	uid, err := s.userIDByCredentialID(ctx, parsed.RawID)
	if err != nil {
		return nil, httpx.BadRequest("passkey_failed", "通行密钥验证失败，请重试")
	}
	// 带邮箱发起时，挑战是按那个账号的凭据出的；认证器却回了一把别人的
	// 钥匙，说明有人在试自己的钥匙登别人的账号，直接拒绝。
	if userID > 0 && uid != userID {
		return nil, httpx.BadRequest("passkey_failed", "通行密钥验证失败，请重试")
	}
	if len(parsed.Response.UserHandle) == 0 {
		// 补上库要求的 userHandle，让校验步骤能走完。造出来的值必须与
		// 注册时下发的 WebAuthnID() 逐字节相同，否则库会以
		// "User handle and User ID do not match" 拒绝。
		parsed.Response.UserHandle = (&webauthnUser{ID: uid}).WebAuthnID()
	}

	handler := func(_ []byte, _ []byte) (webauthn.User, error) {
		return s.loadUser(ctx, uid)
	}
	waUser, cred, err := w.ValidatePasskeyLogin(handler, session, parsed)
	if err != nil || cred == nil {
		return nil, httpx.BadRequest("passkey_failed", "通行密钥验证失败，请重试")
	}
	// 库已经比对过 userHandle 与用户一致，这里只做类型断言取回账号。
	if u, ok := waUser.(*webauthnUser); !ok || u == nil {
		return nil, httpx.BadRequest("passkey_failed", "通行密钥验证失败，请重试")
	}

	found := &FinishLoginResult{
		UserID:       uid,
		CredentialID: base64.RawURLEncoding.EncodeToString(cred.ID),
		SignCount:    cred.Authenticator.SignCount,
	}

	// 计数器与 flags 回写。
	//
	// backup_state 必须一起更新：同步凭据在「已同步 / 未同步」之间会变，
	// 而 backup_eligible 是注册时定死的、永不改变。只写 sign_count 会让
	// 后台展示的同步状态永远停在绑定那一刻。
	_ = s.db.WithContext(ctx).Exec(`
		UPDATE user_webauthn_credentials
		SET sign_count = ?, backup_state = ?, last_used_at = now()
		WHERE credential_id = ?`,
		found.SignCount, cred.Flags.BackupState, found.CredentialID).Error
	return found, nil
}

// Delete 解绑一把通行密钥。
func (s *PasskeyService) Delete(ctx context.Context, userID, id int64) error {
	res := s.db.WithContext(ctx).Exec(
		`DELETE FROM user_webauthn_credentials WHERE id = ? AND user_id = ?`, id, userID)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return httpx.NotFound("通行密钥不存在")
	}
	return nil
}

// List 列出用户的通行密钥（不含公钥）。
func (s *PasskeyService) List(ctx context.Context, userID int64) ([]gin.H, error) {
	creds, err := s.credentials(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]gin.H, 0, len(creds))
	for _, c := range creds {
		out = append(out, gin.H{
			"id": c.ID, "label": c.Label, "created_at": c.CreatedAt,
			"last_used_at": c.LastUsedAt, "backup_state": c.BackupState,
		})
	}
	return out, nil
}

/* ------------------------------------------------------------ 辅助 */

// userIDByCredentialID 按凭据 id 反查账号。
//
// 这是登录时唯一的账号来源：userHandle 由浏览器/认证器给出，iOS 上经常为空，
// 不能作为身份依据。凭据 id 全局唯一（credential_id 上有 UNIQUE 约束），
// 而且它同时被签名覆盖（签名针对 authenticatorData + clientDataJSON，
// 其中绑定着这个 id），伪造不了。
func (s *PasskeyService) userIDByCredentialID(ctx context.Context, rawID []byte) (int64, error) {
	var uid int64
	err := s.db.WithContext(ctx).Raw(
		`SELECT user_id FROM user_webauthn_credentials WHERE credential_id = ?`,
		base64.RawURLEncoding.EncodeToString(rawID)).Scan(&uid).Error
	if err != nil {
		return 0, err
	}
	if uid <= 0 {
		return 0, errUnknownCredential
	}
	return uid, nil
}

func formatAAGUID(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	const hex = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, v := range b {
		out = append(out, hex[v>>4], hex[v&0x0f])
	}
	return string(out)
}

func truncateLabel(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > 60 {
		return string(r[:60])
	}
	return string(r)
}
