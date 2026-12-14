package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// JWT 配置：access token 短期有效，刷新靠 api_tokens 表（只存哈希）。
const (
	AccessTTL  = 15 * time.Minute
	RefreshTTL = 30 * 24 * time.Hour
	Issuer     = "oranovel"
	Audience   = "oranovel-admin"
)

// Claims 是 access token 载荷。
type Claims struct {
	UserID      int64    `json:"uid"`
	Username    string   `json:"username"`
	Roles       []string `json:"roles,omitempty"`
	Permissions []string `json:"permissions,omitempty"`
	SessionID   int64    `json:"sid,omitempty"`
	jwt.RegisteredClaims
}

// TokenManager 签发与校验 JWT。
type TokenManager struct {
	secret []byte
}

// NewTokenManager 以 ORANOVEL_SECRET_KEY 派生出签名密钥。
func NewTokenManager(secret string) (*TokenManager, error) {
	if len(secret) < 16 {
		return nil, errors.New("ORANOVEL_SECRET_KEY 至少 16 字节")
	}
	sum := sha256.Sum256([]byte("jwt:" + secret))
	return &TokenManager{secret: sum[:]}, nil
}

// IssueAccess 签发 access token。
func (m *TokenManager) IssueAccess(c Claims) (string, time.Time, error) {
	now := time.Now()
	exp := now.Add(AccessTTL)
	c.RegisteredClaims = jwt.RegisteredClaims{
		Issuer:    Issuer,
		Audience:  jwt.ClaimStrings{Audience},
		Subject:   "",
		IssuedAt:  jwt.NewNumericDate(now),
		NotBefore: jwt.NewNumericDate(now.Add(-30 * time.Second)),
		ExpiresAt: jwt.NewNumericDate(exp),
		ID:        newTokenID(),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, c)
	signed, err := tok.SignedString(m.secret)
	return signed, exp, err
}

// ParseAccess 校验并解析 access token。
func (m *TokenManager) ParseAccess(raw string) (*Claims, error) {
	claims := &Claims{}
	tok, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodHS256.Alg() {
			return nil, errors.New("不支持的签名算法")
		}
		return m.secret, nil
	}, jwt.WithIssuer(Issuer), jwt.WithAudience(Audience), jwt.WithExpirationRequired())
	if err != nil || !tok.Valid {
		return nil, err
	}
	return claims, nil
}

// NewRefreshToken 生成刷新令牌明文与哈希；明文只返回一次。
func NewRefreshToken() (raw, hash string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	raw = hex.EncodeToString(b)
	return raw, HashToken(raw)
}

// HashToken 对令牌做 SHA-256，数据库只存哈希。
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func newTokenID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
