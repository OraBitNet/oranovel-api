// Package auth：TOTP 两步验证的纯计算部分。
//
// 只做「密钥生成 / otpauth URI / 校验」三件事，不碰数据库与 HTTP：
// 登录态与启用态分别由 user 与 public 层负责，这里保持可单元测试。
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// TOTP 参数固定为业界默认值：SHA1、6 位、30 秒。改任何一个都会让已经
// 扫码绑定的验证器失效，因此不做成配置项。
const (
	totpPeriod = 30
	totpDigits = 6
	totpSkew   = 1 // 允许前后各一个窗口，容忍时钟漂移
)

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewTOTPSecret 生成 20 字节随机密钥（Base32，无填充）。
func NewTOTPSecret() (string, error) {
	buf := make([]byte, 20)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base32NoPad.EncodeToString(buf), nil
}

// TOTPURI 拼出验证器可识别的 otpauth URI。
//
// issuer 与 account 都做转义：账号里常见 @ 与 +，不转义会让部分验证器
// 解析出错。label 用「发行方:账号」是 Google Authenticator 的约定。
func TOTPURI(issuer, account, secret string) string {
	label := url.PathEscape(issuer + ":" + account)
	q := url.Values{}
	q.Set("secret", secret)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(totpDigits))
	q.Set("period", fmt.Sprint(totpPeriod))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// CheckTOTP 校验六位动态码。允许前后各一个时间窗口。
func CheckTOTP(secret, code string, now time.Time) bool {
	code = strings.TrimSpace(code)
	if len(code) != totpDigits {
		return false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return false
		}
	}
	key, err := base32NoPad.DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil || len(key) == 0 {
		return false
	}
	counter := now.Unix() / totpPeriod
	for offset := int64(-totpSkew); offset <= totpSkew; offset++ {
		if subtle.ConstantTimeCompare([]byte(hotp(key, uint64(counter+offset))), []byte(code)) == 1 {
			return true
		}
	}
	return false
}

// hotp 是 RFC 4226 的动态截断。
func hotp(key []byte, counter uint64) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := (uint32(sum[offset])&0x7f)<<24 |
		uint32(sum[offset+1])<<16 |
		uint32(sum[offset+2])<<8 |
		uint32(sum[offset+3])
	return fmt.Sprintf("%0*d", totpDigits, value%1_000_000)
}

// backupAlphabet 去掉了 0/O/1/I 这类易混淆字符：备用码是手抄的。
const backupAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"

// NewBackupCodes 生成 n 个备用码，返回明文与各自的哈希。
//
// 明文只在这里出现一次：库里只存哈希，用户没抄走就只能重新生成。
func NewBackupCodes(n int) (codes []string, hashes []string, err error) {
	if n <= 0 {
		n = 8
	}
	buf := make([]byte, 10)
	for i := 0; i < n; i++ {
		if _, err = rand.Read(buf); err != nil {
			return nil, nil, err
		}
		raw := make([]byte, len(buf))
		for j, b := range buf {
			raw[j] = backupAlphabet[int(b)%len(backupAlphabet)]
		}
		code := string(raw[:5]) + "-" + string(raw[5:])
		codes = append(codes, code)
		hashes = append(hashes, HashBackupCode(code))
	}
	return codes, hashes, nil
}

// HashBackupCode 归一化后求哈希：大小写与分隔符不影响校验。
func HashBackupCode(code string) string {
	normalized := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(code)))
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}
